package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// ReplicateOptions are the options of Replicate.
type ReplicateOptions struct {
	To    string // the destination; the config's replica.storage when empty
	Limit string // its size limit; replica.space_limit when empty
}

// Replicate makes another storage hold the most valuable whole groups of
// parts that fit its limit, with meta and the newest dump (spec, section
// 10): a storage restore works from, where the versions whose groups did
// not fit are incomplete. No keys are needed.
func Replicate(ctx context.Context, env *Env, opts ReplicateOptions) error {
	s, err := newSession(ctx, env)
	if err != nil {
		return err
	}
	if err := s.keysFromMeta(); err != nil {
		return err
	}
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
	flock, err := s.lockLocal()
	if err != nil {
		return err
	}
	defer flock.Close()
	dumps, err := s.dumps(ctx)
	if err != nil {
		return err
	}
	if len(dumps) == 0 {
		return fmt.Errorf("storage %s holds no backups", s.cfg.Storage)
	}
	latest := dumps[len(dumps)-1]
	d, err := s.loadDB(ctx, dumps)
	if err != nil {
		return err
	}
	defer func() {
		d.Close()
		if err := s.keepCopy(latest); err != nil {
			env.errorf("keep a local copy of the database: %v\n", err)
		}
	}()

	// What the replica holds.
	objs, err := dst.List(ctx, "")
	if err != nil {
		return err
	}
	have := map[[32]byte]int64{}
	var oldDumps []string
	for _, o := range objs {
		if id, ok := meta.ParsePartName(o.Name); ok {
			have[id] = o.Size
		} else if n, ok := meta.ParseDBName(o.Name); ok && n != latest.n {
			oldDumps = append(oldDumps, o.Name)
		}
	}

	// What it should hold: groups by ascending group_seq while they fit.
	var parts []db.Part
	err = d.ForEachPart(func(p *db.Part) error {
		if p.GroupSeq > 0 {
			parts = append(parts, db.Part{ID: p.ID, Size: p.Size, GroupSeq: p.GroupSeq})
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.SortFunc(parts, func(a, b db.Part) int {
		if a.GroupSeq != b.GroupSeq {
			return cmp.Compare(a.GroupSeq, b.GroupSeq)
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	budget := limit - latest.size - int64(len(s.metaRaw))
	taken, groups, total := 0, 0, 0
	var size int64
	for i := 0; i < len(parts); {
		j := i
		var groupSize int64
		for j < len(parts) && parts[j].GroupSeq == parts[i].GroupSeq {
			groupSize += parts[j].Size
			j++
		}
		total++
		if limit > 0 && size+groupSize > budget {
			break
		}
		size += groupSize
		taken, groups = j, groups+1
		i = j
	}
	want := parts[:taken]

	// Copy what is missing, then the dump and meta, then delete the rest.
	copied, copiedBytes := 0, int64(0)
	for _, p := range want {
		if have[p.ID] == p.Size {
			continue
		}
		if err := copyObject(ctx, s.st, dst, meta.PartName(p.ID), p.Size); err != nil {
			return err
		}
		copied++
		copiedBytes += p.Size
	}
	if err := copyObject(ctx, s.st, dst, meta.DBName(latest.n), latest.size); err != nil {
		return err
	}
	if err := dst.Put(ctx, meta.MetaName, bytes.NewReader(s.metaRaw), int64(len(s.metaRaw))); err != nil {
		return err
	}
	for _, name := range oldDumps {
		if err := dst.Delete(ctx, name); err != nil {
			return err
		}
	}
	wanted := map[[32]byte]bool{}
	for _, p := range want {
		wanted[p.ID] = true
	}
	deleted := 0
	for id := range have {
		if !wanted[id] {
			if err := dst.Delete(ctx, meta.PartName(id)); err != nil {
				return err
			}
			deleted++
		}
	}
	env.printf("Replica %s: %d of %d groups, %d parts, %s; copied %d parts, %s; deleted %d parts and %d old dumps\n",
		to, groups, total, len(want), fmtSize(size), copied, fmtSize(copiedBytes), deleted, len(oldDumps))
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
