package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/part"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

const testPassword = "secret"

// testCDC makes frames of a few KiB, so files of a few hundred KiB have
// dozens of them.
var testCDC = cdc.Params{Min: 4096, Avg: 8192, Max: 32768}

func testPartLimit(t *testing.T, size int) {
	t.Helper()
	old := maxPartLen
	maxPartLen = size
	t.Cleanup(func() { maxPartLen = old })
}

// bsite is a site with an initialized storage, a data directory and a
// config with rules over it.
type bsite struct {
	*site
	cfg  string
	data string
	errs bytes.Buffer
}

func newBackupSite(t *testing.T) *bsite {
	t.Helper()
	return backupSite(t, newSite(t))
}

// backupSite initializes a storage on s and writes the config over it.
func backupSite(t *testing.T, s *site) *bsite {
	t.Helper()
	return backupSiteWith(t, s, testCDC, 0)
}

func backupSiteWith(t *testing.T, s *site, frames cdc.Params, uploads int) *bsite {
	t.Helper()
	bs := &bsite{site: s, cfg: filepath.Join(s.dir, "config"), data: filepath.Join(s.dir, "data")}
	if err := os.MkdirAll(bs.data, 0o755); err != nil {
		t.Fatal(err)
	}
	text := `{
    ` + s.storageJSON() + `
    "space_limit": "",
    "files": {"` + bs.data + `": 5, "` + bs.data + `/skip": 0, "` + bs.data + `/skip/keep": 7, "` + bs.data + `/*.hi": 9},
}
`
	if uploads > 0 {
		text = fmt.Sprintf("{\n    \"uploads\": %d,%s", uploads, text[1:])
	}
	if err := os.WriteFile(bs.cfg, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	env := s.env(bs.cfg, testPassword, testPassword)
	env.CDC = frames
	if err := Init(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	return bs
}

// setLimit rewrites space_limit in the config.
func (bs *bsite) setLimit(limit int64) {
	bs.t.Helper()
	raw, err := os.ReadFile(bs.cfg)
	if err != nil {
		bs.t.Fatal(err)
	}
	i := bytes.Index(raw, []byte(`"space_limit": "`))
	j := i + len(`"space_limit": "`) + bytes.IndexByte(raw[i+len(`"space_limit": "`):], '"')
	raw = append(raw[:i+len(`"space_limit": "`)], append([]byte(strconv.FormatInt(limit, 10)), raw[j:]...)...)
	if err := os.WriteFile(bs.cfg, raw, 0o600); err != nil {
		bs.t.Fatal(err)
	}
}

// backup runs one backup and returns its output.
func (bs *bsite) backup(opts BackupOptions) (string, error) {
	bs.out.Reset()
	bs.errs.Reset()
	err := Backup(context.Background(), &Env{ConfigPath: bs.cfg, Stdout: &bs.out, Stderr: &bs.errs, zmin: bs.zmin}, opts)
	return bs.out.String(), err
}

func (bs *bsite) mustBackup(opts BackupOptions) string {
	bs.t.Helper()
	out, err := bs.backup(opts)
	if err != nil {
		bs.t.Fatalf("backup: %v\nstdout:\n%s\nstderr:\n%s", err, out, bs.errs.String())
	}
	return out
}

func (bs *bsite) write(rel string, data []byte) {
	bs.t.Helper()
	path := filepath.Join(bs.data, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		bs.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		bs.t.Fatal(err)
	}
}

func (bs *bsite) read(rel string) []byte {
	bs.t.Helper()
	data, err := os.ReadFile(filepath.Join(bs.data, rel))
	if err != nil {
		bs.t.Fatal(err)
	}
	return data
}

// loaded returns the config with its keys and the host key.
func (bs *bsite) loaded() (*config.Config, *crypt.HostKey) {
	bs.t.Helper()
	c := bs.keys(bs.cfg)
	return c, crypt.HostKeyFrom(c.HK)
}

// dump downloads db/<n>, verifies its signature and opens it.
func (bs *bsite) dump(n int64) *db.DB {
	bs.t.Helper()
	data := get(bs.t, bs.backend(), meta.DBName(n))
	c, _ := bs.loaded()
	if _, err := crypt.VerifySigned(crypt.NewSigner(c.SignSeed).Public(), data); err != nil {
		bs.t.Fatal(err)
	}
	d, err := db.Load(bytes.NewReader(data[:len(data)-crypt.SigLen]), filepath.Join(bs.t.TempDir(), "dump.sqlite"))
	if err != nil {
		bs.t.Fatal(err)
	}
	bs.t.Cleanup(func() { d.Close() })
	return d
}

// node is a file of the database with its versions.
type node struct {
	db.File
	versions []db.Version
}

// tree reads the whole database tree, keyed by path relative to data;
// the ancestors of data are keyed by their absolute path.
func (bs *bsite) tree(d *db.DB) map[string]node {
	bs.t.Helper()
	_, hk := bs.loaded()
	out := map[string]node{}
	var walk func(parentID int64, prefix string)
	walk = func(parentID int64, prefix string) {
		children, err := d.Children(parentID)
		if err != nil {
			bs.t.Fatal(err)
		}
		for _, f := range children {
			name, err := hk.DecryptName(idCtx(parentID), f.Name)
			if err != nil {
				bs.t.Fatal(err)
			}
			path := prefix + "/" + string(name)
			versions, err := d.Versions(f.ID)
			if err != nil {
				bs.t.Fatal(err)
			}
			key := path
			if rel, ok := strings.CutPrefix(path, bs.data+"/"); ok {
				key = rel
			} else if path == bs.data {
				key = "."
			}
			out[key] = node{f, versions}
			walk(f.ID, path)
		}
	}
	walk(0, "")
	return out
}

// readBack restores the content of a version through the parts, as
// restore will: unsealing each key with the password's secrets.
func (bs *bsite) readBack(d *db.DB, v db.Version) []byte {
	bs.t.Helper()
	ctx := context.Background()
	st := bs.backend()
	m, err := meta.Decode(get(bs.t, st, meta.MetaName))
	if err != nil {
		bs.t.Fatal(err)
	}
	secrets, err := crypt.Derive([]byte(testPassword), m.KDF)
	if err != nil {
		bs.t.Fatal(err)
	}
	_, hk := bs.loaded()
	keys := newPartKeys(secrets, d)
	var content []byte
	for _, id := range partsOf(bs.t, d, v.ID) {
		p, ok, err := d.Part(id)
		if err != nil || !ok {
			bs.t.Fatalf("part %x: %v, %v", id, ok, err)
		}
		key, err := keys.of(&p)
		if err != nil {
			bs.t.Fatal(err)
		}
		r, err := readPart(ctx, st, &p)
		if err != nil {
			bs.t.Fatal(err)
		}
		pr, err := part.NewReader(r, key)
		if err != nil {
			bs.t.Fatal(err)
		}
		for i := 0; ; i++ {
			plain, f, err := pr.ReadFrame()
			if err == io.EOF {
				if i != len(p.Frames) {
					bs.t.Fatalf("part %x: %d frames stored, %d in the database", id, i, len(p.Frames))
				}
				break
			}
			if err != nil {
				bs.t.Fatal(err)
			}
			if i >= len(p.Frames) || f.CipherHash != p.Frames[i].CipherHash || hk.MAC(plain) != p.Frames[i].MAC {
				bs.t.Fatalf("part %x frame %d does not match the database", id, i)
			}
			content = append(content, plain...)
		}
		pr.Close()
		r.Close()
	}
	return content
}

// partsOf returns the parts of a version.
func partsOf(t *testing.T, d *db.DB, versionID int64) [][32]byte {
	t.Helper()
	ids, err := d.VersionParts(versionID)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// get returns a whole small object.
func get(t *testing.T, st storage.Backend, name string) []byte {
	t.Helper()
	data, err := readSmall(context.Background(), st, name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (bs *bsite) objects(prefix string) []storage.Object {
	bs.t.Helper()
	objs, err := bs.backend().List(context.Background(), prefix)
	if err != nil {
		bs.t.Fatal(err)
	}
	return objs
}

// consistent checks that the parts of the database and the objects of
// the storage are the same set, and that every version's parts exist.
func (bs *bsite) consistent(d *db.DB) {
	bs.t.Helper()
	have := map[[32]byte]int64{}
	packs := map[[32]byte]int64{}
	for _, o := range bs.objects(meta.PartPrefix) {
		if id, ok := meta.ParsePartName(o.Name); ok {
			have[id] = o.Size
		} else if id, ok := meta.ParsePackName(o.Name); ok {
			packs[id] = o.Size
		} else {
			bs.t.Errorf("stray object %s", o.Name)
		}
	}
	known, err := d.Packs()
	if err != nil {
		bs.t.Fatal(err)
	}
	if len(known) != len(packs) {
		bs.t.Errorf("%d packs in the database, %d objects", len(known), len(packs))
	}
	for _, k := range known {
		if size, ok := packs[k.ID]; !ok || size != k.Size {
			bs.t.Errorf("pack %x: in the database with %d bytes, in the storage %d, %v", k.ID, k.Size, size, ok)
		}
	}
	n := 0
	present := map[[32]byte]bool{}
	err = d.ForEachPart(func(p *db.Part) error {
		if p.Packed() {
			if size, ok := packs[p.Pack]; !ok || p.PackOffset+p.Size > size {
				bs.t.Errorf("part %x at %d of pack %x of %d bytes, %v", p.ID, p.PackOffset, p.Pack, size, ok)
			}
			present[p.ID] = true
			return nil
		}
		n++
		if size, ok := have[p.ID]; !ok || size != p.Size {
			bs.t.Errorf("part %x: in the database with %d bytes, in the storage %d, %v", p.ID, p.Size, size, ok)
		}
		present[p.ID] = true
		return nil
	})
	if err != nil {
		bs.t.Fatal(err)
	}
	if n != len(have) {
		bs.t.Errorf("%d parts of their own in the database, %d objects", n, len(have))
	}
	for _, nd := range bs.tree(d) {
		for _, v := range nd.versions {
			for _, id := range partsOf(bs.t, d, v.ID) {
				if !present[id] {
					bs.t.Errorf("version %d lists part %x which has no object", v.ID, id)
				}
			}
		}
	}
}

func randomBytes(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func TestBackup(t *testing.T) {
	bs := newBackupSite(t)
	big := randomBytes(1, 200<<10)
	text := bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog\n"), 500)
	bs.write("big.bin", big)
	bs.write("text.txt", text)
	bs.write("empty", nil)
	bs.write("a.hi", []byte("high priority"))
	bs.write("skip/x", []byte("excluded"))
	bs.write("skip/keep/y", []byte("kept"))
	if err := os.MkdirAll(filepath.Join(bs.data, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../text.txt", filepath.Join(bs.data, "sub/link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(bs.data, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}

	// First backup: everything is new.
	out := bs.mustBackup(BackupOptions{Name: "first"})
	if !strings.Contains(out, "Backup 1 \"first\": 5 files, 3 directories, 1 symlinks; 9 new versions, 0 unchanged, 0 failed, 1 skipped") {
		t.Errorf("summary:\n%s", out)
	}
	if bs.errs.Len() > 0 {
		t.Errorf("stderr:\n%s", bs.errs.String())
	}
	d := bs.dump(1)
	bs.consistent(d)
	tree := bs.tree(d)
	for _, want := range []string{".", "big.bin", "text.txt", "empty", "a.hi", "skip", "skip/keep", "skip/keep/y", "sub", "sub/link"} {
		if _, ok := tree[want]; !ok {
			t.Errorf("%s is not in the database", want)
		}
	}
	for _, absent := range []string{"skip/x", "fifo"} {
		if _, ok := tree[absent]; ok {
			t.Errorf("%s is in the database", absent)
		}
	}
	if nd := tree["skip"]; len(nd.versions) != 0 || nd.Priority != 0 {
		t.Errorf("skip: %+v, want a row with no versions and priority 0", nd)
	}
	if nd := tree[bs.dir]; len(nd.versions) != 0 || nd.Priority != 0 {
		t.Errorf("ancestor %s: %+v, want a row with no versions and priority 0", bs.dir, nd)
	}
	if nd := tree["a.hi"]; nd.Priority != 9 {
		t.Errorf("a.hi priority %d, want 9", nd.Priority)
	}
	if nd := tree["skip/keep/y"]; nd.Priority != 7 {
		t.Errorf("y priority %d, want 7", nd.Priority)
	}
	link := tree["sub/link"].versions[0]
	_, hk := bs.loaded()
	if target, err := hk.DecryptName(idCtx(tree["sub/link"].ID), link.Symlink); err != nil || string(target) != "../text.txt" {
		t.Errorf("symlink target %q, %v", target, err)
	}
	if v := tree["empty"].versions[0]; v.Size != 0 || len(partsOf(t, d, v.ID)) != 0 {
		t.Errorf("empty file: %+v", v)
	}
	bigV1 := tree["big.bin"].versions[0]
	if got := bs.readBack(d, bigV1); !bytes.Equal(got, big) {
		t.Errorf("big.bin reads back as %d bytes, want %d", len(got), len(big))
	}
	if got := bs.readBack(d, tree["text.txt"].versions[0]); !bytes.Equal(got, text) {
		t.Errorf("text.txt reads back wrong")
	}
	textPart, ok, err := d.Part(partsOf(t, d, tree["text.txt"].versions[0].ID)[0])
	if err != nil || !ok {
		t.Fatalf("text part: %v, %v", ok, err)
	}
	if textPart.Size > int64(len(text))/5 {
		t.Errorf("text.txt stored in %d bytes, not compressed", textPart.Size)
	}
	bigParts := partsOf(t, d, bigV1.ID)
	if len(bigParts) != 1 {
		t.Errorf("big.bin in %d parts, want 1", len(bigParts))
	}
	if v := tree["big.bin"].versions[0]; v.Mode&0o777 != 0o644 || v.UID != uint32(os.Getuid()) {
		t.Errorf("big.bin version stat: mode %o uid %d", v.Mode, v.UID)
	}
	if o := bs.objects(meta.LockName); len(o) != 0 {
		t.Errorf("lock left behind: %v", o)
	}
	if b, err := d.Backups(); err != nil || len(b) != 1 || b[0].N != 1 || b[0].Name != "first" || b[0].Finished == "" {
		t.Errorf("backups: %+v, %v", b, err)
	}

	// Second backup: a byte in the middle of big.bin changes, text.txt
	// grows, empty disappears, c.bin is a copy of the new big.bin and
	// the owner of a.hi is untouched. The walk and the part reuse must
	// show in the database.
	time.Sleep(10 * time.Millisecond) // mtime moves
	big2 := append([]byte(nil), big...)
	big2[100<<10] ^= 0xff
	bs.write("big.bin", big2)
	text2 := append(append([]byte(nil), text...), "more\n"...)
	bs.write("text.txt", text2)
	bs.write("c.bin", big2)
	os.Remove(filepath.Join(bs.data, "empty"))
	out = bs.mustBackup(BackupOptions{Verbose: true})
	if !strings.Contains(out, "from the local copy") {
		t.Errorf("second run did not use the local copy:\n%s", out)
	}
	d = bs.dump(2)
	bs.consistent(d)
	tree = bs.tree(d)
	if vs := tree["big.bin"].versions; len(vs) != 2 || vs[0].LastN != 1 || vs[1].FirstN != 2 {
		t.Errorf("big.bin versions: %+v", vs)
	}
	if vs := tree["sub/link"].versions; len(vs) != 1 || vs[0].LastN != 2 {
		t.Errorf("link versions, want one extended to 2: %+v", vs)
	}
	if vs := tree["empty"].versions; len(vs) != 1 || vs[0].LastN != 1 {
		t.Errorf("empty versions, want one ending at 1: %+v", vs)
	}
	bigV2 := tree["big.bin"].versions[1]
	if got := bs.readBack(d, bigV2); !bytes.Equal(got, big2) {
		t.Error("big.bin v2 reads back wrong")
	}
	if got := bs.readBack(d, tree["big.bin"].versions[0]); !bytes.Equal(got, big) {
		t.Error("big.bin v1 reads back wrong after the split")
	}
	if got := bs.readBack(d, tree["text.txt"].versions[1]); !bytes.Equal(got, text2) {
		t.Error("text.txt v2 reads back wrong")
	}
	p1, p2 := partsOf(t, d, bigV1.ID), partsOf(t, d, bigV2.ID)
	shared := 0
	for _, id := range p2 {
		for _, old := range p1 {
			if id == old {
				shared++
			}
		}
	}
	if len(p1) != 3 || len(p2) != 3 || shared != 2 {
		t.Errorf("big.bin parts: v1 %d, v2 %d, shared %d; want 3, 3, 2", len(p1), len(p2), shared)
	}
	if pc := partsOf(t, d, tree["c.bin"].versions[0].ID); len(pc) != len(p2) || pc[0] != p2[0] || pc[2] != p2[2] {
		t.Errorf("c.bin parts %x, want those of big.bin v2 %x", pc, p2)
	}
	if !strings.Contains(out, "big.bin: stored in 3 parts: 1 new, 2 reused, 2 splits") || !strings.Contains(out, "c.bin: stored in 3 parts: 0 new, 3 reused, 0 splits") {
		t.Errorf("verbose output:\n%s", out)
	}
	if !strings.Contains(out, "a.hi: unchanged") {
		t.Errorf("verbose output:\n%s", out)
	}
	if dumps := bs.objects(meta.DBPrefix); len(dumps) != 2 {
		t.Errorf("dumps: %v", dumps)
	}

	// Third backup under a space limit: big.bin and c.bin are gone from
	// the disk and new.bin needs room. The least valuable versions go
	// first: big.bin v1, then c.bin, which frees nothing because big.bin
	// v2 still holds its parts, then big.bin v2.
	os.Remove(filepath.Join(bs.data, "big.bin"))
	os.Remove(filepath.Join(bs.data, "c.bin"))
	bs.write("new.bin", randomBytes(2, 200<<10))
	used, err := d.PartsSize()
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range bs.objects(meta.DBPrefix) {
		used += o.Size
	}
	bs.setLimit(used + 100<<10)
	out = bs.mustBackup(BackupOptions{})
	if !strings.Contains(out, "Deleted for space: 3 versions") {
		t.Errorf("summary:\n%s", out)
	}
	d = bs.dump(3)
	bs.consistent(d)
	tree = bs.tree(d)
	if vs := tree["big.bin"].versions; len(vs) != 0 {
		t.Errorf("big.bin versions after deletion: %+v", vs)
	}
	if vs := tree["c.bin"].versions; len(vs) != 0 {
		t.Errorf("c.bin versions after deletion: %+v", vs)
	}
	if vs := tree["text.txt"].versions; len(vs) != 2 {
		t.Errorf("text.txt versions: %+v", vs)
	}
	if got := bs.readBack(d, tree["new.bin"].versions[0]); !bytes.Equal(got, randomBytes(2, 200<<10)) {
		t.Error("new.bin reads back wrong")
	}
	// A limit nothing can satisfy stops the backup.
	bs.setLimit(1000)
	bs.write("another.bin", randomBytes(3, 50<<10))
	if _, err := bs.backup(BackupOptions{}); err == nil || !strings.Contains(err.Error(), "nothing left to delete") {
		t.Errorf("backup over an impossible limit: %v", err)
	}
	// The failed run left no lock and the next one cleans its parts.
	if o := bs.objects(meta.LockName); len(o) != 0 {
		t.Errorf("lock left behind: %v", o)
	}
	bs.setLimit(0)
	out = bs.mustBackup(BackupOptions{})
	d = bs.dump(4)
	bs.consistent(d)
	if dumps := bs.objects(meta.DBPrefix); len(dumps) != 3 || dumps[0].Name != "db/2" {
		t.Errorf("dumps after four backups: %v", dumps)
	}
}

func TestBackupReconcile(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("a.bin", randomBytes(1, 50<<10))
	bs.write("b.bin", randomBytes(2, 50<<10))
	bs.mustBackup(BackupOptions{})
	d := bs.dump(1)
	tree := bs.tree(d)
	ctx := context.Background()
	st := bs.backend()
	// A stray part, junk among the parts, and the part of a.bin gone.
	if err := st.Put(ctx, meta.PartName([32]byte{1}), strings.NewReader("stray"), 5); err != nil {
		t.Fatal(err)
	}
	if err := st.Put(ctx, "parts/ab/junk", strings.NewReader("junk"), 4); err != nil {
		t.Fatal(err)
	}
	aParts := partsOf(t, d, tree["a.bin"].versions[0].ID)
	if err := st.Delete(ctx, meta.PartName(aParts[0])); err != nil {
		t.Fatal(err)
	}
	out := bs.mustBackup(BackupOptions{Verbose: true})
	if !strings.Contains(out, "Reconciled with the storage: 2 stray objects deleted, 1 versions lost their parts") {
		t.Errorf("summary:\n%s", out)
	}
	if !strings.Contains(bs.errs.String(), "is missing from the storage: deleting 1 versions") {
		t.Errorf("stderr:\n%s", bs.errs.String())
	}
	// a.bin was stored again in full, b.bin was extended.
	if !strings.Contains(out, "a.bin: stored in 1 parts: 1 new") || !strings.Contains(out, "b.bin: unchanged") {
		t.Errorf("verbose output:\n%s", out)
	}
	d = bs.dump(2)
	bs.consistent(d)
	tree = bs.tree(d)
	if vs := tree["a.bin"].versions; len(vs) != 1 || vs[0].FirstN != 2 {
		t.Errorf("a.bin versions: %+v", vs)
	}
	if got := bs.readBack(d, tree["a.bin"].versions[0]); !bytes.Equal(got, bs.read("a.bin")) {
		t.Error("a.bin reads back wrong")
	}
}

func TestBackupLocks(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("a", []byte("a"))
	ctx := context.Background()
	st := bs.backend()
	lock := meta.NewLock("other", time.Now()).Encode()
	if err := st.Put(ctx, meta.LockName, bytes.NewReader(lock), int64(len(lock))); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.backup(BackupOptions{}); err == nil || !strings.Contains(err.Error(), `locked by host "other"`) {
		t.Errorf("backup under a lock: %v", err)
	}
	stale := meta.NewLock("other", time.Now().Add(-meta.LockTTL-time.Hour)).Encode()
	if err := st.Put(ctx, meta.LockName, bytes.NewReader(stale), int64(len(stale))); err != nil {
		t.Fatal(err)
	}
	bs.mustBackup(BackupOptions{})
	if !strings.Contains(bs.errs.String(), `ignoring the stale lock of host "other"`) {
		t.Errorf("stderr:\n%s", bs.errs.String())
	}
	if o := bs.objects(meta.LockName); len(o) != 0 {
		t.Errorf("lock left behind: %v", o)
	}

	// The local lock.
	f, err := os.OpenFile(filepath.Join(bs.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.backup(BackupOptions{}); err == nil || !strings.Contains(err.Error(), "another simple-backuper holds") {
		t.Errorf("backup under the local lock: %v", err)
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)

	// A dump the storage tampered with is refused; one the local copy
	// does not match is downloaded.
	name := meta.DBName(1)
	data := get(t, st, name)
	data[len(data)/2] ^= 1
	if err := st.Put(ctx, name, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(bs.dir, copyDB))
	if _, err := bs.backup(BackupOptions{}); err == nil || !strings.Contains(err.Error(), "was not signed by this host's key") {
		t.Errorf("backup from a tampered dump: %v", err)
	}
	// Without keys there is nothing to do.
	cfg2 := bs.config("config2")
	if err := Backup(ctx, &Env{ConfigPath: cfg2, Stdout: io.Discard, Stderr: io.Discard}, BackupOptions{}); err == nil || !strings.Contains(err.Error(), "has no keys") {
		t.Errorf("backup without keys: %v", err)
	}
}

// failingList fails the listing of one prefix.
type failingList struct {
	storage.Backend
	prefix string
}

func (f failingList) List(ctx context.Context, prefix string) ([]storage.Object, error) {
	if prefix == f.prefix {
		return nil, errors.New("injected failure")
	}
	return f.Backend.List(ctx, prefix)
}

// listParts lists every prefix of the parts, and only those.
func TestListParts(t *testing.T) {
	ctx := context.Background()
	st, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for i := range 256 {
		if i%5 == 0 {
			name := fmt.Sprintf("parts/%02x/%d", i, i)
			want[name] = true
			if err := st.Put(ctx, name, strings.NewReader("x"), 1); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range []string{"parts/junk", "db/1"} {
		if err := st.Put(ctx, name, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}
	}
	var calls, last int
	objs, err := listParts(ctx, st, func(objects int) {
		calls++
		if objects < last {
			t.Errorf("progress went back: %d objects after %d", objects, last)
		}
		last = objects
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != len(want) {
		t.Errorf("%d objects, want %d: %v", len(objs), len(want), objs)
	}
	for _, o := range objs {
		if !want[o.Name] {
			t.Errorf("listed %s", o.Name)
		}
	}
	if calls != 16 || last != len(want) {
		t.Errorf("progress: %d calls, last %d objects", calls, last)
	}
	if _, err := listParts(ctx, failingList{st, "parts/4"}, func(int) {}); err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Errorf("a failed listing: %v", err)
	}
	for _, c := range []struct {
		objects int
		want    int64
		phase   string
	}{
		{7, 0, "listing the parts in the storage: 7 objects"},
		{150, 300, "listing the parts in the storage: 150 objects, 50%"},
		{305, 300, "listing the parts in the storage: 305 objects, 100%"}, // strays
	} {
		if got := listPhase(c.objects, c.want); got != c.phase {
			t.Errorf("listPhase(%d, %d) = %q, want %q", c.objects, c.want, got, c.phase)
		}
	}
}

func TestDownloadProgress(t *testing.T) {
	var phases []string
	p := &downloadProgress{r: bytes.NewReader(make([]byte, 3<<20)), name: "db/1", total: 3 << 20, start: time.Now(),
		phase: func(s string) { phases = append(phases, s) }}
	if n, err := io.Copy(io.Discard, p); err != nil || n != 3<<20 {
		t.Fatalf("copied %d: %v", n, err)
	}
	if len(phases) == 0 || !strings.HasPrefix(phases[0], "downloading db/1: ") || !strings.HasSuffix(phases[0], " of 3.1 MB") {
		t.Errorf("phases %q", phases)
	}
}

// saved loads the database as the storage holds it, the newest dump and
// its deltas, as the commands do, without touching the local copies.
func (bs *bsite) saved() *db.DB {
	bs.t.Helper()
	ctx := context.Background()
	env := bs.env(bs.cfg)
	env.Stdout, env.Stderr = io.Discard, io.Discard
	s, err := openSession(ctx, env)
	if err != nil {
		bs.t.Fatal(err)
	}
	s.workDir = bs.t.TempDir()
	st, err := s.state(ctx)
	if err != nil {
		bs.t.Fatal(err)
	}
	d, err := s.loadDB(ctx, st)
	if err != nil {
		bs.t.Fatal(err)
	}
	bs.t.Cleanup(func() { d.Close() })
	return d
}
