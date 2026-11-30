//go:build gui && cgo

package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

// The last result lives on its command screen. Reading it, switching to
// diagnostics, and inspecting the last live events never start a command.
type commandScreen struct {
	hasResult  bool
	widget     *qt.QWidget
	layout     *qt.QVBoxLayout
	summary    *qt.QLabel
	copyReport *qt.QPushButton
	diagnostic string
	live       *activity
	tables     *qt.QTabWidget

	result            *qt.QStackedWidget
	resultOverview    *qt.QWidget
	resultLayout      *qt.QVBoxLayout
	resultBody        *qt.QScrollArea
	resultActions     *qt.QWidget
	resultTitle       string
	resultBackup      int64
	diagnosticPage    *qt.QWidget
	diagnosticText    *qt.QPlainTextEdit
	diagnosticCaption *qt.QLabel
	showDiagnostic    *qt.QPushButton
	backFromReport    *qt.QPushButton
	inspectEvents     *qt.QPushButton
	archive           *qt.QPushButton
	openArchive       func()
}

func newCommandScreen(name string) *commandScreen {
	s := &commandScreen{widget: qt.NewQWidget2(), summary: operationHeading("", 1.6),
		result: qt.NewQStackedWidget2(), resultOverview: qt.NewQWidget2(), diagnosticPage: qt.NewQWidget2(),
		showDiagnostic: qt.NewQPushButton3(i18n.T("Diagnostic text")), copyReport: qt.NewQPushButton3(i18n.T("Copy diagnostic report")),
		backFromReport: qt.NewQPushButton3(i18n.T("Back to result")), inspectEvents: qt.NewQPushButton3(i18n.T("Operation log")),
		archive: qt.NewQPushButton3(i18n.T("Open archive")), diagnosticText: textPane(i18n.T("Diagnostic text")),
		diagnosticCaption: operationValue("")}
	s.layout = qt.NewQVBoxLayout(s.widget)
	s.layout.AddWidget(s.summary.QWidget)
	s.resultLayout = qt.NewQVBoxLayout(s.resultOverview)
	s.resultLayout.SetContentsMargins(0, 0, 0, 0)
	s.resultActions = qt.NewQWidget2()
	actions := qt.NewQVBoxLayout(s.resultActions)
	actions.SetContentsMargins(0, 0, 0, 0)
	for _, b := range []*qt.QPushButton{s.archive, s.showDiagnostic, s.inspectEvents} {
		operationAction(b)
		actions.AddWidget(b.QWidget)
	}
	s.resultLayout.AddWidget(s.resultActions)
	s.result.AddWidget(s.resultOverview)

	diag := qt.NewQVBoxLayout(s.diagnosticPage)
	diag.SetContentsMargins(0, 0, 0, 0)
	diag.AddWidget(s.diagnosticCaption.QWidget)
	diag.AddWidget2(s.diagnosticText.QWidget, 1)
	for _, b := range []*qt.QPushButton{s.copyReport, s.backFromReport} {
		operationAction(b)
		diag.AddWidget(b.QWidget)
	}
	s.diagnosticText.SetLineWrapMode(qt.QPlainTextEdit__WidgetWidth)
	s.result.AddWidget(s.diagnosticPage)
	s.layout.AddWidget2(s.result.QWidget, 1)
	s.result.Hide()
	s.copyReport.SetToolTip(i18n.T("Copy the most recent command messages (up to 256 KiB)."))
	s.copyReport.OnClicked(func() { qt.QGuiApplication_Clipboard().SetText(s.diagnostic) })
	s.showDiagnostic.OnClicked(func() {
		s.summary.SetText(i18n.T("Diagnostics"))
		s.summary.Show()
		if s.diagnosticText.Document().IsEmpty() {
			s.diagnosticText.SetPlainText(s.diagnostic)
		}
		s.result.SetCurrentWidget(s.diagnosticPage)
		s.diagnosticText.SetFocus()
	})
	s.backFromReport.OnClicked(func() {
		s.showResult()
		s.showDiagnostic.SetFocus()
	})
	s.archive.OnClicked(func() {
		if s.openArchive != nil {
			s.openArchive()
		}
	})
	s.inspectEvents.OnClicked(func() {
		s.summary.Hide()
		s.result.Hide()
		s.live.widget.Show()
		s.live.review(func() {
			s.showResult()
			s.inspectEvents.SetFocus()
		})
	})
	s.summary.SetText(fmt.Sprintf(i18n.T("Ready to run %s."), name))
	return s
}

func (s *commandScreen) resetResult() {
	if s.tables != nil {
		s.tables.Hide()
		s.tables.DeleteLater()
		s.tables = nil
	}
	if s.resultBody != nil {
		s.resultBody.Hide()
		s.resultBody.DeleteLater()
		s.resultBody = nil
	}
	s.summary.Clear()
	s.summary.Hide()
	s.summary.SetToolTip("")
	s.result.Hide()
	s.result.SetCurrentWidget(s.resultOverview)
	s.diagnosticText.Clear()
	s.diagnosticCaption.Clear()
	s.diagnostic, s.resultTitle, s.resultBackup = "", "", 0
}

