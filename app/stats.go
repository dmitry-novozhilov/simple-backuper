package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/dmitry-novozhilov/simple-backuper/compression"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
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
		return fmt.Errorf(i18n.T("storage %s holds no backups"), s.cfg.Storage)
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

type extensionStats struct {
	Name                         string
	Files, Plain, Stored, Frames int64
	Measured                     int64
	HasMeasurement, AsIs         bool
}

type compressionReport struct {
	Extensions []extensionStats
	Others     extensionStats
	OtherCount int
	Total      extensionStats
	Min        int64
	Signatures []compression.Class
	PairCount  int
}

func (s *session) compressionStats(ctx context.Context, d *db.DB, prog *progress, disp *display) error {
	data, err := s.collectCompression(ctx, d, prog)
	if err != nil {
		return err
	}
	disp.stop()
	data.render(s.env)
	return nil
}

func (s *session) collectCompression(ctx context.Context, d *db.DB, prog *progress) (*compressionReport, error) {
	s.setPhase("reading the newest versions")
	files, err := d.AllFiles()
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]db.File, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	contents, err := d.NewestContents(ctx)
	if err != nil {
		return nil, err
	}
	byExt := map[string]*extensionStats{}
	if prog != nil {
		prog.taskStage("reading the names", "files", int64(len(contents)), 0)
	}
	for i, c := range contents {
		if i%1000 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, errors.New("interrupted")
			}
			if prog != nil {
				prog.taskDo(func(t *taskView) { t.items = int64(i) })
			}
		}
		f, ok := byID[c.FileID]
		if !ok {
			return nil, fmt.Errorf("version of file %d, which the database lacks", c.FileID)
		}
		name, err := s.hk.DecryptName(idCtx(f.ParentID), f.Name)
		if err != nil {
			return nil, fmt.Errorf("file %d: %w", f.ID, err)
		}
		extension := compression.Ext(string(name))
		e := byExt[extension]
		if e == nil {
			e = &extensionStats{Name: extension}
			byExt[extension] = e
		}
		e.Files++
		e.Plain += c.Size
		e.Stored += c.Stored
		e.Frames += c.Frames
	}
	if prog != nil {
		prog.taskDo(func(t *taskView) { t.items = int64(len(contents)) })
	}
	data := &compressionReport{}
	zs, err := s.readStats(d, 0)
	if err != nil {
		s.env.errorf("the compression statistics do not read: %v\n", err)
	}
	if zs != nil {
		data.Min = zs.Min
		for _, c := range zs.Classes() {
			switch {
			case c.Kind == compression.Pair:
				data.PairCount++
			case c.Kind == compression.Sig && c.Plain >= data.Min:
				data.Signatures = append(data.Signatures, c)
			}
		}
	}
	for _, e := range byExt {
		data.Total.add(e)
		if e.Plain < statsMinRow {
			data.OtherCount++
			data.Others.add(e)
			continue
		}
		if zs != nil {
			if c := zs.Class(compression.Extension, e.Name, ""); c != nil {
				e.Measured, e.HasMeasurement = c.Plain, true
				e.AsIs = c.Plain >= zs.Min && !c.Worth()
			}
		}
		data.Extensions = append(data.Extensions, *e)
	}
	slices.SortFunc(data.Extensions, func(a, b extensionStats) int {
		return cmp.Or(cmp.Compare(b.Plain, a.Plain), cmp.Compare(a.Name, b.Name))
	})
	return data, nil
}

func (e *extensionStats) add(other *extensionStats) {
	e.Files += other.Files
	e.Plain += other.Plain
	e.Stored += other.Stored
	e.Frames += other.Frames
}

func (data *compressionReport) render(env *Env) {
	rows := [][]string{{"ext", "files", "plain", "stored", "ratio", "measured", "decision"}}
	row := func(e extensionStats, measured, decision string) {
		name := e.Name
		if name == "" {
			name = i18n.T("(none)")
		}
		rows = append(rows, []string{name, fmt.Sprint(e.Files), fmtSize(e.Plain), fmtSize(e.Stored),
			ratio(e.Stored-e.Frames*(part.HeaderLen+part.TagLen), e.Plain), measured, decision})
	}
	for _, e := range data.Extensions {
		measured, decision := "-", "-"
		if data.Min > 0 {
			decision = i18n.T("best")
			if e.HasMeasurement {
				measured = fmtSize(e.Measured)
			}
			if e.AsIs {
				decision = i18n.T("as is")
			}
		}
		row(e, measured, decision)
	}
	if data.Others.Files > 0 {
		others := data.Others
		others.Name = fmt.Sprintf(i18n.T("(%d others)"), data.OtherCount)
		row(others, "", "")
	}
	total := data.Total
	total.Name = i18n.T("total")
	row(total, "", "")
	env.showTable(fmt.Sprintf(i18n.T("The newest versions of %d files, by extension"), total.Files), rows, "", 1, 2, 3, 4, 5)
	env.printf("ratio: frame bodies to plaintext, without the %d bytes of header and tag of each frame; 1.000 is stored as is\n", part.HeaderLen+part.TagLen)
	env.printf("(N others): extensions under %s each\n", fmtSize(statsMinRow))
	if data.Min == 0 {
		env.printf("No compression statistics yet: backups gather them\n")
		return
	}
	env.printf("measured, decision: what the backups compressed of the extension, and what they do with it by the extension alone;\n")
	env.printf("    under %s measured a class is compressed at best, which measures it, and a file is judged first\n", fmtSize(data.Min))
	env.printf("    by its extension with its signature, then by its signature, then by its extension\n")

	rows = [][]string{{"signature", "measured", "ratio", "decision"}}
	for _, c := range data.Signatures {
		decision := i18n.T("best")
		if !c.Worth() {
			decision = i18n.T("as is")
		}
		rows = append(rows, []string{c.Sig, fmtSize(c.Plain), ratio(c.Out, c.Plain), decision})
	}
	env.showTable("\n"+fmt.Sprintf(i18n.T("Signatures the backups measured %s or more of"), fmtSize(data.Min)), rows, i18n.T("none"), 1, 2)
	env.printf("signature: %s, or the first 4 bytes of a file in hex; the statistics also hold %d pairs of extension and signature\n", compression.Text, data.PairCount)
}

// ratio is out to plain with three decimals, "-" for nothing.
func ratio(out, plain int64) string {
	if plain == 0 {
		return "-"
	}
	return fmt.Sprintf("%.3f", float64(out)/float64(plain))
}
