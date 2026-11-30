package app

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Both commands that enter the gate while paused and those waiting when
// a second pause is requested must observe the most recent state.
func TestPauseTUI(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		prog := newProgress()
		ctx = prog.enablePause(ctx, true)
		d := &display{active: true, prog: prog, cancel: cancel}
		d.key('p')
		done := make(chan error, 2)
		for range 2 {
			go func() { done <- pausePoint(ctx) }()
		}
		synctest.Wait()
		if len(done) != 0 || !prog.read(time.Now()).paused {
			t.Fatal("workers did not pause")
		}
		d.key('P')
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		d.key('p')
		go func() { done <- pausePoint(ctx) }()
		synctest.Wait()
		d.key('q')
		if err := <-done; err != context.Canceled {
			t.Fatalf("stop while paused: %v", err)
		}
	})
}

func TestBackupStopWhilePaused(t *testing.T) {
	bs := newBackupSite(t)
	bs.writeFiles(4, 1)
	ctx, gate := WithPause(t.Context())
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	paused := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := bs.backupCtx(ctx, BackupOptions{hook: func(kind string) {
			if kind == "file" && gate.signal() == nil {
				gate.Toggle()
				close(paused)
			}
		}})
		done <- err
	}()
	select {
	case <-paused:
	case err := <-done:
		t.Fatalf("backup never reached pause: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "the progress is saved") {
			t.Fatalf("stop paused backup: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("paused backup did not stop")
	}
	bs.mustBackup(BackupOptions{})
	bs.consistent(bs.dump(1))
}
