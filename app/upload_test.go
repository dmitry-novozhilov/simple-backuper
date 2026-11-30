package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// slowStorage delays the uploads of parts and counts how many go at once.
// before, if set, runs at the start of every such upload with its number,
// counted from 1, and may fail it.
type slowStorage struct {
	storage.Backend
	delay  time.Duration
	before func(n int) error

	mu        sync.Mutex
	puts, now int
	most      int
}

func (s *slowStorage) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if !strings.HasPrefix(name, meta.PartPrefix) {
		return s.Backend.Put(ctx, name, r, size)
	}
	s.mu.Lock()
	s.puts++
	n := s.puts
	s.now++
	s.most = max(s.most, s.now)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.now--
		s.mu.Unlock()
	}()
	if s.before != nil {
		if err := s.before(n); err != nil {
			return err
		}
	}
	time.Sleep(s.delay)
	return s.Backend.Put(ctx, name, r, size)
}

// Sent passes the count of the storage through, for the display.
func (s *slowStorage) Sent() int64 {
	if c, ok := s.Backend.(storage.Counter); ok {
		return c.Sent()
	}
	return 0
}

func (bs *bsite) backupThrough(st *slowStorage, opts BackupOptions) (string, error) {
	bs.out.Reset()
	bs.errs.Reset()
	env := &Env{ConfigPath: bs.cfg, Stdout: &bs.out, Stderr: &bs.errs, wrap: func(b storage.Backend) storage.Backend {
		st.Backend = b
		return st
	}}
	err := Backup(context.Background(), env, opts)
	return bs.out.String(), err
}

// setUploads adds uploads to the config.
func (bs *bsite) setUploads(n int) {
	bs.t.Helper()
	raw, err := os.ReadFile(bs.cfg)
	if err != nil {
		bs.t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte("{"), []byte("{\n    \"uploads\": "+strconv.Itoa(n)+","), 1)
	if err := os.WriteFile(bs.cfg, raw, 0o600); err != nil {
		bs.t.Fatal(err)
	}
}

// readsBack checks that the latest backup holds every file as written.
func (bs *bsite) readsBack(n int64, content map[string][]byte) {
	bs.t.Helper()
	d := bs.dump(n)
	bs.consistent(d)
	tree := bs.tree(d)
	for name, data := range content {
		vs := tree[name].versions
		if len(vs) == 0 {
			bs.t.Errorf("%s has no version", name)
			continue
		}
		if got := bs.readBack(d, vs[len(vs)-1]); !bytes.Equal(got, data) {
			bs.t.Errorf("%s reads back wrong", name)
		}
	}
}

func TestUploadsInParallel(t *testing.T) {
	bs := newBackupSite(t)
	bs.setUploads(4)
	content := bs.writeFiles(30, 1)
	st := &slowStorage{delay: 20 * time.Millisecond}
	out, err := bs.backupThrough(st, BackupOptions{})
	if err != nil {
		t.Fatalf("backup: %v\n%s", err, bs.errs.String())
	}
	if st.puts != 30 || st.most < 2 || st.most > 4 {
		t.Errorf("%d parts uploaded, %d at most at once; want 30, 2..4", st.puts, st.most)
	}
	if !strings.Contains(out, "uploaded") || !strings.Contains(out, "in 30 parts") {
		t.Errorf("output:\n%s", out)
	}
	bs.readsBack(1, content)

	// The bytes in flight are bounded too: two parts of 20 KiB fit
	// under 50 KB, a third does not.
	old := uploadBytes
	uploadBytes = 50e3
	t.Cleanup(func() { uploadBytes = old })
	content = bs.writeFiles(30, 100)
	st = &slowStorage{delay: 20 * time.Millisecond}
	if _, err := bs.backupThrough(st, BackupOptions{}); err != nil {
		t.Fatal(err)
	}
	if st.most != 2 {
		t.Errorf("%d parts at most at once under %d bytes, want 2", st.most, uploadBytes)
	}
	bs.readsBack(2, content)
}

// A part in flight is found by the frame index, and splitting it waits
// for it to land.
func TestUploadsSplitInFlight(t *testing.T) {
	bs := newBackupSite(t)
	a := randomBytes(1, 300<<10)
	b := append(append([]byte(nil), a[100<<10:200<<10]...), randomBytes(2, 10<<10)...)
	bs.write("a.bin", a)
	bs.write("b.bin", b)
	st := &slowStorage{before: func(n int) error {
		if n == 1 {
			time.Sleep(200 * time.Millisecond) // a.bin's part, while b.bin is read
		}
		return nil
	}}
	out, err := bs.backupThrough(st, BackupOptions{Verbose: true})
	if err != nil {
		t.Fatalf("backup: %v\n%s", err, bs.errs.String())
	}
	if !strings.Contains(out, "b.bin: stored in") || !strings.Contains(out, " 1 reused, 2 splits\n") {
		t.Errorf("b.bin must reuse the middle of a.bin's part:\n%s", out)
	}
	bs.readsBack(1, map[string][]byte{"a.bin": a, "b.bin": b})
}