func (s *commandScreen) showResult() {
	if s.live != nil {
		s.live.widget.Hide()
	}
	s.summary.SetText(s.resultTitle)
	s.summary.Show()
	s.archive.SetVisible(s.resultBackup > 0 && s.openArchive != nil)
	s.resultActions.SetVisible(!s.archive.IsHidden() || !s.showDiagnostic.IsHidden() || !s.inspectEvents.IsHidden())
	s.result.SetCurrentWidget(s.resultOverview)
	s.result.SetVisible(s.resultBody != nil || s.tables != nil || !s.resultActions.IsHidden())
}

// The launcher can return to a previous result without replaying its job.
func (s *commandScreen) showPrevious() {
	if s.hasResult {
		s.showResult()
	}
}

func (s *commandScreen) finishResult(j *job, msg string) {
	s.diagnostic = strings.TrimSpace(j.output.drain())
	if j.err != nil {
		s.diagnostic = strings.TrimSpace(s.diagnostic + "\n" + j.err.Error())
		s.summary.SetToolTip(operationTooltip(j.err.Error()))
	} else if j.name == "init" || j.name == "connect" || j.name == "rekey" {
		// These commands return short user-facing instructions rather than a data set.
		if s.diagnostic != "" && len(s.diagnostic) < 4096 {
			msg = s.diagnostic
		}
	}
	p, haveProgress := j.progress.Snapshot()
	verdict, hint := resultVerdict(j, msg, p)
	s.resultTitle = verdict
	if j.name == "check" && len(j.tables) != 0 {
		s.diagnostic = checkDiagnostic(s.diagnostic, j.tables)
	}
	caption := []string{verdict}
	if p.Backup != nil && p.Backup.Number > 0 {
		caption = append(caption, backupReference(p.Backup))
	}
	if finished := resultTime(p.At); finished != "" {
		caption = append(caption, finished)
	}
	s.diagnosticCaption.SetText(strings.Join(caption, "   ·   "))
	s.showDiagnostic.SetVisible(s.diagnostic != "" && s.diagnostic != verdict)
	s.inspectEvents.SetVisible(haveProgress && s.live != nil && (len(p.Events) > 0 || len(p.Counters) > 0 || p.Backup != nil))
	if b := p.Backup; j.err == nil && b != nil {
		s.resultBackup = b.Number
	}

	frame, col := operationCard()
	form := operationForm()
	if p.Backup != nil && p.Backup.Number > 0 {
		operationRow(form, "Backup", backupReference(p.Backup))
		if j.err == nil {
			operationRow(form, "Verdict", i18n.T("Completed"))
		}
	}
	if haveProgress {
		if j.name == "check" {
			operationRow(form, "Mode", checkMode(p.Title))
		}
		if j.name == "restore" {
			operationRow(form, "Archive path", p.From)
			operationRow(form, "Final path", p.To)
			// The restore task names its resolved backup after lookup.
			// Keep its identifier and quoted name verbatim.
			displayBackup := strings.TrimPrefix(p.Title, "dry run of ")
			if ref, ok := strings.CutPrefix(displayBackup, "restore of backup "); ok {
				operationRow(form, "Backup", ref)
			}
		} else {
			operationRow(form, "Source", p.From)
			operationRow(form, "Destination", p.To)
		}
		operationRow(form, "Finished at", resultTime(p.At))
		for _, c := range p.Counters {
			// A full check's findings tables carry their authoritative
			// totals, including differences not counted as storage errors.
			if j.name == "check" && len(j.tables) != 0 {
				continue
			}
			if c.Alarm || (j.name == "restore" && (c.Name == "written" || c.Name == "to write" || c.Name == "unchanged")) {
				operationRow(form, c.Name, strconv.FormatInt(c.Value, 10))
			}
		}
	}
	if hint != "" {
		operationRow(form, "Result", hint)
	}
	if form.RowCount() != 0 {
		col.AddLayout(form.QLayout)
		s.resultBody = operationScroll(frame.QWidget)
		// Structured reports below keep their own scroll region for navigating
		// long names, while summary-only commands can use the full height.
		s.resultLayout.InsertWidget(0, s.resultBody.QWidget)
	} else {
		frame.DeleteLater()
	}
	for _, report := range j.tables {
		if len(report.rows) == 0 {
			continue
		}
		if s.tables == nil {
			s.tables = qt.NewQTabWidget2()
			s.tables.SetElideMode(qt.ElideRight)
			s.resultLayout.InsertWidget2(s.resultLayout.IndexOf(s.resultActions), s.tables.QWidget, 2)
		}
		view := resultTable(reportRows(j.name, report.rows))
		view.SetAccessibleName(i18n.T(report.title))
		tab := s.tables.AddTab(view.QWidget, strings.ReplaceAll(i18n.T(report.title), "&", "&&"))
		s.tables.SetTabToolTip(tab, operationTooltip(i18n.T(report.title)))
	}
	if s.resultBody != nil {
		s.resultLayout.SetStretchFactor(s.resultBody.QWidget, 1)
	}
	s.showResult()
}

