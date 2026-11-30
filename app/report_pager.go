package app

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

// review lets the user inspect a completed report before leaving the
// alternate screen. With no input terminal there is no key to wait for:
// just print the report after stopping the display, as in plain mode.
func (d *display) review(ctx context.Context, report string) error {
	if d.mode != fullScreen || d.inputDone == nil || ctx.Err() != nil {
		return ctx.Err()
	}
	p := newReportPager(report)
	d.mu.Lock()
	d.report = p
	d.drawLocked()
	d.mu.Unlock()
	select {
	case <-p.dismissed:
		return nil
	case <-d.inputDone:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

type reportPager struct {
	lines     []string
	width     int
	top, left int
	dismissed chan struct{}
}

func newReportPager(report string) *reportPager {
	p := &reportPager{lines: strings.Split(strings.TrimSuffix(report, "\n"), "\n"), dismissed: make(chan struct{}, 1)}
	for _, line := range p.lines {
		p.width = max(p.width, utf8.RuneCountInString(line))
	}
	return p
}

func (p *reportPager) key(c byte, w, h int) {
	page := max(1, h-1) // one line for the keys
	switch c {
	case 'j':
		p.top++
	case 'k':
		p.top--
	case ' ':
		p.top += page
	case 'b':
		p.top -= page
	case 'l':
		p.left += max(1, w/2)
	case 'h':
		p.left -= max(1, w/2)
	case 'q', 'Q', 3:
		select {
		case p.dismissed <- struct{}{}:
		default:
		}
	}
	p.clamp(w, h)
}

func (p *reportPager) clamp(w, h int) {
	p.top = min(max(0, p.top), max(0, len(p.lines)-max(1, h-1)))
	p.left = min(max(0, p.left), max(0, p.width-w))
}

func (p *reportPager) draw(w, h int) []tline {
	p.clamp(w, h) // the terminal may have been resized
	lines := make([]tline, h)
	for i := 0; i < h-1 && p.top+i < len(p.lines); i++ {
		rs := []rune(p.lines[p.top+i])
		lines[i] = tline{{plain, string(rs[min(p.left, len(rs)):min(p.left+w, len(rs))])}}
	}
	lines[h-1] = tline{{dim, fmt.Sprintf(i18n.T("q: close · j/k: scroll · space/b: page · h/l: pan · line %d/%d"), p.top+1, len(p.lines))}}
	return lines
}
