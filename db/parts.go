package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/dmitry-novozhilov/simple-backuper/part"
)

// Frame is the record of one frame of a part as kept in parts.frames: 36
// bytes, nothing per frame anywhere else in the database.
type Frame struct {
	MAC        [16]byte // keyed hash of the plaintext, the dedup key
	CipherHash [16]byte // part.Frame.CipherHash
	BodyLen    uint32   // part.Frame.BodyLen
}

const frameRecLen = 36

// Part is a sequence of frames of one file in the storage: an object of
// its own, or a range of a pack of small parts (spec, section 13.4).
type Part struct {
	ID         [32]byte // part.ID of Frames
	Key        PartKey
	Size       int64 // bytes in the storage, derived from Frames
	Frames     []Frame
	GroupSeq   int64    // see RecountGroupSeq, 0 until the first recount
	Pack       [32]byte // the pack holding it, zero for an object of its own
	PackOffset int64    // where it starts in the pack
	ZBest      bool     // compressed as spec section 5.1 says: nothing to gain by compressing it again
}

// PartKey is how the key of a part's frames is had (spec, section 3): from
// the key of the run that wrote it, the key of a row of keys, by Seq, or,
// for a part written before keys of runs, its own key sealed to enc_pub,
// which rekey turns into one wrapped under a derived pad.
type PartKey struct {
	Run     int64  // keys.n, 0 for a key of its own still sealed
	Seq     int64  // derives the key from that of the run
	Wrapped []byte // a key of its own, XOR the derived one; nil for a derived key
	Sealed  []byte // a key of its own sealed to enc_pub, before rekey
}

// Packed tells whether the part lies in a pack.
func (p *Part) Packed() bool { return p.Pack != [32]byte{} }

// NewPart builds a part from its frames, computing ID and Size.
func NewPart(key PartKey, frames []Frame) Part {
	hashes := make([][16]byte, len(frames))
	var size int64
	for i, f := range frames {
		hashes[i] = f.CipherHash
		size += part.HeaderLen + int64(f.BodyLen)
	}
	return Part{ID: part.ID(hashes), Key: key, Size: size, Frames: frames}
}

// Split cuts p before frame k into a, frames 0..k-1, and b, frames k and
// on, both with p's key and where p lies, and returns the byte offset of
// the cut. Nothing is written: see DB.SplitPart.
func (p *Part) Split(k int) (a, b Part, offset int64, err error) {
	if k < 1 || k >= len(p.Frames) {
		return a, b, 0, fmt.Errorf("db: split %x before frame %d: want 1..%d", p.ID, k, len(p.Frames)-1)
	}
	a = NewPart(p.Key, slices.Clone(p.Frames[:k]))
	b = NewPart(p.Key, slices.Clone(p.Frames[k:]))
	a.Pack, a.PackOffset, a.ZBest = p.Pack, p.PackOffset, p.ZBest
	b.Pack, b.PackOffset, b.ZBest = p.Pack, p.PackOffset+a.Size, p.ZBest
	return a, b, a.Size, nil
}

func packFrames(fs []Frame) []byte {
	b := make([]byte, 0, len(fs)*frameRecLen)
	for _, f := range fs {
		b = append(b, f.MAC[:]...)
		b = append(b, f.CipherHash[:]...)
		b = binary.BigEndian.AppendUint32(b, f.BodyLen)
	}
	return b
}

func unpackFrames(b []byte) ([]Frame, error) {
	if len(b)%frameRecLen != 0 {
		return nil, fmt.Errorf("frames blob of %d bytes is not a multiple of %d", len(b), frameRecLen)
	}
	fs := make([]Frame, len(b)/frameRecLen)
	for i := range fs {
		r := b[i*frameRecLen:]
		copy(fs[i].MAC[:], r[:16])
		copy(fs[i].CipherHash[:], r[16:32])
		fs[i].BodyLen = binary.BigEndian.Uint32(r[32:36])
	}
	return fs, nil
}

