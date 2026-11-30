package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// sampleTask is a restore well under way: 4 paths done in 40 s, one of
// them a file of 100 MB that took 30 s.
func sampleTask() screen {
	now := time.Date(2026, 11, 15, 10, 30, 0, 0, time.Local)
	t := &taskView{title: `restore of backup 3 "nightly"`, from: "/home/me", to: "/tmp/r", started: now.Add(-2 * time.Minute),
		stage: "restoring", unit: "paths", items: 4, itemsTotal: 10, bytes: 100e6, bytesTotal: 400e6, current: "/home/me/videos/holiday.mkv",
		figures: []figure{{"written", 3, false}, {"unchanged", 1, false}, {"failed", 0, true}, {"incomplete", 2, true}}}
	for range 3 {
		t.fit.add(0, 10*time.Second/3)
	}
	t.fit.add(100e6, 30*time.Second+10*time.Second/3)
	return screen{task: t, now: now, rate: 2e6,
		events: []event{{now, evInfo, "docs/" + strings.Repeat("deep/", 30) + "a.txt", "file of 1 KB written"}, {now, evError, "", "/home/me/b: incomplete"}}}
}

func TestRenderTask(t *testing.T) {
	s := sampleTask()
	// 6 paths at 3.33 s and 300 MB at 0.3 s a MB: 110 s.
	l := renderTaskStatus(s, 140).render(140, noColor)
	if want := "█25.0% · restoring · ETA 1m50s · 2.0 MB/s · 100.0 MB of 400.0 MB · 4 of 10 paths · /home/me/videos/holiday.mkv░"; !strings.HasPrefix(l, want) {
		t.Errorf("status line %q, want it to start with %q", l, want)
	}
	if n := utf8.RuneCountInString(l); n != 140 {
		t.Errorf("status line of %d cells in 140", n)
	}
	s.phase = "loading the database"
	if l := renderTaskStatus(s, 120).render(120, noColor); !strings.Contains(l, "loading the database…") || strings.ContainsAny(l, "%█") || strings.Contains(l, "holiday") || strings.Contains(l, "ETA") {
		t.Errorf("status line in a phase: %q", l)
	}
	s.phase = ""

	lines := renderTaskTUI(s, 100, 20)
	if len(lines) != 20 {
		t.Fatalf("%d lines in 20", len(lines))
	}
	var text []string
	for _, l := range lines {
		text = append(text, l.render(100, noColor))
	}
	all := strings.Join(text, "\n")
	for _, want := range []string{`simple-backuper  restore of backup 3 "nightly"`, "00:02:00", "From      /home/me", "To        /tmp/r", "Progress", "ETA 1m50s",
		"Done      3 written · 1 unchanged · 0 failed · 2 incomplete", "Now       /home/me/videos/holiday.mkv", "Recent", "deep/a.txt  file of 1 KB written", "q: stop"} {
		if !strings.Contains(all, want) {
			t.Errorf("full screen lacks %q:\n%s", want, all)
		}
	}
	// A figure that alarms is red when not 0, and only then.
	for _, l := range lines {
		for _, sg := range l {
			if strings.Contains(sg.text, "incomplete") && sg.st != red || strings.Contains(sg.text, "failed") && sg.st == red {
				t.Errorf("figure %q in style %v", sg.text, sg.st)
			}
		}
	}
	s.stopping = true
	if l := renderTaskTUI(s, 100, 20)[19].render(100, noColor); !strings.Contains(l, "Stopping") {
		t.Errorf("footer while stopping: %q", l)
	}
	// Before its stage a task shows what it does, without counts.
	s.task = &taskView{title: "check", started: s.now}
	if l := renderTaskStatus(s, 80).render(80, noColor); !strings.Contains(l, "0.0% · starting…") {
		t.Errorf("status line before the stage: %q", l)
	}
}

// The stage of a task fits its items as a backup fits its files: each
// point is the time since the item before.
func TestTaskStage(t *testing.T) {
	p := newProgress()
	p.startTask("check", "", "")
	p.taskStage("reading", "objects", 2, 300)
	p.taskBytes(50)
	p.taskItem(50)
	p.taskItem(200)
	s := p.read(time.Now())
	if tk := s.task; tk.items != 2 || tk.bytes != 300 || tk.fit.n != 2 || tk.fit.sx != 300 || tk.fraction() != 1 {
		t.Errorf("task %+v", tk)
	}
	if eta, ok := s.task.eta(); !ok || eta != 0 {
		t.Errorf("ETA when done: %v, %v", eta, ok)
	}
	// The next stage counts anew, and keeps the figures.
	p.taskFigure("deleted", 1, false)
	p.taskStage("deleting", "objects", 5, 0)
	if tk := p.read(time.Now()).task; tk.items != 0 || tk.bytes != 0 || tk.fit.n != 0 || len(tk.figures) != 1 || tk.rateText(3) != "3 objects/s" {
		t.Errorf("next stage %+v", tk)
	}
}

