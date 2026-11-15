package db

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/part"
)

// schemaVersion is kept in PRAGMA user_version. Version 2 added blobs,
// version 3 packs and the columns of upkeep (spec, section 13.4), version 4
// slimmed the database (spec, section 6): parts and packs are referred to
// by number, part keys derive from a key per run, and changes are
// journalled.
const schemaVersion = 4

// schema creates a new database. Indexes and triggers are not in it:
// prepare adds them, since dumps leave them out.
const schema = `
CREATE TABLE backups(
	n        INTEGER PRIMARY KEY,
	name     TEXT NOT NULL,
	started  TEXT NOT NULL,  -- YYYY-MM-DD HH:MM:SS, local time
	finished TEXT            -- NULL while the backup runs or after a crash
);
CREATE TABLE files(
	id             INTEGER PRIMARY KEY,
	parent_id      INTEGER NOT NULL,  -- 0 for top-level entries
	name           BLOB NOT NULL,     -- encrypted
	priority       INTEGER NOT NULL,
	excluded_since TEXT               -- YYYY-MM-DD HH:MM:SS since the config gives priority 0
);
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
CREATE TABLE version_parts(
	version_id INTEGER NOT NULL,
	pos        INTEGER NOT NULL,  -- order of the part within the file
	part       INTEGER NOT NULL,  -- parts.n
	PRIMARY KEY(version_id, pos)
) WITHOUT ROWID;
CREATE TABLE parts(
	n           INTEGER PRIMARY KEY,
	id          BLOB,                       -- part.ID; NULL in a dump, computed from frames when loaded
	key         INTEGER,                    -- keys.n the part key derives from, NULL for a key of its own
	seq         INTEGER NOT NULL DEFAULT 0, -- what derives it from that key
	wrapped     BLOB,                       -- a key of its own under the derived pad, after rekey
	key_sealed  BLOB,                       -- a key of its own sealed to enc_pub, before rekey
	size        INTEGER NOT NULL,           -- bytes in the storage
	frames      BLOB NOT NULL,              -- packed Frame records
	group_seq   INTEGER NOT NULL DEFAULT 0, -- see RecountGroupSeq, 0 until the first recount
	pack        INTEGER,                    -- packs.n, NULL for an object of its own
	pack_offset INTEGER NOT NULL DEFAULT 0,
	zbest       INTEGER NOT NULL DEFAULT 0  -- 1: compressed as spec 5.1 says
);
CREATE TABLE packs(
	n    INTEGER PRIMARY KEY,
	id   BLOB NOT NULL,     -- the object's name
	size INTEGER NOT NULL   -- bytes of the object, freed parts included
);
CREATE TABLE keys(
	n      INTEGER PRIMARY KEY,
	sealed BLOB NOT NULL    -- a key of a run, sealed to enc_pub
);
CREATE TABLE blobs(
	name  TEXT PRIMARY KEY,
	value BLOB NOT NULL
);
` + journalSchema

// journalSchema keeps what changed since the last save (spec, section 6):
// the triggers of journalled note the key of every row written, and the
// state names the dump the database is a delta from.
const journalSchema = `
CREATE TABLE journal_changes(
	tbl TEXT NOT NULL,
	k   NOT NULL,
	PRIMARY KEY(tbl, k)
) WITHOUT ROWID;
CREATE TABLE journal_state(
	base_n   INTEGER NOT NULL,  -- the full dump db/<base_n> the deltas go on
	base_sig BLOB NOT NULL,     -- its signature, which tells it from another of the name
	deltas   INTEGER NOT NULL   -- the deltas saved on it
);
`

// journalled are the tables whose changes go into deltas, with their keys.
// A change of a row of version_parts stands for all the rows of its
// version. An update of parts that writes group_seq alone is not
// journalled: RecountGroupSeq writes it before a full dump, and would
// otherwise put nearly every part into the journal each time.
var journalled = []struct{ table, key, updateOf string }{
	{"backups", "n", ""}, {"files", "id", ""}, {"versions", "id", ""}, {"version_parts", "version_id", ""},
	{"parts", "n", "id, key, seq, wrapped, key_sealed, size, frames, pack, pack_offset, zbest"},
	{"packs", "n", ""}, {"keys", "n", ""}, {"blobs", "name", ""},
}

