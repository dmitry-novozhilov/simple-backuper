package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// ReplicateOptions are the options of Replicate.
type ReplicateOptions struct {
	To    string // the destination; the config's replica.storage when empty
	Limit string // its size limit; replica.space_limit when empty

	prog *progress // tests: what the display would read
}

// Replicate makes another storage hold the most valuable whole groups of
// parts that fit its limit, with meta and the newest dump (spec, section
// 10): a storage restore works from, where the versions whose groups did
// not fit are incomplete. No keys are needed.
func Replicate(ctx context.Context, env *Env, opts ReplicateOptions) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s, err := newSession(ctx, env)
	if err != nil {
		return err
	}
	if err := s.keysFromMeta(); err != nil {
		return err
	}
	err = s.replicate(ctx, cancel, opts)
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("interrupted: %w; replicate again to finish", err)
	}
	return err
}

// replicate copies the selected groups without an interactive screen.
func (s *session) replicate(ctx context.Context, cancel context.CancelFunc, opts ReplicateOptions) error {
	var err error
	to, limit := opts.To, s.cfg.Replica.SpaceLimit
	if to == "" {
		to = s.cfg.Replica.Storage
	}
	if to == "" {
		return errors.New("no destination: give --to or set replica.storage in the config")
	}
	if opts.Limit != "" {
		if limit, err = config.ParseSize(opts.Limit); err != nil {
			return err
		}
	}
	dst, err := config.OpenStorageSpec(to, s.cfg.Replica.S3)
	if err != nil {
		return err
	}
	prog := opts.prog
	if prog == nil {
		prog = newProgress()
	}
	disp, err := s.show(false, prog, cancel, "replicate", s.cfg.Storage, to)
	if err != nil {
		return err
	}
	defer disp.stop()
	env := s.env
	flock, err := s.lockLocal()
	if err != nil {
		return err
	}
	defer flock.Close()
	s.setPhase("loading the database")
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	if st.empty() {
		return fmt.Errorf(i18n.T("storage %s holds no backups"), s.cfg.Storage)
	}
	// The database goes as the storage holds it: the newest dump and its
	// deltas, signed objects that only the host could sign anew.
	type dbObject struct {
		name string
		size int64
	}
	var chain []dbObject
	if newest := st.newest(); newest.n > 0 {
		chain = append(chain, dbObject{meta.DBName(newest.n), newest.size})
	}
	for _, dl := range st.deltas {
		chain = append(chain, dbObject{dl.name, dl.size})
	}
	var chainSize int64
	inChain := map[string]bool{}
	for _, o := range chain {
		chainSize += o.size
		inChain[o.name] = true
	}
	d, err := s.loadDB(ctx, st)
	if err != nil {
		return err
	}
	defer func() {
		d.Close()
		if err := s.keepCopy(); err != nil {
			env.errorf("keep a local copy of the database: %v\n", err)
		}
	}()

	// What the replica holds.
	s.setPhase("listing the replica")
	objs, err := dst.List(ctx, "")
	if err != nil {
		return err
	}
	have := map[[32]byte]int64{}      // parts that are objects of their own
	havePacks := map[[32]byte]int64{} // packs of small parts
	var oldDumps []string
	for _, o := range objs {
		if id, ok := meta.ParsePartName(o.Name); ok {
			have[id] = o.Size
		} else if id, ok := meta.ParsePackName(o.Name); ok {
			havePacks[id] = o.Size
		} else if strings.HasPrefix(o.Name, meta.DBPrefix) && !inChain[o.Name] {
			oldDumps = append(oldDumps, o.Name)
		}
	}

	// What it should hold: groups by ascending group_seq while they fit.
	// The replica gets the database as it is, so a part in a pack comes
	// with the whole pack, and the pack counts whole, once.
	var parts []db.Part
	err = d.ForEachPart(func(p *db.Part) error {
		if p.GroupSeq > 0 {
			parts = append(parts, db.Part{ID: p.ID, Size: p.Size, GroupSeq: p.GroupSeq, Pack: p.Pack})
		}
		return nil
	})
	if err != nil {
		return err
	}
	known, err := d.Packs()
	if err != nil {
		return err
	}
	packSize := map[[32]byte]int64{}
	for _, k := range known {
		packSize[k.ID] = k.Size
	}
	wantPacks := map[[32]byte]bool{}
	slices.SortFunc(parts, func(a, b db.Part) int {
		if a.GroupSeq != b.GroupSeq {
			return cmp.Compare(a.GroupSeq, b.GroupSeq)
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	budget := limit - chainSize - int64(len(s.metaRaw))
	taken, groups, total := 0, 0, 0
	var size int64
	for i := 0; i < len(parts); {
		j := i
		var groupSize int64
		newPacks := map[[32]byte]bool{}
		for j < len(parts) && parts[j].GroupSeq == parts[i].GroupSeq {
			if p := &parts[j]; !p.Packed() {
				groupSize += p.Size
			} else if !wantPacks[p.Pack] && !newPacks[p.Pack] {
				newPacks[p.Pack] = true
				groupSize += packSize[p.Pack]
			}
			j++
		}
		total++
		if limit > 0 && size+groupSize > budget {
			break
		}
		size += groupSize
		for id := range newPacks {
			wantPacks[id] = true
		}
		taken, groups = j, groups+1
		i = j
	}
	want := parts[:taken]

	// Copy what is missing, then the dump and meta, then delete the rest.
	type object struct {
		name string
		size int64
	}
	var copies []object
	copied, copiedPacks, copiedBytes := 0, 0, int64(0)
	for _, p := range want {
		if p.Packed() || have[p.ID] == p.Size {
			continue
		}
		copies = append(copies, object{meta.PartName(p.ID), p.Size})
		copied++
		copiedBytes += p.Size
	}
	for id := range wantPacks {
		if havePacks[id] == packSize[id] {
			continue
		}
		copies = append(copies, object{meta.PackName(id), packSize[id]})
		copiedPacks++
		copiedBytes += packSize[id]
	}
	prog.taskStage("copying", "objects", int64(len(copies)), copiedBytes)
	prog.taskFigure("copied", 0, false)
	err = inParallel(ctx, len(copies), listWorkers, func(ctx context.Context, i int) error {
		o := copies[i]
		prog.taskAt(o.name)
		if err := copyObject(ctx, s.st, dst, o.name, o.size); err != nil {
			return err
		}
		prog.taskFigure("copied", 1, false)
		prog.taskItem(o.size)
		return nil
	})
	if err != nil {
		return err
	}
	s.setPhase("copying the database")
	for _, o := range chain {
		if err := copyObject(ctx, s.st, dst, o.name, o.size); err != nil {
			return err
		}
	}
	if err := dst.Put(ctx, meta.MetaName, bytes.NewReader(s.metaRaw), int64(len(s.metaRaw))); err != nil {
		return err
	}
	wanted := map[[32]byte]bool{}
	for _, p := range want {
		wanted[p.ID] = true
	}
	deletes := oldDumps
	deleted, deletedPacks := 0, 0
	for id := range have {
		if !wanted[id] {
			deletes = append(deletes, meta.PartName(id))
			deleted++
		}
	}
	for id := range havePacks {
		if !wantPacks[id] {
			deletes = append(deletes, meta.PackName(id))
			deletedPacks++
		}
	}
	prog.taskStage("deleting what the replica no longer needs", "objects", int64(len(deletes)), 0)
	err = inParallel(ctx, len(deletes), listWorkers, func(ctx context.Context, i int) error {
		if err := dst.Delete(ctx, deletes[i]); err != nil {
			return err
		}
		prog.taskFigure("deleted", 1, false)
		prog.taskItem(0)
		return nil
	})
	if err != nil {
		return err
	}
	packed := 0
	for _, p := range want {
		if p.Packed() {
			packed++
		}
	}
	disp.stop()
	env.printf("Replica %s: %d of %d groups, %d parts, %d of them small in %d packs, %s; copied %d parts and %d packs, %s; deleted %d parts, %d packs and %d old dumps\n",
		to, groups, total, len(want), packed, len(wantPacks), fmtSize(size), copied, copiedPacks, fmtSize(copiedBytes), deleted, deletedPacks, len(oldDumps))
	if groups < total {
		env.printf("The limit of %s leaves out %d groups\n", fmtSize(limit), total-groups)
	}
	return nil
}

// copyObject streams an object from one storage to another.
func copyObject(ctx context.Context, src, dst storage.Backend, name string, size int64) error {
	r, err := src.Get(ctx, name, 0, -1)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := dst.Put(ctx, name, r, size); err != nil {
		return fmt.Errorf("copy %s: %w", name, err)
	}
	return nil
}

// inParallel calls f for items 0..n-1, workers at a time, and returns the
// first error, after which no more are started and the context of those
// running is canceled.
func inParallel(ctx context.Context, n, workers int, f func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	next := make(chan int)
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	for range min(workers, n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				if err := f(ctx, i); err != nil {
					once.Do(func() {
						first = err
						cancel()
					})
				}
			}
		}()
	}
feed:
	for i := range n {
		if pausePoint(ctx) != nil {
			break
		}
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if first == nil {
		first = ctx.Err() // the caller's, canceled
	}
	return first
}
