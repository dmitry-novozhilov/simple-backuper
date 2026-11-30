//go:build gui && cgo

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

func TestArchiveBrowserNavigation(t *testing.T) {
	t.Setenv("QT_QPA_PLATFORM", "offscreen")
	qapp := qt.NewQApplication([]string{"test-browser"})
	defer runtime.UnlockOSThread()
	defer qapp.Delete()

	var calls [][2]string
	b := newArchiveBrowser(func(path, backup string) { calls = append(calls, [2]string{path, backup}) })
	defer b.widget.Delete()
	b.open()
	const dir = "folder\xff"
	b.display(&app.DirectoryListing{Path: "/", Backups: []db.Backup{{N: 7, Name: "named backup"}},
		Entries: []app.DirectoryEntry{{Name: dir, IsDir: true}, {Name: "link", DisplayName: "link -> target/"}}})
	root := b.tree.CurrentItem()
	if root.ChildCount() != 1 || b.files.RowCount() != 1 || b.files.Item(0, 0).Text() != "link -> target/" {
		t.Fatal("expected a directory node and a separate symlink row")
	}
	b.tree.SetCurrentItem(root.Child(0))
	b.snapshot.SetCurrentIndex(1)
	want := [][2]string{{"/", ""}, {"/" + dir, ""}, {"/", "7"}}
	if len(calls) != len(want) {
		t.Fatalf("loads = %q", calls)
	}
	for i, v := range want {
		if calls[i] != v {
			t.Fatalf("load %d = %q, want %q", i, calls[i], v)
		}
	}
}

func TestArchiveBrowserSelectionAndSnapshotControls(t *testing.T) {
	t.Setenv("QT_QPA_PLATFORM", "offscreen")
	qapp := qt.NewQApplication([]string{"test-browser-selection"})
	defer runtime.UnlockOSThread()
	defer qapp.Delete()

	var calls, restores [][2]string
	b := newArchiveBrowser(func(path, backup string) { calls = append(calls, [2]string{path, backup}) })
	defer b.widget.Delete()
	b.onRestore(func(path, backup string) { restores = append(restores, [2]string{path, backup}) })
	b.setStorage("/mnt/vault")
	b.widget.Resize(800, 550)
	b.widget.Show()
	b.open()
	backups := []db.Backup{{N: 39}, {N: 41}, {N: 42}}
	b.display(&app.DirectoryListing{Path: "/", Backups: backups, Entries: []app.DirectoryEntry{
		{Name: "work", IsDir: true},
		{Name: "link", DisplayName: "link -> target/", Backups: "39-41"},
		{Name: "invalid\xff", DisplayName: "invalid\xff", Backups: "42"},
	}})
	qt.QCoreApplication_ProcessEvents()
	if !b.snapshot.IsVisible() || b.snapshot.Count() != len(backups)+1 || b.snapshot.CurrentIndex() != 0 {
		t.Fatal("selector must offer all backups and default to the latest version of each file")
	}
	if b.restore.IsEnabled() {
		t.Fatal("restore must be disabled before a row is selected")
	}
	b.files.SetCurrentCell(0, 3)
	if b.selection.Text() != "/link" || !b.restore.IsEnabled() {
		t.Fatal("selection should use the archive name, not the symlink display text")
	}
	b.restore.Click()
	b.files.SetCurrentCell(1, 0)
	if b.restore.IsEnabled() {
		t.Fatal("a path the restore form cannot represent must not be handed off")
	}
	b.restore.Click()
	if len(restores) != 1 || restores[0] != [2]string{"/link", "41"} {
		t.Fatalf("handoff = %q; want the selected file's actual latest version", restores)
	}

	b.snapshot.SetCurrentIndex(len(backups))
	if !strings.Contains(b.context.Text(), "/mnt/vault  ›  #042") {
		t.Fatalf("selector did not update archive location: %q", b.context.Text())
	}
	if b.selection.Text() != "" || b.restore.IsEnabled() || b.files.RowCount() != 0 {
		t.Fatal("switching snapshots must clear the old result and selection")
	}
	b.snapshot.SetCurrentIndex(len(backups)) // selecting the same backup must not reload
	if len(calls) != 2 || calls[1] != [2]string{"/", "42"} {
		t.Fatalf("selecting the current backup triggered another load: %q", calls)
	}
	b.display(&app.DirectoryListing{Path: "/", Backups: backups, Entries: []app.DirectoryEntry{
		{Name: "release.log", DisplayName: "release.log", Backups: "41-42"},
	}})
	b.files.SetCurrentCell(0, 0)
	b.restore.Click()
	if len(restores) != 2 || restores[1] != [2]string{"/release.log", "42"} {
		t.Fatalf("snapshot handoff = %q", restores)
	}
	b.snapshot.SetCurrentIndex(1)
	if len(calls) != 3 || calls[2] != [2]string{"/", "39"} {
		t.Fatalf("older snapshot was not loaded: %q", calls)
	}
	b.openBackup("43") // a result can refer to a backup not listed yet
	if len(calls) != 4 || calls[3] != [2]string{"/", "43"} || !strings.Contains(b.context.Text(), "#043") {
		t.Fatalf("new backup was not opened: %q (%q)", calls, b.context.Text())
	}
	b.display(&app.DirectoryListing{Path: "/", Backups: append(backups, db.Backup{N: 43})})
	if b.snapshot.CurrentText() != "#043" || len(calls) != 4 {
		t.Fatal("loading the new backup must select it without reloading")
	}
}

