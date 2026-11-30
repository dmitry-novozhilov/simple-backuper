package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestBrowse(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("dir/inner", []byte("x"))
	const name = "link -> not a target"
	if err := os.Symlink("dir", filepath.Join(bs.data, name)); err != nil {
		t.Fatal(err)
	}
	bs.mustBackup(BackupOptions{Name: "one"})
	bs.write("later", []byte("abc"))
	bs.mustBackup(BackupOptions{Name: "two"})
	read := func(path, backup string) *DirectoryListing {
		t.Helper()
		l, err := Browse(context.Background(), bs.env(bs.cfg), path, backup)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	root := read("", "")
	if root.Path != "/" || len(root.Entries) == 0 || !root.Entries[0].IsDir {
		t.Fatalf("root: %+v", root)
	}
	l := read(bs.data, "1")
	if l.Path != bs.data || len(l.Backups) != 2 || l.Backups[1].Name != "two" || len(l.Entries) != 2 {
		t.Fatalf("first backup: %+v", l)
	}
	dir, link := l.Entries[0], l.Entries[1]
	if dir.Name != "dir" || dir.Type != syscall.S_IFDIR || !dir.IsDir || dir.DisplayName != "dir/" {
		t.Errorf("directory: %+v", dir)
	}
	if link.Name != name || link.IsDir || link.Type != syscall.S_IFLNK || link.DisplayName != name+" -> dir" {
		t.Errorf("link: %+v", link)
	}
	for _, backup := range []string{"two", ""} {
		l := read(bs.data, backup)
		if len(l.Entries) != 3 || l.Entries[1].Name != "later" || l.Entries[1].Size != "3 B" || l.Entries[1].Backups != "2" {
			t.Errorf("%q: %+v", backup, l)
		}
	}
	for _, q := range [][2]string{{bs.data, "unknown"}, {"relative", ""}, {filepath.Join(bs.data, name), "one"}} {
		if _, err := Browse(context.Background(), bs.env(bs.cfg), q[0], q[1]); err == nil {
			t.Errorf("expected error for %q", q)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Browse(ctx, bs.env(bs.cfg), "/", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
}
