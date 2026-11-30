package app

import (
	"bytes"
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

// sampleScreen is a backup well under way.
func sampleScreen() screen {
	now := time.Date(2026, 11, 12, 10, 30, 0, 0, time.Local)
	v := view{n: 3, name: "nightly", storage: "s3://bucket/laptop", started: now.Add(-12 * time.Minute),
		items: 1200, path: "/home/me/docs/a.txt", workDone: 500 << 20,
		file: "/home/me/videos/holiday.mkv", fileSize: 400 << 20, fileRead: 100 << 20,
		plainNew: 300 << 20, storedNew: 100 << 20, plainOld: 200 << 20,
		spaceUsed: 60e9, spaceLimit: 100e9, deletedVersions: 2, deletedBytes: 1e9,
		checkpoints: 1, lastCheckpoint: now.Add(-3 * time.Minute), checkpointSize: 4e6, nextCheckpoint: now.Add(7 * time.Minute),
		exts: map[string]extStat{"txt": {3, 200 << 20, 40 << 20, 0}, "mkv": {1, 100 << 20, 100<<20 + 1024, 100 << 20}, "": {1, 0, 0, 0}}}
	v.stats.unchanged, v.stats.added, v.stats.failed = 1000, 150, 2
	// 0.01 s a file and 0.1 s a MiB; 1197 other paths in 119.7 s, so
	// 0.1 s each. Left: 200 files, 500 MiB and 1000 other paths, 152 s.
	v.fit.add(1<<20, 110*time.Millisecond)
	v.fit.add(101<<20, 10110*time.Millisecond)
	v.filesDone = 100
	v.upWaiting, v.upEarlier = 3, 2
	v.walkStarted, v.fileStarted = now.Add(-139920*time.Millisecond), now.Add(-10*time.Second)
	for i := 0; i < mapCells/4; i++ {
		v.fileMap[i][mapUploaded] = 1
	}
	return screen{v: v, now: now, rate: 10 << 20,
		up: upScreen{known: true, max: 8, budget: 256 << 20, parts: 6, bytes: 150 << 20, counts: true}, upRate: 3 << 20, upBusy: 0.94,
		scan: scanView{items: 2400, bytes: 5e9, toRead: 1000 << 20, toReadFiles: 300, done: true},
		events: []event{{now, evStored, "/home/me/docs/" + strings.Repeat("deep/", 30) + "a.txt", "stored in 1 parts: 1 new, 0 reused, 0 splits"}, {now, evError, "", "/home/me/secret: permission denied"},
			{now, evUpkeep, "", "pack 0102030405 written: 3 parts, 1.0 MB"}, {now, evDeleted, "/home/me/old.txt", "version of backups 1-2 deleted for space, 5.0 KB freed"}}}
}

func TestRenderStatus(t *testing.T) {
	s := sampleScreen()
	l := renderStatus(s, 120).render(120, noColor)
	if want := "█50.0% · 524.3 MB of 1.0 GB · 10.5 MB/s · Walk ETA 2m32s · 1200 of 2400 paths · /home/me/videos/holiday.mkv░"; !strings.HasPrefix(l, want) {
		t.Errorf("status line %q, want it to start with %q", l, want)
	}
	if n := utf8.RuneCountInString(l); n != 120 {
		t.Errorf("status line of %d cells in 120", n)
	}
	// The bar is the progress: half of it done.
	if b := renderStatus(s, 120); b[0].st != plain.on(green)|fillCell {
		t.Errorf("status line starts with %v", b[0])
	}
	if l := renderStatus(s, 60).render(60, noColor); utf8.RuneCountInString(l) != 60 || strings.Contains(l, "holiday") {
		t.Errorf("narrow status line %q", l)
	}
	s.scan.done = false
	if l := renderStatus(s, 120).render(120, noColor); !strings.Contains(l, "counting… · 524.3 MB read · 1200 paths") || strings.Contains(l, "ETA") {
		t.Errorf("status line while counting: %q", l)
	}
	s.phase = "saving the database"
	if l := renderStatus(s, 120).render(120, noColor); !strings.Contains(l, "saving the database…") || strings.ContainsAny(l, "%█") || strings.Contains(l, "holiday") {
		t.Errorf("status line in a phase, without the file last read: %q", l)
	}
}

// The same measured phase replaces walk or task progress in both displays.
func TestRenderDatabaseUpload(t *testing.T) {
	s := sampleScreen()
	s.task = sampleTask().task
	s.phase, s.phaseDone, s.phaseTotal = "uploading the database", 2e6, 5e6
	const width = 100
	var rows []tline
	rows = append(rows, renderStatus(s, width), renderTaskStatus(s, width))
	for _, screen := range [][]tline{renderTUI(s, width, 24), renderTaskTUI(s, width, 24)} {
		for _, l := range screen {
			if len(l) > 0 && l[0] == label("Progress") {
				rows = append(rows, l[1:])
			}
		}
	}
	if len(rows) != 4 {
		t.Fatalf("found %d progress bars, want 4", len(rows))
	}
	for _, row := range rows {
		if got := row.render(width, noColor); !strings.Contains(got, "40.0% · 2.0 MB of 5.0 MB · uploading the database…") {
			t.Errorf("upload progress: %q", got)
		}
		filled := 0
		for _, seg := range row {
			switch seg.st >> bgShift & 15 {
			case green:
				filled += utf8.RuneCountInString(seg.text)
			case gray:
			default:
				t.Errorf("text outside upload bar: %q", seg.text)
			}
		}
		if filled != row.width()*2/5 {
			t.Errorf("%d of %d upload cells filled, want 40%%", filled, row.width())
		}
	}
}

func TestRenderUpkeepProgress(t *testing.T) {
	p := newProgress()
	s := sampleScreen()
	v := s.v
	v.workDone = s.scan.toRead
	p.set(v)
	deadline := s.now.Add(5 * time.Minute)
	p.upkeepStage(deadline, 3, 4, "packing small parts")
	p.upkeepPlan(120, "parts")
	p.upkeepAdvance(30)
	assert := func(now time.Time, want string) {
		t.Helper()
		s := p.read(now)
		const width = 100
		status := renderStatus(s, width).render(width, noColor)
		for _, line := range []string{status, renderTUI(s, width, 24)[2].render(width, noColor)} {
			if !strings.Contains(line, want) || strings.Contains(line, "100%") || strings.Contains(line, "100.0%") || strings.Contains(line, "ETA") {
				t.Errorf("progress %q, want %q without the walk's ETA or percentage", line, want)
			}
		}
	}
	assert(s.now, "Upkeep 3/4 · budget left 5m00s · 30/120 parts · packing small parts")
	p.setPhase("saving the database")
	assert(deadline, "Upkeep 3/4 · budget expired · 30/120 parts · saving the database")
	p.upkeepStage(deadline, 4, 4, "compressing old parts again")
	assert(deadline, "Upkeep 4/4 · budget expired · compressing old parts again")
	p.endUpkeep()
	p.setPhase("uploading the database")
	assert(deadline, "uploading the database…")
	if line := renderStatus(p.read(deadline), 100).render(100, noColor); strings.Contains(line, "budget") || strings.ContainsRune(line, '█') {
		t.Errorf("final upload shows stale upkeep progress: %q", line)
	}
}

// The palette follows the environment, and 256 colors draw the cells of
// bars with fixed colors, the eighths block in that of the cells done.
func TestPalette(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		want palette
	}{
		{map[string]string{"TERM": "xterm"}, colors16},
		{map[string]string{"TERM": "xterm-256color"}, colors256},
		{map[string]string{"TERM": "tmux-256color"}, colors256},
		{map[string]string{"TERM": "xterm-kitty", "COLORTERM": "truecolor"}, colors256},
		{map[string]string{"TERM": "linux"}, colors16},
		{map[string]string{"TERM": "xterm-256color", "NO_COLOR": "1"}, noColor},
		{map[string]string{"TERM": "dumb"}, noColor},
	} {
		if got := terminalPalette(func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("palette for %v: %d, want %d", c.env, got, c.want)
		}
	}
	b := progressBar(10, 35.0/80, green).draw("a")
	if l := b.render(10, colors256); l != "\x1b[48;5;35m \x1b[0m\x1b[38;5;16m\x1b[48;5;35ma\x1b[0m\x1b[48;5;35m  \x1b[0m\x1b[38;5;35m\x1b[48;5;240m▍\x1b[0m\x1b[48;5;240m     \x1b[0m" {
		t.Errorf("256 colors %q", l)
	}
	// Text outside bars keeps the colors of the theme.
	if l := (tline{{green, "stored"}}).render(10, colors256); l != "\x1b[32mstored\x1b[0m" {
		t.Errorf("text in 256 colors %q", l)
	}
}

