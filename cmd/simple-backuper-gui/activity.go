//go:build gui && cgo

package main

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

type activityControlPhase int

const (
	activityRunning activityControlPhase = iota
	activityPauseRequested
	activityPaused
	activityStopping
)

// Progress and its live details share one scrollable workspace.
type activity struct {
	widget          *qt.QWidget
	overview        *qt.QScrollArea
	progress        *qt.QWidget
	contextCard     *qt.QFrame
	context         *qt.QFormLayout
	backToResult    *qt.QPushButton
	title, route    *qt.QLabel
	compressionHead *qt.QLabel
	detailsPanel    *qt.QWidget
	phase, counts   *qt.QLabel
	stage, percent  *qt.QLabel
	current         *qt.QLineEdit
	alarms          *qt.QLabel
	checkHint       *qt.QLabel
	space           *qt.QProgressBar
	compression     *compressionTable
	bar             *qt.QProgressBar
	file            *fileMap
	details, recent *activityTable
	filter          *qt.QComboBox
	eventText       *qt.QPlainTextEdit
	events          []app.ProgressEvent
	shownEvents     []app.ProgressEvent
	control         activityControlPhase
	name, host      string
	backFromResult  func()
	snapshot        app.ProgressSnapshot
}

var eventKinds = []string{"All", "stored", "version", "error", "info", "skipped", "upkeep", "deleted", "unchanged", "Warnings only"}

func newActivity() *activity {
	a := &activity{
		widget: qt.NewQWidget2(), progress: qt.NewQWidget2(),
		title: operationHeading("", 1.6), route: operationValue(""),
		phase: operationHeading("", 1.25), counts: operationValue(""), stage: operationValue(""), percent: plainLabel(""),
		current: operationPath(), alarms: operationValue(""), checkHint: operationValue(i18n.T("The verdict will appear when the check finishes.")),
		space: operationProgressBar(), compression: newCompressionTable(), bar: operationProgressBar(), file: newFileMap(),
		details: newActivityTable(i18n.T("Progress details"), i18n.T("Metric"), i18n.T("Value")),
		recent:  newActivityTable(i18n.T("Recent events"), i18n.T("Time"), i18n.T("Kind"), i18n.T("Path"), i18n.T("Message")),
		filter:  qt.NewQComboBox2(), eventText: textPane(i18n.T("Selected event")),
		backToResult: qt.NewQPushButton3(i18n.T("Back to result")),
	}
	root := qt.NewQVBoxLayout(a.widget)
	root.SetContentsMargins(0, 0, 0, 0)
	overview := qt.NewQWidget2()
	col := qt.NewQVBoxLayout(overview)
	col.SetContentsMargins(0, 0, 0, 0)
	col.AddWidget(a.title.QWidget)
	col.AddWidget(a.route.QWidget)
	progressRow := qt.NewQHBoxLayout(a.progress)
	progressRow.SetContentsMargins(0, 0, 0, 0)
	card, phaseCol := operationCard()
	phaseCol.AddWidget(headingLabel(i18n.T("CURRENT PHASE")).QWidget)
	phaseCol.AddWidget(a.phase.QWidget)
	phaseCol.AddWidget(a.counts.QWidget)
	barRow := qt.NewQHBoxLayout2()
	barRow.AddWidget2(a.bar.QWidget, 1)
	barRow.AddWidget(a.percent.QWidget)
	phaseCol.AddLayout(barRow.QLayout)
	phaseCol.AddWidget(a.stage.QWidget)
	phaseCol.AddWidget(a.checkHint.QWidget)
	progressRow.AddWidget2(card.QWidget, 1)
	a.bar.SetTextVisible(false) // measured percentage sits next to the bar, never over the phase text
	a.bar.SetAccessibleName(i18n.T("Command progress"))
	a.percent.SetWordWrap(false)
	contextCard, contextCol := operationCard()
	a.contextCard = contextCard
	form := operationForm()
	a.context = form
	operationField(form, "Current path", a.current.QWidget)
	operationField(form, "Storage limit", a.space.QWidget)
	contextCol.AddLayout(form.QLayout)
	contextCol.AddWidget(a.alarms.QWidget)
	a.space.SetRange(0, 1000)
	a.space.SetAlignment(qt.AlignCenter)
	progressRow.AddWidget2(contextCard.QWidget, 1)
	col.AddWidget(a.progress)
	col.AddWidget(a.file.widget)
	a.buildDetails(col)
	a.overview = operationScroll(overview)
	root.AddWidget2(a.overview.QWidget, 1)
	operationAction(a.backToResult)
	root.AddWidget(a.backToResult.QWidget)
	a.backToResult.OnClicked(func() {
		if a.backFromResult != nil {
			a.backFromResult()
		}
	})
	a.reset("")
	return a
}

