package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/part"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// CheckOptions are the options of Check.
type CheckOptions struct {
	Deep    bool    // read every part and check its frames against the database
	Decrypt bool    // as Deep, and decrypt every frame by the password
	Sample  float64 // percent of the bytes of the parts for Deep to read, 0 for all
	Disk    bool    // also compare the local files selected by the config
	Backup  string  // with Disk, name or number; empty means newest finished
	TUI     bool    // show the progress on a full screen instead of a status line

	prog *progress // tests: what the display would read
}

// Check compares the storage with its database (spec, section 10) and
// reports what does not match. The storage check can run without keys:
// dumps are verified by the key meta names and files are named by id.
// Decrypt asks for the password and reads the parts the way restore
// would. Disk uses the host key to compare the configured paths on disk
// with a finished backup. Nothing is repaired here.
func Check(ctx context.Context, env *Env, opts CheckOptions) error {
	if opts.Decrypt {
		opts.Deep = true
	}
	if opts.Sample < 0 || opts.Sample > 100 {
		return fmt.Errorf("sample of %v%%: want more than 0 and at most 100", opts.Sample)
	}
	if opts.Sample > 0 && !opts.Deep {
		return errors.New("--sample is a share of the parts to read: it needs --deep or --decrypt")
	}
	if opts.Backup != "" && !opts.Disk {
		return errors.New("check --backup needs --disk")
	}
	if opts.Decrypt {
		if err := canShow(env, opts.TUI); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s, err := newSession(ctx, env)
	if err != nil {
		return err
	}
	var secrets *crypt.Secrets
	switch {
	case opts.Decrypt:
		secrets, err = s.keysFromPassword("Password: ")
	case opts.Disk:
		if !s.cfg.HasKeys {
			return errors.New("--disk needs the keys in the config: run init or connect, or use --decrypt")
		}
		err = s.keysFromConfig()
	default:
		err = s.keysFromMeta()
	}
	if err != nil {
		return err
	}
	prog := opts.prog
	if prog == nil {
		prog = newProgress()
	}
	ctx = prog.enablePause(ctx, opts.TUI)
	title := "check"
	switch {
	case opts.Decrypt:
		title = "check with decryption"
	case opts.Deep:
		title = "deep check"
	}
	if opts.sampled() {
		title += fmt.Sprintf(" of %s%%", fmtPercent(opts.Sample))
	}
	if opts.Disk {
		title += " against disk"
	}
	disp, err := s.show(opts.TUI, prog, cancel, title, s.cfg.Storage, "")
	if err != nil {
		return err
	}
	defer disp.stop()
	env = s.env
	flock, err := s.lockLocal()
	if err != nil {
		return err
	}
	defer flock.Close()
	c := &checker{session: s, opts: opts, prog: prog, disp: disp}
	prog.taskFigure("problems", 0, true)
	s.setPhase("listing the storage")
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
	c.note("Storage %s: %d objects, %d parts, %d packs of small parts, %d database dumps and %d deltas\n", s.cfg.Storage, len(objs), len(parts), len(packs), len(dumps), deltas)
	if len(dumps)+deltas == 0 {
		if len(parts)+len(packs) > 0 {
			c.problem("parts without a database", fmt.Sprintf("%d objects", len(parts)+len(packs)))
		}
		if opts.Disk {
			c.problem("no backup to compare with disk", "there are no backups yet")
		}
		return c.verdict()
	}
	s.setPhase("loading the database")
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	if len(st.stale) > 0 {
		c.note("%d deltas of the database on an older dump, which the next backup deletes: a save cut short\n", len(st.stale))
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
	if opts.Decrypt {
		c.keys = newPartKeys(secrets, d)
	}
	var backup db.Backup
	if opts.Disk {
		backup, err = findBackup(d, opts.Backup)
		if err != nil {
			return err
		}
		if backup.Finished == "" {
			return fmt.Errorf("cannot check backup %d %q against disk: it is unfinished", backup.N, backup.Name)
		}
	}
	s.setPhase("comparing the database with the storage")
	if err := c.parts(ctx, d, parts, packs); err != nil {
		if ctx.Err() != nil {
			if c.round != nil && c.round.moved {
				return errors.New("interrupted; the next check with --sample goes on from where this one stopped")
			}
			return errors.New("interrupted")
		}
		return err
	}
	if opts.Disk {
		if err := c.compareDisk(ctx, d, backup); err != nil {
			if ctx.Err() != nil {
				return errors.New("interrupted")
			}
			return err
		}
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
	opts                                         CheckOptions
	keys                                         *partKeys // with Decrypt
	round                                        *round    // with a sample
	prog                                         *progress
	disp                                         *display
	problems, diskUnclear, diskDuring, diskLater checkFindings
	notes                                        []string // printed with the verdict, after the display
}

// note says something that is not a problem, with the verdict.
func (c *checker) note(format string, args ...any) {
	c.notes = append(c.notes, fmt.Sprintf(format, args...))
}

func (c *checker) problem(kind, what string) {
	c.prog.taskFigure("problems", 1, true)
	c.problems.add(kind, what)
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
		c.note("Locked by host %q since %s: a backup is running\n", l.Host, l.Started)
	}
}

// parts compares the parts of the database with the objects: every
// record needs an object of its size, or a pack of its size, every object
// a record. The versions of lost parts are incomplete. Deep then reads
// the objects.
func (c *checker) parts(ctx context.Context, d *db.DB, have, packs map[[32]byte]int64) error {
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
		if err := pausePoint(ctx); err != nil {
			return err
		}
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
	if !c.opts.Deep {
		return nil
	}
	return c.read(ctx, present, known)
}

// object is an object of the storage with the parts it holds: a part of
// its own, or a pack.
type object struct {
	id    [32]byte
	name  string
	size  int64
	parts []*db.Part
}

// objectID is the id of the object a part lies in.
func objectID(p *db.Part) *[32]byte {
	if p.Packed() {
		return &p.Pack
	}
	return &p.ID
}

// read reads the objects of the parts whole, each once: a pack for all
// its parts. They are fetched ahead, fetchWorkers at a time, and checked
// in the order of their ids: the frames against the record, and with
// Decrypt what they decrypt to. A sample reads the objects next after
// those of the sample before, up to its share of the bytes.
func (c *checker) read(ctx context.Context, present []db.Part, known []db.Pack) error {
	slices.SortFunc(present, func(a, b db.Part) int {
		return cmp.Or(bytes.Compare(objectID(&a)[:], objectID(&b)[:]), cmp.Compare(a.PackOffset, b.PackOffset), bytes.Compare(a.ID[:], b.ID[:]))
	})
	packSize := map[[32]byte]int64{}
	for _, k := range known {
		packSize[k.ID] = k.Size
	}
	var objects []object
	var total int64
	for i := range present {
		p := &present[i]
		name, size := meta.PartName(p.ID), p.Size
		if p.Packed() {
			name, size = meta.PackName(p.Pack), packSize[p.Pack]
		}
		if n := len(objects); n == 0 || objects[n-1].name != name {
			objects = append(objects, object{id: *objectID(p), name: name, size: size})
			total += size
		}
		o := &objects[len(objects)-1]
		o.parts = append(o.parts, p)
	}
	first, n, bytesToRead := 0, len(objects), total
	if c.opts.sampled() && len(objects) > 0 {
		c.round = loadRound(c.roundPath(), time.Now())
		defer func() {
			if err := c.round.save(); err != nil {
				c.env.errorf("remember where the sample stopped: %v\n", err)
			}
		}()
		first, n, bytesToRead = c.round.pick(objects, total, c.opts.Sample)
	}
	f := newFetcher(ctx, c.st)
	defer f.close()
	for k := range n {
		o := &objects[(first+k)%len(objects)]
		f.need(int64(k), o.name, o.size)
	}
	f.start()
	stage, did := "reading", "Read"
	if c.opts.Decrypt {
		stage, did = "reading and decrypting", "Read and decrypted"
	}
	c.prog.taskStage(stage, "objects", int64(n), bytesToRead)
	nparts := 0
	for k := range n {
		i := (first + k) % len(objects)
		if err := pausePoint(ctx); err != nil {
			return err
		}
		o := &objects[i]
		c.prog.taskAt(o.name)
		data, _, err := f.get(o.name)
		if err != nil {
			return fmt.Errorf("read %s: %w", o.name, err)
		}
		for _, p := range o.parts {
			raw := data
			if p.Packed() {
				if p.PackOffset+p.Size > int64(len(data)) {
					c.problem("part beyond the end of its pack", fmt.Sprintf("%x at %d in pack %x of %d bytes", p.ID, p.PackOffset, p.Pack, len(data)))
					continue
				}
				raw = data[p.PackOffset : p.PackOffset+p.Size]
			}
			if c.opts.Decrypt {
				c.decrypt(p, raw)
			} else {
				c.deep(p, raw)
			}
		}
		nparts += len(o.parts)
		f.release(int64(k))
		c.prog.taskItem(o.size)
		if c.round != nil {
			c.round.read(o, i == len(objects)-1, time.Now())
		}
	}
	if c.round == nil {
		c.note("%s %d parts in %d objects, %s\n", did, len(present), len(objects), fmtSize(total))
		return nil
	}
	c.note("%s %d of %d parts in %d of %d objects, %s of %s\n", did, nparts, len(present), n, len(objects), fmtSize(bytesToRead), fmtSize(total))
	if !c.round.full.IsZero() {
		c.note("The checks with --sample have read every part of the storage since %s\n", c.round.full.Format(timeLayout))
	}
	if done := c.round.done(objects); done > 0 {
		c.note("The round of checks with --sample since %s has read %s%% of the storage\n", c.round.Since.Format(timeLayout), fmtPercent(100*float64(done)/float64(total)))
	}
	return nil
}

// sampled tells whether the deep check reads a share of the parts.
func (o CheckOptions) sampled() bool { return o.Deep && o.Sample > 0 && o.Sample < 100 }

func fmtPercent(p float64) string { return strconv.FormatFloat(p, 'g', 3, 64) }

// timeLayout is how a time is told: local, to the second.
const timeLayout = "2006-01-02 15:04:05"

// round is how far the checks with --sample have gone around the
// storage. The objects are read in the order of their ids, which are
// hashes: each sample goes on after the last object of the one before, to
// the end and from the beginning again, so that 100/N checks of N percent
// read every object, and one added on the way waits a round at most. It
// is kept in the config's directory, apart for --deep and for --decrypt.
type round struct {
	After string    `json:"after"` // id of the last object read, "" before the first of the round
	Since time.Time `json:"since"` // when the round started

	path  string
	moved bool
	full  time.Time // this check ended a round, which had started then
}

func (c *checker) roundPath() string {
	name := "sample-deep"
	if c.opts.Decrypt {
		name = "sample-decrypt"
	}
	return filepath.Join(c.workDir, name)
}

// loadRound reads the round kept at path, or starts one: also when the
// file does not read, which costs a round started over.
func loadRound(path string, now time.Time) *round {
	r := &round{path: path}
	if raw, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(raw, r) != nil {
			*r = round{path: path}
		}
	}
	if r.Since.IsZero() {
		r.After, r.Since = "", now
	}
	return r
}

// pick says what a sample of percent of the bytes reads: n objects from
// first, around the end. One object at the least.
func (r *round) pick(objects []object, total int64, percent float64) (first, n int, bytes int64) {
	first, _ = slices.BinarySearchFunc(objects, r.After, func(o object, after string) int {
		if hex.EncodeToString(o.id[:]) > after {
			return 0
		}
		return -1
	})
	if first == len(objects) {
		// What was after the last one read is gone: the round is over.
		r.over(time.Now())
		first = 0
	}
	want := int64(math.Ceil(float64(total) * percent / 100))
	for n < len(objects) && (n == 0 || bytes < want) {
		bytes += objects[(first+n)%len(objects)].size
		n++
	}
	return first, n, bytes
}

// read notes that o is read; last says it is the last of the round.
func (r *round) read(o *object, last bool, now time.Time) {
	r.After, r.moved = hex.EncodeToString(o.id[:]), true
	if last {
		r.over(now)
	}
}

func (r *round) over(now time.Time) {
	r.full, r.After, r.Since, r.moved = r.Since, "", now, true
}

// done is the bytes of the objects the round has read.
func (r *round) done(objects []object) (bytes int64) {
	for i := range objects {
		if hex.EncodeToString(objects[i].id[:]) > r.After {
			break
		}
		bytes += objects[i].size
	}
	return bytes
}

func (r *round) save() error {
	if !r.moved {
		return nil
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

// deep checks that the bytes of a part are frames of the record's, which
// needs no key: the id is a hash of the ciphertext. It tells whether
// they are.
func (c *checker) deep(p *db.Part, data []byte) bool {
	frames, err := part.Scan(bytes.NewReader(data))
	if err != nil {
		c.problem("part that does not parse", fmt.Sprintf("%x: %v", p.ID, err))
		return false
	}
	if len(frames) != len(p.Frames) {
		c.problem("part with the wrong frames", fmt.Sprintf("%x: %d frames in the storage, %d in the database", p.ID, len(frames), len(p.Frames)))
		return false
	}
	for i, f := range frames {
		if f.CipherHash != p.Frames[i].CipherHash || f.BodyLen != p.Frames[i].BodyLen {
			c.problem("part with the wrong frames", fmt.Sprintf("%x: frame %d differs", p.ID, i))
			return false
		}
	}
	return true
}

// decrypt checks a part the way restore reads it: the key of the part
// opens by the password, every frame passes its tag, decompresses and
// carries the keyed hash of the record. What is wrong with the bytes as
// they are stored is told as deep tells it.
func (c *checker) decrypt(p *db.Part, data []byte) {
	err := c.opens(p, data)
	if err == nil || !c.deep(p, data) {
		return
	}
	c.problem("part that does not decrypt", fmt.Sprintf("%x: %v", p.ID, err))
}

func (c *checker) opens(p *db.Part, data []byte) error {
	key, err := c.keys.of(p)
	if err != nil {
		return err
	}
	pr, err := part.NewReader(bytes.NewReader(data), key)
	if err != nil {
		return err
	}
	defer pr.Close()
	for i := 0; ; i++ {
		plain, f, err := pr.ReadFrame()
		if err == io.EOF {
			if i != len(p.Frames) {
				return fmt.Errorf("%d frames in the storage, %d in the database", i, len(p.Frames))
			}
			return nil
		}
		if err != nil {
			return err
		}
		if i >= len(p.Frames) || f.CipherHash != p.Frames[i].CipherHash || f.BodyLen != p.Frames[i].BodyLen {
			return fmt.Errorf("frame %d differs from the database", i)
		}
		if c.hk.MAC(plain) != p.Frames[i].MAC {
			return fmt.Errorf("frame %d decrypts to other content than the database says", i)
		}
	}
}

// checkFindings counts by kind and retains only the examples we print.
type checkFindings struct {
	total  int
	kinds  []string // order first seen
	groups map[string]*checkGroup
}

type checkGroup struct {
	count    int
	examples []string
}

func (f *checkFindings) add(kind, example string) {
	const show = 10
	group := f.groups[kind]
	if group == nil {
		if f.groups == nil {
			f.groups = make(map[string]*checkGroup)
		}
		group = new(checkGroup)
		f.groups[kind] = group
		f.kinds = append(f.kinds, kind)
	}
	f.total++
	group.count++
	if len(group.examples) < show {
		group.examples = append(group.examples, example)
	}
}

func (f *checkFindings) print(env *Env, title string) {
	if env.ReportTable != nil && f.total != 0 {
		rows := [][]string{{"Finding", "Count", "Example"}}
		for _, kind := range f.kinds {
			group := f.groups[kind]
			for i, example := range group.examples {
				row := []string{"", "", example}
				if i == 0 {
					row[0], row[1] = kind, strconv.Itoa(group.count)
				}
				rows = append(rows, row)
			}
		}
		env.ReportTable(title, rows)
		return
	}
	for _, kind := range f.kinds {
		group := f.groups[kind]
		env.printf("%s: %d\n", kind, group.count)
		for _, example := range group.examples {
			env.printf("  %s\n", example)
		}
		if more := group.count - len(group.examples); more > 0 {
			env.printf("  ... and %d more\n", more)
		}
	}
}

// verdict prints storage and read errors separately from differences
// with the live disk. Any finding still gives a failing exit status.
func (c *checker) verdict() error {
	c.disp.stop()
	for _, n := range c.notes {
		c.env.printf("%s", n)
	}
	c.problems.print(c.env, "Storage problems")
	differences := c.diskUnclear.total + c.diskDuring.total + c.diskLater.total
	if differences > 0 {
		c.env.printf("The backup walks a live tree; timestamps do not tell when each path was scanned.\n")
	}
	if c.diskUnclear.total > 0 {
		c.env.printf("Disk differences with unclear timing: %d\n", c.diskUnclear.total)
		c.diskUnclear.print(c.env, "Disk differences (timing unclear)")
	}
	if c.diskDuring.total > 0 {
		c.env.printf("Likely changes during backup: %d\n", c.diskDuring.total)
		c.diskDuring.print(c.env, "Likely changes during backup")
	}
	if c.diskLater.total > 0 {
		c.env.printf("Likely changes after backup: %d\n", c.diskLater.total)
		c.diskLater.print(c.env, "Likely changes after backup")
	}
	problems := c.problems.total
	switch {
	case problems == 0 && differences == 0:
		c.env.printf("No problems found\n")
		return nil
	case differences == 0:
		return fmt.Errorf("%d problems found", problems)
	case problems == 0:
		return fmt.Errorf("%d disk differences found", differences)
	default:
		return fmt.Errorf("%d problems and %d disk differences found", problems, differences)
	}
}