// A split of a part that a waiting version lists carries over to it.
func TestUploadsSplitWaiting(t *testing.T) {
	bs := newBackupSite(t)
	c := randomBytes(1, 600<<10)
	bs.write("c.bin", c)
	bs.mustBackup(BackupOptions{})

	// x.bin takes the middle of c.bin's part and waits for its first new
	// part, the frame cut from the middle of one of c.bin's;
	// y.bin then cuts the middle of that middle.
	x := append(append([]byte(nil), c[100<<10:500<<10]...), randomBytes(2, 10<<10)...)
	y := append(append([]byte(nil), c[200<<10:400<<10]...), randomBytes(3, 10<<10)...)
	bs.write("x.bin", x)
	bs.write("y.bin", y)
	st := &slowStorage{before: func(n int) error {
		if n == 1 {
			time.Sleep(200 * time.Millisecond) // x.bin's new part, while y.bin is read
		}
		return nil
	}}
	out, err := bs.backupThrough(st, BackupOptions{Verbose: true})
	if err != nil {
		t.Fatalf("backup: %v\n%s", err, bs.errs.String())
	}
	if !strings.Contains(out, "x.bin: stored in 3 parts: 2 new, 1 reused, 2 splits") || !strings.Contains(out, "y.bin: stored in 3 parts: 2 new, 1 reused, 2 splits") {
		t.Errorf("output:\n%s", out)
	}
	bs.readsBack(2, map[string][]byte{"c.bin": c, "x.bin": x, "y.bin": y})
}

// A failed upload stops the backup; what landed is saved, the versions
// listing what did not are not, and the next run finishes the job.
func TestUploadsFail(t *testing.T) {
	bs := newBackupSite(t)
	content := bs.writeFiles(20, 1)
	injected := errors.New("injected failure")
	st := &slowStorage{delay: 5 * time.Millisecond, before: func(n int) error {
		if n == 5 {
			return injected
		}
		return nil
	}}
	out, err := bs.backupThrough(st, BackupOptions{Verbose: true})
	if !errors.Is(err, injected) || !strings.Contains(err.Error(), "the progress is saved") {
		t.Fatalf("backup with a failed upload: %v", err)
	}
	d := bs.saved()
	bs.consistent(d)
	unfinished(t, d)
	// A file is said to be stored when its version is in the database,
	// and not stored when its part failed; which part fails depends on
	// the order the uploads reach Put in.
	tree := bs.tree(d)
	dropped := 0
	for name := range content {
		said, has := strings.Contains(out, name+": stored in"), len(tree[name].versions) > 0
		if said != has {
			t.Errorf("%s: said to be stored %v, has a version %v", name, said, has)
		}
		if strings.Contains(out, name+": not stored: a part of it failed to upload") {
			dropped++
			if has {
				t.Errorf("%s: said not to be stored, has a version", name)
			}
		}
	}
	if dropped != 1 {
		t.Errorf("%d files said not to be stored, want 1:\n%s", dropped, out)
	}
	out = bs.mustBackup(BackupOptions{})
	if !strings.Contains(out, "Database db/0.0000000000000000.1 from the local copy") || !strings.Contains(out, "Continuing backup 1") {
		t.Errorf("continued backup:\n%s", out)
	}
	bs.readsBack(1, content)
}