// VersionFrames returns the records of the frames of a version's parts
// in file order, including repeated parts. It needs no part bodies.
func (d *DB) VersionFrames(id int64) ([]Frame, error) {
	rows, err := d.sql.Query(`SELECT vp.part, p.frames FROM version_parts vp
LEFT JOIN parts p ON p.n = vp.part WHERE vp.version_id = ? ORDER BY vp.pos`, id)
	if err != nil {
		return nil, fmt.Errorf("db: frames of version %d: %w", id, err)
	}
	defer rows.Close()
	var frames []Frame
	for rows.Next() {
		var n int64
		var blob []byte
		if err := rows.Scan(&n, &blob); err != nil {
			return nil, fmt.Errorf("db: frames of version %d: %w", id, err)
		}
		if blob == nil {
			return nil, fmt.Errorf("db: version %d lists part %d, which is missing from parts", id, n)
		}
		fs, err := unpackFrames(blob)
		if err != nil {
			return nil, fmt.Errorf("db: frames of part %d in version %d: %w", n, id, err)
		}
		frames = append(frames, fs...)
	}
	return frames, rows.Err()
}

// partSelect reads parts, the alias p, with the ids of their packs.
const partSelect = "SELECT p.id, p.key, p.seq, p.wrapped, p.key_sealed, p.size, p.frames, p.group_seq, k.id, p.pack_offset, p.zbest FROM parts p LEFT JOIN packs k ON k.n = p.pack "

func scanPart(r scanner) (Part, error) {
	var p Part
	var id, frames, pack []byte
	var run sql.NullInt64
	if err := r.Scan(&id, &run, &p.Key.Seq, &p.Key.Wrapped, &p.Key.Sealed, &p.Size, &frames, &p.GroupSeq, &pack, &p.PackOffset, &p.ZBest); err != nil {
		return p, err
	}
	p.Key.Run = run.Int64
	var err error
	if p.ID, err = partID(id); err != nil {
		return p, err
	}
	if pack != nil {
		if p.Pack, err = partID(pack); err != nil {
			return p, fmt.Errorf("part %x: pack: %w", p.ID, err)
		}
	}
	if p.Frames, err = unpackFrames(frames); err != nil {
		return p, fmt.Errorf("part %x: %w", p.ID, err)
	}
	return p, nil
}

// AddPart inserts a new part; one in a pack names a pack the database has.
func (d *DB) AddPart(p *Part) error {
	return addPart(d.sql, p)
}

func addPart(q querier, p *Part) error {
	var run any
	if p.Key.Run != 0 {
		run = p.Key.Run
	}
	if _, err := q.Exec(`INSERT INTO parts(id, key, seq, wrapped, key_sealed, size, frames, group_seq, pack, pack_offset, zbest)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, (SELECT n FROM packs WHERE id = ?), ?, ?)`,
		p.ID[:], run, p.Key.Seq, p.Key.Wrapped, p.Key.Sealed, p.Size, packFrames(p.Frames), p.GroupSeq, packID(p), p.PackOffset, p.ZBest); err != nil {
		return fmt.Errorf("db: add part %x: %w", p.ID, err)
	}
	return nil
}

// packID is the pack a part names: nil for an object of its own.
func packID(p *Part) any {
	if !p.Packed() {
		return nil
	}
	return p.Pack[:]
}

// Part looks a part up by id.
func (d *DB) Part(id [32]byte) (Part, bool, error) {
	return loadPart(d.sql, id)
}

func loadPart(q querier, id [32]byte) (Part, bool, error) {
	p, err := scanPart(q.QueryRow(partSelect+"WHERE p.id = ?", id[:]))
	if errors.Is(err, sql.ErrNoRows) {
		return Part{}, false, nil
	}
	if err != nil {
		return Part{}, false, fmt.Errorf("db: part %x: %w", id, err)
	}
	return p, true, nil
}

// PartsSize returns the total size of all parts in the storage.
func (d *DB) PartsSize() (int64, error) {
	var size int64
	if err := d.sql.QueryRow("SELECT COALESCE(SUM(size), 0) FROM parts").Scan(&size); err != nil {
		return 0, fmt.Errorf("db: parts size: %w", err)
	}
	return size, nil
}

// PartCount returns the number of parts in the storage.
func (d *DB) PartCount() (int64, error) {
	var n int64
	if err := d.sql.QueryRow("SELECT COUNT(*) FROM parts").Scan(&n); err != nil {
		return 0, fmt.Errorf("db: part count: %w", err)
	}
	return n, nil
}

