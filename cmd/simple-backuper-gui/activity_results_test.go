//go:build gui && cgo

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

func TestOperationScreensCompact(t *testing.T) {
	t.Setenv("QT_QPA_PLATFORM", "offscreen")
	t.Setenv("QT_SCALE_FACTOR", "1")
	qapp := qt.NewQApplication([]string{"test-operation"})
	defer runtime.UnlockOSThread()
	defer qapp.Delete()

	w := newWindow(filepath.Join(t.TempDir(), "config"))
	defer w.widget.Delete()
	w.showCommand("backup")
	s := w.commandScreen
	a := s.live
	w.widget.Resize(720, 600)
	w.widget.Show()
	s.resetResult()
	a.reset("backup")
	a.widget.Show()
	assertCompact := func() {
		t.Helper()
		qt.QCoreApplication_ProcessEvents()
		if w.widget.Width() != 720 || w.widget.Height() != 600 {
			t.Fatalf("workspace expanded past 720×600 to %d×%d", w.widget.Width(), w.widget.Height())
		}
	}

	now := time.Now()
	path := "/home/demo/<file>&/" + strings.Repeat("very-long-directory/", 20) + "release.log"
	p := app.ProgressSnapshot{
		Title: "backup", To: "/vault", Current: path, Stage: "walking", Unit: "paths",
		Items: 12, ItemsTotal: 19, Bytes: 10000000, BytesTotal: 16000000,
		At: now, Started: now.Add(-time.Minute), ETA: 5 * time.Second, ETAKnown: true, Rate: 2e6, RateUnit: "bytes",
		Backup: &app.BackupProgress{Number: 42, Name: "daily", ScannedPaths: 19, SpaceUsed: 86e9, SpaceLimit: 100e9},
	}
	a.render(p)
	assertCompact()
	if a.bar.Maximum() != 0 || !a.percent.IsHidden() || strings.Contains(a.counts.Text(), i18n.T("Walk ETA ")) {
		t.Fatal("unmeasured scan showed an estimate")
	}
	if a.overview.HorizontalScrollBar().Maximum() != 0 || a.current.Text() != path {
		t.Fatal("long path widened the workspace or changed content")
	}
	p.Backup.ScanDone, p.FractionKnown, p.Fraction = true, true, 0.625
	p.Backup.File, p.Backup.FileRead, p.Backup.FileSize = path, 10, 20
	p.Backup.FileMap = []app.FileCell{{Uploaded: 10}, {}} // second half is not read yet
	p.Backup.Extensions = []app.ExtensionProgress{{Extension: "txt", Files: 1, Plain: 10, Stored: 5}}
	a.render(p)
	if a.percent.IsHidden() || a.bar.Value() != 625 || !strings.Contains(a.counts.Text(), "10.0 MB / 16.0 MB") {
		t.Fatal("measured phase did not show bytes and percentage")
	}
	// All panels are displayed together, without opening a details page.
	p.Current, p.Backup.File = "/home/demo/work/release.log", "/home/demo/work/release.log"
	p.Events = []app.ProgressEvent{
		{At: now, Kind: "info", Text: "Opening storage"},
		{At: now.Add(time.Second), Kind: "stored", Path: p.Current, Text: "Stored new version"},
	}
	a.render(p)
	assertCompact()
	if a.backToResult.IsVisible() || !a.bar.IsVisible() || !a.recent.IsVisible() ||
		!a.details.IsVisible() || a.details.RowCount() == 0 || !a.file.widget.IsVisible() ||
		!a.compression.table.IsVisible() || a.compression.table.RowCount() != 1 {
		t.Fatal("progress, events, counters, file map and compression must be visible together")
	}
	accent := a.compression.bars[0].Palette().ColorWithCr(qt.QPalette__Highlight).Name()
	for _, bar := range []*qt.QProgressBar{a.bar, a.space} {
		if got := bar.Palette().ColorWithCr(qt.QPalette__Highlight).Name(); got != accent {
			t.Fatalf("progress bar accent %s differs from compression accent %s", got, accent)
		}
	}
	if a.overview.VerticalScrollBar().Maximum() != 0 {
		t.Fatalf("representative backup progress must fit at 720×600; scroll range is %d px", a.overview.VerticalScrollBar().Maximum())
	}
	if os.Getenv("SB_GUI_SCREENSHOTS") != "" {
		w.busy(true)
		w.pause.Show()
		w.pause.SetEnabled(true)
		w.status.SetText("")
		a.recent.SelectRow(1)
		saveWindowSizes(t, w.widget, "backup-progress")
		w.busy(false)
	}
	// Switching between equally active files must not move the panels,
	// regardless of the length of the displayed path.
	assertCompact()
	progressHeight, fileMapTop := a.progress.Height(), a.file.widget.Y()
	p.Current, p.Backup.File = path, path
	a.render(p)
	assertCompact()
	if a.progress.Height() != progressHeight || a.file.widget.Y() != fileMapTop ||
		a.overview.VerticalScrollBar().Maximum() != 0 || a.overview.HorizontalScrollBar().Maximum() != 0 {
		t.Fatal("the longer current path shifted the progress layout")
	}
	a.current.SelectAll()
	a.render(p)
	if !a.current.IsReadOnly() || a.current.SelectedText() != path || a.current.ToolTip() != operationTooltip(path) {
		t.Fatal("the full current path must remain selectable and available as a tooltip")
	}
	a.setControlPhase(activityPauseRequested)
	if a.phase.Text() != i18n.T("Pause requested") || !a.bar.IsHidden() || strings.Contains(a.counts.Text(), i18n.T("Walk ETA ")) {
		t.Fatal("pause request looked like ongoing work or confirmed pause")
	}
	a.setControlPhase(activityPaused)
	if a.phase.Text() != i18n.T("Paused") {
		t.Fatal("acknowledged pause not shown")
	}
	a.setControlPhase(activityRunning)
	if a.bar.IsHidden() {
		t.Fatal("resuming did not restore measured progress")
	}
	a.setControlPhase(activityStopping)
	if a.phase.Text() != i18n.T("Stopping") || !a.bar.IsHidden() {
		t.Fatal("stop waiting state not shown")
	}
	p.Events = []app.ProgressEvent{
		{At: now, Kind: "info", Text: "Opening storage"},
		{At: now.Add(time.Second), Kind: "error", Path: path, Text: "<access denied>"},
	}
	// The map comes from the upload state, not the event log. The second
	// stretch is now read and one failed byte must make it red.
	p.Backup.FileRead = p.Backup.FileSize
	p.Backup.FileMap[1] = app.FileCell{Packing: 9, Failed: 1}
	a.render(p)
	assertCompact()
	if !a.current.IsVisible() || a.current.Text() != path || !a.file.path.IsHidden() {
		t.Fatal("the current path must be visible in the context card without duplication")
	}
	if !a.file.widget.IsVisible() || len(a.file.cells) != 2 || a.file.cells[1] != 5 {
		t.Fatalf("current file map did not mark its failed stretch: %v", a.file.cells)
	}
	a.recent.SelectRow(1)
	a.filter.SetCurrentText(i18n.T("Warnings only"))
	if a.recent.RowCount() != 1 || !strings.Contains(a.eventText.ToPlainText(), path+"\n\n<access denied>") {
		t.Fatal("warning filter lost the selected event or changed its plain text")
	}

	// Check differences are findings, even though the command deliberately
	// returns an error. The path and reason survive in the table and text.
	j := &job{name: "check", err: errors.New("1 disk difference found"), tables: []reportTable{{
		title: "Likely changes after backup", rows: [][]string{{"Finding", "Count", "Example"},
			{"path differs from backup", "1", path + ": contents differ"}},
	}}}
	s.finishResult(j, "check failed")
	s.hasResult = true
	assertCompact()
	if s.summary.Text() != i18n.T("Differences found") || s.tables == nil || a.widget.IsVisible() {
		t.Fatal("did not separate the completed verdict and findings from live progress")
	}
	s.showDiagnostic.Click()
	assertCompact()
	if !s.diagnosticText.IsReadOnly() || !strings.Contains(s.diagnosticText.ToPlainText(), path+": contents differ") {
		t.Fatal("read-only diagnostic lost a finding")
	}
	s.showPrevious()
	if s.summary.Text() != i18n.T("Differences found") || !s.tables.IsVisible() {
		t.Fatal("reopening did not return to the result")
	}
	s.resetResult()
	if s.tables != nil || s.diagnosticText.ToPlainText() != "" || !s.result.IsHidden() {
		t.Fatal("reset leaked the previous result into a new job")
	}
}

func TestBackupMaintenancePhaseTitle(t *testing.T) {
	s := app.ProgressSnapshot{Phase: "upkeep: packing small parts", FractionKnown: true}
	want := fmt.Sprintf(i18n.T("upkeep: %s"), i18n.T("packing small parts"))
	if title, _, measured := activityPhase(s, activityRunning); title != want || !measured {
		t.Fatalf("maintenance phase = %q, measured = %t; want %q and measured progress", title, measured, want)
	}
}

func TestOperationNamedUploadHasOnlyOwnTotals(t *testing.T) {
	p := app.ProgressSnapshot{Phase: "uploading the database", FractionKnown: true, Bytes: 1e6, BytesTotal: 2e6,
		Items: 300, ItemsTotal: 400, ETAKnown: true, ETA: time.Minute, Rate: 42,
		Backup: &app.BackupProgress{ScanDone: true}}
	if got := phaseCounts(p); got != "1.0 MB / 2.0 MB" {
		t.Fatalf("phase counts mix upload and walk totals: %q", got)
	}
}
