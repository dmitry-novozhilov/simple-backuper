package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/compression"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/klauspost/compress/zstd"
)

// TestMain runs the tests with two compressing goroutines: enough for the
// pool to work, where one per processor would make every backup of every
// test allocate encoders for all of them.
//
// Small parts are objects of their own unless a test packs them: most
// tests reach for the objects of parts by their names.
func TestMain(m *testing.M) {
	compressWorkers = min(compressWorkers, 2)
	packThreshold = 0
	os.Exit(m.Run())
}

// preSite is a read-ahead over a directory, with what it needs of a
// backup and nothing else.
type preSite struct {
	t   *testing.T
	b   *backup
	p   *prefetch
	dir string
}

func newPreSite(t *testing.T) *preSite {
	t.Helper()
	hk := crypt.NewHostKey()
	ch, err := cdc.New(hk.Gear(), testCDC)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := newEncoders(2)
	if err != nil {
		t.Fatal(err)
	}
	b := &backup{session: &session{hk: hk}, chunker: ch, dict: newDict(), zstats: compression.New(1), enc: enc}
	b.pre = newPrefetch(context.Background(), b, 2)
	t.Cleanup(func() {
		b.pre.close()
		enc.close()
	})
	return &preSite{t, b, b.pre, t.TempDir()}
}

func (ps *preSite) write(name string, data []byte) string {
	ps.t.Helper()
	path := filepath.Join(ps.dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		ps.t.Fatal(err)
	}
	return path
}

// cut is the frames of data as the chunker cuts them.
func (ps *preSite) cut(data []byte) [][]byte {
	ps.t.Helper()
	rd := ps.b.chunker.NewReader(bytes.NewReader(data))
	var out [][]byte
	for {
		f, err := rd.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			ps.t.Fatal(err)
		}
		out = append(out, slices.Clone(f))
	}
}

// drain takes every frame of a source, checking what it says of each.
func (ps *preSite) drain(src source) [][]byte {
	ps.t.Helper()
	defer src.close()
	dec, err := zstd.NewReader(nil)
	if err != nil {
		ps.t.Fatal(err)
	}
	defer dec.Close()
	var out [][]byte
	for {
		f, err := src.next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			ps.t.Fatal(err)
		}
		if f.mac != ps.b.hk.MAC(f.plain) {
			ps.t.Errorf("frame %d: MAC of another plaintext", len(out))
		}
		if f.ready != nil {
			<-f.ready
			if f.z != nil {
				if plain, err := dec.DecodeAll(f.z, nil); err != nil || !bytes.Equal(plain, f.plain) {
					ps.t.Errorf("frame %d: compressed into something else: %v", len(out), err)
				}
			}
		}
		out = append(out, slices.Clone(f.plain))
		src.release(f)
	}
}

func (ps *preSite) held() int64 {
	ps.p.mu.Lock()
	defer ps.p.mu.Unlock()
	return ps.p.held
}

