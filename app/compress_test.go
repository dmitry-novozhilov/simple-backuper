package app

import (
	"bytes"
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/compression"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/part"
)

// prose returns n bytes of text that compresses but does not repeat
// itself, so the frames do not deduplicate.
func prose(seed int64, n int) []byte {
	r := rand.New(rand.NewSource(seed))
	words := []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta"}
	var b bytes.Buffer
	for b.Len() < n {
		b.WriteString(words[r.Intn(len(words))])
		b.WriteString([]string{" ", " ", ", ", ".\n"}[r.Intn(4)])
		b.WriteString(string(rune('0' + r.Intn(10))))
	}
	return b.Bytes()[:n]
}

// jpeg returns n random bytes that start as a JPEG does.
func jpeg(seed int64, n int) []byte {
	b := randomBytes(seed, n)
	copy(b, "\xff\xd8\xff\xe0")
	return b
}

// zstatsOf reads the compression statistics of db/<n>.
func (bs *bsite) zstatsOf(n int64) *compression.Stats {
	bs.t.Helper()
	return bs.zstatsIn(bs.dump(n), n)
}

// zstatsIn reads the compression statistics of a database.
func (bs *bsite) zstatsIn(d *db.DB, n int64) *compression.Stats {
	bs.t.Helper()
	_, hk := bs.loaded()
	sealed, ok, err := d.Blob(statsBlob)
	if err != nil || !ok {
		bs.t.Fatalf("db/%d has no compression statistics: %v", n, err)
	}
	plain, err := hk.OpenBlob(statsBlob, sealed)
	if err != nil {
		bs.t.Fatal(err)
	}
	zs, err := compression.Unmarshal(plain, n)
	if err != nil {
		bs.t.Fatal(err)
	}
	zs.Min = bs.zmin
	return zs
}

// frames counts the frames of the newest version of a file in db/<n>
// that are stored compressed and raw.
func (bs *bsite) frames(n int64, rel string) (compressed, raw int) {
	bs.t.Helper()
	d := bs.dump(n)
	vs := bs.tree(d)[rel].versions
	if len(vs) == 0 {
		bs.t.Fatalf("%s has no versions in db/%d", rel, n)
	}
	ids, err := d.VersionParts(vs[len(vs)-1].ID)
	if err != nil {
		bs.t.Fatal(err)
	}
	for _, id := range ids {
		p, _, _ := d.Part(id)
		r, err := readPart(context.Background(), bs.backend(), &p)
		if err != nil {
			bs.t.Fatal(err)
		}
		fs, err := part.Scan(r)
		r.Close()
		if err != nil {
			bs.t.Fatal(err)
		}
		for _, f := range fs {
			if f.Flags&part.FlagCompressed != 0 {
				compressed++
			} else {
				raw++
			}
		}
	}
	return compressed, raw
}

// TestCompressionByClass: a class unknown is compressed, which measures
// it, until it has been measured enough, and from then on, in the same
// file already, what did not compress is stored as is: by the pair of
// extension and signature, or in the next backup by the signature alone
// for a new extension; now and then a frame is probed. Text is compressed
// throughout.
func TestCompressionByClass(t *testing.T) {
	bs := newBackupSite(t)
	bs.zmin = 256 << 10
	bs.write("r1.dat", randomBytes(30, 600<<10))
	bs.write("a.jpg", jpeg(31, 600<<10))
	bs.write("t1.txt", prose(32, 600<<10))
	bs.mustBackup(BackupOptions{})
	// The last frame may be too short to shrink, and then it is raw.
	if c, r := bs.frames(1, "t1.txt"); c == 0 || r > 1 {
		t.Errorf("t1.txt: %d frames compressed, %d raw; want all but the last compressed", c, r)
	}
	if c, _ := bs.frames(1, "r1.dat"); c != 0 {
		t.Errorf("r1.dat: %d random frames compressed", c)
	}
	zs := bs.zstatsOf(1)
	sigR := compression.Signature(randomBytes(30, 600<<10))
	// Measured up to the threshold at least: the read-ahead chooses
	// before the frames compressing at the time are measured.
	if c := zs.Class(compression.Pair, "dat", sigR); c == nil || c.Plain < bs.zmin || c.Worth() {
		t.Errorf("r1.dat measured as %+v", c)
	}
	if c := zs.Class(compression.Sig, "", "ffd8ffe0"); c == nil || c.Plain < bs.zmin || c.Worth() {
		t.Errorf("JPEG measured as %+v", c)
	}
	if c := zs.Class(compression.Extension, "txt", ""); c == nil || c.Plain != 600<<10 || !c.Worth() {
		t.Errorf("txt measured as %+v", c)
	}

	// r2.dat starts as r1.dat does, b.jpg (16) has an extension of its own.
	r2 := randomBytes(33, 600<<10)
	copy(r2, randomBytes(30, 4))
	bs.write("r2.dat", r2)
	bs.write("b.jpg (16)", jpeg(34, 600<<10))
	bs.write("t2.txt", prose(35, 600<<10))
	prog := newProgress()
	out := bs.mustBackup(BackupOptions{prog: prog})
	exts := prog.read(time.Now()).v.exts
	for ext, e := range exts {
		probed := e.plain - e.asIs
		switch ext {
		case "dat", "jpg (16)":
			// One frame in 32 is a probe, the first of the run among
			// them, and a frame is at most 32 KiB.
			c, r := bs.frames(2, map[string]string{"dat": "r2.dat", "jpg (16)": "b.jpg (16)"}[ext])
			if probes := (c + r + 31) / 32; e.plain != 600<<10 || probed == 0 || probed > int64(probes)*32<<10 || c != 0 {
				t.Errorf("%s: %d bytes, %d of them as is, %d frames compressed of %d; want all but the probes as is", ext, e.plain, e.asIs, c, c+r)
			}
		case "txt":
			if e.plain != 600<<10 || e.asIs != 0 {
				t.Errorf("txt: %d bytes, %d of them as is; want none", e.plain, e.asIs)
			}
		}
	}
	if len(exts) != 3 {
		t.Errorf("new data of %d extensions, want 3: %+v", len(exts), exts)
	}
	// The last frame may be too short to shrink, and then it is raw.
	if c, r := bs.frames(2, "t2.txt"); c == 0 || r > 1 {
		t.Errorf("t2.txt: %d frames compressed, %d raw; want all but the last compressed", c, r)
	}
	if strings.Contains(out, ": 0 B as is without trying, ") {
		t.Errorf("the second backup tried everything:\n%s", out)
	}
	// The probes count; what was stored as is without trying does not.
	zs2 := bs.zstatsOf(2)
	before, after := zs.Class(compression.Pair, "dat", sigR), zs2.Class(compression.Pair, "dat", sigR)
	if d := after.Plain - before.Plain; d != 600<<10-exts["dat"].asIs {
		t.Errorf("dat measured %d more bytes, want the %d probed", d, 600<<10-exts["dat"].asIs)
	}
	if c := zs2.Class(compression.Pair, "jpg (16)", "ffd8ffe0"); c == nil || c.Plain >= bs.zmin || c.Last != 2 {
		t.Errorf("b.jpg (16) measured as %+v", c)
	}
}

