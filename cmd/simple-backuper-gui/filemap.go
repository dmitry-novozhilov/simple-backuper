//go:build gui && cgo

package main

import (
	"fmt"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

// Each cell is the same stretch of the current file that the TUI shows.
// Colour the stretch by its dominant state; even one failed byte is red.
var fileStates = [...]struct {
	name  string
	color qt.GlobalColor
}{
	{i18n.T("compressing"), qt.DarkYellow}, {i18n.T("queued"), qt.DarkMagenta}, {i18n.T("uploading"), qt.Blue},
	{i18n.T("uploaded"), qt.DarkGreen}, {i18n.T("already stored"), qt.DarkCyan}, {i18n.T("failed"), qt.Red}, {i18n.T("not read"), qt.LightGray},
}

type fileMap struct {
	widget, canvas  *qt.QWidget
	caption, amount *qt.QLabel
	path            *qt.QLineEdit
	legend          string
	cells           []int
}

func newFileMap() *fileMap {
	m := &fileMap{widget: qt.NewQWidget2(), canvas: qt.NewQWidget2(), caption: qt.NewQLabel2()}
	layout := qt.NewQVBoxLayout(m.widget)
	layout.SetContentsMargins(0, 0, 0, 0)
	heading := operationHeading(i18n.T("Current file map"), 1.1)
	layout.AddWidget(heading.QWidget)
	m.path = operationPath()
	m.path.SetAccessibleName(i18n.T("Current path"))
	layout.AddWidget(m.path.QWidget)
	m.amount = operationValue("")
	m.amount.SetAccessibleName(i18n.T("Current file read / size"))
	layout.AddWidget(m.amount.QWidget)
	// A custom-painted strip has no intrinsic size; follow the current
	// font instead of baking in a pixel height.
	m.canvas.SetSizePolicy2(qt.QSizePolicy__Expanding, qt.QSizePolicy__Minimum)
	m.canvas.OnSizeHint(func(func() *qt.QSize) *qt.QSize {
		h := m.amount.SizeHint()
		h.SetWidth(0)
		return h
	})
	m.canvas.SetAccessibleName(i18n.T("Current file map"))
	m.canvas.OnPaintEvent(func(_ func(*qt.QPaintEvent), _ *qt.QPaintEvent) {
		p := qt.NewQPainter2(m.canvas.QPaintDevice)
		defer p.Delete()
		n, w, h := len(m.cells), m.canvas.Width(), m.canvas.Height()
		for i := 0; i < n; {
			end := i + 1
			for end < n && m.cells[end] == m.cells[i] {
				end++
			}
			x := i * w / n
			p.FillRect7(x, 0, end*w/n-x, h, fileStates[m.cells[i]].color)
			i = end
		}
	})
	layout.AddWidget(m.canvas)
	m.caption.SetTextInteractionFlags(qt.TextSelectableByMouse | qt.TextSelectableByKeyboard)
	m.caption.SetTextFormat(qt.RichText)
	m.caption.SetWordWrap(true)
	layout.AddWidget(m.caption.QWidget)
	for _, state := range fileStates {
		c := qt.NewQColor2(state.color)
		m.legend += fmt.Sprintf(` &nbsp; <span style="color:%s">■</span> %s`, c.Name(), state.name)
		c.Delete()
	}
	m.caption.SetText(m.legend)
	m.widget.Hide()
	return m
}

func (m *fileMap) show(b *app.BackupProgress) {
	if b == nil || b.File == "" || len(b.FileMap) == 0 {
		m.widget.Hide()
		return
	}
	m.cells = m.cells[:0]
	var totals [6]int64
	for _, cell := range b.FileMap {
		counts := [...]int64{cell.Packing, cell.Queued, cell.Uploading, cell.Uploaded, cell.Reused, cell.Failed}
		best := len(fileStates) - 1 // not read
		var largest int64
		for i, n := range counts {
			totals[i] += n
			if n > largest || (i == 5 && n > 0) {
				best, largest = i, n
			}
		}
		m.cells = append(m.cells, best)
	}
	var summary []string
	for i, n := range totals {
		if n > 0 {
			summary = append(summary, fileStates[i].name+": "+sizeText(n))
		}
	}
	desc := strings.Join(summary, " · ")
	setOperationPath(m.path, b.File)
	m.canvas.SetAccessibleDescription(desc)
	m.canvas.SetToolTip(desc)
	m.amount.SetText(sizeText(b.FileRead) + " / " + sizeText(b.FileSize))
	m.widget.Show()
	m.canvas.Update()
}
