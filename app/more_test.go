package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// run calls a command with the password answers and returns its output.
func (bs *bsite) run(cfg string, cmd func(context.Context, *Env) error, passwords ...string) (string, error) {
	bs.out.Reset()
	bs.errs.Reset()
	env := bs.env(cfg, passwords...)
	env.Stderr = &bs.errs
	err := cmd(context.Background(), env)
	return bs.out.String(), err
}

func TestLs(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("a.txt", []byte("first"))
	bs.write("sub/b.txt", []byte("b"))
	if err := os.Symlink("../a.txt", filepath.Join(bs.data, "sub/link")); err != nil {
		t.Fatal(err)
	}
	bs.mustBackup(BackupOptions{Name: "one"})
	time.Sleep(10 * time.Millisecond)
	bs.write("a.txt", []byte("second, longer"))
	bs.mustBackup(BackupOptions{Name: "two"})

	ls := func(opts LsOptions) (string, error) {
		return bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Ls(ctx, env, opts) })
	}
	out, err := ls(LsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	top := strings.SplitN(strings.TrimPrefix(bs.dir, "/"), "/", 2)[0]
	for _, want := range []string{"Backups:", "1  one", "2  two", "Entries of /:", top + "/"} {
		if !strings.Contains(out, want) {
			t.Errorf("ls without a path lacks %q:\n%s", want, out)
		}
	}
	out, err = ls(LsOptions{Path: bs.data})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Versions of " + bs.data + ":", "drwx", "Entries of " + bs.data + ":"} {
		if !strings.Contains(out, want) {
			t.Errorf("ls of data lacks %q:\n%s", want, out)
		}
	}
	if l := lineWith(out, "a.txt"); !strings.Contains(l, "14 B") || !strings.Contains(l, "  2  ") {
		t.Errorf("a.txt row %q", l)
	}
	if l := lineWith(out, "sub/"); !strings.Contains(l, "1-2") || !strings.HasPrefix(l, "drwx") {
		t.Errorf("sub row %q", l)
	}
	out, err = ls(LsOptions{Path: filepath.Join(bs.data, "sub")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "link -> ../a.txt") || !strings.Contains(out, "1 B") {
		t.Errorf("ls of sub:\n%s", out)
	}
	out, err = ls(LsOptions{Path: bs.data, Backup: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if l := lineWith(out, "a.txt"); !strings.Contains(l, "5 B") || !strings.Contains(l, "  1  ") || !strings.Contains(out, "in backup 1:") {
		t.Errorf("ls as of backup one:\n%s", out)
	}
	if _, err := ls(LsOptions{Path: filepath.Join(bs.data, "nothing")}); err == nil || !strings.Contains(err.Error(), "never backed up") {
		t.Errorf("ls of an unknown path: %v", err)
	}
	if _, err := ls(LsOptions{Path: "data"}); err == nil || !strings.Contains(err.Error(), "not absolute") {
		t.Errorf("ls of a relative path: %v", err)
	}
	if _, err := bs.run(bs.config("bare"), func(ctx context.Context, env *Env) error { return Ls(ctx, env, LsOptions{}) }); err == nil || !strings.Contains(err.Error(), "has no keys") {
		t.Errorf("ls without keys: %v", err)
	}
}

// lineWith returns the first line of out containing substr.
func lineWith(out, substr string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, substr) {
			return l
		}
	}
	return ""
}

