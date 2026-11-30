//go:build gui && cgo

package main

import (
	"bytes"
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
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

func backupsAtAges(asOf time.Time, days ...int) []db.Backup {
	var backups []db.Backup
	for i, day := range days {
		backups = append(backups, db.Backup{N: int64(i + 1), Started: asOf.AddDate(0, 0, -day).Format(time.DateTime)})
	}
	return backups
}

func TestHeatMapAgeResolution(t *testing.T) {
	at := time.Date(2026, 11, 27, 9, 15, 0, 0, time.UTC)
	d := newChartData(&db.StorageStats{
		AsOf:       at,
		Backups:    backupsAtAges(at, 500, 9, 2, 1, 1, -1),
		ByPriority: []db.PriorityAges{{Priority: 9}, {Priority: 5}},
		OldestByPriority: map[int]map[int64]int64{
			9: {2: 1, 3: 4, 4: 3, 5: 2, 6: 1},
			5: {5: 2},
		},
	})
	wide := d.fitWidth(10)
	if wide.axis.cols != 10 || wide.axis.label(9) != "9" || wide.peak != 5 ||
		wide.rows[0].Files[0] != 1 || wide.rows[0].Files[1] != 5 || wide.rows[0].Files[2] != 4 || wide.rows[0].Files[9] != 1 {
		t.Fatalf("expected distinct daily counts, with same-day backups combined: %+v", wide)
	}
	narrow := d.fitWidth(3)
	if narrow.axis.cols != 3 || narrow.axis.label(0) != "0–3" || narrow.axis.label(2) != "7–9" ||
		narrow.peak != 10 || narrow.rows[0].Files[0] != 10 || narrow.rows[0].Files[2] != 1 || narrow.rows[1].Files[0] != 2 {
		t.Fatalf("expected counts combined only where days share a pixel: %+v", narrow)
	}
}

func TestStorageHistoryHeatMap(t *testing.T) {
	t.Setenv("QT_QPA_PLATFORM", "offscreen")
	qapp := qt.NewQApplication([]string{"test-history"})
	defer runtime.UnlockOSThread()
	defer qapp.Delete()

	c := newCharts()
	defer c.widget.Delete()
	c.setStorage("/mnt/vault <&>")
	c.widget.Resize(720, 600)
	c.widget.Show()
	if c.plot.IsVisible() || c.tabs.IsTabEnabled(1) || c.tabs.Count() != 2 {
		t.Fatal("statistics should show a loading state before the snapshot arrives")
	}

	at := time.Date(2026, 11, 27, 9, 15, 0, 0, time.UTC)
	s := &db.StorageStats{
		AsOf:       at,
		Backups:    backupsAtAges(at, 5, 2, 1, 0),
		ByPriority: []db.PriorityAges{{Priority: 9}, {Priority: 5}, {Priority: 1}},
		OldestByPriority: map[int]map[int64]int64{
			9: {1: 1, 2: 14, 3: 3, 4: 2},
			5: {1: 2, 2: 5, 3: 6, 4: 3},
			1: {2: 5, 4: 8},
		},
	}
	c.setStats(s)
	qt.QCoreApplication_ProcessEvents()
	if !c.plot.IsVisible() || c.widget.Width() != 720 || c.plot.Width() < 400 {
		t.Fatal("populated heat map did not fit at 720×600")
	}
	if !strings.Contains(c.subtitle.Text(), "/mnt/vault <&>") || !strings.Contains(c.subtitle.Text(), s.AsOf.Local().Format("15:04")) {
		t.Fatalf("snapshot context = %q", c.subtitle.Text())
	}
	a := c.plotArea()
	// Check the exact boundary where both the age interval and priority change.
	x, y := a.Min.X+2*a.Dx()/7, a.Min.Y+a.Dy()/3
	description := func(priority int, age string, count int) string {
		return fmt.Sprintf("%s\n%s: %s\n%s: %d", fmt.Sprintf(i18n.T("Priority %d"), priority),
			i18n.T("Age (days)"), age, i18n.T("Retained file count"), count)
	}
	if got := c.cellDescription(x-1, y-1); got != description(9, "1", 3) {
		t.Fatalf("cell before boundary = %q", got)
	}
	if got := c.cellDescription(x, y); got != description(5, "2", 5) {
		t.Fatalf("cell at boundary = %q", got)
	}
	if got := c.cellDescription(a.Max.X-1, a.Max.Y-1); got != description(1, "6", 0) {
		t.Fatalf("last cell = %q", got)
	}
	if got := c.cellDescription(x, a.Max.Y); got != "" {
		t.Fatalf("outside the data area = %q", got)
	}
	frame := c.plot.Grab()
	img := frame.ToImage()
	pixel := func(col, row int) string {
		x := a.Min.X + (2*col+1)*a.Dx()/14
		y := a.Min.Y + (2*row+1)*a.Dy()/6
		ratio := img.DevicePixelRatio()
		return img.PixelColor(int(float64(x)*ratio), int(float64(y)*ratio)).Name()
	}
	if a, b, peak, zero := pixel(1, 0), pixel(0, 1), pixel(2, 0), pixel(6, 2); a != b || a == peak || a == zero || peak == zero {
		t.Fatalf("expected one color scale across priorities: equal counts %s and %s, maximum %s, zero %s", a, b, peak, zero)
	}
	c.setStats(&db.StorageStats{AsOf: s.AsOf})
	if c.plot.IsVisible() || c.axisY.IsVisible() || c.empty.Text() != i18n.T("No retained regular files.") {
		t.Fatal("stale heat map shown for an empty report")
	}
}

func TestCompressionSummaryRows(t *testing.T) {
	source := [][]string{
		{"ext", "files", "plain", "stored", "ratio", "measured", "decision"},
		{"txt", "2", "20 MiB", "10 MiB", "0.500", "512 KiB", "best"},
		{"log", "3", "10 MiB", "4 MiB", "0.400", "512 KiB", "best"},
		{"empty", "1", "0 B", "0 B", "-", "", ""},
	}
	got := compressionSummaryRows(source)
	want := [][]string{
		{"txt", "20 MiB", "10 MiB", "50.0 %"},
		{"log", "10 MiB", "4 MiB", "60.0 %"},
		{"empty", "0 B", "0 B", "—"},
	}
	if !slices.EqualFunc(got[1:], want, slices.Equal[[]string, string]) {
		t.Fatalf("summary = %q, want %q", got[1:], want)
	}
}

func TestStorageCompressionPage(t *testing.T) {
	t.Setenv("QT_QPA_PLATFORM", "offscreen")
	qapp := qt.NewQApplication([]string{"test-compression-report"})
	defer runtime.UnlockOSThread()
	defer qapp.Delete()

	p := newStorageCompressionPage()
	defer p.widget.Delete()
	p.widget.Resize(720, 600)
	p.widget.Show()
	if p.reports.IsVisible() {
		t.Fatal("compression report active before load")
	}
	p.setReports([]reportTable{
		{title: "Extensions", rows: [][]string{
			{"ext", "files", "plain", "stored", "ratio", "measured", "decision"},
			{".txt", "2", "20 MiB", "10 MiB", "0.500", "512 KiB", "best"},
			{".log", "3", "10 MiB", "4 MiB", "0.400", "512 KiB", "best"},
		}},
		{title: "Signatures", rows: [][]string{{"signature", "ratio"}, {"1234", "0.500"}}},
	})
	qt.QCoreApplication_ProcessEvents()
	if !p.reports.IsVisible() || p.reports.CurrentIndex() != 0 || !p.detail.IsEnabled() {
		t.Fatal("compression summary did not open")
	}
	p.detail.Click()
	if p.reports.CurrentIndex() != 1 {
		t.Fatal("compression details did not open")
	}
	p.detail.Click()
	if p.reports.CurrentIndex() != 0 {
		t.Fatal("compression summary did not reopen")
	}
	p.setReports(nil)
	if p.reports.Count() != 0 || p.detail.IsVisible() {
		t.Fatal("stale compression report after clearing")
	}
}

// Capture both tabs with several backups, priorities and compression ratios
// from the real engine. No demo data is used by the application.
func TestStatisticsScreens(t *testing.T) {
	if os.Getenv("SB_GUI_SCREENSHOTS") == "" {
		t.Skip("screenshot capture not requested")
	}
	t.Setenv("QT_QPA_PLATFORM", "offscreen")
	t.Setenv("QT_SCALE_FACTOR", "1")
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	folders := []string{filepath.Join(dir, "work"), filepath.Join(dir, "reports"), filepath.Join(dir, "data")}
	rules := fmt.Sprintf(`{"storage":%q,"files":{%q:9,%q:5,%q:1}}`, filepath.Join(dir, "archive"), folders[0], folders[1], folders[2])
	if err := os.WriteFile(cfg, []byte(rules), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	env := &app.Env{ConfigPath: cfg,
		Password: func(string) ([]byte, error) { return []byte("test"), nil },
		KDF: func() crypt.KDFParams {
			return crypt.KDFParams{Salt: make([]byte, crypt.SaltLen), Memory: 64, Time: 1, Threads: 1}
		}}
	if err := app.Init(ctx, env); err != nil {
		t.Fatal(err)
	}
	plain := bytes.Repeat([]byte("A compressible record of work done.\n"), 34_000)
	dense := make([]byte, 1_100_000)
	var rng uint32 = 1
	for i := range dense {
		// Deterministic pseudo-random test bytes to show an incompressible group.
		rng = rng*1664525 + 1013904223
		dense[i] = byte(rng >> 24)
	}
	for i, added := range [][3]int{{2, 1, 4}, {1, 2, 3}, {0, 2, 3}, {2, 0, 2}} {
		for j, n := range added {
			if err := os.MkdirAll(folders[j], 0700); err != nil {
				t.Fatal(err)
			}
			for k := range n {
				ext, data := []string{"txt", "log", "dat"}[j], plain
				if j == 2 {
					data = dense
				}
				path := filepath.Join(folders[j], fmt.Sprintf("sample-%d-%d.%s", i, k, ext))
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := app.Backup(ctx, env, app.BackupOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	qapp := qt.NewQApplication([]string{"test-statistics"})
	defer runtime.UnlockOSThread()
	defer qapp.Delete()
	w := newWindow(cfg)
	defer w.widget.Delete()
	w.widget.Show()
	w.navigate(slices.IndexFunc(tasks, func(task taskLink) bool { return task.name == "stats" }))
	if w.job != nil || len(w.history.data.rows) != 3 || w.history.data.peak != 12 {
		t.Fatal("prepared heat map did not open")
	}
	saveWindowSizes(t, w.widget, "storage-history")
	w.history.tabs.SetCurrentIndex(1)
	saveWindowSizes(t, w.widget, "storage-compression")
}