// The Check callback replaces text output for findings. Put those examples
// back into the diagnostic view without feeding large generic report tables
// into it or changing the existing bounded-output contract.
func checkDiagnostic(text string, tables []reportTable) string {
	var output pendingOutput
	output.Write([]byte(text))
	for _, report := range tables {
		if len(report.rows) == 0 {
			continue
		}
		fmt.Fprintln(&output, "\n"+i18n.T(report.title))
		for _, row := range reportRows("check", report.rows) {
			fmt.Fprintln(&output, strings.Join(row, "\t"))
		}
	}
	return strings.TrimSpace(strings.ToValidUTF8(output.drain(), string(utf8.RuneError)))
}

func resultTime(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.Local().Format("2006-01-02 15:04")
}

func resultVerdict(j *job, message string, p app.ProgressSnapshot) (string, string) {
	switch j.name {
	case "backup":
		if j.err == nil {
			for _, c := range p.Counters {
				if c.Alarm && c.Value > 0 {
					return i18n.T("Backup completed with warnings"), i18n.T("Review the warnings before relying on this backup.")
				}
			}
			return i18n.T("Backup completed"), ""
		}
	case "check":
		// Check returns an error for findings, but that is a completed check,
		// not a command failure. A structured findings table is the evidence.
		storageProblems, differences := false, false
		for _, r := range j.tables {
			switch r.title {
			case "Storage problems":
				storageProblems = true
			case "Disk differences (timing unclear)", "Likely changes during backup", "Likely changes after backup":
				differences = true
			}
		}
		if storageProblems {
			return i18n.T("Storage problems found"), i18n.T("Review the findings and verify access to the listed objects.")
		}
		if differences {
			return i18n.T("Differences found"), i18n.T("Files on disk may have changed since the backup. A difference does not by itself indicate archive damage.")
		}
		if j.err == nil {
			return i18n.T("Check completed"), i18n.T("No problems found.")
		}
	case "restore":
		if j.err == nil {
			if strings.HasPrefix(p.Title, "dry run of restore") {
				return i18n.T("Restore preview completed"), i18n.T("No data was written.")
			}
			return i18n.T("Restore completed"), ""
		}

	}
	if headline, detail, ok := strings.Cut(message, ": "); j.err != nil && ok {
		return headline, detail
	}
	return message, ""
}

// Only check emits untranslated table headings and finding categories.
// Examples and all other report cells are data (paths, ids, numbers).
func reportRows(command string, source [][]string) [][]string {
	if command != "check" || len(source[0]) != 3 || source[0][0] != "Finding" {
		return source
	}
	rows := make([][]string, len(source))
	for i, row := range source {
		rows[i] = append([]string(nil), row...)
		if i == 0 {
			for j := range row {
				rows[i][j] = i18n.T(row[j])
			}
		} else if len(row) > 0 {
			rows[i][0] = i18n.T(row[0])
		}
	}
	return rows
}

// ls may return a large directory. Qt requests visible cells instead of
// constructing a widget/item for every entry on the event thread.
func resultTable(rows [][]string) *qt.QTableView {
	view := qt.NewQTableView2()
	model := qt.NewQAbstractTableModel2(view.QObject)
	header := rows[0]
	model.OnRowCount(func(parent *qt.QModelIndex) int {
		if parent.IsValid() {
			return 0
		}
		return len(rows) - 1
	})
	model.OnColumnCount(func(parent *qt.QModelIndex) int {
		if parent.IsValid() {
			return 0
		}
		return len(header)
	})
	// miqt copies the returned QVariant immediately after each callback.
	empty, value := qt.NewQVariant(), qt.NewQVariant()
	model.OnDestroyed(func() { empty.Delete(); value.Delete() })
	cell := func(text string) *qt.QVariant { v := qt.NewQVariant14(text); value.Swap(v); v.Delete(); return value }
	model.OnData(func(index *qt.QModelIndex, role int) *qt.QVariant {
		r, c := index.Row()+1, index.Column()
		if (role != int(qt.DisplayRole) && role != int(qt.ToolTipRole)) || r < 1 || r >= len(rows) || c < 0 || c >= len(rows[r]) {
			return empty
		}
		if role == int(qt.ToolTipRole) {
			return cell(operationTooltip(rows[r][c]))
		}
		return cell(rows[r][c])
	})
	model.OnHeaderData(func(_ func(int, qt.Orientation, int) *qt.QVariant, i int, o qt.Orientation, role int) *qt.QVariant {
		if role == int(qt.DisplayRole) && o == qt.Horizontal && i >= 0 && i < len(header) {
			return cell(header[i])
		}
		return empty
	})
	view.SetModel(model.QAbstractItemModel)
	view.VerticalHeader().Hide()
	view.SetAlternatingRowColors(true)
	view.SetEditTriggers(qt.QAbstractItemView__NoEditTriggers)
	headerView := view.HorizontalHeader()
	headerView.SetStretchLastSection(true)
	headerView.SetResizeContentsPrecision(50)
	view.ResizeColumnsToContents()
	for c := range header {
		view.SetColumnWidth(c, min(view.ColumnWidth(c), headerView.DefaultSectionSize()*3))
	}
	return view
}