// The progress of restore, check and replicate ends with every item and
// byte of their stages counted, and their figures right.
func TestTaskProgressOfCommands(t *testing.T) {
	packing(t, 64<<10, 200<<10)
	bs := newBackupSite(t)
	bs.write("big.bin", randomBytes(1, 300<<10))
	for i := range 10 {
		bs.write(filepath.Join("d", string(rune('a'+i))+".bin"), randomBytes(int64(10+i), 5<<10))
	}
	bs.mustBackup(BackupOptions{})
	done := func(what string, p *progress, items, bytes int64) *taskView {
		t.Helper()
		tk := p.read(time.Now()).task
		if tk.items != tk.itemsTotal || tk.bytes != tk.bytesTotal || items >= 0 && tk.items != items || bytes >= 0 && tk.bytes != bytes {
			t.Errorf("%s: %d of %d items, %d of %d bytes; want %d and %d", what, tk.items, tk.itemsTotal, tk.bytes, tk.bytesTotal, items, bytes)
		}
		return tk
	}
	figure := func(tk *taskView, name string) int64 {
		for _, f := range tk.figures {
			if f.name == name {
				return f.n
			}
		}
		return -1
	}
	// The data directory, d and 11 files of 350 KB.
	const paths, size = 13, 300<<10 + 10*5<<10 + 45*300
	to := filepath.Join(t.TempDir(), "r")
	restore := func(write bool) *taskView {
		p := newProgress()
		if _, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error {
			return Restore(ctx, env, RestoreOptions{Path: bs.data, To: to, Write: write, prog: p})
		}, testPassword); err != nil {
			t.Fatal(err)
		}
		return done("restore", p, paths, -1)
	}
	if tk := restore(false); figure(tk, "to write") != 11 || figure(tk, "written") != -1 {
		t.Errorf("dry run: %+v", tk.figures)
	}
	if tk := restore(true); figure(tk, "written") != 11 || figure(tk, "unchanged") != 0 || figure(tk, "failed") != 0 {
		t.Errorf("restore: %+v", tk.figures)
	}
	if tk := restore(true); figure(tk, "written") != 0 || figure(tk, "unchanged") != 11 {
		t.Errorf("restore over itself: %+v", tk.figures)
	}
	sameTree(t, bs.data, to)

	p := newProgress()
	if _, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Check(ctx, env, CheckOptions{Deep: true, prog: p}) }); err != nil {
		t.Fatal(err)
	}
	parts, packs := bs.objectsByKind()
	if tk := done("check", p, int64(parts+packs), -1); figure(tk, "problems") != 0 {
		t.Errorf("check: %+v", tk.figures)
	}

	p = newProgress()
	replica := filepath.Join(bs.dir, "replica")
	if _, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error {
		return Replicate(ctx, env, ReplicateOptions{To: replica, prog: p})
	}); err != nil {
		t.Fatal(err)
	}
	if tk := p.read(time.Now()).task; figure(tk, "copied") != int64(parts+packs) {
		t.Errorf("replicate: %+v", tk.figures)
	}
}

// cancelOnGet cancels at the first direct part read, not the read-ahead
// of whole objects (which can begin before any path is restored).
type cancelOnGet struct {
	storage.Backend
	cancel context.CancelFunc
}

func (c *cancelOnGet) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if strings.HasPrefix(name, "parts/") && length >= 0 {
		c.cancel()
	}
	return c.Backend.Get(ctx, name, offset, length)
}

// A restore stopped says how far it got, and leaves no temporary file.
func TestRestoreInterrupted(t *testing.T) {
	bs := newBackupSite(t)
	bs.writeFiles(5, 1)
	bs.mustBackup(BackupOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env := bs.env(bs.cfg, testPassword)
	env.wrap = func(b storage.Backend) storage.Backend { return &cancelOnGet{b, cancel} }
	to := t.TempDir()
	// The file is wrong but has the right size, so it is not prefetched.
	first := filepath.Join(to, "f00.bin")
	old := make([]byte, 20<<10)
	if err := os.WriteFile(first, old, 0o600); err != nil {
		t.Fatal(err)
	}
	err := Restore(ctx, env, RestoreOptions{Path: bs.data, To: to, Write: true})
	// The data directory is done, the first file not.
	if err == nil || err.Error() != "interrupted with 1 of 6 paths done; what is written stays" {
		t.Fatalf("restore stopped: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(to, ".restore-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if got, err := os.ReadFile(first); err != nil || !bytes.Equal(old, got) {
		t.Errorf("interrupted restore touched the first file: %v", err)
	}
}

func TestInParallel(t *testing.T) {
	var n atomic.Int64
	if err := inParallel(context.Background(), 100, 8, func(ctx context.Context, i int) error {
		n.Add(int64(i))
		return nil
	}); err != nil || n.Load() != 4950 {
		t.Errorf("sum %d, %v", n.Load(), err)
	}
	// The first error stops the feeding and cancels those running.
	boom := errors.New("boom")
	var started atomic.Int64
	err := inParallel(context.Background(), 1000, 4, func(ctx context.Context, i int) error {
		started.Add(1)
		if i == 0 {
			return boom
		}
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, boom) || started.Load() > 8 {
		t.Errorf("%v after %d started", err, started.Load())
	}
	if err := inParallel(context.Background(), 0, 8, nil); err != nil {
		t.Errorf("nothing to do: %v", err)
	}
}