// indexes are created when a database is opened: dumps leave them out.
var indexes = []string{
	"CREATE UNIQUE INDEX IF NOT EXISTS files_parent_name ON files(parent_id, name)",
	"CREATE INDEX IF NOT EXISTS versions_file ON versions(file_id, last_n)",
	"CREATE INDEX IF NOT EXISTS version_parts_part ON version_parts(part)",
	"CREATE UNIQUE INDEX IF NOT EXISTS parts_id ON parts(id)",
	"CREATE INDEX IF NOT EXISTS parts_pack ON parts(pack) WHERE pack IS NOT NULL",
	"CREATE UNIQUE INDEX IF NOT EXISTS packs_id ON packs(id)",
}

// upgrades[v] takes the schema from version v to v+1.
var upgrades = map[int]func(*sql.Tx) error{
	1: execUpgrade(`CREATE TABLE blobs(name TEXT PRIMARY KEY, value BLOB NOT NULL);`),
	2: execUpgrade(`
CREATE TABLE packs(id BLOB PRIMARY KEY, size INTEGER NOT NULL) WITHOUT ROWID;
ALTER TABLE parts ADD COLUMN pack BLOB;
ALTER TABLE parts ADD COLUMN pack_offset INTEGER NOT NULL DEFAULT 0;
ALTER TABLE parts ADD COLUMN zbest INTEGER NOT NULL DEFAULT 0;
ALTER TABLE files ADD COLUMN excluded_since TEXT;`),
	3: upgrade4,
}

func execUpgrade(ddl string) func(*sql.Tx) error {
	return func(tx *sql.Tx) error {
		_, err := tx.Exec(ddl)
		return err
	}
}

// upgrade4 moves parts and packs to numbers and the references to them,
// and adds keys and the journal. A version listing a part the database
// lacks stops it: such a version would lose the part without a word.
func upgrade4(tx *sql.Tx) error {
	var orphans int
	if err := tx.QueryRow("SELECT COUNT(*) FROM version_parts vp LEFT JOIN parts p ON p.id = vp.part_id WHERE p.id IS NULL").Scan(&orphans); err != nil {
		return err
	}
	if orphans > 0 {
		return fmt.Errorf("%d rows of version_parts list parts the database lacks", orphans)
	}
	_, err := tx.Exec(`
CREATE TABLE packs4(n INTEGER PRIMARY KEY, id BLOB NOT NULL, size INTEGER NOT NULL);
INSERT INTO packs4(id, size) SELECT id, size FROM packs ORDER BY id;
CREATE TABLE parts4(n INTEGER PRIMARY KEY, id BLOB, key INTEGER, seq INTEGER NOT NULL DEFAULT 0, wrapped BLOB, key_sealed BLOB,
	size INTEGER NOT NULL, frames BLOB NOT NULL, group_seq INTEGER NOT NULL DEFAULT 0, pack INTEGER,
	pack_offset INTEGER NOT NULL DEFAULT 0, zbest INTEGER NOT NULL DEFAULT 0);
INSERT INTO parts4(id, key_sealed, size, frames, group_seq, pack, pack_offset, zbest)
	SELECT p.id, p.key_sealed, p.size, p.frames, p.group_seq, k.n, p.pack_offset, p.zbest
	FROM parts p LEFT JOIN packs4 k ON k.id = p.pack ORDER BY p.id;
CREATE TABLE version_parts4(version_id INTEGER NOT NULL, pos INTEGER NOT NULL, part INTEGER NOT NULL,
	PRIMARY KEY(version_id, pos)) WITHOUT ROWID;
INSERT INTO version_parts4 SELECT vp.version_id, vp.pos, p.n FROM version_parts vp JOIN parts4 p ON p.id = vp.part_id;
DROP TABLE version_parts;
DROP TABLE parts;
DROP TABLE packs;
ALTER TABLE packs4 RENAME TO packs;
ALTER TABLE parts4 RENAME TO parts;
ALTER TABLE version_parts4 RENAME TO version_parts;
CREATE TABLE keys(n INTEGER PRIMARY KEY, sealed BLOB NOT NULL);
` + journalSchema)
	return err
}

