package db

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// Dumps and deltas (spec, section 6). A dump is the whole database without
// what is cheap to rebuild and costly to store: the ids of the parts,
// hashes the frames give, and the indexes, which repeat what the tables
// hold. A delta is the rows written since the last save: those of every
// key journal_changes names, a key without a row being a row deleted.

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
	if err := strip(tmp); err != nil {
		return fmt.Errorf("db: dump into %s: %w", tmp, err)
	}
	return compressFile(tmp, w)
}

// strip leaves out of a copy what loading rebuilds, and the journal.
func strip(path string) error {
	s, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer s.Close()
	s.SetMaxOpenConns(1)
	rows, err := s.Query("SELECT type, name FROM sqlite_master WHERE type IN ('index', 'trigger') AND sql IS NOT NULL")
	if err != nil {
		return err
	}
	var drops []string
	for rows.Next() {
		var typ, name string
		if err := rows.Scan(&typ, &name); err != nil {
			rows.Close()
			return err
		}
		drops = append(drops, fmt.Sprintf("DROP %s %s", strings.ToUpper(typ), name))
	}
	rows.Close()
	for _, stmt := range append(drops, "UPDATE parts SET id = NULL", "DELETE FROM journal_changes", "DELETE FROM journal_state", "VACUUM") {
		if _, err := s.Exec(stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

func compressFile(path string, w io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}
	defer f.Close()
	enc, err := zstd.NewWriter(w)
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}
	if _, err := io.Copy(enc, f); err != nil {
		enc.Close()
		return fmt.Errorf("db: compress %s: %w", path, err)
	}
	return enc.Close()
}

func decompressFile(r io.Reader, path string) error {
	dec, err := zstd.NewReader(r)
	if err != nil {
		return err
	}
	defer dec.Close()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, dec); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Load writes the dump read from r to path, replacing any file there, and
// opens it with nothing journalled.
func Load(r io.Reader, path string) (*DB, error) {
	if err := decompressFile(r, path); err != nil {
		return nil, fmt.Errorf("db: load into %s: %w", path, err)
	}
	d, err := Open(path)
	if err != nil {
		return nil, err
	}
	if err := d.ClearChanges(); err != nil {
		d.Close()
		return nil, err
	}
	if _, err := d.sql.Exec("DELETE FROM journal_state"); err != nil {
		d.Close()
		return nil, fmt.Errorf("db: load: %w", err)
	}
	return d, nil
}

// Changed counts the rows written since the last save.
func (d *DB) Changed() (int, error) {
	var n int
	if err := d.sql.QueryRow("SELECT COUNT(*) FROM journal_changes").Scan(&n); err != nil {
		return 0, fmt.Errorf("db: changes: %w", err)
	}
	return n, nil
}

// ClearChanges forgets what was written: it is saved.
func (d *DB) ClearChanges() error {
	if _, err := d.sql.Exec("DELETE FROM journal_changes"); err != nil {
		return fmt.Errorf("db: clear changes: %w", err)
	}
	return nil
}

// Journal is the dump a database is a delta from and how many deltas on it
// it holds.
type Journal struct {
	BaseN   int64  // 0 with no dump
	BaseSig []byte // the dump's signature, which tells it from another of the name
	Deltas  int
}

// Journal returns the journal state, the zero one when none was set.
func (d *DB) Journal() (Journal, error) {
	var j Journal
	err := d.sql.QueryRow("SELECT base_n, base_sig, deltas FROM journal_state").Scan(&j.BaseN, &j.BaseSig, &j.Deltas)
	if errors.Is(err, sql.ErrNoRows) {
		return Journal{}, nil
	}
	if err != nil {
		return Journal{}, fmt.Errorf("db: journal state: %w", err)
	}
	return j, nil
}

// SetJournal records the journal state.
func (d *DB) SetJournal(j Journal) error {
	return d.inTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM journal_state"); err != nil {
			return fmt.Errorf("db: journal state: %w", err)
		}
		if _, err := tx.Exec("INSERT INTO journal_state(base_n, base_sig, deltas) VALUES (?, ?, ?)", j.BaseN, j.BaseSig, j.Deltas); err != nil {
			return fmt.Errorf("db: journal state: %w", err)
		}
		return nil
	})
}

