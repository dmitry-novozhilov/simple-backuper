package app

import (
	"fmt"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

// A sampler belongs to one consumer. Sampling the same model at a different
// cadence (or not at all) doesn't affect the command or other consumers.
type progressSampler struct {
	samples   []sample
	upSamples []upSample
	stageID   uint64
	byBytes   bool
}

func (d *progressSampler) read(p *progress, now time.Time) screen {
	s := p.read(now)
	s.rate = d.rate(s)
	s.upRate, s.upBusy = d.uploadRate(s)
	return s
}

type sample struct {
	at   time.Time
	done int64
}

type upSample struct {
	at   time.Time
	sent int64
	busy float64
}

// screen is one frame's worth of state.
type screen struct {
	eventFilter           int
	canPause, paused      bool
	v                     view
	task                  *taskView // instead of v, for a command other than backup
	upkeep                upkeepView
	phaseBytes            bool
	phaseDone, phaseTotal int64
	phase                 string
	stopping              bool
	events                []event
	scan                  scanView
	now                   time.Time
	rate                  float64 // work bytes per second lately, 0 if unknown
	up                    upScreen
	upRate                float64 // bytes sent per second lately, 0 if unknown
	upBusy                float64 // how full the uploads were lately, 0 to 1
}

// upScreen is the uploads as the display reads them: see uploadGauge.
type upScreen struct {
	known        bool // the walk is about to start or has
	max          int
	budget       int64
	parts, bytes int64
	counts       bool  // the storage counts what it sends
	sent         int64 // what it has sent, if it counts
}

// busy is how full the uploads are: the parts in flight of the most, or
// their bytes of the budget, whichever is nearer to holding the next
// part back.
func (u upScreen) busy() float64 {
	if u.max <= 0 {
		return 0
	}
	b := float64(u.parts) / float64(u.max)
	if u.budget > 0 {
		b = max(b, float64(u.bytes)/float64(u.budget))
	}
	return min(b, 1)
}

// rated is what the rate is of: the bytes of a backup read, or the work
// of a task.
func (s *screen) rated() int64 {
	if s.task != nil {
		done, _ := s.task.work()
		return done
	}
	return s.v.workDone
}

// work returns the bytes done and the total expected so far.
func (s *screen) work() (done, total int64) {
	done = s.v.workDone
	return done, max(s.scan.toRead+s.v.workExtra, done)
}

func (s *screen) fraction() float64 {
	done, total := s.work()
	if total == 0 {
		if s.scan.done {
			return 1
		}
		return 0
	}
	return float64(done) / float64(total)
}

// eta is the time left, or false while it is unknown. It prices what is
// left by what the run has taken so far, not by the speed of late, which
// falls by orders of magnitude in a directory of small files (spec,
// section 9.3): the files and bytes expected to be read at the costs of
// costFit, the other paths at the time the walk spent outside the files
// read, per path; saving the database and waiting for uploads between
// paths go with the latter.
func (s *screen) eta() (time.Duration, bool) {
	v := &s.v
	if !s.scan.done || v.walkStarted.IsZero() {
		return 0, false
	}
	done, total := s.work()
	bytesLeft := float64(total - done)
	filesLeft := float64(max(s.scan.toReadFiles-v.filesDone, 0))
	pathsLeft := float64(max(s.scan.items-v.items, 0))
	perFile, perByte, ok := v.fit.costs()
	if !ok && (filesLeft > 0 || bytesLeft > 0) {
		return 0, false
	}
	walked, others := s.now.Sub(v.walkStarted).Seconds(), float64(v.items)-v.fit.n
	if v.file != "" { // neither read nor another path yet
		walked -= s.now.Sub(v.fileStarted).Seconds()
		others--
	}
	var perPath float64
	if spent := walked - v.fit.sy; others > 0 && spent > 0 {
		perPath = spent / others
	}
	left := perFile*filesLeft + perByte*bytesLeft + perPath*max(pathsLeft-filesLeft, 0)
	return time.Duration(left * float64(time.Second)), true
}

// rate is the work done per second over the last half minute. Work
// counted anew, a task's next stage, starts the samples anew.
func (d *progressSampler) rate(s screen) float64 {
	done := s.rated()
	// Between UI polls a new stage may already have passed the old count.
	// Never price its work with the preceding stage's samples or units.
	if t := s.task; t != nil && (t.stageID != d.stageID || t.usesBytes() != d.byBytes) {
		d.samples = d.samples[:0]
		d.stageID, d.byBytes = t.stageID, t.usesBytes()
	}
	if n := len(d.samples); n > 0 && done < d.samples[n-1].done {
		d.samples = d.samples[:0]
	}
	if n := len(d.samples); n == 0 || s.now.Sub(d.samples[n-1].at) >= time.Second {
		d.samples = append(d.samples, sample{s.now, done})
	}
	for len(d.samples) > 2 && s.now.Sub(d.samples[0].at) > 30*time.Second {
		d.samples = d.samples[1:]
	}
	first := d.samples[0]
	span := s.now.Sub(first.at).Seconds()
	if span < 2 {
		return 0
	}
	return float64(done-first.done) / span
}

// uploadRate is the bytes sent per second and how full the uploads were,
// on average, over the last half minute: full all along, the network or
// the server holds the backup back; mostly empty, reading and compressing
// do.
func (d *progressSampler) uploadRate(s screen) (rate, busy float64) {
	u := s.up
	if !u.known {
		d.upSamples = d.upSamples[:0]
		return 0, 0
	}
	// Samples come with every frame and every line of output; a few a
	// second are enough.
	if n := len(d.upSamples); n == 0 || s.now.Sub(d.upSamples[n-1].at) >= 200*time.Millisecond {
		d.upSamples = append(d.upSamples, upSample{s.now, u.sent, u.busy()})
	}
	for len(d.upSamples) > 2 && s.now.Sub(d.upSamples[0].at) > 30*time.Second {
		d.upSamples = d.upSamples[1:]
	}
	for _, x := range d.upSamples {
		busy += x.busy
	}
	busy /= float64(len(d.upSamples))
	first := d.upSamples[0]
	if span := s.now.Sub(first.at).Seconds(); u.counts && span >= 2 && u.sent >= first.sent {
		rate = float64(u.sent-first.sent) / span
	}
	return rate, busy
}

// Filtering affects only this terminal frame, not the shared event history.
var tuiEventFilters = [...]eventKind{-1, evStored, evVersion, evError, evInfo, evSkipped, evUpkeep, evDeleted, evUnchanged}

func (s *screen) filterRecent(index int) {
	s.eventFilter = index
	if index == 0 {
		return
	}
	kind := tuiEventFilters[index]
	selected := s.events[:0]
	for _, e := range s.events {
		if e.kind == kind {
			selected = append(selected, e)
		}
	}
	s.events = selected
}
func (s screen) recentTitle() string {
	kind := "all"
	if s.eventFilter != 0 {
		kind = eventNames[tuiEventFilters[s.eventFilter]]
	}
	return fmt.Sprintf(i18n.T("Recent · %s  [f: filter]"), i18n.T(kind))
}