func TestRenderTUI(t *testing.T) {
	s := sampleScreen()
	lines := renderTUI(s, 100, 34)
	if len(lines) != 34 {
		t.Fatalf("%d lines, want 34", len(lines))
	}
	var text []string
	for _, l := range lines {
		r := l.render(100, noColor)
		if n := utf8.RuneCountInString(r); n > 100 {
			t.Errorf("line of %d cells: %q", n, r)
		}
		text = append(text, r)
	}
	all := strings.Join(text, "\n")
	for _, want := range []string{`backup 3 "nightly"`, "00:12:00", "50.0% · Walk ETA 2m32s · 10.5 MB/s · 524.3 MB of 1.0 GB to read · 1200 of 2400 paths",
		"524.3 MB read: 314.6 MB new · 209.7 MB already in the storage", "3.00×",
		"1000 unchanged · 150 new versions", "60.0 GB of 100.0 GB", "freed 1.0 GB by deleting 2 versions",
		"1 times, last 3m00s ago",
		"6 of 8 sending, 157.3 MB · 3.1 MB/s · 94% full · 3 versions wait · 2 of earlier files",
		"holiday.mkv", "104.9 MB of 419.4 MB", "Compression of new data by extension", ".txt", "5.00×", ".mkv",
		"Recent", "permission denied", "deep/a.txt  stored in 1 parts", "q: stop and save the progress",
		"upkeep  pack 0102030405 written", "deleted /home/me/old.txt  version of backups 1-2 deleted for space"} {
		if !strings.Contains(all, want) {
			t.Errorf("screen lacks %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "(none)") {
		t.Errorf("an extension without new data is listed:\n%s", all)
	}
	// How each extension was stored: compressed at best, or as is.
	for _, want := range []string{".txt · 5.00× · 209.7 MB → 41.9 MB · best · 3 files", ".mkv · 1.00× · 104.9 MB → 104.9 MB · as is · 1 files"} {
		if !strings.Contains(all, want) {
			t.Errorf("screen lacks %s:\n%s", want, all)
		}
	}
	if !strings.HasPrefix(text[len(text)-1], "q:") {
		t.Errorf("last line %q, want the keys", text[len(text)-1])
	}
	// A small terminal still gets its lines and the footer.
	s.stopping = true
	small := renderTUI(s, 40, 8)
	if len(small) != 8 || !strings.Contains(small[7].render(40, noColor), "Stopping") {
		t.Errorf("small screen: %d lines, last %q", len(small), small[len(small)-1].render(40, noColor))
	}
	// Before the backup begins: no number yet, the storage once known,
	// the time from the start of the command.
	early := screen{v: view{started: s.now.Add(-5 * time.Second), storage: "s3://bucket/laptop"}, now: s.now, phase: "comparing the database with the storage"}
	if l := renderTUI(early, 100, 10)[0].render(100, noColor); !strings.Contains(l, "simple-backuper  starting  → s3://bucket/laptop") || !strings.HasSuffix(l, "00:00:05") {
		t.Errorf("title before the backup begins: %q", l)
	}
	if l := renderTUI(screen{now: s.now}, 100, 10)[0].render(100, noColor); strings.TrimSpace(l) != "simple-backuper  starting" {
		t.Errorf("title with nothing known: %q", l)
	}
	// Colors only when asked for.
	if l := lines[2].render(100, colors16); !strings.Contains(l, "\x1b[") {
		t.Errorf("no escape codes with color: %q", l)
	}
}

func TestFileMap(t *testing.T) {
	var v view
	fill := func(from, to int, st mapState) {
		for i := from * mapCells / 8; i < to*mapCells/8; i++ {
			v.fileMap[i][st] = 1
		}
	}
	fill(0, 2, mapUploaded)
	fill(2, 3, mapUploading)
	fill(3, 4, mapOld)
	fill(4, 5, mapQueued)
	fill(5, 6, mapPacking)
	v.fileMap[6*mapCells/8][mapOld] = 1 // one cell of eight: most of the column is not read
	want := []style{green, green, blue, cyan, magenta, yellow, cyan, gray}
	if got := fileMap(&v, 8).cells; !slices.Equal(got, want) {
		t.Errorf("map %v, want %v", got, want)
	}
	if b := fileMap(&v, 300); len(b.cells) != 300 || b.draw("x").width() != 300 {
		t.Errorf("map of 300 cells: %d cells, drawn in %d", len(b.cells), b.draw("x").width())
	}
	if l := mapLegend(&v).render(200, noColor); l != "█ compressing  █ queued  █ uploading  █ uploaded  █ already stored  ░ not read" {
		t.Errorf("legend %q", l)
	}
	// A failed part shows however little of a column it takes.
	v.fileMap[1][mapFailed] = 1
	want[0] = red
	if got := fileMap(&v, 8).cells; !slices.Equal(got, want) {
		t.Errorf("map with a failed part %v, want %v", got, want)
	}
	if l := mapLegend(&v).render(200, noColor); !strings.Contains(l, "█ uploaded  █ failed  █ already stored") {
		t.Errorf("legend with a failed part %q", l)
	}
}

// Bars are backgrounds with text over them; a cell done in part is an
// eighths block over the color not done, so nothing is left blank.
func TestBar(t *testing.T) {
	b := progressBar(10, 35.0/80, green) // 4 cells and 3 eighths
	if want := []style{green, green, green, green, gray, gray, gray, gray, gray, gray}; !slices.Equal(b.cells, want) || b.part != 4 || b.eighths != 3 {
		t.Errorf("bar %v, part %d of %d eighths", b.cells, b.part, b.eighths)
	}
	same := func(got, want tline) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("drawn %v, want %v", got, want)
		}
	}
	same(b.draw(""), tline{{plain.on(green) | fillCell, "████"}, {green.on(gray) | partCell, "▍"}, {plain.on(gray) | fillCell, "░░░░░"}})
	if l := b.draw("").render(10, colors16); l != "\x1b[42m    \x1b[0m\x1b[32m\x1b[100m▍\x1b[0m\x1b[100m     \x1b[0m" {
		t.Errorf("in color %q", l)
	}
	if l := b.draw("").render(10, noColor); l != "████░░░░░░" {
		t.Errorf("without color %q", l)
	}
	// Text over the cell done in part takes the larger share: less than
	// half done here, so not done.
	same(b.draw("abcd"), tline{{plain.on(green) | fillCell, "█"}, {black.on(green), "abc"}, {white.on(gray), "d"}, {plain.on(gray) | fillCell, "░░░░░"}})
	b = progressBar(10, 38.0/80, green) // 4 cells and 6 eighths
	same(b.draw("abcd"), tline{{plain.on(green) | fillCell, "█"}, {black.on(green), "abcd"}, {plain.on(gray) | fillCell, "░░░░░"}})
	// Too long a text ends in an ellipsis and leaves the last cell.
	if l := b.draw("0123456789abc").render(20, noColor); l != "█0123456…░" {
		t.Errorf("long text %q", l)
	}
	if l := progressBar(2, 1, green).draw("abc").render(5, noColor); l != "██" {
		t.Errorf("text in a bar too short for it %q", l)
	}
	if b := shareBar(10, 3, 7, green, cyan); !slices.Equal(b.cells, []style{green, green, green, cyan, cyan, cyan, cyan, cyan, cyan, cyan}) {
		t.Errorf("share %v", b.cells)
	}
	if b := shareBar(4, 0, 0, green, cyan); !slices.Equal(b.cells, []style{gray, gray, gray, gray}) {
		t.Errorf("share of nothing %v", b.cells)
	}
}