func (a *activity) buildDetails(col *qt.QVBoxLayout) {
	row := qt.NewQHBoxLayout2()
	eventPage := qt.NewQWidget2()
	eventCol := qt.NewQVBoxLayout(eventPage)
	eventCol.SetContentsMargins(0, 0, 0, 0)
	filterRow := qt.NewQHBoxLayout2()
	filterRow.AddWidget2(operationHeading(i18n.T("Recent events"), 1.1).QWidget, 1)
	kind := headingLabel(i18n.T("Kind:"))
	kind.SetBuddy(a.filter.QWidget)
	filterRow.AddWidget(kind.QWidget)
	filterRow.AddWidget(a.filter.QWidget)
	a.filter.SetAccessibleName(i18n.T("Kind:"))
	eventCol.AddLayout(filterRow.QLayout)
	for _, kind := range eventKinds {
		a.filter.AddItem(i18n.T(kind))
	}
	a.filter.OnCurrentIndexChanged(func(int) { a.showEvents() })
	a.recent.OnItemSelectionChanged(a.showSelectedEvent)
	// Keep a header and at least one row visible in a short window. Each
	// table can scroll independently without expanding the whole workspace.
	for _, table := range []*qt.QTableWidget{a.recent.QTableWidget, a.details.QTableWidget, a.compression.table} {
		table.SetSizePolicy2(qt.QSizePolicy__Expanding, qt.QSizePolicy__Ignored)
		table.SetMinimumHeight(table.HorizontalHeader().SizeHint().Height() +
			table.VerticalHeader().DefaultSectionSize() + table.HorizontalScrollBar().SizeHint().Height() + 2*table.FrameWidth())
	}
	a.eventText.SetLineWrapMode(qt.QPlainTextEdit__WidgetWidth)
	a.eventText.SetPlaceholderText(i18n.T("Select an event to read its full text."))
	a.eventText.SetSizePolicy2(qt.QSizePolicy__Expanding, qt.QSizePolicy__Ignored)
	a.eventText.SetMinimumHeight(4*a.eventText.FontMetrics().LineSpacing() + 2*a.eventText.FrameWidth() + 8)
	eventCol.AddWidget2(a.recent.QWidget, 3)
	eventCol.AddWidget2(a.eventText.QWidget, 1)
	row.AddWidget2(eventPage, 3)

	a.detailsPanel = qt.NewQWidget2()
	detailsCol := qt.NewQVBoxLayout(a.detailsPanel)
	detailsCol.SetContentsMargins(0, 0, 0, 0)
	detailsCol.AddWidget(operationHeading(i18n.T("Progress details"), 1.1).QWidget)
	detailsCol.AddWidget2(a.details.QWidget, 1)
	row.AddWidget2(a.detailsPanel, 2)
	col.AddLayout2(row.QLayout, 4)

	// Give the six-column compression table the full width, including in
	// the compact layout, so both the sizes and the savings stay readable.
	a.compressionHead = operationHeading(i18n.T("Compression of new data by extension"), 1.1)
	col.AddWidget(a.compressionHead.QWidget)
	col.AddWidget2(a.compression.table.QWidget, 1)
}

