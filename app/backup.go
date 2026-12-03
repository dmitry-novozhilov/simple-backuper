package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/compression"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// BackupOptions are the options of Backup.
type BackupOptions struct {
	Name    string // the backup's name; its start time by default
	Verbose bool   // print every file as it is handled
	TUI     bool   // show the progress on a full screen instead of a status line

	checkpointEvery time.Duration      // tests: the least time between checkpoints, < 0 for always
	hook            func(event string) // tests: called after each path ("file") and new part ("part")
	prog            *progress          // tests: what the display would read
}

// Backup runs one backup (spec, section 9): takes the locks, loads the
// database, reconciles it with the storage, walks the roots of the config
// storing what changed, and uploads the database. It saves its progress
// as it goes and continues a backup that a previous run left unfinished.
func Backup(ctx context.Context, env *Env, opts BackupOptions) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	prog := opts.prog
	if prog == nil {
		prog = newProgress()
	}
	ctx = prog.enablePause(ctx, opts.TUI)
	// The display counts the time from here and names the storage once
	// the config is read; begin adds the backup.
	start := view{started: time.Now()}
	prog.set(start)
	disp, err := startDisplay(env, opts.TUI, prog, cancel)
	if err != nil {
		return err
	}
	defer disp.stop()
	env = disp.env

	prog.setPhase("opening the storage")
	s, err := openSession(ctx, env)
	if err != nil {
		return err
	}
	start.storage = s.cfg.Storage
	prog.set(start)
	s.phase = prog.setPhase
	s.uploadPhase = prog.uploadPhase
	flock, err := s.lockLocal()
	if err != nil {
		return err
	}
	defer flock.Close()
	now := time.Now()
	unlock, err := s.lockStorage(ctx, now)
	if err != nil {
		return err
	}
	defer unlock()

	prog.setPhase("loading the database")
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	d, err := s.loadUnsaved(st)
	if d == nil && err == nil {
		d, err = s.loadDB(ctx, st)
	}
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			d.Close()
		}
	}()
	b := &backup{session: s, d: d, dict: newDict(), owners: newOwners(s.hk), visited: map[string]bool{}, paths: map[int64]string{0: ""},
		verbose: opts.Verbose, tui: opts.TUI, hook: opts.hook, prog: prog, live: start, checkpointBase: opts.checkpointEvery}
	b.up = newUploads(ctx, b, s.cfg.Uploads)
	prog.setUploads(b.up.gauge)
	for _, dl := range st.deltas {
		b.checkpointSize += dl.size
	}
	if b.checkpointBase == 0 {
		b.checkpointBase = checkpointEvery
	}
	b.checkpointEvery = b.checkpointBase
	if b.chunker, err = cdc.New(s.hk.Gear(), s.meta.CDC); err != nil {
		return err
	}
	if err := b.reconcile(ctx); err != nil {
		return err
	}
	if b.stats.reprioritized, err = b.refreshPriorities(); err != nil {
		return err
	}
	lastN, err := d.LastN()
	if err != nil {
		return err
	}
	if b.space, err = newSpace(b, lastN, st); err != nil {
		return err
	}
	if err := b.begin(opts.Name, now); err != nil {
		return err
	}
	b.zstats = s.loadStats(d, b.n)
	if b.enc, err = newEncoders(compressWorkers); err != nil {
		return err
	}
	defer b.enc.close()
	b.pre = newPrefetch(ctx, b, compressWorkers)
	defer b.pre.close()

	roots, missing, err := s.cfg.RootsContext(ctx)
	if err != nil {
		return err
	}
	for _, m := range missing {
		env.errorf("files rule %q matches nothing\n", m)
	}
	go scan(ctx, s.cfg, roots, b.cutoff, prog)
	prog.setPhase("")
	b.live.walkStarted = time.Now()
	for _, root := range roots {
		if err := b.walkRoot(ctx, root); err != nil {
			return b.abort(ctx, err)
		}
	}
	prog.setPhase("waiting for file uploads")
	if err := b.up.drain(); err != nil {
		return b.abort(ctx, err)
	}
	prog.setPhase("removing unreferenced parts")
	if err := b.undoMissing(ctx); err != nil {
		return b.abort(ctx, err)
	}
	if err := b.dropUnreferenced(ctx); err != nil {
		return b.abort(ctx, err)
	}
	if err := b.maintain(ctx); err != nil {
		return b.abort(ctx, err)
	}

	prog.setPhase("ordering the parts for replicas")
	if err := d.RecountGroupSeq(b.n); err != nil {
		return err
	}
	prog.setPhase("uploading the database")
	if err := d.FinishBackup(b.n, time.Now().Format(meta.TimeFormat)); err != nil {
		return err
	}
	if err := b.saveStats(); err != nil {
		return err
	}
	if err := d.PruneKeys(); err != nil {
		return err
	}
	size, err := s.uploadDB(ctx, d, b.n)
	if err != nil {
		closed = true
		if ctx.Err() != nil {
			err = errors.New("interrupted")
		}
		return b.keepUnsaved(fmt.Errorf("upload the database: %w", err))
	}
	closed = true
	// The storage now holds the finished backup. Never replace prepared
	// statistics with data from a run whose database upload did not land.
	if err := s.updateStatistics(ctx, d); err != nil {
		env.errorf("save prepared statistics: %v\n", err)
	}
	b.emptyTrash(ctx)
	if err := d.Close(); err != nil {
		return err
	}
	if err := s.keepCopy(); err != nil {
		env.errorf("keep a local copy of the database: %v\n", err)
	}
	prog.setPhase("removing old database dumps")
	if err := s.pruneDumps(ctx, b.n); err != nil {
		env.errorf("delete old database dumps: %v\n", err)
	}
	// The final dump replaces the run's checkpoints. Account for it in
	// both the report and the reader's final sample.
	b.space.used += size - b.checkpointSize
	if env.Progress != nil {
		b.publish(true)
	}
	disp.stop()
	b.report(size)
	if b.stats.failed > 0 {
		return fmt.Errorf(i18n.T("%d files failed, listed above"), b.stats.failed)
	}
	return nil
}

