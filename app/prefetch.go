package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/compression"
)

// Reading ahead and compressing on every processor (spec, section 9.5).
// The walk tells which files it is about to read, a run of them at a
// time. One goroutine reads them in that order and cuts them into frames,
// and the frames the index does not have are compressed by a goroutine
// per processor. The walk takes the frames of a file in order, compressed
// by then or soon: what stays on its goroutine is what it did before, the
// index, the parts, the splits, the space and the database. A guess the
// walk does not follow costs a read, never a result: a file it reads
// without having announced it is read on its own goroutine, and one it
// announced and passed is dropped.

// prefetchBytes bounds the plaintext read ahead and not yet taken by the
// walk: the reading waits while more is held.
var prefetchBytes int64 = 64 << 20

// Hooks for tests: compressHook runs on a compressing goroutine before
// each frame, readAheadHook on the reading one before each file.
var (
	compressHook  func()
	readAheadHook func(path string)
)

type prefetch struct {
	b    *backup
	ctx  context.Context
	stop context.CancelFunc
	jobs chan job
	read sync.WaitGroup // the reading goroutine
	pool sync.WaitGroup // the compressing ones
	once sync.Once

	mu     sync.Mutex
	cond   *sync.Cond
	queue  []*pfile // announced and not yet taken or passed by the walk
	toRead []*pfile // announced and not yet read, in the walk's order
	held   int64    // plaintext of the frames read and not yet released
	closed bool
}

// pfile is a file read ahead. Its fields are guarded by prefetch.mu.
type pfile struct {
	path, ext string
	frames    []*pframe // read and not yet taken by the walk
	done      bool      // read to the end, or failed with err
	err       error
	dropped   bool // the walk will not take it
}

// pframe is a frame of a file and what is known of it.
type pframe struct {
	plain  []byte
	mac    [16]byte
	sig    string // of the file, see compression.Signature
	chosen bool   // the reading chose what to do with it: the index did not have it
	choice compression.Choice
	z      []byte        // plain compressed, nil when not or when it did not shrink; valid once ready is closed
	ready  chan struct{} // nil when it is not compressed ahead
}

type job struct {
	f        *pframe
	ext, sig string
}

func newPrefetch(ctx context.Context, b *backup, workers int) *prefetch {
	p := &prefetch{b: b, jobs: make(chan job, workers)}
	p.ctx, p.stop = context.WithCancel(ctx)
	p.cond = sync.NewCond(&p.mu)
	context.AfterFunc(p.ctx, func() { // wakes whoever waits, to see it
		p.mu.Lock()
		p.cond.Broadcast()
		p.mu.Unlock()
	})
	p.read.Add(1)
	go p.reader()
	for range workers {
		p.pool.Add(1)
		go p.compressor()
	}
	return p
}

// close stops the reading and waits for every goroutine. The walk takes
// nothing after it.
func (p *prefetch) close() {
	p.once.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.cond.Broadcast()
		p.mu.Unlock()
		p.stop()
		p.read.Wait()
		close(p.jobs)
		p.pool.Wait()
	})
}

// announce tells the files the walk is about to read, in its order.
func (p *prefetch) announce(paths []string) {
	if len(paths) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, path := range paths {
		pf := &pfile{path: path, ext: compression.Ext(path)}
		p.queue = append(p.queue, pf)
		p.toRead = append(p.toRead, pf)
	}
	p.cond.Broadcast()
}

// pass tells that the walk is past a path: if it was announced and not
// taken, it is dropped.
func (p *prefetch) pass(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queue) > 0 && p.queue[0].path == path {
		p.drop(p.queue[0])
		p.queue = p.queue[1:]
	}
}

// drop releases what was read of a file and stops its reading.
func (p *prefetch) drop(pf *pfile) {
	pf.dropped = true
	for _, f := range pf.frames {
		p.held -= int64(len(f.plain))
	}
	pf.frames = nil
	p.cond.Broadcast()
}

// source gives the frames of a file to the walk, in order.
type source interface {
	// next returns the next frame, io.EOF after the last one. An error
	// of the file is a fileError.
	next() (*pframe, error)
	// release tells the walk is done with a frame.
	release(*pframe)
	close()
}

// take returns the frames of a file the walk reads: those read ahead when
// it is the next announced, else read here.
func (p *prefetch) take(path string) (source, error) {
	p.mu.Lock()
	if len(p.queue) > 0 && p.queue[0].path == path {
		pf := p.queue[0]
		p.queue = p.queue[1:]
		p.mu.Unlock()
		return &ahead{p, pf}, nil
	}
	p.mu.Unlock()
	f, err := os.Open(path)
	if err != nil {
		return nil, fileError{err}
	}
	return &here{p.b, f, p.b.chunker.NewReader(f), ""}, nil
}

// ahead is a file read ahead.
type ahead struct {
	p  *prefetch
	pf *pfile
}

func (a *ahead) next() (*pframe, error) {
	p, pf := a.p, a.pf
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(pf.frames) == 0 && !pf.done && !p.stopped() {
		p.cond.Wait()
	}
	switch {
	case len(pf.frames) > 0:
		f := pf.frames[0]
		pf.frames = pf.frames[1:]
		return f, nil
	case !pf.done:
		return nil, context.Cause(p.ctx)
	case pf.err != nil:
		return nil, pf.err
	}
	return nil, io.EOF
}