// prepare brings the schema up to date, creates it in a new file, and adds
// what a dump leaves out: the ids of the parts, the indexes, the triggers.
func (d *DB) prepare() error {
	var v int
	if err := d.sql.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	switch {
	case v == schemaVersion:
	case v >= 1 && v < schemaVersion:
		for ; v < schemaVersion; v++ {
			if err := d.inTx(func(tx *sql.Tx) error {
				if err := upgrades[v](tx); err != nil {
					return err
				}
				_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", v+1))
				return err
			}); err != nil {
				return fmt.Errorf("upgrade the schema from %d to %d: %w", v, v+1, err)
			}
		}
	case v == 0:
		if _, err := d.sql.Exec(schema + fmt.Sprintf("PRAGMA user_version = %d;", schemaVersion)); err != nil {
			return fmt.Errorf("create the schema: %w", err)
		}
	default:
		return fmt.Errorf("schema version %d, this build supports %d", v, schemaVersion)
	}
	if err := d.fillPartIDs(); err != nil {
		return err
	}
	for _, ddl := range indexes {
		if _, err := d.sql.Exec(ddl); err != nil {
			return fmt.Errorf("%s: %w", ddl, err)
		}
	}
	// Made anew on every opening: a copy may hold those of an older build.
	for _, j := range journalled {
		if _, err := d.sql.Exec(trigger(j.table, j.key, j.updateOf)); err != nil {
			return fmt.Errorf("journal of %s: %w", j.table, err)
		}
	}
	return nil
}

// trigger is what notes the changes of a table in journal_changes; an
// update only of the columns updateOf, when given.
func trigger(table, key, updateOf string) string {
	note := func(row string) string {
		return fmt.Sprintf("INSERT OR IGNORE INTO journal_changes(tbl, k) VALUES ('%s', %s.%s);", table, row, key)
	}
	update := "UPDATE"
	if updateOf != "" {
		update = "UPDATE OF " + updateOf
	}
	var stmts []string
	for _, what := range []string{"insert", "update", "delete"} {
		stmts = append(stmts, fmt.Sprintf("DROP TRIGGER IF EXISTS journal_%s_%s;", table, what))
	}
	return strings.Join(append(stmts,
		fmt.Sprintf("CREATE TRIGGER journal_%s_insert AFTER INSERT ON %s BEGIN %s END;", table, table, note("NEW")),
		fmt.Sprintf("CREATE TRIGGER journal_%s_update AFTER %s ON %s BEGIN %s %s END;", table, update, table, note("OLD"), note("NEW")),
		fmt.Sprintf("CREATE TRIGGER journal_%s_delete AFTER DELETE ON %s BEGIN %s END;", table, table, note("OLD")),
	), "\n")
}

// fillPartIDs computes the ids a dump leaves out: each is a hash of the
// cipher hashes of its frames.
func (d *DB) fillPartIDs() error {
	type fill struct {
		n  int64
		id [32]byte
	}
	rows, err := d.sql.Query("SELECT n, frames FROM parts WHERE id IS NULL")
	if err != nil {
		return fmt.Errorf("parts without ids: %w", err)
	}
	var fills []fill
	for rows.Next() {
		var n int64
		var blob []byte
		if err := rows.Scan(&n, &blob); err != nil {
			rows.Close()
			return fmt.Errorf("parts without ids: %w", err)
		}
		fs, err := unpackFrames(blob)
		if err != nil {
			rows.Close()
			return fmt.Errorf("part %d: %w", n, err)
		}
		hashes := make([][16]byte, len(fs))
		for i, f := range fs {
			hashes[i] = f.CipherHash
		}
		fills = append(fills, fill{n, part.ID(hashes)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(fills) == 0 {
		return nil
	}
	return d.inTx(func(tx *sql.Tx) error {
		st, err := tx.Prepare("UPDATE parts SET id = ? WHERE n = ?")
		if err != nil {
			return err
		}
		defer st.Close()
		for _, f := range fills {
			if _, err := st.Exec(f.id[:], f.n); err != nil {
				return fmt.Errorf("id of part %d: %w", f.n, err)
			}
		}
		return nil
	})
}

// inTx runs fn in a transaction, committed when fn succeeds.
func (d *DB) inTx(fn func(*sql.Tx) error) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