// The map follows the new parts of the file from compression to the
// storage, and forgets those of a file it no longer shows.
func TestMapStates(t *testing.T) {
	b := &backup{prog: newProgress()}
	total := func() cell {
		var c cell
		for _, x := range b.live.fileMap {
			for k := range c {
				c[k] += x[k]
			}
		}
		return c
	}
	check := func(what string, want cell) {
		t.Helper()
		if got := total(); got != want {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	b.readStart("x", 1000)
	b.readFrame(300, true)
	b.readFrame(200, true)
	check("packing", cell{mapPacking: 500})
	b.partQueued()
	check("queued", cell{mapQueued: 500})
	b.partSent([32]byte{1})
	check("sent", cell{mapUploading: 500})
	b.readFrame(100, false)
	b.readFrame(400, true)
	b.readFrame(50, true) // the file grew since its stat
	check("next part", cell{mapUploading: 500, mapOld: 100, mapPacking: 450})
	b.partLanded([32]byte{1}, true)
	check("landed", cell{mapUploaded: 500, mapOld: 100, mapPacking: 450})
	b.partQueued()
	b.partSent([32]byte{2})
	b.partLanded([32]byte{2}, false)
	check("failed", cell{mapUploaded: 500, mapOld: 100, mapFailed: 450})

	// A part of x lands while y is read.
	b.partQueued()
	b.readStart("y", 1000)
	b.readFrame(1000, true)
	b.partQueued()
	b.partSent([32]byte{3})
	b.readEnd()
	b.readStart("z", 1000)
	b.readFrame(1000, false)
	b.partLanded([32]byte{3}, true)
	check("a part of another file", cell{mapOld: 1000})
	if len(b.inMap) != 0 {
		t.Errorf("%d parts still on the map", len(b.inMap))
	}
}

func TestReadAccounting(t *testing.T) {
	b := &backup{prog: newProgress()}
	b.readStart("x", 1000)
	b.readFrame(500, true)
	b.readFrame(250, false)
	b.readFrame(400, true) // the file grew since its stat
	var c cell
	for _, x := range b.live.fileMap {
		for k := range c {
			c[k] += x[k]
		}
	}
	if c != (cell{mapPacking: 900, mapOld: 250}) || b.live.workDone != 1150 || b.live.plainOld != 250 {
		t.Errorf("map %+v, done %d, old %d", c, b.live.workDone, b.live.plainOld)
	}
	b.readEnd()
	if s := b.prog.read(time.Now()); s.v.file != "" || s.v.workDone != 1150 {
		t.Errorf("published view: file %q, done %d", s.v.file, s.v.workDone)
	}
	b.workRead(true, 1150, 1000)
	b.workRead(false, 300, 300)
	b.workSkipped(true, 70)
	b.workSkipped(false, 80)
	if b.live.workExtra != 450 || b.live.workDone != 1220 || b.live.filesDone != 2 {
		t.Errorf("extra %d, done %d, files done %d", b.live.workExtra, b.live.workDone, b.live.filesDone)
	}
	if f := b.live.fit; f.n != 1 || f.sx != 1150 || f.sy <= 0 {
		t.Errorf("the file read is not in the fit: %+v", f)
	}
	b.newData("txt", 100, 40, false)
	b.newData("txt", 100, 132, true)
	b.newFile("txt")
	if e := b.live.exts["txt"]; e.files != 1 || e.plain != 200 || e.stored != 172 || e.asIs != 100 || b.live.plainNew != 200 {
		t.Errorf("extension stats %+v", e)
	}
	if v := b.live; v.plainAsIs != 100 || v.storedAsIs != 132 || v.storedNew != 172 {
		t.Errorf("as is: %d of plaintext as %d, of %d stored", v.plainAsIs, v.storedAsIs, v.storedNew)
	}
}

func TestScan(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("a.txt", []byte("12345"))
	bs.write("sub/b.txt", []byte("123"))
	bs.write("skip/x", []byte("excluded"))
	bs.write("skip/keep/y", []byte("kept"))
	if err := syscall.Mkfifo(filepath.Join(bs.data, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(bs.data, "link")); err != nil {
		t.Fatal(err)
	}
	cfg := bs.keys(bs.cfg)
	roots, _, err := cfg.Roots()
	if err != nil {
		t.Fatal(err)
	}
	p := newProgress()
	scan(context.Background(), cfg, roots, time.Time{}, p)
	// data, a.txt, sub, sub/b.txt, skip/keep, skip/keep/y, fifo, link
	if s := p.read(time.Now()).scan; s.items != 8 || s.bytes != 12 || s.toRead != 12 || s.toReadFiles != 3 || !s.done {
		t.Errorf("scan %+v, want 8 paths, 12 bytes, 3 files, all to read", s)
	}
	// The walk visits the same paths; the fifo is skipped before the hook.
	walked := 0
	bs.mustBackup(BackupOptions{hook: func(e string) {
		if e == "file" {
			walked++
		}
	}})
	if walked != 7 {
		t.Errorf("walked %d paths with a version, want 7", walked)
	}
	// After the backup nothing older than its start is expected to be read.
	p = newProgress()
	scan(context.Background(), cfg, roots, time.Now().Add(time.Hour), p)
	if s := p.read(time.Now()).scan; s.toRead != 0 || s.toReadFiles != 0 || s.bytes != 12 {
		t.Errorf("scan with a later cutoff %+v", s)
	}
}

func TestDisplayStatusLine(t *testing.T) {
	var out, errOut, term bytes.Buffer
	prog := newProgress()
	d := newDisplay(&Env{Stdout: &out, Stderr: &errOut}, statusLine, &term, func() (int, int) { return 80, 24 }, prog, func() {})
	d.start()
	d.env.printf("a message\n")
	d.env.errorf("an error\n")
	d.stop()
	if out.String() != "a message\n" || errOut.String() != "an error\n" {
		t.Errorf("output %q, errors %q", out.String(), errOut.String())
	}
	if !strings.Contains(term.String(), "\r\x1b[K") || !strings.HasSuffix(term.String(), "\r\x1b[K") {
		t.Errorf("status line output %q", term.String())
	}
	d.env.printf("after\n")
	if !strings.HasSuffix(out.String(), "after\n") {
		t.Errorf("output after stop %q", out.String())
	}
}

func TestDisplayFullScreen(t *testing.T) {
	var out, errOut, term bytes.Buffer
	prog := newProgress()
	cancelled := false
	d := newDisplay(&Env{Stdout: &out, Stderr: &errOut}, fullScreen, &term, func() (int, int) { return 100, 30 }, prog, func() { cancelled = true })
	d.restoreTerm = func() { term.WriteString("<restored>") }
	d.start()
	d.env.printf("a message\n")
	d.env.errorf("first error\nsecond error\n")
	d.key('q')
	if !cancelled || !prog.read(time.Now()).stopping {
		t.Error("the first key press did not stop the backup")
	}
	d.draw()
	d.stop()
	if out.Len() != 0 {
		t.Errorf("stdout while on the full screen: %q", out.String())
	}
	if errOut.String() != "first error\nsecond error\n" {
		t.Errorf("errors after the full screen %q", errOut.String())
	}
	s := prog.read(time.Now())
	if len(s.events) != 3 || s.events[0].kind != evInfo || s.events[2].kind != evError {
		t.Errorf("events %+v", s.events)
	}
	if !strings.Contains(term.String(), "\x1b[H") || !strings.Contains(term.String(), "Stopping") || !strings.HasSuffix(term.String(), "<restored>") {
		t.Errorf("screen output %q", term.String())
	}
}

// The uploads line before the walk, and cut to a narrow screen.
func TestUploadsLine(t *testing.T) {
	s := sampleScreen()
	if l := uploadsLine(screen{}, 60).render(80, noColor); l != "Uploads   none yet" {
		t.Errorf("before the walk: %q", l)
	}
	l := uploadsLine(s, 40).render(80, noColor)
	if !strings.HasPrefix(l, "Uploads   █6 of 8 sending, 157.3 MB") || !strings.Contains(l, "…") || utf8.RuneCountInString(l) != labelW+40 {
		t.Errorf("narrow: %q", l)
	}
	// Parts of earlier files are among those sending, which the display
	// reads later than the walk counted them.
	s.up.parts = 1
	if l := uploadsLine(s, 200).render(300, noColor); !strings.Contains(l, " · 1 of earlier files") {
		t.Errorf("more parts of earlier files than sending: %q", l)
	}
	// The budget is named when it holds the next part back.
	s.up.parts, s.up.bytes = 2, 250<<20
	if l := uploadsLine(s, 100).render(200, noColor); !strings.Contains(l, "2 of 8 sending, 262.1 MB of 268.4 MB · ") {
		t.Errorf("held back by the budget: %q", l)
	}
	// Without a rate the line goes without it; the bar is how full the
	// uploads were.
	s.upRate, s.upBusy = 0, 0.5
	bar := uploadsLine(s, 40)
	if l := bar.render(80, noColor); strings.Contains(l, "/s") {
		t.Errorf("rate without a count: %q", l)
	}
	if l := bar.render(200, colors16); strings.Count(l, bgCodes[blue]) == 0 {
		t.Errorf("no blue in the bar: %q", l)
	}
}

// The uploads' rate and fullness are averages over the last half minute.
func TestUploadRate(t *testing.T) {
	d := &progressSampler{}
	now := time.Now()
	if r, b := d.uploadRate(screen{now: now}); r != 0 || b != 0 {
		t.Errorf("before the walk: %v, %v", r, b)
	}
	s := screen{now: now, up: upScreen{known: true, max: 4, budget: 1000, counts: true}}
	for i := 0; i <= 40; i++ {
		s.now = now.Add(time.Duration(i) * time.Second)
		s.up.sent = int64(i) * 500
		s.up.parts = 4 // full by count for the first 20 s, then empty
		if i > 20 {
			s.up.parts = 0
		}
		d.uploadRate(s)
	}
	r, b := d.uploadRate(s)
	if r < 499 || r > 501 {
		t.Errorf("rate %v, want 500", r)
	}
	// Samples of 10..40 s: 11 full, 20 empty.
	if b < 0.33 || b > 0.38 {
		t.Errorf("fullness %v, want about 11/31", b)
	}
	// The budget fills before the count does.
	if b := (upScreen{max: 8, budget: 100, parts: 1, bytes: 90}).busy(); b != 0.9 {
		t.Errorf("busy by bytes %v, want 0.9", b)
	}
	if b := (upScreen{max: 8, budget: 100, parts: 1, bytes: 300}).busy(); b != 1 {
		t.Errorf("busy over the budget %v, want 1", b)
	}
	// A storage that does not count gives no rate.
	s.up.counts = false
	s.now = s.now.Add(time.Second)
	if r, _ := d.uploadRate(s); r != 0 {
		t.Errorf("rate without a count %v", r)
	}
}

func TestDisplayRate(t *testing.T) {
	d := &progressSampler{}
	now := time.Now()
	s := screen{now: now}
	if r := d.rate(s); r != 0 {
		t.Errorf("rate of one sample %v", r)
	}
	for i := 1; i <= 10; i++ {
		s.now, s.v.workDone = now.Add(time.Duration(i)*time.Second), int64(i)*1000
		d.rate(s)
	}
	if r := d.rate(s); r < 999 || r > 1001 {
		t.Errorf("rate %v, want 1000", r)
	}
}

func TestCostFit(t *testing.T) {
	sec := func(x float64) time.Duration { return time.Duration(x * float64(time.Second)) }
	for _, c := range []struct {
		name          string
		files         [][2]float64 // size, seconds
		file, perByte float64
	}{
		{"one file", [][2]float64{{1000, 2}}, 0, 0.002},
		{"the same size", [][2]float64{{1000, 2}, {1000, 4}}, 0, 0.003},
		{"empty files", [][2]float64{{0, 2}, {0, 4}}, 3, 0},
		{"a line", [][2]float64{{0, 1}, {100, 2}, {200, 3}}, 1, 0.01},
		{"slower when smaller", [][2]float64{{10, 5}, {1000, 1}}, 3, 0},
		{"a line below 0", [][2]float64{{100, 0.1}, {200, 1}}, 0, 210.0 / 5e4},
	} {
		var f costFit
		for _, x := range c.files {
			f.add(int64(x[0]), sec(x[1]))
		}
		file, perByte, ok := f.costs()
		if !ok || math.Abs(file-c.file) > 1e-6 || math.Abs(perByte-c.perByte) > 1e-9 {
			t.Errorf("%s: %v s a file, %v s a byte, %v; want %v, %v", c.name, file, perByte, ok, c.file, c.perByte)
		}
	}
	if _, _, ok := (costFit{}).costs(); ok {
		t.Error("costs without a file")
	}
}

// A directory of small files is slow in bytes per second, but the ETA
// prices it per file and the large files left per byte.
func TestETA(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.Local)
	var v view
	// 50 files of 1 GB at 100 MB/s, then 2000 of 10 kB at 5 ms each.
	var spent time.Duration
	for i := 0; i < 2050; i++ {
		size, d := int64(1e9), 10*time.Second
		if i >= 50 {
			size, d = 1e4, 5100*time.Microsecond
		}
		v.fit.add(size, d)
		v.workDone += size
		spent += d
	}
	v.items, v.filesDone = 2050, 2050
	v.walkStarted = now.Add(-spent)
	// Left: 10000 more small files and 100 large ones.
	s := screen{v: v, now: now, rate: 1e4 / 0.0051,
		scan: scanView{items: 12150, toRead: v.workDone + 100*1e9 + 10000*1e4, toReadFiles: 12150, done: true}}
	eta, ok := s.eta()
	want := 0.005*10100 + 1e-8*(100*1e9+10000*1e4)
	if !ok || math.Abs(eta.Seconds()-want) > want/100 {
		t.Errorf("ETA %v, %v; want %.0fs", eta, ok, want)
	}

	// Unknown while counting, and before any file was read with some left.
	s.scan.done = false
	if _, ok := s.eta(); ok {
		t.Error("ETA while counting")
	}
	s = screen{v: view{items: 10, walkStarted: now.Add(-time.Second)}, now: now, scan: scanView{items: 20, toRead: 100, toReadFiles: 1, done: true}}
	if _, ok := s.eta(); ok {
		t.Error("ETA before the first file read")
	}
	// Paths left that are not to be read go at the pace of those walked.
	s.scan.toRead, s.scan.toReadFiles = 0, 0
	if eta, ok := s.eta(); !ok || eta != time.Second {
		t.Errorf("ETA of other paths %v, %v; want 1s", eta, ok)
	}
}
