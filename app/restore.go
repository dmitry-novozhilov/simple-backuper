package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/part"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// RestoreOptions are the options of Restore.
type RestoreOptions struct {
	Backup  string // name or number of the backup; the newest when empty
	Path    string // the path in the backup to restore
	To      string // what that path becomes on disk, as with cp
	Write   bool   // without it nothing is touched, only reported
	Verbose bool   // report the nodes that need nothing too
}

// Restore puts a path of a backup back on disk (spec, section 10). The
// password is the only key it needs: the host's config may hold none.
// Every byte is checked against the tag of its frame and the keyed hash
// of its plaintext before it is written. A file whose part is missing
// from the storage is reported as incomplete and skipped.
func Restore(ctx context.Context, env *Env, opts RestoreOptions) error {
	if !filepath.IsAbs(opts.Path) {
		return fmt.Errorf("path %q is not absolute", opts.Path)
	}
	if opts.To == "" {
		return errors.New("no destination")
	}
	s, err := newSession(ctx, env)
	if err != nil {
		return err
	}
	secrets, err := s.keysFromPassword("Password: ")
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
	d, err := s.loadDB(ctx, dumps)
	if err != nil {
		return err
	}
	defer func() {
		// The database was only read: keep it as the copy of its dump.
		d.Close()
		if err := s.keepCopy(dumps[len(dumps)-1]); err != nil {
			env.errorf("keep a local copy of the database: %v\n", err)
		}
	}()
	r := &restorer{session: s, d: d, secrets: secrets, opts: opts, root: os.Geteuid() == 0, uids: map[string]uint32{}, gids: map[string]uint32{}}
	if r.chunker, err = cdc.New(s.hk.Gear(), s.meta.CDC); err != nil {
		return err
	}
	backup, err := findBackup(d, opts.Backup)
	if err != nil {
		return err
	}
	r.n = backup.N
	fileID, err := s.lookup(d, filepath.Clean(opts.Path))
	if err != nil {
		return err
	}
	if err := r.node(ctx, fileID, filepath.Clean(opts.Path), filepath.Clean(opts.To)); err != nil {
		return err
	}
	if r.stats.files+r.stats.dirs+r.stats.links == 0 {
		return fmt.Errorf("nothing under %s is in backup %d", opts.Path, r.n)
	}
	r.report(backup)
	if r.stats.incomplete > 0 || r.stats.failed > 0 {
		return fmt.Errorf("%d files incomplete, %d failed, listed above", r.stats.incomplete, r.stats.failed)
	}
	return nil
}

type restorer struct {
	*session
	d       *db.DB
	secrets *crypt.Secrets
	chunker *cdc.Chunker
	opts    RestoreOptions
	n       int64 // the backup restored
	root    bool  // running as root: owners are set
	uids    map[string]uint32
	gids    map[string]uint32
	stats   struct {
		files, dirs, links int   // nodes of the backup under the path
		unchanged          int   // regular files already right on disk
		written            int64 // bytes written, or to write
		incomplete, failed int
	}
}

// node restores one path of the backup, recursing into directories. A
// row without a version in this backup is a directory above the roots,
// which gets no version, or a path absent at the time: nothing is made
// of it, but its children may be there. The directories such rows stand
// for are made when something is written under them.
func (r *restorer) node(ctx context.Context, fileID int64, bpath, fspath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	v, ok, err := db.Version{}, false, error(nil)
	if fileID != 0 { // the root of the file system has no row
		v, ok, err = r.d.VersionAt(fileID, r.n)
		if err != nil {
			return err
		}
	}
	if !ok {
		return r.children(ctx, fileID, bpath, fspath)
	}
	switch v.Mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		r.stats.dirs++
		if err := r.dir(&v, bpath, fspath); err != nil {
			return err
		}
		if err := r.children(ctx, fileID, bpath, fspath); err != nil {
			return err
		}
		return r.attrs(&v, fspath) // after the children: their writes touch the mtime
	case syscall.S_IFLNK:
		r.stats.links++
		return r.symlink(&v, bpath, fspath)
	case syscall.S_IFREG:
		r.stats.files++
		return r.file(ctx, &v, bpath, fspath)
	}
	r.say(bpath, fspath, "skipped: mode %o is not a file, a directory or a symlink", v.Mode)
	return nil
}

