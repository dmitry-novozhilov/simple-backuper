// Package db is the backup database: which files exist, which versions they
// had in which backups and which storage parts hold their content. The only
// durable copy lives in the storage as a compressed dump (spec, section 6);
// a command loads it into a local SQLite file for its duration and uploads a
// new dump at the end.
//
// The structure is open. Names, symlink targets, owner names and part keys
// are stored encrypted by the caller; everything else is plain.
package db

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

// schemaVersion is kept in PRAGMA user_version. Version 2 added blobs,
// version 3 packs and the columns of upkeep (spec, section 13.4).
const schemaVersion = 3

const schema = `
CREATE TABLE backups(
	n        INTEGER PRIMARY KEY,
	name     TEXT NOT NULL,
	started  TEXT NOT NULL,  -- YYYY-MM-DD HH:MM:SS, local time
	finished TEXT            -- NULL while the backup runs or after a crash
);
CREATE TABLE files(
	id        INTEGER PRIMARY KEY,
	parent_id INTEGER NOT NULL,  -- 0 for top-level entries
	name      BLOB NOT NULL,     -- encrypted
	priority  INTEGER NOT NULL
);
CREATE UNIQUE INDEX files_parent_name ON files(parent_id, name);
CREATE TABLE versions(
	id      INTEGER PRIMARY KEY,
	file_id INTEGER NOT NULL,
	first_n INTEGER NOT NULL,  -- backups first_n..last_n hold this version
	last_n  INTEGER NOT NULL,
	mode    INTEGER NOT NULL,
	uid     INTEGER NOT NULL,
	gid     INTEGER NOT NULL,
	user    BLOB,              -- encrypted owner name
	grp     BLOB,              -- encrypted group name
	size    INTEGER NOT NULL,
	mtime   INTEGER NOT NULL,  -- unix nanoseconds
	symlink BLOB               -- encrypted target, NULL unless a symlink
);
CREATE INDEX versions_file ON versions(file_id, last_n);
CREATE TABLE version_parts(
	version_id INTEGER NOT NULL,
	pos        INTEGER NOT NULL,  -- order of the part within the file
	part_id    BLOB NOT NULL,
	PRIMARY KEY(version_id, pos)
) WITHOUT ROWID;
CREATE INDEX version_parts_part ON version_parts(part_id);
CREATE TABLE parts(
	id         BLOB PRIMARY KEY,           -- part.ID, 32 bytes
	key_sealed BLOB NOT NULL,              -- part key sealed to enc_pub
	size       INTEGER NOT NULL,           -- bytes in the storage
	frames     BLOB NOT NULL,              -- packed Frame records
	group_seq  INTEGER NOT NULL DEFAULT 0  -- see RecountGroupSeq, 0 until the first recount
) WITHOUT ROWID;
` + blobsSchema + packsSchema

// blobsSchema holds what the host keeps for itself, encrypted by it, such
// as the compression statistics.
const blobsSchema = `
CREATE TABLE blobs(
	name  TEXT PRIMARY KEY,
	value BLOB NOT NULL
);
`

// packsSchema holds the packs of small parts, where in a pack a part is,
// whether a part needs compressing again, and since when a file has been
// left out by the config.
const packsSchema = `
CREATE TABLE packs(
	id   BLOB PRIMARY KEY,  -- SHA-256 of the ids of its parts in order
	size INTEGER NOT NULL   -- bytes of the object, freed parts included
) WITHOUT ROWID;
ALTER TABLE parts ADD COLUMN pack BLOB;                             -- NULL: an object of its own
ALTER TABLE parts ADD COLUMN pack_offset INTEGER NOT NULL DEFAULT 0;
ALTER TABLE parts ADD COLUMN zbest INTEGER NOT NULL DEFAULT 0;      -- 1: compressed as spec 5.1 says
CREATE INDEX parts_pack ON parts(pack) WHERE pack IS NOT NULL;
ALTER TABLE files ADD COLUMN excluded_since TEXT;                  -- YYYY-MM-DD HH:MM:SS since the config gives priority 0
`

// upgrades[v] takes the schema from version v to v+1.
var upgrades = map[int]string{1: blobsSchema, 2: packsSchema}

