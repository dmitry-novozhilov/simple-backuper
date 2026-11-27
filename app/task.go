package app

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// The progress of the commands other than backup (spec, section 10.1): a
// task with a title, the phases it goes through, and the stage of its
// main work counted in items and bytes of known totals, with named
// figures and the item at hand. The display draws it as it draws a
// backup: a status line on a terminal, or with --tui a full screen.

// taskView is the state of a task as the display sees it.
type taskView struct {
	title    string // the command and what it works on
	from, to string // what it reads and where the result goes, if anywhere
	started  time.Time

	// The stage: its work done of the totals. A total of 0 is not
	// known; without bytes the items alone measure the work.
	stage             string // what is done: "copying"
	unit              string // what the items are: "paths", "objects"
	items, itemsTotal int64
	bytes, bytesTotal int64
	current           string // the item at hand

	// Each item done is a point of the fit: its bytes and the time since
	// the item before, so that the points add up to the time of the
	// stage, waits included.
	fit      costFit
	lap      time.Time
	lapBytes int64

	figures []figure // named counts, in the order they were first given
}

// figure is a named count of a task: files written, problems found.
type figure struct {
	name  string
	n     int64
	alarm bool // shown red when not 0
}

// startTask makes p the progress of a task: what the display draws.
func (p *progress) startTask(title, from, to string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.task = &taskView{title: title, from: from, to: to, started: time.Now()}
}

func (p *progress) isTask() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.task != nil
}

// taskDo changes the task under the lock; nothing without a task.
func (p *progress) taskDo(f func(t *taskView)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.task != nil {
		f(p.task)
	}
}

// taskStage starts the counted work of a stage: items of the unit and
// bytes in all. The phase is over then.
func (p *progress) taskStage(stage, unit string, items, bytes int64) {
	p.taskDo(func(t *taskView) {
		*t = taskView{title: t.title, from: t.from, to: t.to, started: t.started, figures: t.figures,
			stage: stage, unit: unit, itemsTotal: items, bytesTotal: bytes, lap: time.Now()}
	})
	p.setPhase("")
}

// taskAt names the item at hand.
func (p *progress) taskAt(current string) {
	p.taskDo(func(t *taskView) { t.current = current })
}

// taskBytes counts bytes of the item at hand as done.
func (p *progress) taskBytes(n int64) {
	p.taskDo(func(t *taskView) {
		t.bytes += n
		t.lapBytes += n
	})
}

// taskItem counts the item at hand as done, with its bytes not counted
// yet.
func (p *progress) taskItem(bytes int64) {
	now := time.Now()
	p.taskDo(func(t *taskView) {
		t.bytes += bytes
		t.items++
		t.fit.add(t.lapBytes+bytes, now.Sub(t.lap))
		t.lap, t.lapBytes = now, 0
	})
}

// taskFigure adds n to a named figure, which shows from then on;
// alarm makes it red when not 0.
func (p *progress) taskFigure(name string, n int64, alarm bool) {
	p.taskDo(func(t *taskView) { t.figure(name, n, alarm) })
}

func (t *taskView) figure(name string, n int64, alarm bool) {
	for i := range t.figures {
		if t.figures[i].name == name {
			t.figures[i].n += n
			return
		}
	}
	t.figures = append(t.figures, figure{name, n, alarm})
}

// work is what measures the stage: its bytes when it has any, else its
// items.
func (t *taskView) work() (done, total int64) {
	if t.bytesTotal > 0 || t.bytes > 0 {
		return t.bytes, max(t.bytesTotal, t.bytes)
	}
	return t.items, max(t.itemsTotal, t.items)
}

func (t *taskView) fraction() float64 {
	done, total := t.work()
	if total == 0 {
		return 0
	}
	return float64(done) / float64(total)
}

// eta prices the items and bytes left at the costs of the fit, as the
// ETA of a backup does; false before the first item, or without totals.
func (t *taskView) eta() (time.Duration, bool) {
	if t.itemsTotal == 0 {
		return 0, false
	}
	perItem, perByte, ok := t.fit.costs()
	if !ok {
		return 0, false
	}
	left := perItem*float64(max(t.itemsTotal-t.items, 0)) + perByte*float64(max(t.bytesTotal-t.bytes, 0))
	return time.Duration(left * float64(time.Second)), true
}

// rateText is the rate of the stage: bytes when it counts them, else items.
func (t *taskView) rateText(rate float64) string {
	if t.bytesTotal > 0 || t.bytes > 0 {
		return fmtSize(int64(rate)) + "/s"
	}
	return fmt.Sprintf("%.0f %s/s", rate, t.unit)
}

