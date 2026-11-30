package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

// TerminalConfigure starts at a virtual parent so / itself can be edited.
func TerminalConfigure(ctx context.Context, configPath string, in, out *os.File) error {
	e, err := OpenFilesEditor(configPath)
	if err != nil {
		return err
	}
	c := priorityView{editor: e}
	if err := c.enter(""); err != nil {
		return err
	}
	return runTreeTerminal(ctx, in, out, c.frame, c.key)
}

type priorityView struct {
	editor         *FilesEditor
	dir            string
	rows           []FilePriorityNode
	row            int
	editing        bool
	input, message string
}

func (c *priorityView) enter(dir string) error {
	rows, err := c.editor.Children(dir)
	if err != nil {
		return err
	}
	c.dir, c.rows, c.row = dir, rows, 0
	return nil
}

func (c *priorityView) key(k byte) error {
	c.message = ""
	if c.editing {
		switch {
		case k >= '0' && k <= '9':
			if len(c.input) < 20 {
				c.input += string(k)
			}
		case k == 127 || k == 8:
			if c.input != "" {
				c.input = c.input[:len(c.input)-1]
			}
		case k == 'c':
			c.editing = false
		case k == '\r' || k == '\n':
			n, err := strconv.Atoi(c.input)
			if err != nil {
				c.message = i18n.T("Enter a non-negative integer.")
				return nil
			}
			if err = c.editor.SetPriority(c.rows[c.row].Path, n); err != nil {
				c.message = err.Error()
				return nil
			}
			for i := range c.rows {
				c.rows[i].Priority = c.editor.Priority(c.rows[i].Path)
			}
			c.editing = false
		}
		return nil
	}
	switch k {
	case 'k':
		c.row = max(0, c.row-1)
	case 'j':
		c.row = max(0, min(len(c.rows)-1, c.row+1))
	case 'h':
		if c.dir != "" {
			old := c.dir
			parent := filepath.Dir(old)
			if parent == old {
				parent = ""
			}
			if err := c.enter(parent); err != nil {
				c.message = err.Error()
				break
			}
			for i, r := range c.rows {
				if r.Path == old {
					c.row = i
					break
				}
			}
		}
	case 'l', '\r', '\n':
		if len(c.rows) > 0 && c.rows[c.row].IsDir {
			if err := c.enter(c.rows[c.row].Path); err != nil {
				c.message = err.Error()
			}
		}
	case 'e':
		if len(c.rows) > 0 {
			c.editing = true
			c.input = ""
		}
	}
	return nil
}

func (c *priorityView) frame(w, h int) string {
	var b strings.Builder
	b.WriteString("\x1b[H")
	line := func(s string) { fmt.Fprintf(&b, "%.*s\x1b[K\r\n", max(1, w-1), s) }
	line(fmt.Sprintf(i18n.T("File priorities: %s"), archiveLabel(c.dir)))
	count := max(0, h-3)
	start := max(0, c.row-count+1)
	for i := start; i < min(start+count, len(c.rows)); i++ {
		r := c.rows[i]
		mark := " "
		if i == c.row {
			mark = ">"
		}
		name := archiveLabel(filepath.Base(r.Path))
		if r.IsDir && name != "/" {
			name += "/"
		}
		line(fmt.Sprintf("%s %d  %s", mark, r.Priority, name))
	}
	if c.message != "" {
		line(strconv.Quote(c.message))
	}
	help := i18n.T("arrows/hjkl: browse  e: edit priority  q: quit")
	if c.editing {
		help = fmt.Sprintf(i18n.T("Priority (0 excludes): %s   Enter: save  c: cancel"), c.input)
	}
	fmt.Fprintf(&b, "%.*s\x1b[K\x1b[J", max(1, w-1), help)
	return b.String()
}