// ForEachPart calls fn for every part, in no particular order.
func (d *DB) ForEachPart(fn func(*Part) error) error {
	rows, err := d.sql.Query(partSelect)
	if err != nil {
		return fmt.Errorf("db: parts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanPart(rows)
		if err != nil {
			return fmt.Errorf("db: parts: %w", err)
		}
		if err := fn(&p); err != nil {
			return err
		}
	}
	return rows.Err()
}

// DeleteUnreferencedParts deletes the parts no version lists and returns
// them: parts of files whose storing failed or was cut short and that
// were not stored again. The caller removes their objects.
func (d *DB) DeleteUnreferencedParts() ([]Part, error) {
	var parts []Part
	err := d.inTx(func(tx *sql.Tx) error {
		var err error
		parts, err = queryParts(tx, partSelect+"WHERE NOT EXISTS (SELECT 1 FROM version_parts vp WHERE vp.part = p.n)")
		if err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM parts WHERE NOT EXISTS (SELECT 1 FROM version_parts vp WHERE vp.part = parts.n)")
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("db: delete unreferenced parts: %w", err)
	}
	return parts, nil
}

// SplitPart records the split of p into a and b, its halves as returned by
// p.Split: a and b are inserted with p's key, every version that lists p
// lists a and b in its place, and p is deleted. The caller has already split
// the object in the storage and deletes the old object afterwards (spec,
// section 9.1).
func (d *DB) SplitPart(p, a, b *Part) error {
	if whole := NewPart(PartKey{}, slices.Concat(a.Frames, b.Frames)); whole.ID != p.ID {
		return fmt.Errorf("db: split %x: %x and %x are not its halves", p.ID, a.ID, b.ID)
	}
	err := d.inTx(func(tx *sql.Tx) error {
		if _, ok, err := loadPart(tx, p.ID); err != nil {
			return err
		} else if !ok {
			return errors.New("not in the database")
		}
		versions, err := queryInt64s(tx, "SELECT DISTINCT version_id FROM version_parts WHERE part = (SELECT n FROM parts WHERE id = ?)", p.ID[:])
		if err != nil {
			return fmt.Errorf("versions: %w", err)
		}
		lists := map[int64][][32]byte{}
		for _, vid := range versions {
			if lists[vid], err = versionParts(tx, vid); err != nil {
				return err
			}
		}
		for _, h := range []*Part{a, b} {
			if err := addPart(tx, &Part{ID: h.ID, Key: p.Key, Size: h.Size, Frames: h.Frames,
				Pack: h.Pack, PackOffset: h.PackOffset, ZBest: h.ZBest}); err != nil {
				return err
			}
		}
		for _, vid := range versions {
			var ids [][32]byte
			for _, id := range lists[vid] {
				if id == p.ID {
					ids = append(ids, a.ID, b.ID)
				} else {
					ids = append(ids, id)
				}
			}
			if _, err := tx.Exec("DELETE FROM version_parts WHERE version_id = ?", vid); err != nil {
				return fmt.Errorf("version %d: %w", vid, err)
			}
			if err := insertVersionParts(tx, vid, ids); err != nil {
				return err
			}
		}
		res, err := tx.Exec("DELETE FROM parts WHERE id = ?", p.ID[:])
		return checkOne(res, err, "delete")
	})
	if err != nil {
		return fmt.Errorf("db: split %x: %w", p.ID, err)
	}
	return nil
}

// Keys of runs

// AddKey records the sealed key of a run and returns its number.
func (d *DB) AddKey(sealed []byte) (int64, error) {
	res, err := d.sql.Exec("INSERT INTO keys(sealed) VALUES (?)", sealed)
	if err != nil {
		return 0, fmt.Errorf("db: add a key: %w", err)
	}
	return res.LastInsertId()
}

// Key returns the sealed key of a run.
func (d *DB) Key(n int64) ([]byte, error) {
	var sealed []byte
	if err := d.sql.QueryRow("SELECT sealed FROM keys WHERE n = ?", n).Scan(&sealed); err != nil {
		return nil, fmt.Errorf("db: key %d: %w", n, err)
	}
	return sealed, nil
}

// Rekey is rekey's work on the database, in one transaction: every key of
// a run gets what reseal makes of it, and every part with a key of its own
// still sealed gets what wrap makes of that.
func (d *DB) Rekey(reseal func(n int64, sealed []byte) ([]byte, error), wrap func(id [32]byte, sealed []byte) (PartKey, error)) error {
	return d.inTx(func(tx *sql.Tx) error {
		type keyRow struct {
			n      int64
			sealed []byte
		}
		var keys []keyRow
		rows, err := tx.Query("SELECT n, sealed FROM keys")
		if err != nil {
			return fmt.Errorf("db: rekey: %w", err)
		}
		for rows.Next() {
			var k keyRow
			if err := rows.Scan(&k.n, &k.sealed); err != nil {
				rows.Close()
				return fmt.Errorf("db: rekey: %w", err)
			}
			keys = append(keys, k)
		}
		rows.Close()
		for _, k := range keys {
			sealed, err := reseal(k.n, k.sealed)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE keys SET sealed = ? WHERE n = ?", sealed, k.n); err != nil {
				return fmt.Errorf("db: rekey: key %d: %w", k.n, err)
			}
		}
		type partRow struct {
			id     [32]byte
			sealed []byte
		}
		var own []partRow
		rows, err = tx.Query("SELECT id, key_sealed FROM parts WHERE key_sealed IS NOT NULL")
		if err != nil {
			return fmt.Errorf("db: rekey: %w", err)
		}
		for rows.Next() {
			var idb []byte
			var r partRow
			if err := rows.Scan(&idb, &r.sealed); err != nil {
				rows.Close()
				return fmt.Errorf("db: rekey: %w", err)
			}
			if r.id, err = partID(idb); err != nil {
				rows.Close()
				return fmt.Errorf("db: rekey: %w", err)
			}
			own = append(own, r)
		}
		rows.Close()
		for _, r := range own {
			k, err := wrap(r.id, r.sealed)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE parts SET key = ?, seq = ?, wrapped = ?, key_sealed = NULL WHERE id = ?", k.Run, k.Seq, k.Wrapped, r.id[:]); err != nil {
				return fmt.Errorf("db: rekey: part %x: %w", r.id, err)
			}
		}
		return nil
	})
}

