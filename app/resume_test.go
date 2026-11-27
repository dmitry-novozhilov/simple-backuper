package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

func (bs *bsite) backupCtx(ctx context.Context, opts BackupOptions) (string, error) {
	bs.out.Reset()
	bs.errs.Reset()
	err := Backup(ctx, &Env{ConfigPath: bs.cfg, Stdout: &bs.out, Stderr: &bs.errs, zmin: bs.zmin}, opts)
	return bs.out.String(), err
}

// stopAfter returns a context and a hook that cancels it at the nth event
// of the kind.
func stopAfter(kind string, n int) (context.Context, func(string)) {
	ctx, cancel := context.WithCancel(context.Background())
	seen := 0
	return ctx, func(e string) {
		if e == kind {
			if seen++; seen == n {
				cancel()
			}
		}
	}
}

// writeFiles writes f00.bin.. with content of the given seed base.
func (bs *bsite) writeFiles(n int, seed int64) map[string][]byte {
	content := map[string][]byte{}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("f%02d.bin", i)
		content[name] = randomBytes(seed+int64(i), 20<<10)
		bs.write(name, content[name])
	}
	return content
}

func countParts(d *db.DB) int {
	n := 0
	d.ForEachPart(func(*db.Part) error { n++; return nil })
	return n
}

func unfinished(t *testing.T, d *db.DB) db.Backup {
	t.Helper()
	backups, err := d.Backups()
	if err != nil {
		t.Fatal(err)
	}
	last := backups[len(backups)-1]
	if last.Finished != "" {
		t.Fatalf("backup %d is finished, want unfinished", last.N)
	}
	return last
}

// A frame repeated within a file makes the index point to its last
// occurrence. Settling a run may split the part, after which an index
// entry looked up before is stale: reuse must look up after settling.
func TestBackupRepeatedFrames(t *testing.T) {
	bs := newBackupSite(t)
	block := randomBytes(1, 40<<10)
	v1 := bytes.Repeat(block, 8)
	bs.write("rep.bin", v1)
	bs.mustBackup(BackupOptions{})
	time.Sleep(10 * time.Millisecond)
	v2 := append(append([]byte(nil), v1...), "tail"...)
	bs.write("rep.bin", v2)
	out := bs.mustBackup(BackupOptions{Verbose: true})
	d := bs.dump(2)
	bs.consistent(d)
	vs := bs.tree(d)["rep.bin"].versions
	if got := bs.readBack(d, vs[1]); !bytes.Equal(got, v2) {
		t.Fatal("rep.bin v2 reads back wrong")
	}
	if got := bs.readBack(d, vs[0]); !bytes.Equal(got, v1) {
		t.Fatal("rep.bin v1 reads back wrong")
	}
	// The run follows the old part through the repeats: one split, not
	// one per repeated frame.
	if !strings.Contains(out, "rep.bin: stored in 2 parts: 1 new, 1 reused, 1 splits") {
		t.Errorf("verbose output:\n%s", out)
	}
}