// Review the saved sample without presenting its phase as still running.
func (a *activity) review(back func()) {
	a.backFromResult = back
	a.title.SetText(i18n.T("Operation log"))
	a.progress.Hide()
	a.file.path.Show()
	a.backToResult.Show()
	a.overview.VerticalScrollBar().SetValue(0)
	a.filter.SetFocus()
}

func (a *activity) reset(name string) {
	a.name, a.snapshot, a.control = name, app.ProgressSnapshot{}, activityRunning
	a.host = ""
	if name == "backup" {
		a.host, _ = os.Hostname()
	}
	a.backFromResult = nil
	a.backToResult.Hide()
	a.progress.Show()
	a.overview.VerticalScrollBar().SetValue(0)
	a.details.ClearSelection()
	a.recent.ClearSelection()
	a.file.show(nil)
	a.compression.show(nil)
	a.details.show(nil)
	a.events = nil
	a.filter.SetCurrentIndex(0)
	a.showEvents()
	a.render(a.snapshot)
}

func (a *activity) sample(j *job) {
	if j.ctx != nil && j.ctx.Err() != nil {
		// The worker also cancels its context on normal return. In that case
		// the completion screen will replace this snapshot in the same tick.
		a.control = activityStopping
	}
	if s, ok := j.progress.Snapshot(); ok {
		a.render(s)
	} else {
		a.renderPhase(a.snapshot)
	}
}

// Only an acknowledged safe point should be presented as paused. The
// pause toggle by itself reports a request, not that all I/O has stopped.
func (a *activity) setControlPhase(control activityControlPhase) {
	a.control = control
	a.renderPhase(a.snapshot)
}

func (a *activity) render(s app.ProgressSnapshot) {
	a.snapshot = s
	title := activityTitle(a.name, s.Title)
	var route []string
	if mode := checkMode(s.Title); a.name == "check" && mode != "" {
		route = append(route, mode)
	}
	from := s.From
	if from == "" && s.To != "" && s.Backup != nil {
		from = a.host
	}
	if from != "" && s.To != "" {
		route = append(route, from+"  →  "+s.To)
	} else if from != "" {
		route = append(route, from)
	} else if s.To != "" {
		route = append(route, s.To)
	}
	if b := s.Backup; b != nil && b.Number > 0 {
		route = append(route, backupReference(b))
	}
	if !s.Started.IsZero() {
		route = append(route, fmt.Sprintf(i18n.T("%s elapsed"), s.At.Sub(s.Started).Round(time.Second)))
	}
	a.title.SetText(title)
	a.route.SetText(strings.Join(route, "   ·   "))
	a.route.SetVisible(len(route) > 0)
	a.renderPhase(s)
	current := s.Current
	if current == "" && s.Backup != nil {
		current = s.Backup.File
	}
	setOperationPath(a.current, current)
	var warnings []string
	for _, c := range s.Counters {
		if c.Alarm && c.Value != 0 {
			warnings = append(warnings, fmt.Sprintf("%s: %d", i18n.T(c.Name), c.Value))
		}
	}
	a.alarms.SetText(strings.Join(warnings, "   ·   "))
	a.alarms.SetVisible(len(warnings) != 0)
	b := s.Backup
	a.space.SetVisible(b != nil && b.SpaceLimit > 0)
	if b != nil && b.SpaceLimit > 0 {
		a.space.SetFormat(sizeText(b.SpaceUsed) + " / " + sizeText(b.SpaceLimit))
		a.space.SetValue(int(math.Round(1000 * min(1., max(0., float64(b.SpaceUsed)/float64(b.SpaceLimit))))))
	}
	// Never label a path as current after the engine advances to a pathless phase.
	a.context.SetRowVisible2(a.current.QWidget, current != "")
	a.context.SetRowVisible2(a.space.QWidget, b != nil && b.SpaceLimit > 0)
	a.contextCard.SetVisible(current != "" || !a.space.IsHidden() || len(warnings) > 0)
	a.file.show(b)
	// The context card already shows this path when it is the same file.
	a.file.path.SetVisible(b != nil && b.File != current)
	a.compression.show(b)
	rows := detailRows(s)
	a.details.show(rows)
	a.compressionHead.SetVisible(!a.compression.table.IsHidden())
	a.detailsPanel.SetVisible(a.name == "backup" || len(rows) > 0)
	if !slices.Equal(a.events, s.Events) {
		a.events = slices.Clone(s.Events)
		a.showEvents()
	}
}

