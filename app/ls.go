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
	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

// LsOptions are the options of Ls.
type LsOptions struct {
	Path   string // a path in the backups; the backups themselves when empty
	Backup string // show only what this backup holds; all backups when empty
}

// Ls shows what the database holds (spec, section 10): the backups, the
// versions of a path and its entries. Only the keys of the config are
// needed, for the names.
func Ls(ctx context.Context, env *Env, opts LsOptions) error {
	s, err := openSession(ctx, env)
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
		d.Close()
		if err := s.keepCopy(dumps[len(dumps)-1]); err != nil {
			env.errorf("keep a local copy of the database: %v\n", err)
		}
	}()
	var n int64 // 0: every backup
	if opts.Backup != "" {
		b, err := findBackup(d, opts.Backup)
		if err != nil {
			return err
		}
		n = b.N
	}
	path := "/"
	if opts.Path == "" {
		backups, err := d.Backups()
		if err != nil {
			return err
		}
		env.printf("Backups:\n")
		rows := [][]string{{"N", "name", "started", "finished"}}
		for _, b := range backups {
			finished := b.Finished
			if finished == "" {
				finished = "unfinished, the next backup continues it"
			}
			rows = append(rows, []string{fmt.Sprint(b.N), b.Name, b.Started, finished})
		}
		table(env.out(), rows, 0)
	} else {
		if !filepath.IsAbs(opts.Path) {
			return fmt.Errorf("path %q is not absolute", opts.Path)
		}
		path = filepath.Clean(opts.Path)
	}
	fileID, err := s.lookup(d, path)
	if err != nil {
		return err
	}
	if fileID != 0 {
		versions, err := d.Versions(fileID)
		if err != nil {
			return err
		}
		rows := [][]string{{"mode", "owner", "group", "size", "mtime", "backups", ""}}
		for _, v := range versions {
			if n == 0 || v.FirstN <= n && n <= v.LastN {
				rows = append(rows, s.versionRow(v, ""))
			}
		}
		env.printf("\nVersions of %s:\n", path)
		if len(rows) == 1 {
			env.printf("none in backup %d\n", n)
		} else {
			table(env.out(), rows, 3)
		}
	}
	children, err := d.Children(fileID)
	if err != nil {
		return err
	}
	type entry struct {
		name string
		v    db.Version
		bare bool // a directory above the roots: a row without versions
	}
	var entries []entry
	for _, f := range children {
		name, err := s.hk.DecryptName(idCtx(fileID), f.Name)
		if err != nil {
			return fmt.Errorf("under %s: %w", path, err)
		}
		versions, err := d.Versions(f.ID)
		if err != nil {
			return err
		}
		if len(versions) == 0 {
			entries = append(entries, entry{name: string(name), bare: true})
			continue
		}
		// The version of the backup asked for, else the newest.
		for i := len(versions) - 1; i >= 0; i-- {
			if v := versions[i]; n == 0 || v.FirstN <= n && n <= v.LastN {
				entries = append(entries, entry{name: string(name), v: v})
				break
			}
		}
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	env.printf("\nEntries of %s", path)
	if n > 0 {
		env.printf(" in backup %d", n)
	}
	env.printf(":\n")
	if len(entries) == 0 {
		env.printf("none\n")
		return nil
	}
	rows := [][]string{{"mode", "owner", "group", "size", "mtime", "backups", "name"}}
	for _, e := range entries {
		if e.bare {
			rows = append(rows, []string{"d", "", "", "", "", "-", e.name + "/"})
		} else {
			rows = append(rows, s.versionRow(e.v, e.name))
		}
	}
	table(env.out(), rows, 3)
	return nil
}

// versionRow is a row of a version: mode, owner, group, size, mtime, the
// backups holding it, and the name with the target of a symlink.
func (s *session) versionRow(v db.Version, name string) []string {
	size := ""
	if v.Mode&syscall.S_IFMT == syscall.S_IFREG {
		size = fmtSize(v.Size)
	}
	backups := fmt.Sprint(v.FirstN)
	if v.LastN != v.FirstN {
		backups += "-" + fmt.Sprint(v.LastN)
	}
	switch v.Mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		if name != "" {
			name += "/"
		}
	case syscall.S_IFLNK:
		if target, err := s.hk.DecryptName(idCtx(v.FileID), v.Symlink); err == nil {
			name += " -> " + string(target)
		}
	}
	return []string{modeString(v.Mode), s.ownerName(v.User, v.UID), s.ownerName(v.Grp, v.GID), size,
		time.Unix(0, v.Mtime).Format(meta.TimeFormat), backups, name}
}
