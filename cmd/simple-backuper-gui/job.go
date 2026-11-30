//go:build gui && cgo

package main

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

// job is the boundary between a command goroutine and the Qt thread. Only
// the latter touches widgets; in particular it never waits on storage I/O.
type job struct {
	name     string
	ctx      context.Context
	cancel   context.CancelFunc
	progress app.ProgressReader
	output   pendingOutput
	ask      chan passwordRequest
	done     chan struct{}

	// Written by the command; safe to read after done is closed.
	err        error
	statistics *app.PreparedStatistics
	tables     []reportTable
	listing    *app.DirectoryListing
}

type reportTable struct {
	title string
	rows  [][]string
}

func startJob(parent context.Context, path string, r request) *job {
	ctx, cancel := context.WithCancel(parent)
	j := &job{name: r.name, ctx: ctx, cancel: cancel, ask: make(chan passwordRequest), done: make(chan struct{})}
	env := &app.Env{
		ConfigPath: path, Stdout: &j.output, Stderr: &j.output,
		Password: j.password, Progress: &j.progress,
		ReportTable: func(title string, rows [][]string) { j.tables = append(j.tables, reportTable{title, rows}) },
	}
	go func() {
		defer close(j.done)
		defer cancel()
		if dir := r.directory; dir != nil {
			j.listing, j.err = app.Browse(ctx, env, dir.path, dir.backup)
		} else if r.name == "stats" {
			j.statistics, j.err = app.LoadStatistics(ctx, env)
		} else {
			j.err = r.run(ctx, env)
		}
	}()
	return j
}

type passwordRequest struct {
	label string
	reply chan []byte
}

// The command asks at the same point as in the CLI, after its preflight
// checks. Cancel works both before the dialog opens and while it is open.
func (j *job) password(label string) ([]byte, error) {
	p := passwordRequest{label: label, reply: make(chan []byte)}
	select {
	case j.ask <- p:
	case <-j.ctx.Done():
		return nil, j.ctx.Err()
	}
	select {
	case password := <-p.reply:
		return password, nil
	case <-j.ctx.Done():
		return nil, j.ctx.Err()
	}
}

// Bound both the pending output here and the number of blocks in the Qt
// document. A very verbose backup must not allocate a widget per file, nor
// hold up a checkpoint while the user is in a dialog.
const outputLimit = 256 << 10

type pendingOutput struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	dropped int
}

func (o *pendingOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := len(p)
	if n >= outputLimit {
		o.dropped += o.buf.Len() + n - outputLimit
		o.buf.Reset()
		p = p[n-outputLimit:]
	} else if excess := o.buf.Len() + n - outputLimit; excess > 0 {
		o.buf.Next(excess)
		o.dropped += excess
	}
	o.buf.Write(p)
	return n, nil
}

func (o *pendingOutput) drain() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	text := o.buf.String()
	o.buf.Reset()
	if o.dropped != 0 {
		text = fmt.Sprintf(i18n.T("\n[… %d earlier bytes omitted …]\n"), o.dropped) + text
		o.dropped = 0
	}
	return text
}
