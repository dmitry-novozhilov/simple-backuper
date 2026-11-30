package app

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

// The pictures of the progress display, as pure functions of a screen so
// that they are tested without a terminal: renderStatus for the status
// line, renderTUI for the full screen. One rune is taken as one cell.

// Styled lines

// A style is a foreground in its low four bits and a background, for the
// cells of bars, in the next four, see on; fillCell and partCell mark
// bar cells.
type style int

const (
	plain style = iota
	bold
	dim
	green
	cyan
	yellow
	red
	blue
	magenta
	gray
	black
	white
)

const (
	bgShift = 4
	// fillCell is a bar cell without text: spaces in color, else its text,
	// the characters of the cells as drawn without color.
	fillCell style = 1 << 8
	// partCell is a bar cell done in part: an eighths block in color, else
	// a cell not done, as the eighths would leave a meaningless gap.
	partCell style = 1 << 9
)

var fgCodes = [...]string{plain: "", bold: "\x1b[1m", dim: "\x1b[2m", green: "\x1b[32m", cyan: "\x1b[36m",
	yellow: "\x1b[33m", red: "\x1b[31m", blue: "\x1b[34m", magenta: "\x1b[35m", gray: "\x1b[90m", black: "\x1b[30m", white: "\x1b[97m"}

var bgCodes = [...]string{green: "\x1b[42m", cyan: "\x1b[46m", yellow: "\x1b[43m", red: "\x1b[41m", blue: "\x1b[44m",
	magenta: "\x1b[45m", gray: "\x1b[100m", black: "\x1b[40m", white: "\x1b[107m"}

// on puts the foreground st on the background bg.
func (st style) on(bg style) style { return st&0xf | bg<<bgShift }

// A palette is what the terminal shows: no color, the 16 colors its theme
// sets, or the 256 of xterm, of which bars take fixed ones: a theme may
// make bright black, the gray of the 16, hardly differ from its background.
type palette int

const (
	noColor palette = iota
	colors16
	colors256
)

// terminalPalette tells the palette from the environment: NO_COLOR or a
// dumb terminal has none, COLORTERM or a TERM naming 256 colors has 256.
func terminalPalette(getenv func(string) string) palette {
	term, colorterm := getenv("TERM"), getenv("COLORTERM")
	switch {
	case getenv("NO_COLOR") != "" || term == "dumb":
		return noColor
	case colorterm == "truecolor" || colorterm == "24bit" || strings.Contains(term, "256color"):
		return colors256
	}
	return colors16
}

// xterm256 is the color of the 256 palette that bars use for each style:
// mid tones that read on dark and light themes alike.
var xterm256 = [...]int{green: 35, cyan: 38, yellow: 178, red: 160, blue: 26, magenta: 134, gray: 240, black: 16, white: 231}

func (st style) codes(p palette) string {
	fg, bg := st&0xf, st>>bgShift&0xf
	switch {
	case p == noColor:
		return ""
	case p == colors256 && bg != plain:
		// A bar cell: the eighths block's foreground matches the
		// background of the cells done, and the text is black or white.
		var codes string
		if fg != plain {
			codes = fmt.Sprintf("\x1b[38;5;%dm", xterm256[fg])
		}
		return codes + fmt.Sprintf("\x1b[48;5;%dm", xterm256[bg])
	}
	return fgCodes[fg] + bgCodes[bg]
}

type seg struct {
	st   style
	text string
}

type tline []seg

func (l *tline) add(st style, format string, args ...any) {
	*l = append(*l, seg{st, fmt.Sprintf(format, args...)})
}

func (l tline) width() int {
	n := 0
	for _, s := range l {
		n += utf8.RuneCountInString(s.text)
	}
	return n
}

