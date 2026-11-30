package app

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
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
	return withListingDB(ctx, env, func(s *session, d *db.DB) error {
		return ls(ctx, env, opts, s, d)
	})
}

func ls(ctx context.Context, env *Env, opts LsOptions, s *session, d *db.DB) error {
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
		rows := [][]string{{"N", "name", "started", "finished"}}
		for _, b := range backups {
			finished := b.Finished
			if finished == "" {
				finished = i18n.T("unfinished, the next backup continues it")
			}
			rows = append(rows, []string{fmt.Sprint(b.N), b.Name, b.Started, finished})
		}
		env.showTable(i18n.T("Backups"), rows, "", 0)
	} else {
		if !filepath.IsAbs(opts.Path) {
			return fmt.Errorf(i18n.T("path %q is not absolute"), opts.Path)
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
				rows = append(rows, s.versionEntry(v, "").row())
			}
		}
		env.showTable("\n"+fmt.Sprintf(i18n.T("Versions of %s"), path), rows, fmt.Sprintf(i18n.T("none in backup %d"), n), 3)
	}
	entries, err := s.directoryEntries(ctx, d, path, fileID, n)
	if err != nil {
		return err
	}
	heading := fmt.Sprintf(i18n.T("Entries of %s"), path)
	if n > 0 {
		heading = fmt.Sprintf(i18n.T("Entries of %s in backup %d"), path, n)
	}
	rows := [][]string{{"mode", "owner", "group", "size", "mtime", "backups", "name"}}
	for _, e := range entries {
		rows = append(rows, e.row())
	}
	env.showTable("\n"+heading, rows, i18n.T("none"), 3)
	return nil
}

func (e DirectoryEntry) row() []string {
	return []string{e.Mode, e.Owner, e.Group, e.Size, e.Mtime, e.Backups, e.DisplayName}
}
