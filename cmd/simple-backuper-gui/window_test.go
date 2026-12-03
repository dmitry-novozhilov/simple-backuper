//go:build gui && cgo

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

// Exercise the real widgets and commands headlessly. No terminal, external
// service, default config, production KDF cost or user's files involved.
func TestWindowWorkflow(t *testing.T) {
	t.Setenv("QT_QPA_PLATFORM", "offscreen")
	qapp := qt.NewQApplication([]string{"test-gui"})
	defer runtime.UnlockOSThread() // NewQApplication locked this goroutine
	defer qapp.Delete()
	dir := t.TempDir()
	src := filepath.Join(dir, "file <&>.txt")
	cfg := filepath.Join(dir, "config")
	if err := os.WriteFile(src, []byte("back me up"), 0600); err != nil {
		t.Fatal(err)
	}
	conf := fmt.Sprintf(`{"storage":%q,"files":{%q:7}}`, filepath.Join(dir, "storage"), src)
	if err := os.WriteFile(cfg, []byte(conf), 0600); err != nil {
		t.Fatal(err)
	}
	w := newWindow(cfg)
	defer w.widget.Delete()
	w.widget.Show()
	if w.job != nil || !w.home.IsVisible() {
		t.Fatal("expected idle launcher on startup")
	}
	w.form.selectCommand("configure")
	w.run.Click()
	root := w.editor.items["/"]
	if root == nil {
		t.Fatal("editor did not open")
	}
	if !root.IsExpanded() || root.ChildCount() == 0 {
		t.Fatal("editor did not show the filesystem without switching views")
	}
	e := w.editor
	// Create a wildcard in the right pane, independent of the tree selection.
	pattern := filepath.Join(dir, "*.log")
	logfile := filepath.Join(dir, "report.log")
	if err := os.WriteFile(logfile, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	e.pattern.SetText(pattern)
	e.input.SetText("0")
	e.save.Click()
	if e.entries[pattern] == nil {
		t.Fatal("glob missing from rule list")
	}
	current := "/"
	for _, part := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
		current = filepath.Join(current, part)
		e.items[current].SetExpanded(true)
	}
	leaf := e.items[logfile]
	e.tree.ItemClicked(leaf, 0)
	if !e.entries[pattern].IsSelected() || e.pattern.Text() != pattern {
		t.Fatal("path did not select winning rule")
	}
	e.rules.ItemClicked(e.entries[pattern], 0)
	if !leaf.IsSelected() || e.items[src].IsSelected() {
		t.Fatal("wrong matching paths highlighted")
	}
	deadline := time.Now().Add(3 * time.Second)
	for e.cancel != nil && time.Now().Before(deadline) {
		qt.QCoreApplication_ProcessEvents()
		time.Sleep(time.Millisecond)
	}
	if e.status.Text() != fmt.Sprintf(i18n.T("1 file · %d bytes"), 5) {
		t.Fatalf("match statistics: %s", e.status.Text())
	}
	e.edit.Click()
	if e.pattern.IsReadOnly() || e.form.IsHidden() {
		t.Fatal("edit did not open the pattern field")
	}
	e.input.SetText("3")
	e.save.Click()
	if leaf.Text(1) != "3" {
		t.Fatalf("tree did not refresh after editing glob: %q", leaf.Text(1))
	}
	e.rules.ItemDoubleClicked(e.entries[pattern], 0)
	e.pattern.SetText(src)
	e.save.Click()
	if e.status.Text() != i18n.T("Could not save the rule") || e.form.IsHidden() {
		t.Fatal("renaming over another rule should keep the edit open with an error")
	}
	renamed := filepath.Join(dir, "**/report.log")
	e.pattern.SetText(renamed)
	e.input.SetText("4")
	e.save.Click()
	if e.entries[pattern] != nil || e.entries[renamed] == nil || !e.entries[renamed].IsSelected() ||
		e.entries[renamed].Text(1) != "4" || leaf.Text(1) != "4" {
		t.Fatal("renaming should replace and select the rule, and refresh path priorities")
	}
	if !e.remove.IsEnabled() {
		t.Fatal("delete should be available for the selected rule")
	}
	e.deleteRule(renamed) // action after confirmation
	if e.entries[renamed] != nil || e.entries[src] == nil || !e.entries[src].IsSelected() || leaf.Text(1) != "0" {
		t.Fatal("deletion should remove just the selected rule and refresh path priorities")
	}
	e.tree.ItemDoubleClicked(leaf, 0)
	if e.entries[logfile] == nil || e.pattern.Text() != logfile {
		t.Fatal("double-click did not create literal rule")
	}
	e.input.SetText("0")
	e.save.Click()
	w.navigate(0)
	w.form.selectCommand("version")
	if w.run.IsVisible() || w.job != nil || !w.home.IsVisible() {
		t.Fatal("version should be displayed inline without running a job")
	}
	w.form.selectCommand("backup")
	if !w.run.IsVisible() {
		t.Fatal("switching away from version hid Run")
	}
	w.form.backupName.SetText("draft")
	w.form.selectCommand("restore")
	if !w.form.restorePath.IsVisible() || w.form.backupName.IsVisible() || w.job != nil {
		t.Fatal("tab selection must only show the chosen options")
	}
	w.form.selectCommand("backup")
	if !w.form.backupName.IsVisible() || w.form.backupName.Text() != "draft" {
		t.Fatal("switching tabs lost the options")
	}
	w.form.selectCommand("stats")
	a := w.screens["backup"].live
	b := &app.BackupProgress{SpaceUsed: 45e9, SpaceLimit: 60e9, Extensions: []app.ExtensionProgress{{Extension: "txt", Files: 3, Plain: 10000, Stored: 2500}}}
	a.render(app.ProgressSnapshot{Backup: b, FractionKnown: true, Fraction: .4})
	a.render(app.ProgressSnapshot{Backup: b, Phase: "updating priorities: 2 of 5 paths", FractionKnown: true, Fraction: .4})
	if !strings.Contains(a.bar.Text(), "2 of 5 paths") || !a.stage.IsHidden() {
		t.Fatal("measured phase is not printed inside the progress bar")
	}
	c := a.compression
	if a.bar.Value() != 400 || a.space.IsHidden() || a.space.Value() != 750 || c.table.IsHidden() || c.table.Item(0, 0).Text() != ".txt" || c.bars[0].Value() != 750 {
		t.Fatal("incorrect activity bars or compression table")
	}
	b.Extensions[0].Stored = 11000
	b.SpaceLimit = 0
	a.render(app.ProgressSnapshot{Backup: b})
	if c.bars[0].Value() != 0 || !strings.Contains(c.bars[0].Text(), "-10.0%") || !a.space.IsHidden() {
		t.Fatal("incorrect expansion or unlimited space display")
	}
	kinds := []string{"stored", "version", "error", "info", "skipped", "upkeep", "deleted", "unchanged"}
	sample := app.ProgressSnapshot{Counters: []app.ProgressCounter{{Name: "Files", Value: 42}}}
	for _, kind := range kinds {
		sample.Events = append(sample.Events, app.ProgressEvent{Kind: kind, Path: "<file>", Text: kind + " message"})
	}
	a.render(sample)
	if a.details.RowCount() != 1 || a.details.Item(0, 0).Text() != "Files" || a.details.Item(0, 1).Text() != "42" {
		t.Fatal("expected native metric and value cells")
	}
	for _, kind := range kinds {
		a.filter.SetCurrentText(kind)
		if a.recent.RowCount() != 1 || a.recent.Item(0, 1).Text() != kind || a.recent.Item(0, 2).Text() != "<file>" || a.recent.Item(0, 3).Text() != kind+" message" {
			t.Fatalf("incorrect recent events for %s", kind)
		}
	}
	a.filter.SetCurrentText("error")
	sample.Events = append(sample.Events, app.ProgressEvent{Kind: "error", Text: "new error"})
	a.render(sample)
	if a.recent.RowCount() != 2 || a.recent.Item(1, 3).Text() != "new error" {
		t.Fatal("new samples must respect the current filter")
	}
	a.filter.SetCurrentText("All")
	if a.recent.RowCount() != len(sample.Events) || a.recent.Item(0, 1).Text() != "stored" {
		t.Fatal("All must restore chronological event history")
	}
	a.reset("next")
	if a.details.RowCount() != 0 || a.recent.RowCount() != 0 {
		t.Fatal("stale activity rows after reset")
	}
	if !c.table.IsHidden() || c.table.RowCount() != 0 {
		t.Fatal("stale compression rows after reset")
	}

	until := func(ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !ready() {
			qt.QCoreApplication_ProcessEvents()
			w.tick()
			if time.Now().After(deadline) {
				t.Fatalf("window timed out: %s", w.status.Text())
			}
			time.Sleep(time.Millisecond)
		}
	}
	if !w.form.tabs.IsTabVisible(w.form.tabs.IndexOf(w.form.initPage)) {
		t.Fatal("missing init for fresh config")
	}
	w.start(request{name: "init", run: func(ctx context.Context, env *app.Env) error {
		env.KDF = func() crypt.KDFParams {
			return crypt.KDFParams{Salt: make([]byte, crypt.SaltLen), Memory: 64, Time: 1, Threads: 1}
		}
		return app.Init(ctx, env)
	}})
	j := w.job
	const pass = "not printed by the GUI"
	for range 2 {
		until(func() bool { return w.dialog != nil || w.job == nil })
		if w.dialog == nil || w.dialog.TextEchoMode() != qt.QLineEdit__Password {
			t.Fatalf("expected a masked prompt: %s", w.status.Text())
		}
		w.dialog.SetTextValue(pass)
		w.dialog.Accept()
	}
	until(func() bool { return w.job == nil })
	if j.err != nil || !strings.Contains(w.summary.Text(), "is initialized") || strings.Contains(w.summary.Text(), pass) {
		t.Fatalf("init: %v, unexpected command output", j.err)
	}

	w.navigate(0)
	w.form.selectCommand("backup")
	if strings.Contains(w.summary.Text(), "is initialized") {
		t.Fatal("init output leaked into backup")
	}
	if w.form.tabs.IsTabVisible(w.form.tabs.IndexOf(w.form.initPage)) {
		t.Fatal("init still offered after initialization")
	}
	reopened := newWindow(cfg)
	if reopened.form.tabs.IsTabVisible(reopened.form.tabs.IndexOf(reopened.form.initPage)) {
		t.Fatal("initialized config offered init on startup")
	}
	reopened.widget.Delete()
	w.form.backupName.SetText("from the window")
	w.run.Click()
	j = w.job
	if j == nil || j.name != "backup" {
		t.Fatal("Run did not launch the selected command")
	}
	if w.home.IsVisible() || w.launcher.side.IsVisible() || w.launcher.compact.IsVisible() || w.run.IsEnabled() || !w.stop.IsEnabled() {
		t.Fatal("running command does not have exclusive controls")
	}
	// Drive job completion explicitly after testing resize while busy.
	w.timer.Stop()
	statsIndex := slices.IndexFunc(tasks, func(task taskLink) bool { return task.name == "stats" })
	w.navigate(statsIndex)
	if w.job != j {
		t.Fatal("task selection replaced the active backup")
	}
	w.widget.Resize(720, 600)
	qt.QCoreApplication_ProcessEvents()
	if w.launcher.side.IsVisible() || w.launcher.compact.IsVisible() {
		t.Fatal("resizing during backup restored task navigation")
	}
	until(func() bool { return w.job == nil })
	if !w.launcher.compact.IsVisible() || w.launcher.side.IsVisible() {
		t.Fatal("compact navigation did not return after backup")
	}
	w.widget.Resize(1180, 760)
	qt.QCoreApplication_ProcessEvents()
	if w.launcher.compact.IsVisible() || !w.launcher.side.IsVisible() {
		t.Fatal("wide navigation did not return after resize")
	}
	if j.err != nil {
		t.Fatal(j.err)
	}
	if s, ok := j.progress.Snapshot(); !ok || s.Backup == nil || s.Backup.Name != "from the window" {
		t.Fatal("the backup did not use the name entered in the form")
	}
	if os.Getenv("SB_GUI_SCREENSHOTS") != "" {
		saveWindowShot(t, w.widget, "backup-result", 1180, 760)
		saveWindowShot(t, w.widget, "backup-result", 720, 600)
	}
	if !w.inspectEvents.IsVisible() {
		t.Fatal("completed backup must offer its operation log")
	}
	w.inspectEvents.Click()
	if !w.live.recent.IsVisible() || !w.live.details.IsVisible() || w.live.progress.IsVisible() ||
		!w.live.backToResult.IsVisible() || w.result.IsVisible() || w.job != nil {
		t.Fatal("operation log must show saved details without restarting the backup")
	}
	w.live.backToResult.Click()
	if w.live.widget.IsVisible() || !w.result.IsVisible() {
		t.Fatal("operation log did not return to the backup result")
	}
	if !w.archive.IsVisible() {
		t.Fatal("a completed backup must offer its archive")
	}
	w.archive.Click()
	j = w.job
	if j == nil || j.name != filesView {
		t.Fatal("backup result did not open the archive")
	}
	until(func() bool { return w.job == nil })
	if j.err != nil || j.listing == nil || w.browser.backup != "1" {
		t.Fatalf("backup result did not open backup #1: %v", j.err)
	}
	w.navigate(statsIndex)
	h := w.history
	if w.job != nil || h.data.stats == nil || h.data.stats.All.Total() != 1 || !h.plot.IsVisible() || w.home.IsVisible() {
		t.Fatal("prepared history did not open directly after backup")
	}
	h.tabs.SetCurrentIndex(1)
	compression := h.compression
	if w.job != nil || !compression.reports.IsVisible() || h.plot.IsVisible() {
		t.Fatal("compression should be available in the second tab without a job")
	}
	compression.detail.Click()
	if compression.reports.CurrentIndex() != 1 {
		t.Fatal("compression details did not open")
	}
	h.tabs.SetCurrentIndex(0)

	reopened = newWindow(cfg)
	reopened.widget.Show()
	reopened.navigate(statsIndex)
	if reopened.job != nil || reopened.history.data.stats == nil || !reopened.history.tabs.IsTabEnabled(1) {
		t.Fatal("statistics were not immediately available after reopening")
	}
	reopened.widget.Delete()

	w.navigate(0)
	w.form.selectCommand(filesView)
	if w.job != nil {
		t.Fatal("selection must not access storage")
	}
	w.run.Click()
	j = w.job
	if j == nil || w.run.IsVisible() {
		t.Fatal("Files must open directly without running a command")
	}
	until(func() bool { return w.job == nil })
	if j.err != nil || j.listing == nil || !w.browser.widget.IsVisible() {
		t.Fatalf("browser did not load the archive root: %v", j.err)
	}
	// Only a cache miss starts a statistics job. Both tabs become ready,
	// and subsequent entry uses the regenerated local data.
	caches, err := filepath.Glob(filepath.Join(dir, "statistics-*.cache"))
	if err != nil || len(caches) != 1 {
		t.Fatalf("expected a prepared cache: %v, %v", caches, err)
	}
	if err := os.Remove(caches[0]); err != nil {
		t.Fatal(err)
	}
	w.navigate(statsIndex)
	j = w.job
	if j == nil || j.name != "stats" || h.tabs.IsTabEnabled(1) {
		t.Fatal("cache miss did not start a statistics job")
	}
	until(func() bool { return w.job == nil })
	if j.err != nil || h.data.stats == nil || !h.tabs.IsTabEnabled(1) {
		t.Fatalf("statistics were not regenerated: %v", j.err)
	}
	w.navigate(0)
	w.navigate(statsIndex)
	if w.job != nil || !h.tabs.IsTabEnabled(1) {
		t.Fatal("re-entering statistics unnecessarily started a job")
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	w.navigate(statsIndex)
	if w.job != nil || !strings.Contains(w.diagnostic, cfg) || h.widget.IsVisible() {
		t.Fatal("missing config was silently shown as a successful history")
	}

	// A window close dismisses even a pending credential request, but
	// does not actually close until the command has finished cleanup.
	finish := make(chan struct{})
	w.start(request{name: "connect", run: func(ctx context.Context, env *app.Env) error {
		_, err := env.Password("Password:")
		<-finish
		return err
	}})
	until(func() bool { return w.dialog != nil })
	if w.widget.Close() || !w.widget.IsVisible() || w.dialog != nil || !w.stopping {
		t.Error("window did not wait for its command after close")
	}
	close(finish)
	until(func() bool { return w.job == nil })
	if w.widget.IsVisible() {
		t.Error("window did not close after cleanup")
	}
}