// backup is the state of one run.
type backup struct {
	*session
	d       *db.DB
	n       int64 // the number of this backup
	name    string
	resumed bool      // continues a backup an earlier run left unfinished
	cutoff  time.Time // start of the previous finished backup, see expectRead
	chunker *cdc.Chunker
	dict    *dict
	space   *space
	up      *uploads
	owners  *owners
	visited map[string]bool // directories walked, so nested roots are not walked twice
	unseen  map[int64]int64 // file -> version from a checkpoint, still to visit on resume
	verbose bool
	tui     bool
	hook    func(event string)
	stats   stats
	trash   []string // objects to delete after the next save, see later
	upkeep  upkeep   // what the upkeep at the end did, see maintain
	// The upkeep's: when its budget runs out, the paths of directories,
	// and a reader of frames.
	deadline time.Time
	paths    map[int64]string
	rd       *cdc.Reader
	run      runKey             // the keys of the parts it writes derive from it
	zstats   *compression.Stats // what compressing saved, by class of data
	enc      *encoders
	pre      *prefetch

	prog      *progress
	live      view      // the counters the display gets copies of
	published time.Time // when they were last copied
	// The map of the file being read follows its new parts: fileSeq
	// numbers the files read, packFrom is where the part being packed
	// starts, inMap where the parts in flight are.
	fileSeq  int64
	packing  bool
	packFrom int64
	inMap    map[[32]byte]mapSpan

	checkpointBase  time.Duration
	checkpointEvery time.Duration
	lastCheckpoint  time.Time
	checkpointSize  int64 // of the deltas on the newest dump in the storage
}

type stats struct {
	files, dirs, links     int // seen
	unchanged, added       int // versions extended, versions added
	resumed                int // recorded before an interruption and still right
	failed, skipped        int
	read, uploaded, reused int64 // bytes
	newParts, reusedParts  int
	splits                 int
	stray, lost            int // reconcile: objects deleted, versions deleted
	dropped                int // parts no version needed at the end
	packs                  int // packs of small parts uploaded by the walk
	droppedBytes           int64
	checkpoints            int
	reprioritized          int // files whose priority the config changed
}

