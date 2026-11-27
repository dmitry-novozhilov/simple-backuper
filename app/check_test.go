package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// getLog notes the objects of parts that are read.
type getLog struct {
	storage.Backend
	mu    sync.Mutex
	names []string
}

func (g *getLog) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if strings.HasPrefix(name, meta.PartPrefix) {
		g.mu.Lock()
		g.names = append(g.names, name)
		g.mu.Unlock()
	}
	return g.Backend.Get(ctx, name, offset, length)
}

// checkReading runs check and returns its output and the objects of
// parts it read, sorted.
func (bs *bsite) checkReading(opts CheckOptions, passwords ...string) (string, []string, error) {
	bs.t.Helper()
	bs.out.Reset()
	bs.errs.Reset()
	env := bs.env(bs.cfg, passwords...)
	env.Stderr = &bs.errs
	log := &getLog{}
	env.wrap = func(b storage.Backend) storage.Backend { log.Backend = b; return log }
	err := Check(context.Background(), env, opts)
	slices.Sort(log.names)
	return bs.out.String(), log.names, err
}

// A check with decryption finds what a deep one cannot: a part whose
// bytes are those of the database and whose key or content is not.
func TestCheckDecrypt(t *testing.T) {
	packing(t, 1<<10, 1<<20)
	bs := newBackupSite(t)
	bs.write("a.bin", randomBytes(1, 50<<10))
	bs.write("b.bin", randomBytes(2, 50<<10))
	bs.write("c.bin", randomBytes(3, 50<<10))
	bs.write("d.txt", bytes.Repeat([]byte("compressible "), 5000))
	for i := range 20 {
		bs.write("small/"+string(rune('a'+i)), randomBytes(int64(100+i), 300)) // a pack
	}
	bs.mustBackup(BackupOptions{})
	decrypt := func() (string, error) {
		out, _, err := bs.checkReading(CheckOptions{Decrypt: true}, testPassword)
		return out, err
	}
	out, err := decrypt()
	if _, packs := bs.objectsByKind(); packs != 1 {
		t.Fatalf("%d packs, want 1", packs)
	}
	if err != nil || !strings.Contains(out, "No problems found") || !strings.Contains(out, "Read and decrypted 24 parts in 4 objects") {
		t.Fatalf("check with decryption of a healthy storage: %v\n%s\n%s", err, out, bs.errs.String())
	}
	if _, _, err := bs.checkReading(CheckOptions{Decrypt: true}, "wrong"); err == nil || !strings.Contains(err.Error(), "wrong password") {
		t.Errorf("check with decryption by a wrong password: %v", err)
	}

	ctx := context.Background()
	st := bs.backend()
	d := bs.dump(1)
	tree := bs.tree(d)
	part := func(rel string) [32]byte { return partsOf(t, d, tree[rel].versions[0].ID)[0] }
	// Bytes that are not those of the database: told as a deep check does.
	aPart := part("a.bin")
	data := get(t, st, meta.PartName(aPart))
	data[100] ^= 1
	if err := st.Put(ctx, meta.PartName(aPart), bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	// The database names another key for b.bin, other content for c.bin
	// and for a part of the pack.
	bPart, cPart, sPart := part("b.bin"), part("c.bin"), part("small/c")
	otherMAC := "(CASE WHEN substr(frames, 1, 1) = x'00' THEN x'01' ELSE x'00' END) || substr(frames, 2)"
	bs.editDump(1, "UPDATE parts SET seq = CASE WHEN id = ?1 THEN seq + 1000 ELSE seq END, frames = CASE WHEN id IN (?2, ?3) THEN "+otherMAC+" ELSE frames END",
		bPart[:], cPart[:], sPart[:])

	out, _, err = bs.checkReading(CheckOptions{Deep: true})
	if err == nil || !strings.Contains(err.Error(), "1 problems found") || !strings.Contains(out, "part with the wrong frames: 1") {
		t.Errorf("deep check sees the damaged bytes only: %v\n%s", err, out)
	}
	out, err = decrypt()
	if err == nil || !strings.Contains(err.Error(), "4 problems found") {
		t.Errorf("check with decryption: %v\n%s", err, out)
	}
	for _, want := range []string{
		"part with the wrong frames: 1",
		"part that does not decrypt: 3",
		hex32(bPart) + ": part: frame seq 0: authentication failed",
		hex32(cPart) + ": frame 0 decrypts to other content than the database says",
		hex32(sPart) + ": frame 0 decrypts to other content than the database says",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("check with decryption lacks %q:\n%s", want, out)
		}
	}
}

