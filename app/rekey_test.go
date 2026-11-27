package app

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// failPut fails the puts of one object, as a server going away would.
type failPut struct {
	storage.Backend
	name  string
	fails int
}

func (f *failPut) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if name == f.name && f.fails > 0 {
		f.fails--
		return errors.New("injected failure")
	}
	return f.Backend.Put(ctx, name, r, size)
}

// rekeyCut runs rekey with the put of meta failing: the run stops after
// the database is sealed to the new password and before meta says so.
func (bs *bsite) rekeyCut(passwords ...string) error {
	bs.t.Helper()
	env := bs.env(bs.cfg, passwords...)
	env.Stderr = &bs.errs
	env.wrap = func(b storage.Backend) storage.Backend { return &failPut{b, meta.MetaName, 1} }
	err := Rekey(context.Background(), env, RekeyOptions{})
	if err == nil || !strings.Contains(err.Error(), "injected failure") {
		bs.t.Fatalf("rekey cut before meta: %v", err)
	}
	return err
}

// A rekey cut between the database and meta is finished by running it
// again with the same new password, and loses nothing.
func TestRekeyResume(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("a.bin", randomBytes(1, 50<<10))
	bs.mustBackup(BackupOptions{Name: "one"})
	bs.write("b.txt", []byte("b"))
	bs.mustBackup(BackupOptions{Name: "two"})

	bs.rekeyCut(testPassword, "fresh", "fresh")
	// The older dump stays under the old password, and a backup refuses
	// the newest instead of going on with what the old keys cannot open.
	if dumps := bs.objects(meta.DBPrefix); len(dumps) != 2 {
		t.Errorf("dumps after the cut: %v", dumps)
	}
	if _, err := bs.backup(BackupOptions{}); err == nil || !strings.Contains(err.Error(), "run rekey again") {
		t.Errorf("backup after the cut: %v", err)
	}
	// meta is the old one, so the current password is still the old.
	out, err := bs.run(bs.cfg, rekey, testPassword, "fresh", "fresh")
	if err != nil {
		t.Fatalf("rekey again: %v\n%s\n%s", err, out, bs.errs.String())
	}
	if !strings.Contains(out, "already sealed to the new password") {
		t.Errorf("rekey again did not finish the cut one:\n%s", out)
	}
	if dumps := bs.objects(meta.DBPrefix); len(dumps) != 1 || dumps[0].Name != "db/2" {
		t.Errorf("dumps after the rekey: %v", dumps)
	}
	to := filepath.Join(bs.dir, "restored")
	if _, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error {
		return Restore(ctx, env, RestoreOptions{Path: bs.data, To: to, Write: true})
	}, "fresh"); err != nil {
		t.Fatalf("restore with the new password: %v\n%s", err, bs.errs.String())
	}
	sameTree(t, bs.data, to)
	bs.write("c.txt", []byte("after"))
	bs.mustBackup(BackupOptions{Name: "three"})
}

// A rekey cut between the database and meta, run again with another new
// password: it refuses, and says how to go back to the backup before.
func TestRekeyResumeOtherPassword(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("a.bin", randomBytes(1, 50<<10))
	bs.mustBackup(BackupOptions{Name: "one"})
	bs.write("b.txt", []byte("b"))
	bs.mustBackup(BackupOptions{Name: "two"})

	bs.rekeyCut(testPassword, "fresh", "fresh")
	_, err := bs.run(bs.cfg, rekey, testPassword, "other", "other")
	if err == nil || !strings.Contains(err.Error(), "another new password") || !strings.Contains(err.Error(), "db/1") {
		t.Fatalf("rekey with another new password: %v", err)
	}
	// The way back: without db/2 the storage is as after backup one,
	// under the old password, and the next backup stores b.txt again.
	if err := bs.backend().Delete(context.Background(), meta.DBName(2)); err != nil {
		t.Fatal(err)
	}
	// The parts of backup two that no other backup lists are stray now.
	out := bs.mustBackup(BackupOptions{Name: "again"})
	if !strings.Contains(out, `Backup 2 "again"`) || !strings.Contains(out, "stray objects deleted") {
		t.Errorf("backup after going back:\n%s", out)
	}
	bs.readsBack(2, map[string][]byte{"a.bin": randomBytes(1, 50<<10), "b.txt": []byte("b")})
}

// rekey is Rekey with the default options, for bsite.run.
func rekey(ctx context.Context, env *Env) error { return Rekey(ctx, env, RekeyOptions{}) }
