//go:build gui && cgo

package main

import (
	"fmt"
	"strconv"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

// Update only changed cells so a live sample doesn't discard selection or scroll.
type activityTable struct {
	*qt.QTableWidget
	rows [][]string
}

func newActivityTable(name string, columns ...string) *activityTable {
	t := qt.NewQTableWidget3(0, len(columns))
	t.SetAccessibleName(name)
	t.SetEditTriggers(qt.QAbstractItemView__NoEditTriggers)
	t.SetHorizontalHeaderLabels(columns)
	t.SetAlternatingRowColors(true)
	t.SetSelectionBehavior(qt.QAbstractItemView__SelectRows)
	t.SetSelectionMode(qt.QAbstractItemView__SingleSelection)
	t.VerticalHeader().Hide()
	t.HorizontalHeader().SetStretchLastSection(true)
	t.HorizontalHeader().SetSectionResizeMode2(0, qt.QHeaderView__ResizeToContents)
	if len(columns) == 4 { // event time, kind and path; the full path is below the table
		t.HorizontalHeader().SetSectionResizeMode2(1, qt.QHeaderView__ResizeToContents)
	}
	return &activityTable{QTableWidget: t}
}

func (t *activityTable) show(rows [][]string) {
	if len(rows) != len(t.rows) {
		t.SetRowCount(len(rows))
	}
	for i, row := range rows {
		for j, value := range row {
			if i >= len(t.rows) {
				t.SetItem(i, j, qt.NewQTableWidgetItem2(value))
			} else if t.rows[i][j] != value {
				t.Item(i, j).SetText(value)
			}
		}
	}
	t.rows = rows
}

func detailRows(s app.ProgressSnapshot) [][]string {
	var rows [][]string
	add := func(name, value string) { rows = append(rows, []string{name, value}) }
	for _, c := range s.Counters {
		add(i18n.T(c.Name), strconv.FormatInt(c.Value, 10))
	}
	b := s.Backup
	if b == nil {
		return rows
	}
	add(i18n.T("Scanned"), fmt.Sprintf(i18n.T("%d paths, %s"), b.ScannedPaths, sizeText(b.ScannedBytes)))
	add(i18n.T("New data"), fmt.Sprintf(i18n.T("%s stored as %s"), sizeText(b.PlainNew), sizeText(b.StoredNew)))
	add(i18n.T("Already stored"), sizeText(b.PlainOld))
	space := sizeText(b.SpaceUsed)
	if b.SpaceLimit > 0 {
		space += " / " + sizeText(b.SpaceLimit)
	} else {
		space += i18n.T(" (no limit)")
	}
	add(i18n.T("Space used"), space)
	if b.DeletedVersions > 0 {
		add(i18n.T("Space freed"), fmt.Sprintf(i18n.T("%s by deleting %d versions"), sizeText(b.DeletedBytes), b.DeletedVersions))
	}
	add(i18n.T("Checkpoints"), strconv.Itoa(b.Checkpoints))
	if !b.LastCheckpoint.IsZero() {
		add(i18n.T("Last checkpoint"), fmt.Sprintf("%s (%s)", b.LastCheckpoint.Format("15:04:05"), sizeText(b.CheckpointSize)))
	}
	if !b.NextCheckpoint.IsZero() {
		add(i18n.T("Next checkpoint"), b.NextCheckpoint.Format("15:04:05"))
	}
	if u := b.Uploads; u.Known {
		add(i18n.T("Uploads"), fmt.Sprintf(i18n.T("%d / %d parts · %s / %s · %.0f%% busy"), u.Parts, u.Max, sizeText(u.Bytes), sizeText(u.Budget), u.Busy*100))
		add(i18n.T("Upload queue"), fmt.Sprintf(i18n.T("%d versions waiting · %d earlier parts in flight"), u.Waiting, u.Earlier))
		if u.CountsSent {
			add(i18n.T("Sent"), fmt.Sprintf("%s · %s/s", sizeText(u.Sent), sizeText(int64(u.Rate))))
		}
	}
	return rows
}

// Preserve the selected event itself when the ring drops its oldest entry;
// retaining only the row index would silently select a different message.
func (a *activity) showEvents() {
	var selected app.ProgressEvent
	hasSelection := false
	if row := a.recent.CurrentRow(); row >= 0 && row < len(a.shownEvents) && len(a.recent.SelectedItems()) != 0 {
		selected, hasSelection = a.shownEvents[row], true
	}
	index := a.filter.CurrentIndex()
	var rows [][]string
	var shown []app.ProgressEvent
	selectedRow := -1
	for _, e := range a.events {
		if !showEvent(index, e.Kind) {
			continue
		}
		if hasSelection && selected == e {
			selectedRow = len(rows)
		}
		rows = append(rows, []string{e.At.Format("15:04:05"), i18n.T(e.Kind), e.Path, e.Text})
		shown = append(shown, e)
	}
	bar := a.recent.VerticalScrollBar()
	tail := bar.Value() == bar.Maximum()
	a.shownEvents = shown
	a.recent.show(rows)
	if selectedRow >= 0 {
		if a.recent.CurrentRow() != selectedRow {
			a.recent.SelectRow(selectedRow)
		}
	} else {
		a.recent.ClearSelection()
	}
	a.showSelectedEvent()
	if tail && selectedRow < 0 {
		a.recent.ScrollToBottom()
	}
}

func showEvent(index int, kind string) bool {
	if index <= 0 || index >= len(eventKinds) {
		return true
	}
	switch eventKinds[index] {
	case "Warnings only":
		return kind == "error" || kind == "warning" || kind == "skipped"
	default:
		return kind == eventKinds[index]
	}
}

func (a *activity) showSelectedEvent() {
	text := ""
	if row := a.recent.CurrentRow(); row >= 0 && row < len(a.shownEvents) && len(a.recent.SelectedItems()) != 0 {
		e := a.shownEvents[row]
		text = e.At.Format("15:04:05") + "   ·   " + i18n.T(e.Kind)
		if e.Path != "" {
			text += "\n" + e.Path
		}
		if e.Text != "" {
			text += "\n\n" + e.Text
		}
	}
	if text != a.eventText.ToPlainText() {
		a.eventText.SetPlainText(text)
	}
}