// Step 1: reconcile the database with the storage

// reconcile compares the listing of parts with the database: objects
// without a record are garbage of a crashed run and go; records without
// an object, or with one of another size, are lost with every version
// listing them. The frame index is built from what remains.
func (b *backup) reconcile(ctx context.Context) error {
	b.prog.setPhase("listing the parts in the storage")
	want, err := b.d.PartCount()
	if err != nil {
		return err
	}
	objs, err := listParts(ctx, b.st, func(objects int) {
		b.prog.setPhase(listPhase(objects, want))
	})
	if err != nil {
		return err
	}
	b.prog.setPhase("comparing the database with the storage")
	have := map[[32]byte]int64{}  // parts that are objects of their own
	packs := map[[32]byte]int64{} // packs of small parts
	for _, o := range objs {
		if id, ok := meta.ParsePartName(o.Name); ok {
			if _, dup := have[id]; !dup {
				have[id] = o.Size
				continue
			}
		} else if id, ok := meta.ParsePackName(o.Name); ok {
			packs[id] = o.Size
			continue
		} else {
			b.env.errorf("deleting %s: not a part name\n", o.Name)
		}
		if err := b.st.Delete(ctx, o.Name); err != nil {
			return err
		}
		b.stats.stray++
	}
	known, err := b.d.Packs()
	if err != nil {
		return err
	}
	lostPacks := map[[32]byte]bool{}
	for _, k := range known {
		size, ok := packs[k.ID]
		delete(packs, k.ID)
		if !ok || size != k.Size {
			lostPacks[k.ID] = true
		}
	}
	var lost [][32]byte
	err = b.d.ForEachPart(func(p *db.Part) error {
		if err := pausePoint(ctx); err != nil {
			return err
		}
		if p.Packed() {
			if lostPacks[p.Pack] {
				lost = append(lost, p.ID)
			} else {
				b.dict.add(p)
			}
			return nil
		}
		size, ok := have[p.ID]
		delete(have, p.ID)
		if !ok || size != p.Size {
			lost = append(lost, p.ID)
			return nil
		}
		b.dict.add(p)
		return nil
	})
	if err != nil {
		return err
	}
	for id := range have {
		if err := b.st.Delete(ctx, meta.PartName(id)); err != nil {
			return err
		}
		b.stats.stray++
	}
	for id := range packs {
		if err := b.st.Delete(ctx, meta.PackName(id)); err != nil {
			return err
		}
		b.stats.stray++
	}
	if b.stats.stray > 0 {
		b.say(evDeleted, "", "%d objects in the storage that the database does not list", b.stats.stray)
	}
	for _, id := range lost {
		versions, err := b.d.VersionsWithPart(id)
		if err != nil {
			return err
		}
		b.env.errorf("part %x is missing from the storage: deleting %d versions\n", id, len(versions))
		for _, v := range versions {
			freed, err := b.d.DeleteVersion(v)
			if err != nil {
				return err
			}
			if err := b.free(ctx, freed); err != nil {
				return err
			}
			b.stats.lost++
		}
	}
	for id := range lostPacks {
		if left, err := b.d.PackParts(id); err != nil {
			return err
		} else if len(left) == 0 {
			if err := b.d.DeletePack(id); err != nil {
				return err
			}
		}
	}
	return nil
}

// listPhase is the progress of the listing: the objects listed so far
// against the parts in the database, which the storage holds if nothing
// went wrong.
func listPhase(objects int, want int64) string {
	if want == 0 {
		return fmt.Sprintf(i18n.T("listing the parts in the storage: %d objects"), objects)
	}
	return fmt.Sprintf(i18n.T("listing the parts in the storage: %d objects, %d%%"), objects, min(int64(objects)*100/want, 100))
}

// listWorkers is how many prefixes of parts are listed at once. A server
// is slow to answer a page of a listing: RustFS 1.0.5 on a laptop gives
// some 8000 objects a second to one listing, twice that to 8 at once.
const listWorkers = 8