// render cuts the line to w cells, with escape codes for the palette.
func (l tline) render(w int, p palette) string {
	var b strings.Builder
	for _, s := range l {
		if w <= 0 {
			break
		}
		text := s.text
		switch {
		case p != noColor && s.st&fillCell != 0:
			text = strings.Repeat(" ", utf8.RuneCountInString(text))
		case p == noColor && s.st&partCell != 0:
			text = "░"
		}
		if n := utf8.RuneCountInString(text); n > w {
			text = string([]rune(text)[:w])
		}
		w -= utf8.RuneCountInString(text)
		if codes := s.st.codes(p); codes != "" {
			b.WriteString(codes + text + "\x1b[0m")
		} else {
			b.WriteString(text)
		}
	}
	return b.String()
}

// spread puts right at the right edge of w cells.
func spread(left, right tline, w int) tline {
	pad := max(1, w-left.width()-right.width())
	return append(append(left, seg{plain, strings.Repeat(" ", pad)}), right...)
}

// Bars

// A bar is a row of cells colored by their background, with text over
// them as clickhouse-client draws its progress, so that the text needs no
// room of its own. Gray is what is not done. One cell may be done in
// part: the eighths block in the color done over the color of the cell,
// which leaves no gap between the two.
type bar struct {
	cells     []style // the color of each cell
	part      int     // the cell done in part, -1 if none
	eighths   int     // how much of it, 1 to 7
	partColor style
}

var eighths = []string{"", "▏", "▎", "▍", "▌", "▋", "▊", "▉"}

// progressBar is frac of w cells in st, to an eighth of a cell.
func progressBar(w int, frac float64, st style) bar {
	frac = min(max(frac, 0), 1)
	n := int(frac * float64(w) * 8)
	b := bar{cells: make([]style, w), part: -1}
	for i := range b.cells {
		b.cells[i] = gray
		if i < n/8 {
			b.cells[i] = st
		}
	}
	if n/8 < w && n%8 > 0 {
		b.part, b.eighths, b.partColor = n/8, n%8, st
	}
	return b
}

// shareBar shares w cells between a in sa and b in sb.
func shareBar(w int, a, b int64, sa, sb style) bar {
	bb := bar{cells: make([]style, w), part: -1}
	na := 0
	if a+b > 0 {
		na = int(float64(a)/float64(a+b)*float64(w) + 0.5)
	}
	for i := range bb.cells {
		switch {
		case a+b == 0:
			bb.cells[i] = gray
		case i < na:
			bb.cells[i] = sa
		default:
			bb.cells[i] = sb
		}
	}
	return bb
}

// ink is the color of text on a background.
func ink(bg style) style {
	if bg == green || bg == cyan || bg == yellow || bg == white {
		return black
	}
	return white
}

// draw puts text over the bar from its second cell, cut to fit with an
// ellipsis. A cell done in part under text takes the color of the larger
// share of it.
func (b bar) draw(text string) tline {
	runes := []rune(text)
	if room := len(b.cells) - 2; len(runes) > room {
		runes = append(runes[:max(room-1, 0)], '…')
		if room < 1 {
			runes = nil
		}
	}
	var l tline
	for i, c := range b.cells {
		var sg seg
		switch j := i - 1; {
		case j >= 0 && j < len(runes):
			bg := c
			if i == b.part && b.eighths >= 4 {
				bg = b.partColor
			}
			sg = seg{ink(bg).on(bg), string(runes[j])}
		case i == b.part:
			sg = seg{b.partColor.on(c) | partCell, eighths[b.eighths]}
		case c == gray:
			sg = seg{plain.on(c) | fillCell, "░"}
		default:
			sg = seg{plain.on(c) | fillCell, "█"}
		}
		if n := len(l); n > 0 && l[n-1].st == sg.st {
			l[n-1].text += sg.text
		} else {
			l = append(l, sg)
		}
	}
	return l
}

// mapLook is how the map draws each state and names it in the legend.
var mapLook = [mapStates]struct {
	st   style
	name string
}{
	mapPacking:   {yellow, "compressing"},
	mapQueued:    {magenta, "queued"},
	mapUploading: {blue, "uploading"},
	mapUploaded:  {green, "uploaded"},
	mapOld:       {cyan, "already stored"},
	mapFailed:    {red, "failed"},
}