func (a *activity) renderPhase(s app.ProgressSnapshot) {
	phase, explanation, known := activityPhase(s, a.control)
	if a.control != activityRunning {
		s.Rate, s.ETAKnown = 0, false
	}
	counts := phaseCounts(s)
	a.phase.SetText(phase)
	a.phase.SetAccessibleName(phase)
	a.counts.SetText(counts)
	a.counts.SetVisible(counts != "")
	a.stage.SetText(explanation)
	a.stage.SetVisible(explanation != "")
	a.checkHint.SetVisible(a.name == "check" || isCheckTitle(s.Title))
	a.bar.SetAccessibleDescription(strings.TrimSpace(phase + " " + counts))
	a.bar.SetToolTip(operationTooltip(strings.TrimSpace(phase + " " + counts)))
	a.percent.SetVisible(known)
	if known {
		a.bar.SetRange(0, 1000)
		a.bar.SetValue(int(math.Round(1000 * s.Fraction)))
		a.bar.SetFormat("%p%   ·   " + phase)
		a.percent.SetText(fmt.Sprintf(i18n.T("%.1f%%"), s.Fraction*100))
	} else {
		a.bar.SetRange(0, 0)
	}
	// An idle safe point must not look like work is still advancing.
	a.bar.SetVisible(a.control == activityRunning && !s.Stopping)
	a.percent.SetVisible(known && a.control == activityRunning && !s.Stopping)
}

func activityTitle(command, modelTitle string) string {
	switch {
	case command == "backup" || modelTitle == "backup":
		return i18n.T("Creating backup")
	case command == "check" || isCheckTitle(modelTitle):
		return i18n.T("Checking")
	case strings.HasPrefix(modelTitle, "dry run of restore"):
		return i18n.T("Comparing restore destination")
	case command == "restore":
		return i18n.T("Restoring")
	}
	if modelTitle != "" {
		return i18n.T(modelTitle)
	}
	if command != "" {
		return fmt.Sprintf(i18n.T("Running %s…"), command)
	}
	return i18n.T("No command running.")
}

func isCheckTitle(title string) bool {
	return title == "check" || strings.HasPrefix(title, "check ") || strings.HasPrefix(title, "deep check")
}

func checkMode(title string) string {
	mode := ""
	switch {
	case strings.HasPrefix(title, "check with decryption"):
		mode = i18n.T("Check with decryption")
	case strings.HasPrefix(title, "deep check"):
		mode = i18n.T("Deep check")
	case title != "":
		mode = i18n.T("Inventory check")
	}
	if strings.HasSuffix(title, " against disk") {
		mode += "   ·   " + i18n.T("Compare with disk")
	}
	return mode
}

func backupReference(b *app.BackupProgress) string {
	ref := fmt.Sprintf("#%d", b.Number)
	if b.Name != "" {
		ref += "  ·  " + b.Name
	}
	if b.Resumed {
		ref += i18n.T(" (continued)")
	}
	return ref
}

