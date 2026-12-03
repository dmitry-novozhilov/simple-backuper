package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"golang.org/x/sys/unix"
)

// compareDisk walks what the current config would back up. Stored paths
// not met in the walk are missing, even if their glob no longer expands.
func (c *checker) compareDisk(ctx context.Context, d *db.DB, b db.Backup) error {
	roots, missing, err := c.cfg.RootsContext(ctx)
	if err != nil {
		return err
	}
	if len(roots)+len(missing) == 0 {
		return errors.New("--disk needs a files rule with a positive priority")
	}
	for _, rule := range missing {
		c.note("Files rule %q matches nothing\n", rule)
	}
	c.setPhase("selecting paths of the backup to check against disk")
	want, err := c.diskSnapshot(ctx, d, b.N)
	if err != nil {
		return err
	}
	chunker, err := cdc.New(c.hk.Gear(), c.meta.CDC)
	if err != nil {
		return err
	}
	rd := chunker.NewReader(nil)
	window := c.diskBackupWindow(b)
	n := len(want)
	c.prog.taskStage("checking disk", "paths", int64(n), 0)
	todo := make(map[string]bool, len(roots))
	for _, root := range roots {
		todo[root] = true
	}
	unreadable := map[string]bool{}
	walk := func(path string, entry fs.DirEntry, err error) error {
		if cancel := pausePoint(ctx); cancel != nil {
			return cancel
		}
		delete(todo, path) // an explicit root already reached from another root
		if c.cfg.Priority(path) == 0 {
			if entry != nil && entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				unreadable[path] = true
				c.problem("cannot walk path on disk", fmt.Sprintf("%q: %v", path, err))
			}
			return nil
		}
		if path == "/" {
			return nil // the database has no version of the root itself
		}
		v := want[path]
		c.prog.taskAt(path)
		if v == nil {
			if mode := entry.Type(); mode.IsRegular() || mode.IsDir() || mode&os.ModeSymlink != 0 {
				var when diskTiming
				if !window.finished.IsZero() {
					birth, change := diskPathTimes(path, entry)
					when = window.extraTiming(birth, change)
				}
				c.diskFinding("path on disk missing from backup", strconv.Quote(path), when)
				c.prog.taskItem(0)
			}
			return nil // backup skips special files
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		delete(want, path)
		var diff string
		if err == nil {
			diff, err = c.diskDifference(ctx, d, rd, v, path, info)
		}
		if cancel := pausePoint(ctx); cancel != nil {
			return cancel
		}
		if err != nil {
			c.problem("cannot check path on disk", fmt.Sprintf("%q: %v", path, err))
		} else if diff != "" {
			mtime := info.ModTime()
			st := info.Sys().(*syscall.Stat_t)
			when := window.changedTiming(v.Mtime, mtime, time.Unix(st.Ctim.Unix()))
			c.diskFinding("path differs from backup", fmt.Sprintf("%q: %s", path, diff), when)
		}
		c.prog.taskItem(0)
		return nil
	}
	for _, root := range roots {
		if todo[root] {
			if err := filepath.WalkDir(root, walk); err != nil {
				return err
			}
		}
	}
	for _, path := range slices.Sorted(maps.Keys(want)) {
		if err := pausePoint(ctx); err != nil {
			return err
		}
		if !underUnreadable(path, unreadable) {
			c.diskFinding("backup path missing from disk", strconv.Quote(path), diskTiming{})
		}
		c.prog.taskItem(0)
	}
	c.note("Compared backup %d %q with disk: %d paths in the backup selected by files rules (started %s, finished %s, local time)\n", b.N, b.Name, n, b.Started, b.Finished)
	return ctx.Err()
}

type diskPeriod uint8

const (
	diskUnknown diskPeriod = iota
	diskDuring
	diskAfter
)

type diskTiming struct {
	period diskPeriod
	field  string
	stamp  time.Time
}

