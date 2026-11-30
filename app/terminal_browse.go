package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

type folderRow struct {
	path  string
	depth int
	open  bool
}

// The tree contains only visible folders. Moving the cursor reads the new
// selection; expanding or painting an already-selected folder needs no I/O.
type terminalBrowser struct {
	load         func(path, backup string) (*DirectoryListing, error)
	tree         []folderRow
	folder, file int
	files        []DirectoryEntry
	fileFocus    bool
	listing      *DirectoryListing
	backup       string
}

func (b *terminalBrowser) reset(backup string) error {
	listing, err := b.load("/", backup)
	if err != nil {
		return err
	}
	b.tree = []folderRow{{path: "/"}}
	for _, s := range listing.Backups {
		if backup != "" && s.Name == backup {
			backup = strconv.FormatInt(s.N, 10)
			break
		}
	}
	b.folder, b.backup, b.fileFocus = 0, backup, false
	b.selectListing(listing)
	b.expand()
	return nil
}

func (b *terminalBrowser) selectListing(l *DirectoryListing) {
	b.listing, b.file = l, 0
	b.files = nil
	for _, e := range l.Entries {
		if !e.IsDir {
			b.files = append(b.files, e)
		}
	}
}
func (b *terminalBrowser) expand() {
	row := &b.tree[b.folder]
	if row.open {
		return
	}
	var children []folderRow
	for _, e := range b.listing.Entries {
		if e.IsDir {
			children = append(children, folderRow{path: filepath.Join(row.path, e.Name), depth: row.depth + 1})
		}
	}
	row.open = true
	b.tree = slices.Insert(b.tree, b.folder+1, children...)
}
func (b *terminalBrowser) move(i int) error {
	if i == b.folder || i < 0 || i >= len(b.tree) {
		return nil
	}
	l, err := b.load(b.tree[i].path, b.backup)
	if err != nil {
		return err
	}
	b.folder = i
	b.selectListing(l)
	return nil
}
func (b *terminalBrowser) key(k byte) error {
	row := b.tree[b.folder]
	switch k {
	case 'b', '[', ']':
		ids := []string{""}
		for _, s := range b.listing.Backups {
			ids = append(ids, strconv.FormatInt(s.N, 10))
		}
		i := slices.Index(ids, b.backup)
		step := 1
		if k == '[' {
			step = -1
		}
		return b.reset(ids[(max(0, i)+len(ids)+step)%len(ids)])
	case '\t':
		b.fileFocus = !b.fileFocus
	case 'j', 'k':
		delta := 1
		if k == 'k' {
			delta = -1
		}
		if b.fileFocus {
			b.file = max(0, min(len(b.files)-1, b.file+delta))
		} else {
			return b.move(b.folder + delta)
		}
	case 'l', '\r', '\n':
		if b.fileFocus {
			return nil
		}
		if !row.open {
			b.expand()
		} else if b.folder+1 < len(b.tree) && b.tree[b.folder+1].depth > row.depth {
			return b.move(b.folder + 1)
		}
	case 'h':
		if b.fileFocus {
			b.fileFocus = false
			return nil
		}
		if row.open {
			i := b.folder + 1
			for i < len(b.tree) && b.tree[i].depth > row.depth {
				i++
			}
			b.tree = slices.Delete(b.tree, b.folder+1, i)
			b.tree[b.folder].open = false
		} else {
			for i := b.folder - 1; i >= 0; i-- {
				if b.tree[i].depth < row.depth {
					return b.move(i)
				}
			}
		}
	}
	return nil
}

