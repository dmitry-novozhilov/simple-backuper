package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/dmitry-novozhilov/simple-backuper/compression"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/part"
)

// maxPartLen bounds a new part. A large file becomes several parts, so a
// change in it splits one part of this size at most, and a part fits in
// memory while its id, which names the object, is still unknown.
var maxPartLen = 64 << 20

// frameLoc is where a frame with a known MAC lives.
type frameLoc struct {
	part [32]byte
	pos  uint32
}

// dict maps the MAC of every stored frame to its place: the dedup index,
// built from parts.frames when the database is loaded. The walk changes
// it; the read-ahead looks into it too, see prefetch.
type dict struct {
	mu sync.RWMutex
	m  map[[16]byte]frameLoc
}

func newDict() *dict { return &dict{m: map[[16]byte]frameLoc{}} }

func (dc *dict) get(mac [16]byte) (frameLoc, bool) {
	dc.mu.RLock()
	defer dc.mu.RUnlock()
	loc, ok := dc.m[mac]
	return loc, ok
}

func (dc *dict) add(p *db.Part) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	for i, f := range p.Frames {
		dc.m[f.MAC] = frameLoc{p.ID, uint32(i)}
	}
}

func (dc *dict) remove(p *db.Part) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	for _, f := range p.Frames {
		if loc, ok := dc.m[f.MAC]; ok && loc.part == p.ID {
			delete(dc.m, f.MAC)
		}
	}
}

// part returns a part by id, from the uploads in flight or the database.
func (b *backup) part(id [32]byte) (db.Part, bool, error) {
	if p, ok := b.up.part(id); ok {
		return p, true, nil
	}
	return b.d.Part(id)
}

// fileError is a failure of one file: reported and walked past, unlike
// errors of the database or the storage, which stop the backup.
type fileError struct{ err error }

func (e fileError) Error() string { return e.err.Error() }
func (e fileError) Unwrap() error { return e.err }

// store reads a regular file and returns the ids of the parts holding
// it: stored frames are reused where their MACs match, the rest become
// new parts.
func (b *backup) store(ctx context.Context, path string, size int64) ([][32]byte, error) {
	src, err := b.pre.take(path)
	if err != nil {
		return nil, err
	}
	defer src.close()
	ext := compression.Ext(path)
	b.readStart(path, size)
	defer b.readEnd()
	b.newFile(ext)
	fw := &fileWriter{b: b, ext: ext}
	for {
		if err := pausePoint(ctx); err != nil {
			return nil, err // an interrupted run stops inside a large file too
		}
		f, err := src.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		b.stats.read += int64(len(f.plain))
		fw.sig = f.sig
		reused, err := fw.reuse(ctx, f.mac)
		if err == nil && !reused {
			err = fw.write(ctx, f)
		}
		src.release(f)
		if err != nil {
			return nil, err
		}
		b.readFrame(len(f.plain), !reused)
	}
	return fw.finish(ctx)
}

// fileWriter turns the frames of one file into a list of parts. Frames
// come in order; a matched frame extends the pending run when it is the
// next frame of the run's part, a new frame goes into the pending new
// part. Whenever cur is open, the run is empty: a run is resolved before
// a frame is written and cur is flushed before a run starts, so the
// deletions that a flush may trigger never touch a part the run needs.
type fileWriter struct {
	b        *backup
	ext, sig string     // the class of the file's data, see compression
	out      [][32]byte // the parts of the file so far
	run      struct {   // pending matched frames: start..start+n of p
		p        db.Part
		start, n uint32
	}
	cur    *part.Writer // pending new part, nil if none
	key    part.Key
	dbKey  db.PartKey // how the database derives key
	frames []db.Frame
	buf    *bytes.Buffer // what cur wrote, handed to the upload by flush
}

// reuse takes a frame from the storage if the index has it, and reports
// false if it does not, for the frame to be written. The frame extends
// the pending run when it is the next frame of the run's part, which also
// follows repeated content the index points elsewhere for; else the run
// is settled and a new one starts. The index is consulted again after
// the flush and the splits that settling may cause: they move frames to
// other parts and delete parts.
func (fw *fileWriter) reuse(ctx context.Context, mac [16]byte) (bool, error) {
	if _, ok := fw.b.dict.get(mac); !ok {
		return false, nil
	}
	if fw.cur != nil {
		if err := fw.flush(ctx); err != nil {
			return false, err
		}
	}
	if r := &fw.run; r.n > 0 && int(r.start+r.n) < len(r.p.Frames) && r.p.Frames[r.start+r.n].MAC == mac {
		r.n++
		return true, nil
	}
	if err := fw.resolve(ctx); err != nil {
		return false, err
	}
	loc, ok := fw.b.dict.get(mac)
	if !ok {
		return false, nil
	}
	p, ok, err := fw.b.part(loc.part)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, fmt.Errorf("part %x is in the frame index but not in the database", loc.part)
	}
	fw.run.p, fw.run.start, fw.run.n = p, loc.pos, 1
	return true, nil
}

