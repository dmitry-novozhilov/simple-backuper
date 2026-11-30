package app

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/config"
)

// The progress of a backup: what the display shows. The backup goroutine
// keeps its counters in a view of its own and publishes a copy now and
// then; the display reads the copy. A concurrent scan of the roots gives
// the totals.

const (
	mapCells     = 256 // resolution of the map of the file being read
	maxEvents    = 200 // recent events kept for the display
	publishEvery = 100 * time.Millisecond
)

// view is the state of a backup as the display sees it.
type view struct {
	n        int64
	name     string
	storage  string
	resumed  bool
	started  time.Time
	stats    stats
	items    int64  // paths walked
	path     string // the path walked last
	workDone int64  // bytes read, or found unchanged among those expected to be read
	// workExtra corrects the scan's estimate of bytes to read: files read
	// that it did not expect, and the difference between what it saw and
	// what was read.
	workExtra int64
	filesDone int64 // files expected to be read that were read or found unchanged

	// What the ETA is estimated from: when the walk started, when the
	// file being read did, and the files read before it.
	walkStarted, fileStarted time.Time
	fit                      costFit

	file       string // the regular file being read, "" between files
	fileSize   int64
	fileRead   int64
	fileMap    [mapCells]cell
	exts       map[string]extStat // compression of new data by extension
	plainNew   int64              // plaintext of new frames
	storedNew  int64              // what they take in the storage
	plainAsIs  int64              // of plainNew, stored as is without trying to compress
	storedAsIs int64              // what that takes in the storage
	plainOld   int64              // plaintext of frames found in the storage

	spaceUsed, spaceLimit int64
	deletedVersions       int
	deletedBytes          int64
	checkpoints           int
	lastCheckpoint        time.Time
	nextCheckpoint        time.Time
	checkpointSize        int64
	upWaiting             int // versions waiting for their parts to land
	upEarlier             int // parts going up of files before the one on the map
}

// mapState is where a byte of the file being read is on its way. A new
// byte goes through the first four in turn, with its part.
type mapState int

const (
	mapPacking   mapState = iota // new, in the part being compressed in memory
	mapQueued                    // new, its part waiting for room to go up
	mapUploading                 // new, its part going up
	mapUploaded                  // new, its part in the storage
	mapOld                       // found in the storage
	mapFailed                    // new, its part failed to go up
	mapStates
)

// cell is a stretch of the file being read: its bytes in each state.
type cell [mapStates]int64

// mapSpan is where a part in flight is on the map of the file it came
// from; the file is told by its number, so a part that lands after the
// next file started changes nothing.
type mapSpan struct {
	file   int64
	lo, hi int64
}

type extStat struct {
	files         int
	plain, stored int64
	asIs          int64 // of plain, stored as is without trying to compress
}

type eventKind int

const (
	evInfo eventKind = iota
	evError
	evStored  // a file read and stored
	evVersion // a new version from the old parts or without content
	evSkipped
	evUpkeep    // what the upkeep did, and what was deleted for it
	evDeleted   // versions and objects deleted
	evUnchanged // not shown
)

type event struct {
	at   time.Time
	kind eventKind
	path string // "" for a message that is not about a path
	text string
}

// scanView is what the scan has counted.
type scanView struct {
	items, bytes, toRead int64
	toReadFiles          int64
	done                 bool
}

// progress is shared by the backup goroutine, the scan and the display.
type progress struct {
	pause                 *PauseController
	mu                    sync.Mutex
	v                     view
	phaseBytes            bool
	phaseDone, phaseTotal int64
	phase                 string       // what happens outside the walk, "" during it
	onPhase               func(string) // tests: hears every phase
	stopping              bool
	events                []event
	uploads               *uploadGauge // nil until the walk is about to start
	task                  *taskView    // a command other than backup, nil for a backup
	upkeep                upkeepView

	scanItems, scanBytes, scanToRead atomic.Int64
	scanToReadFiles                  atomic.Int64
	scanDone                         atomic.Bool
}