func TestBackupInterrupted(t *testing.T) {
	bs := newBackupSite(t)
	v1 := bs.writeFiles(10, 100)
	bs.mustBackup(BackupOptions{Name: "one"})
	time.Sleep(10 * time.Millisecond)
	v2 := bs.writeFiles(10, 200)

	// Stopped after the data directory and four files.
	ctx, hook := stopAfter("file", 5)
	_, err := bs.backupCtx(ctx, BackupOptions{Name: "two", hook: hook})
	if err == nil || !strings.Contains(err.Error(), "interrupted; the progress is saved, the next backup continues backup 2") {
		t.Fatalf("interrupted backup: %v\n%s", err, bs.errs.String())
	}
	if o := bs.objects(meta.LockName); len(o) != 0 {
		t.Errorf("lock left behind: %v", o)
	}
	// The progress saved on the way out goes up as deltas on db/1, and
	// the database stays as the local copy, for the next run not to
	// download it.
	if dumps := bs.objects("db/2"); len(dumps) != 0 {
		t.Errorf("a full dump of an unfinished backup: %v", dumps)
	}
	if deltas := bs.objects("db/1."); len(deltas) == 0 {
		t.Error("no deltas on db/1")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(bs.cfg), copyDB)); err != nil {
		t.Errorf("no local copy: %v", err)
	}
	d := bs.saved()
	bs.consistent(d)
	if b := unfinished(t, d); b.Name != "two" {
		t.Errorf("unfinished backup %+v", b)
	}
	tree := bs.tree(d)
	for name := range v2 {
		vs := tree[name].versions
		done := name < "f04"
		if got := vs[len(vs)-1].LastN == 2; got != done {
			t.Errorf("%s in backup 2: %v, want %v", name, got, done)
		}
	}

	// Meanwhile restore takes the newest finished backup, and ls marks
	// the other.
	to := filepath.Join(bs.dir, "restored")
	bs.mustRestore(RestoreOptions{Path: bs.data, To: to, Write: true})
	for name, data := range v1 {
		if got, _ := os.ReadFile(filepath.Join(to, name)); !bytes.Equal(got, data) {
			t.Errorf("%s restored from the default backup is not of backup one", name)
		}
	}
	out, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Ls(ctx, env, LsOptions{}) })
	if err != nil || !strings.Contains(out, "unfinished") {
		t.Errorf("ls: %v\n%s", err, out)
	}

	// Before the next run f01 changes again and f02 goes. The next run
	// continues backup 2 and keeps its name.
	time.Sleep(10 * time.Millisecond)
	v2["f01.bin"] = randomBytes(300, 20<<10)
	bs.write("f01.bin", v2["f01.bin"])
	if err := os.Remove(filepath.Join(bs.data, "f02.bin")); err != nil {
		t.Fatal(err)
	}
	delete(v2, "f02.bin")
	out = bs.mustBackup(BackupOptions{Name: "ignored", Verbose: true})
	for _, want := range []string{`Continuing backup 2 "two"`, `Backup 2 "two"`, "Continued after an interruption: 2 paths were already done", "f01.bin: stored"} {
		if !strings.Contains(out, want) {
			t.Errorf("continued backup lacks %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"f00.bin: stored", "f03.bin: stored"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("continued backup stored again: %q\n%s", unwanted, out)
		}
	}
	if !strings.Contains(bs.errs.String(), `the name "ignored" is not used`) {
		t.Errorf("stderr:\n%s", bs.errs.String())
	}
	d = bs.dump(2)
	bs.consistent(d)
	if b, err := d.Backups(); err != nil || len(b) != 2 || b[1].Finished == "" {
		t.Errorf("backups after continuing: %+v, %v", b, err)
	}
	tree = bs.tree(d)
	if vs := tree["f02.bin"].versions; len(vs) != 1 || vs[0].FirstN != 1 || vs[0].LastN != 1 {
		t.Errorf("removed f02.bin versions %+v, want backup 1 alone", vs)
	} else if got := bs.readBack(d, vs[0]); !bytes.Equal(got, v1["f02.bin"]) {
		t.Error("f02.bin reads back wrong from backup 1")
	}
	for name, data := range v2 {
		vs := tree[name].versions
		if len(vs) != 2 {
			t.Errorf("%s: %d versions, want 2", name, len(vs))
			continue
		}
		if got := bs.readBack(d, vs[1]); !bytes.Equal(got, data) {
			t.Errorf("%s reads back wrong from backup 2", name)
		}
	}
	if vs := tree["."].versions; len(vs) != 2 || vs[0].LastN != 1 || vs[1].FirstN != 2 {
		t.Errorf("data directory versions %+v: the extension to 2 must be taken back", vs)
	}
}