// DB is an open database. Use it from one goroutine at a time.
type DB struct {
	sql  *sql.DB
	path string
}

// querier is what *sql.DB and *sql.Tx have in common.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// scanner is what *sql.Row and *sql.Rows have in common.
type scanner interface {
	Scan(dest ...any) error
}

// Open opens the SQLite file at path, creating it with the schema if it is
// empty. The file is a working copy: journaling and fsync are off, a crash
// is recovered by loading the dump from the storage again.
func Open(path string) (*DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("db: open %s: %w", path, err)
	}
	u := url.URL{Scheme: "file", Path: abs, RawQuery: "_pragma=journal_mode(MEMORY)&_pragma=synchronous(OFF)"}
	s, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("db: open %s: %w", path, err)
	}
	// One connection: pragmas and temp tables are per connection, and the
	// methods below mix transactions with plain statements.
	s.SetMaxOpenConns(1)
	var v int
	if err := s.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		s.Close()
		return nil, fmt.Errorf("db: open %s: %w", path, err)
	}
	switch {
	case v == schemaVersion:
	case v >= 1 && v < schemaVersion:
		for ; v < schemaVersion; v++ {
			if _, err := s.Exec(upgrades[v] + fmt.Sprintf("PRAGMA user_version = %d;", v+1)); err != nil {
				s.Close()
				return nil, fmt.Errorf("db: upgrade the schema of %s from %d to %d: %w", path, v, v+1, err)
			}
		}
	case v == 0:
		if _, err := s.Exec(schema + fmt.Sprintf("PRAGMA user_version = %d;", schemaVersion)); err != nil {
			s.Close()
			return nil, fmt.Errorf("db: create schema in %s: %w", path, err)
		}
	default:
		s.Close()
		return nil, fmt.Errorf("db: open %s: schema version %d, this build supports %d", path, v, schemaVersion)
	}
	return &DB{sql: s, path: abs}, nil
}

// Close closes the database. The file stays as a cache.
func (d *DB) Close() error { return d.sql.Close() }

// Dump writes a compact zstd-compressed copy of the database to w. The copy
// is what goes to the storage after a signature is appended by the caller.
func (d *DB) Dump(w io.Writer) error {
	tmp := d.path + ".dump"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("db: dump: %w", err)
	}
	if _, err := d.sql.Exec("VACUUM INTO ?", tmp); err != nil {
		return fmt.Errorf("db: dump into %s: %w", tmp, err)
	}
	defer os.Remove(tmp)
	f, err := os.Open(tmp)
	if err != nil {
		return fmt.Errorf("db: dump: %w", err)
	}
	defer f.Close()
	enc, err := zstd.NewWriter(w)
	if err != nil {
		return fmt.Errorf("db: dump: %w", err)
	}
	if _, err := io.Copy(enc, f); err != nil {
		enc.Close()
		return fmt.Errorf("db: dump: %w", err)
	}
	return enc.Close()
}

// Load writes the dump read from r to path, replacing any file there, and
// opens it.
func Load(r io.Reader, path string) (*DB, error) {
	dec, err := zstd.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("db: load into %s: %w", path, err)
	}
	defer dec.Close()
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("db: load: %w", err)
	}
	if _, err := io.Copy(f, dec); err != nil {
		f.Close()
		return nil, fmt.Errorf("db: load into %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("db: load: %w", err)
	}
	return Open(path)
}

// Backups

// Backup is a run of the backup command.
type Backup struct {
	N        int64
	Name     string
	Started  string // YYYY-MM-DD HH:MM:SS, local time
	Finished string // empty while the backup runs
}

// AddBackup records the start of a backup and returns its number: one more
// than the previous one.
func (d *DB) AddBackup(name, started string) (int64, error) {
	res, err := d.sql.Exec("INSERT INTO backups(name, started) VALUES (?, ?)", name, started)
	if err != nil {
		return 0, fmt.Errorf("db: add backup %q: %w", name, err)
	}
	n, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("db: add backup %q: %w", name, err)
	}
	return n, nil
}

