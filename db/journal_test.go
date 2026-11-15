package db

import (
	"bytes"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// content reads every journalled table, row by row in key order.
func content(t *testing.T, d *DB) map[string][][]any {
	t.Helper()
	out := map[string][][]any{}
	for _, j := range journalled {
		order := j.key
		if j.table == "version_parts" {
			order = "version_id, pos"
		}
		rows, err := d.sql.Query(fmt.Sprintf("SELECT * FROM %s ORDER BY %s", j.table, order))
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			out[j.table] = append(out[j.table], vals)
		}
		rows.Close()
	}
	return out
}

func dumpOf(t *testing.T, d *DB) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := d.Dump(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func load(t *testing.T, data []byte) *DB {
	t.Helper()
	d, err := Load(bytes.NewReader(data), filepath.Join(t.TempDir(), "loaded.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// TestDumpSlim: a dump has no indexes, no triggers, no part ids, nothing
// journalled; loading gives them all back and the same rows.
func TestDumpSlim(t *testing.T) {
	d := open(t)
	a, b := mkPart('a', 2), mkPart('b', 1)
	addParts(t, d, a, b)
	k, ps := inPack(mkPart('c', 1))
	if err := d.AddPack(k, ps, nil); err != nil {
		t.Fatal(err)
	}
	f := addFile(t, d, 0, "f", 5)
	addVersion(t, d, f, 1, 1, a, b, ps[0])
	if n, _ := d.Changed(); n == 0 {
		t.Fatal("nothing journalled")
	}
	data := dumpOf(t, d)
	// Look inside the dump as it is.
	raw := filepath.Join(t.TempDir(), "raw.db")
	if err := decompressFile(bytes.NewReader(data), raw); err != nil {
		t.Fatal(err)
	}
	s, err := openRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	var objects, ids, journalled int
	s.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type IN ('index', 'trigger') AND sql IS NOT NULL").Scan(&objects)
	s.QueryRow("SELECT COUNT(*) FROM parts WHERE id IS NOT NULL").Scan(&ids)
	s.QueryRow("SELECT COUNT(*) FROM journal_changes").Scan(&journalled)
	s.Close()
	if objects != 0 || ids != 0 || journalled != 0 {
		t.Errorf("in the dump: %d indexes and triggers, %d part ids, %d changes", objects, ids, journalled)
	}

	l := load(t, data)
	if !reflect.DeepEqual(content(t, l), content(t, d)) {
		t.Error("loaded rows differ")
	}
	if n, _ := l.Changed(); n != 0 {
		t.Errorf("%d changes after loading", n)
	}
	if ids, err := l.VersionParts(1); err != nil || len(ids) != 3 || ids[0] != a.ID || ids[2] != ps[0].ID {
		t.Errorf("parts of the version after loading: %x, %v", ids, err)
	}
	if got, err := l.PackParts(k.ID); err != nil || len(got) != 1 || got[0].ID != ps[0].ID {
		t.Errorf("parts of the pack after loading: %+v, %v", got, err)
	}
	// The triggers are back: a write is journalled.
	if err := l.SetZBest(a.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := l.Changed(); n != 1 {
		t.Errorf("%d changes after one write", n)
	}
}

// TestJournal: a dump and the deltas saved after it give the database as
// it is, whatever was written: inserts, updates, deletes, splits, packs.
func TestJournal(t *testing.T) {
	d := open(t)
	a, b, c := mkPart('a', 3), mkPart('b', 1), mkPart('c', 1)
	addParts(t, d, a, b, c)
	f := addFile(t, d, 0, "f", 5)
	g := addFile(t, d, 0, "g", 5)
	v1 := addVersion(t, d, f, 1, 1, a, b)
	addVersion(t, d, g, 1, 1, c)
	if err := d.SetBlob("stats", []byte("one")); err != nil {
		t.Fatal(err)
	}
	base := dumpOf(t, d)
	d.ClearChanges()

	var deltas [][]byte
	save := func() {
		t.Helper()
		var buf bytes.Buffer
		if err := d.ExportDelta(&buf); err != nil {
			t.Fatal(err)
		}
		deltas = append(deltas, buf.Bytes())
		d.ClearChanges()
	}
	// 1: a split, a new version, a blob rewritten.
	h1, h2, _, _ := a.Split(1)
	if err := d.SplitPart(&a, &h1, &h2); err != nil {
		t.Fatal(err)
	}
	n2, _ := d.AddBackup("two", ts)
	if err := d.ExtendVersion(v1, n2); err != nil {
		t.Fatal(err)
	}
	d.SetBlob("stats", []byte("two"))
	save()
	// 2: a version deleted, its part freed; a pack; a file excluded.
	gv, _, _ := d.LatestVersion(g)
	if _, err := d.DeleteVersion(gv.ID); err != nil {
		t.Fatal(err)
	}
	k, ps := inPack(mkPart('p', 1), mkPart('q', 1))
	if err := d.AddPack(k, ps, nil); err != nil {
		t.Fatal(err)
	}
	addVersion(t, d, g, 2, 2, ps...)
	d.SetPriorities(map[int64]int{f: 0})
	d.MarkExcluded(ts)
	run, _ := d.AddKey([]byte("sealed run key"))
	nk := mkPart('n', 1)
	nk.Key = PartKey{Run: run, Seq: 7}
	addParts(t, d, nk)
	addVersion(t, d, f, 2, 2, nk)
	save()
	// 3: nothing written.
	save()

	l := load(t, base)
	for i, delta := range deltas {
		if err := l.ApplyDelta(bytes.NewReader(delta)); err != nil {
			t.Fatalf("delta %d: %v", i+1, err)
		}
	}
	if got, want := content(t, l), content(t, d); !reflect.DeepEqual(got, want) {
		for _, j := range journalled {
			if !reflect.DeepEqual(got[j.table], want[j.table]) {
				t.Errorf("%s after the deltas:\n%v\nwant\n%v", j.table, got[j.table], want[j.table])
			}
		}
	}
	if n, _ := l.Changed(); n != 0 {
		t.Errorf("%d changes after applying", n)
	}
	if p, ok, err := l.Part(nk.ID); err != nil || !ok || p.Key.Run != run || p.Key.Seq != 7 {
		t.Errorf("part of a run key after the deltas: %+v, %v, %v", p, ok, err)
	}
	// A small delta is small.
	if len(deltas[2]) > len(base)/2 {
		t.Errorf("an empty delta of %d bytes, the dump %d", len(deltas[2]), len(base))
	}
	// A delta of another schema, as another build would write, is refused.
	raw := filepath.Join(t.TempDir(), "delta.db")
	if err := decompressFile(bytes.NewReader(deltas[0]), raw); err != nil {
		t.Fatal(err)
	}
	s, err := openRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	var bad bytes.Buffer
	if err := compressFile(raw, &bad); err != nil {
		t.Fatal(err)
	}
	if err := l.ApplyDelta(&bad); err == nil || !strings.Contains(err.Error(), "schema version 99") {
		t.Errorf("a delta of schema 99: %v", err)
	}
}

func TestJournalState(t *testing.T) {
	d := open(t)
	if j, err := d.Journal(); err != nil || j.BaseN != 0 || j.Deltas != 0 {
		t.Errorf("journal of a new database: %+v, %v", j, err)
	}
	want := Journal{BaseN: 3, BaseSig: []byte("sig"), Deltas: 2}
	if err := d.SetJournal(want); err != nil {
		t.Fatal(err)
	}
	if j, err := d.Journal(); err != nil || !reflect.DeepEqual(j, want) {
		t.Errorf("journal: %+v, %v", j, err)
	}
	if n, _ := d.Changed(); n != 0 {
		t.Errorf("the journal state is journalled: %d changes", n)
	}
	// A dump forgets it: the loader sets it.
	if j, _ := load(t, dumpOf(t, d)).Journal(); j.BaseN != 0 {
		t.Errorf("journal state in a dump: %+v", j)
	}
}

// v3 makes a database of schema 3 at path: schema 1 and the upgrades of
// the time.
func v3(t *testing.T, path string, rows ...string) {
	t.Helper()
	s, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stmts := append([]string{schema1, "CREATE TABLE blobs(name TEXT PRIMARY KEY, value BLOB NOT NULL)", `
CREATE TABLE packs(id BLOB PRIMARY KEY, size INTEGER NOT NULL) WITHOUT ROWID;
ALTER TABLE parts ADD COLUMN pack BLOB;
ALTER TABLE parts ADD COLUMN pack_offset INTEGER NOT NULL DEFAULT 0;
ALTER TABLE parts ADD COLUMN zbest INTEGER NOT NULL DEFAULT 0;
ALTER TABLE files ADD COLUMN excluded_since TEXT;
CREATE INDEX parts_pack ON parts(pack) WHERE pack IS NOT NULL;
PRAGMA user_version = 3;`}, rows...)
	for _, stmt := range stmts {
		if _, err := s.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// TestUpgradeFrom3: parts and packs get numbers, and every reference
// follows; the keys of parts stay their own.
func TestUpgradeFrom3(t *testing.T) {
	own, packed := mkPart('o', 2), mkPart('p', 1)
	k := Pack{ID: [32]byte{0xaa}, Size: 500}
	path := filepath.Join(t.TempDir(), "v3.db")
	v3(t, path,
		fmt.Sprintf("INSERT INTO parts(id, key_sealed, size, frames, zbest) VALUES (x'%x', x'%x', %d, x'%x', 1)", own.ID, own.Key.Sealed, own.Size, packFrames(own.Frames)),
		fmt.Sprintf("INSERT INTO parts(id, key_sealed, size, frames, pack, pack_offset) VALUES (x'%x', x'%x', %d, x'%x', x'%x', 100)", packed.ID, packed.Key.Sealed, packed.Size, packFrames(packed.Frames), k.ID),
		fmt.Sprintf("INSERT INTO packs(id, size) VALUES (x'%x', %d)", k.ID, k.Size),
		"INSERT INTO files(id, parent_id, name, priority, excluded_since) VALUES (1, 0, x'01', 0, '2026-11-01 10:00:00')",
		"INSERT INTO versions(id, file_id, first_n, last_n, mode, uid, gid, size, mtime) VALUES (1, 1, 1, 1, 33188, 0, 0, 10, 0)",
		fmt.Sprintf("INSERT INTO version_parts(version_id, pos, part_id) VALUES (1, 0, x'%x'), (1, 1, x'%x')", packed.ID, own.ID),
	)
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if ids, err := d.VersionParts(1); err != nil || len(ids) != 2 || ids[0] != packed.ID || ids[1] != own.ID {
		t.Errorf("parts of the version: %x, %v", ids, err)
	}
	if got, err := d.PackParts(k.ID); err != nil || len(got) != 1 || got[0].ID != packed.ID || got[0].PackOffset != 100 {
		t.Errorf("parts of the pack: %+v, %v", got, err)
	}
	if p, ok, err := d.Part(own.ID); err != nil || !ok || !bytes.Equal(p.Key.Sealed, own.Key.Sealed) || p.Key.Run != 0 || !p.ZBest || p.Packed() {
		t.Errorf("own part: %+v, %v, %v", p, ok, err)
	}
	if ids, err := d.Excluded("2026-11-02 00:00:00"); err != nil || len(ids) != 1 {
		t.Errorf("excluded: %v, %v", ids, err)
	}
	if n, _ := d.Changed(); n != 0 {
		t.Errorf("%d changes journalled by the upgrade", n)
	}

	// A version listing a part the database lacks stops the upgrade.
	bad := filepath.Join(t.TempDir(), "bad.db")
	v3(t, bad, "INSERT INTO version_parts(version_id, pos, part_id) VALUES (1, 0, x'0102')")
	if _, err := Open(bad); err == nil || !strings.Contains(err.Error(), "1 rows of version_parts list parts the database lacks") {
		t.Errorf("upgrade with a dangling reference: %v", err)
	}
}
