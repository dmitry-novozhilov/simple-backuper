//go:build gui && cgo

package main

import (
	"fmt"
	"math"
	"strconv"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

// Rows are ranked by new plaintext bytes, as in the terminal display.
// Keep the widgets across samples: rebuilding them loses scroll/selection.
type compressionTable struct {
	table *qt.QTableWidget
	bars  []*qt.QProgressBar
	last  []app.ExtensionProgress
}

func newCompressionTable() *compressionTable {
	t := qt.NewQTableWidget3(0, 6)
	t.SetAccessibleName(i18n.T("Compression of new data by extension"))
	t.SetHorizontalHeaderLabels([]string{i18n.T("Extension"), i18n.T("Original"), i18n.T("Stored"), i18n.T("Mode"), i18n.T("Files"), i18n.T("Space saved")})
	t.SetEditTriggers(qt.QAbstractItemView__NoEditTriggers)
	t.SetAlternatingRowColors(true)
	t.SetSelectionBehavior(qt.QAbstractItemView__SelectRows)
	t.SetSelectionMode(qt.QAbstractItemView__SingleSelection)
	t.VerticalHeader().Hide()
	header := t.HorizontalHeader()
	header.SetStretchLastSection(true)
	for col := range 5 {
		header.SetSectionResizeMode2(col, qt.QHeaderView__ResizeToContents)
	}
	header.SetResizeContentsPrecision(25)
	t.Hide()
	return &compressionTable{table: t}
}

func (c *compressionTable) show(b *app.BackupProgress) {
	var rows []app.ExtensionProgress
	if b != nil {
		rows = b.Extensions[:min(25, len(b.Extensions))]
	}
	t := c.table
	t.SetVisible(len(rows) > 0)
	if len(rows) != t.RowCount() {
		t.SetRowCount(len(rows))
		c.bars = c.bars[:min(len(c.bars), len(rows))]
		c.last = c.last[:min(len(c.last), len(rows))]
	}
	for i, e := range rows {
		if i < len(c.last) && c.last[i] == e {
			continue
		}
		if i == len(c.bars) {
			for j := 0; j < 5; j++ {
				t.SetItem(i, j, qt.NewQTableWidgetItem())
			}
			bar := operationProgressBar()
			bar.SetRange(0, 1000)
			bar.SetAlignment(qt.AlignCenter)
			t.SetCellWidget(i, 5, bar.QWidget)
			c.bars = append(c.bars, bar)
			c.last = append(c.last, e)
		} else {
			c.last[i] = e
		}
		name := "." + e.Extension
		if e.Extension == "" {
			name = i18n.T("(none)")
		}
		mode := i18n.T("best")
		if e.AsIs == e.Plain {
			mode = i18n.T("as is")
		} else if e.AsIs > 0 {
			mode = i18n.T("mixed")
		}
		for j, v := range []string{name, sizeText(e.Plain), sizeText(e.Stored), mode, strconv.Itoa(e.Files)} {
			t.Item(i, j).SetText(v)
		}
		saved := 1 - float64(e.Stored)/float64(max(1, e.Plain))
		bar := c.bars[i]
		bar.SetAccessibleName(i18n.T("Space saved") + " — " + name)
		bar.SetFormat(fmt.Sprintf("%.1f%% · %.2f×", 100*saved, float64(e.Plain)/float64(max(1, e.Stored))))
		bar.SetAccessibleDescription(bar.Format())
		bar.SetValue(int(math.Round(1000 * max(0., saved))))
	}
}
