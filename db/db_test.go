package db

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/dmitry-novozhilov/simple-backuper/part"
)

const ts = "2025-11-10 12:00:00"

// open creates a database in a directory whose name has a space, to make
// sure the path goes through the URI form intact.
func open(t *testing.T) *DB {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "dir with space")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := Open(filepath.Join(dir, "backup.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// mkPart builds a part of n frames derived from tag. Frame i is stored in
// 100*(i+1) bytes, so a one-frame part has size 100.
func mkPart(tag byte, n int) Part {
	fs := make([]Frame, n)
	for i := range fs {
		fs[i].MAC = [16]byte{tag, byte(i), 'm'}
		fs[i].CipherHash = [16]byte{tag, byte(i), 'c'}
		fs[i].BodyLen = uint32(100*(i+1)) - part.HeaderLen
	}
	return NewPart(PartKey{Sealed: []byte{'k', tag}}, fs)
}

func addParts(t *testing.T, d *DB, ps ...Part) {
	t.Helper()
	for i := range ps {
		if err := d.AddPart(&ps[i]); err != nil {
			t.Fatal(err)
		}
	}
}

func addVersion(t *testing.T, d *DB, fileID, firstN, lastN int64, ps ...Part) int64 {
	t.Helper()
	ids := make([][32]byte, len(ps))
	for i, p := range ps {
		ids[i] = p.ID
	}
	v := Version{FileID: fileID, FirstN: firstN, LastN: lastN, Mode: 0o100644, Size: 100 * int64(len(ps))}
	if err := d.AddVersion(&v, ids); err != nil {
		t.Fatal(err)
	}
	return v.ID
}

func TestVersionFrames(t *testing.T) {
	d := open(t)
	a, b := mkPart('a', 2), mkPart('b', 3)
	addParts(t, d, a, b)
	file, err := d.AddFile(0, []byte("f"), 5)
	if err != nil {
		t.Fatal(err)
	}
	v := addVersion(t, d, file, 1, 1, b, a, b)
	if got, err := d.VersionFrames(v); err != nil || !slices.Equal(got, slices.Concat(b.Frames, a.Frames, b.Frames)) {
		t.Fatalf("VersionFrames: %+v, %v; want the frames of b, a, b in order", got, err)
	}
	if _, err := d.sql.Exec("DELETE FROM parts WHERE id = ?", a.ID[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := d.VersionFrames(v); err == nil || !strings.Contains(err.Error(), "missing from parts") {
		t.Errorf("VersionFrames with a missing part row: %v", err)
	}
}

func TestOpen(t *testing.T) {
	d := open(t)
	if _, err := os.Stat(d.path); err != nil {
		t.Fatalf("database file: %v", err)
	}
	var mode string
	if err := d.sql.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "memory" {
		t.Errorf("journal_mode %q, %v; want memory", mode, err)
	}
	var v int
	if err := d.sql.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != schemaVersion {
		t.Errorf("user_version %d, %v; want %d", v, err, schemaVersion)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	// Reopen: the schema is there already.
	d2, err := Open(d.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d2.AddBackup("x", ts); err != nil {
		t.Fatal(err)
	}
	if _, err := d2.sql.Exec("PRAGMA user_version = 7"); err != nil {
		t.Fatal(err)
	}
	d2.Close()
	if _, err := Open(d.path); err == nil || !strings.Contains(err.Error(), "version 7") {
		t.Errorf("open with schema version 7: %v", err)
	}
	// Garbage instead of a database.
	bad := filepath.Join(t.TempDir(), "bad.db")
	if err := os.WriteFile(bad, bytes.Repeat([]byte("garbage "), 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(bad); err == nil || !strings.Contains(err.Error(), bad) {
		t.Errorf("open garbage: %v", err)
	}
}

func TestFrames(t *testing.T) {
	p := mkPart('f', 3)
	got, err := unpackFrames(packFrames(p.Frames))
	if err != nil || !slices.Equal(got, p.Frames) {
		t.Errorf("roundtrip: %v, %v", got, err)
	}
	if got, err := unpackFrames(nil); err != nil || len(got) != 0 {
		t.Errorf("empty: %v, %v", got, err)
	}
	_, err = unpackFrames(make([]byte, 37))
	if err == nil || !strings.Contains(err.Error(), "37 bytes") || !strings.Contains(err.Error(), "36") {
		t.Errorf("odd length: %v", err)
	}
	if p.Size != 100+200+300 {
		t.Errorf("size %d, want 600", p.Size)
	}
	if p.ID != part.ID([][16]byte{p.Frames[0].CipherHash, p.Frames[1].CipherHash, p.Frames[2].CipherHash}) {
		t.Error("ID differs from part.ID over cipher hashes")
	}
}

func TestBackups(t *testing.T) {
	d := open(t)
	if n, err := d.LastN(); err != nil || n != 0 {
		t.Errorf("LastN of empty: %d, %v", n, err)
	}
	for i, name := range []string{"first", "second"} {
		n, err := d.AddBackup(name, ts)
		if err != nil || n != int64(i+1) {
			t.Fatalf("AddBackup %s: %d, %v", name, n, err)
		}
	}
	if err := d.FinishBackup(2, ts); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishBackup(9, ts); err == nil || !strings.Contains(err.Error(), "backup 9") {
		t.Errorf("finish missing backup: %v", err)
	}
	bs, err := d.Backups()
	want := []Backup{{1, "first", ts, ""}, {2, "second", ts, ts}}
	if err != nil || !reflect.DeepEqual(bs, want) {
		t.Errorf("Backups: %v, %v; want %v", bs, err, want)
	}
	if n, err := d.LastN(); err != nil || n != 2 {
		t.Errorf("LastN: %d, %v", n, err)
	}
}

func TestFiles(t *testing.T) {
	d := open(t)
	name := []byte("encrypted name")
	if _, ok, err := d.File(0, name); err != nil || ok {
		t.Errorf("lookup in empty: %v, %v", ok, err)
	}
	id, err := d.AddFile(0, name, 5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddFile(0, name, 5); err == nil {
		t.Error("duplicate name in the same parent accepted")
	}
	child, err := d.AddFile(id, name, 7) // same name under another parent
	if err != nil {
		t.Fatal(err)
	}
	f, ok, err := d.File(0, name)
	if err != nil || !ok || !reflect.DeepEqual(f, File{id, 0, name, 5}) {
		t.Errorf("lookup: %+v, %v, %v", f, ok, err)
	}
	if err := d.SetPriority(id, 50); err != nil {
		t.Fatal(err)
	}
	if err := d.SetPriority(999, 1); err == nil || !strings.Contains(err.Error(), "999") {
		t.Errorf("set priority of missing file: %v", err)
	}
	top, err := d.Children(0)
	if err != nil || !reflect.DeepEqual(top, []File{{id, 0, name, 50}}) {
		t.Errorf("Children(0): %+v, %v", top, err)
	}
	under, err := d.Children(id)
	if err != nil || len(under) != 1 || under[0].ID != child || under[0].Priority != 7 {
		t.Errorf("Children(%d): %+v, %v", id, under, err)
	}
}

func TestVersions(t *testing.T) {
	d := open(t)
	p1, p2 := mkPart('1', 1), mkPart('2', 2)
	addParts(t, d, p1, p2)
	file, err := d.AddFile(0, []byte("f"), 5)
	if err != nil {
		t.Fatal(err)
	}
	v := Version{FileID: file, FirstN: 1, LastN: 1, Mode: 0o100644, UID: 1000, GID: 1000, User: []byte("u"), Size: 300, Mtime: 1_700_000_000_123_456_789}
	if err := d.AddVersion(&v, [][32]byte{p1.ID, p2.ID}); err != nil {
		t.Fatal(err)
	}
	if v.ID == 0 {
		t.Fatal("AddVersion left ID zero")
	}
	ids, err := d.VersionParts(v.ID)
	if err != nil || !slices.Equal(ids, [][32]byte{p1.ID, p2.ID}) {
		t.Errorf("VersionParts: %x, %v", ids, err)
	}
	got, ok, err := d.LatestVersion(file)
	if err != nil || !ok || !reflect.DeepEqual(got, v) {
		t.Errorf("LatestVersion: %+v, %v, %v; want %+v", got, ok, err, v)
	}
	if err := d.ExtendVersion(v.ID, 2); err != nil {
		t.Fatal(err)
	}
	if err := d.ExtendVersion(999, 2); err == nil || !strings.Contains(err.Error(), "999") {
		t.Errorf("extend missing version: %v", err)
	}
	if got, ok, err := d.VersionAt(file, 2); err != nil || !ok || got.ID != v.ID || got.LastN != 2 {
		t.Errorf("VersionAt 2: %+v, %v, %v", got, ok, err)
	}
	if _, ok, err := d.VersionAt(file, 3); err != nil || ok {
		t.Errorf("VersionAt 3: %v, %v; want absent", ok, err)
	}
	w := Version{FileID: file, FirstN: 4, LastN: 4, Symlink: []byte("target")}
	if err := d.AddVersion(&w, nil); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := d.LatestVersion(file); err != nil || !ok || got.ID != w.ID || string(got.Symlink) != "target" {
		t.Errorf("LatestVersion after second: %+v, %v, %v", got, ok, err)
	}
	if got, ok, err := d.VersionAt(file, 1); err != nil || !ok || got.ID != v.ID {
		t.Errorf("VersionAt 1: %+v, %v, %v", got, ok, err)
	}
	if ids, err := d.VersionParts(w.ID); err != nil || len(ids) != 0 {
		t.Errorf("parts of a symlink: %x, %v", ids, err)
	}
	if vs, err := d.Versions(file); err != nil || len(vs) != 2 || vs[0].ID != v.ID || vs[1].ID != w.ID {
		t.Errorf("Versions: %+v, %v", vs, err)
	}
	if got, ok, err := d.VersionByID(v.ID); err != nil || !ok || got.ID != v.ID || got.LastN != 2 {
		t.Errorf("VersionByID: %+v, %v, %v", got, ok, err)
	}
	if _, ok, err := d.VersionByID(999); err != nil || ok {
		t.Errorf("VersionByID 999: %v, %v; want absent", ok, err)
	}
	if ids, err := d.VersionsWithPart(p2.ID); err != nil || !slices.Equal(ids, []int64{v.ID}) {
		t.Errorf("VersionsWithPart: %v, %v; want [%d]", ids, err, v.ID)
	}
	if ids, err := d.VersionsWithPart([32]byte{9}); err != nil || len(ids) != 0 {
		t.Errorf("VersionsWithPart of an unknown part: %v, %v", ids, err)
	}
	if f, ok, err := d.FileByID(file); err != nil || !ok || f.ID != file || f.Priority != 5 {
		t.Errorf("FileByID: %+v, %v, %v", f, ok, err)
	}
	if _, ok, err := d.FileByID(999); err != nil || ok {
		t.Errorf("FileByID 999: %v, %v; want absent", ok, err)
	}
	// rekey: the keys of runs are resealed, the keys of parts' own wrapped.
	run, err := d.AddKey([]byte("run"))
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	err = d.Rekey(func(n int64, sealed []byte) ([]byte, error) {
		return append([]byte("new-"), sealed...), nil
	}, func(id [32]byte, sealed []byte) (PartKey, error) {
		seen++
		return PartKey{Run: run, Seq: int64(seen), Wrapped: append([]byte("w-"), sealed...)}, nil
	})
	if err != nil || seen != 2 {
		t.Errorf("Rekey: %v, %d parts seen", err, seen)
	}
	if k, err := d.Key(run); err != nil || string(k) != "new-run" {
		t.Errorf("resealed key of the run: %q, %v", k, err)
	}
	if p, _, _ := d.Part(p1.ID); p.Key.Sealed != nil || p.Key.Run != run || string(p.Key.Wrapped) != "w-k1" {
		t.Errorf("wrapped key: %+v", p.Key)
	}
	if err := d.Rekey(func(int64, []byte) ([]byte, error) { return nil, errors.New("boom") }, nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("Rekey error: %v", err)
	}
	if k, _ := d.Key(run); string(k) != "new-run" {
		t.Errorf("key after a failed rekey: %q, want unchanged", k)
	}
	if size, err := d.PartsSize(); err != nil || size != 400 {
		t.Errorf("PartsSize: %d, %v; want 400", size, err)
	}
	orphan := mkPart('o', 1)
	addParts(t, d, orphan)
	if freed, err := d.DeleteUnreferencedParts(); err != nil || len(freed) != 1 || freed[0].ID != orphan.ID {
		t.Errorf("DeleteUnreferencedParts: %v, %v; want only the orphan", freed, err)
	}
	if freed, err := d.DeleteUnreferencedParts(); err != nil || len(freed) != 0 {
		t.Errorf("DeleteUnreferencedParts again: %v, %v", freed, err)
	}
	if size, err := d.PartsSize(); err != nil || size != 400 {
		t.Errorf("PartsSize: %d, %v; want 400", size, err)
	}
}

func TestSplitPart(t *testing.T) {
	d := open(t)
	p, x, y := mkPart('p', 5), mkPart('x', 1), mkPart('y', 1)
	addParts(t, d, p, x, y)
	file, _ := d.AddFile(0, []byte("f"), 5)
	v1 := addVersion(t, d, file, 1, 1, x, p, y)
	v2 := addVersion(t, d, file, 2, 2, p, p)

	for _, k := range []int{0, 5} {
		if _, _, _, err := p.Split(k); err == nil || !strings.Contains(err.Error(), "want 1..4") {
			t.Errorf("Split(%d): %v", k, err)
		}
	}
	a, b, off, err := p.Split(2)
	if err != nil {
		t.Fatal(err)
	}
	if off != 300 || a.Size != 300 || b.Size != 1200 {
		t.Errorf("offset %d, sizes %d and %d; want 300, 300, 1200", off, a.Size, b.Size)
	}
	if a.ID != NewPart(PartKey{}, p.Frames[:2]).ID {
		t.Error("a.ID is not the ID of the first two frames")
	}
	if !slices.Equal(a.Frames, p.Frames[:2]) || !slices.Equal(b.Frames, p.Frames[2:]) || !bytes.Equal(a.Key.Sealed, p.Key.Sealed) {
		t.Error("halves do not carry the frames and key of the original")
	}
	if err := d.SplitPart(&x, &a, &b); err == nil || !strings.Contains(err.Error(), "not its halves") {
		t.Errorf("split with foreign halves: %v", err)
	}
	if err := d.SplitPart(&p, &a, &b); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := d.Part(p.ID); ok {
		t.Error("original part still present")
	}
	for _, h := range []Part{a, b} {
		got, ok, err := d.Part(h.ID)
		if err != nil || !ok {
			t.Fatalf("half %x: %v, %v", h.ID, ok, err)
		}
		if !reflect.DeepEqual(got, h) {
			t.Errorf("half %x stored as %+v, want %+v", h.ID, got, h)
		}
	}
	if ids, _ := d.VersionParts(v1); !slices.Equal(ids, [][32]byte{x.ID, a.ID, b.ID, y.ID}) {
		t.Errorf("v1 parts %x", ids)
	}
	if ids, _ := d.VersionParts(v2); !slices.Equal(ids, [][32]byte{a.ID, b.ID, a.ID, b.ID}) {
		t.Errorf("v2 parts %x", ids)
	}
	if err := d.SplitPart(&p, &a, &b); err == nil || !strings.Contains(err.Error(), "not in the database") {
		t.Errorf("split of a deleted part: %v", err)
	}
	// Split the second half again: the middle piece.
	b1, b2, off, err := b.Split(1)
	if err != nil || off != 300 {
		t.Fatalf("Split(1) of b: offset %d, %v", off, err)
	}
	if err := d.SplitPart(&b, &b1, &b2); err != nil {
		t.Fatal(err)
	}
	if ids, _ := d.VersionParts(v1); !slices.Equal(ids, [][32]byte{x.ID, a.ID, b1.ID, b2.ID, y.ID}) {
		t.Errorf("v1 parts after second split %x", ids)
	}
}

// TestValueOrder plays the example of spec section 8: versions ABC, DBC,
// DBE of one file give the groups A, C, DBE, deleted in that order after
// everything of lower priority.
func TestValueOrder(t *testing.T) {
	d := open(t)
	var ps = map[byte]Part{}
	for _, tag := range []byte("ABCDEF") {
		ps[tag] = mkPart(tag, 1)
		addParts(t, d, ps[tag])
	}
	f5, _ := d.AddFile(0, []byte("prio 5"), 5)
	f50, _ := d.AddFile(0, []byte("prio 50"), 50)
	dirA, _ := d.AddFile(0, []byte("dir a"), 5)
	dirB, _ := d.AddFile(0, []byte("dir b"), 5)
	v1 := addVersion(t, d, f5, 1, 1, ps['A'], ps['B'], ps['C'])
	v2 := addVersion(t, d, f5, 2, 2, ps['D'], ps['B'], ps['C'])
	v3 := addVersion(t, d, f5, 3, 3, ps['D'], ps['B'], ps['E'])
	v50 := addVersion(t, d, f50, 1, 3, ps['F'])
	vDirA := addVersion(t, d, dirA, 1, 3)
	vDirB := addVersion(t, d, dirB, 1, 3)

	if _, err := d.VersionsByValue(2); err == nil || !strings.Contains(err.Error(), "reach backup 3") {
		t.Errorf("value order relative to an old backup: %v", err)
	}
	// Priority 50 first; then weight 0 directories by id; then weights
	// 1*300, 2*300, 3*300.
	want := []int64{v50, vDirA, vDirB, v3, v2, v1}
	if got, err := d.VersionsByValue(3); err != nil || !slices.Equal(got, want) {
		t.Errorf("VersionsByValue: %v, %v; want %v", got, err, want)
	}

	if err := d.RecountGroupSeq(3); err != nil {
		t.Fatal(err)
	}
	wantSeq := map[byte]int64{'F': 1, 'D': 4, 'B': 4, 'E': 4, 'C': 5, 'A': 6}
	for tag, seq := range wantSeq {
		p, ok, err := d.Part(ps[tag].ID)
		if err != nil || !ok {
			t.Fatalf("part %c: %v, %v", tag, ok, err)
		}
		if p.GroupSeq != seq {
			t.Errorf("group_seq of %c is %d, want %d", tag, p.GroupSeq, seq)
		}
	}

	// Delete from the end of the order and watch the groups appear.
	for _, c := range []struct {
		v    int64
		want string
	}{{v1, "A"}, {v2, "C"}, {v3, "BDE"}} {
		freed, err := d.DeleteVersion(c.v)
		if err != nil {
			t.Fatal(err)
		}
		var tags []byte
		for _, p := range freed {
			tags = append(tags, p.Frames[0].MAC[0])
		}
		slices.Sort(tags)
		if string(tags) != c.want {
			t.Errorf("deleting version %d freed %q, want %q", c.v, tags, c.want)
		}
	}
	if _, err := d.DeleteVersion(v1); err == nil || !strings.Contains(err.Error(), "0 rows affected") {
		t.Errorf("delete twice: %v", err)
	}
	var left []byte
	err := d.ForEachPart(func(p *Part) error {
		left = append(left, p.Frames[0].MAC[0])
		return nil
	})
	if err != nil || string(left) != "F" {
		t.Errorf("parts left: %q, %v; want F", left, err)
	}
	if _, ok, _ := d.File(0, []byte("prio 5")); !ok {
		t.Error("file row removed with its versions")
	}
	// A version whose part is missing from parts is an inconsistency.
	fID := ps['F'].ID
	if _, err := d.sql.Exec("DELETE FROM parts WHERE id = ?", fID[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DeleteVersion(v50); err == nil || !strings.Contains(err.Error(), "missing from parts") {
		t.Errorf("delete with a missing part: %v", err)
	}
}

func TestForEachPart(t *testing.T) {
	d := open(t)
	addParts(t, d, mkPart('1', 1), mkPart('2', 2), mkPart('3', 3))
	var frames int
	if err := d.ForEachPart(func(p *Part) error { frames += len(p.Frames); return nil }); err != nil || frames != 6 {
		t.Errorf("frames %d, %v; want 6", frames, err)
	}
	stop := errors.New("stop")
	if err := d.ForEachPart(func(*Part) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("error from fn: %v", err)
	}
}

func TestDumpLoad(t *testing.T) {
	d := open(t)
	p := mkPart('p', 2)
	addParts(t, d, p)
	file, _ := d.AddFile(0, []byte("f"), 5)
	if _, err := d.AddBackup("one", ts); err != nil {
		t.Fatal(err)
	}
	v := addVersion(t, d, file, 1, 1, p)
	var buf bytes.Buffer
	if err := d.Dump(&buf); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.path + ".dump"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temporary dump file left behind: %v", err)
	}
	// The working copy is untouched.
	if _, err := d.AddBackup("two", ts); err != nil {
		t.Fatal(err)
	}
	d2, err := Load(bytes.NewReader(buf.Bytes()), filepath.Join(t.TempDir(), "loaded.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if bs, err := d2.Backups(); err != nil || len(bs) != 1 || bs[0].Name != "one" {
		t.Errorf("backups in the loaded copy: %v, %v", bs, err)
	}
	if got, ok, err := d2.Part(p.ID); err != nil || !ok || !reflect.DeepEqual(got, p) {
		t.Errorf("part in the loaded copy: %+v, %v, %v", got, ok, err)
	}
	if ids, err := d2.VersionParts(v); err != nil || !slices.Equal(ids, [][32]byte{p.ID}) {
		t.Errorf("version parts in the loaded copy: %x, %v", ids, err)
	}
	if _, err := Load(strings.NewReader("not zstd"), filepath.Join(t.TempDir(), "bad.db")); err == nil {
		t.Error("load of garbage succeeded")
	}
}

func TestBlobs(t *testing.T) {
	d := open(t)
	if v, ok, err := d.Blob("stats"); err != nil || ok || v != nil {
		t.Fatalf("missing blob: %q, %v, %v", v, ok, err)
	}
	for _, value := range []string{"first", "second"} {
		if err := d.SetBlob("stats", []byte(value)); err != nil {
			t.Fatal(err)
		}
		if v, ok, err := d.Blob("stats"); err != nil || !ok || string(v) != value {
			t.Errorf("blob after setting %q: %q, %v, %v", value, v, ok, err)
		}
	}
	var buf bytes.Buffer
	if err := d.Dump(&buf); err != nil {
		t.Fatal(err)
	}
	d2, err := Load(&buf, filepath.Join(t.TempDir(), "loaded.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if v, ok, err := d2.Blob("stats"); err != nil || !ok || string(v) != "second" {
		t.Errorf("blob after dump and load: %q, %v, %v", v, ok, err)
	}
}

// schema1 is the schema of version 1, before blobs and packs.
const schema1 = `
CREATE TABLE backups(n INTEGER PRIMARY KEY, name TEXT NOT NULL, started TEXT NOT NULL, finished TEXT);
CREATE TABLE files(id INTEGER PRIMARY KEY, parent_id INTEGER NOT NULL, name BLOB NOT NULL, priority INTEGER NOT NULL);
CREATE UNIQUE INDEX files_parent_name ON files(parent_id, name);
CREATE TABLE versions(id INTEGER PRIMARY KEY, file_id INTEGER NOT NULL, first_n INTEGER NOT NULL, last_n INTEGER NOT NULL,
	mode INTEGER NOT NULL, uid INTEGER NOT NULL, gid INTEGER NOT NULL, user BLOB, grp BLOB, size INTEGER NOT NULL,
	mtime INTEGER NOT NULL, symlink BLOB);
CREATE INDEX versions_file ON versions(file_id, last_n);
CREATE TABLE version_parts(version_id INTEGER NOT NULL, pos INTEGER NOT NULL, part_id BLOB NOT NULL,
	PRIMARY KEY(version_id, pos)) WITHOUT ROWID;
CREATE INDEX version_parts_part ON version_parts(part_id);
CREATE TABLE parts(id BLOB PRIMARY KEY, key_sealed BLOB NOT NULL, size INTEGER NOT NULL, frames BLOB NOT NULL,
	group_seq INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID;
PRAGMA user_version = 1;
`

// TestUpgradeFrom1: a database of schema 1 gets blobs and packs, and its
// rows keep what they had, the parts as objects of their own.
func TestUpgradeFrom1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	p := mkPart('o', 2)
	if _, err := old.Exec(schema1); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec("INSERT INTO backups(n, name, started) VALUES (1, 'old', ?)", ts); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec("INSERT INTO parts(id, key_sealed, size, frames) VALUES (?, ?, ?, ?)", p.ID[:], p.Key.Sealed, p.Size, packFrames(p.Frames)); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec("INSERT INTO files(id, parent_id, name, priority) VALUES (1, 0, x'01', 0)"); err != nil {
		t.Fatal(err)
	}
	old.Close()
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var v int
	if err := d.sql.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != schemaVersion {
		t.Errorf("user_version %d, %v; want %d", v, err, schemaVersion)
	}
	if bs, err := d.Backups(); err != nil || len(bs) != 1 || bs[0].N != 1 {
		t.Errorf("backups after the upgrade: %+v, %v", bs, err)
	}
	got, ok, err := d.Part(p.ID)
	if err != nil || !ok || got.Packed() || got.ZBest || !slices.Equal(got.Frames, p.Frames) {
		t.Errorf("part after the upgrade: %+v, %v, %v", got, ok, err)
	}
	if err := d.SetBlob("stats", []byte("x")); err != nil {
		t.Errorf("set a blob after the upgrade: %v", err)
	}
	if packs, err := d.Packs(); err != nil || len(packs) != 0 {
		t.Errorf("packs after the upgrade: %v, %v", packs, err)
	}
}

// openRaw opens a SQLite file as it is, without preparing it.
func openRaw(path string) (*sql.DB, error) {
	return sql.Open("sqlite", path)
}
