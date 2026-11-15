package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

// restore runs Restore with the password and returns its output.
func (bs *bsite) restore(opts RestoreOptions) (string, error) {
	bs.out.Reset()
	bs.errs.Reset()
	env := bs.env(bs.cfg, testPassword)
	env.Stderr = &bs.errs
	err := Restore(context.Background(), env, opts)
	return bs.out.String(), err
}

func (bs *bsite) mustRestore(opts RestoreOptions) string {
	bs.t.Helper()
	out, err := bs.restore(opts)
	if err != nil {
		bs.t.Fatalf("restore: %v\nstdout:\n%s\nstderr:\n%s", err, out, bs.errs.String())
	}
	return out
}

// sameTree compares what is under got with what is under want: types,
// content, symlink targets, permissions and mtimes.
func sameTree(t *testing.T, want, got string) {
	t.Helper()
	filepath.Walk(want, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(want, path)
		other := filepath.Join(got, rel)
		o, err := os.Lstat(other)
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			return nil
		}
		if o.Mode() != info.Mode() {
			t.Errorf("%s: mode %v, want %v", rel, o.Mode(), info.Mode())
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			a, _ := os.Readlink(path)
			b, _ := os.Readlink(other)
			if a != b {
				t.Errorf("%s: symlink -> %s, want %s", rel, b, a)
			}
			return nil
		case info.Mode().IsRegular():
			a, _ := os.ReadFile(path)
			b, _ := os.ReadFile(other)
			if !bytes.Equal(a, b) {
				t.Errorf("%s: content differs, %d bytes vs %d", rel, len(b), len(a))
			}
		}
		if !o.ModTime().Equal(info.ModTime()) {
			t.Errorf("%s: mtime %v, want %v", rel, o.ModTime(), info.ModTime())
		}
		return nil
	})
}