func (r *restorer) children(ctx context.Context, fileID int64, bpath, fspath string) error {
	children, err := r.d.Children(fileID)
	if err != nil {
		return err
	}
	type child struct {
		name string
		id   int64
	}
	var cs []child
	for _, f := range children {
		name, err := r.hk.DecryptName(idCtx(fileID), f.Name)
		if err != nil {
			return fmt.Errorf("under %s: %w", bpath, err)
		}
		cs = append(cs, child{string(name), f.ID})
	}
	slices.SortFunc(cs, func(a, b child) int { return strings.Compare(a.name, b.name) })
	for _, c := range cs {
		if err := r.node(ctx, c.id, filepath.Join(bpath, c.name), filepath.Join(fspath, c.name)); err != nil {
			return err
		}
	}
	return nil
}

// dir makes sure a directory is at fspath.
func (r *restorer) dir(v *db.Version, bpath, fspath string) error {
	info, err := os.Lstat(fspath)
	switch {
	case err == nil && info.IsDir():
		r.say(bpath, fspath, "directory exists")
		return nil
	case err == nil:
		r.tell(bpath, fspath, "directory replaces a %s", kind(info))
		if r.opts.Write {
			if err := os.Remove(fspath); err != nil {
				return err
			}
		}
	case errors.Is(err, os.ErrNotExist):
		r.tell(bpath, fspath, "directory created")
	default:
		return err
	}
	if !r.opts.Write {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(fspath), 0o755); err != nil {
		return err
	}
	// Owner-writable so that the children can be written; attrs sets the
	// mode of the version afterwards.
	return os.Mkdir(fspath, 0o755|permOf(v.Mode))
}

// symlink makes sure a symlink with the version's target is at fspath.
func (r *restorer) symlink(v *db.Version, bpath, fspath string) error {
	target, err := r.hk.DecryptName(idCtx(v.FileID), v.Symlink)
	if err != nil {
		return fmt.Errorf("%s: %w", bpath, err)
	}
	info, err := os.Lstat(fspath)
	switch {
	case err == nil && info.Mode()&os.ModeSymlink != 0:
		if have, err := os.Readlink(fspath); err == nil && have == string(target) {
			r.say(bpath, fspath, "symlink -> %s exists", target)
			return r.attrs(v, fspath)
		}
		r.tell(bpath, fspath, "symlink -> %s replaces another symlink", target)
	case err == nil:
		r.tell(bpath, fspath, "symlink -> %s replaces a %s", target, kind(info))
	case errors.Is(err, os.ErrNotExist):
		r.tell(bpath, fspath, "symlink -> %s created", target)
	default:
		return err
	}
	if !r.opts.Write {
		return nil
	}
	if err == nil {
		if err := os.Remove(fspath); err != nil {
			return err
		}
	} else if err := os.MkdirAll(filepath.Dir(fspath), 0o755); err != nil {
		return err
	}
	if err := os.Symlink(string(target), fspath); err != nil {
		return err
	}
	return r.attrs(v, fspath)
}

