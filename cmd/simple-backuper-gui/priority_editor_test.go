//go:build gui && cgo

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

func TestPriorityEditorPrototype(t *testing.T) {
	t.Setenv("QT_QPA_PLATFORM", "offscreen")
	t.Setenv("QT_SCALE_FACTOR", "1")
	home := t.TempDir()
	t.Setenv("HOME", home)
	qapp := qt.NewQApplication([]string{"test-gui"})
	defer runtime.UnlockOSThread()
	defer qapp.Delete()

	for _, d := range []string{"work", "Pictures", "empty", ".simple-backuper"} {
		if err := os.Mkdir(filepath.Join(home, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := filepath.Join(home, ".simple-backuper", "config")
	if err := os.WriteFile(cfg, []byte(`{
		"storage": "s3://unreachable",
		"files": {"~/work":5,"~/work/*.log":0,"~/work/release.log":9,"~/work/*.tmp":3},
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(home, "work")
	for name, size := range map[string]int{"design.txt": 12288, "debug.log": 4096, "release.log": 8192} {
		if err := os.WriteFile(filepath.Join(work, name), make([]byte, size), 0600); err != nil {
			t.Fatal(err)
		}
	}

	w := newWindow(cfg)
	defer w.widget.Delete()
	w.widget.Show()
	w.form.selectCommand("configure")
	w.run.Click()
	e := w.editor
	defer e.stop()
	qt.QCoreApplication_ProcessEvents()

	if w.summary.Text() != i18n.T("Rules") || w.launcher.composition.Text() != i18n.T("Rules") {
		t.Fatal("both the overview action and the editor must be named Rules")
	}
	if w.summary.TextInteractionFlags() != qt.NoTextInteraction {
		t.Fatal("Rules title must not be selectable")
	}
	dirPath := string(filepath.Separator)
	for _, part := range strings.Split(strings.TrimPrefix(home, dirPath), dirPath) {
		dirPath = filepath.Join(dirPath, part)
		item := e.items[dirPath]
		if item == nil {
			t.Fatalf("cannot navigate to %s from the filesystem root", dirPath)
		}
		item.SetExpanded(true)
	}

	logs := e.entries["~/work/*.log"]
	literal := e.entries["~/work/release.log"]
	unused := e.entries["~/work/*.tmp"]
	folder := e.items[work]
	if logs == nil || literal == nil || unused == nil || folder == nil {
		t.Fatal("editor did not display the home folder and all rules as written")
	}
	// Count before the folder is expanded, then check that new rows use the
	// same effective-rule highlighting when the local tree is expanded.
	clickPriorityItem(t, e.rules, logs)
	waitForPriorityStats(t, e, fmt.Sprintf(i18n.T("1 file · %d bytes"), 4096))
	folder.SetExpanded(true)
	debug := e.items[filepath.Join(work, "debug.log")]
	release := e.items[filepath.Join(work, "release.log")]
	design := e.items[filepath.Join(work, "design.txt")]
	if debug == nil || release == nil || design == nil {
		t.Fatal("expected all three test files after expanding work")
	}
	selected := e.tree.SelectedItems()
	if len(selected) != 1 || priorityPath(selected[0]) != filepath.Join(work, "debug.log") {
		t.Fatal("the glob must highlight only debug.log")
	}

	dir := os.Getenv("SB_EDITOR_SCREENSHOTS")
	for _, size := range [][2]int{{1180, 760}, {720, 600}} {
		w.widget.Resize(size[0], size[1])
		qt.QCoreApplication_ProcessEvents()
		e.tree.ScrollToItem(debug)
		if w.widget.Width() != size[0] || w.widget.Height() != size[1] {
			t.Fatalf("window could not resize to %dx%d", size[0], size[1])
		}
		if dir != "" {
			pixmap := w.widget.Grab()
			file := filepath.Join(dir, fmt.Sprintf("backup-contents-%dx%d.png", size[0], size[1]))
			saved := pixmap.Save(file)
			if !saved {
				t.Fatalf("could not save screenshot %s", file)
			}
		}
	}

	clickPriorityItem(t, e.tree, release)
	if !literal.IsSelected() || logs.IsSelected() || e.input.Text() != "9" || release.Text(1) != "9" ||
		e.status.Text() != fmt.Sprintf(i18n.T("Priority %d"), 9) {
		t.Fatal("release.log must show the exact rule and priority 9")
	}
	// Moving to design.txt from release.log must also update the winning rule.
	up := qt.NewQKeyEvent(qt.QEvent__KeyPress, int(qt.Key_Up), qt.NoModifier)
	qt.QCoreApplication_SendEvent(e.tree.QObject, up.QEvent)
	up.Delete()
	if !e.entries["~/work"].IsSelected() {
		t.Fatal("keyboard navigation did not update the winning rule")
	}
	clickPriorityItem(t, e.rules, logs) // restart the worker before switching paths
	clickPriorityItem(t, e.tree, e.items[filepath.Join(home, "Pictures")])
	if len(e.rules.SelectedItems()) != 0 || e.cancel != nil || e.edit.IsEnabled() ||
		e.status.Text() != i18n.T("No matching rule") {
		t.Fatal("a path without a rule must clear the old selection and count")
	}
	clickPriorityItem(t, e.rules, unused)
	waitForPriorityStats(t, e, fmt.Sprintf(i18n.T("%d files · %d bytes"), 0, 0))

	e.edit.Click()
	if !e.form.IsVisible() || e.pattern.IsReadOnly() || e.pattern.Text() != "~/work/*.tmp" {
		t.Fatal("editing a rule must show its original pattern in an editable field")
	}
	e.input.SetText("2")
	if err := os.Rename(cfg, cfg+".moved"); err != nil {
		t.Fatal(err)
	}
	e.save.Click()
	if e.status.Text() != i18n.T("Could not save the rule") || !e.form.IsVisible() ||
		e.input.Text() != "2" || unused.Text(1) != "3" {
		t.Fatal("failed save must retain the input without changing the rule")
	}
	if err := os.Rename(cfg+".moved", cfg); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ deleted, next int }{{1, 2}, {2, 1}, {0, 1}} {
		deleted := e.rules.TopLevelItem(step.deleted).Text(0)
		next := e.rules.TopLevelItem(step.next).Text(0)
		e.pickRule(deleted)
		e.deleteRule(deleted)
		qt.QCoreApplication_ProcessEvents()
		if e.selected != next || !e.entries[next].IsSelected() {
			t.Fatalf("after deleting %q selected %q, want %q", deleted, e.selected, next)
		}
	}
	e.deleteRule(e.selected)
	if e.rules.TopLevelItemCount() != 0 || e.selected != "" || e.remove.IsEnabled() {
		t.Fatal("deleting the only rule must clear the selection")
	}
}

func clickPriorityItem(t *testing.T, tree *qt.QTreeWidget, item *qt.QTreeWidgetItem) {
	t.Helper()
	tree.SetFocus()
	tree.ScrollToItem(item)
	rect := tree.VisualItemRect(item)
	if !rect.IsValid() {
		t.Fatalf("cannot click hidden item %q", item.Text(0))
	}
	center := rect.Center()
	pos := qt.NewQPointF2(center)
	defer pos.Delete()
	globalPos := tree.Viewport().MapToGlobal(pos)
	for _, event := range []struct {
		kind    qt.QEvent__Type
		buttons qt.MouseButton
	}{{qt.QEvent__MouseButtonPress, qt.LeftButton}, {qt.QEvent__MouseButtonRelease, qt.NoButton}} {
		mouse := qt.NewQMouseEvent2(event.kind, pos, globalPos, qt.LeftButton, event.buttons, qt.NoModifier)
		qt.QCoreApplication_SendEvent(tree.Viewport().QObject, mouse.QEvent)
		mouse.Delete()
	}
}

func waitForPriorityStats(t *testing.T, e *priorityEditor, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for e.cancel != nil && time.Now().Before(deadline) {
		qt.QCoreApplication_ProcessEvents()
		time.Sleep(time.Millisecond)
	}
	if got := e.status.Text(); got != want {
		t.Fatalf("match statistics = %q, want %q", got, want)
	}
}