// partObjects lists the objects of parts in the order a check reads them.
func (bs *bsite) partObjects() []storage.Object {
	objs := bs.objects(meta.PartPrefix)
	slices.SortFunc(objs, func(a, b storage.Object) int { return strings.Compare(a.Name, b.Name) })
	return objs
}

// sampleOf is what a sample of percent reads from the object first on:
// the objects that make up that share of the bytes, at the least.
func sampleOf(objs []storage.Object, first int, percent float64) (names []string) {
	var total, bytes int64
	for _, o := range objs {
		total += o.Size
	}
	for n := 0; n < len(objs) && (n == 0 || float64(bytes) < float64(total)*percent/100); n++ {
		o := objs[(first+n)%len(objs)]
		bytes += o.Size
		names = append(names, o.Name)
	}
	slices.Sort(names)
	return names
}

func names(objs []storage.Object) (names []string) {
	for _, o := range objs {
		names = append(names, o.Name)
	}
	return names
}

// Checks of a sample go around the storage: each reads the objects after
// those of the one before, and a round of them reads every object once.
func TestCheckSample(t *testing.T) {
	bs := newBackupSite(t)
	for i := range 20 {
		bs.write("f"+string(rune('a'+i)), randomBytes(int64(i+1), 40<<10))
	}
	bs.mustBackup(BackupOptions{})
	objs := bs.partObjects()
	all := names(objs)
	if len(all) != 20 {
		t.Fatalf("%d objects of parts, want 20", len(all))
	}
	// One object is damaged: the sample that reads it says so.
	const damaged = 7
	st := bs.backend()
	data := get(t, st, all[damaged])
	data[100] ^= 1
	if err := st.Put(context.Background(), all[damaged], bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}

	var read []string
	first, samples := 0, 0
	for over := false; !over; samples++ {
		want := sampleOf(objs, first, 25)
		n := len(want)
		over = first+n >= len(all)
		p := newProgress()
		out, got, err := bs.checkReading(CheckOptions{Deep: true, Sample: 25, prog: p})
		if !slices.Equal(got, want) {
			t.Fatalf("sample %d read %v, want %v", samples, got, want)
		}
		if bad := slices.Contains(want, all[damaged]); bad != (err != nil) || bad != strings.Contains(out, "part with the wrong frames: 1") {
			t.Errorf("sample %d: %v\n%s", samples, err, out)
		}
		if !strings.Contains(out, fmt.Sprintf("Read %d of 20 parts in %d of 20 objects", n, n)) {
			t.Errorf("sample %d does not say what it read:\n%s", samples, out)
		}
		if tk := p.read(time.Now()).task; tk.items != int64(n) || tk.itemsTotal != int64(n) || tk.bytes != tk.bytesTotal || !strings.Contains(tk.title, "deep check of 25%") {
			t.Errorf("sample %d: progress %+v", samples, tk)
		}
		// The last sample of a round goes on into the next one.
		read = append(read, all[first:min(first+n, len(all))]...)
		first = (first + n) % len(all)
		if over != strings.Contains(out, "have read every part of the storage since") || (first > 0) != strings.Contains(out, "% of the storage") {
			t.Errorf("sample %d on its round, the next from object %d:\n%s", samples, first, out)
		}
	}
	if !slices.Equal(read, all) || samples > 4 {
		t.Errorf("a round of %d samples read %v, want every object once: %v", samples, read, all)
	}
	// The next one goes on, with a sample of another size as well.
	out, got, _ := bs.checkReading(CheckOptions{Deep: true, Sample: 10})
	if !slices.Equal(got, sampleOf(objs, first, 10)) || !strings.Contains(out, "% of the storage") {
		t.Errorf("the sample after the round read %v:\n%s", got, out)
	}
	// A check with decryption goes its own round.
	out, got, err := bs.checkReading(CheckOptions{Decrypt: true, Sample: 40}, testPassword)
	if want := sampleOf(objs, 0, 40); err == nil || !slices.Equal(got, want) || !strings.Contains(out, fmt.Sprintf("Read and decrypted %d of 20 parts", len(want))) {
		t.Errorf("a sample with decryption read %v: %v\n%s", got, err, out)
	}
	// An object gone from the end, with the round standing after it: the
	// round is over, and the next sample starts from the beginning.
	state := filepath.Join(bs.dir, "sample-deep")
	if err := os.WriteFile(state, []byte(`{"after":"`+strings.Repeat("f", 64)+`","since":"2026-01-02T03:04:05+03:00"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, got, _ = bs.checkReading(CheckOptions{Deep: true, Sample: 5})
	if !slices.Equal(got, sampleOf(objs, 0, 5)) || !strings.Contains(out, "have read every part of the storage since 2026-01-02") {
		t.Errorf("a sample after the end of the round read %v:\n%s", got, out)
	}
	// A state that does not read starts a round.
	if err := os.WriteFile(state, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, got, _ = bs.checkReading(CheckOptions{Deep: true, Sample: 5}); !slices.Equal(got, sampleOf(objs, 0, 5)) {
		t.Errorf("a sample with a broken state read %v", got)
	}
	// All of it leaves the round alone.
	before, _ := os.ReadFile(state)
	if _, got, _ = bs.checkReading(CheckOptions{Deep: true, Sample: 100}); !slices.Equal(got, all) {
		t.Errorf("a sample of 100%% read %v", got)
	}
	if after, _ := os.ReadFile(state); len(before) == 0 || !bytes.Equal(before, after) {
		t.Errorf("a full check moved the round: %s, was %s", after, before)
	}

	for _, c := range []struct {
		opts CheckOptions
		want string
	}{
		{CheckOptions{Sample: 10}, "needs --deep or --decrypt"},
		{CheckOptions{Deep: true, Sample: 150}, "sample of 150%"},
		{CheckOptions{Deep: true, Sample: -1}, "sample of -1%"},
	} {
		if _, _, err := bs.checkReading(c.opts); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("check %+v: %v, want %q", c.opts, err, c.want)
		}
	}
}

// A sample cut short goes on from the last object it read.
func TestCheckSampleInterrupted(t *testing.T) {
	bs := newBackupSite(t)
	for i := range 10 {
		bs.write("f"+string(rune('a'+i)), randomBytes(int64(i+1), 40<<10))
	}
	bs.mustBackup(BackupOptions{})
	objs := bs.partObjects()
	// The fourth object does not read.
	env := bs.env(bs.cfg)
	env.Stderr = &bs.errs
	env.wrap = func(b storage.Backend) storage.Backend { return &failGet{b, objs[3].Name} }
	err := Check(context.Background(), env, CheckOptions{Deep: true, Sample: 80})
	if err == nil || !strings.Contains(err.Error(), "read "+objs[3].Name) {
		t.Fatalf("check with an object that does not read: %v", err)
	}
	_, got, err := bs.checkReading(CheckOptions{Deep: true, Sample: 30})
	if want := sampleOf(objs, 3, 30); err != nil || !slices.Equal(got, want) {
		t.Errorf("the sample after the cut one read %v, %v; want %v", got, err, want)
	}
}

// failGet fails the reads of one object.
type failGet struct {
	storage.Backend
	name string
}

func (f *failGet) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if name == f.name {
		return nil, io.ErrUnexpectedEOF
	}
	return f.Backend.Get(ctx, name, offset, length)
}

func hex32(id [32]byte) string { return hex.EncodeToString(id[:]) }
