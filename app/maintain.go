package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/compression"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/part"
)

// Upkeep at the end of a backup (spec, section 13.4): versions of paths
// the config has left out for a week go, packs with much freed space are
// compacted, small parts that are objects of their own move into packs,
// and parts written before the rule of section 5.1 are compressed again
// from files that are still the same on disk. It runs within a budget, the
// larger of upkeepMin and a quarter of the time the backup took so far;
// the unit of work begun when the budget runs out is finished, and the
// next backup goes on where this one stopped.

// Variables for the tests: how long a path stays left out before its
// versions go, and the budget for a backup that took elapsed so far.
var (
	excludedFor  = 7 * 24 * time.Hour
	upkeepBudget = func(elapsed time.Duration) time.Duration { return max(15*time.Minute, elapsed/4) }
)

// recompressGain: a part compressed again replaces the old one only when
// it takes at most this share of it.
const recompressGain = 0.99

// upkeep counts what the upkeep did, for the report.
type upkeep struct {
	excludedFiles, excludedVersions int
	compacted                       int
	compactedBytes                  int64  // freed space given back
	moved, packs                    int    // small parts put into packs, packs written
	recompressed, checked           int    // parts replaced; parts found compressed as well as they get
	recompressedBytes               int64  // what replacing them saved
	stopped                         string // the stage the budget ran out in, empty if all was done
}

func (b *backup) maintain(ctx context.Context) error {
	now := time.Now()
	b.deadline = now.Add(upkeepBudget(now.Sub(b.live.started)))
	defer b.prog.endUpkeep()
	b.rd = b.chunker.NewReader(nil)
	stages := []struct {
		phase string
		run   func(context.Context) (bool, error)
	}{
		{"deleting what the config has left out for a week", b.dropExcluded},
		{"compacting packs", b.compactPacks},
		{"packing small parts", b.packSmall},
		{"compressing old parts again", b.recompress},
	}
	for i, st := range stages {
		b.prog.upkeepStage(b.deadline, i+1, len(stages), st.phase)
		done, err := st.run(ctx)
		if err != nil {
			return err
		}
		if !done {
			b.upkeep.stopped = st.phase
			b.say(evUpkeep, "", "time is up (until %s) while %s; the next backup goes on", b.deadline.Format("15:04:05"), st.phase)
			break
		}
	}
	return nil
}

// more tells whether the budget leaves time for another unit of work.
func (b *backup) more(ctx context.Context) (bool, error) {
	if err := pausePoint(ctx); err != nil {
		return false, err
	}
	return time.Now().Before(b.deadline), nil
}

// dropExcluded deletes the versions of the paths the config has given
// priority 0 for more than a week; a path at a time.
func (b *backup) dropExcluded(ctx context.Context) (bool, error) {
	ids, err := b.d.Excluded(b.live.started.Add(-excludedFor).Format(meta.TimeFormat))
	if err != nil {
		return false, err
	}
	b.prog.upkeepPlan(len(ids), "paths")
	if len(ids) > 0 {
		b.say(evUpkeep, "", "%d paths left out of the config for over a week: deleting their versions", len(ids))
	}
	for _, id := range ids {
		if ok, err := b.more(ctx); !ok || err != nil {
			return false, err
		}
		vs, err := b.d.Versions(id)
		if err != nil {
			return false, err
		}
		path := b.pathOrID(id)
		var freed int64
		for _, v := range vs {
			n, err := b.dropVersion(ctx, v.ID)
			if err != nil {
				return false, err
			}
			freed += n
		}
		b.say(evDeleted, path, "%d versions deleted, %s freed: left out of the config for over a week", len(vs), fmtSize(freed))
		b.upkeep.excludedFiles++
		b.upkeep.excludedVersions += len(vs)
		b.prog.upkeepAdvance(1)
		if err := b.maybeCheckpoint(ctx); err != nil {
			return false, err
		}
	}
	return true, nil
}

// compactPacks rewrites the packs that freed parts have left a quarter
// empty or more; a pack at a time.
func (b *backup) compactPacks(ctx context.Context) (bool, error) {
	packs, err := b.d.GarbagePacks(packGarbage)
	if err != nil {
		return false, err
	}
	b.prog.upkeepPlan(len(packs), "packs")
	if len(packs) > 0 {
		b.say(evUpkeep, "", "%d packs a quarter empty or more: compacting", len(packs))
	}
	for _, k := range packs {
		if ok, err := b.more(ctx); !ok || err != nil {
			return false, err
		}
		if err := b.compact(ctx, k); err != nil {
			return false, err
		}
		b.prog.upkeepAdvance(1)
		if err := b.maybeCheckpoint(ctx); err != nil {
			return false, err
		}
	}
	return true, nil
}

