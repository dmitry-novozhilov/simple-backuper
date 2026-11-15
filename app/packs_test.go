package app

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// packing makes parts under threshold go into packs of target bytes for
// one test.
func packing(t *testing.T, threshold, target int64) {
	t.Helper()
	oldThreshold, oldTarget := packThreshold, packTarget
	packThreshold, packTarget = threshold, target
	t.Cleanup(func() { packThreshold, packTarget = oldThreshold, oldTarget })
}

// objectsByKind counts the objects of parts and of packs.
func (bs *bsite) objectsByKind() (parts, packs int) {
	for _, o := range bs.objects(meta.PartPrefix) {
		if _, ok := meta.ParsePackName(o.Name); ok {
			packs++
		} else {
			parts++
		}
	}
	return parts, packs
}

func (bs *bsite) check(deep bool) string {
	bs.t.Helper()
	out, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Check(ctx, env, CheckOptions{Deep: deep}) })
	if err != nil || !strings.Contains(out, "No problems found") {
		bs.t.Errorf("check, deep %v: %v\n%s", deep, err, out)
	}
	return out
}

// editDump changes db/<n> with SQL and puts it back, signed.
func (bs *bsite) editDump(n int64, stmt string, args ...any) {
	bs.t.Helper()
	d := bs.dump(n)
	path := filepath.Join(bs.t.TempDir(), "edit.sqlite")
	var buf bytes.Buffer
	if err := d.Dump(&buf); err != nil {
		bs.t.Fatal(err)
	}
	ld, err := db.Load(&buf, path)
	if err != nil {
		bs.t.Fatal(err)
	}
	ld.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		bs.t.Fatal(err)
	}
	if _, err := raw.Exec(stmt, args...); err != nil {
		bs.t.Fatal(err)
	}
	raw.Close()
	ed, err := db.Open(path)
	if err != nil {
		bs.t.Fatal(err)
	}
	defer ed.Close()
	bs.putDump(ed, n)
}

// TestPacksBackup: small files go up in packs, a large one as an object
// of its own; restore, a deep check and a replica read them all.
func TestPacksBackup(t *testing.T) {
	packing(t, 64<<10, 100<<10)
	bs := newBackupSite(t)
	content := map[string][]byte{"big.bin": randomBytes(1, 200<<10)}
	for i := range 12 {
		name := "s" + string(rune('a'+i)) + ".bin"
		content[name] = randomBytes(int64(10+i), 10<<10+i*1000)
		bs.write(name, content[name])
	}
	bs.write("big.bin", content["big.bin"])
	content["mid.bin"] = randomBytes(3, 60<<10)
	bs.write("mid.bin", content["mid.bin"])
	out := bs.mustBackup(BackupOptions{})
	parts, packs := bs.objectsByKind()
	if parts != 1 || packs < 2 {
		t.Errorf("%d parts and %d packs in the storage, want the big one and packs of 100 KB\n%s", parts, packs, out)
	}
	if !strings.Contains(out, "Small parts went up in ") {
		t.Errorf("report:\n%s", out)
	}
	bs.readsBack(1, content)
	bs.check(true)

	to := filepath.Join(bs.dir, "restored")
	bs.mustRestore(RestoreOptions{Path: bs.data, To: to, Write: true})
	sameTree(t, bs.data, to)

	replica := filepath.Join(bs.dir, "replica")
	if out, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Replicate(ctx, env, ReplicateOptions{To: replica}) }); err != nil || !strings.Contains(out, "packs") {
		t.Errorf("replicate: %v\n%s", err, out)
	}
	rcfg := filepath.Join(bs.dir, "replica-config")
	raw, _ := os.ReadFile(bs.cfg)
	raw = bytes.Replace(raw, []byte(`"storage": "`+bs.storage+`"`), []byte(`"storage": "`+replica+`"`), 1)
	if err := os.WriteFile(rcfg, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := bs.run(rcfg, func(ctx context.Context, env *Env) error { return Check(ctx, env, CheckOptions{Deep: true}) }); err != nil || !strings.Contains(out, "No problems found") {
		t.Errorf("deep check of the replica: %v\n%s", err, out)
	}

	// A file that reuses the end of a small one splits a part in a pack:
	// in the database alone, no object is copied.
	time.Sleep(10 * time.Millisecond)
	tail := append(slices.Clone(content["mid.bin"][20<<10:]), randomBytes(99, 9000)...)
	content["tail.bin"] = tail
	bs.write("tail.bin", tail)
	before := bs.objects(meta.PartPrefix)
	out = bs.mustBackup(BackupOptions{Verbose: true})
	if !regexp.MustCompile(`tail\.bin: stored in \d+ parts: \d+ new, [1-9]\d* reused, [1-9]\d* splits`).MatchString(out) {
		t.Errorf("tail.bin did not split a part in a pack:\n%s", out)
	}
	after := bs.objects(meta.PartPrefix)
	for _, o := range before {
		if !slices.ContainsFunc(after, func(a storage.Object) bool { return a.Name == o.Name }) {
			t.Errorf("%s is gone: a split in a pack copies nothing", o.Name)
		}
	}
	bs.readsBack(2, content)
	bs.check(true)
}

