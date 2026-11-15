package app

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// Uploads in the background (spec, section 9.4). A new part goes to the
// storage on a goroutine of its own while the walk reads on, up to the
// config's uploads at a time. That goroutine only runs Put; everything
// else stays on the walk's goroutine, which records the part when it
// hears that it landed. Until then the part is in flight: the frame index
// already finds its frames, but the database does not have it, so a
// checkpoint never lists an object that may not exist. A version listing
// a part in flight waits in memory and goes into the database once all
// its parts have landed.

// uploadBytes bounds the bytes in flight, so that memory does not grow
// with uploads × maxPartLen; a single part larger than it still goes.
var uploadBytes int64 = 256 << 20

type uploads struct {
	b       *backup
	max     int // parts in flight at most
	gauge   *uploadGauge
	bytes   int64
	flying  map[[32]byte]*flight
	done    chan *flight // with room for every flight: an upload never blocks on it
	failed  map[[32]byte]bool
	waiting []waitingVersion // in the order of the walk
	held    map[[32]byte]int // parts listed by waiting versions, with counts
	buffers sync.Pool
}

// flight is one part going up.
type flight struct {
	part db.Part
	buf  *bytes.Buffer
	err  error       // of Put, read after the flight comes back on done
	back atomic.Bool // Put has returned; the walk may not have heard yet
}

// uploadGauge is what the display reads of the uploads while they run:
// the parts in flight count until the walk hears they landed, which may
// be long after, and the display shows what is really being sent.
type uploadGauge struct {
	max          int
	budget       int64
	parts, bytes atomic.Int64 // Puts running and the bytes of their parts
	sent         func() int64 // bytes the storage has sent, nil if it does not count
}

// waitingVersion is a version whose parts have not all landed.
type waitingVersion struct {
	v     db.Version
	parts [][32]byte
	said  note
}

func newUploads(b *backup, max int) *uploads {
	g := &uploadGauge{max: max, budget: uploadBytes}
	if c, ok := b.st.(storage.Counter); ok {
		g.sent = c.Sent
	}
	return &uploads{b: b, max: max, gauge: g, flying: map[[32]byte]*flight{}, done: make(chan *flight, max),
		failed: map[[32]byte]bool{}, held: map[[32]byte]int{}}
}

// buffer returns an empty buffer for a new part.
func (u *uploads) buffer() *bytes.Buffer {
	if buf, ok := u.buffers.Get().(*bytes.Buffer); ok {
		return buf
	}
	return new(bytes.Buffer)
}