// compact writes the parts left in a pack into a new one, which the
// database moves them to; the old pack goes after the next save.
func (b *backup) compact(ctx context.Context, k db.Pack) error {
	parts, err := b.d.PackParts(k.ID)
	if err != nil {
		return err
	}
	if len(parts) == 0 { // after the save, as in free
		b.later(meta.PackName(k.ID))
		b.upkeep.compactedBytes += k.Size
		return b.d.DeletePack(k.ID)
	}
	data, err := b.getAll(ctx, meta.PackName(k.ID), k.Size)
	if err != nil {
		return err
	}
	pw := &packWriter{b: b}
	for _, p := range parts {
		pw.add(p, nil, data[p.PackOffset:p.PackOffset+p.Size])
	}
	nk, err := pw.write(ctx, &k.ID)
	if err != nil {
		return err
	}
	b.later(meta.PackName(k.ID))
	b.upkeep.compacted++
	b.upkeep.compactedBytes += k.Size - nk.Size
	b.say(evUpkeep, "", "pack %x compacted into %x: %d parts kept, %s freed", k.ID[:6], nk.ID[:6], len(parts), fmtSize(k.Size-nk.Size))
	return nil
}

// getAll reads a whole object of a known size.
func (b *backup) getAll(ctx context.Context, name string, size int64) ([]byte, error) {
	r, err := b.st.Get(ctx, name, 0, -1)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if int64(len(data)) != size {
		return nil, fmt.Errorf("read %s: %d bytes, the database says %d", name, len(data), size)
	}
	return data, nil
}