func TestCheck(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("a.bin", randomBytes(1, 50<<10))
	bs.write("b.bin", randomBytes(2, 50<<10))
	bs.write("c.bin", randomBytes(3, 50<<10))
	bs.mustBackup(BackupOptions{})
	check := func(cfg string, deep bool) (string, error) {
		return bs.run(cfg, func(ctx context.Context, env *Env) error { return Check(ctx, env, CheckOptions{Deep: deep}) })
	}
	out, err := check(bs.cfg, true)
	if err != nil || !strings.Contains(out, "No problems found") {
		t.Fatalf("check of a healthy storage: %v\n%s", err, out)
	}

	ctx := context.Background()
	st := bs.backend()
	d := bs.dump(1)
	tree := bs.tree(d)
	aPart := partsOf(t, d, tree["a.bin"].versions[0].ID)[0]
	if err := st.Delete(ctx, meta.PartName(aPart)); err != nil {
		t.Fatal(err)
	}
	bPart := partsOf(t, d, tree["b.bin"].versions[0].ID)[0]
	data := get(t, st, meta.PartName(bPart))
	data[100] ^= 1
	if err := st.Put(ctx, meta.PartName(bPart), bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	// Strays in the prefixes of parts, which the check lists at once, and
	// outside them: at the top, under parts/ and in directories of either.
	for _, name := range []string{"parts/junk", "parts/00/junk", "parts/0junk", "parts/zz/deep/x", "foo", "other/dir/x", "db/x"} {
		if err := st.Put(ctx, name, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}
	}
	stale := meta.NewLock("other", time.Now().Add(-2*meta.LockTTL)).Encode()
	if err := st.Put(ctx, meta.LockName, bytes.NewReader(stale), int64(len(stale))); err != nil {
		t.Fatal(err)
	}
	out, err = check(bs.cfg, false)
	if err == nil || !strings.Contains(err.Error(), "10 problems found") {
		t.Errorf("check of a damaged storage: %v\n%s", err, out)
	}
	for _, want := range []string{"stray object: 7", "parts/junk", "parts/00/junk", "parts/0junk", "parts/zz/deep/x", "other/dir/x", "stale lock: 1", "part missing from the storage: 1", "incomplete version: 1", bs.data + "/a.bin in backups 1-1"} {
		if !strings.Contains(out, want) {
			t.Errorf("check lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "wrong frames") {
		t.Errorf("a shallow check read the parts:\n%s", out)
	}
	out, err = check(bs.cfg, true)
	if err == nil || !strings.Contains(err.Error(), "11 problems found") || !strings.Contains(out, "part with the wrong frames: 1") {
		t.Errorf("deep check: %v\n%s", err, out)
	}
	// Without keys the same, with files named by their ids.
	out, err = check(bs.config("bare"), true)
	if err == nil || !strings.Contains(err.Error(), "11 problems found") || !strings.Contains(out, "<file ") {
		t.Errorf("deep check without keys: %v\n%s", err, out)
	}
	// A backup repairs what it sees: the lost part and the junk in the
	// prefixes of the parts, parts/0 to parts/f. The foreign objects
	// elsewhere, parts/junk among them, and the part damaged at the same
	// size are only check's to find.
	bs.mustBackup(BackupOptions{})
	out, err = check(bs.cfg, true)
	if err == nil || !strings.Contains(err.Error(), "6 problems found") || !strings.Contains(out, "stray object: 5") || !strings.Contains(out, "part with the wrong frames: 1") ||
		!strings.Contains(out, "parts/junk") || strings.Contains(out, "parts/00/junk") || strings.Contains(out, "parts/0junk") {
		t.Errorf("check after a backup: %v\n%s", err, out)
	}
}

func TestReplicate(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("big.bin", randomBytes(1, 100<<10))
	bs.write("small.txt", []byte("small"))
	bs.write("y.hi", randomBytes(2, 20<<10)) // priority 9, the most valuable group
	bs.mustBackup(BackupOptions{Name: "one"})
	replica := filepath.Join(bs.dir, "replica")
	replicate := func(opts ReplicateOptions) (string, error) {
		return bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Replicate(ctx, env, opts) })
	}
	// A config over the replica, with the keys: check and restore see
	// it as a storage.
	rcfg := filepath.Join(bs.dir, "replica-config")
	raw, _ := os.ReadFile(bs.cfg)
	raw = bytes.Replace(raw, []byte(`"storage": "`+bs.storage+`"`), []byte(`"storage": "`+replica+`"`), 1)
	if err := os.WriteFile(rcfg, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	check := func() (string, error) {
		return bs.run(rcfg, func(ctx context.Context, env *Env) error { return Check(ctx, env, CheckOptions{Deep: true}) })
	}
	restore := func(path, to string) (string, error) {
		return bs.run(rcfg, func(ctx context.Context, env *Env) error {
			return Restore(ctx, env, RestoreOptions{Path: path, To: to, Write: true})
		}, testPassword)
	}

	if _, err := replicate(ReplicateOptions{}); err == nil || !strings.Contains(err.Error(), "no destination") {
		t.Errorf("replicate without a destination: %v", err)
	}
	out, err := replicate(ReplicateOptions{To: replica})
	if err != nil {
		t.Fatal(err)
	}
	d := bs.dump(1)
	n := 0
	d.ForEachPart(func(*db.Part) error { n++; return nil })
	if !strings.Contains(out, "copied "+strconv.Itoa(n)+" parts") || strings.Contains(out, "leaves out") {
		t.Errorf("full replication:\n%s", out)
	}
	if out, err := check(); err != nil {
		t.Errorf("check of the full replica: %v\n%s", err, out)
	}
	to := filepath.Join(bs.dir, "from-replica")
	if _, err := restore(bs.data, to); err != nil {
		t.Fatal(err)
	}
	sameTree(t, bs.data, to)

	// With room for the dump, meta and the most valuable groups only:
	// y and the small things fit, big.bin does not.
	var dumpSize, metaSize int64
	for _, o := range bs.objects("") {
		if _, ok := meta.ParseDBName(o.Name); ok {
			dumpSize = o.Size
		} else if o.Name == meta.MetaName {
			metaSize = o.Size
		}
	}
	out, err = replicate(ReplicateOptions{To: replica, Limit: strconv.FormatInt(dumpSize+metaSize+40<<10, 10)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "leaves out 1 groups") || !strings.Contains(out, "deleted 1 parts") {
		t.Errorf("limited replication:\n%s", out)
	}
	if out, err := check(); err == nil || !strings.Contains(out, "incomplete version: 1") || !strings.Contains(out, "big.bin") {
		t.Errorf("check of the limited replica: %v\n%s", err, out)
	}
	os.RemoveAll(to)
	if out, err := restore(bs.data, to); err == nil || !strings.Contains(err.Error(), "1 files incomplete") {
		t.Errorf("restore from the limited replica: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(filepath.Join(to, "y.hi")); !bytes.Equal(got, randomBytes(2, 20<<10)) {
		t.Error("y.hi from the limited replica is wrong")
	}

	// Another backup, replicated without a limit: the old dump goes, the
	// new parts come.
	bs.write("big.bin", randomBytes(3, 100<<10))
	bs.mustBackup(BackupOptions{Name: "two"})
	if _, err := replicate(ReplicateOptions{To: replica}); err != nil {
		t.Fatal(err)
	}
	if out, err := check(); err != nil {
		t.Errorf("check of the replica after the second backup: %v\n%s", err, out)
	}
	rl, err := storage.OpenLocal(replica)
	if err != nil {
		t.Fatal(err)
	}
	objs, _ := rl.List(context.Background(), meta.DBPrefix)
	if len(objs) != 1 || objs[0].Name != "db/2" {
		t.Errorf("dumps in the replica: %v", objs)
	}
	// The config's replica section works the same way.
	raw, _ = os.ReadFile(bs.cfg)
	raw = bytes.Replace(raw, []byte(`"space_limit": "",`), []byte(`"space_limit": "", "replica": {"storage": "`+replica+`"},`), 1)
	if err := os.WriteFile(bs.cfg, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := replicate(ReplicateOptions{}); err != nil || !strings.Contains(out, "copied 0 parts") {
		t.Errorf("replicate by the config: %v\n%s", err, out)
	}
}

func TestRekey(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("a.bin", randomBytes(1, 50<<10))
	bs.write("b.txt", []byte("b"))
	bs.mustBackup(BackupOptions{Name: "one"})
	bs.mustBackup(BackupOptions{Name: "two"})
	oldCfg := filepath.Join(bs.dir, "old-host-config")
	raw, _ := os.ReadFile(bs.cfg)
	if err := os.WriteFile(oldCfg, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	before := bs.keys(bs.cfg)

	out, err := bs.run(bs.cfg, Rekey, testPassword, "fresh", "fresh")
	if err != nil {
		t.Fatalf("rekey: %v\n%s\n%s", err, out, bs.errs.String())
	}
	if !strings.Contains(out, "sealed to the new password") {
		t.Errorf("rekey output:\n%s", out)
	}
	after := bs.keys(bs.cfg)
	if after.EncPub == before.EncPub || after.SignSeed == before.SignSeed || after.HK != before.HK {
		t.Error("rekey must change enc_pub and sign_seed and keep hk")
	}
	if dumps := bs.objects(meta.DBPrefix); len(dumps) != 1 || dumps[0].Name != "db/2" {
		t.Errorf("dumps after rekey: %v", dumps)
	}
	if o := bs.objects(meta.LockName); len(o) != 0 {
		t.Errorf("lock left behind: %v", o)
	}

	// The new password restores, the old does not; this host backs up;
	// a host with the old keys is refused until it connects again.
	to := filepath.Join(bs.dir, "restored")
	restore := func(cfg, password string) error {
		_, err := bs.run(cfg, func(ctx context.Context, env *Env) error {
			return Restore(ctx, env, RestoreOptions{Path: bs.data, To: to, Write: true})
		}, password)
		return err
	}
	if err := restore(bs.cfg, "fresh"); err != nil {
		t.Fatalf("restore with the new password: %v\n%s", err, bs.errs.String())
	}
	sameTree(t, bs.data, to)
	if err := restore(bs.cfg, testPassword); err == nil || !strings.Contains(err.Error(), "wrong password") {
		t.Errorf("restore with the old password: %v", err)
	}
	bs.write("c.txt", []byte("after rekey"))
	bs.mustBackup(BackupOptions{Name: "three"})
	if _, err := bs.run(oldCfg, func(ctx context.Context, env *Env) error { return Backup(ctx, env, BackupOptions{}) }); err == nil || !strings.Contains(err.Error(), "was not initialized with the keys") {
		t.Errorf("backup with the old keys: %v", err)
	}
	raw, _ = os.ReadFile(oldCfg)
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, `"enc_pub"`) && !strings.Contains(line, `"sign_seed"`) && !strings.Contains(line, `"hk"`) {
			kept = append(kept, line)
		}
	}
	if err := os.WriteFile(oldCfg, []byte(strings.Join(kept, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.run(oldCfg, Connect, "fresh"); err != nil {
		t.Fatalf("connect with the new password: %v", err)
	}
	if c := bs.keys(oldCfg); c.EncPub != after.EncPub || c.HK != after.HK {
		t.Error("connect after rekey wrote other keys")
	}
	if _, err := bs.run(oldCfg, func(ctx context.Context, env *Env) error { return Backup(ctx, env, BackupOptions{Name: "four"}) }); err != nil {
		t.Errorf("backup after reconnecting: %v\n%s", err, bs.errs.String())
	}
	// Everything is still readable with the new password, including
	// what was written with the old keys.
	os.RemoveAll(to)
	if err := restore(oldCfg, "fresh"); err != nil {
		t.Fatalf("restore after everything: %v\n%s", err, bs.errs.String())
	}
	sameTree(t, bs.data, to)
	// A wrong current password, and a storage with no backups yet.
	if _, err := bs.run(bs.cfg, Rekey, "wrong", "x", "x"); err == nil || !strings.Contains(err.Error(), "wrong password") {
		t.Errorf("rekey with a wrong password: %v", err)
	}
	empty := newBackupSite(t)
	if _, err := empty.run(empty.cfg, Rekey, testPassword, "other", "other"); err != nil {
		t.Errorf("rekey of an empty storage: %v", err)
	}
	empty.write("x", []byte("x"))
	empty.mustBackup(BackupOptions{})
}