// TestPacksReconcile: a pack with no record is deleted, a pack missing or
// of another size loses the versions of its parts.
func TestPacksReconcile(t *testing.T) {
	packing(t, 64<<10, 1<<30)
	bs := newBackupSite(t)
	bs.write("a.bin", randomBytes(1, 10<<10))
	bs.write("b.bin", randomBytes(2, 10<<10))
	bs.mustBackup(BackupOptions{})
	st, ctx := bs.backend(), context.Background()
	var pack string
	for _, o := range bs.objects(meta.PartPrefix) {
		if _, ok := meta.ParsePackName(o.Name); ok {
			pack = o.Name
		}
	}
	stray := meta.PackName([32]byte{1})
	if err := st.Put(ctx, stray, strings.NewReader("stray"), 5); err != nil {
		t.Fatal(err)
	}
	data := get(t, st, pack)
	if err := st.Put(ctx, pack, bytes.NewReader(data[:len(data)-1]), int64(len(data)-1)); err != nil {
		t.Fatal(err)
	}
	out := bs.mustBackup(BackupOptions{})
	if !strings.Contains(out, "1 stray objects deleted, 2 versions lost their parts") {
		t.Errorf("reconcile:\n%s", out)
	}
	if slices.ContainsFunc(bs.objects(meta.PartPrefix), func(o storage.Object) bool { return o.Name == stray }) {
		t.Error("the stray pack is still there")
	}
	// The files are stored anew, in a new pack, and the broken one goes.
	bs.readsBack(2, map[string][]byte{"a.bin": randomBytes(1, 10<<10), "b.bin": randomBytes(2, 10<<10)})
}

// TestUpkeepExcluded: the versions of a path left out of the config go a
// week later, not before, and the pack they freed is compacted.
func TestUpkeepExcluded(t *testing.T) {
	packing(t, 64<<10, 1<<30)
	bs := newBackupSite(t)
	content := map[string][]byte{}
	for i := range 4 {
		name := "keep" + string(rune('0'+i)) + ".bin"
		content[name] = randomBytes(int64(i), 10<<10)
		bs.write(name, content[name])
		bs.write("old/x"+string(rune('0'+i))+".bin", randomBytes(int64(10+i), 10<<10))
	}
	bs.mustBackup(BackupOptions{})
	bs.addRule(`"` + filepath.Join(bs.data, "old") + `": 0`)
	out := bs.mustBackup(BackupOptions{})
	if strings.Contains(out, "paths the config has left out") {
		t.Errorf("deleted before a week:\n%s", out)
	}
	if vs := bs.tree(bs.dump(2))["old/x0.bin"].versions; len(vs) != 1 {
		t.Fatalf("old/x0.bin: %d versions, want 1 kept", len(vs))
	}

	defer func(v time.Duration) { excludedFor = v }(excludedFor)
	excludedFor = 0
	_, packsBefore := bs.objectsByKind()
	prog := newProgress()
	out = bs.mustBackup(BackupOptions{prog: prog})
	for kind, pattern := range map[eventKind]string{
		evDeleted: `/old/x0\.bin: 1 versions deleted, .* freed: left out of the config for over a week`,
		evUpkeep:  `^pack [0-9a-f]{12} compacted into [0-9a-f]{12}: 4 parts kept, .* freed$`,
	} {
		if texts := said(prog, kind); !anySaid(texts, pattern) {
			t.Errorf("no event like %q among %q", pattern, texts)
		}
	}
	if texts := said(prog, evUpkeep); !anySaid(texts, `^deleted 1 objects whose parts moved elsewhere`) {
		t.Errorf("no event of the old pack deleted after the save among %q", texts)
	}
	if !strings.Contains(out, "Upkeep: deleted 5 versions of 5 paths the config has left out for over a week; compacted 1 packs") {
		t.Errorf("upkeep:\n%s", out)
	}
	tree := bs.tree(bs.dump(3))
	if vs := tree["old/x0.bin"].versions; len(vs) != 0 {
		t.Errorf("old/x0.bin: %d versions left", len(vs))
	}
	if _, packs := bs.objectsByKind(); packs != packsBefore {
		t.Errorf("%d packs, %d before: the compacted one replaces the old", packs, packsBefore)
	}
	bs.readsBack(3, content)
	bs.check(true)
}