// listParts lists the parts in the storage, one prefix of
// meta.PartListPrefixes per listing, listWorkers at a time, and calls
// done after each prefix with the objects listed so far. Objects outside
// those prefixes are not seen: nothing puts any there.
func listParts(ctx context.Context, st storage.Backend, done func(objects int)) ([]storage.Object, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	prefixes := make(chan string)
	var (
		mu    sync.Mutex
		objs  []storage.Object
		first error
		wg    sync.WaitGroup
	)
	for range listWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for prefix := range prefixes {
				list, err := st.List(ctx, prefix)
				mu.Lock()
				if err != nil && first == nil {
					first = err
					cancel()
				} else if err == nil {
					objs = append(objs, list...)
					done(len(objs))
				}
				mu.Unlock()
			}
		}()
	}
	for _, prefix := range meta.PartListPrefixes() {
		if pausePoint(ctx) != nil {
			break
		}
		select {
		case prefixes <- prefix:
		case <-ctx.Done():
		}
	}
	close(prefixes)
	wg.Wait()
	if first != nil {
		return nil, first
	}
	return objs, ctx.Err()
}

// Steps 3 and 4: the walk

// walkRoot walks one root of the config. The directories above it get
// rows without versions: restore needs the path.
func (b *backup) walkRoot(ctx context.Context, root string) error {
	parentID := int64(0)
	for _, name := range ancestors(root) {
		id, err := b.ensureFile(parentID, name, -1)
		if err != nil {
			return err
		}
		parentID = id
	}
	if info, err := os.Lstat(root); err == nil && !info.IsDir() && b.visited[filepath.Dir(root)] {
		return nil // reached by the walk of a directory above
	}
	return b.visit(ctx, root, parentID)
}

// ancestors returns the names of the directories above path, top first:
// "/home/me/x" gives "home", "me".
func ancestors(path string) []string {
	dir := filepath.Dir(path)
	if dir == "/" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(dir, "/"), "/")
}

// ensureFile returns the id of the row for name under parentID, adding
// one if needed. priority is stored, or left alone when -1.
func (b *backup) ensureFile(parentID int64, name string, priority int) (int64, error) {
	enc := b.hk.EncryptName(idCtx(parentID), []byte(name))
	f, ok, err := b.d.File(parentID, enc)
	if err != nil {
		return 0, err
	}
	if ok {
		if priority >= 0 && f.Priority != priority {
			return f.ID, b.d.SetPriority(f.ID, priority)
		}
		return f.ID, nil
	}
	return b.d.AddFile(parentID, enc, max(priority, 0))
}

// visit records a path and walks into it if it is a directory. Errors of
// the file system are reported and walked past; the returned error is
// fatal.
func (b *backup) visit(ctx context.Context, path string, parentID int64) error {
	if err := pausePoint(ctx); err != nil {
		return err
	}
	priority := b.cfg.Priority(path)
	if priority == 0 {
		return nil
	}
	// The scan counts the same paths in the same order: see scan.
	info, err := os.Lstat(path)
	if err != nil {
		b.live.items++
		b.fail(path, err)
		return nil
	}
	if info.IsDir() {
		if b.visited[path] {
			return nil
		}
		b.visited[path] = true
	}
	if path != "/" {
		b.live.items++
		b.live.path = path
	}
	if mode := info.Mode(); !mode.IsDir() && !mode.IsRegular() && mode&fs.ModeSymlink == 0 {
		b.stats.skipped++
		b.say(evSkipped, path, "skipped: not a regular file, a directory or a symlink")
		return nil
	}
	id := parentID
	if path != "/" { // the top-level entries hang from parent 0 directly
		if id, err = b.ensureFile(parentID, filepath.Base(path), priority); err != nil {
			return err
		}
		if err := b.record(ctx, path, id, info); err != nil {
			return err
		}
		if b.hook != nil {
			b.hook("file")
		}
		if err := b.maybeCheckpoint(ctx); err != nil {
			return err
		}
		b.publish(false)
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		b.fail(path, err) // what was read before the error is walked
	}
	announced := 0 // where the run of files told to the read-ahead ends
	for i, e := range entries {
		if i >= announced {
			announced = b.announceRun(path, id, entries, i)
		}
		child := filepath.Join(path, e.Name())
		if err := b.visit(ctx, child, id); err != nil {
			return err
		}
		b.pre.pass(child)
	}
	return nil
}