// upkeepView counts the current stage, not the whole maintenance backlog:
// later stages can depend on the changes the current one makes.
type upkeepView struct {
	deadline      time.Time
	stage, stages int
	done, total   int
	unit          string
}

func (u upkeepView) fraction() float64 {
	if u.unit == "" || u.total <= 0 {
		return 0
	}
	return min(1, float64(u.done)/float64(u.total))
}

func newProgress() *progress { return &progress{} }

func (p *progress) set(v view) {
	p.mu.Lock()
	p.v = v
	p.mu.Unlock()
}

func (p *progress) setPhase(phase string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.setPhaseLocked(phase)
}

func (p *progress) setPhaseLocked(phase string) {
	p.phaseBytes = false
	p.phaseDone, p.phaseTotal = 0, 0
	p.phase = phase
	if p.onPhase != nil {
		p.onPhase(phase)
	}
}

func (p *progress) countedPhase(phase string, done, total int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.setPhaseLocked(phase)
	p.phaseDone, p.phaseTotal = int64(done), int64(total)
}

func (p *progress) upkeepStage(deadline time.Time, stage, stages int, phase string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.upkeep = upkeepView{deadline: deadline, stage: stage, stages: stages}
	p.setPhaseLocked("upkeep: " + phase)
}

func (p *progress) upkeepPlan(total int, unit string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.upkeep.total, p.upkeep.unit = total, unit
}

func (p *progress) upkeepAdvance(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.upkeep.done += n
}

func (p *progress) endUpkeep() {
	p.mu.Lock()
	p.upkeep = upkeepView{}
	p.mu.Unlock()
}

// getPhase is the phase shown now, for what puts it back afterwards.
func (p *progress) getPhase() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.phase
}

func (p *progress) setUploads(g *uploadGauge) {
	p.mu.Lock()
	p.uploads = g
	p.mu.Unlock()
}

func (p *progress) setStopping() {
	p.mu.Lock()
	p.stopping = true
	p.mu.Unlock()
}

func (p *progress) event(kind eventKind, path, text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.events) == maxEvents {
		p.events = slices.Delete(p.events, 0, maxEvents/4)
	}
	p.events = append(p.events, event{time.Now(), kind, path, text})
}

// read returns a copy of everything for one frame of the display.
func (p *progress) read(now time.Time) screen {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := screen{v: p.v, task: cloneTask(p.task), upkeep: p.upkeep, phase: p.phase, phaseBytes: p.phaseBytes, phaseDone: p.phaseDone, phaseTotal: p.phaseTotal, stopping: p.stopping, events: slices.Clone(p.events), now: now}
	if p.pause != nil {
		s.canPause, s.paused = true, p.pause.signal() != nil
	}
	s.v.exts = maps.Clone(p.v.exts)
	s.scan = scanView{p.scanItems.Load(), p.scanBytes.Load(), p.scanToRead.Load(), p.scanToReadFiles.Load(), p.scanDone.Load()}
	if g := p.uploads; g != nil {
		s.up = upScreen{known: true, max: g.max, budget: g.budget, parts: g.parts.Load(), bytes: g.bytes.Load(), counts: g.sent != nil}
		if g.sent != nil {
			s.up.sent = g.sent()
		}
	}
	return s
}

// publish hands the backup's counters to the display, at most every
// publishEvery unless forced.
func (b *backup) publish(force bool) {
	now := time.Now()
	if !force && now.Sub(b.published) < publishEvery {
		return
	}
	b.published = now
	v := b.live
	v.stats = b.stats
	if b.space != nil {
		v.spaceUsed, v.spaceLimit = b.space.used, b.space.limit
		v.deletedVersions, v.deletedBytes = b.space.versions, b.space.bytes
	}
	if b.up != nil {
		b.up.show(&v)
	}
	v.exts = maps.Clone(b.live.exts)
	b.prog.set(v)
}

// Work accounting. The total is the scan's bytes expected to be read plus
// workExtra; a file expected to be read counts as done when read, or at
// once when it turns out unchanged.

