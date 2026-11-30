package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

// display shows the progress of a command while it runs: a status line on
// stderr when stderr is a terminal, or with --tui a full screen on stdout.
// While it is up, the command's own output goes through it: around the
// status line, or into the list of events on the screen, with the errors
// printed again when the screen closes. Without a terminal there is no
// display and the output goes as it is, which suits cron.
type display struct {
	mode    displayMode
	prog    *progress
	cancel  context.CancelFunc
	env     *Env      // the command's: its output routed through the display
	out     io.Writer // where the display draws
	realErr io.Writer
	size    func() (w, h int)
	palette palette
	every   time.Duration

	mu          sync.Mutex
	active      bool
	errs        []string // full screen: error lines to print when it closes
	lostErrs    int
	sampler     progressSampler
	eventFilter int           // index in tuiEventFilters; zero shows every kind
	presses     int           // of q or Ctrl-C on the full screen
	restoreTerm func()        // full screen: puts the terminal back
	inputDone   chan struct{} // nil without raw terminal input, closed on EOF
	report      *reportPager  // finished report shown in place of progress

	quit, done chan struct{}
	stopOnce   sync.Once
}

type displayMode int

const (
	noDisplay displayMode = iota
	statusLine
	fullScreen
)

// maxErrLines bounds the errors kept for printing after the full screen.
const maxErrLines = 1000

// startDisplay picks the display for the terminals at hand and starts it.
// cancel is what q on the full screen calls.
func startDisplay(env *Env, tui bool, prog *progress, cancel context.CancelFunc) (*display, error) {
	if err := canShow(env, tui); err != nil {
		return nil, err
	}
	if r := env.Progress; r != nil {
		r.attach(prog)
		if !tui {
			e := *env
			e.diagnostics = prog
			return &display{env: &e, prog: prog}, nil
		}
	}
	stdout, _ := env.out().(*os.File)
	stderr, _ := env.err().(*os.File)
	switch {
	case tui:
		d := newDisplay(env, fullScreen, stdout, termSize(stdout), prog, cancel)
		d.enterFullScreen()
		d.start()
		return d, nil
	case stderr != nil && term.IsTerminal(int(stderr.Fd())):
		d := newDisplay(env, statusLine, stderr, termSize(stderr), prog, cancel)
		d.start()
		return d, nil
	}
	return &display{env: env}, nil
}

// canShow fails when the full screen cannot be shown: before a command
// asks for a password, so that it does not ask in vain.
func canShow(env *Env, tui bool) error {
	if !tui {
		return nil
	}
	if stdout, _ := env.out().(*os.File); stdout == nil || !term.IsTerminal(int(stdout.Fd())) {
		return errors.New(i18n.T("--tui needs a terminal on stdout"))
	}
	return nil
}

// show starts the display of a task of the session: from then on the
// output of the session goes through it, and its phases show.
func (s *session) show(tui bool, prog *progress, cancel context.CancelFunc, title, from, to string) (*display, error) {
	prog.startTask(title, from, to)
	disp, err := startDisplay(s.env, tui, prog, cancel)
	if err != nil {
		return nil, err
	}
	s.env = disp.env
	s.phase = prog.setPhase
	s.uploadPhase = prog.uploadPhase
	return disp, nil
}

func termSize(f *os.File) func() (int, int) {
	return func() (int, int) {
		w, h, err := term.GetSize(int(f.Fd()))
		if err != nil || w <= 0 || h <= 0 {
			return 80, 24
		}
		return w, h
	}
}

func newDisplay(env *Env, mode displayMode, out io.Writer, size func() (int, int), prog *progress, cancel context.CancelFunc) *display {
	d := &display{mode: mode, prog: prog, cancel: cancel, out: out, realErr: env.err(), size: size,
		palette: terminalPalette(os.Getenv), active: true,
		every: 500 * time.Millisecond, quit: make(chan struct{}), done: make(chan struct{})}
	if mode == fullScreen {
		d.every = 250 * time.Millisecond
	}
	e := *env
	e.Stdout = &displayWriter{d: d, real: env.out()}
	e.Stderr = &displayWriter{d: d, real: env.err(), isErr: true}
	d.env = &e
	return d
}

// enterFullScreen switches to the alternate screen and, when stdin is a
// terminal, to raw input for the keys: q or Ctrl-C stops the command.
func (d *display) enterFullScreen() {
	fmt.Fprint(d.out, "\x1b[?1049h\x1b[?25l")
	in := int(os.Stdin.Fd())
	var raw *term.State
	if term.IsTerminal(in) {
		raw, _ = term.MakeRaw(in)
	}
	d.restoreTerm = func() {
		if raw != nil {
			term.Restore(in, raw)
		}
		fmt.Fprint(d.out, "\x1b[?25h\x1b[?1049l")
	}
	if raw != nil {
		d.inputDone = make(chan struct{})
		go func() {
			defer close(d.inputDone)
			d.readKeys(os.Stdin)
		}()
	}
}