// TestCompressionStatsResume: the statistics are saved with the progress,
// so a backup continued after an interruption does not measure again
// what it has measured.
func TestCompressionStatsResume(t *testing.T) {
	bs := newBackupSite(t)
	bs.zmin = 128 << 10
	for i := range 4 {
		r := randomBytes(int64(40+i), 200<<10)
		copy(r, "\x00\x01\x02\x03")
		bs.write("r"+string(rune('0'+i))+".dat", r)
	}
	ctx, hook := stopAfter("file", 3)
	if _, err := bs.backupCtx(ctx, BackupOptions{checkpointEvery: -1, hook: hook}); err == nil {
		t.Fatal("the backup was not interrupted")
	}
	zs := bs.zstatsIn(bs.saved(), 1)
	c := zs.Class(compression.Pair, "dat", "00010203")
	if c == nil || c.Plain < bs.zmin || c.Worth() {
		t.Fatalf("saved with the progress: %+v", c)
	}
	prog := newProgress()
	out := bs.mustBackup(BackupOptions{prog: prog})
	if !strings.Contains(out, "Continuing backup 1") {
		t.Fatalf("not continued:\n%s", out)
	}
	// Without the statistics the files left would be compressed until
	// 128 KiB were measured; with them only the probes are.
	e := prog.read(time.Now()).v.exts["dat"]
	if e.plain == 0 || e.plain-e.asIs >= bs.zmin {
		t.Errorf("after the interruption: %d bytes of new data, %d of them as is", e.plain, e.asIs)
	}
}

// TestCompressionStatsUnreadable: statistics that do not read are
// gathered anew with a warning, and the backup goes on.
func TestCompressionStatsUnreadable(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("a.txt", prose(50, 100<<10))
	bs.mustBackup(BackupOptions{})
	bs.corruptStats(1)
	bs.write("b.txt", prose(51, 100<<10))
	bs.mustBackup(BackupOptions{})
	if !strings.Contains(bs.errs.String(), "the compression statistics are not used, they are gathered anew") {
		t.Errorf("stderr:\n%s", bs.errs.String())
	}
	if c := bs.zstatsOf(2).Class(compression.Extension, "txt", ""); c == nil || c.Plain != 100<<10 {
		t.Errorf("gathered anew: %+v", c)
	}
}

// corruptStats replaces the statistics of db/<n> and of the local copy
// with garbage.
func (bs *bsite) corruptStats(n int64) {
	bs.t.Helper()
	d := bs.dump(n)
	if err := d.SetBlob(statsBlob, []byte("not sealed by this host")); err != nil {
		bs.t.Fatal(err)
	}
	bs.putDump(d, n)
}

// putDump signs d as db/<n> into the storage and drops the local copies,
// so that the next command downloads it.
func (bs *bsite) putDump(d *db.DB, n int64) {
	bs.t.Helper()
	var buf bytes.Buffer
	if err := d.Dump(&buf); err != nil {
		bs.t.Fatal(err)
	}
	c, _ := bs.loaded()
	signed := append(buf.Bytes(), crypt.NewSigner(c.SignSeed).Sign(buf.Bytes())...)
	if err := bs.backend().Put(context.Background(), meta.DBName(n), bytes.NewReader(signed), int64(len(signed))); err != nil {
		bs.t.Fatal(err)
	}
	copies, err := filepath.Glob(filepath.Join(bs.dir, "db-*.sqlite"))
	if err != nil || len(copies) == 0 {
		bs.t.Fatalf("no local copies of the database in %s: %v", bs.dir, err)
	}
	for _, p := range copies {
		if err := os.Remove(p); err != nil {
			bs.t.Fatal(err)
		}
	}
}