// start sends a part up in the background once there is room for it.
// The buffer belongs to the upload from here on.
func (u *uploads) start(ctx context.Context, p db.Part, buf *bytes.Buffer) error {
	for len(u.flying) >= u.max || len(u.flying) > 0 && u.bytes+p.Size > uploadBytes {
		u.b.publish(true) // the map shows the part waiting
		if err := u.collect(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f := &flight{part: p, buf: buf}
	u.flying[p.ID] = f
	u.bytes += p.Size
	st, g := u.b.st, u.gauge
	g.parts.Add(1)
	g.bytes.Add(p.Size)
	go func() {
		f.err = st.Put(ctx, meta.PartName(p.ID), bytes.NewReader(buf.Bytes()), p.Size)
		g.parts.Add(-1)
		g.bytes.Add(-p.Size)
		f.back.Store(true)
		u.done <- f
	}()
	return nil
}

// show tells the display how many versions wait for their parts, and how
// many of the parts going up are of files before the one on the map.
func (u *uploads) show(v *view) {
	b := u.b
	v.upWaiting, v.upEarlier = len(u.waiting), 0
	for id, f := range u.flying {
		if sp, ok := b.inMap[id]; !f.back.Load() && (!ok || b.live.file == "" || sp.file != b.fileSeq) {
			v.upEarlier++
		}
	}
}

// inFlight tells whether a part is going up.
func (u *uploads) inFlight(id [32]byte) bool { return u.flying[id] != nil }

// part returns a part in flight.
func (u *uploads) part(id [32]byte) (db.Part, bool) {
	if f := u.flying[id]; f != nil {
		return f.part, true
	}
	return db.Part{}, false
}

// collect waits for an upload to come back and takes the others that are
// done by then. It returns the first failure; the walk stops on it.
func (u *uploads) collect() error {
	for f := <-u.done; ; {
		if err := u.land(f); err != nil {
			return err
		}
		if f.err != nil {
			return f.err
		}
		select {
		case f = <-u.done:
		default:
			return nil
		}
	}
}

// land records a part that went up, or notes that it did not, and
// records the waiting versions that have nothing in flight any more. The
// error is the database's; that of the upload stays in f.
func (u *uploads) land(f *flight) error {
	delete(u.flying, f.part.ID)
	u.bytes -= f.part.Size
	f.buf.Reset()
	u.buffers.Put(f.buf)
	b := u.b
	b.partLanded(f.part.ID, f.err == nil)
	if f.err != nil {
		u.failed[f.part.ID] = true
	} else {
		if err := b.d.AddPart(&f.part); err != nil {
			return err
		}
		b.stats.uploaded += f.part.Size
		if b.hook != nil {
			b.hook("part")
		}
	}
	return u.record()
}

// addVersion records a version, or keeps it waiting while a part of it
// is in flight.
func (u *uploads) addVersion(v *db.Version, parts [][32]byte, said note) error {
	if !slices.ContainsFunc(parts, u.inFlight) {
		return u.b.addVersion(v, parts, said)
	}
	u.waiting = append(u.waiting, waitingVersion{*v, slices.Clone(parts), said})
	for _, id := range parts {
		u.held[id]++
	}
	return nil
}

// record puts into the database the waiting versions none of whose parts
// is in flight any more. One that lists a part that failed to go up is
// dropped: its file is read again by the next run.
func (u *uploads) record() error {
	for i := 0; i < len(u.waiting); {
		w := &u.waiting[i]
		if slices.ContainsFunc(w.parts, u.inFlight) {
			i++
			continue
		}
		v, parts, said := w.v, w.parts, w.said
		u.waiting = slices.Delete(u.waiting, i, i+1)
		for _, id := range parts {
			if u.held[id]--; u.held[id] == 0 {
				delete(u.held, id)
			}
		}
		if slices.ContainsFunc(parts, func(id [32]byte) bool { return u.failed[id] }) {
			u.b.say(evError, said.path, "not stored: a part of it failed to upload, the next backup reads it again")
			continue
		}
		if err := u.b.addVersion(&v, parts, said); err != nil {
			return err
		}
	}
	return nil
}

// isHeld tells whether a waiting version lists a part: deletion for space
// must not free it.
func (u *uploads) isHeld(id [32]byte) bool { return u.held[id] > 0 }

// replace follows a split of part p into a and c in the waiting versions.
func (u *uploads) replace(p, a, c [32]byte) {
	for i := range u.waiting {
		w := &u.waiting[i]
		for j := 0; j < len(w.parts); j++ {
			if w.parts[j] == p {
				w.parts = slices.Replace(w.parts, j, j+1, a, c)
				j++
				u.held[a]++
				u.held[c]++
				if u.held[p]--; u.held[p] == 0 {
					delete(u.held, p)
				}
			}
		}
	}
}

// wait waits until a part has landed.
func (u *uploads) wait(id [32]byte) error {
	for u.inFlight(id) {
		if err := u.collect(); err != nil {
			return err
		}
	}
	return nil
}

// drain waits until nothing is in flight, and so every version is in the
// database: before a checkpoint, before the end of the walk, before
// anything that deletes versions other than through space.
func (u *uploads) drain() error {
	for len(u.flying) > 0 {
		if err := u.collect(); err != nil {
			return err
		}
	}
	u.b.publish(true) // no version waits any more
	return nil
}

// settle waits for every upload after the walk stopped on an error or an
// interruption, without stopping on a failed one: what landed is
// recorded, the versions that listed what did not are dropped.
func (u *uploads) settle() error {
	for len(u.flying) > 0 {
		if err := u.land(<-u.done); err != nil {
			return err
		}
	}
	u.b.publish(true)
	return nil
}