// Packs

// Pack is an object holding small parts one after another.
type Pack struct {
	ID   [32]byte
	Size int64 // of the object: its parts and what freed parts left
}

// PackOf is the id of a pack of these parts, in this order.
func PackOf(ids [][32]byte) [32]byte {
	h := sha256.New()
	for _, id := range ids {
		h.Write(id[:])
	}
	return [32]byte(h.Sum(nil))
}

// AddPack records a pack that has gone to the storage and its parts:
// new ones are inserted, those already in the database move into it, and
// the pack they were in, if any, is gone. Each part has Pack and
// PackOffset set.
func (d *DB) AddPack(k Pack, parts []Part, old *[32]byte) error {
	err := d.inTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO packs(id, size) VALUES (?, ?)", k.ID[:], k.Size); err != nil {
			return err
		}
		for i := range parts {
			p := &parts[i]
			if p.Pack != k.ID {
				return fmt.Errorf("part %x is of pack %x", p.ID, p.Pack)
			}
			res, err := tx.Exec("UPDATE parts SET pack = (SELECT n FROM packs WHERE id = ?), pack_offset = ? WHERE id = ?", k.ID[:], p.PackOffset, p.ID[:])
			if err != nil {
				return fmt.Errorf("part %x: %w", p.ID, err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				if err := addPart(tx, p); err != nil {
					return err
				}
			}
		}
		if old != nil {
			if _, err := tx.Exec("DELETE FROM packs WHERE id = ?", old[:]); err != nil {
				return fmt.Errorf("drop pack %x: %w", *old, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("db: add pack %x: %w", k.ID, err)
	}
	return nil
}

// DeletePack forgets a pack; its parts must be gone or moved.
func (d *DB) DeletePack(id [32]byte) error {
	if _, err := d.sql.Exec("DELETE FROM packs WHERE id = ?", id[:]); err != nil {
		return fmt.Errorf("db: delete pack %x: %w", id, err)
	}
	return nil
}

// Packs returns every pack.
func (d *DB) Packs() ([]Pack, error) {
	return queryPacks(d.sql, "SELECT id, size FROM packs")
}

// GarbagePacks returns the packs whose parts take less than (1 - share)
// of them, emptiest first.
func (d *DB) GarbagePacks(share float64) ([]Pack, error) {
	return queryPacks(d.sql, `
SELECT k.id, k.size FROM packs k LEFT JOIN parts p ON p.pack = k.n
GROUP BY k.n HAVING COALESCE(SUM(p.size), 0) < k.size * (1 - ?)
ORDER BY COALESCE(SUM(p.size), 0) * 1.0 / k.size`, share)
}

func queryPacks(q querier, query string, args ...any) ([]Pack, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: packs: %w", err)
	}
	defer rows.Close()
	var out []Pack
	for rows.Next() {
		var id []byte
		var k Pack
		if err := rows.Scan(&id, &k.Size); err != nil {
			return nil, fmt.Errorf("db: packs: %w", err)
		}
		if k.ID, err = partID(id); err != nil {
			return nil, fmt.Errorf("db: packs: %w", err)
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// PackParts returns the parts in a pack, by their offset.
func (d *DB) PackParts(id [32]byte) ([]Part, error) {
	return queryParts(d.sql, partSelect+"WHERE p.pack = (SELECT n FROM packs WHERE id = ?) ORDER BY p.pack_offset", id[:])
}

// SmallParts returns the parts that versions list, objects of their own
// smaller than size, roughly in the order of the tree: by the first file
// listing each.
func (d *DB) SmallParts(size int64) ([]Part, error) {
	return queryParts(d.sql, partSelect+`
JOIN version_parts vp ON vp.part = p.n JOIN versions v ON v.id = vp.version_id
WHERE p.pack IS NULL AND p.size < ?
GROUP BY p.n ORDER BY MIN(v.file_id), p.n`, size)
}

func queryParts(q querier, query string, args ...any) ([]Part, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: parts: %w", err)
	}
	defer rows.Close()
	var out []Part
	for rows.Next() {
		p, err := scanPart(rows)
		if err != nil {
			return nil, fmt.Errorf("db: parts: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ReplacePart puts p in the place of old in every version and drops old,
// in one transaction: old and p have the same plaintext, p compressed
// better. p takes old's group_seq.
func (d *DB) ReplacePart(old, p *Part) error {
	if len(old.Frames) != len(p.Frames) {
		return fmt.Errorf("db: replace part %x with %x: %d frames for %d", old.ID, p.ID, len(p.Frames), len(old.Frames))
	}
	for i := range p.Frames {
		if p.Frames[i].MAC != old.Frames[i].MAC {
			return fmt.Errorf("db: replace part %x with %x: frame %d has another plaintext", old.ID, p.ID, i)
		}
	}
	err := d.inTx(func(tx *sql.Tx) error {
		np := *p
		np.GroupSeq = old.GroupSeq
		if err := addPart(tx, &np); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE version_parts SET part = (SELECT n FROM parts WHERE id = ?) WHERE part = (SELECT n FROM parts WHERE id = ?)", p.ID[:], old.ID[:]); err != nil {
			return err
		}
		res, err := tx.Exec("DELETE FROM parts WHERE id = ?", old.ID[:])
		return checkOne(res, err, "delete")
	})
	if err != nil {
		return fmt.Errorf("db: replace part %x with %x: %w", old.ID, p.ID, err)
	}
	return nil
}

// SetZBest marks a part as compressed as well as it gets.
func (d *DB) SetZBest(id [32]byte) error {
	res, err := d.sql.Exec("UPDATE parts SET zbest = 1 WHERE id = ?", id[:])
	return checkOne(res, err, fmt.Sprintf("db: mark part %x compressed at best", id))
}

// PruneKeys deletes the keys of runs no part derives from: those of runs
// that wrote nothing.
func (d *DB) PruneKeys() error {
	if _, err := d.sql.Exec("DELETE FROM keys WHERE n NOT IN (SELECT key FROM parts WHERE key IS NOT NULL)"); err != nil {
		return fmt.Errorf("db: prune keys: %w", err)
	}
	return nil
}
