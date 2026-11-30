//go:build gui && cgo

package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

func TestLauncherNavigation(t *testing.T) {
	t.Setenv("QT_QPA_PLATFORM", "offscreen")
	t.Setenv("QT_SCALE_FACTOR", "1")
	home := t.TempDir()
	t.Setenv("HOME", home)
	q := qt.NewQApplication([]string{"launcher-test"})
	defer runtime.UnlockOSThread()
	defer q.Delete()
	path := filepath.Join(home, ".simple-backuper", "config")
	w := newWindow(path)
	defer w.widget.Delete()
	w.widget.Show()
	qt.QCoreApplication_ProcessEvents()

	l := &w.launcher
	if l.title.TextInteractionFlags() != qt.NoTextInteraction {
		t.Fatal("screen title must not be selectable")
	}
	if l.dest.TextInteractionFlags()&qt.TextSelectableByMouse == 0 {
		t.Fatal("configuration path must remain selectable")
	}
	if w.form.currentCommand() != overviewPage || !l.create.IsVisible() || !l.connect.IsVisible() || w.job != nil {
		t.Fatal("missing configuration must offer create and connect without starting a job")
	}
	saveWindowSizes(t, w.widget, "first-launch")
	l.create.Click()
	if !l.addressRow.IsVisible() || w.form.currentCommand() != "init" || w.job != nil {
		t.Fatal("create must open a distinct preparation form")
	}
	saveWindowSizes(t, w.widget, "storage-setup")
	w.run.Click() // empty address: no filesystem write
	if _, err := os.Stat(path); !os.IsNotExist(err) || w.job != nil {
		t.Fatal("invalid address created a config or launched a job")
	}
	w.navigate(6)
	l.connect.Click()
	if w.form.currentCommand() != "connect" || !l.addressRow.IsVisible() || w.job != nil {
		t.Fatal("connect must open its own form without starting a job")
	}
	if err := writeStarterConfig(path, "/mnt/vault"); err != nil {
		t.Fatal(err)
	}
	if err := writeStarterConfig(path, "/other"); !os.IsExist(err) {
		t.Fatalf("must not overwrite an existing configuration: %v", err)
	}
	// Use inert keys and a deliberately non-local storage. Rendering the
	// launcher must depend only on config, not access storage.
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	data := fmt.Sprintf(`{"storage":"s3://not-contacted/backup","enc_pub":%q,"sign_seed":%q,"hk":%q,"files":{"~/work":5}}`, key, key, key)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	w.navigate(0)
	if w.job != nil || !l.prepare.IsVisible() || l.create.IsVisible() || l.connect.IsVisible() {
		t.Fatal("an initialized host must offer backup preparation, not initialization")
	}
	for _, size := range [][2]int{{1180, 760}, {720, 600}} {
		saveWindowShot(t, w.widget, "overview", size[0], size[1])
		if l.side.IsVisible() != (size[0] == 1180) || l.compact.IsVisible() != (size[0] == 720) {
			t.Fatal("sidebar must adapt to the compact layout")
		}
	}
	l.prepare.Click()
	if w.form.currentCommand() != "backup" || !w.form.backupName.IsVisible() || w.job != nil {
		t.Fatal("preparing a backup must not run it")
	}
	saveWindowSizes(t, w.widget, "backup-options")
	w.navigate(3)
	if w.form.currentCommand() != "restore" || w.form.restoreWrite.IsChecked() ||
		w.run.Text() != i18n.T("Preview restore") || w.job != nil {
		t.Fatal("restore must open its options in preview mode")
	}
	saveWindowSizes(t, w.widget, "restore-options")
	w.navigate(4)
	saveWindowSizes(t, w.widget, "check-options")
	w.navigate(7)
	if w.run.IsVisible() || w.job != nil {
		t.Fatal("the version page must not run a command")
	}
}

func saveWindowSizes(t *testing.T, w *qt.QWidget, name string) {
	t.Helper()
	saveWindowShot(t, w, name, 1180, 760)
	saveWindowShot(t, w, name, 720, 600)
}

func saveWindowShot(t *testing.T, w *qt.QWidget, name string, width, height int) {
	t.Helper()
	w.Resize(width, height)
	qt.QCoreApplication_ProcessEvents()
	if w.Width() != width || w.Height() != height {
		t.Fatalf("%s cannot fit %dx%d; got %dx%d", name, width, height, w.Width(), w.Height())
	}
	if dir := os.Getenv("SB_GUI_SCREENSHOTS"); dir != "" {
		image := w.Grab()
		file := filepath.Join(dir, fmt.Sprintf("%s-%dx%d.png", name, width, height))
		if !image.Save(file) {
			t.Fatalf("cannot save %s", file)
		}
	}
}