func TestBackupInterruptedInFile(t *testing.T) {
	old := maxPartLen
	maxPartLen = 16 << 10
	t.Cleanup(func() { maxPartLen = old })
	bs := newBackupSite(t)
	big := randomBytes(1, 200<<10)
	bs.write("big.bin", big)

	// Stopped after four parts of the file landed: they are saved without
	// a version, with those that were in flight then, and found again by
	// the next run.
	ctx, hook := stopAfter("part", 4)
	if _, err := bs.backupCtx(ctx, BackupOptions{hook: hook}); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("interrupted backup: %v", err)
	}
	d := bs.saved()
	bs.consistent(d)
	n := countParts(d)
	if n < 4 {
		t.Errorf("%d parts saved, want 4 or more", n)
	}
	out := bs.mustBackup(BackupOptions{Verbose: true})
	if !strings.Contains(out, "big.bin: stored in") || !strings.Contains(out, fmt.Sprintf(" %d reused, 0 splits", n)) {
		t.Errorf("continued backup, %d parts saved:\n%s", n, out)
	}
	d = bs.dump(1)
	bs.consistent(d)
	if got := bs.readBack(d, bs.tree(d)["big.bin"].versions[0]); !bytes.Equal(got, big) {
		t.Error("big.bin reads back wrong")
	}
	n = countParts(d)

	// A file stopped half stored and gone before the next run leaves
	// parts nobody needs: they are dropped at the end.
	bs.write("other.bin", randomBytes(2, 200<<10))
	ctx, hook = stopAfter("part", 3)
	if _, err := bs.backupCtx(ctx, BackupOptions{hook: hook}); err == nil {
		t.Fatal("interrupted backup succeeded")
	}
	half := countParts(bs.saved()) - n
	if half < 3 {
		t.Errorf("%d parts of other.bin saved, want 3 or more", half)
	}
	os.Remove(filepath.Join(bs.data, "other.bin"))
	out = bs.mustBackup(BackupOptions{})
	if !strings.Contains(out, fmt.Sprintf("Dropped %d parts no version needs", half)) {
		t.Errorf("continued backup, %d parts of other.bin saved:\n%s", half, out)
	}
	bs.consistent(bs.dump(2))
}

func TestBackupCrash(t *testing.T) {
	bs := newBackupSite(t)
	content := bs.writeFiles(10, 100)

	// A crash after six paths, with a checkpoint after each path and
	// part: the sixth path's part is in the last checkpoint, but its
	// version is not.
	seen := 0
	func() {
		defer func() { recover() }()
		bs.backup(BackupOptions{checkpointEvery: -1, hook: func(e string) {
			if e == "file" {
				if seen++; seen == 6 {
					panic("crash")
				}
			}
		}})
		t.Fatal("the crash did not happen")
	}()
	// A crash leaves its lock, which the same host and directory take
	// over; another directory of the same host does not.
	host, _ := os.Hostname()
	l := meta.NewLock(host, time.Now())
	l.Dir = filepath.Join(bs.dir, "elsewhere")
	lock := l.Encode()
	if err := bs.backend().Put(context.Background(), meta.LockName, bytes.NewReader(lock), int64(len(lock))); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.backup(BackupOptions{}); err == nil || !strings.Contains(err.Error(), "is locked by host") {
		t.Errorf("backup under a lock of another directory: %v", err)
	}
	l.Dir = bs.dir
	lock = l.Encode()
	if err := bs.backend().Put(context.Background(), meta.LockName, bytes.NewReader(lock), int64(len(lock))); err != nil {
		t.Fatal(err)
	}
	out := bs.mustBackup(BackupOptions{checkpointEvery: -1})
	if !strings.Contains(bs.errs.String(), "taking over the lock") {
		t.Errorf("stderr:\n%s", bs.errs.String())
	}
	for _, want := range []string{"Continuing backup 1", "Continued after an interruption: 5 paths were already done", "in 5 parts; reused", "in 1 parts; 0 splits", "Saved the progress"} {
		if !strings.Contains(out, want) {
			t.Errorf("backup after the crash lacks %q:\n%s", want, out)
		}
	}
	d := bs.dump(1)
	bs.consistent(d)
	tree := bs.tree(d)
	for name, data := range content {
		if got := bs.readBack(d, tree[name].versions[0]); !bytes.Equal(got, data) {
			t.Errorf("%s reads back wrong", name)
		}
	}
}