// Deletion for space keeps off the parts of a version waiting for its
// upload: deleting the only other version listing one would free it.
func TestUploadsHeldParts(t *testing.T) {
	bs := newBackupSite(t)
	v1, v2 := randomBytes(1, 100<<10), randomBytes(2, 400<<10)
	bs.write("a.bin", v1)
	bs.write("d.bin", randomBytes(3, 300<<10))
	bs.mustBackup(BackupOptions{})
	bs.write("a.bin", v2)
	bs.mustBackup(BackupOptions{})

	// a.bin@2 weighs more than a.bin@1 at twice the rank and than d.bin,
	// so it is the first to go. a.bin@3 reuses most of its frames, and
	// waits for its new part while b.bin needs room.
	var used int64
	for _, o := range bs.objects("") {
		if strings.HasPrefix(o.Name, meta.PartPrefix) || strings.HasPrefix(o.Name, meta.DBPrefix) {
			used += o.Size
		}
	}
	bs.setLimit(used + 120e3)
	v3 := append(append([]byte(nil), v2...), randomBytes(4, 40<<10)...)
	bs.write("a.bin", v3)
	b := randomBytes(5, 300<<10)
	bs.write("b.bin", b)
	if err := os.Remove(filepath.Join(bs.data, "d.bin")); err != nil {
		t.Fatal(err)
	}
	second := make(chan struct{})
	st := &slowStorage{before: func(n int) error {
		switch n {
		case 1: // a.bin's new part: in flight until b.bin's goes
			select {
			case <-second:
			case <-time.After(5 * time.Second):
				t.Error("the second upload did not start")
			}
		case 2:
			close(second)
		}
		return nil
	}}
	out, err := bs.backupThrough(st, BackupOptions{})
	if err != nil {
		t.Fatalf("backup: %v\n%s", err, bs.errs.String())
	}
	if !strings.Contains(out, "Deleted for space: 1 versions") {
		t.Errorf("output:\n%s", out)
	}
	d := bs.dump(3)
	bs.consistent(d)
	tree := bs.tree(d)
	if vs := tree["a.bin"].versions; len(vs) != 3 {
		t.Errorf("a.bin has %d versions, want 3", len(vs))
	} else {
		for i, want := range [][]byte{v1, v2, v3} {
			if got := bs.readBack(d, vs[i]); !bytes.Equal(got, want) {
				t.Errorf("a.bin@%d reads back wrong", i+1)
			}
		}
	}
	if vs := tree["d.bin"].versions; len(vs) != 0 {
		t.Errorf("d.bin has %d versions, want 0: it goes for space", len(vs))
	}
	if got := bs.readBack(d, tree["b.bin"].versions[0]); !bytes.Equal(got, b) {
		t.Error("b.bin reads back wrong")
	}
}

// The display sees a part going up while its Put runs, and the bytes the
// storage has sent.
func TestUploadsGauge(t *testing.T) {
	bs := newBackupSite(t)
	bs.setUploads(2)
	bs.write("a.bin", randomBytes(20, 100<<10))
	started, release := make(chan struct{}), make(chan struct{})
	st := &slowStorage{before: func(n int) error {
		if n == 1 {
			close(started)
			<-release
		}
		return nil
	}}
	env := bs.env(bs.cfg)
	env.Stderr, env.Progress = &bs.errs, new(ProgressReader)
	env.wrap = func(b storage.Backend) storage.Backend {
		st.Backend = b
		return st
	}
	done := make(chan error, 1)
	go func() {
		done <- Backup(context.Background(), env, BackupOptions{Name: "gauge"})
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("backup ended before uploading the part: %v", err)
	}
	live, attached := env.Progress.Snapshot()
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("backup: %v\n%s", err, bs.errs.String())
	}
	if !attached || live.Backup == nil || live.Backup.Number != 1 || live.Backup.Name != "gauge" {
		t.Fatalf("no live backup: %+v", live)
	}
	if u := live.Backup.Uploads; !u.Known || u.Max != 2 || u.Budget != uploadBytes || u.Parts != 1 || u.Bytes < 100<<10 || !u.CountsSent {
		t.Errorf("while a part goes up: %+v", u)
	}
	s, ok := env.Progress.Snapshot()
	if !ok || s.Backup == nil || s.Items != 2 || s.Bytes != 100<<10 || !slices.ContainsFunc(s.Events, func(e ProgressEvent) bool {
		return e.Kind == "stored" && filepath.Base(e.Path) == "a.bin"
	}) {
		t.Fatalf("final backup progress: %+v", s)
	}
	if u := s.Backup.Uploads; u.Parts != 0 || u.Bytes != 0 || u.Sent < 100<<10 || u.Waiting != 0 || u.Earlier != 0 {
		t.Errorf("after the backup: %+v", u)
	}
}

// show counts the versions waiting, and the parts going up that the map
// of the file being read does not show.
func TestUploadsShow(t *testing.T) {
	b := &backup{fileSeq: 3, inMap: map[[32]byte]mapSpan{{1}: {3, 0, 10}, {2}: {2, 0, 10}, {3}: {3, 10, 20}}}
	b.live.file = "/data/x"
	u := &uploads{b: b, flying: map[[32]byte]*flight{{1}: {}, {2}: {}, {3}: {}, {4}: {}}, waiting: make([]waitingVersion, 2)}
	u.flying[[32]byte{3}].back.Store(true)
	var v view
	u.show(&v)
	// 2 is of an earlier file, 4 of none on the map; 1 is on the map,
	// and 3 has landed though the walk has not heard yet.
	if v.upWaiting != 2 || v.upEarlier != 2 {
		t.Errorf("waiting %d, earlier %d; want 2, 2", v.upWaiting, v.upEarlier)
	}
	// Between files no map is shown.
	b.live.file = ""
	if u.show(&v); v.upEarlier != 3 {
		t.Errorf("between files: earlier %d, want 3", v.upEarlier)
	}
}
