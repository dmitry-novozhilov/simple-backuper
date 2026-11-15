package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/part"
)

// statsMinRow is the plaintext below which an extension goes to the row
// of the others.
const statsMinRow = 1 << 20

// Stats shows how the newest versions of the files compress, by extension:
// their plaintext, what their parts take in the storage, and the ratio of
// the frame bodies to the plaintext. Only the keys of the config are
// needed, for the names.
func Stats(ctx context.Context, env *Env) error {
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
	files, err := d.AllFiles()
	if err != nil {
		return err
	}
	byID := make(map[int64]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	contents, err := d.NewestContents()
	if err != nil {
		return err
	}
	type ext struct {
		name                         string
		files, plain, stored, frames int64
	}
	byExt := map[string]*ext{}
	for _, c := range contents {
		f, ok := byID[c.FileID]
		if !ok {
			return fmt.Errorf("version of file %d, which the database lacks", c.FileID)
		}
		name, err := s.hk.DecryptName(idCtx(f.ParentID), f.Name)
		if err != nil {
			return fmt.Errorf("file %d: %w", f.ID, err)
		}
		e := byExt[config.Ext(string(name))]
		if e == nil {
			e = &ext{name: config.Ext(string(name))}
			byExt[e.name] = e
		}
		e.files++
		e.plain += c.Size
		e.stored += c.Stored
		e.frames += c.Frames
	}
	var exts []*ext
	others, total := &ext{}, &ext{name: "total"}
	nOthers := 0
	add := func(to, e *ext) {
		to.files += e.files
		to.plain += e.plain
		to.stored += e.stored
		to.frames += e.frames
	}
	for _, e := range byExt {
		if e.plain < statsMinRow {
			nOthers++
			add(others, e)
		} else {
			exts = append(exts, e)
		}
		add(total, e)
	}
	others.name = fmt.Sprintf("(%d others)", nOthers)
	slices.SortFunc(exts, func(a, b *ext) int { return cmp.Or(cmp.Compare(b.plain, a.plain), cmp.Compare(a.name, b.name)) })
	rows := [][]string{{"ext", "files", "plain", "stored", "ratio", "level"}}
	row := func(e *ext, level string) {
		name := e.name
		if name == "" {
			name = "(none)"
		}
		ratio := "-"
		if e.plain > 0 {
			ratio = fmt.Sprintf("%.3f", float64(e.stored-e.frames*(part.HeaderLen+part.TagLen))/float64(e.plain))
		}
		rows = append(rows, []string{name, fmt.Sprint(e.files), fmtSize(e.plain), fmtSize(e.stored), ratio, level})
	}
	for _, e := range exts {
		level, ok := s.cfg.Levels[e.name]
		if !ok {
			level = s.cfg.Default
		}
		row(e, fmt.Sprint(level))
	}
	if others.files > 0 {
		row(others, "")
	}
	row(total, "")
	env.printf("The newest versions of %d files, by extension:\n", total.files)
	table(env.out(), rows, 1, 2, 3, 4, 5)
	env.printf("ratio: frame bodies to plaintext, without the %d bytes of header and tag of each frame; 1.000 is stored as is\n", part.HeaderLen+part.TagLen)
	env.printf("level: the zstd level the config gives now; parts written earlier may have used another\n")
	env.printf("(N others): extensions under %s each\n", fmtSize(statsMinRow))
	return nil
}