// FinishBackup records the end of backup n.
func (d *DB) FinishBackup(n int64, finished string) error {
	res, err := d.sql.Exec("UPDATE backups SET finished = ? WHERE n = ?", finished, n)
	return checkOne(res, err, fmt.Sprintf("db: finish backup %d", n))
}

// Backups lists all backups in order.
func (d *DB) Backups() ([]Backup, error) {
	rows, err := d.sql.Query("SELECT n, name, started, COALESCE(finished, '') FROM backups ORDER BY n")
	if err != nil {
		return nil, fmt.Errorf("db: backups: %w", err)
	}
	defer rows.Close()
	var bs []Backup
	for rows.Next() {
		var b Backup
		if err := rows.Scan(&b.N, &b.Name, &b.Started, &b.Finished); err != nil {
			return nil, fmt.Errorf("db: backups: %w", err)
		}
		bs = append(bs, b)
	}
	return bs, rows.Err()
}

// LastN returns the number of the newest backup, 0 if there is none.
func (d *DB) LastN() (int64, error) {
	var n int64
	if err := d.sql.QueryRow("SELECT COALESCE(MAX(n), 0) FROM backups").Scan(&n); err != nil {
		return 0, fmt.Errorf("db: last backup: %w", err)
	}
	return n, nil
}

// Files

// File is a path in the host's file system: a regular file, a directory or
// a symlink. The row stays after all its versions are deleted, because
// descendants of a higher priority may still need the path.
type File struct {
	ID       int64
	ParentID int64  // 0 for top-level entries
	Name     []byte // encrypted
	Priority int
}

const fileCols = "id, parent_id, name, priority"

func scanFile(r scanner) (File, error) {
	var f File
	err := r.Scan(&f.ID, &f.ParentID, &f.Name, &f.Priority)
	return f, err
}

// File looks a file up by its parent and encrypted name.
func (d *DB) File(parentID int64, name []byte) (File, bool, error) {
	f, err := scanFile(d.sql.QueryRow("SELECT "+fileCols+" FROM files WHERE parent_id = ? AND name = ?", parentID, name))
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, false, nil
	}
	if err != nil {
		return File{}, false, fmt.Errorf("db: file %s in %d: %w", short(name), parentID, err)
	}
	return f, true, nil
}

// FileByID looks a file up by id.
func (d *DB) FileByID(id int64) (File, bool, error) {
	f, err := scanFile(d.sql.QueryRow("SELECT "+fileCols+" FROM files WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, false, nil
	}
	if err != nil {
		return File{}, false, fmt.Errorf("db: file %d: %w", id, err)
	}
	return f, true, nil
}

// AddFile inserts a file and returns its id. The name must be new within
// the parent.
func (d *DB) AddFile(parentID int64, name []byte, priority int) (int64, error) {
	res, err := d.sql.Exec("INSERT INTO files(parent_id, name, priority) VALUES (?, ?, ?)", parentID, name, priority)
	if err != nil {
		return 0, fmt.Errorf("db: add file %s in %d: %w", short(name), parentID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("db: add file %s in %d: %w", short(name), parentID, err)
	}
	return id, nil
}

// SetPriority updates the priority of a file.
func (d *DB) SetPriority(id int64, priority int) error {
	res, err := d.sql.Exec("UPDATE files SET priority = ? WHERE id = ?", priority, id)
	return checkOne(res, err, fmt.Sprintf("db: set priority of file %d", id))
}

// AllFiles returns every file of the database, in no particular order.
func (d *DB) AllFiles() ([]File, error) {
	rows, err := d.sql.Query("SELECT " + fileCols + " FROM files")
	if err != nil {
		return nil, fmt.Errorf("db: all files: %w", err)
	}
	defer rows.Close()
	var fs []File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, fmt.Errorf("db: all files: %w", err)
		}
		fs = append(fs, f)
	}
	return fs, rows.Err()
}

