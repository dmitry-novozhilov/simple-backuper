package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/db"
)

func TestStorageStatsCommand(t *testing.T) {
	bs := newBackupSite(t)
	// A separate config directory: no host keys, matching rules or local
	// database copy. The report must come from the signed storage database.
	reader := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(reader, []byte("{"+bs.storageJSON()+"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(tui bool) (string, error) {
		return bs.run(reader, func(ctx context.Context, env *Env) error {
			return Stats(ctx, env, StatsOptions{Storage: true, TUI: tui})
		})
	}
	_, err := run(false)
	wantErr(t, err, "holds no backups")
	bs.mustBackup(BackupOptions{}) // only the directory, not a regular file
	if out, err := run(false); err != nil || !strings.Contains(out, "No retained regular files.") {
		t.Fatalf("empty history: %v\n%s", err, out)
	}
	bs.write("secret-name", []byte("first version"))
	bs.write("other.hi", nil)
	bs.mustBackup(BackupOptions{})
	bs.write("secret-name", []byte("second and longer"))
	if err := os.Remove(filepath.Join(bs.data, "other.hi")); err != nil {
		t.Fatal(err)
	}
	bs.mustBackup(BackupOptions{})
	out, err := run(false)
	if err != nil {
		t.Fatal(err)
	}
	// One count for both versions; the path now gone from disk also
	// counts. Both series in the same age bin, but separate priorities.
	for _, row := range []string{"9 1 0 0 0 0 0 1 █·····", "5 1 0 0 0 0 0 1 █·····", "all 2 0 0 0 0 0 2"} {
		found := false
		for _, line := range strings.Split(out, "\n") {
			if strings.Join(strings.Fields(line), " ") == row {
				found = true
			}
		}
		if !found {
			t.Errorf("no row %q:\n%s", row, out)
		}
	}
	if strings.Contains(out, "secret-name") || strings.Contains(out, "\x1b") {
		t.Errorf("names or control sequences in plain output:\n%s", out)
	}
	_, err = run(true)
	wantErr(t, err, "--tui needs a terminal")
}

func TestStorageStatsCallback(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("private-file", []byte("first"))
	bs.write("private.hi", nil)
	bs.mustBackup(BackupOptions{})

	// No host keys or local copy: the typed path must load and verify the
	// storage database just like the printed report.
	reader := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(reader, []byte("{"+bs.storageJSON()+"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := bs.env(reader)
	ctx := context.Background()
	s, err := newSession(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	var got *db.StorageStats
	env.StorageStats = func(value *db.StorageStats) {
		if got != nil {
			t.Error("storage report delivered twice")
		}
		got = value
		// It is safe to work with this value after the command returns;
		// a UI callback must not extend the database lock's lifetime.
		lock, err := s.lockLocal()
		if err != nil {
			t.Errorf("lock still held during callback: %v", err)
			return
		}
		lock.Close()
	}
	lock, err := s.lockLocal()
	if err != nil {
		t.Fatal(err)
	}
	opts := StatsOptions{Storage: true}
	err = Stats(ctx, env, opts)
	lock.Close()
	wantErr(t, err, "another simple-backuper holds")
	if got != nil {
		t.Fatal("delivered a report despite the local lock")
	}

	bs.out.Reset()
	env.Progress = new(ProgressReader)
	if err := Stats(ctx, env, opts); err != nil {
		t.Fatal(err)
	}
	want := []db.PriorityAges{{Priority: 9, Files: db.AgeCounts{1}}, {Priority: 5, Files: db.AgeCounts{1}}}
	if got == nil || got.AsOf.IsZero() || got.All != (db.AgeCounts{2}) || !slices.Equal(got.ByPriority, want) {
		t.Fatalf("typed storage report: %+v", got)
	}
	if strings.Contains(bs.out.String(), "Age of the oldest") {
		t.Errorf("also printed a report:\n%s", bs.out.String())
	}
	if snap, ok := env.Progress.Snapshot(); !ok || snap.Title != "storage stats" || snap.Phase != "counting the oldest retained file versions" || snap.ETAKnown {
		t.Errorf("storage stats progress: %+v", snap)
	}
}

func TestStorageStatsCharts(t *testing.T) {
	s := &db.StorageStats{
		AsOf:       time.Unix(0, 0).UTC(),
		FromDays:   [6]int{0, 1, 7, 30, 90, 365},
		ByPriority: []db.PriorityAges{{Priority: 7, Files: db.AgeCounts{0, 0, 0, 8, 0, 1}}, {Priority: 0, Files: db.AgeCounts{1}}},
		All:        db.AgeCounts{1, 0, 0, 8, 0, 1},
	}
	report := renderStorageStats(s)
	var lines []string
	for _, line := range strings.Split(report, "\n") {
		lines = append(lines, strings.Join(strings.Fields(line), " "))
	}
	for _, want := range []string{
		"priority <1d 1-6d 7-29d 30-89d 90-364d 365d+ files by age",
		"7 0 0 0 8 0 1 9 ···█·▁",
		"0 1 0 0 0 0 0 1 ▁·····",
		"all 1 0 0 8 0 1 10",
		"30-89d 8 " + strings.Repeat("█", 32),
		"365d+ 1 ████",
		"<1d 1 " + strings.Repeat("█", 32), // local scale for priority 0
	} {
		if !slices.Contains(lines, want) {
			t.Errorf("missing %q:\n%s", want, report)
		}
	}
}

func TestReportPager(t *testing.T) {
	p := newReportPager("one\n01234567█9\nthree\nfour\nfive\n")
	view := func(w, h int, want ...string) {
		t.Helper()
		lines := p.draw(w, h)
		if len(lines) != h || !strings.HasPrefix(lines[h-1].render(w, noColor), "q:") {
			t.Fatalf("page of height %d: %v", h, lines)
		}
		for i, s := range want {
			if got := lines[i].render(w, noColor); got != s {
				t.Errorf("page row %d: %q, want %q", i, got, s)
			}
		}
	}
	view(6, 3, "one", "012345")
	p.key('l', 6, 3)
	view(6, 3, "", "34567█")
	p.key('h', 6, 3)
	p.key(' ', 6, 3)
	view(6, 3, "three", "four")
	p.key(' ', 6, 3)
	view(6, 3, "four", "five")
	view(20, 7, "one", "01234567█9", "three", "four", "five", "") // resized
	p.key('q', 20, 7)
	select {
	case <-p.dismissed:
	default:
		t.Error("q did not close the report")
	}
}