// TestUpkeepPackSmall: small parts written as objects of their own move
// into packs; those that are the whole of a file still the same on disk
// and not compressed at best are compressed again on the way, the rest
// move as they are.
func TestUpkeepPackSmall(t *testing.T) {
	bs := newBackupSite(t)
	content := map[string][]byte{}
	for i := range 6 {
		name := "t" + string(rune('0'+i)) + ".txt"
		content[name] = prose(int64(i), 20<<10)
		bs.write(name, content[name])
	}
	content["r.bin"] = randomBytes(7, 20<<10)
	bs.write("r.bin", content["r.bin"])
	bs.write("gone.txt", prose(8, 20<<10)) // changes before the upkeep: its old part moves as it is
	rawFrames = true                       // as backups before section 5.1 did with what the config said not to compress
	bs.mustBackup(BackupOptions{})
	rawFrames = false
	bs.editDump(1, "UPDATE parts SET zbest = 0")
	if parts, packs := bs.objectsByKind(); parts != 8 || packs != 0 {
		t.Fatalf("%d parts and %d packs before", parts, packs)
	}
	time.Sleep(10 * time.Millisecond)
	content["gone.txt"] = prose(9, 21<<10)
	bs.write("gone.txt", content["gone.txt"])

	packing(t, 64<<10, 1<<30)
	prog := newProgress()
	out := bs.mustBackup(BackupOptions{prog: prog})
	for _, pattern := range []string{`^8 small parts are objects of their own: packing them$`,
		`^pack [0-9a-f]{12} written: 8 parts, .*; 6 of them compressed again, .* saved$`,
		`^deleted 8 objects whose parts moved elsewhere`} {
		if texts := said(prog, evUpkeep); !anySaid(texts, pattern) {
			t.Errorf("no event like %q among %q", pattern, texts)
		}
	}
	// The new gone.txt goes into a pack of the walk; the 6 texts are
	// compressed again into the upkeep's pack, r.bin, which does not
	// compress, and the old gone.txt move into it as they are.
	if !strings.Contains(out, "Upkeep: put 8 small parts into 1 packs; compressed 6 parts again") || !strings.Contains(out, "found 1 parts compressed as well as they get") {
		t.Errorf("upkeep:\n%s", out)
	}
	if parts, packs := bs.objectsByKind(); parts != 0 || packs != 2 {
		t.Errorf("%d parts and %d packs after", parts, packs)
	}
	bs.readsBack(2, content)
	bs.check(true)
	// Nothing left to do.
	out = bs.mustBackup(BackupOptions{})
	if strings.Contains(out, "Upkeep:") {
		t.Errorf("upkeep with nothing to do:\n%s", out)
	}
}