// SetPriorities updates the priorities of many files at once: file id to
// its new priority.
func (d *DB) SetPriorities(priorities map[int64]int) error {
	if len(priorities) == 0 {
		return nil
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return fmt.Errorf("db: set priorities: %w", err)
	}
	defer tx.Rollback()
	st, err := tx.Prepare("UPDATE files SET priority = ? WHERE id = ?")
	if err != nil {
		return fmt.Errorf("db: set priorities: %w", err)
	}
	defer st.Close()
	for id, p := range priorities {
		res, err := st.Exec(p, id)
		if err := checkOne(res, err, fmt.Sprintf("db: set priority of file %d", id)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Children lists the files directly under a parent, 0 for the top level.
func (d *DB) Children(parentID int64) ([]File, error) {
	rows, err := d.sql.Query("SELECT "+fileCols+" FROM files WHERE parent_id = ? ORDER BY id", parentID)
	if err != nil {
		return nil, fmt.Errorf("db: children of %d: %w", parentID, err)
	}
	defer rows.Close()
	var fs []File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, fmt.Errorf("db: children of %d: %w", parentID, err)
		}
		fs = append(fs, f)
	}
	return fs, rows.Err()
}

// Versions

// Version is the state of a file over a range of backups: its stat and,
// for a regular file, the ordered list of parts holding its content.
type Version struct {
	ID      int64
	FileID  int64
	FirstN  int64 // backups FirstN..LastN hold this version
	LastN   int64
	Mode    uint32 // st_mode of stat(2)
	UID     uint32
	GID     uint32
	User    []byte // encrypted owner name, nil if unknown
	Grp     []byte // encrypted group name, nil if unknown
	Size    int64
	Mtime   int64  // unix nanoseconds
	Symlink []byte // encrypted target, nil unless a symlink
}

const versionCols = "id, file_id, first_n, last_n, mode, uid, gid, user, grp, size, mtime, symlink"

func scanVersion(r scanner) (Version, error) {
	var v Version
	err := r.Scan(&v.ID, &v.FileID, &v.FirstN, &v.LastN, &v.Mode, &v.UID, &v.GID, &v.User, &v.Grp, &v.Size, &v.Mtime, &v.Symlink)
	return v, err
}

// AddVersion inserts v with its ordered list of parts and sets v.ID.
func (d *DB) AddVersion(v *Version, parts [][32]byte) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return fmt.Errorf("db: add version of file %d: %w", v.FileID, err)
	}
	defer tx.Rollback()
	res, err := tx.Exec("INSERT INTO versions(file_id, first_n, last_n, mode, uid, gid, user, grp, size, mtime, symlink) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		v.FileID, v.FirstN, v.LastN, v.Mode, v.UID, v.GID, v.User, v.Grp, v.Size, v.Mtime, v.Symlink)
	if err != nil {
		return fmt.Errorf("db: add version of file %d: %w", v.FileID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("db: add version of file %d: %w", v.FileID, err)
	}
	if err := insertVersionParts(tx, id, parts); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: add version of file %d: %w", v.FileID, err)
	}
	v.ID = id
	return nil
}

func insertVersionParts(q querier, versionID int64, parts [][32]byte) error {
	for pos, p := range parts {
		if _, err := q.Exec("INSERT INTO version_parts(version_id, pos, part_id) VALUES (?, ?, ?)", versionID, pos, p[:]); err != nil {
			return fmt.Errorf("db: version %d part %d %x: %w", versionID, pos, p, err)
		}
	}
	return nil
}

// ExtendVersion sets the last backup of a version: n records that backup
// n holds it unchanged, n-1 takes that back.
func (d *DB) ExtendVersion(id, n int64) error {
	res, err := d.sql.Exec("UPDATE versions SET last_n = ? WHERE id = ?", n, id)
	return checkOne(res, err, fmt.Sprintf("db: extend version %d to backup %d", id, n))
}

// LatestVersion returns the version of a file with the highest last_n.
func (d *DB) LatestVersion(fileID int64) (Version, bool, error) {
	return d.version(fmt.Sprintf("of file %d", fileID), "file_id = ? ORDER BY last_n DESC LIMIT 1", fileID)
}

// VersionAt returns the version a file had in backup n.
func (d *DB) VersionAt(fileID, n int64) (Version, bool, error) {
	return d.version(fmt.Sprintf("of file %d in backup %d", fileID, n), "file_id = ? AND first_n <= ? AND last_n >= ?", fileID, n, n)
}