// write puts a new frame into the pending new part, compressed as the
// read-ahead chose, or as chosen here for a frame it took for one the
// index had.
func (fw *fileWriter) write(ctx context.Context, f *pframe) error {
	if err := fw.resolve(ctx); err != nil {
		return err
	}
	if fw.cur != nil && fw.buf.Len()+len(f.plain)+part.HeaderLen+part.TagLen > maxPartLen {
		if err := fw.flush(ctx); err != nil {
			return err
		}
	}
	if fw.cur == nil {
		var err error
		if fw.key, fw.dbKey, err = fw.b.partKey(); err != nil {
			return err
		}
		fw.buf = fw.b.up.buffer()
		w, err := part.NewWriter(fw.buf, fw.key)
		if err != nil {
			return err
		}
		fw.cur = w
	}
	var z []byte
	choice := f.choice
	switch {
	case f.ready != nil:
		<-f.ready
		z = f.z
	case !f.chosen:
		choice = fw.b.zstats.Choose(fw.ext, fw.sig)
		z = fw.b.compress(fw.ext, fw.sig, choice, f.plain)
	}
	pf, err := fw.cur.WriteFrame(f.plain, z)
	if err != nil {
		return err
	}
	fw.frames = append(fw.frames, db.Frame{MAC: f.mac, CipherHash: pf.CipherHash, BodyLen: pf.BodyLen})
	fw.b.newData(fw.ext, int64(len(f.plain)), pf.Len(), choice == compression.AsIs)
	return nil
}

// flush sends the pending new part up in the background. Its frames are
// in the index at once; the database gets it when it lands, see uploads.
func (fw *fileWriter) flush(ctx context.Context) error {
	b := fw.b
	p := db.NewPart(fw.dbKey, fw.frames)
	p.ZBest = true // compressed by the rule of spec section 5.1
	b.partQueued()
	if err := b.space.ensure(ctx, p.Size, fw.out); err != nil {
		return err
	}
	if err := b.up.start(p, fw.buf); err != nil {
		return err
	}
	b.partSent(p.ID)
	b.dict.add(&p)
	b.space.used += p.Size
	b.stats.newParts++
	fw.out = append(fw.out, p.ID)
	fw.cur, fw.frames, fw.buf = nil, nil, nil
	// The database is consistent here: a checkpoint waits for the
	// uploads, and the parts of this file are then in it, if not yet
	// listed by a version.
	return b.maybeCheckpoint(ctx)
}

// resolve turns the pending run into a part id, splitting the part when
// the run covers only some of its frames. The part loaded when the run
// started is still current: nothing flushes or splits while a run is
// pending.
func (fw *fileWriter) resolve(ctx context.Context) error {
	if fw.run.n == 0 {
		return nil
	}
	p := fw.run.p
	if fw.run.start > 0 || int(fw.run.n) < len(p.Frames) {
		// A split copies on the server: the part must be there. Once it
		// has landed, the database knows where it lies.
		if fw.b.up.inFlight(p.ID) {
			if err := fw.b.up.wait(p.ID); err != nil {
				return err
			}
			var ok bool
			var err error
			if p, ok, err = fw.b.d.Part(p.ID); err != nil {
				return err
			} else if !ok {
				return fmt.Errorf("part %x landed but is not in the database", fw.run.p.ID)
			}
		}
	}
	if fw.run.start > 0 {
		_, rest, err := fw.split(ctx, &p, int(fw.run.start))
		if err != nil {
			return err
		}
		p = rest
	}
	if int(fw.run.n) < len(p.Frames) {
		head, _, err := fw.split(ctx, &p, int(fw.run.n))
		if err != nil {
			return err
		}
		p = head
	}
	fw.out = append(fw.out, p.ID)
	fw.b.stats.reused += p.Size
	fw.b.stats.reusedParts++
	fw.run.n = 0
	return nil
}

// split cuts p before frame k in the storage and in the database (spec,
// section 9.1) and returns the halves. The frame index and the parts of
// this file follow.
func (fw *fileWriter) split(ctx context.Context, p *db.Part, k int) (a, c db.Part, err error) {
	a, c, offset, err := p.Split(k)
	if err != nil {
		return a, c, err
	}
	b := fw.b
	// A part in a pack splits in the database alone: the halves stay
	// where they are. An object of its own is copied into two, and goes
	// once the database that lists the halves is saved.
	if !p.Packed() {
		if err := b.st.Split(ctx, meta.PartName(p.ID), offset, meta.PartName(a.ID), meta.PartName(c.ID)); err != nil {
			return a, c, err
		}
	}
	if err := b.d.SplitPart(p, &a, &c); err != nil {
		return a, c, err
	}
	if !p.Packed() {
		b.later(meta.PartName(p.ID))
	}
	b.dict.add(&a)
	b.dict.add(&c)
	b.up.replace(p.ID, a.ID, c.ID)
	for i := 0; i < len(fw.out); i++ {
		if fw.out[i] == p.ID {
			fw.out = append(fw.out[:i], append([][32]byte{a.ID, c.ID}, fw.out[i+1:]...)...)
			i++
		}
	}
	b.stats.splits++
	return a, c, nil
}

// finish settles what is pending and returns the parts of the file.
func (fw *fileWriter) finish(ctx context.Context) ([][32]byte, error) {
	if fw.cur != nil {
		if err := fw.flush(ctx); err != nil {
			return nil, err
		}
	}
	if err := fw.resolve(ctx); err != nil {
		return nil, err
	}
	return fw.out, nil
}