// ExportDelta writes the rows written since the last save to w,
// compressed, for the caller to sign: a database of the journalled tables
// with only those rows, and the keys they were written under.
func (d *DB) ExportDelta(w io.Writer) error {
	tmp := d.path + ".delta"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("db: delta: %w", err)
	}
	defer os.Remove(tmp)
	if _, err := d.sql.Exec("ATTACH DATABASE ? AS delta", tmp); err != nil {
		return fmt.Errorf("db: delta into %s: %w", tmp, err)
	}
	stmts := []string{fmt.Sprintf("PRAGMA delta.user_version = %d", schemaVersion),
		"CREATE TABLE delta.journal_changes AS SELECT tbl, k FROM main.journal_changes"}
	for _, j := range journalled {
		stmts = append(stmts, fmt.Sprintf("CREATE TABLE delta.%s AS SELECT * FROM main.%s WHERE %s IN (SELECT k FROM main.journal_changes WHERE tbl = '%s')",
			j.table, j.table, j.key, j.table))
	}
	stmts = append(stmts, "UPDATE delta.parts SET id = NULL")
	var err error
	for _, stmt := range stmts {
		if _, err = d.sql.Exec(stmt); err != nil {
			err = fmt.Errorf("db: delta: %s: %w", stmt, err)
			break
		}
	}
	if _, derr := d.sql.Exec("DETACH DATABASE delta"); err == nil && derr != nil {
		err = fmt.Errorf("db: delta: %w", derr)
	}
	if err != nil {
		return err
	}
	return compressFile(tmp, w)
}

// ApplyDelta writes the rows of a delta read from r over those of their
// keys, deleting those it has none for, and leaves nothing journalled: the
// database is then what was saved with the delta.
func (d *DB) ApplyDelta(r io.Reader) error {
	tmp := d.path + ".delta"
	if err := decompressFile(r, tmp); err != nil {
		return fmt.Errorf("db: delta into %s: %w", tmp, err)
	}
	defer os.Remove(tmp)
	if _, err := d.sql.Exec("ATTACH DATABASE ? AS delta", tmp); err != nil {
		return fmt.Errorf("db: delta %s: %w", tmp, err)
	}
	err := d.applyAttached()
	if _, derr := d.sql.Exec("DETACH DATABASE delta"); err == nil && derr != nil {
		err = fmt.Errorf("db: delta: %w", derr)
	}
	if err != nil {
		return err
	}
	if err := d.fillPartIDs(); err != nil {
		return err
	}
	return d.ClearChanges()
}

func (d *DB) applyAttached() error {
	var v int
	if err := d.sql.QueryRow("PRAGMA delta.user_version").Scan(&v); err != nil {
		return fmt.Errorf("db: delta: %w", err)
	}
	if v != schemaVersion {
		return fmt.Errorf("db: delta of schema version %d, this database has %d", v, schemaVersion)
	}
	return d.inTx(func(tx *sql.Tx) error {
		for _, j := range journalled {
			cols, err := columns(tx, j.table)
			if err != nil {
				return err
			}
			for _, stmt := range []string{
				fmt.Sprintf("DELETE FROM main.%s WHERE %s IN (SELECT k FROM delta.journal_changes WHERE tbl = '%s')", j.table, j.key, j.table),
				fmt.Sprintf("INSERT INTO main.%s(%s) SELECT %s FROM delta.%s", j.table, cols, cols, j.table),
			} {
				if _, err := tx.Exec(stmt); err != nil {
					return fmt.Errorf("db: delta: %s: %w", stmt, err)
				}
			}
		}
		return nil
	})
}

// columns lists the columns of a table of main, for statements that do not
// depend on their order.
func columns(q querier, table string) (string, error) {
	rows, err := q.Query(fmt.Sprintf("SELECT name FROM pragma_table_info('%s', 'main')", table))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return "", err
		}
		cols = append(cols, c)
	}
	return strings.Join(cols, ", "), rows.Err()
}