func activityPhase(s app.ProgressSnapshot, control activityControlPhase) (title, explanation string, measured bool) {
	switch {
	case s.Stopping || control == activityStopping:
		return i18n.T("Stopping"), i18n.T("Waiting for the command to finish safely."), false
	case control == activityPauseRequested:
		return i18n.T("Pause requested"), i18n.T("Waiting for a safe point."), false
	case control == activityPaused:
		return i18n.T("Paused"), i18n.T("Work is paused at a safe point."), false
	case s.Phase != "":
		if s.Phase == "starting" {
			return i18n.T("Starting…"), "", false
		}
		if stage, ok := strings.CutPrefix(s.Phase, "upkeep: "); ok {
			return fmt.Sprintf(i18n.T("upkeep: %s"), i18n.T(stage)), "", s.FractionKnown
		}
		return i18n.T(s.Phase), "", s.FractionKnown
	case s.Backup != nil && s.Stage == "walking" && !s.Backup.ScanDone:
		return i18n.T("Walking files"), i18n.T("Counting paths. Total size and time remaining are not yet known."), false
	case s.Backup != nil && s.Stage == "walking":
		return i18n.T("Processing backup data"), "", s.FractionKnown
	case s.Stage != "":
		return i18n.T(s.Stage), "", s.FractionKnown
	default:
		return i18n.T("Starting…"), "", s.FractionKnown
	}
}

func phaseCounts(s app.ProgressSnapshot) string {
	var parts []string
	b := s.Backup
	if b != nil && b.Upkeep != nil {
		u := b.Upkeep
		left := max(0, u.Deadline.Sub(s.At).Round(time.Second))
		parts = append(parts, fmt.Sprintf(i18n.T("stage %d/%d"), u.Stage, u.Stages), i18n.T("budget left ")+left.String())
	}
	switch {
	case b != nil && b.Upkeep == nil && !b.ScanDone && s.Phase == "" && s.Stage == "walking":
		parts = append(parts, fmt.Sprintf(i18n.T("%d paths scanned"), b.ScannedPaths))
	case b == nil || b.Upkeep != nil || s.Phase == "":
		if s.Unit != "" && s.Phase == "" {
			if s.ItemsTotal > 0 {
				parts = append(parts, fmt.Sprintf(i18n.T("%d / %d %s"), s.Items, s.ItemsTotal, i18n.T(s.Unit)))
			} else {
				parts = append(parts, fmt.Sprintf(i18n.T("%d %s"), s.Items, i18n.T(s.Unit)))
			}
		}
	}
	// Named phases may have their own byte total (e.g. uploading a
	// database), but must not reuse the walk's counts or ETA.
	if s.BytesTotal > 0 && s.FractionKnown && (s.Phase == "" || s.Unit == "") && (b == nil || b.ScanDone || s.Phase != "") {
		parts = append(parts, sizeText(s.Bytes)+" / "+sizeText(s.BytesTotal))
	} else if s.Bytes > 0 && s.Phase == "" && (b == nil || b.ScanDone) {
		parts = append(parts, sizeText(s.Bytes))
	}
	if s.Phase == "" && s.FractionKnown && (b == nil || b.ScanDone || b.Upkeep != nil) && !s.Stopping {
		if s.Rate > 0 {
			rate := fmt.Sprintf("%.1f %s/s", s.Rate, i18n.T(s.RateUnit))
			if s.RateUnit == "bytes" {
				rate = sizeText(int64(s.Rate)) + "/s"
			}
			parts = append(parts, rate)
		}
		if s.ETAKnown {
			prefix := i18n.T("ETA ")
			if b != nil {
				prefix = i18n.T("Walk ETA ")
			}
			parts = append(parts, prefix+s.ETA.Round(time.Second).String())
		}
	}
	return strings.Join(parts, "   ·   ")
}

// SI units, as used by space_limit and the terminal displays.
func sizeText(n int64) string {
	v := float64(n)
	for _, unit := range []string{"B", "KB", "MB", "GB", "TB", "PB", "EB"} {
		if v < 1000 {
			if unit == "B" {
				return fmt.Sprintf("%d B", n)
			}
			return fmt.Sprintf("%.1f %s", v, unit)
		}
		v /= 1000
	}
	return fmt.Sprintf("%d B", n)
}

func (a *activity) finish(ok bool) {
	// The result screen owns the verdict; diagnostics still have the final
	// event list and counters. Stop any hidden indeterminate animation.
	a.bar.SetRange(0, 1000)
	a.bar.Reset()
	if ok {
		a.bar.SetValue(1000)
	}
}