// file makes sure the content of the version is at fspath: a regular
// file of the same size whose frames carry the same keyed hashes is
// left alone, anything else is replaced.
func (r *restorer) file(ctx context.Context, v *db.Version, bpath, fspath string) error {
	ids, err := r.d.VersionParts(v.ID)
	if err != nil {
		return err
	}
	var parts []db.Part
	for _, id := range ids {
		p, ok, err := r.d.Part(id)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s: part %x is not in the database", bpath, id)
		}
		parts = append(parts, p)
	}
	info, err := os.Lstat(fspath)
	switch {
	case err == nil && info.Mode().IsRegular():
		if info.Size() == v.Size && r.sameContent(fspath, parts) {
			r.stats.unchanged++
			r.say(bpath, fspath, "file of %s unchanged", fmtSize(v.Size))
			return r.attrs(v, fspath)
		}
		r.tell(bpath, fspath, "file of %s rewritten", fmtSize(v.Size))
	case err == nil:
		r.tell(bpath, fspath, "file of %s replaces a %s", fmtSize(v.Size), kind(info))
	case errors.Is(err, os.ErrNotExist):
		r.tell(bpath, fspath, "file of %s written", fmtSize(v.Size))
	default:
		return err
	}
	r.stats.written += v.Size
	if !r.opts.Write {
		return nil
	}
	if err == nil && !info.Mode().IsRegular() {
		if err := os.Remove(fspath); err != nil {
			return err
		}
	} else if err != nil {
		if err := os.MkdirAll(filepath.Dir(fspath), 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(fspath), ".restore-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = r.copyParts(ctx, tmp, parts)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	var missing missingPart
	switch {
	case errors.As(err, &missing):
		r.stats.incomplete++
		r.env.errorf("%s: incomplete, part %x is missing from the storage\n", bpath, missing.id)
		return nil
	case err != nil:
		r.stats.failed++
		r.env.errorf("%s: %v\n", bpath, err)
		return nil
	}
	if err := os.Rename(tmp.Name(), fspath); err != nil {
		return err
	}
	return r.attrs(v, fspath)
}

// missingPart is a part without an object: the version is incomplete.
type missingPart struct{ id [32]byte }

func (m missingPart) Error() string { return fmt.Sprintf("part %x is missing from the storage", m.id) }

// copyParts writes the plaintext of the parts to w, checking every frame
// against its tag and its keyed hash.
func (r *restorer) copyParts(ctx context.Context, w io.Writer, parts []db.Part) error {
	for i := range parts {
		p := &parts[i]
		key, err := r.secrets.Open(p.KeySealed)
		if err != nil {
			return fmt.Errorf("part %x: %w", p.ID, err)
		}
		obj, err := r.st.Get(ctx, meta.PartName(p.ID), 0, -1)
		if errors.Is(err, storage.ErrNotFound) {
			return missingPart{p.ID}
		}
		if err != nil {
			return err
		}
		err = r.copyPart(w, obj, part.Key(key), p)
		obj.Close()
		if err != nil {
			return fmt.Errorf("part %x: %w", p.ID, err)
		}
	}
	return nil
}

func (r *restorer) copyPart(w io.Writer, obj io.Reader, key part.Key, p *db.Part) error {
	pr, err := part.NewReader(obj, key)
	if err != nil {
		return err
	}
	defer pr.Close()
	for i := 0; ; i++ {
		plain, f, err := pr.ReadFrame()
		if err == io.EOF {
			if i != len(p.Frames) {
				return fmt.Errorf("%d frames in the object, %d in the database", i, len(p.Frames))
			}
			return nil
		}
		if err != nil {
			return err
		}
		if i >= len(p.Frames) || f.CipherHash != p.Frames[i].CipherHash || r.hk.MAC(plain) != p.Frames[i].MAC {
			return fmt.Errorf("frame %d does not match the database", i)
		}
		if _, err := w.Write(plain); err != nil {
			return err
		}
	}
}

// sameContent reports whether the frames of the file on disk carry the
// keyed hashes of the parts, in order.
func (r *restorer) sameContent(fspath string, parts []db.Part) bool {
	f, err := os.Open(fspath)
	if err != nil {
		return false
	}
	defer f.Close()
	rd := r.chunker.NewReader(f)
	for i := range parts {
		for _, want := range parts[i].Frames {
			frame, err := rd.Next()
			if err != nil || r.hk.MAC(frame) != want.MAC {
				return false
			}
		}
	}
	_, err = rd.Next()
	return err == io.EOF
}

// attrs sets owner, mode and mtime: the owner only as root, the mode and
// the mtime not on symlinks.
func (r *restorer) attrs(v *db.Version, fspath string) error {
	if !r.opts.Write {
		return nil
	}
	if r.root {
		if err := os.Lchown(fspath, int(r.uid(v)), int(r.gid(v))); err != nil {
			return err
		}
	}
	if v.Mode&syscall.S_IFMT == syscall.S_IFLNK {
		return nil
	}
	if err := os.Chmod(fspath, permOf(v.Mode)); err != nil {
		return err
	}
	mtime := time.Unix(0, v.Mtime)
	return os.Chtimes(fspath, mtime, mtime)
}

// uid is the uid of the version's owner on this host: by name when the
// name is known here, else the number as it was.
func (r *restorer) uid(v *db.Version) uint32 {
	return r.resolve(r.uids, v.User, v.UID, func(name string) (string, error) {
		u, err := user.Lookup(name)
		if err != nil {
			return "", err
		}
		return u.Uid, nil
	})
}

func (r *restorer) gid(v *db.Version) uint32 {
	return r.resolve(r.gids, v.Grp, v.GID, func(name string) (string, error) {
		g, err := user.LookupGroup(name)
		if err != nil {
			return "", err
		}
		return g.Gid, nil
	})
}

func (r *restorer) resolve(cache map[string]uint32, encName []byte, fallback uint32, lookup func(string) (string, error)) uint32 {
	if encName == nil {
		return fallback
	}
	name, err := r.hk.DecryptName(nil, encName)
	if err != nil {
		return fallback
	}
	if id, ok := cache[string(name)]; ok {
		return id
	}
	id := fallback
	if s, err := lookup(string(name)); err == nil {
		if n, err := strconv.ParseUint(s, 10, 32); err == nil {
			id = uint32(n)
		}
	}
	cache[string(name)] = id
	return id
}

// permOf converts st_mode to the permission bits os.Chmod takes.
func permOf(stMode uint32) os.FileMode {
	m := os.FileMode(stMode & 0o777)
	if stMode&syscall.S_ISUID != 0 {
		m |= os.ModeSetuid
	}
	if stMode&syscall.S_ISGID != 0 {
		m |= os.ModeSetgid
	}
	if stMode&syscall.S_ISVTX != 0 {
		m |= os.ModeSticky
	}
	return m
}

// kind names what is on disk, for messages.
func kind(info os.FileInfo) string {
	switch m := info.Mode(); {
	case m.IsDir():
		return "directory"
	case m&os.ModeSymlink != 0:
		return "symlink"
	case m.IsRegular():
		return "file"
	}
	return "special file"
}

// tell reports an action; say reports a non-action, only when verbose.
func (r *restorer) tell(bpath, fspath, format string, args ...any) {
	r.env.printf("%s -> %s: %s\n", bpath, fspath, fmt.Sprintf(format, args...))
}

func (r *restorer) say(bpath, fspath, format string, args ...any) {
	if r.opts.Verbose {
		r.tell(bpath, fspath, format, args...)
	}
}

func (r *restorer) report(b db.Backup) {
	s := &r.stats
	verb := "Restored"
	if !r.opts.Write {
		verb = "Would restore"
	}
	r.env.printf("%s %s of backup %d %q to %s: %d files, %d directories, %d symlinks; %s to write, %d files unchanged, %d incomplete, %d failed\n",
		verb, r.opts.Path, b.N, b.Name, r.opts.To, s.files, s.dirs, s.links, fmtSize(s.written), s.unchanged, s.incomplete, s.failed)
	if r.opts.Write && !r.root {
		r.env.printf("Owners are not set: not running as root\n")
	}
}