// SB_ARCHIVE_SCREENSHOTS optionally saves the running Qt screen (not a mockup).
// The deterministic listing fixture exercises the shell and view without a vault.
func TestArchiveBrowserPrototype(t *testing.T) {
	t.Setenv("QT_QPA_PLATFORM", "offscreen")
	t.Setenv("QT_SCALE_FACTOR", "1")
	qapp := qt.NewQApplication([]string{"test-browser-prototype"})
	defer runtime.UnlockOSThread()
	defer qapp.Delete()

	cfg := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(cfg, []byte(`{"storage": "/mnt/vault", "files": {}}`), 0600); err != nil {
		t.Fatal(err)
	}
	w := newWindow(cfg)
	defer w.widget.Delete()
	b := w.browser
	backups := []db.Backup{
		{N: 41, Name: "Weekly backup", Started: "2026-11-20 09:15:00"},
		{N: 42, Name: "Weekly backup", Started: "2026-11-27 09:15:00"},
	}
	work := "/home/demo/work"
	b.load = func(path, _ string) {
		var entries []app.DirectoryEntry
		switch path {
		case "/":
			entries = []app.DirectoryEntry{{Name: "home", IsDir: true}}
		case "/home":
			entries = []app.DirectoryEntry{{Name: "demo", IsDir: true}}
		case "/home/demo":
			entries = []app.DirectoryEntry{{Name: "work", IsDir: true}}
		case work:
			entries = []app.DirectoryEntry{
				{Name: "design.txt", DisplayName: "design.txt", Mode: "rw-r--r--", Owner: "demo", Group: "users", Size: "12 KiB", Mtime: "2026-11-20", Backups: "39-42"},
				{Name: "release.log", DisplayName: "release.log", Mode: "rw-r--r--", Owner: "demo", Group: "users", Size: "8 KiB", Mtime: "2026-11-20", Backups: "41-42"},
			}
		}
		b.display(&app.DirectoryListing{Path: path, Backups: backups, Entries: entries})
	}
	w.screens[filesView].resetResult()
	w.showCommand(filesView)
	w.widget.Show()
	b.open()
	b.snapshot.SetCurrentIndex(len(backups))
	for range 3 {
		b.tree.SetCurrentItem(b.tree.CurrentItem().Child(0))
	}
	b.files.SetCurrentCell(1, 0)
	b.files.SetFocus()
	w.status.SetText(i18n.T("Folder loaded."))
	if !strings.Contains(b.context.Text(), "/mnt/vault  ›  #042") {
		t.Fatalf("missing configured archive context: %q", b.context.Text())
	}

	dir := os.Getenv("SB_ARCHIVE_SCREENSHOTS")
	for _, size := range [][2]int{{1180, 760}, {720, 600}} {
		w.widget.Resize(size[0], size[1])
		qt.QCoreApplication_ProcessEvents()
		if w.widget.Width() != size[0] || w.widget.Height() != size[1] {
			t.Fatalf("window resized to %dx%d; want %dx%d", w.widget.Width(), w.widget.Height(), size[0], size[1])
		}
		if b.folder.Text() != work || b.selection.Text() != work+"/release.log" ||
			!b.snapshot.IsVisible() || !b.tree.IsVisible() || !b.files.IsVisible() || !b.restore.IsVisible() || !b.restore.IsEnabled() {
			t.Fatalf("archive controls lost visibility or selection at %dx%d", size[0], size[1])
		}
		if b.tree.Height() < 100 || b.files.Viewport().Width() < 230 || b.files.Viewport().Height() < 100 {
			t.Fatalf("archive panes clipped at %dx%d", size[0], size[1])
		}
		if dir != "" {
			file := filepath.Join(dir, fmt.Sprintf("archive-files-%dx%d.png", size[0], size[1]))
			pixmap := w.widget.Grab()
			saved := pixmap.Save(file)
			if !saved {
				t.Fatalf("could not save screenshot %s", file)
			}
		}
	}

	// A previous restore choice must not carry write mode or a destination
	// to a new archive selection.
	w.form.restoreWrite.SetChecked(true)
	w.form.restoreTo.SetText("/old/destination")
	b.restore.Click()
	if w.job != nil || w.form.currentCommand() != "restore" ||
		w.form.restorePath.Text() != work+"/release.log" || w.form.restoreBackup.Text() != "42" ||
		w.form.restoreWrite.IsChecked() || w.form.restoreTo.Text() != "" {
		t.Fatal("archive handoff must prepare a preview without running it or reusing a write destination")
	}
}