// TestUpkeepRecompress: a large part written before section 5.1 is
// compressed again from its file, which has to be the same on disk as
// its version; the old object goes once the database is saved.
func TestUpkeepRecompress(t *testing.T) {
	packing(t, 64<<10, 1<<30)
	bs := newBackupSite(t)
	content := map[string][]byte{"big.txt": prose(1, 300<<10), "changed.txt": prose(2, 300<<10), "sneaky.txt": prose(3, 300<<10)}
	for name, data := range content {
		bs.write(name, data)
	}
	rawFrames = true
	bs.mustBackup(BackupOptions{})
	rawFrames = false
	bs.editDump(1, "UPDATE parts SET zbest = 0")
	// sneaky.txt changes with its size and mtime as they were: the walk
	// takes it as unchanged, and the upkeep, by the MACs, does not take
	// the new content for the old.
	sneaky := filepath.Join(bs.data, "sneaky.txt")
	info, err := os.Stat(sneaky)
	if err != nil {
		t.Fatal(err)
	}
	bs.write("sneaky.txt", prose(4, 300<<10))
	if err := os.Chtimes(sneaky, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	d := bs.dump(1)
	tree := bs.tree(d)
	bigPart := partsOf(t, d, tree["big.txt"].versions[0].ID)[0]
	changedPart := partsOf(t, d, tree["changed.txt"].versions[0].ID)[0]

	// changed.txt gets a new mtime after each path the walk records, so
	// that it is not its version any more when the upkeep comes.
	changed, tick := filepath.Join(bs.data, "changed.txt"), time.Now()
	hook := func(string) {
		tick = tick.Add(time.Second)
		os.Chtimes(changed, tick, tick)
	}
	out := bs.mustBackup(BackupOptions{hook: hook})
	if !strings.Contains(out, "Upkeep: compressed 1 parts again") {
		t.Errorf("upkeep:\n%s", out)
	}
	names := map[string]bool{}
	for _, o := range bs.objects(meta.PartPrefix) {
		names[o.Name] = true
	}
	if names[meta.PartName(bigPart)] || !names[meta.PartName(changedPart)] {
		t.Errorf("after the save: the old part of big.txt there %v, that of changed.txt %v", names[meta.PartName(bigPart)], names[meta.PartName(changedPart)])
	}
	d = bs.dump(2)
	if p, _, _ := d.Part(partsOf(t, d, bs.tree(d)["big.txt"].versions[0].ID)[0]); !p.ZBest || p.Size*2 > int64(len(content["big.txt"])) {
		t.Errorf("big.txt is in %+v", p)
	}
	bs.readsBack(2, content)
	bs.check(true)
}

// TestUpkeepBudget: with no time left the upkeep does nothing and says
// so; the next backup goes on.
func TestUpkeepBudget(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("a.bin", randomBytes(1, 10<<10))
	bs.mustBackup(BackupOptions{})
	packing(t, 64<<10, 1<<30)
	defer func(f func(time.Duration) time.Duration) { upkeepBudget = f }(upkeepBudget)
	upkeepBudget = func(time.Duration) time.Duration { return 0 }
	prog := newProgress()
	out := bs.mustBackup(BackupOptions{prog: prog})
	if texts := said(prog, evUpkeep); !anySaid(texts, `^time is up \(until \d\d:\d\d:\d\d\) while packing small parts; the next backup goes on$`) {
		t.Errorf("no event of the time running out among %q", texts)
	}
	if !strings.Contains(out, "Upkeep: nothing done; its time ran out while packing small parts, the next backup goes on") {
		t.Errorf("upkeep without time:\n%s", out)
	}
	if parts, packs := bs.objectsByKind(); parts != 1 || packs != 0 {
		t.Errorf("%d parts and %d packs", parts, packs)
	}
	upkeepBudget = func(time.Duration) time.Duration { return time.Hour }
	out = bs.mustBackup(BackupOptions{})
	if !strings.Contains(out, "Upkeep: put 1 small parts into 1 packs") {
		t.Errorf("upkeep with time:\n%s", out)
	}
}

// TestDeferredDelete: the object a split replaces stays until the
// database that lists its halves is saved, so that a backup that fails to
// save leaves the dump in the storage whole.
func TestDeferredDelete(t *testing.T) {
	bs := newBackupSite(t)
	a := randomBytes(1, 200<<10)
	bs.write("a.bin", a)
	bs.mustBackup(BackupOptions{})
	d := bs.dump(1)
	oldPart := partsOf(t, d, bs.tree(d)["a.bin"].versions[0].ID)[0]

	time.Sleep(10 * time.Millisecond)
	b := append(slices.Clone(a[50<<10:150<<10]), randomBytes(2, 1000)...)
	bs.write("b.bin", b)
	env := &Env{ConfigPath: bs.cfg, Stdout: &bs.out, Stderr: &bs.errs, wrap: func(st storage.Backend) storage.Backend {
		return &failPut{st, meta.DBName(2), 100}
	}}
	if err := Backup(context.Background(), env, BackupOptions{}); err == nil {
		t.Fatal("the backup saved its database")
	}
	if !slices.ContainsFunc(bs.objects(meta.PartPrefix), func(o storage.Object) bool { return o.Name == meta.PartName(oldPart) }) {
		t.Fatal("the split part went before a database without it was saved")
	}
	// The halves are strays to the dump in the storage, which reads.
	d = bs.dump(1)
	if got := bs.readBack(d, bs.tree(d)["a.bin"].versions[0]); !bytes.Equal(got, a) {
		t.Error("a.bin does not read back from db/1")
	}

	// The next backup continues from the database kept on this host,
	// where backup 2 is done: it is backup 3.
	bs.mustBackup(BackupOptions{})
	if slices.ContainsFunc(bs.objects(meta.PartPrefix), func(o storage.Object) bool { return o.Name == meta.PartName(oldPart) }) {
		t.Error("the split part stays after the save")
	}
	bs.readsBack(3, map[string][]byte{"a.bin": a, "b.bin": b})
}

// failDelete fails to delete one object.
type failDelete struct {
	storage.Backend
	name string
}

func (f failDelete) Delete(ctx context.Context, name string) error {
	if name == f.name {
		return errors.New("injected failure")
	}
	return f.Backend.Delete(ctx, name)
}

// TestEmptyTrash: what waited for a save is deleted, several at once, the
// display says so and then shows what it showed before, and an object that
// will not go is reported and left for the next backup.
func TestEmptyTrash(t *testing.T) {
	dir := t.TempDir()
	st, err := storage.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	var errs bytes.Buffer
	prog := newProgress()
	b := &backup{session: &session{env: &Env{Stderr: &errs}, st: failDelete{st, meta.PartName([32]byte{7})}}, prog: prog}
	for i := range 250 {
		name := meta.PartName([32]byte{byte(i), 1})
		if err := st.Put(context.Background(), name, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}
		b.later(name)
	}
	b.later(meta.PartName([32]byte{7}))
	st.Put(context.Background(), meta.PartName([32]byte{7}), strings.NewReader("x"), 1)
	prog.setPhase("upkeep: packing small parts")
	b.emptyTrash(context.Background())
	objs, err := st.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 || objs[0].Name != meta.PartName([32]byte{7}) {
		t.Errorf("left: %v", objs)
	}
	if !strings.Contains(errs.String(), "delete "+meta.PartName([32]byte{7})+", which moved: injected failure") {
		t.Errorf("stderr: %s", errs.String())
	}
	if p := prog.getPhase(); p != "upkeep: packing small parts" {
		t.Errorf("phase after: %q", p)
	}
	if len(b.trash) != 0 {
		t.Errorf("%d names left in the trash", len(b.trash))
	}
}

// said returns the texts of the events of a kind, with their paths.
func said(prog *progress, kind eventKind) []string {
	var out []string
	for _, e := range prog.read(time.Now()).events {
		if e.kind == kind {
			out = append(out, strings.TrimPrefix(e.path+": "+e.text, ": "))
		}
	}
	return out
}

// anySaid tells whether one of the texts matches a pattern.
func anySaid(texts []string, pattern string) bool {
	re := regexp.MustCompile(pattern)
	return slices.ContainsFunc(texts, re.MatchString)
}
