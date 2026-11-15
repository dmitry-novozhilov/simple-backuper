package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/dmitry-novozhilov/simple-backuper/compression"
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
		e := byExt[compression.Ext(string(name))]
		if e == nil {
			e = &ext{name: compression.Ext(string(name))}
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
	zs, err := s.readStats(d, 0)
	if err != nil {
		env.errorf("the compression statistics do not read: %v\n", err)
	}
	rows := [][]string{{"ext", "files", "plain", "stored", "ratio", "measured", "decision"}}
	row := func(e *ext, measured, decision string) {
		name := e.name
		if name == "" {
			name = "(none)"
		}
		rows = append(rows, []string{name, fmt.Sprint(e.files), fmtSize(e.plain), fmtSize(e.stored),
			ratio(e.stored-e.frames*(part.HeaderLen+part.TagLen), e.plain), measured, decision})
	}
	for _, e := range exts {
		measured, decision := "-", "-"
		if zs != nil {
			measured, decision = judged(zs, zs.Class(compression.Extension, e.name, ""))
		}
		row(e, measured, decision)
	}
	if others.files > 0 {
		row(others, "", "")
	}
	row(total, "", "")
	env.printf("The newest versions of %d files, by extension:\n", total.files)
	table(env.out(), rows, 1, 2, 3, 4, 5)
	env.printf("ratio: frame bodies to plaintext, without the %d bytes of header and tag of each frame; 1.000 is stored as is\n", part.HeaderLen+part.TagLen)
	env.printf("(N others): extensions under %s each\n", fmtSize(statsMinRow))
	if zs == nil {
		env.printf("No compression statistics yet: backups gather them\n")
		return nil
	}
	env.printf("measured, decision: what the backups compressed of the extension, and what they do with it by the extension alone;\n")
	env.printf("    under %s measured a class is compressed at best, which measures it, and a file is judged first\n", fmtSize(zs.Min))
	env.printf("    by its extension with its signature, then by its signature, then by its extension\n")

	rows = [][]string{{"signature", "measured", "ratio", "decision"}}
	pairs := 0
	for _, c := range zs.Classes() {
		switch {
		case c.Kind == compression.Pair:
			pairs++
		case c.Kind == compression.Sig && c.Plain >= zs.Min:
			_, decision := judged(zs, &c)
			rows = append(rows, []string{c.Sig, fmtSize(c.Plain), ratio(c.Out, c.Plain), decision})
		}
	}
	env.printf("\nSignatures the backups measured %s or more of:\n", fmtSize(zs.Min))
	if len(rows) == 1 {
		env.printf("none\n")
	} else {
		table(env.out(), rows, 1, 2)
	}
	env.printf("signature: %s, or the first 4 bytes of a file in hex; the statistics also hold %d pairs of extension and signature\n", compression.Text, pairs)
	return nil
}

// ratio is out to plain with three decimals, "-" for nothing.
func ratio(out, plain int64) string {
	if plain == 0 {
		return "-"
	}
	return fmt.Sprintf("%.3f", float64(out)/float64(plain))
}

// judged is what a class has measured and what it decides, best when it
// has not measured enough to decide.
func judged(zs *compression.Stats, c *compression.Class) (measured, decision string) {
	if c == nil {
		return "-", "best"
	}
	if c.Plain >= zs.Min && !c.Worth() {
		return fmtSize(c.Plain), "as is"
	}
	return fmtSize(c.Plain), "best"
}
