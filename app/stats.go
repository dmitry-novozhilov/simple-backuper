package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/dmitry-novozhilov/simple-backuper/compression"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/part"
)

// statsMinRow is the plaintext below which an extension goes to the row
// of the others.
const statsMinRow = 1 << 20

// StatsOptions are the options of Stats.
type StatsOptions struct {
	Storage bool // show the age of retained file versions instead of compression
	TUI     bool // use the full screen

	prog *progress // tests: what the display would read
}

// Stats shows how the newest versions of the files compress, by extension:
// their plaintext, what their parts take in the storage, and the ratio of
// the frame bodies to the plaintext. This needs the keys of the config
// for the names. --storage shows retained history instead, without keys.
func Stats(ctx context.Context, env *Env, opts StatsOptions) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s, err := newSession(ctx, env)
	if err != nil {
		return err
	}
	title := "stats"
	if opts.Storage {
		title = "storage stats"
		err = s.keysFromMeta()
	} else {
		err = s.keysFromConfig()
	}
	if err != nil {
		return err
	}
	prog := opts.prog
	if prog == nil {
		prog = newProgress()
	}
	disp, err := s.show(opts.TUI, prog, cancel, title, s.cfg.Storage, "")
	if err != nil {
		return err
	}
	defer disp.stop()
	if opts.Storage {
		return s.showStorageStats(ctx, disp)
	}
	return s.withStatsDB(ctx, func(d *db.DB) error {
		return s.compressionStats(ctx, d, prog, disp)
	})
}

// Keep the local lock only while reading the database, not while the
// user is looking at the storage report.
func (s *session) withStatsDB(ctx context.Context, read func(*db.DB) error) error {
	flock, err := s.lockLocal()
	if err != nil {
		return err
	}
	defer flock.Close()
	s.setPhase("loading the database")
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	if st.empty() {
		return fmt.Errorf("storage %s holds no backups", s.cfg.Storage)
	}
	d, err := s.loadDB(ctx, st)
	if err != nil {
		return err
	}
	defer func() {
		d.Close()
		if err := s.keepCopy(); err != nil {
			s.env.errorf("keep a local copy of the database: %v\n", err)
		}
	}()
	return read(d)
}

func (s *session) compressionStats(ctx context.Context, d *db.DB, prog *progress, disp *display) error {
	env := s.env
	s.setPhase("reading the newest versions")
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
	prog.taskStage("reading the names", "files", int64(len(contents)), 0)
	for i, c := range contents {
		if i%1000 == 0 {
			if err := ctx.Err(); err != nil {
				return errors.New("interrupted")
			}
			prog.taskDo(func(t *taskView) { t.items = int64(i) })
		}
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
	disp.stop()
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
