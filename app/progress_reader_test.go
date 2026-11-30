package app

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProgressSnapshotBackup(t *testing.T) {
	s := sampleScreen()
	p := s.snapshot()
	b := p.Backup
	if p.Stage != "walking" || p.To != s.v.storage || p.Current != s.v.file ||
		!p.FractionKnown || p.Fraction != .5 || !p.ETAKnown || p.ETA.Round(time.Second) != 152*time.Second ||
		p.Rate != s.rate || p.RateUnit != "bytes" || p.Items != 1200 || p.ItemsTotal != 2400 || p.Bytes != 500<<20 || p.BytesTotal != 1000<<20 {
		t.Fatalf("walk: %+v", p)
	}
	if b == nil || !b.ScanDone || b.ScannedBytes != 5e9 || b.PlainOld != 200<<20 || b.PlainNew != 300<<20 || b.StoredNew != 100<<20 ||
		b.Checkpoints != 1 || b.SpaceLimit != 100e9 || b.DeletedVersions != 2 || b.CheckpointSize != 4e6 || b.NextCheckpoint != s.v.nextCheckpoint ||
		len(b.FileMap) != mapCells || b.FileMap[0].Uploaded != 1 || b.FileMap[mapCells-1] != (FileCell{}) ||
		len(b.Extensions) != 2 || b.Extensions[0] != (ExtensionProgress{"txt", 3, 200 << 20, 40 << 20, 0}) {
		t.Fatalf("backup details: %+v", b)
	}
	if u := b.Uploads; u.Rate != s.upRate || u.Busy != s.upBusy || u.Waiting != 3 || u.Earlier != 2 {
		t.Errorf("upload details: %+v", u)
	}
	if !slices.Contains(p.Counters, ProgressCounter{"failed", 2, true}) || len(p.Events) != 4 ||
		p.Events[0] != (ProgressEvent{s.now, "stored", s.events[0].path, s.events[0].text}) || p.Events[1].Kind != "error" {
		t.Errorf("counters/events: %+v / %+v", p.Counters, p.Events)
	}
	s.scan.done = false
	if p := s.snapshot(); p.FractionKnown || p.ETAKnown || p.Backup.ScanDone {
		t.Error("provisional scan reported as a known total or ETA")
	}
	s.scan.done = true
	s.phase = "saving the database"
	if p := s.snapshot(); p.Phase != s.phase || p.Current != "" || p.FractionKnown || p.ETAKnown || p.Rate != 0 {
		t.Errorf("walk ETA or path leaked into save: %+v", p)
	}
	s.upkeep = upkeepView{s.now.Add(time.Minute), 3, 4, 2, 8, "parts"}
	p = s.snapshot()
	if u := p.Backup.Upkeep; u == nil || u.Deadline != s.upkeep.deadline || u.Stage != 3 || u.Stages != 4 ||
		p.Unit != "parts" || p.Items != 2 || p.ItemsTotal != 8 || !p.FractionKnown || p.Fraction != .25 || p.ETAKnown || p.Bytes != 0 {
		t.Errorf("upkeep: %+v / %+v", p, u)
	}
}

func TestProgressSnapshotTask(t *testing.T) {
	s := sampleTask()
	p := s.snapshot()
	if p.Backup != nil || p.Title != s.task.title || p.From != s.task.from || p.To != s.task.to || p.Current != s.task.current ||
		p.Stage != "restoring" || p.Unit != "paths" || p.Fraction != .25 || !p.FractionKnown || p.Rate != 2e6 || p.RateUnit != "bytes" ||
		!p.ETAKnown || p.ETA.Round(time.Second) != 110*time.Second || p.At != s.now || p.Started != s.task.started ||
		!slices.Contains(p.Counters, ProgressCounter{"incomplete", 2, true}) {
		t.Errorf("task: %+v", p)
	}
	s.task.bytes, s.task.bytesTotal = 0, 0
	if p := s.snapshot(); p.RateUnit != "paths" || p.Fraction != .4 {
		t.Errorf("item-only progress: %+v", p)
	}
	s.phase, s.stopping = "saving", true
	if p := s.snapshot(); !p.Stopping || p.Phase != s.phase || p.ETAKnown || p.Current != "" || p.FractionKnown {
		t.Errorf("task leaving the counted stage: %+v", p)
	}
}

func TestProgressSampleStageRates(t *testing.T) {
	p := newProgress()
	p.startTask("check", "", "")
	p.taskStage("reading", "objects", 2, 30)
	var sampler progressSampler
	start := time.Now()
	sample := func(after time.Duration) ProgressSnapshot {
		s := sampler.read(p, start.Add(after))
		return s.snapshot()
	}
	sample(0)
	p.taskItem(10)
	if s := sample(2 * time.Second); s.Rate != 5 || s.RateUnit != "bytes" {
		t.Errorf("first stage rate: %v %s/s", s.Rate, s.RateUnit)
	}
	// The UI did not see the new stage start. Its count is larger already;
	// these paths and the preceding stage's bytes are not comparable.
	p.taskStage("checking disk", "paths", 50, 0)
	for range 20 {
		p.taskItem(0)
	}
	if s := sample(3 * time.Second); s.Rate != 0 || s.RateUnit != "paths" {
		t.Errorf("first sample of a different stage: %v %s/s", s.Rate, s.RateUnit)
	}
	for range 6 {
		p.taskItem(0)
	}
	if s := sample(6 * time.Second); s.Rate != 2 || s.RateUnit != "paths" {
		t.Errorf("second stage rate: %v %s/s", s.Rate, s.RateUnit)
	}
}

