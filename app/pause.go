package app

import (
	"context"
	"sync"
)

// PauseController is a per-command cooperative gate. In-flight I/O is
// allowed to finish. Cancellation always unblocks workers at the gate.
type PauseController struct {
	mu     sync.Mutex
	resume chan struct{}
}

type pauseKey struct{}

// WithPause returns a command context and the gate its caller controls.
func WithPause(ctx context.Context) (context.Context, *PauseController) {
	p := new(PauseController)
	return context.WithValue(ctx, pauseKey{}, p), p
}

// Toggle requests a pause or resumes all waiters; true means pause requested.
func (p *PauseController) Toggle() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.resume == nil {
		p.resume = make(chan struct{})
		return true
	}
	close(p.resume)
	p.resume = nil
	return false
}

func (p *PauseController) signal() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resume
}

func pausePoint(ctx context.Context) error {
	if p, _ := ctx.Value(pauseKey{}).(*PauseController); p != nil {
		for {
			wait := p.signal()
			if wait == nil {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-wait:
			}
		}
	}
	return ctx.Err()
}

// Enable the key only on screens whose work has pause points. A GUI
// supplies its own gate before starting the command.
func (p *progress) enablePause(ctx context.Context, tui bool) context.Context {
	gate, _ := ctx.Value(pauseKey{}).(*PauseController)
	if tui && gate == nil {
		ctx, gate = WithPause(ctx)
	}
	p.mu.Lock()
	p.pause = gate
	p.mu.Unlock()
	return ctx
}