func (d *DB) version(what, where string, args ...any) (Version, bool, error) {
	v, err := scanVersion(d.sql.QueryRow("SELECT "+versionCols+" FROM versions WHERE "+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Version{}, false, nil
	}
	if err != nil {
		return Version{}, false, fmt.Errorf("db: version %s: %w", what, err)
	}
	return v, true, nil
}

// Versions lists the versions of a file, oldest first.
func (d *DB) Versions(fileID int64) ([]Version, error) {
	return d.versionsWhere(fmt.Sprintf("of file %d", fileID), "file_id = ? ORDER BY first_n", fileID)
}

// versionsWhere returns the versions a WHERE clause selects; what says
// which in errors.
func (d *DB) versionsWhere(what, where string, args ...any) ([]Version, error) {
	rows, err := d.sql.Query("SELECT "+versionCols+" FROM versions WHERE "+where, args...)
	if err != nil {
		return nil, fmt.Errorf("db: versions %s: %w", what, err)
	}
	defer rows.Close()
	var vs []Version
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, fmt.Errorf("db: versions %s: %w", what, err)
		}
		vs = append(vs, v)
	}
	return vs, rows.Err()
}

// VersionByID looks a version up by id.
func (d *DB) VersionByID(id int64) (Version, bool, error) {
	return d.version(fmt.Sprintf("%d", id), "id = ?", id)
}

// VersionsWithPart returns the ids of the versions listing a part.
func (d *DB) VersionsWithPart(id [32]byte) ([]int64, error) {
	ids, err := queryInt64s(d.sql, "SELECT DISTINCT version_id FROM version_parts WHERE part_id = ? ORDER BY version_id", id[:])
	if err != nil {
		return nil, fmt.Errorf("db: versions with part %x: %w", id, err)
	}
	return ids, nil
}

// VersionParts returns the ids of the parts of a version in order.
func (d *DB) VersionParts(versionID int64) ([][32]byte, error) {
	return versionParts(d.sql, versionID)
}

func versionParts(q querier, versionID int64) ([][32]byte, error) {
	ids, err := queryPartIDs(q, "SELECT part_id FROM version_parts WHERE version_id = ? ORDER BY pos", versionID)
	if err != nil {
		return nil, fmt.Errorf("db: parts of version %d: %w", versionID, err)
	}
	return ids, nil
}

// Value order (spec, section 8)

// valuedSQL lists every version with the keys of its value: the priority of
// its file and its weight, rank × stored size, where rank = n - last_n + 1
// and ?1 is n. Directories and symlinks have no parts and weigh 0.
const valuedSQL = `
SELECT v.id AS id, f.priority AS priority, (?1 - v.last_n + 1) * COALESCE(s.size, 0) AS weight
FROM versions v
JOIN files f ON f.id = v.file_id
LEFT JOIN (
	SELECT vp.version_id, SUM(p.size) AS size
	FROM version_parts vp JOIN parts p ON p.id = vp.part_id
	GROUP BY vp.version_id
) s ON s.version_id = v.id`

// valueOrder sorts from the most valuable version to the least.
const valueOrder = "priority DESC, weight ASC, id ASC"

// VersionsByValue returns the ids of all versions from the most valuable to
// the least: higher priority first, then lower rank × stored size, then
// lower id. Ranks are relative to backup n, which must not be older than
// any version. Deletion for space takes versions from the end of this list.
func (d *DB) VersionsByValue(n int64) ([]int64, error) {
	if err := d.checkRankBase(n); err != nil {
		return nil, err
	}
	ids, err := queryInt64s(d.sql, "SELECT id FROM ("+valuedSQL+") ORDER BY "+valueOrder, n)
	if err != nil {
		return nil, fmt.Errorf("db: versions by value: %w", err)
	}
	return ids, nil
}