// counted is what the stage has done of what: "1.2 GB of 3.0 GB · 120 of
// 500 paths".
func (t *taskView) counted() []string {
	var text []string
	if t.bytesTotal > 0 || t.bytes > 0 {
		text = append(text, fmt.Sprintf("%s of %s", fmtSize(t.bytes), fmtSize(max(t.bytesTotal, t.bytes))))
	}
	if t.itemsTotal > 0 {
		text = append(text, fmt.Sprintf("%d of %d %s", t.items, max(t.itemsTotal, t.items), t.unit))
	} else if t.unit != "" {
		text = append(text, fmt.Sprintf("%d %s", t.items, t.unit))
	}
	return text
}

// taskText is the text over the progress bar: the phase, or the counts
// of the stage with the rate and the ETA.
func taskText(s screen, t *taskView) []string {
	text := []string{fmt.Sprintf("%.1f%%", t.fraction()*100)}
	if s.phase != "" || t.unit == "" {
		phase := s.phase
		if phase == "" {
			phase = "starting"
		}
		return append(text, phase+"…")
	}
	if t.stage != "" {
		text = append(text, t.stage)
	}
	if eta, ok := t.eta(); ok {
		text = append(text, "ETA "+fmtDur(eta))
	}
	if s.rate > 0 {
		text = append(text, t.rateText(s.rate))
	}
	return append(text, t.counted()...)
}

// renderTaskStatus is the status line of a task.
func renderTaskStatus(s screen, w int) tline {
	t := s.task
	line := strings.Join(taskText(s, t), " · ")
	if room := w - 2 - utf8.RuneCountInString(line) - 3; room > 10 && t.current != "" && s.phase == "" {
		line += " · " + shorten(t.current, room)
	}
	return progressBar(w, t.fraction(), green).draw(line)
}

// renderTaskTUI is the full screen of a task, w cells wide and h lines
// high.
func renderTaskTUI(s screen, w, h int) []tline {
	t := s.task
	var lines []tline
	add := func(l tline) { lines = append(lines, l) }
	clock := fmtClock(s.now.Sub(t.started))
	title := tline{{bold, "simple-backuper"}}
	title.add(plain, "  %s", t.title)
	add(spread(title, tline{{plain, clock}}, w))
	add(tline{{dim, strings.Repeat("─", w)}})
	bw := max(10, w-labelW)
	for _, row := range []struct{ name, path string }{{"From", t.from}, {"To", t.to}} {
		if row.path != "" {
			add(tline{label(row.name), {plain, shorten(row.path, bw)}})
		}
	}
	add(nil)

	add(append(tline{label("Progress")}, progressBar(bw, t.fraction(), green).draw(strings.Join(taskText(s, t), " · "))...))
	add(nil)
	l := tline{label("Done")}
	if len(t.figures) == 0 {
		l.add(dim, "nothing yet")
	}
	for i, f := range t.figures {
		if i > 0 {
			l.add(plain, " · ")
		}
		st := plain
		if f.alarm && f.n > 0 {
			st = red
		}
		l.add(st, "%d %s", f.n, f.name)
	}
	add(l)
	l = tline{label("Now")}
	if t.current != "" && s.phase == "" {
		l.add(plain, "%s", shorten(t.current, bw))
	}
	add(l)

	footer := tline{{dim, "q: stop"}}
	if s.stopping {
		footer = tline{{yellow, "Stopping… q again to quit at once"}}
	}
	if room := h - len(lines) - 1; room >= 3 {
		add(nil)
		add(tline{{bold, "Recent"}})
		for _, e := range s.events[max(0, len(s.events)-(room-2)):] {
			l = tline{{dim, "  " + e.at.Format("15:04:05") + "  "}}
			st := plain
			if e.kind == evError {
				st = red
			}
			if e.path != "" {
				// The path gives way to the message, from its start.
				room := w - l.width() - utf8.RuneCountInString(e.text) - 2
				l.add(st, "%s", shorten(e.path, max(16, room)))
				l.add(dim, "  %s", e.text)
			} else {
				l.add(st, "%s", e.text)
			}
			add(l)
		}
	}
	for len(lines) < h-1 {
		add(nil)
	}
	if len(lines) > h-1 {
		lines = lines[:max(0, h-1)]
	}
	return append(lines, footer)
}

// cloneTask copies a task for a frame of the display.
func cloneTask(t *taskView) *taskView {
	if t == nil {
		return nil
	}
	c := *t
	c.figures = slices.Clone(t.figures)
	return &c
}