// packSmall puts the small parts that are objects of their own into
// packs, in the order of the tree, so that neighbours share a pack; a
// pack at a time. A part that is the whole of a file unchanged on disk
// and was not compressed at best is compressed again on the way.
func (b *backup) packSmall(ctx context.Context) (bool, error) {
	parts, err := b.d.SmallParts(packThreshold)
	if err != nil {
		return false, err
	}
	b.prog.upkeepPlan(len(parts), "parts")
	if len(parts) > 0 {
		b.say(evUpkeep, "", "%d small parts are objects of their own: packing them", len(parts))
	}
	pw := &packWriter{b: b}
	for i := range parts {
		p := &parts[i]
		if pw.empty() {
			if ok, err := b.more(ctx); !ok || err != nil {
				return false, err
			}
		}
		np, data, err := b.fromDisk(ctx, p)
		if err != nil {
			return false, err
		}
		if np == nil {
			if data, err = b.getAll(ctx, meta.PartName(p.ID), p.Size); err != nil {
				return false, err
			}
		}
		pw.add(*p, np, data)
		if pw.full() || i == len(parts)-1 {
			count := len(pw.entries)
			if _, err := pw.write(ctx, nil); err != nil {
				return false, err
			}
			b.prog.upkeepAdvance(count)
			if err := b.maybeCheckpoint(ctx); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// fromDisk compresses a small part again from its file when the part is
// all of the file's version of this backup, the file is the same on disk,
// and the part was not compressed at best: the new part and its bytes, or
// nil when there is nothing to gain.
func (b *backup) fromDisk(ctx context.Context, p *db.Part) (*db.Part, []byte, error) {
	if p.ZBest {
		return nil, nil, nil
	}
	v, ok, err := b.d.SoleVersion(p.ID, b.n)
	if err != nil || !ok {
		return nil, nil, err
	}
	path, f, err := b.openSame(v)
	if err != nil || f == nil {
		return nil, nil, err
	}
	defer f.Close()
	b.rd.Reset(f)
	frames, sig, err := b.nextFrames(p)
	if err != nil || frames == nil {
		return nil, nil, err
	}
	if _, err := b.rd.Next(); err != io.EOF {
		return nil, nil, nil // more than the part: the file is not the version
	}
	return b.rewrite(compression.Ext(path), sig, p, frames)
}

// openSame opens the file of a version when it is still the same on
// disk, by its size and mtime; nil when it is not, or is gone.
func (b *backup) openSame(v db.Version) (string, *os.File, error) {
	path, err := b.path(v.FileID)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != v.Size || info.ModTime().UnixNano() != v.Mtime {
		return path, nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return path, nil, nil
	}
	return path, f, nil
}

// pathOrID is the path of a file, or its id when the path does not come.
func (b *backup) pathOrID(id int64) string {
	if p, err := b.path(id); err == nil {
		return p
	}
	return fmt.Sprintf("<file %d>", id)
}

// path rebuilds the path of a file, remembering those of directories.
func (b *backup) path(id int64) (string, error) {
	f, ok, err := b.d.FileByID(id)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("file %d is not in the database", id)
	}
	dir, err := b.dirPath(f.ParentID)
	if err != nil {
		return "", err
	}
	name, err := b.hk.DecryptName(idCtx(f.ParentID), f.Name)
	if err != nil {
		return "", fmt.Errorf("name of file %d: %w", id, err)
	}
	return dir + "/" + string(name), nil
}

func (b *backup) dirPath(id int64) (string, error) {
	if p, ok := b.paths[id]; ok {
		return p, nil
	}
	p, err := b.path(id)
	if err == nil {
		b.paths[id] = p
	}
	return p, err
}

// nextFrames reads the frames of part p from b.rd and checks them against
// its record: nil when they differ, as when the file changed without its
// mtime. sig is the signature of the first.
func (b *backup) nextFrames(p *db.Part) (frames [][]byte, sig string, err error) {
	for i := range p.Frames {
		f, err := b.rd.Next()
		if err == io.EOF {
			return nil, "", nil
		}
		if err != nil {
			return nil, "", fileError{err}
		}
		if b.hk.MAC(f) != p.Frames[i].MAC {
			return nil, "", nil
		}
		if i == 0 {
			sig = compression.Signature(f)
		}
		frames = append(frames, bytes.Clone(f))
	}
	return frames, sig, nil
}

// rewrite compresses the frames of a part at best, on every core, into a
// new part under a new key: nil when the class does not compress, or the
// new part would not be smaller by a percent.
func (b *backup) rewrite(ext, sig string, old *db.Part, frames [][]byte) (*db.Part, []byte, error) {
	if c := b.zstats.Judge(ext, sig); c != nil && !c.Worth() {
		return nil, nil, b.checked(old)
	}
	zs := make([][]byte, len(frames))
	var wg sync.WaitGroup
	sem := make(chan struct{}, compressWorkers)
	for i := range frames {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			zs[i] = b.compress(ext, sig, compression.Best, frames[i])
			<-sem
		}()
	}
	wg.Wait()
	key, dbKey, err := b.partKey()
	if err != nil {
		return nil, nil, err
	}
	var buf bytes.Buffer
	w, err := part.NewWriter(&buf, key)
	if err != nil {
		return nil, nil, err
	}
	recs := make([]db.Frame, len(frames))
	for i := range frames {
		f, err := w.WriteFrame(frames[i], zs[i])
		if err != nil {
			return nil, nil, err
		}
		recs[i] = db.Frame{MAC: old.Frames[i].MAC, CipherHash: f.CipherHash, BodyLen: f.BodyLen}
	}
	np := db.NewPart(dbKey, recs)
	np.ZBest = true
	if float64(np.Size) > float64(old.Size)*recompressGain {
		return nil, nil, b.checked(old)
	}
	return &np, buf.Bytes(), nil
}

// checked marks a part as compressed as well as it gets.
func (b *backup) checked(p *db.Part) error {
	b.upkeep.checked++
	p.ZBest = true
	return b.d.SetZBest(p.ID)
}

// recompress compresses again the parts of their own of 1 MiB and more
// that the rule of section 5.1 did not write, from the files of this
// backup that are the same on disk; a part at a time.
func (b *backup) recompress(ctx context.Context) (bool, error) {
	vs, err := b.d.Recompressible(b.n, packThreshold)
	if err != nil {
		return false, err
	}
	b.prog.upkeepPlan(len(vs), "files checked")
	if len(vs) > 0 {
		b.say(evUpkeep, "", "%d files have parts that older backups compressed less: compressing them again", len(vs))
	}
	pw := &packWriter{b: b} // for parts that shrink below packThreshold
	for _, v := range vs {
		done, err := b.recompressFile(ctx, v, pw)
		if err == nil && (!done || pw.full()) {
			_, err = pw.write(ctx, nil)
		}
		if err != nil {
			return false, err
		}
		if !done {
			return false, nil
		}
		b.prog.upkeepAdvance(1)
	}
	_, err = pw.write(ctx, nil)
	return err == nil, err
}

// recompressFile reads a file and compresses again its parts that need
// it. It reports false when the budget ran out.
func (b *backup) recompressFile(ctx context.Context, v db.Version, pw *packWriter) (bool, error) {
	if ok, err := b.more(ctx); !ok || err != nil {
		return false, err
	}
	path, f, err := b.openSame(v)
	if err != nil || f == nil {
		return true, err
	}
	defer f.Close()
	ids, err := b.d.VersionParts(v.ID)
	if err != nil {
		return false, err
	}
	b.rd.Reset(f)
	ext, sig := compression.Ext(path), ""
	for _, id := range ids {
		if ok, err := b.more(ctx); !ok || err != nil {
			return false, err
		}
		p, ok, err := b.d.Part(id)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, fmt.Errorf("version %d lists part %x, which the database lacks", v.ID, id)
		}
		frames, s, err := b.nextFrames(&p)
		if errors.As(err, new(fileError)) {
			return true, nil // the next backup sees what is wrong with it
		}
		if err != nil || frames == nil {
			return true, err
		}
		if sig == "" {
			sig = s
		}
		if p.Packed() || p.Size < packThreshold || p.ZBest || pw.has(p.ID) {
			continue
		}
		if ok, err := b.more(ctx); !ok || err != nil {
			return false, err
		}
		np, data, err := b.rewrite(ext, sig, &p, frames)
		if err != nil {
			return false, err
		}
		if np == nil {
			continue
		}
		if np.Size < packThreshold {
			pw.add(p, np, data)
			continue
		}
		if err := b.st.Put(ctx, meta.PartName(np.ID), bytes.NewReader(data), np.Size); err != nil {
			return false, err
		}
		if err := b.replace(&p, np); err != nil {
			return false, err
		}
		b.say(evUpkeep, path, "a part compressed again: %s to %s", fmtSize(p.Size), fmtSize(np.Size))
		if err := b.maybeCheckpoint(ctx); err != nil {
			return false, err
		}
	}
	return true, nil
}