func (c *checker) diskFinding(kind, detail string, when diskTiming) {
	if when.period != diskUnknown {
		relation := "during backup"
		if when.period == diskAfter {
			relation = "after backup"
		}
		hint := ""
		if when.field == "ctime" {
			hint = "; timing not confirmed"
		}
		detail += fmt.Sprintf(" [%s %s: %s%s]", when.field, relation, when.stamp.Local().Format(meta.TimeFormat), hint)
	}
	switch {
	case when.period == diskAfter && when.field != "ctime":
		c.prog.taskFigure("likely later", 1, false)
		c.diskLater.add(kind, detail)
	case when.period == diskDuring && when.field != "ctime":
		c.prog.taskFigure("likely during", 1, false)
		c.diskDuring.add(kind, detail)
	default:
		c.prog.taskFigure("unclear", 1, true)
		c.diskUnclear.add(kind, detail)
	}
}

// The stored times surround the whole run, not the visit to any one
// path. In particular finished includes the upkeep after the walk.
type diskWindow struct {
	started, finished time.Time
}

func (c *checker) diskBackupWindow(b db.Backup) diskWindow {
	finished, err := time.ParseInLocation(meta.TimeFormat, b.Finished, time.Local)
	if err != nil {
		c.note("Cannot interpret backup finish time %q; timing of disk differences is unclear\n", b.Finished)
		return diskWindow{}
	}
	started, err := time.ParseInLocation(meta.TimeFormat, b.Started, time.Local)
	if err != nil {
		c.note("Cannot interpret backup start time %q; changes during backup cannot be dated\n", b.Started)
	} else if started.After(finished) {
		c.note("Backup start time %q is later than finish time %q; timing of disk differences is unclear\n", b.Started, b.Finished)
		return diskWindow{}
	}
	return diskWindow{started, finished}
}

func (w diskWindow) timing(field string, stamp time.Time) diskTiming {
	if w.finished.IsZero() || stamp.IsZero() || stamp.After(time.Now()) {
		return diskTiming{}
	}
	// Backup times have second precision. A timestamp anywhere in the
	// start or finish second might be on either side of that boundary.
	if !stamp.Before(w.finished.Add(time.Second)) {
		return diskTiming{diskAfter, field, stamp}
	}
	if !w.started.IsZero() && !stamp.Before(w.started.Add(time.Second)) && stamp.Before(w.finished) {
		return diskTiming{diskDuring, field, stamp}
	}
	return diskTiming{}
}

func (w diskWindow) changedTiming(savedMtime int64, mtime, ctime time.Time) diskTiming {
	if mtime.UnixNano() != savedMtime {
		if when := w.timing("mtime", mtime); when.period != diskUnknown {
			return when
		}
	}
	return w.timing("ctime", ctime)
}

func (w diskWindow) extraTiming(birth, ctime time.Time) diskTiming {
	if when := w.timing("creation time", birth); when.period != diskUnknown {
		return when
	}
	return w.timing("ctime", ctime)
}

// diskPathTimes reads birth time when Linux and the filesystem provide it.
// Otherwise fall back to ctime, a hint but not an inode's creation date.
// In either case read the link's own times, not those of its target.
// If neither stat works, we still report the path seen in the listing.
func diskPathTimes(path string, entry fs.DirEntry) (birth, change time.Time) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME|unix.STATX_CTIME, &st); err == nil && st.Mask&unix.STATX_CTIME != 0 {
		if st.Mask&unix.STATX_BTIME != 0 {
			birth = time.Unix(st.Btime.Sec, int64(st.Btime.Nsec))
		}
		return birth, time.Unix(st.Ctime.Sec, int64(st.Ctime.Nsec))
	}
	info, err := entry.Info()
	if err != nil {
		return time.Time{}, time.Time{}
	}
	return time.Time{}, time.Unix(info.Sys().(*syscall.Stat_t).Ctim.Unix())
}

// underUnreadable tells whether a path could not be seen because part of
// the walk failed, rather than because it was absent.
func underUnreadable(path string, unreadable map[string]bool) bool {
	for len(unreadable) > 0 {
		if unreadable[path] {
			return true
		}
		if path == "/" {
			break
		}
		path = filepath.Dir(path)
	}
	return false
}