// record extends the current version of a file when nothing changed,
// else adds one: with the old parts when size and mtime are the same,
// else from the content.
func (b *backup) record(ctx context.Context, path string, id int64, info os.FileInfo) error {
	st := info.Sys().(*syscall.Stat_t)
	v := db.Version{FileID: id, FirstN: b.n, LastN: b.n, Mode: uint32(st.Mode), UID: st.Uid, GID: st.Gid,
		Size: info.Size(), Mtime: info.ModTime().UnixNano(), User: b.owners.user(st.Uid), Grp: b.owners.group(st.Gid)}
	mode := info.Mode()
	switch {
	case mode.IsDir():
		b.stats.dirs++
	case mode&fs.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			b.fail(path, err)
			return nil
		}
		v.Symlink = b.hk.EncryptName(idCtx(id), []byte(target))
		b.stats.links++
	default:
		b.stats.files++
	}
	expected := mode.IsRegular() && expectRead(info, b.cutoff)
	latest, ok, err := b.d.LatestVersion(id)
	if err != nil {
		return err
	}
	delete(b.unseen, id)
	if ok && latest.LastN == b.n {
		// Recorded by this backup before it was interrupted.
		if sameContent(latest, v) && sameMeta(latest, v) {
			b.stats.resumed++
			b.workSkipped(expected, v.Size)
			return nil
		}
		if latest, ok, err = b.undo(ctx, latest); err != nil {
			return err
		}
	}
	// The content is taken as unchanged when size and mtime are.
	same := ok && sameContent(latest, v)
	if same && latest.LastN == b.n-1 && sameMeta(latest, v) {
		if err := b.d.ExtendVersion(latest.ID, b.n); err != nil {
			return err
		}
		b.stats.unchanged++
		b.workSkipped(expected, v.Size)
		b.say(evUnchanged, path, "unchanged")
		return nil
	}
	var parts [][32]byte
	said := note{evVersion, path, "new version"}
	switch {
	case !mode.IsRegular():
	case same:
		if parts, err = b.d.VersionParts(latest.ID); err != nil {
			return err
		}
		b.workSkipped(expected, v.Size)
	default:
		before := b.stats
		parts, err = b.store(ctx, path, v.Size)
		b.workRead(expected, b.stats.read-before.read, v.Size)
		var fe fileError
		if errors.As(err, &fe) {
			b.fail(path, fe.err)
			return nil
		}
		if err != nil {
			return err
		}
		said = note{evStored, path, fmt.Sprintf("stored in %d parts: %d new, %d reused, %d splits", len(parts),
			b.stats.newParts-before.newParts, b.stats.reusedParts-before.reusedParts, b.stats.splits-before.splits)}
	}
	return b.up.addVersion(&v, parts, said)
}

// note is what to say about a path once its version is in the database:
// a file is stored when every part of it is.
type note struct {
	kind       eventKind
	path, text string
}

// addVersion puts a version into the database and says so. The versions
// deletion for space put aside because they shared its parts go back
// into the queue.
func (b *backup) addVersion(v *db.Version, parts [][32]byte, said note) error {
	if err := b.d.AddVersion(v, parts); err != nil {
		return err
	}
	b.space.release()
	b.stats.added++
	b.say(said.kind, said.path, "%s", said.text)
	return nil
}

// sameContent tells whether two versions are taken to have the same
// content: the same size, mtime and symlink target.
func sameContent(a, b db.Version) bool {
	return a.Size == b.Size && a.Mtime == b.Mtime && bytes.Equal(a.Symlink, b.Symlink)
}

// sameMeta tells whether two versions have the same mode and owners.
func sameMeta(a, b db.Version) bool {
	return a.Mode == b.Mode && a.UID == b.UID && a.GID == b.GID && bytes.Equal(a.User, b.User) && bytes.Equal(a.Grp, b.Grp)
}

