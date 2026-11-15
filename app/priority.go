package app

import (
	"fmt"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

// refreshPriorities gives every file of the database the priority the
// config gives its path now, as the walk would (spec, section 8). It runs
// before the deletion queue is built: the walk alone updates only the
// paths it reaches, so a file gone from the disk, or one the config no
// longer covers, would keep the priority of the backup that last saw it
// and be deleted for space with the files of that priority instead of
// first. It returns the number of files whose priority changed.
func (b *backup) refreshPriorities() (int, error) {
	b.prog.setPhase("updating priorities from the config")
	files, err := b.d.AllFiles()
	if err != nil {
		return 0, err
	}
	children := map[int64][]int{}
	for i, f := range files {
		children[f.ParentID] = append(children[f.ParentID], i)
	}
	changed := map[int64]int{}
	var walk func(parentID int64, dir string)
	walk = func(parentID int64, dir string) {
		for _, i := range children[parentID] {
			f := &files[i]
			name, err := b.hk.DecryptName(idCtx(parentID), f.Name)
			if err != nil {
				// Its priority and those under it stay as they are.
				b.fail(fmt.Sprintf("%s/<file %d>", dir, f.ID), fmt.Errorf("decrypt the name to update its priority: %w", err))
				continue
			}
			path := dir + "/" + string(name)
			if p := b.cfg.Priority(path); p != f.Priority {
				changed[f.ID] = p
			}
			walk(f.ID, path)
		}
	}
	walk(0, "")
	if err := b.d.SetPriorities(changed); err != nil {
		return 0, err
	}
	// Since when a path is left out: its versions go a week later.
	return len(changed), b.d.MarkExcluded(b.live.started.Format(meta.TimeFormat))
}
