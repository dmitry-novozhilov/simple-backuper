package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// Fetching ahead for restore (spec, section 10). Before writing, restore
// walks the tree in the database as it will write it and lists the small
// parts of the files it is going to write: a part in a pack wants the
// whole pack, read with one request however many of its parts it holds, a
// small part of its own the object. One goroutine fetches them in that
// order, fetchWorkers at a time, holding at most fetchBytes not yet used;
// restore takes them from memory. A file already on disk with the size of
// its version is left out of the plan: it is likely the same, which
// restore then checks. Restore never waits for the fetching: a unit not
// started when it needs it, it fetches itself. Check --deep reads every
// object the same way.

const (
	fetchMax     = 4 << 20 // parts up to this are fetched ahead, larger ones stream
	fetchWorkers = 8
)

var fetchBytes int64 = 64 << 20 // a variable for the tests

// unit is an object fetched whole: a pack, or a small part of its own.
type unit struct {
	name     string
	size     int64
	started  bool
	done     chan struct{} // closed when data and err are set
	data     []byte
	err      error
	uses     int // reads of it by the files planned and not yet written
	released bool
}

type fetcher struct {
	ctx    context.Context
	stop   context.CancelFunc
	st     storage.Backend
	mu     sync.Mutex
	cond   *sync.Cond
	units  map[string]*unit
	order  []*unit           // by first use
	uses   map[int64][]*unit // the units each reader needs, a read each
	held   int64             // bytes of units started and not released
	wg     sync.WaitGroup
	closed bool
	gets   int // requests sent, for the tests
}

// unitOf is the object a part is read from when it is fetched whole, and
// its size; false for a part too large, which streams.
func unitOf(p *db.Part, packSize map[[32]byte]int64) (string, int64, bool) {
	name, ok := unitName(p)
	if p.Packed() {
		return name, packSize[p.Pack], ok
	}
	return name, p.Size, ok
}

func unitName(p *db.Part) (string, bool) {
	if p.Packed() {
		return meta.PackName(p.Pack), true
	}
	if p.Size <= fetchMax {
		return meta.PartName(p.ID), true
	}
	return "", false
}

// partBytes gives a part's bytes from those of its unit.
func partBytes(p *db.Part, data []byte) ([]byte, error) {
	off := int64(0)
	if p.Packed() {
		off = p.PackOffset
	}
	if off+p.Size > int64(len(data)) {
		return nil, fmt.Errorf("part of %d bytes at %d, beyond the %d bytes of its object", p.Size, off, len(data))
	}
	return data[off : off+p.Size], nil
}

// newFetcher is a fetcher with nothing planned: need plans, start starts.
func newFetcher(ctx context.Context, st storage.Backend) *fetcher {
	f := &fetcher{st: st, units: map[string]*unit{}, uses: map[int64][]*unit{}}
	f.ctx, f.stop = context.WithCancel(ctx)
	f.cond = sync.NewCond(&f.mu)
	return f
}

// need plans a read of the object name of size bytes by the reader key,
// which releases it; the objects go in the order first needed.
func (f *fetcher) need(key int64, name string, size int64) {
	u := f.units[name]
	if u == nil {
		u = &unit{name: name, size: size, done: make(chan struct{})}
		f.units[name] = u
		f.order = append(f.order, u)
	}
	u.uses++
	f.uses[key] = append(f.uses[key], u)
}

// start fetches what is planned.
func (f *fetcher) start() {
	f.wg.Add(1)
	go f.ahead()
}

// restorePlan is what restore is going to do under a path: the nodes of
// the backup it makes or checks, and the bytes of their regular files.
type restorePlan struct {
	nodes, bytes int64
}