// TestPrefetchOrder: the walk takes the announced files it reads, passes
// the others, and reads itself one it did not announce; each gives the
// frames of its content.
func TestPrefetchOrder(t *testing.T) {
	ps := newPreSite(t)
	data := map[string][]byte{"a": prose(1, 100<<10), "b": prose(2, 50<<10), "c": randomBytes(3, 70<<10), "d": prose(4, 30<<10)}
	paths := map[string]string{}
	for name, d := range data {
		paths[name] = ps.write(name, d)
	}
	ps.p.announce([]string{paths["a"], paths["b"], paths["c"]})
	for _, name := range []string{"a", "b", "c", "d"} {
		if name == "b" {
			ps.p.pass(paths[name]) // the walk found it unchanged after all
			continue
		}
		src, err := ps.p.take(paths[name])
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := src.(*ahead); ok != (name != "d") {
			t.Errorf("%s: read ahead %v", name, ok)
		}
		if got, want := ps.drain(src), ps.cut(data[name]); !slices.EqualFunc(got, want, bytes.Equal) {
			t.Errorf("%s: %d frames, want %d", name, len(got), len(want))
		}
		ps.p.pass(paths[name])
	}
	if h := ps.held(); h != 0 {
		t.Errorf("%d bytes held after everything was taken or passed", h)
	}

	// A file that fails is an error of the file, read ahead or not.
	missing := filepath.Join(ps.dir, "missing")
	ps.p.announce([]string{missing})
	src, err := ps.p.take(missing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.next(); !errors.As(err, new(fileError)) {
		t.Errorf("a missing file read ahead: %v", err)
	}
	src.close()
	if _, err := ps.p.take(missing); !errors.As(err, new(fileError)) {
		t.Errorf("a missing file read here: %v", err)
	}
}

// TestPrefetchIndex: a frame the index has is not compressed ahead; the
// others are, and decompress to themselves.
func TestPrefetchIndex(t *testing.T) {
	ps := newPreSite(t)
	data := prose(5, 200<<10)
	frames := ps.cut(data)
	if len(frames) < 3 {
		t.Fatalf("%d frames", len(frames))
	}
	known := ps.b.hk.MAC(frames[1])
	p := db.NewPart(db.PartKey{}, []db.Frame{{MAC: known}})
	ps.b.dict.add(&p)
	path := ps.write("f.txt", data)
	ps.p.announce([]string{path})
	src, err := ps.p.take(path)
	if err != nil {
		t.Fatal(err)
	}
	defer src.close()
	for i := 0; ; i++ {
		f, err := src.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if f.mac == known {
			if f.chosen || f.ready != nil {
				t.Errorf("frame %d, which the index has: chosen %v, compressed ahead %v", i, f.chosen, f.ready != nil)
			}
		} else if !f.chosen || f.choice != compression.Best || f.ready == nil {
			t.Errorf("frame %d: chosen %v as %v, compressed ahead %v; want at best", i, f.chosen, f.choice, f.ready != nil)
		} else if <-f.ready; f.z == nil || len(f.z) >= len(f.plain) {
			t.Errorf("frame %d of text: %d bytes compressed of %d", i, len(f.z), len(f.plain))
		}
		if f.sig != compression.Text {
			t.Errorf("frame %d: signature %q", i, f.sig)
		}
		src.release(f)
	}
	if c := ps.b.zstats.Class(compression.Extension, "txt", ""); c == nil || c.Plain != int64(len(data)-len(frames[1])) {
		t.Errorf("measured %+v, want the %d bytes compressed", c, len(data)-len(frames[1]))
	}
}

// TestPrefetchBudget: what is read ahead stays within prefetchBytes and
// a frame, and a file passed or a read-ahead closed lets go of it.
func TestPrefetchBudget(t *testing.T) {
	defer func(v int64) { prefetchBytes = v }(prefetchBytes)
	prefetchBytes = 64 << 10
	ps := newPreSite(t)
	data := prose(6, 1<<20)
	// The index has every frame: nothing to compress holds the reading
	// back, the budget alone does.
	var known []db.Frame
	for _, f := range ps.cut(data) {
		known = append(known, db.Frame{MAC: ps.b.hk.MAC(f)})
	}
	p := db.NewPart(db.PartKey{}, known)
	ps.b.dict.add(&p)
	a, b := ps.write("a.txt", data), ps.write("b.txt", data)
	ps.p.announce([]string{a, b})
	for start := time.Now(); ps.held() < prefetchBytes && time.Since(start) < 5*time.Second; {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // for the reading to overshoot, if it would
	src, err := ps.p.take(a)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		if h := ps.held(); h > prefetchBytes+int64(testCDC.Max) {
			t.Fatalf("%d bytes held, the bound is %d and a frame", h, prefetchBytes)
		}
		f, err := src.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n += len(f.plain)
		src.release(f)
	}
	src.close()
	if n != len(data) {
		t.Errorf("read %d bytes of %d", n, len(data))
	}
	ps.p.pass(a)
	// b is read ahead as far as the budget lets it, then passed.
	for start := time.Now(); ps.held() < prefetchBytes && time.Since(start) < 5*time.Second; {
		time.Sleep(time.Millisecond)
	}
	ps.p.pass(b)
	if h := ps.held(); h != 0 {
		t.Errorf("%d bytes held after the file was passed", h)
	}
	// A read-ahead waiting for room closes.
	c := ps.write("c.txt", data)
	ps.p.announce([]string{c})
	for start := time.Now(); ps.held() < prefetchBytes && time.Since(start) < 5*time.Second; {
		time.Sleep(time.Millisecond)
	}
	done := make(chan struct{})
	go func() { ps.p.close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("close hangs while the reading waits for room")
	}
}

// TestPrefetchBackup: a backup compresses the files of a directory on
// several goroutines at once and reads ahead only what it reads: not a
// file whose ctime alone changed, and an unchanged one not at all.
func TestPrefetchBackup(t *testing.T) {
	defer func(v int) { compressWorkers = v }(compressWorkers)
	compressWorkers = 4
	var mu sync.Mutex
	var active, most atomic.Int32
	compressHook = func() {
		n := active.Add(1)
		mu.Lock()
		most.Store(max(most.Load(), n))
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		active.Add(-1)
	}
	var read []string
	readAheadHook = func(path string) {
		mu.Lock()
		read = append(read, filepath.Base(path))
		mu.Unlock()
	}
	defer func() { compressHook, readAheadHook = nil, nil }()

	bs := newBackupSite(t)
	content := map[string][]byte{}
	for i := range 8 {
		name := string(rune('a'+i)) + ".txt"
		content[name] = prose(int64(10+i), 20<<10)
		bs.write(name, content[name])
	}
	bs.mustBackup(BackupOptions{})
	if most.Load() < 2 {
		t.Errorf("at most %d frames compressed at once", most.Load())
	}
	if len(read) != 8 {
		t.Errorf("read ahead %q, want the 8 files", read)
	}
	d := bs.dump(1)
	tree := bs.tree(d)
	for name, want := range content {
		vs := tree[name].versions
		if len(vs) != 1 || !bytes.Equal(bs.readBack(d, vs[0]), want) {
			t.Errorf("%s reads back different", name)
		}
	}

	time.Sleep(10 * time.Millisecond)
	if err := os.Chmod(filepath.Join(bs.data, "a.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	content["b.txt"] = prose(30, 25<<10)
	bs.write("b.txt", content["b.txt"])
	content["z.txt"] = prose(31, 5<<10)
	bs.write("z.txt", content["z.txt"])
	read = nil
	bs.mustBackup(BackupOptions{})
	if slices.Sort(read); !slices.Equal(read, []string{"b.txt", "z.txt"}) {
		t.Errorf("read ahead %q, want b.txt and z.txt", read)
	}
	d = bs.dump(2)
	tree = bs.tree(d)
	for name, want := range content {
		vs := tree[name].versions
		if len(vs) == 0 || !bytes.Equal(bs.readBack(d, vs[len(vs)-1]), want) {
			t.Errorf("%s reads back different", name)
		}
	}
}

// TestWorkers: one compressing goroutine per core, within GOMAXPROCS.
func TestWorkers(t *testing.T) {
	n := workers()
	if n < 1 || n > runtime.GOMAXPROCS(0) {
		t.Errorf("%d workers with GOMAXPROCS %d", n, runtime.GOMAXPROCS(0))
	}
	if c := cores(); c > 0 && n != min(c, runtime.GOMAXPROCS(0)) {
		t.Errorf("%d workers, %d cores, GOMAXPROCS %d", n, c, runtime.GOMAXPROCS(0))
	}
	t.Logf("%d cores, GOMAXPROCS %d, %d workers", cores(), runtime.GOMAXPROCS(0), n)
}