func (d *display) readKeys(r io.Reader) {
	buf := make([]byte, 64)
	for {
		n, err := r.Read(buf)
		if err != nil {
			return
		}
		for _, c := range buf[:n] {
			d.key(c)
		}
	}
}

// key stops the command on the first press, which lets a backup save
// its progress, and quits at once on the second.
func (d *display) key(c byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.active {
		return
	}
	if d.report != nil {
		w, h := d.size()
		d.report.key(c, w-1, h)
		d.drawLocked()
		return
	}
	if (c == 'f' || c == 'F') && d.mode == fullScreen {
		d.eventFilter = (d.eventFilter + 1) % len(tuiEventFilters)
		d.drawLocked()
		return
	}
	if (c == 'p' || c == 'P') && d.presses == 0 && d.prog.pause != nil {
		d.prog.pause.Toggle()
		return
	}
	if c != 'q' && c != 'Q' && c != 3 {
		return
	}
	d.presses++
	if d.presses == 1 {
		d.prog.setStopping()
		d.cancel()
		return
	}
	d.restoreTerm()
	if !d.prog.isTask() {
		fmt.Fprintln(d.realErr, i18n.T("simple-backuper: quit without saving the progress"))
	} else {
		fmt.Fprintln(d.realErr, i18n.T("simple-backuper: quit"))
	}
	os.Exit(130)
}

func (d *display) start() {
	go func() {
		defer close(d.done)
		t := time.NewTicker(d.every)
		defer t.Stop()
		d.draw()
		for {
			select {
			case <-d.quit:
				return
			case <-t.C:
				d.draw()
			}
		}
	}()
}

func (d *display) draw() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.drawLocked()
}

func (d *display) drawLocked() {
	if !d.active {
		return
	}
	s := d.sampler.read(d.prog, time.Now())
	w, h := d.size()
	switch d.mode {
	case statusLine:
		if w > 20 {
			l := renderStatus
			if s.task != nil {
				l = renderTaskStatus
			}
			fmt.Fprint(d.out, "\r"+l(s, w-1).render(w-1, d.palette)+"\x1b[K")
		}
	case fullScreen:
		s.filterRecent(d.eventFilter)
		var b strings.Builder
		b.WriteString("\x1b[H")
		var lines []tline
		if d.report != nil {
			lines = d.report.draw(w-1, h)
		} else if s.task != nil {
			lines = renderTaskTUI(s, w-1, h)
		} else {
			lines = renderTUI(s, w-1, h)
		}
		for i, l := range lines {
			b.WriteString(l.render(w-1, d.palette))
			b.WriteString("\x1b[K")
			if i < len(lines)-1 {
				b.WriteString("\r\n")
			}
		}
		b.WriteString("\x1b[J")
		io.WriteString(d.out, b.String())
	}
}

// stop takes the display down: clears the status line, or leaves the full
// screen and prints the errors it showed. The output goes as it is again.
func (d *display) stop() {
	if r := d.env.Progress; r != nil {
		r.finish(d.prog)
	}
	if d.mode == noDisplay {
		return
	}
	d.stopOnce.Do(func() {
		close(d.quit)
		<-d.done
		d.mu.Lock()
		defer d.mu.Unlock()
		d.active = false
		switch d.mode {
		case statusLine:
			fmt.Fprint(d.out, "\r\x1b[K")
		case fullScreen:
			d.restoreTerm()
			for _, l := range d.errs {
				fmt.Fprintln(d.realErr, l)
			}
			if d.lostErrs > 0 {
				fmt.Fprintf(d.realErr, "... and %d more\n", d.lostErrs)
			}
		}
	})
}

// displayWriter is the command's stdout or stderr while a display is up.
type displayWriter struct {
	d     *display
	real  io.Writer
	isErr bool
}

func (w *displayWriter) Write(p []byte) (int, error) {
	d := w.d
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.active {
		return w.real.Write(p)
	}
	if d.mode == statusLine {
		fmt.Fprint(d.out, "\r\x1b[K")
		n, err := w.real.Write(p)
		d.drawLocked()
		return n, err
	}
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		kind := evInfo
		if w.isErr {
			kind = evError
			if len(d.errs) < maxErrLines {
				d.errs = append(d.errs, line)
			} else {
				d.lostErrs++
			}
		}
		d.prog.event(kind, "", line)
	}
	return len(p), nil
}