func (a *ahead) release(f *pframe) {
	a.p.mu.Lock()
	a.p.held -= int64(len(f.plain))
	a.p.cond.Broadcast()
	a.p.mu.Unlock()
}

func (a *ahead) close() {
	a.p.mu.Lock()
	a.p.drop(a.pf)
	a.p.mu.Unlock()
}

// here is a file the walk reads itself, not having announced it.
type here struct {
	b   *backup
	f   *os.File
	rd  *cdc.Reader
	sig string
}

func (h *here) next() (*pframe, error) {
	frame, err := h.rd.Next()
	if err == io.EOF {
		return nil, err
	}
	if err != nil {
		return nil, fileError{err}
	}
	if h.sig == "" {
		h.sig = compression.Signature(frame)
	}
	return &pframe{plain: frame, mac: h.b.hk.MAC(frame), sig: h.sig}, nil
}

func (h *here) release(*pframe) {}
func (h *here) close()          { h.f.Close() }

// reader reads the announced files in order.
func (p *prefetch) reader() {
	defer p.read.Done()
	rd := p.b.chunker.NewReader(nil)
	for {
		pf := p.nextToRead()
		if pf == nil {
			return
		}
		err := p.readFile(pf, rd)
		p.mu.Lock()
		pf.done, pf.err = true, err
		p.cond.Broadcast()
		p.mu.Unlock()
	}
}

// nextToRead waits for a file to read, nil once closed.
func (p *prefetch) nextToRead() *pfile {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		p.toRead = slices.DeleteFunc(p.toRead, func(pf *pfile) bool { return pf.dropped })
		if p.stopped() {
			return nil
		}
		if len(p.toRead) > 0 {
			pf := p.toRead[0]
			p.toRead = p.toRead[1:]
			return pf
		}
		p.cond.Wait()
	}
}

// readFile reads a file into frames with rd, waiting for room as it
// goes, and sends the frames the index lacks to be compressed. It stops
// early when the file is dropped or the read-ahead closed.
func (p *prefetch) readFile(pf *pfile, rd *cdc.Reader) error {
	if readAheadHook != nil {
		readAheadHook(pf.path)
	}
	f, err := os.Open(pf.path)
	if err != nil {
		return fileError{err}
	}
	defer f.Close()
	rd.Reset(f)
	sig := ""
	for p.room(pf) {
		if err := pausePoint(p.ctx); err != nil {
			return err
		}
		frame, err := rd.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fileError{err}
		}
		if sig == "" {
			sig = compression.Signature(frame)
		}
		fr := &pframe{plain: slices.Clone(frame), mac: p.b.hk.MAC(frame), sig: sig}
		if _, ok := p.b.dict.get(fr.mac); !ok {
			fr.chosen, fr.choice = true, p.b.zstats.Choose(pf.ext, sig)
			if fr.choice != compression.AsIs {
				fr.ready = make(chan struct{})
				p.jobs <- job{fr, pf.ext, sig}
			}
		}
		p.mu.Lock()
		if !pf.dropped {
			pf.frames = append(pf.frames, fr)
			p.held += int64(len(fr.plain))
			p.cond.Broadcast()
		}
		p.mu.Unlock()
	}
	return nil
}

// room waits until the frames held leave room for another, and tells
// whether to go on reading the file.
func (p *prefetch) room(pf *pfile) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.held >= prefetchBytes && !pf.dropped && !p.stopped() {
		p.cond.Wait()
	}
	return !pf.dropped && !p.stopped()
}

// stopped tells whether the read-ahead is closed or its run cancelled.
// Call it holding mu.
func (p *prefetch) stopped() bool { return p.closed || p.ctx.Err() != nil }

// compressor compresses frames as they come and measures them.
func (p *prefetch) compressor() {
	defer p.pool.Done()
	for j := range p.jobs {
		if compressHook != nil {
			compressHook()
		}
		j.f.z = p.b.compress(j.ext, j.sig, j.f.choice, j.f.plain)
		close(j.f.ready)
	}
}

// announceRun tells the read-ahead which files of the run of entries
// that starts at i, up to the next directory, the walk is about to read,
// and returns where the run ends. The guess is record's: a regular file
// changed since the previous backup started, by its ctime, whose size or
// mtime differs from its latest version. A directory is a run of its own
// with nothing to read.
func (b *backup) announceRun(dir string, dirID int64, entries []os.DirEntry, i int) int {
	j := i
	var paths []string
	for ; j < len(entries) && !entries[j].IsDir(); j++ {
		path := filepath.Join(dir, entries[j].Name())
		if b.cfg.Priority(path) == 0 {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || !expectRead(info, b.cutoff) || b.unchanged(dirID, info) {
			continue
		}
		paths = append(paths, path)
	}
	b.pre.announce(paths)
	return max(j, i+1)
}

// unchanged tells whether the latest version of a file has its size and
// mtime. An error of the database is the walk's to meet.
func (b *backup) unchanged(dirID int64, info os.FileInfo) bool {
	f, ok, err := b.d.File(dirID, b.hk.EncryptName(idCtx(dirID), []byte(info.Name())))
	if err != nil || !ok {
		return false
	}
	v, ok, err := b.d.LatestVersion(f.ID)
	return err == nil && ok && v.Size == info.Size() && v.Mtime == info.ModTime().UnixNano()
}