// RecountGroupSeq stores in every part the position, counted from 1, that
// the most valuable version referencing it has in the value order: the
// version whose deletion frees the part. A replica takes parts by ascending
// group_seq. Parts no version references get 0.
func (d *DB) RecountGroupSeq(n int64) error {
	if err := d.checkRankBase(n); err != nil {
		return err
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return fmt.Errorf("db: recount group_seq: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("CREATE TEMP TABLE vseq(version_id INTEGER PRIMARY KEY, seq INTEGER NOT NULL)"); err != nil {
		return fmt.Errorf("db: recount group_seq: %w", err)
	}
	if _, err := tx.Exec("INSERT INTO vseq SELECT id, ROW_NUMBER() OVER (ORDER BY "+valueOrder+") FROM ("+valuedSQL+")", n); err != nil {
		return fmt.Errorf("db: recount group_seq: %w", err)
	}
	if _, err := tx.Exec("UPDATE parts SET group_seq = COALESCE((SELECT MIN(s.seq) FROM version_parts vp JOIN vseq s ON s.version_id = vp.version_id WHERE vp.part_id = parts.id), 0)"); err != nil {
		return fmt.Errorf("db: recount group_seq: %w", err)
	}
	if _, err := tx.Exec("DROP TABLE vseq"); err != nil {
		return fmt.Errorf("db: recount group_seq: %w", err)
	}
	return tx.Commit()
}

func (d *DB) checkRankBase(n int64) error {
	var last int64
	if err := d.sql.QueryRow("SELECT COALESCE(MAX(last_n), 0) FROM versions").Scan(&last); err != nil {
		return fmt.Errorf("db: newest version: %w", err)
	}
	if last > n {
		return fmt.Errorf("db: value order relative to backup %d, but versions reach backup %d", n, last)
	}
	return nil
}

// DeleteVersion deletes a version and returns the parts that only it
// referenced, which are deleted from parts too: the caller removes their
// objects from the storage. They are the version's group of spec section 8.
func (d *DB) DeleteVersion(id int64) ([]Part, error) {
	tx, err := d.sql.Begin()
	if err != nil {
		return nil, fmt.Errorf("db: delete version %d: %w", id, err)
	}
	defer tx.Rollback()
	ids, err := versionParts(tx, id)
	if err != nil {
		return nil, err
	}
	res, err := tx.Exec("DELETE FROM versions WHERE id = ?", id)
	if err := checkOne(res, err, fmt.Sprintf("db: delete version %d", id)); err != nil {
		return nil, err
	}
	if _, err := tx.Exec("DELETE FROM version_parts WHERE version_id = ?", id); err != nil {
		return nil, fmt.Errorf("db: delete version %d: %w", id, err)
	}
	var freed []Part
	for i, pid := range ids {
		if slices.Contains(ids[:i], pid) {
			continue
		}
		var used bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM version_parts WHERE part_id = ?)", pid[:]).Scan(&used); err != nil {
			return nil, fmt.Errorf("db: delete version %d: part %x: %w", id, pid, err)
		}
		if used {
			continue
		}
		p, ok, err := loadPart(tx, pid)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("db: delete version %d: its part %x is missing from parts", id, pid)
		}
		if _, err := tx.Exec("DELETE FROM parts WHERE id = ?", pid[:]); err != nil {
			return nil, fmt.Errorf("db: delete part %x: %w", pid, err)
		}
		freed = append(freed, p)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("db: delete version %d: %w", id, err)
	}
	return freed, nil
}

// Helpers

// checkOne turns the result of a statement that must affect one row into
// an error.
func checkOne(res sql.Result, err error, what string) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	k, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if k != 1 {
		return fmt.Errorf("%s: %d rows affected, want 1", what, k)
	}
	return nil
}