// replace records a part compressed again in the place of the old one,
// whose object goes after the next save, or whose bytes in its pack are
// freed space.
func (b *backup) replace(old, np *db.Part) error {
	if err := b.d.ReplacePart(old, np); err != nil {
		return err
	}
	b.dict.remove(old)
	b.dict.add(np)
	b.space.used += np.Size - old.Size
	b.upkeep.recompressed++
	b.upkeep.recompressedBytes += old.Size - np.Size
	if !old.Packed() {
		b.later(meta.PartName(old.ID))
	}
	return nil
}

// packWriter gathers parts into a pack: parts that move in as they are,
// and parts compressed again that replace their old ones.
type packWriter struct {
	b       *backup
	buf     bytes.Buffer
	entries []packEntry
}

type packEntry struct {
	old db.Part  // the part as the database has it
	np  *db.Part // what replaces it, nil when it moves as it is
}

func (pw *packWriter) empty() bool { return len(pw.entries) == 0 }
func (pw *packWriter) full() bool  { return int64(pw.buf.Len()) >= packTarget }

// has tells whether a part is waiting in the pack to be replaced.
func (pw *packWriter) has(id [32]byte) bool {
	for _, e := range pw.entries {
		if e.old.ID == id {
			return true
		}
	}
	return false
}

// add puts the bytes of a part into the pack: those of old when np is
// nil, else those of np.
func (pw *packWriter) add(old db.Part, np *db.Part, data []byte) {
	pw.entries = append(pw.entries, packEntry{old, np})
	pw.buf.Write(data)
}

// write sends the pack and records it, and starts a new one; nothing
// when it is empty. replaced is the pack whose parts it takes over,
// for a compaction.
func (pw *packWriter) write(ctx context.Context, replaced *[32]byte) (db.Pack, error) {
	if pw.empty() {
		return db.Pack{}, nil
	}
	b := pw.b
	ids := make([][32]byte, len(pw.entries))
	for i, e := range pw.entries {
		ids[i] = e.old.ID
		if e.np != nil {
			ids[i] = e.np.ID
		}
	}
	k := db.Pack{ID: db.PackOf(ids), Size: int64(pw.buf.Len())}
	if err := b.st.Put(ctx, meta.PackName(k.ID), bytes.NewReader(pw.buf.Bytes()), k.Size); err != nil {
		return k, err
	}
	var moved []db.Part
	var offset int64
	for _, e := range pw.entries {
		p := e.old
		if e.np != nil {
			p = *e.np
		}
		p.Pack, p.PackOffset = k.ID, offset
		offset += p.Size
		if e.np != nil {
			*e.np = p
			continue
		}
		moved = append(moved, p)
		if !e.old.Packed() {
			b.later(meta.PartName(e.old.ID))
			b.upkeep.moved++
		}
	}
	if err := b.d.AddPack(k, moved, replaced); err != nil {
		return k, err
	}
	var again int
	var saved int64
	for _, e := range pw.entries {
		if e.np != nil {
			if err := b.replace(&e.old, e.np); err != nil {
				return k, err
			}
			if !e.old.Packed() {
				b.upkeep.moved++
			}
			again++
			saved += e.old.Size - e.np.Size
		}
	}
	if replaced == nil {
		b.upkeep.packs++
		msg := fmt.Sprintf("pack %x written: %d parts, %s", k.ID[:6], len(pw.entries), fmtSize(k.Size))
		if again > 0 {
			msg += fmt.Sprintf("; %d of them compressed again, %s saved", again, fmtSize(saved))
		}
		b.say(evUpkeep, "", "%s", msg)
	}
	pw.entries = pw.entries[:0]
	pw.buf.Reset()
	return k, nil
}