func (b *backup) fail(path string, err error) {
	b.stats.failed++
	b.env.errorf("%s: %v\n", path, err)
}

// say tells what happened to a path: to the display's list of events,
// unless the path is unchanged, and with --verbose to stdout.
func (b *backup) say(kind eventKind, path, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if kind != evUnchanged {
		b.prog.event(kind, path, msg)
	}
	if b.verbose && !b.tui {
		if path == "" {
			b.env.printf("%s\n", msg)
		} else {
			b.env.printf("%s: %s\n", path, msg)
		}
	}
}

func (b *backup) report(dumpSize int64) {
	s := &b.stats
	b.env.printf("Backup %d %q: %d files, %d directories, %d symlinks; %d new versions, %d unchanged, %d failed, %d skipped\n",
		b.n, b.name, s.files, s.dirs, s.links, s.added, s.unchanged, s.failed, s.skipped)
	if b.resumed {
		b.env.printf("Continued after an interruption: %d paths were already done\n", s.resumed)
	}
	b.env.printf("Read %s; uploaded %s in %d parts; reused %s in %d parts; %d splits\n",
		fmtSize(s.read), fmtSize(s.uploaded), s.newParts, fmtSize(s.reused), s.reusedParts, s.splits)
	if v := &b.live; v.storedNew > 0 {
		b.env.printf("New data: %s stored as %s, %.2fx: %s as is without trying, %s compressed to %s\n",
			fmtSize(v.plainNew), fmtSize(v.storedNew), float64(v.plainNew)/float64(v.storedNew),
			fmtSize(v.plainAsIs), fmtSize(v.plainNew-v.plainAsIs), fmtSize(v.storedNew-v.storedAsIs))
	}
	if s.stray > 0 || s.lost > 0 {
		b.env.printf("Reconciled with the storage: %d stray objects deleted, %d versions lost their parts\n", s.stray, s.lost)
	}
	if s.reprioritized > 0 {
		b.env.printf("Priorities from the config changed for %d paths\n", s.reprioritized)
	}
	if s.dropped > 0 {
		b.env.printf("Dropped %d parts no version needs, %s\n", s.dropped, fmtSize(s.droppedBytes))
	}
	if b.space.versions > 0 {
		b.env.printf("Deleted for space: %d versions, %s\n", b.space.versions, fmtSize(b.space.bytes))
	}
	if u := &b.upkeep; u.excludedFiles+u.compacted+u.moved+u.recompressed+u.checked > 0 || u.stopped != "" {
		var did []string
		if u.excludedFiles > 0 {
			did = append(did, fmt.Sprintf("deleted %d versions of %d paths the config has left out for over a week", u.excludedVersions, u.excludedFiles))
		}
		if u.compacted > 0 {
			did = append(did, fmt.Sprintf("compacted %d packs, %s freed", u.compacted, fmtSize(u.compactedBytes)))
		}
		if u.moved > 0 {
			did = append(did, fmt.Sprintf("put %d small parts into %d packs", u.moved, u.packs))
		}
		if u.recompressed > 0 {
			did = append(did, fmt.Sprintf("compressed %d parts again, %s saved", u.recompressed, fmtSize(u.recompressedBytes)))
		}
		if u.checked > 0 {
			did = append(did, fmt.Sprintf("found %d parts compressed as well as they get", u.checked))
		}
		if len(did) == 0 {
			did = append(did, "nothing done")
		}
		line := "Upkeep: " + strings.Join(did, "; ")
		if u.stopped != "" {
			line += "; its time ran out while " + u.stopped + ", the next backup goes on"
		}
		b.env.printf("%s\n", line)
	}
	if s.packs > 0 {
		b.env.printf("Small parts went up in %d packs\n", s.packs)
	}
	if s.checkpoints > 0 {
		b.env.printf("Saved the progress %d times during the run\n", s.checkpoints)
	}
	b.env.printf("Storage: %s used, database %s is %s\n", fmtSize(b.space.used), meta.DBName(b.n), fmtSize(dumpSize))
}