// expectRead tells whether a regular file is likely to be read: its ctime
// is not older than cutoff, the start of the previous finished backup.
// Writing, renaming, copying with preserved mtime and extracting an
// archive all set ctime. Without a previous backup everything is read.
func expectRead(info os.FileInfo, cutoff time.Time) bool {
	if cutoff.IsZero() {
		return true
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	return !time.Unix(st.Ctim.Unix()).Before(cutoff)
}

// workSkipped counts a regular file that needed no reading.
func (b *backup) workSkipped(expected bool, size int64) {
	if expected {
		b.live.workDone += size
		b.live.filesDone++
	}
}

// workRead settles a regular file that was read, read bytes of it; the
// bytes themselves were counted as done frame by frame.
func (b *backup) workRead(expected bool, read, size int64) {
	if expected {
		b.live.workExtra += read - size
		b.live.filesDone++
	} else {
		b.live.workExtra += read
	}
}

// costFit sums up the files read so far for the ETA: the bytes x read of
// each and the seconds y the walk spent on it, from opening it to handing
// its last part to the uploads, waits for room included.
type costFit struct{ n, sx, sy, sxx, sxy float64 }

func (f *costFit) add(size int64, d time.Duration) {
	x, y := float64(size), d.Seconds()
	f.n++
	f.sx += x
	f.sy += y
	f.sxx += x * x
	f.sxy += x * y
}

// costs fits y = perFile + perByte·x by least squares, neither below 0.
// A file costs a request at least, whatever its size, so a run of small
// files is slow in bytes per second though not in files per second; the
// two costs together price what is left of either kind. Until the sizes
// differ, all the time goes to the bytes. ok is false before any file.
func (f costFit) costs() (perFile, perByte float64, ok bool) {
	if f.n == 0 {
		return 0, 0, false
	}
	if den := f.n*f.sxx - f.sx*f.sx; den > 1e-9*f.n*f.sxx {
		perByte = (f.n*f.sxy - f.sx*f.sy) / den
		perFile = (f.sy - perByte*f.sx) / f.n
		switch {
		case perByte < 0:
			return f.sy / f.n, 0, true
		case perFile < 0:
			return 0, f.sxy / f.sxx, true
		}
		return perFile, perByte, true
	}
	if f.sx > 0 {
		return 0, f.sy / f.sx, true
	}
	return f.sy / f.n, 0, true
}

// readStart, readFrame and readEnd follow the file being read; the map
// follows its new parts on their way up too.
func (b *backup) readStart(path string, size int64) {
	b.live.file, b.live.fileSize, b.live.fileRead = path, size, 0
	b.live.fileMap = [mapCells]cell{}
	b.live.fileStarted = time.Now()
	b.fileSeq++
	b.packing = false
	b.publish(true)
}

func (b *backup) readFrame(n int, isNew bool) {
	off, end := b.live.fileRead, b.live.fileRead+int64(n)
	st := mapOld
	if isNew {
		st = mapPacking
		if !b.packing {
			b.packing, b.packFrom = true, off
		}
	}
	b.mapEach(off, end, func(c *cell, k int64) { c[st] += k })
	b.live.fileRead = end
	b.live.workDone += int64(n)
	if !isNew {
		b.live.plainOld += int64(n)
	}
	b.publish(false)
}

func (b *backup) readEnd() {
	b.live.fit.add(b.live.fileRead, time.Since(b.live.fileStarted))
	b.live.file = ""
	b.publish(true)
}

// partQueued marks the part just packed as waiting for room to go up: the
// frames read since the first new one, which are all of it, since a
// matched frame flushes the part before it is read.
func (b *backup) partQueued() {
	b.mapEach(b.packFrom, b.live.fileRead, func(c *cell, k int64) { c[mapPacking] -= k; c[mapQueued] += k })
}

// partSent marks the part as going up and remembers where it is.
func (b *backup) partSent(id [32]byte) {
	lo, hi := b.packFrom, b.live.fileRead
	b.mapEach(lo, hi, func(c *cell, k int64) { c[mapQueued] -= k; c[mapUploading] += k })
	if b.inMap == nil {
		b.inMap = map[[32]byte]mapSpan{}
	}
	b.inMap[id] = mapSpan{b.fileSeq, lo, hi}
	b.packing = false
}

// partLanded marks a part as in the storage, or as failed.
func (b *backup) partLanded(id [32]byte, ok bool) {
	sp, found := b.inMap[id]
	if !found {
		return
	}
	delete(b.inMap, id)
	if sp.file != b.fileSeq {
		return
	}
	to := mapUploaded
	if !ok {
		to = mapFailed
	}
	b.mapEach(sp.lo, sp.hi, func(c *cell, k int64) { c[mapUploading] -= k; c[to] += k })
	b.publish(false)
}

// mapEach calls f with each cell of the map that bytes lo..hi of the file
// fall in and how many of them do. The last cell takes what is past the
// size, for a file that grew since its stat.
func (b *backup) mapEach(lo, hi int64, f func(c *cell, n int64)) {
	size := max(b.live.fileSize, 1)
	for i := min(lo*mapCells/size, mapCells-1); i < mapCells; i++ {
		clo, chi := i*size/mapCells, (i+1)*size/mapCells
		if i == mapCells-1 {
			chi = max(chi, hi)
		}
		if clo >= hi {
			break
		}
		if n := min(chi, hi) - max(clo, lo); n > 0 {
			f(&b.live.fileMap[i], n)
		}
	}
}

// newData counts a new frame of a file with extension ext; asIs says it
// was stored without trying to compress it.
func (b *backup) newData(ext string, plain, stored int64, asIs bool) {
	if b.live.exts == nil {
		b.live.exts = map[string]extStat{}
	}
	e := b.live.exts[ext]
	e.plain += plain
	e.stored += stored
	if asIs {
		e.asIs += plain
		b.live.plainAsIs += plain
		b.live.storedAsIs += stored
	}
	b.live.exts[ext] = e
	b.live.plainNew += plain
	b.live.storedNew += stored
}

// newFile counts a file read for the compression table.
func (b *backup) newFile(ext string) {
	if b.live.exts == nil {
		b.live.exts = map[string]extStat{}
	}
	e := b.live.exts[ext]
	e.files++
	b.live.exts[ext] = e
}

// scan walks the roots as the backup does, but only looks: it counts the
// paths and the bytes the backup is expected to read, which gives the
// progress its totals. It visits in the same order, skips what the backup
// skips and counts the same paths.
func scan(ctx context.Context, cfg *config.Config, roots []string, cutoff time.Time, p *progress) {
	visited := map[string]bool{}
	var walk func(path string)
	walk = func(path string) {
		if pausePoint(ctx) != nil || cfg.Priority(path) == 0 {
			return
		}
		info, err := os.Lstat(path)
		if err != nil {
			p.scanItems.Add(1)
			return
		}
		if info.IsDir() {
			if visited[path] {
				return
			}
			visited[path] = true
		}
		if path != "/" {
			p.scanItems.Add(1)
		}
		if info.Mode().IsRegular() {
			p.scanBytes.Add(info.Size())
			if expectRead(info, cutoff) {
				p.scanToRead.Add(info.Size())
				p.scanToReadFiles.Add(1)
			}
		}
		if !info.IsDir() {
			return
		}
		entries, _ := os.ReadDir(path)
		for _, e := range entries {
			walk(filepath.Join(path, e.Name()))
		}
	}
	for _, root := range roots {
		if info, err := os.Lstat(root); err == nil && !info.IsDir() && visited[filepath.Dir(root)] {
			continue
		}
		walk(root)
	}
	p.scanDone.Store(ctx.Err() == nil)
}

func (p *progress) uploadPhase(text string, done, total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.setPhaseLocked(text)
	p.phaseBytes, p.phaseDone, p.phaseTotal = true, done, total
}
