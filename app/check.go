package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/part"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// CheckOptions are the options of Check.
type CheckOptions struct {
	Deep bool // read every part and check its frames against the database
}

// Check compares the storage with its database (spec, section 10) and
// reports what does not match. It needs no keys: without them the dumps
// are verified by the key meta names and files are named by their ids.
// Nothing is repaired here: backup cleans stray objects and drops the
// versions whose parts are lost.
func Check(ctx context.Context, env *Env, opts CheckOptions) error {
	s, err := newSession(ctx, env)
	if err != nil {
		return err
	}
	if err := s.keysFromMeta(); err != nil {
		return err
	}
	flock, err := s.lockLocal()
	if err != nil {
		return err
	}
	defer flock.Close()
	c := &checker{session: s}
	objs, err := listAll(ctx, s.st)
	if err != nil {
		return err
	}
	var dumps []dump
	deltas := 0
	parts := map[[32]byte]int64{}
	packs := map[[32]byte]int64{}
	for _, o := range objs {
		switch {
		case o.Name == meta.MetaName:
		case o.Name == meta.LockName:
			c.lock(ctx, o)
		case strings.HasPrefix(o.Name, meta.DBPrefix):
			if n, ok := meta.ParseDBName(o.Name); ok {
				dumps = append(dumps, dump{n, o.Size})
			} else if _, _, _, ok := meta.ParseDeltaName(o.Name); ok {
				deltas++
			} else {
				c.problem("stray object", o.Name)
			}
		case strings.HasPrefix(o.Name, meta.PartPrefix):
			if id, ok := meta.ParsePartName(o.Name); ok {
				parts[id] = o.Size
			} else if id, ok := meta.ParsePackName(o.Name); ok {
				packs[id] = o.Size
			} else {
				c.problem("stray object", o.Name)
			}
		default:
			c.problem("stray object", o.Name)
		}
	}
	slices.SortFunc(dumps, func(a, b dump) int { return int(a.n - b.n) })
	env.printf("Storage %s: %d objects, %d parts, %d packs of small parts, %d database dumps and %d deltas\n", s.cfg.Storage, len(objs), len(parts), len(packs), len(dumps), deltas)
	if len(dumps)+deltas == 0 {
		if len(parts)+len(packs) > 0 {
			c.problem("parts without a database", fmt.Sprintf("%d objects", len(parts)+len(packs)))
		}
		return c.verdict()
	}
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	if len(st.stale) > 0 {
		env.printf("%d deltas of the database on an older dump, which the next backup deletes: a save cut short\n", len(st.stale))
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
	if err := c.parts(ctx, d, parts, packs, opts.Deep); err != nil {
		return err
	}
	return c.verdict()
}

// listAll lists every object of the storage: the parts at once, by the
// prefixes of the reconcile in backup, and the rest by directories, so
// that a stray object is found wherever it is at the cost of a few more
// listings. A storage that does not list by directories is listed whole
// in one go.
func listAll(ctx context.Context, st storage.Backend) ([]storage.Object, error) {
	dl, ok := st.(storage.DirLister)
	if !ok {
		return st.List(ctx, "")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var parts []storage.Object
	partsErr := make(chan error, 1)
	go func() {
		var err error
		if parts, err = listParts(ctx, st, func(int) {}); err != nil {
			cancel()
		}
		partsErr <- err
	}()
	rest, err := listOutsideParts(ctx, st, dl)
	if err != nil {
		cancel()
	}
	if perr := <-partsErr; err == nil || errors.Is(err, context.Canceled) && perr != nil {
		err = perr
	}
	if err != nil {
		return nil, err
	}
	all := append(rest, parts...)
	slices.SortFunc(all, func(a, b storage.Object) int { return strings.Compare(a.Name, b.Name) })
	return all, nil
}

// listOutsideParts lists what listParts does not: a level at a time down
// to parts/, whose directories outside its prefixes are listed whole, as
// are the other directories.
func listOutsideParts(ctx context.Context, st storage.Backend, dl storage.DirLister) ([]storage.Object, error) {
	var out []storage.Object
	for _, level := range []string{"", meta.PartPrefix} {
		objs, dirs, err := dl.ListDir(ctx, level)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			if !inPartPrefixes(o.Name) {
				out = append(out, o)
			}
		}
		for _, d := range dirs {
			if d == meta.PartPrefix || inPartPrefixes(d) {
				continue
			}
			objs, err := st.List(ctx, d)
			if err != nil {
				return nil, err
			}
			out = append(out, objs...)
		}
	}
	return out, nil
}

// inPartPrefixes tells whether listParts lists a name: one under a
// prefix of meta.PartListPrefixes.
func inPartPrefixes(name string) bool {
	for _, p := range meta.PartListPrefixes() {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

type checker struct {
	*session
	problems map[string][]string // by kind, in the order found
	kinds    []string
}

func (c *checker) problem(kind, what string) {
	if c.problems == nil {
		c.problems = map[string][]string{}
	}
	if _, ok := c.problems[kind]; !ok {
		c.kinds = append(c.kinds, kind)
	}
	c.problems[kind] = append(c.problems[kind], what)
}

func (c *checker) lock(ctx context.Context, o storage.Object) {
	data, err := readSmall(ctx, c.st, o.Name)
	if err != nil {
		c.problem("lock", err.Error())
		return
	}
	l, err := meta.DecodeLock(data)
	if err != nil {
		c.problem("lock", err.Error())
		return
	}
	if l.Expired(time.Now()) {
		c.problem("stale lock", fmt.Sprintf("host %q since %s", l.Host, l.Started))
	} else {
		c.env.printf("Locked by host %q since %s: a backup is running\n", l.Host, l.Started)
	}
}

// parts compares the parts of the database with the objects: every
// record needs an object of its size, or a pack of its size, every object
// a record. The versions of lost parts are incomplete. Deep reads every
// object and checks its frames against the record.
func (c *checker) parts(ctx context.Context, d *db.DB, have, packs map[[32]byte]int64, deep bool) error {
	known, err := d.Packs()
	if err != nil {
		return err
	}
	lostPacks := map[[32]byte]bool{}
	for _, k := range known {
		size, ok := packs[k.ID]
		delete(packs, k.ID)
		switch {
		case !ok:
			c.problem("pack missing from the storage", fmt.Sprintf("%x", k.ID))
			lostPacks[k.ID] = true
		case size != k.Size:
			c.problem("pack of the wrong size", fmt.Sprintf("%x: %d bytes in the storage, %d in the database", k.ID, size, k.Size))
			lostPacks[k.ID] = true
		}
	}
	for id := range packs {
		c.problem("object without a record", meta.PackName(id))
	}
	var lost, present []db.Part
	err = d.ForEachPart(func(p *db.Part) error {
		if p.Packed() {
			if lostPacks[p.Pack] {
				lost = append(lost, *p)
			} else {
				present = append(present, *p)
			}
			return nil
		}
		size, ok := have[p.ID]
		delete(have, p.ID)
		switch {
		case !ok:
			c.problem("part missing from the storage", fmt.Sprintf("%x", p.ID))
			lost = append(lost, *p)
		case size != p.Size:
			c.problem("part of the wrong size", fmt.Sprintf("%x: %d bytes in the storage, %d in the database", p.ID, size, p.Size))
			lost = append(lost, *p)
		default:
			present = append(present, *p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for id := range have {
		c.problem("object without a record", meta.PartName(id))
	}
	seen := map[int64]bool{}
	for _, p := range lost {
		versions, err := d.VersionsWithPart(p.ID)
		if err != nil {
			return err
		}
		for _, vid := range versions {
			if seen[vid] {
				continue
			}
			seen[vid] = true
			v, _, err := d.VersionByID(vid)
			if err != nil {
				return err
			}
			path, err := c.pathOf(d, v.FileID)
			if err != nil {
				return err
			}
			c.problem("incomplete version", fmt.Sprintf("%s in backups %d-%d", path, v.FirstN, v.LastN))
		}
	}
	if !deep {
		return nil
	}
	c.env.printf("Reading %d parts...\n", len(present))
	// The parts of a pack one after another, read with one request.
	slices.SortFunc(present, func(a, b db.Part) int {
		return cmp.Or(bytes.Compare(a.Pack[:], b.Pack[:]), cmp.Compare(a.PackOffset, b.PackOffset))
	})
	var pack []byte
	var packID [32]byte
	for i := range present {
		p := &present[i]
		if !p.Packed() {
			r, err := readPart(ctx, c.st, p)
			if err != nil {
				return err
			}
			data, err := io.ReadAll(r)
			r.Close()
			if err != nil {
				return err
			}
			c.deep(p, data)
			continue
		}
		if pack == nil || packID != p.Pack {
			r, err := c.st.Get(ctx, meta.PackName(p.Pack), 0, -1)
			if err != nil {
				return err
			}
			pack, err = io.ReadAll(r)
			r.Close()
			if err != nil {
				return err
			}
			packID = p.Pack
		}
		if p.PackOffset+p.Size > int64(len(pack)) {
			c.problem("part beyond the end of its pack", fmt.Sprintf("%x at %d in pack %x of %d bytes", p.ID, p.PackOffset, p.Pack, len(pack)))
			continue
		}
		c.deep(p, pack[p.PackOffset:p.PackOffset+p.Size])
	}
	return nil
}

// deep checks that the bytes of a part are frames of the record's, which
// needs no key: the id is a hash of the ciphertext.
func (c *checker) deep(p *db.Part, data []byte) {
	frames, err := part.Scan(bytes.NewReader(data))
	if err != nil {
		c.problem("part that does not parse", fmt.Sprintf("%x: %v", p.ID, err))
		return
	}
	if len(frames) != len(p.Frames) {
		c.problem("part with the wrong frames", fmt.Sprintf("%x: %d frames in the storage, %d in the database", p.ID, len(frames), len(p.Frames)))
		return
	}
	for i, f := range frames {
		if f.CipherHash != p.Frames[i].CipherHash || f.BodyLen != p.Frames[i].BodyLen {
			c.problem("part with the wrong frames", fmt.Sprintf("%x: frame %d differs", p.ID, i))
			return
		}
	}
}

// verdict prints the problems, a few of each kind, and fails when there
// are any.
func (c *checker) verdict() error {
	if len(c.kinds) == 0 {
		c.env.printf("No problems found\n")
		return nil
	}
	const show = 10
	total := 0
	for _, kind := range c.kinds {
		items := c.problems[kind]
		total += len(items)
		c.env.printf("%s: %d\n", kind, len(items))
		for i, item := range items {
			if i == show {
				c.env.printf("  ... and %d more\n", len(items)-show)
				break
			}
			c.env.printf("  %s\n", item)
		}
	}
	return fmt.Errorf("%d problems found", total)
}
