package app

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

// DirectoryListing contains immediate children only, sorted by raw name.
type DirectoryListing struct {
	Path    string
	Backups []db.Backup
	Entries []DirectoryEntry
}

// DirectoryEntry separates the archive name and file type from display text.
type DirectoryEntry struct {
	Name  string
	IsDir bool
	Type  uint32 // syscall.S_IFMT bits

	Mode, Owner, Group, Size, Mtime, Backups, DisplayName string
}

// Browse reads a single directory without rendering a report. Callers can run
// it on a worker goroutine. An empty path denotes the root; an empty backup
// shows the latest version of each child, as in Ls.
func Browse(ctx context.Context, env *Env, path, backup string) (*DirectoryListing, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if path == "" {
		path = "/"
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf(i18n.T("path %q is not absolute"), path)
	}
	listing := &DirectoryListing{Path: filepath.Clean(path)}
	err := withListingDB(ctx, env, func(s *session, d *db.DB) error {
		var err error
		listing.Backups, err = d.Backups()
		if err != nil {
			return err
		}
		var n int64
		if backup != "" {
			b, err := findBackup(d, backup)
			if err != nil {
				return err
			}
			n = b.N
		}
		id, err := s.lookup(d, listing.Path)
		if err != nil {
			return err
		}
		if id != 0 {
			vs, err := d.Versions(id)
			if err != nil {
				return err
			}
			if len(vs) > 0 {
				v, ok := listingVersion(vs, n)
				if !ok {
					return fmt.Errorf("path %s is absent in backup %d", listing.Path, n)
				}
				if v.Mode&syscall.S_IFMT != syscall.S_IFDIR {
					return fmt.Errorf("path %s is not a directory", listing.Path)
				}
			}
		}
		listing.Entries, err = s.directoryEntries(ctx, d, listing.Path, id, n)
		return err
	})
	if err != nil {
		return nil, err
	}
	return listing, nil
}

func withListingDB(ctx context.Context, env *Env, fn func(*session, *db.DB) error) error {
	s, err := openSession(ctx, env)
	if err != nil {
		return err
	}
	flock, err := s.lockLocal()
	if err != nil {
		return err
	}
	defer flock.Close()
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	if st.empty() {
		return fmt.Errorf(i18n.T("storage %s holds no backups"), s.cfg.Storage)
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
	return fn(s, d)
}

func listingVersion(vs []db.Version, n int64) (db.Version, bool) {
	for i := len(vs) - 1; i >= 0; i-- {
		if v := vs[i]; n == 0 || v.FirstN <= n && n <= v.LastN {
			return v, true
		}
	}
	return db.Version{}, false
}

func (s *session) directoryEntries(ctx context.Context, d *db.DB, path string, id, n int64) ([]DirectoryEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	children, err := d.Children(id)
	if err != nil {
		return nil, err
	}
	var entries []DirectoryEntry
	for _, f := range children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, err := s.hk.DecryptName(idCtx(id), f.Name)
		if err != nil {
			return nil, fmt.Errorf("under %s: %w", path, err)
		}
		name := string(raw)
		vs, err := d.Versions(f.ID)
		if err != nil {
			return nil, err
		}
		if len(vs) == 0 {
			// Ancestors above the backup roots have no version metadata.
			entries = append(entries, DirectoryEntry{Name: name, IsDir: true, Type: syscall.S_IFDIR, Mode: "d", Backups: "-", DisplayName: name + "/"})
		} else if v, ok := listingVersion(vs, n); ok {
			entries = append(entries, s.versionEntry(v, name))
		}
	}
	slices.SortFunc(entries, func(a, b DirectoryEntry) int { return strings.Compare(a.Name, b.Name) })
	return entries, ctx.Err()
}

func (s *session) versionEntry(v db.Version, name string) DirectoryEntry {
	typ := v.Mode & syscall.S_IFMT
	e := DirectoryEntry{
		Name: name, DisplayName: name, Type: typ, IsDir: typ == syscall.S_IFDIR,
		Mode: modeString(v.Mode), Owner: s.ownerName(v.User, v.UID), Group: s.ownerName(v.Grp, v.GID),
		Mtime: time.Unix(0, v.Mtime).Format(meta.TimeFormat), Backups: backupRange(v),
	}
	switch typ {
	case syscall.S_IFREG:
		e.Size = fmtSize(v.Size)
	case syscall.S_IFDIR:
		if name != "" {
			e.DisplayName += "/"
		}
	case syscall.S_IFLNK:
		if target, err := s.hk.DecryptName(idCtx(v.FileID), v.Symlink); err == nil {
			e.DisplayName += " -> " + string(target)
		}
	}
	return e
}