func TestRestore(t *testing.T) {
	bs := newBackupSite(t)
	big := randomBytes(1, 300<<10)
	bs.write("big.bin", big)
	bs.write("text.txt", bytes.Repeat([]byte("line\n"), 2000))
	bs.write("empty", nil)
	bs.write("sub/deep/file", []byte("deep"))
	bs.write("gone.txt", []byte("gone in the second backup"))
	if err := os.Chmod(filepath.Join(bs.data, "text.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(bs.data, "sub/deep"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("big.bin", filepath.Join(bs.data, "link")); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.Local)
	for _, p := range []string{"big.bin", "sub/deep/file", "sub/deep", "sub"} {
		if err := os.Chtimes(filepath.Join(bs.data, p), old, old); err != nil {
			t.Fatal(err)
		}
	}
	bs.mustBackup(BackupOptions{Name: "one"})
	// Keep what the first backup saw, then change things.
	snapshot := filepath.Join(bs.dir, "snapshot")
	copyTree(t, bs.data, snapshot)
	big2 := append([]byte(nil), big...)
	big2[150<<10] ^= 1
	bs.write("big.bin", big2)
	os.Remove(filepath.Join(bs.data, "gone.txt"))
	bs.write("added.txt", []byte("added in the second backup"))
	bs.mustBackup(BackupOptions{Name: "two"})

	// A dry run writes nothing and says what it would do.
	to := filepath.Join(bs.dir, "restored")
	out := bs.mustRestore(RestoreOptions{Path: bs.data, To: to})
	if _, err := os.Lstat(to); !os.IsNotExist(err) {
		t.Errorf("dry run created %s: %v", to, err)
	}
	if !strings.Contains(out, "Would restore") || !strings.Contains(out, "big.bin: file of 307.2 KB written") || !strings.Contains(out, "link: symlink -> big.bin created") {
		t.Errorf("dry run output:\n%s", out)
	}

	// The newest backup, written: the tree comes back as it is now.
	out = bs.mustRestore(RestoreOptions{Path: bs.data, To: to, Write: true})
	if !strings.Contains(out, "Restored "+bs.data+" of backup 2 \"two\" to "+to+": 5 files, 3 directories, 1 symlinks;") {
		t.Errorf("summary:\n%s", out)
	}
	sameTree(t, bs.data, to)
	sameTree(t, to, bs.data)
	if _, err := os.Lstat(filepath.Join(to, "gone.txt")); !os.IsNotExist(err) {
		t.Errorf("gone.txt restored from backup 2: %v", err)
	}
	// Again: nothing to write, every file unchanged.
	out = bs.mustRestore(RestoreOptions{Path: bs.data, To: to, Write: true, Verbose: true})
	if !strings.Contains(out, "0 B to write, 5 files unchanged") || strings.Contains(out, "written") || !strings.Contains(out, "text.txt: file of 10.0 KB unchanged") {
		t.Errorf("second restore:\n%s", out)
	}
	// The database copy is back in place for the next backup.
	if copies, _ := filepath.Glob(filepath.Join(bs.dir, "db-2-*.sqlite")); len(copies) != 1 {
		t.Errorf("database copies after restore: %v", copies)
	}

	// The first backup by name, over the same directory: big.bin is
	// rewritten with its old content, gone.txt comes back, added.txt is
	// left alone because restore only adds and replaces.
	out = bs.mustRestore(RestoreOptions{Backup: "one", Path: bs.data, To: to, Write: true})
	if !strings.Contains(out, "big.bin: file of 307.2 KB rewritten") || !strings.Contains(out, "gone.txt: file of 25 B written") {
		t.Errorf("restore of backup one:\n%s", out)
	}
	os.Remove(filepath.Join(to, "added.txt")) // which moved the mtime of the directory
	if info, err := os.Lstat(snapshot); err == nil {
		os.Chtimes(to, info.ModTime(), info.ModTime())
	}
	sameTree(t, snapshot, to)
	sameTree(t, to, snapshot)

	// One file by number, to a new name, and the root of the file system.
	one := filepath.Join(bs.dir, "copy.bin")
	bs.mustRestore(RestoreOptions{Backup: "1", Path: filepath.Join(bs.data, "big.bin"), To: one, Write: true})
	if got, _ := os.ReadFile(one); !bytes.Equal(got, big) {
		t.Errorf("single file: %d bytes", len(got))
	}
	all := filepath.Join(bs.dir, "all")
	bs.mustRestore(RestoreOptions{Path: "/", To: all, Write: true})
	sameTree(t, bs.data, filepath.Join(all, bs.data))

	// Things in the way are replaced: a symlink where a file goes, a
	// file where a directory goes.
	os.Remove(filepath.Join(to, "text.txt"))
	os.Symlink("nowhere", filepath.Join(to, "text.txt"))
	os.RemoveAll(filepath.Join(to, "sub"))
	os.WriteFile(filepath.Join(to, "sub"), []byte("not a dir"), 0o644)
	out = bs.mustRestore(RestoreOptions{Path: bs.data, To: to, Write: true})
	if !strings.Contains(out, "text.txt: file of 10.0 KB replaces a symlink") || !strings.Contains(out, "sub: directory replaces a file") {
		t.Errorf("replacing:\n%s", out)
	}
	sameTree(t, bs.data, to)

	// Errors: a path never backed up, a path not in this backup, a
	// wrong password, a relative path.
	if _, err := bs.restore(RestoreOptions{Path: filepath.Join(bs.data, "nothing"), To: to}); err == nil || !strings.Contains(err.Error(), "was never backed up") {
		t.Errorf("unknown path: %v", err)
	}
	if _, err := bs.restore(RestoreOptions{Backup: "one", Path: filepath.Join(bs.data, "added.txt"), To: to}); err == nil || !strings.Contains(err.Error(), "is in backup 1") {
		t.Errorf("path absent from the backup: %v", err)
	}
	if _, err := bs.restore(RestoreOptions{Backup: "three", Path: bs.data, To: to}); err == nil || !strings.Contains(err.Error(), `no backup "three"; there are: 1 "one", 2 "two"`) {
		t.Errorf("unknown backup: %v", err)
	}
	if _, err := bs.restore(RestoreOptions{Path: "data", To: to}); err == nil || !strings.Contains(err.Error(), "not absolute") {
		t.Errorf("relative path: %v", err)
	}
	env := bs.env(bs.cfg, "wrong")
	env.Stderr = &bs.errs
	if err := Restore(context.Background(), env, RestoreOptions{Path: bs.data, To: to}); err == nil || !strings.Contains(err.Error(), "wrong password") {
		t.Errorf("wrong password: %v", err)
	}

	// A host with nothing but the storage in its config restores by the
	// password alone.
	fresh := bs.config("fresh")
	env = bs.env(fresh, testPassword)
	env.Stderr = &bs.errs
	bare := filepath.Join(bs.dir, "bare")
	if err := Restore(context.Background(), env, RestoreOptions{Path: bs.data, To: bare, Write: true}); err != nil {
		t.Fatalf("restore without keys: %v\n%s", err, bs.errs.String())
	}
	sameTree(t, bs.data, bare)

	// A part gone from the storage makes its file incomplete; the rest
	// is restored and the run fails at the end.
	d := bs.dump(2)
	tree := bs.tree(d)
	ids := partsOf(t, d, tree["big.bin"].versions[1].ID)
	if err := bs.backend().Delete(context.Background(), meta.PartName(ids[len(ids)-1])); err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(bs.dir, "partial")
	out, err := bs.restore(RestoreOptions{Path: bs.data, To: partial, Write: true})
	if err == nil || !strings.Contains(err.Error(), "1 files incomplete") {
		t.Errorf("restore with a missing part: %v\n%s", err, out)
	}
	if !strings.Contains(bs.errs.String(), "big.bin: incomplete, part") {
		t.Errorf("stderr:\n%s", bs.errs.String())
	}
	if _, err := os.Lstat(filepath.Join(partial, "big.bin")); !os.IsNotExist(err) {
		t.Errorf("incomplete big.bin was written: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(partial, "text.txt")); len(got) != 10000 {
		t.Errorf("text.txt beside the incomplete file: %d bytes", len(got))
	}
	if entries, _ := os.ReadDir(partial); len(entries) != 5 {
		t.Errorf("entries of the partial restore: %v", entries)
	}
}

// copyTree copies a tree for later comparison, keeping modes and mtimes.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		switch {
		case info.IsDir():
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if err := os.WriteFile(target, data, 0o600); err != nil {
				return err
			}
		}
		if err := os.Chmod(target, info.Mode().Perm()); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// mtimes last, bottom-up: writing into a directory changes its own.
	var paths []string
	filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if info.Mode()&os.ModeSymlink == 0 {
			paths = append(paths, path)
		}
		return nil
	})
	for i := len(paths) - 1; i >= 0; i-- {
		info, _ := os.Lstat(paths[i])
		rel, _ := filepath.Rel(src, paths[i])
		if err := os.Chtimes(filepath.Join(dst, rel), info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
}