// fileMap draws the file being read in w cells, each in the state most of
// its bytes are in, or failed if any is; what is not read yet is gray.
func fileMap(v *view, w int) bar {
	b := bar{cells: make([]style, w), part: -1}
	for j := 0; j < w; j++ {
		lo := j * mapCells / w
		hi := max(lo+1, (j+1)*mapCells/w)
		var c cell
		for _, x := range v.fileMap[lo:hi] {
			for k := range c {
				c[k] += x[k]
			}
		}
		b.cells[j] = gray
		if top := topState(c); top >= 0 {
			b.cells[j] = mapLook[top].st
		}
	}
	return b
}

// topState is the state most bytes of c are in, mapFailed if any is in it,
// -1 if c has none.
func topState(c cell) mapState {
	if c[mapFailed] > 0 {
		return mapFailed
	}
	top := mapState(-1)
	for k, n := range c {
		if n > 0 && (top < 0 || n > c[top]) {
			top = mapState(k)
		}
	}
	return top
}

// mapLegend names the states of the map in the order a new byte goes
// through them, failed only when some part failed.
func mapLegend(v *view) tline {
	var failed bool
	for _, c := range v.fileMap {
		failed = failed || c[mapFailed] > 0
	}
	var l tline
	for _, k := range []mapState{mapPacking, mapQueued, mapUploading, mapUploaded, mapFailed, mapOld} {
		if k == mapFailed && !failed {
			continue
		}
		l = append(l, seg{plain.on(mapLook[k].st) | fillCell, "█"}, seg{plain, " " + i18n.T(mapLook[k].name) + "  "})
	}
	return append(l, seg{plain.on(gray) | fillCell, "░"}, seg{plain, " " + i18n.T("not read")})
}

// Text