func queryInt64s(q querier, query string, args ...any) ([]int64, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func queryPartIDs(q querier, query string, args ...any) ([][32]byte, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][32]byte
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		id, err := partID(b)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func partID(b []byte) ([32]byte, error) {
	var id [32]byte
	if len(b) != len(id) {
		return id, fmt.Errorf("part id %x has %d bytes, want %d", b, len(b), len(id))
	}
	copy(id[:], b)
	return id, nil
}

// short renders a blob for an error message, truncated if long.
func short(b []byte) string {
	if len(b) > 32 {
		return fmt.Sprintf("%x...", b[:32])
	}
	return fmt.Sprintf("%x", b)
}

// FileContent is the content of a file's newest version: its plaintext size
// and what its parts take in the storage.
type FileContent struct {
	FileID int64
	Size   int64 // plaintext bytes
	Stored int64 // bytes of its parts in the storage
	Frames int64 // frames in its parts
}

// NewestContents returns the content of every file whose newest version is
// a regular file. A part shared by several files counts for each of them.
func (d *DB) NewestContents() ([]FileContent, error) {
	rows, err := d.sql.Query(`
SELECT v.file_id, v.size, COALESCE(SUM(p.size), 0), COALESCE(SUM(length(p.frames)), 0)
FROM versions v
LEFT JOIN version_parts vp ON vp.version_id = v.id
LEFT JOIN parts p ON p.id = vp.part_id
WHERE (v.mode & 61440) = 32768
	AND v.last_n = (SELECT MAX(w.last_n) FROM versions w WHERE w.file_id = v.file_id)
GROUP BY v.id`)
	if err != nil {
		return nil, fmt.Errorf("db: newest contents: %w", err)
	}
	defer rows.Close()
	var out []FileContent
	for rows.Next() {
		var c FileContent
		var frameBytes int64
		if err := rows.Scan(&c.FileID, &c.Size, &c.Stored, &frameBytes); err != nil {
			return nil, fmt.Errorf("db: newest contents: %w", err)
		}
		c.Frames = frameBytes / frameRecLen
		out = append(out, c)
	}
	return out, rows.Err()
}

// Blobs

// Blob returns the blob of a name, and false when there is none.
func (d *DB) Blob(name string) ([]byte, bool, error) {
	var value []byte
	err := d.sql.QueryRow("SELECT value FROM blobs WHERE name = ?", name).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("db: blob %s: %w", name, err)
	}
	return value, true, nil
}

// SetBlob stores the blob of a name, replacing what was there.
func (d *DB) SetBlob(name string, value []byte) error {
	if _, err := d.sql.Exec("INSERT OR REPLACE INTO blobs(name, value) VALUES (?, ?)", name, value); err != nil {
		return fmt.Errorf("db: set blob %s of %d bytes: %w", name, len(value), err)
	}
	return nil
}

// Upkeep (spec, section 13.4)

// MarkExcluded notes since when files have had priority 0: from now for
// those that have just got it, and no more for those that are back in
// the config.
func (d *DB) MarkExcluded(now string) error {
	if _, err := d.sql.Exec("UPDATE files SET excluded_since = ? WHERE priority = 0 AND excluded_since IS NULL", now); err != nil {
		return fmt.Errorf("db: mark excluded files: %w", err)
	}
	if _, err := d.sql.Exec("UPDATE files SET excluded_since = NULL WHERE priority > 0 AND excluded_since IS NOT NULL"); err != nil {
		return fmt.Errorf("db: mark included files: %w", err)
	}
	return nil
}

// Excluded returns the files with versions that have had priority 0
// since before, a time as excluded_since holds it.
func (d *DB) Excluded(before string) ([]int64, error) {
	return queryInt64s(d.sql, `SELECT f.id FROM files f
WHERE f.priority = 0 AND f.excluded_since <= ? AND EXISTS (SELECT 1 FROM versions v WHERE v.file_id = f.id)
ORDER BY f.id`, before)
}

// Recompressible returns the versions of backup n of regular files that
// list a part of their own of size bytes or more not compressed at best,
// by file.
func (d *DB) Recompressible(n, size int64) ([]Version, error) {
	return d.versionsWhere(fmt.Sprintf("of backup %d to compress again", n), `last_n = ? AND (mode & 61440) = 32768 AND EXISTS (
SELECT 1 FROM version_parts vp JOIN parts p ON p.id = vp.part_id
WHERE vp.version_id = versions.id AND p.pack IS NULL AND p.size >= ? AND NOT p.zbest)
ORDER BY file_id`, n, size)
}

// SoleVersion returns a version of backup n of a regular file whose only
// part is id, if there is one.
func (d *DB) SoleVersion(id [32]byte, n int64) (Version, bool, error) {
	return d.version("whose only part is "+short(id[:]), `last_n = ? AND (mode & 61440) = 32768
AND id IN (SELECT version_id FROM version_parts WHERE part_id = ?)
AND (SELECT COUNT(*) FROM version_parts x WHERE x.version_id = versions.id) = 1
LIMIT 1`, n, id[:])
}