// Poll while workers update the model and the command stops. Mutating data
// from one poll must not affect a concurrent poll or the frozen final frame.
func TestProgressReaderPolling(t *testing.T) {
	var r ProgressReader
	if _, ok := r.Snapshot(); ok {
		t.Fatal("unattached reader reported progress")
	}
	var out, errs bytes.Buffer
	env := &Env{Progress: &r, Stdout: &out, Stderr: &errs}
	model := newProgress()
	model.startTask("copy", "/src", "/dst")
	const n = maxEvents + 10
	model.taskStage("copying", "paths", n, n*10)
	model.taskFigure("copied", 0, false)
	d, err := startDisplay(env, false, model, func() {})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for range 80 {
				p, ok := r.Snapshot()
				if !ok || len(p.Counters) != 1 {
					t.Error("reader lost the task")
					return
				}
				p.Counters[0].Value = -1
				if len(p.Events) > 0 {
					p.Events[0].Text = "modified"
				}
			}
		})
	}
	for i := range n {
		path := strconv.Itoa(i)
		model.taskAt(path)
		model.taskItem(10)
		model.taskFigure("copied", 1, false)
		model.event(evInfo, path, "copied")
	}
	d.env.errorf("diagnostic: %d\n", n)
	d.stop()
	wg.Wait()
	p, ok := r.Snapshot()
	if !ok || p.Items != n || p.Bytes != n*10 || p.Fraction != 1 || p.Counters[0].Value != n ||
		len(p.Events) == 0 || len(p.Events) > maxEvents || p.Events[0].Text != "copied" {
		t.Fatalf("final frame: %+v", p)
	}
	last := p.Events[len(p.Events)-1]
	if last.Kind != "error" || last.Text+"\n" != errs.String() || out.Len() != 0 {
		t.Errorf("event or output changed: %+v, stdout %q stderr %q", last, out.String(), errs.String())
	}
	p.Events[0].Path = "not from the model"
	again, _ := r.Snapshot()
	if p.At != again.At || again.Events[0].Path == p.Events[0].Path {
		t.Error("final frame not stable and independently owned")
	}
}

func TestProgressReaderTasks(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("one.txt", []byte("one"))
	bs.mustBackup(BackupOptions{})
	run := func(cmd func(context.Context, *Env) error, pw ...string) ProgressSnapshot {
		t.Helper()
		var r ProgressReader
		_, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error {
			env.Progress = &r
			return cmd(ctx, env)
		}, pw...)
		if err != nil {
			t.Fatal(err)
		}
		p, ok := r.Snapshot()
		if !ok || p.Backup != nil || p.Started.IsZero() {
			t.Fatalf("missing task: %+v", p)
		}
		return p
	}
	to := filepath.Join(t.TempDir(), "out")
	p := run(func(ctx context.Context, env *Env) error {
		return Restore(ctx, env, RestoreOptions{Path: bs.data, To: to})
	}, testPassword)
	if p.Stage != "comparing" || p.Items != 2 || p.Bytes != 3 || p.From != bs.data || p.To != to ||
		!slices.Contains(p.Counters, ProgressCounter{"to write", 1, false}) ||
		!slices.ContainsFunc(p.Events, func(e ProgressEvent) bool { return e.Kind == "info" && e.Path == "one.txt" }) ||
		!strings.Contains(bs.out.String(), "Would restore") {
		t.Errorf("restore without a terminal: %+v", p)
	}
	p = run(func(ctx context.Context, env *Env) error { return Check(ctx, env, CheckOptions{Deep: true}) })
	if p.Stage != "reading" || p.Items != 1 || p.Fraction != 1 || !slices.Contains(p.Counters, ProgressCounter{"problems", 0, true}) {
		t.Errorf("check: %+v", p)
	}
	to = filepath.Join(t.TempDir(), "replica")
	p = run(func(ctx context.Context, env *Env) error { return Replicate(ctx, env, ReplicateOptions{To: to}) })
	if p.Title != "replicate" || p.To != to || !slices.Contains(p.Counters, ProgressCounter{"copied", 1, false}) {
		t.Errorf("replicate: %+v", p)
	}
	p = run(func(ctx context.Context, env *Env) error { return Stats(ctx, env, StatsOptions{}) })
	if p.Stage != "reading the names" || p.Items != 1 || p.ItemsTotal != 1 {
		t.Errorf("compression stats: %+v", p)
	}
	p = run(func(ctx context.Context, env *Env) error { return Rekey(ctx, env, RekeyOptions{}) }, testPassword, "next", "next")
	if p.Title != "rekey" || p.Phase == "" || p.ETAKnown {
		t.Errorf("phase-only rekey: %+v", p)
	}
}

func TestCountedBackupPhase(t *testing.T) {
	p := newProgress()
	p.countedPhase("updating priorities from the config: 5000 of 20000 paths", 5000, 20000)
	frame := p.read(time.Now())
	s := frame.snapshot()
	if !s.FractionKnown || s.Fraction != .25 || s.Items != 5000 || s.ItemsTotal != 20000 || s.ETAKnown {
		t.Fatalf("priority phase: %+v", s)
	}
	p.setPhase("writing changes")
	frame = p.read(time.Now())
	if frame.snapshot().FractionKnown {
		t.Error("priority progress leaked into next phase")
	}
}