// Quoting archive strings as ASCII both neutralizes terminal controls and
// makes clipping/padding independent of the terminal's Unicode cell widths.
func archiveLabel(s string) string {
	q := strconv.QuoteToASCII(s)
	return q[1 : len(q)-1]
}
func (b *terminalBrowser) frame(w, h int) string {
	w = max(1, w-1)
	h = max(1, h)
	left := w / 3
	lines := []string{}
	snap := i18n.T("all (latest versions)")
	for _, s := range b.listing.Backups {
		if strconv.FormatInt(s.N, 10) == b.backup {
			snap = b.backup + " " + archiveLabel(s.Name)
			break
		}
	}
	lines = append(lines, fmt.Sprintf(i18n.T("Snapshot: %s   Path: %s"), snap, archiveLabel(b.tree[b.folder].path)))
	columns := func(a, z string) string { return fmt.Sprintf("%-*.*s | %s", left, left, a, z) }
	lines = append(lines, columns(i18n.T("Folders"), i18n.T("Files")))
	count := max(0, h-3)
	for n := 0; n < count; n++ {
		i := max(0, b.folder-count+1) + n
		j := max(0, b.file-count+1) + n
		a, z := "", ""
		if i < len(b.tree) {
			r := b.tree[i]
			mark := " "
			if i == b.folder {
				mark = ">"
			}
			exp := "+"
			if r.open {
				exp = "-"
			}
			a = mark + strings.Repeat(" ", min(left, r.depth)) + exp + " " + archiveLabel(filepath.Base(r.path))
		}
		if j < len(b.files) {
			mark := " "
			if b.fileFocus && j == b.file {
				mark = ">"
			}
			e := b.files[j]
			z = mark + " " + archiveLabel(e.DisplayName) + "  " + e.Size + "  " + e.Mode
		}
		lines = append(lines, columns(a, z))
	}
	focus := i18n.T("Folders")
	if b.fileFocus {
		focus = i18n.T("Files")
	}
	lines = append(lines, fmt.Sprintf(i18n.T("%s | arrows/hjkl: move  Tab: pane  [/]: snapshot  q: quit"), focus))
	var buf strings.Builder
	buf.WriteString("\x1b[H")
	for i, s := range lines[:min(h, len(lines))] {
		if i > 0 {
			buf.WriteString("\r\n")
		}
		fmt.Fprintf(&buf, "%.*s", w, s)
		buf.WriteString("\x1b[K")
	}
	buf.WriteString("\x1b[J")
	return buf.String()
}

// TerminalBrowse shows the interactive archive browser. Polling the terminal
// allows cancellation and resize even while no key is pressed, without
// leaving a reader goroutine attached to stdin after the command returns.
func TerminalBrowse(ctx context.Context, env *Env, in, out *os.File, backup string) error {
	b := terminalBrowser{load: func(path, snapshot string) (*DirectoryListing, error) { return Browse(ctx, env, path, snapshot) }}
	if err := b.reset(backup); err != nil {
		return err
	}
	return runTreeTerminal(ctx, in, out, b.frame, b.key)
}

func runTreeTerminal(ctx context.Context, in, out *os.File, frame func(int, int) string, key func(byte) error) error {
	fd := int(in.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer term.Restore(fd, state)
	defer fmt.Fprint(out, "\x1b[?25h\x1b[?1049l")
	if _, err := fmt.Fprint(out, "\x1b[?1049h\x1b[?25l"); err != nil {
		return err
	}
	size := termSize(out)
	prevW, prevH := 0, 0
	var esc int
	var buf [64]byte
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for ctx.Err() == nil {
		w, h := size()
		if w != prevW || h != prevH {
			if _, err := io.WriteString(out, frame(w, h)); err != nil {
				return err
			}
			prevW, prevH = w, h
		}
		n, err := unix.Poll(fds, 150)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		n, err = in.Read(buf[:])
		if err != nil {
			return err
		}
		if n == 0 {
			return io.EOF
		}
		for _, k := range buf[:n] {
			if k == 27 {
				esc = 1
				continue
			}
			if esc == 1 && (k == '[' || k == 'O') {
				esc = 2
				continue
			}
			if esc == 2 {
				if k < 0x40 || k > 0x7e {
					continue
				}
				esc = 0
				switch k {
				case 'A':
					k = 'k'
				case 'B':
					k = 'j'
				case 'C':
					k = 'l'
				case 'D':
					k = 'h'
				default:
					continue
				}
			}
			esc = 0
			if k == 'q' || k == 'Q' || k == 3 {
				return nil
			}
			if err := key(k); err != nil {
				return err
			}
			prevW = 0
		}
	}
	return ctx.Err()
}