func fmtDur(d time.Duration) string {
	d = d.Round(time.Second)
	h, m, s := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%02dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func fmtClock(d time.Duration) string {
	d = d.Round(time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
}

// shorten keeps the end of a path in w cells.
func shorten(path string, w int) string {
	r := []rune(path)
	if len(r) <= w {
		return path
	}
	if w <= 1 {
		return "…"
	}
	return "…" + string(r[len(r)-w+1:])
}

const labelW = 10

func label(name string) seg { return seg{bold, fmt.Sprintf("%-*s", labelW, name)} }

var indent = seg{plain, strings.Repeat(" ", labelW)}

// displayPhase localizes the status only while rendering; the model keeps
// the original phase used by progress consumers.
func displayPhase(phase string) string {
	if stage, ok := strings.CutPrefix(phase, "upkeep: "); ok {
		return fmt.Sprintf(i18n.T("upkeep: %s"), i18n.T(stage))
	}
	return i18n.T(phase)
}

// phaseBar renders work outside the walk or task stage. The walk's fraction and ETA
// say nothing about this work; only use measurements of the phase itself.
func phaseBar(s screen, w int) (tline, bool) {
	if s.phase == "" {
		return nil, false
	}
	u := s.upkeep
	// A measured phase (e.g. a checkpoint upload) has its own totals
	// even when it interrupts an upkeep stage.
	if u.deadline.IsZero() || s.phaseTotal > 0 {
		text := displayPhase(s.phase) + "…"
		var fraction float64
		if s.phaseTotal > 0 {
			fraction = float64(s.phaseDone) / float64(s.phaseTotal)
			if s.phase == "uploading the database" {
				text = fmt.Sprintf(i18n.T("%s of %s · %s"), fmtSize(int64(s.phaseDone)), fmtSize(int64(s.phaseTotal)), text)
			}
			text = fmt.Sprintf("%.1f%% · %s", fraction*100, text)
		}
		return progressBar(w, fraction, green).draw(text), true
	}
	text := []string{fmt.Sprintf(i18n.T("Upkeep %d/%d"), u.stage, u.stages)}
	if left := u.deadline.Sub(s.now); left > 0 {
		text = append(text, i18n.T("budget left ")+fmtDur(max(left, time.Second)))
	} else {
		text = append(text, i18n.T("budget expired"))
	}
	if u.unit != "" {
		text = append(text, fmt.Sprintf("%d/%d %s", u.done, u.total, i18n.T(u.unit)))
	}
	text = append(text, i18n.T(strings.TrimPrefix(s.phase, "upkeep: "))+"…")
	return progressBar(w, u.fraction(), green).draw(strings.Join(text, " · ")), true
}

// renderStatus is the status line: a bar of the progress, w cells wide,
// with the figures and the current path over it.
func renderStatus(s screen, w int) tline {
	if line, ok := phaseBar(s, w); ok {
		return line
	}
	v := &s.v
	done, total := s.work()
	text := []string{fmt.Sprintf("%.1f%%", s.fraction()*100)}
	switch {
	case !s.scan.done:
		text = append(text, i18n.T("counting…"), fmt.Sprintf(i18n.T("%s read · %d paths"), fmtSize(done), v.items))
	default:
		text = append(text, fmt.Sprintf(i18n.T("%s of %s"), fmtSize(done), fmtSize(total)))
		if s.rate > 0 {
			text = append(text, fmtSize(int64(s.rate))+"/s")
		}
		if eta, ok := s.eta(); ok {
			text = append(text, i18n.T("Walk ETA ")+fmtDur(eta))
		}
		text = append(text, fmt.Sprintf(i18n.T("%d of %d paths"), v.items, max(s.scan.items, v.items)))
	}
	line := strings.Join(text, " · ")
	path := v.file
	if path == "" {
		path = v.path
	}
	// The bar leaves a cell at each end, the separator takes three.
	if room := w - 2 - utf8.RuneCountInString(line) - 3; room > 10 && path != "" {
		line += " · " + shorten(path, room)
	}
	return progressBar(w, s.fraction(), green).draw(line)
}

// uploadsLine shows the parts going up over a bar of how full the uploads
// were lately (spec, section 9.4): full all along means the network or
// the server holds the backup back, and more uploads may help; mostly
// empty means reading and compressing do.
func uploadsLine(s screen, bw int) tline {
	l := tline{label(i18n.T("Uploads"))}
	u, v := s.up, &s.v
	if !u.known {
		return append(l, seg{dim, i18n.T("none yet")})
	}
	// The budget is named when it is what holds the next part back.
	text := []string{fmt.Sprintf(i18n.T("%d of %d sending, %s"), u.parts, u.max, fmtSize(u.bytes))}
	if u.max > 0 && u.budget > 0 && float64(u.bytes)/float64(u.budget) > float64(u.parts)/float64(u.max) {
		text[0] += i18n.T(" of ") + fmtSize(u.budget)
	}
	if s.upRate > 0 {
		text = append(text, fmtSize(int64(s.upRate))+"/s")
	}
	text = append(text, fmt.Sprintf(i18n.T("%.0f%% full"), s.upBusy*100))
	if v.upWaiting > 0 {
		text = append(text, fmt.Sprintf(i18n.T("%d versions wait"), v.upWaiting))
	}
	// The walk counts these when it publishes, the parts sending are read
	// live: a part may have landed in between.
	if earlier := min(int64(v.upEarlier), u.parts); earlier > 0 {
		text = append(text, fmt.Sprintf(i18n.T("%d of earlier files"), earlier))
	}
	return append(l, progressBar(bw, s.upBusy, blue).draw(strings.Join(text, " · "))...)
}

// renderTUI is the full screen, w cells wide and h lines high.
func renderTUI(s screen, w, h int) []tline {
	v := &s.v
	var lines []tline
	add := func(l tline) { lines = append(lines, l) }

	// Until the database is loaded and compared with the storage, the
	// backup has neither a number nor a name.
	var clock string
	if !v.started.IsZero() {
		clock = fmtClock(s.now.Sub(v.started))
	}
	title := tline{{bold, "simple-backuper"}}
	if v.n > 0 {
		title.add(plain, i18n.T("  backup %d %q"), v.n, v.name)
	} else {
		title.add(plain, "%s", i18n.T("  starting"))
	}
	if v.resumed {
		title.add(yellow, "%s", i18n.T("  continued"))
	}
	if room := w - title.width() - utf8.RuneCountInString(clock) - 6; room >= 10 && v.storage != "" {
		title.add(dim, "  → %s", shorten(v.storage, room))
	}
	add(spread(title, tline{{plain, clock}}, w))
	add(tline{{dim, strings.Repeat("─", w)}})

	// Progress, the bars as wide as the screen
	bw := max(10, w-labelW)
	line, inPhase := phaseBar(s, bw)
	if !inPhase {
		done, total := s.work()
		text := []string{fmt.Sprintf("%.1f%%", s.fraction()*100)}
		if !s.scan.done {
			text = append(text, i18n.T("counting…"), fmt.Sprintf(i18n.T("%s read · %d paths, %d counted so far"), fmtSize(done), v.items, s.scan.items))
		} else {
			if eta, ok := s.eta(); ok {
				text = append(text, i18n.T("Walk ETA ")+fmtDur(eta))
			}
			if s.rate > 0 {
				text = append(text, fmtSize(int64(s.rate))+"/s")
			}
			text = append(text, fmt.Sprintf(i18n.T("%s of %s to read · %d of %d paths"), fmtSize(done), fmtSize(total), v.items, max(s.scan.items, v.items)))
		}
		line = progressBar(bw, s.fraction(), green).draw(strings.Join(text, " · "))
	}
	add(append(tline{label(i18n.T("Progress"))}, line...))
	add(nil)

	// Totals
	st := &v.stats
	add(append(tline{label(i18n.T("Data"))}, shareBar(bw, v.plainNew, v.plainOld, green, cyan).draw(fmt.Sprintf(i18n.T("%s read: %s new · %s already in the storage"),
		fmtSize(v.plainNew+v.plainOld), fmtSize(v.plainNew), fmtSize(v.plainOld)))...))
	var l tline
	l = tline{label(i18n.T("Stored"))}
	l.add(plain, i18n.T("%s of new data as %s"), fmtSize(v.plainNew), fmtSize(v.storedNew))
	if v.storedNew > 0 {
		l.add(bold, ", %.2f×", float64(v.plainNew)/float64(v.storedNew))
	}
	l.add(plain, i18n.T(" · %d new parts · %d reused · %d splits"), st.newParts, st.reusedParts, st.splits)
	add(l)
	l = tline{label(i18n.T("Paths"))}
	l.add(plain, i18n.T("%d unchanged · %d new versions"), st.unchanged, st.added)
	if st.resumed > 0 {
		l.add(plain, i18n.T(" · %d done before the interruption"), st.resumed)
	}
	l.add(map[bool]style{true: red, false: plain}[st.failed > 0], i18n.T(" · %d failed"), st.failed)
	l.add(plain, i18n.T(" · %d skipped"), st.skipped)
	add(l)
	l = tline{label(i18n.T("Space"))}
	var freed string
	if v.deletedVersions > 0 {
		freed = fmt.Sprintf(i18n.T(" · freed %s by deleting %d versions"), fmtSize(v.deletedBytes), v.deletedVersions)
	}
	if v.spaceLimit > 0 {
		l = append(l, progressBar(bw, float64(v.spaceUsed)/float64(v.spaceLimit), yellow).draw(fmt.Sprintf(i18n.T("%s of %s"), fmtSize(v.spaceUsed), fmtSize(v.spaceLimit))+freed)...)
	} else {
		l.add(plain, i18n.T("%s used, no limit"), fmtSize(v.spaceUsed))
		l.add(yellow, "%s", freed)
	}
	add(l)
	l = tline{label(i18n.T("Saved"))}
	if v.checkpoints == 0 {
		l.add(plain, "%s", i18n.T("not yet"))
	} else {
		l.add(plain, i18n.T("%d times, last %s ago, %s"), v.checkpoints, fmtDur(s.now.Sub(v.lastCheckpoint)), fmtSize(v.checkpointSize))
	}
	if !v.nextCheckpoint.IsZero() {
		l.add(dim, i18n.T(" · next in about %s"), fmtDur(max(0, v.nextCheckpoint.Sub(s.now))))
	}
	add(l)
	add(uploadsLine(s, bw))
	add(nil)

	// The file being read
	l = tline{label(i18n.T("Now"))}
	if inPhase {
		l.add(plain, "%s", displayPhase(s.phase))
		add(l)
		add(nil)
		add(nil)
	} else if v.file != "" {
		l.add(plain, "%s", shorten(v.file, bw))
		add(l)
		add(append(tline{indent}, fileMap(v, bw).draw(fmt.Sprintf(i18n.T("%s of %s"), fmtSize(v.fileRead), fmtSize(v.fileSize)))...))
		l = mapLegend(v)
		if l.width()+labelW <= w {
			l = append(tline{indent}, l...)
		}
		add(l)
	} else {
		if v.path != "" {
			l.add(dim, "%s", shorten(v.path, max(10, w-labelW)))
		}
		add(l)
		add(nil)
		add(nil)
	}

	footer := tline{{dim, i18n.T("q: stop and save the progress")}}
	footer = s.pauseFooter(footer)
	if s.stopping {
		footer = tline{{yellow, i18n.T("Stopping: saving the progress… q again to quit at once")}}
	}
	room := h - len(lines) - 1

	// Compression by extension, the largest first
	exts := extensionRows(v.exts)
	if n := min(len(exts), room/3); n > 0 {
		add(nil)
		add(tline{{bold, i18n.T("Compression of new data by extension")}})
		for _, e := range exts[:n] {
			name := "." + e.Extension
			if e.Extension == "" {
				name = i18n.T("(none)")
			}
			how := i18n.T("best") // what the class chosen for its frames was
			switch e.AsIs {
			case 0:
			case e.Plain:
				how = i18n.T("as is")
			default:
				how = i18n.T("mixed")
			}
			text := fmt.Sprintf(i18n.T("%s · %.2f× · %s → %s · %s · %d files"), shorten(name, 9),
				float64(e.Plain)/float64(max(e.Stored, 1)), fmtSize(e.Plain), fmtSize(e.Stored), how, e.Files)
			l = append(tline{indent}, progressBar(bw, 1-float64(e.Stored)/float64(max(e.Plain, 1)), green).draw(text)...)
			add(l)
		}
		room -= n + 2
	}

	// Recent events, the latest last
	if room >= 3 {
		add(nil)
		add(tline{{bold, s.recentTitle()}})
		evs := s.events[max(0, len(s.events)-(room-2)):]
		for _, e := range evs {
			st, what := plain, ""
			switch e.kind {
			case evError:
				st, what = red, i18n.T("error")
			case evStored:
				st, what = green, i18n.T("stored")
			case evVersion:
				st, what = cyan, i18n.T("version")
			case evSkipped:
				st, what = dim, i18n.T("skipped")
			case evUpkeep:
				st, what = yellow, i18n.T("upkeep")
			case evDeleted:
				st, what = magenta, i18n.T("deleted")
			}
			l = tline{{dim, "  " + e.at.Format("15:04:05") + "  "}}
			l.add(st, "%-8s", what)
			if e.path != "" {
				// The path gives way to the message, from its start.
				room := w - l.width() - utf8.RuneCountInString(e.text) - 2
				l.add(plain, "%s", shorten(e.path, max(16, room)))
				l.add(dim, "  %s", e.text)
			} else {
				l.add(plain, "%s", e.text)
			}
			add(l)
		}
	}
	for len(lines) < h-1 {
		add(nil)
	}
	if len(lines) > h-1 {
		lines = lines[:max(0, h-1)]
	}
	return append(lines, footer)
}

func (s screen) pauseFooter(footer tline) tline {
	if s.canPause {
		if s.paused {
			footer = append(tline{{yellow, i18n.T("Pause requested · p: resume · ")}}, footer...)
		} else {
			footer.add(dim, "%s", i18n.T(" · p: pause"))
		}
	}
	return footer
}
