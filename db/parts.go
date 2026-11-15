package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"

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
	KeySealed  []byte   // key of the frames, sealed to enc_pub
	Size       int64    // bytes in the storage, derived from Frames
	Frames     []Frame
	GroupSeq   int64    // see RecountGroupSeq, 0 until the first recount
	Pack       [32]byte // the pack holding it, zero for an object of its own
	PackOffset int64    // where it starts in the pack
	ZBest      bool     // compressed as spec section 5.1 says: nothing to gain by compressing it again
}

// Packed tells whether the part lies in a pack.
func (p *Part) Packed() bool { return p.Pack != [32]byte{} }

// NewPart builds a part from its frames, computing ID and Size.
func NewPart(keySealed []byte, frames []Frame) Part {
	hashes := make([][16]byte, len(frames))
	var size int64
	for i, f := range frames {
		hashes[i] = f.CipherHash
		size += part.HeaderLen + int64(f.BodyLen)
	}
	return Part{ID: part.ID(hashes), KeySealed: keySealed, Size: size, Frames: frames}
}

// Split cuts p before frame k into a, frames 0..k-1, and b, frames k and
// on, both with p's key, and returns the byte offset of the cut in the
// storage object. Nothing is written: see DB.SplitPart.
func (p *Part) Split(k int) (a, b Part, offset int64, err error) {
	if k < 1 || k >= len(p.Frames) {
		return a, b, 0, fmt.Errorf("db: split %x before frame %d: want 1..%d", p.ID, k, len(p.Frames)-1)
	}
	a = NewPart(p.KeySealed, slices.Clone(p.Frames[:k]))
	b = NewPart(p.KeySealed, slices.Clone(p.Frames[k:]))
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

const partCols = "id, key_sealed, size, frames, group_seq, pack, pack_offset, zbest"

func scanPart(r scanner) (Part, error) {
	var p Part
	var id, frames, pack []byte
	if err := r.Scan(&id, &p.KeySealed, &p.Size, &frames, &p.GroupSeq, &pack, &p.PackOffset, &p.ZBest); err != nil {
		return p, err
	}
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

// AddPart inserts a new part.
func (d *DB) AddPart(p *Part) error {
	return addPart(d.sql, p)
}

func addPart(q querier, p *Part) error {
	if _, err := q.Exec("INSERT INTO parts("+partCols+") VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		p.ID[:], p.KeySealed, p.Size, packFrames(p.Frames), p.GroupSeq, packID(p), p.PackOffset, p.ZBest); err != nil {
		return fmt.Errorf("db: add part %x: %w", p.ID, err)
	}
	return nil
}

// Part looks a part up by id.
func (d *DB) Part(id [32]byte) (Part, bool, error) {
	return loadPart(d.sql, id)
}

func loadPart(q querier, id [32]byte) (Part, bool, error) {
	p, err := scanPart(q.QueryRow("SELECT "+partCols+" FROM parts WHERE id = ?", id[:]))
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

// ForEachPart calls fn for every part in no particular order and stops at
// the first error, which it returns. fn must not use d.
func (d *DB) ForEachPart(fn func(*Part) error) error {
	rows, err := d.sql.Query("SELECT " + partCols + " FROM parts")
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
	const unreferenced = " FROM parts WHERE NOT EXISTS (SELECT 1 FROM version_parts vp WHERE vp.part_id = parts.id)"
	tx, err := d.sql.Begin()
	if err != nil {
		return nil, fmt.Errorf("db: unreferenced parts: %w", err)
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT " + partCols + unreferenced)
	if err != nil {
		return nil, fmt.Errorf("db: unreferenced parts: %w", err)
	}
	var parts []Part
	for rows.Next() {
		p, err := scanPart(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("db: unreferenced parts: %w", err)
		}
		parts = append(parts, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: unreferenced parts: %w", err)
	}
	if _, err := tx.Exec("DELETE" + unreferenced); err != nil {
		return nil, fmt.Errorf("db: delete unreferenced parts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("db: delete unreferenced parts: %w", err)
	}
	return parts, nil
}

// ResealParts replaces the sealed key of every part with what reseal
// makes of it, in one transaction: rekey's work on the database.
func (d *DB) ResealParts(reseal func(id [32]byte, keySealed []byte) ([]byte, error)) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return fmt.Errorf("db: reseal parts: %w", err)
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT id, key_sealed FROM parts")
	if err != nil {
		return fmt.Errorf("db: reseal parts: %w", err)
	}
	defer rows.Close()
	type update struct {
		id     [32]byte
		sealed []byte
	}
	var updates []update
	for rows.Next() {
		var idb, sealed []byte
		if err := rows.Scan(&idb, &sealed); err != nil {
			return fmt.Errorf("db: reseal parts: %w", err)
		}
		id, err := partID(idb)
		if err != nil {
			return fmt.Errorf("db: reseal parts: %w", err)
		}
		if sealed, err = reseal(id, sealed); err != nil {
			return err
		}
		updates = append(updates, update{id, sealed})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("db: reseal parts: %w", err)
	}
	rows.Close()
	for _, u := range updates {
		res, err := tx.Exec("UPDATE parts SET key_sealed = ? WHERE id = ?", u.sealed, u.id[:])
		if err := checkOne(res, err, fmt.Sprintf("db: reseal part %x", u.id)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: reseal parts: %w", err)
	}
	return nil
}

// SplitPart records the split of p into a and b, its halves as returned by
// p.Split: a and b are inserted with p's key, every version that lists p
// lists a and b in its place, and p is deleted. The caller has already split
// the object in the storage and deletes the old object afterwards (spec,
// section 9.1).
func (d *DB) SplitPart(p, a, b *Part) error {
	if whole := NewPart(nil, slices.Concat(a.Frames, b.Frames)); whole.ID != p.ID {
		return fmt.Errorf("db: split %x: %x and %x are not its halves", p.ID, a.ID, b.ID)
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return fmt.Errorf("db: split %x: %w", p.ID, err)
	}
	defer tx.Rollback()
	res, err := tx.Exec("DELETE FROM parts WHERE id = ?", p.ID[:])
	if err := checkOne(res, err, fmt.Sprintf("db: split %x: delete", p.ID)); err != nil {
		return err
	}
	for _, h := range []*Part{a, b} {
		if err := addPart(tx, &Part{ID: h.ID, KeySealed: p.KeySealed, Size: h.Size, Frames: h.Frames,
			Pack: h.Pack, PackOffset: h.PackOffset, ZBest: h.ZBest}); err != nil {
			return err
		}
	}
	versions, err := queryInt64s(tx, "SELECT DISTINCT version_id FROM version_parts WHERE part_id = ?", p.ID[:])
	if err != nil {
		return fmt.Errorf("db: split %x: versions: %w", p.ID, err)
	}
	for _, vid := range versions {
		old, err := versionParts(tx, vid)
		if err != nil {
			return err
		}
		var ids [][32]byte
		for _, id := range old {
			if id == p.ID {
				ids = append(ids, a.ID, b.ID)
			} else {
				ids = append(ids, id)
			}
		}
		if _, err := tx.Exec("DELETE FROM version_parts WHERE version_id = ?", vid); err != nil {
			return fmt.Errorf("db: split %x: version %d: %w", p.ID, vid, err)
		}
		if err := insertVersionParts(tx, vid, ids); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: split %x: %w", p.ID, err)
	}
	return nil
}

// packID is the pack column of a part: NULL for an object of its own.
func packID(p *Part) any {
	if !p.Packed() {
		return nil
	}
	return p.Pack[:]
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
	tx, err := d.sql.Begin()
	if err != nil {
		return fmt.Errorf("db: add pack %x: %w", k.ID, err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO packs(id, size) VALUES (?, ?)", k.ID[:], k.Size); err != nil {
		return fmt.Errorf("db: add pack %x: %w", k.ID, err)
	}
	for i := range parts {
		p := &parts[i]
		if p.Pack != k.ID {
			return fmt.Errorf("db: add pack %x: part %x is of pack %x", k.ID, p.ID, p.Pack)
		}
		res, err := tx.Exec("UPDATE parts SET pack = ?, pack_offset = ? WHERE id = ?", p.Pack[:], p.PackOffset, p.ID[:])
		if err != nil {
			return fmt.Errorf("db: add pack %x: part %x: %w", k.ID, p.ID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if err := addPart(tx, p); err != nil {
				return err
			}
		}
	}
	if old != nil {
		if _, err := tx.Exec("DELETE FROM packs WHERE id = ?", old[:]); err != nil {
			return fmt.Errorf("db: add pack %x: drop pack %x: %w", k.ID, *old, err)
		}
	}
	if err := tx.Commit(); err != nil {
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
SELECT k.id, k.size FROM packs k LEFT JOIN parts p ON p.pack = k.id
GROUP BY k.id HAVING COALESCE(SUM(p.size), 0) < k.size * (1 - ?)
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
	return queryParts(d.sql, "SELECT "+partCols+" FROM parts WHERE pack = ? ORDER BY pack_offset", id[:])
}

// SmallParts returns the parts that versions list, objects of their own
// smaller than size, roughly in the order of the tree: by the first file
// listing each.
func (d *DB) SmallParts(size int64) ([]Part, error) {
	return queryParts(d.sql, `
SELECT `+prefixed("p.", partCols)+` FROM parts p
JOIN version_parts vp ON vp.part_id = p.id JOIN versions v ON v.id = vp.version_id
WHERE p.pack IS NULL AND p.size < ?
GROUP BY p.id ORDER BY MIN(v.file_id), p.id`, size)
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

// prefixed qualifies a list of columns with a table alias.
func prefixed(alias, cols string) string {
	fs := strings.Split(cols, ", ")
	for i := range fs {
		fs[i] = alias + fs[i]
	}
	return strings.Join(fs, ", ")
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
	tx, err := d.sql.Begin()
	if err != nil {
		return fmt.Errorf("db: replace part %x: %w", old.ID, err)
	}
	defer tx.Rollback()
	np := *p
	np.GroupSeq = old.GroupSeq
	if err := addPart(tx, &np); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE version_parts SET part_id = ? WHERE part_id = ?", p.ID[:], old.ID[:]); err != nil {
		return fmt.Errorf("db: replace part %x with %x: %w", old.ID, p.ID, err)
	}
	res, err := tx.Exec("DELETE FROM parts WHERE id = ?", old.ID[:])
	if err := checkOne(res, err, fmt.Sprintf("db: replace part %x: delete", old.ID)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: replace part %x: %w", old.ID, err)
	}
	return nil
}

// SetZBest marks a part as compressed as well as it gets.
func (d *DB) SetZBest(id [32]byte) error {
	res, err := d.sql.Exec("UPDATE parts SET zbest = 1 WHERE id = ?", id[:])
	return checkOne(res, err, fmt.Sprintf("db: mark part %x compressed at best", id))
}