// diskSnapshot indexes the selected versions by their original paths.
// Read the names in bulk and resolve each at most once, including the
// ancestors of roots, which may have no versions of their own.
func (c *checker) diskSnapshot(ctx context.Context, d *db.DB, n int64) (map[string]*db.Version, error) {
	versions, err := d.VersionsInBackup(n)
	if err != nil {
		return nil, err
	}
	files, err := d.AllFiles()
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*db.File, len(files))
	for i := range files {
		byID[files[i].ID] = &files[i]
	}
	paths := map[int64]string{0: ""}
	var pathOf func(int64) (string, error)
	pathOf = func(id int64) (string, error) {
		if path, ok := paths[id]; ok {
			return path, nil
		}
		f := byID[id]
		if f == nil {
			return "", fmt.Errorf("cannot resolve path of file %d in the database", id)
		}
		delete(byID, id) // a second look before caching the path would mean a cycle
		dir, err := pathOf(f.ParentID)
		if err != nil {
			return "", err
		}
		name, err := c.hk.DecryptName(idCtx(f.ParentID), f.Name)
		if err != nil {
			return "", fmt.Errorf("name of file %d: %w", id, err)
		}
		path := dir + "/" + string(name)
		paths[id] = path
		return path, nil
	}
	want := make(map[string]*db.Version, len(versions))
	for i := range versions {
		if err := pausePoint(ctx); err != nil {
			return nil, err
		}
		v := &versions[i]
		path, err := pathOf(v.FileID)
		if err != nil {
			return nil, err
		}
		if c.cfg.Priority(path) == 0 {
			continue
		}
		if want[path] != nil {
			return nil, fmt.Errorf("multiple versions of %q in backup %d", path, n)
		}
		want[path] = v
	}
	return want, nil
}

// diskDifference compares the type, metadata and, for files and links,
// content. Matching timestamps never stand in for reading a file.
func (c *checker) diskDifference(ctx context.Context, d *db.DB, rd *cdc.Reader, v *db.Version, path string, info fs.FileInfo) (string, error) {
	st := info.Sys().(*syscall.Stat_t)
	if uint32(st.Mode)&syscall.S_IFMT != v.Mode&syscall.S_IFMT {
		return fmt.Sprintf("type differs (now a %s)", kind(info)), nil
	}
	var diff []string
	if uint32(st.Mode) != v.Mode {
		diff = append(diff, "mode differs")
	}
	if st.Uid != v.UID || st.Gid != v.GID {
		diff = append(diff, "owner or group differs")
	}
	if info.ModTime().UnixNano() != v.Mtime {
		diff = append(diff, "mtime differs")
	}
	switch v.Mode & syscall.S_IFMT {
	case syscall.S_IFLNK:
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		want, err := c.hk.DecryptName(idCtx(v.FileID), v.Symlink)
		if err != nil {
			return "", fmt.Errorf("decrypt symlink target: %w", err)
		}
		if target != string(want) {
			diff = append(diff, "symlink target differs")
		}
	case syscall.S_IFREG:
		if info.Size() != v.Size {
			diff = append(diff, fmt.Sprintf("size differs (%d bytes on disk, %d in backup)", info.Size(), v.Size))
			break
		}
		frames, err := d.VersionFrames(v.ID)
		if err != nil {
			return "", err
		}
		match, err := c.diskFileMatches(ctx, rd, path, info, frames)
		if err != nil {
			return "", err
		}
		if !match {
			diff = append(diff, "contents differ")
		}
	}
	return strings.Join(diff, ", "), nil
}

// diskFileMatches reads CDC frames in version order, including the end
// of the stream. A file replaced by a symlink or a FIFO while walking
// must not be followed or block the check.
func (c *checker) diskFileMatches(ctx context.Context, rd *cdc.Reader, path string, info fs.FileInfo, frames []db.Frame) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	got, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !os.SameFile(info, got) || got.Mode() != info.Mode() || got.Size() != info.Size() || !got.ModTime().Equal(info.ModTime()) {
		return false, errors.New("file changed during check")
	}
	rd.Reset(f)
	for _, want := range frames {
		if err := pausePoint(ctx); err != nil {
			return false, err
		}
		frame, err := rd.Next()
		if err == io.EOF {
			return false, nil
		}
		if err != nil || c.hk.MAC(frame) != want.MAC {
			return false, err
		}
	}
	if err := pausePoint(ctx); err != nil {
		return false, err
	}
	if _, err := rd.Next(); err != io.EOF {
		return false, err
	}
	return true, nil
}