// plan walks the tree under fileID as restore will and counts the work.
// With a fetcher it plans the fetching of the small parts of the files
// to write; a file already on disk with the size of its version is left
// out of that.
func (r *restorer) plan(ctx context.Context, fileID int64, fspath string, f *fetcher) (restorePlan, error) {
	var pl restorePlan
	var packSize map[[32]byte]int64
	if f != nil {
		packs, err := r.d.Packs()
		if err != nil {
			return pl, err
		}
		packSize = map[[32]byte]int64{}
		for _, k := range packs {
			packSize[k.ID] = k.Size
		}
	}
	var walk func(fileID int64, fspath string) error
	walk = func(fileID int64, fspath string) error {
		if err := pausePoint(ctx); err != nil {
			return err
		}
		v, ok := db.Version{}, false
		if fileID != 0 {
			var err error
			if v, ok, err = r.d.VersionAt(fileID, r.n); err != nil {
				return err
			}
		}
		if ok {
			if pl.nodes++; pl.nodes%5000 == 0 {
				r.setPhase(fmt.Sprintf("planning: %d paths", pl.nodes))
			}
		}
		if ok && v.Mode&syscall.S_IFMT == syscall.S_IFREG {
			pl.bytes += v.Size
			if f == nil {
				return nil
			}
			if info, err := os.Lstat(fspath); err == nil && info.Mode().IsRegular() && info.Size() == v.Size {
				return nil
			}
			ids, err := r.d.VersionParts(v.ID)
			if err != nil {
				return err
			}
			for _, id := range ids {
				p, ok, err := r.d.Part(id)
				if err != nil || !ok {
					return err // restore says what is missing
				}
				if name, size, ok := unitOf(&p, packSize); ok {
					f.need(v.ID, name, size)
				}
			}
			return nil
		}
		if ok && v.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			return nil
		}
		children, err := r.sortedChildren(fileID)
		if err != nil {
			return err
		}
		for _, c := range children {
			if err := walk(c.id, filepath.Join(fspath, c.name)); err != nil {
				return err
			}
		}
		return nil
	}
	return pl, walk(fileID, fspath)
}

// ahead fetches the planned units in order while the budget lets it.
func (f *fetcher) ahead() {
	defer f.wg.Done()
	sem := make(chan struct{}, fetchWorkers)
	for _, u := range f.order {
		if pausePoint(f.ctx) != nil {
			break
		}
		f.mu.Lock()
		for f.held > 0 && f.held+u.size > fetchBytes && !f.closed {
			f.cond.Wait()
		}
		if f.closed {
			f.mu.Unlock()
			break
		}
		if u.started || u.released {
			f.mu.Unlock()
			continue
		}
		u.started = true
		f.held += u.size
		f.mu.Unlock()
		select {
		case sem <- struct{}{}:
		case <-f.ctx.Done():
			f.finish(u, nil, f.ctx.Err())
			continue
		}
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			defer func() { <-sem }()
			data, err := f.fetch(u)
			f.finish(u, data, err)
		}()
	}
}

// fetch reads a unit whole.
func (f *fetcher) fetch(u *unit) ([]byte, error) {
	f.mu.Lock()
	f.gets++
	f.mu.Unlock()
	r, err := f.st.Get(f.ctx, u.name, 0, -1)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func (f *fetcher) finish(u *unit, data []byte, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !u.released {
		u.data = data
	}
	u.err = err
	close(u.done)
}

// get returns the bytes of a planned unit; false when it was not planned
// or is released. A unit not started yet is fetched here.
func (f *fetcher) get(name string) ([]byte, bool, error) {
	f.mu.Lock()
	u := f.units[name]
	if u == nil || u.released {
		f.mu.Unlock()
		return nil, false, nil
	}
	if !u.started {
		u.started = true
		f.held += u.size
		f.mu.Unlock()
		data, err := f.fetch(u)
		f.finish(u, data, err)
	} else {
		f.mu.Unlock()
	}
	<-u.done
	return u.data, true, u.err
}

// release says the reader key is done with what it needed, read or not:
// what only it still needed is dropped. Restore's readers are versions.
func (f *fetcher) release(key int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.uses[key] {
		if u.uses--; u.uses == 0 {
			u.released = true
			if u.started {
				f.held -= u.size
			}
			u.data = nil
			delete(f.units, u.name)
		}
	}
	delete(f.uses, key)
	f.cond.Broadcast()
}

// close stops the fetching and waits for it.
func (f *fetcher) close() {
	f.mu.Lock()
	f.closed = true
	f.cond.Broadcast()
	f.mu.Unlock()
	f.stop()
	f.wg.Wait()
}

// child is an entry of a directory in the database, by its name.
type child struct {
	name string
	id   int64
}

// sortedChildren returns the entries under a row, by name: the order
// restore walks and plans in.
func (r *restorer) sortedChildren(fileID int64) ([]child, error) {
	children, err := r.d.Children(fileID)
	if err != nil {
		return nil, err
	}
	var cs []child
	for _, f := range children {
		name, err := r.hk.DecryptName(idCtx(fileID), f.Name)
		if err != nil {
			return nil, err
		}
		cs = append(cs, child{string(name), f.ID})
	}
	slices.SortFunc(cs, func(a, b child) int { return strings.Compare(a.name, b.name) })
	return cs, nil
}
