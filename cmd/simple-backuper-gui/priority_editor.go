//go:build gui && cgo

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

type priorityEditor struct {
	form     *qt.QWidget
	edit     *qt.QPushButton
	remove   *qt.QPushButton
	detail   *qt.QLabel
	notice   *qt.QLabel
	model    *app.FilesEditor
	rules    *qt.QTreeWidget
	pattern  *qt.QLineEdit
	entries  map[string]*qt.QTreeWidgetItem
	selected string // rule whose effective matches are highlighted
	editing  string // original pattern of the rule being edited
	timer    *qt.QTimer
	cancel   context.CancelFunc
	result   chan string
	tree     *qt.QTreeWidget
	input    *qt.QLineEdit
	save     *qt.QPushButton
	status   *qt.QLabel
	items    map[string]*qt.QTreeWidgetItem
}

// The cards share the native palette in dark themes. The light theme uses
// the prototype's muted green selection in both focused and inactive views.
func stylePriorityPage(page *commandScreen) {
	page.widget.SetProperty("objectName", qt.NewQVariant14("composition"))
	css := `QWidget#composition {background: palette(window);}
 QFrame#card {background: palette(base); border: 1px solid palette(mid); border-radius: 7px;}
 QLabel#heading {font-size: 22pt; font-weight: 600;}
 QLabel#panelTitle, QLabel#resultValue {font-size: 14pt; font-weight: 600;}
 QLabel#intro, QLabel#panelHint, QLabel#resultHint {font-size: 10pt;}
 QTreeWidget {border: none; background: palette(base); show-decoration-selected: 1;}
 QTreeWidget::item {padding: 8px 6px;}
 QHeaderView::section {padding: 6px; border: none; background: palette(alternate-base);}
 QPushButton {padding: 7px 10px;}
 QFrame#result {background: palette(alternate-base); border-radius: 7px;}`
	if page.widget.Palette().Base().Color().Lightness() > 160 {
		css += `QWidget#composition {background: #f5f8f6; color: #20343a;}
 QFrame#card {border-color: #bdceca;}
 QLabel#heading, QLabel#panelTitle, QLabel#resultValue {color: #20343a;}
 QLabel#intro, QLabel#panelHint, QLabel#resultHint {color: #49636d;}
 QTreeWidget {selection-background-color: #d9efe6; selection-color: #20343a;}
 QTreeWidget::item:selected {background: #d9efe6; color: #20343a;}
 QHeaderView::section {background: #ecf2ef; color: #38555f;}
 QPushButton {background: palette(base); border: 1px solid #bdceca; border-radius: 5px;}
 QPushButton:hover {background: #ecf2ef;}
 QPushButton:focus {border-color: #137d6b;}
 QPushButton:disabled {color: palette(mid);}
 QFrame#result {background: #e4eee9;}`
	}
	page.widget.SetStyleSheet(css)
}

func priorityCard(title, hint string, tree *qt.QTreeWidget) (*qt.QFrame, *qt.QVBoxLayout) {
	card := qt.NewQFrame2()
	card.SetProperty("objectName", qt.NewQVariant14("card"))
	box := qt.NewQVBoxLayout(card.QWidget)
	box.SetContentsMargins(12, 12, 12, 12)
	label := headingLabel(title)
	label.SetProperty("objectName", qt.NewQVariant14("panelTitle"))
	box.AddWidget(label.QWidget)
	sublabel := plainLabel(hint)
	sublabel.SetProperty("objectName", qt.NewQVariant14("panelHint"))
	box.AddWidget(sublabel.QWidget)
	box.AddSpacing(4)
	box.AddWidget2(tree.QWidget, 1)
	return card, box
}

func newPriorityEditor(page *commandScreen) *priorityEditor {
	p := &priorityEditor{tree: qt.NewQTreeWidget2(), input: qt.NewQLineEdit2(), save: qt.NewQPushButton3(i18n.T("Save rule")), status: plainLabel(""), detail: plainLabel("")}
	page.summary.SetProperty("objectName", qt.NewQVariant14("heading"))
	page.summary.SetText(i18n.T("Rules"))
	page.layout.SetContentsMargins(22, 34, 22, 24)
	page.layout.SetSpacing(16)
	compact := false
	page.widget.OnResizeEvent(func(super func(*qt.QResizeEvent), event *qt.QResizeEvent) {
		super(event)
		nowCompact := page.widget.Width() < 800
		if compact == nowCompact {
			return
		}
		compact = nowCompact
		if compact {
			page.layout.SetContentsMargins(12, 10, 12, 10)
			page.layout.SetSpacing(8)
		} else {
			page.layout.SetContentsMargins(22, 34, 22, 24)
			page.layout.SetSpacing(16)
		}
	})
	intro := plainLabel(i18n.T("Select a path to see which rule sets its priority."))
	intro.SetProperty("objectName", qt.NewQVariant14("intro"))
	page.layout.AddWidget(intro.QWidget)
	page.layout.AddSpacing(6)
	p.rules = qt.NewQTreeWidget2()
	p.rules.SetRootIsDecorated(false)
	p.pattern = qt.NewQLineEdit2()
	p.pattern.SetPlaceholderText(i18n.T("Absolute path or glob"))
	p.tree.SetHeaderLabels([]string{i18n.T("Path"), i18n.T("Priority")})
	p.rules.SetHeaderLabels([]string{i18n.T("Pattern"), i18n.T("Priority")})
	for _, tree := range []*qt.QTreeWidget{p.tree, p.rules} {
		tree.SetFont(qt.QFontDatabase_SystemFont(qt.QFontDatabase__FixedFont))
		tree.SetUniformRowHeights(true)
		tree.SetAllColumnsShowFocus(true)
		tree.Header().SetFont(page.widget.Font())
		tree.Header().SetStretchLastSection(false)
		tree.Header().SetSectionResizeMode2(0, qt.QHeaderView__Stretch)
		tree.Header().SetSectionResizeMode2(1, qt.QHeaderView__ResizeToContents)
	}
	p.tree.SetAccessibleName(i18n.T("Local paths"))
	p.rules.SetAccessibleName(i18n.T("Rules"))
	p.tree.SetExpandsOnDoubleClick(false)
	p.tree.SetToolTip(i18n.T("Double-click a path to create or select its exact rule."))
	p.tree.SetSelectionMode(qt.QAbstractItemView__ExtendedSelection)
	split := qt.NewQSplitter3(qt.Horizontal)
	split.SetChildrenCollapsible(false)
	split.SetHandleWidth(10)
	left, treeBox := priorityCard(i18n.T("Local paths"), i18n.T("Effective priority"), p.tree)
	right, box := priorityCard(i18n.T("Rules"), i18n.T("Saved to the local configuration"), p.rules)
	p.notice = plainLabel("")
	p.notice.Hide()
	treeBox.AddWidget(p.notice.QWidget)
	split.AddWidget(left.QWidget)
	split.AddWidget(right.QWidget)
	split.SetSizes([]int{460, 480})
	page.layout.AddWidget2(split.QWidget, 1)
	actions := qt.NewQHBoxLayout2()
	add := qt.NewQPushButton3(i18n.T("+ Pattern"))
	p.edit = qt.NewQPushButton3(i18n.T("Edit rule"))
	p.remove = qt.NewQPushButton3(i18n.T("Delete rule"))
	actions.AddWidget(add.QWidget)
	actions.AddWidget(p.edit.QWidget)
	actions.AddWidget(p.remove.QWidget)
	actions.AddStretch()
	box.AddLayout(actions.QLayout)
	p.form = qt.NewQWidget2()
	form := qt.NewQFormLayout(p.form)
	form.SetContentsMargins(0, 0, 0, 0)
	form.AddRow3(i18n.T("Pattern"), p.pattern.QWidget)
	form.AddRow3(i18n.T("Priority"), p.input.QWidget)
	p.pattern.SetAccessibleName(i18n.T("Pattern"))
	p.input.SetAccessibleName(i18n.T("Priority"))
	buttons := qt.NewQHBoxLayout2()
	cancelButton := qt.NewQPushButton3(i18n.T("Cancel"))
	buttons.AddWidget(p.save.QWidget)
	buttons.AddWidget(cancelButton.QWidget)
	hint := headingLabel(i18n.T("Priority 0 excludes matching paths."))
	hint.SetAlignment(qt.AlignRight | qt.AlignVCenter)
	buttons.AddWidget2(hint.QWidget, 1)
	form.AddRowWithLayout(buttons.QLayout)
	box.AddWidget(p.form)
	p.form.Hide()
	add.OnClicked(func() { p.reset(); p.form.Show(); p.pattern.SetFocus() })
	p.edit.OnClicked(p.beginEdit)
	p.remove.OnClicked(func() {
		item := p.rules.CurrentItem()
		if item == nil || item.UnsafePointer() == nil {
			return
		}
		name := item.Text(0)
		dialog := qt.NewQMessageBox(page.widget)
		dialog.SetWindowTitle(i18n.T("Delete rule"))
		dialog.SetIcon(qt.QMessageBox__Warning)
		dialog.SetTextFormat(qt.PlainText)
		dialog.SetText(fmt.Sprintf(i18n.T("Delete rule %q? Matching paths may get a different priority."), name))
		dialog.SetStandardButtons(qt.QMessageBox__Yes | qt.QMessageBox__No)
		dialog.Button(qt.QMessageBox__Yes).SetText(i18n.T("Delete rule"))
		dialog.Button(qt.QMessageBox__No).SetText(i18n.T("Cancel"))
		dialog.SetDefaultButtonWithButton(qt.QMessageBox__No)
		confirmed := dialog.Exec() == int(qt.QMessageBox__Yes)
		dialog.DeleteLater()
		if confirmed {
			p.deleteRule(name)
		}
	})
	p.input.OnReturnPressed(p.apply)
	p.pattern.OnReturnPressed(func() { p.input.SetFocus() })
	cancel := qt.NewQShortcut2(qt.NewQKeySequence2("Esc"), p.form.QObject)
	cancel.SetContext(qt.WidgetWithChildrenShortcut)
	closeForm := func() {
		if name := p.editing; name != "" {
			p.pickRule(name)
		} else {
			p.reset()
		}
		p.rules.SetFocus()
	}
	cancel.OnActivated(closeForm)
	cancelButton.OnClicked(closeForm)
	result := qt.NewQFrame2()
	result.SetProperty("objectName", qt.NewQVariant14("result"))
	row := qt.NewQVBoxLayout(result.QWidget)
	row.SetContentsMargins(16, 13, 16, 13)
	resultHint := headingLabel(i18n.T("Effective rule"))
	resultHint.SetProperty("objectName", qt.NewQVariant14("resultHint"))
	row.AddWidget(resultHint.QWidget)
	p.status.SetProperty("objectName", qt.NewQVariant14("resultValue"))
	row.AddWidget(p.status.QWidget)
	row.AddWidget(p.detail.QWidget)
	page.layout.AddWidget(result.QWidget)
	stylePriorityPage(page)
	qt.QWidget_SetTabOrder(p.tree.QWidget, p.rules.QWidget)
	qt.QWidget_SetTabOrder(p.rules.QWidget, add.QWidget)
	qt.QWidget_SetTabOrder(add.QWidget, p.edit.QWidget)
	qt.QWidget_SetTabOrder(p.edit.QWidget, p.remove.QWidget)
	p.timer = qt.NewQTimer2(page.widget.QObject)
	p.timer.OnTimeout(func() {
		select {
		case msg := <-p.result:
			p.stop()
			p.status.SetText(msg)
		default:
		}
	})
	p.tree.OnItemExpanded(func(item *qt.QTreeWidgetItem) {
		p.setNotice("")
		if item.ChildCount() != 0 {
			return
		}
		children, err := p.model.Children(priorityPath(item))
		if err != nil {
			p.setNotice(err.Error())
			return
		}
		for _, n := range children {
			p.add(item, n)
		}
		if len(children) == 0 {
			item.SetChildIndicatorPolicy(qt.QTreeWidgetItem__DontShowIndicator)
			p.setNotice(i18n.T("This folder is empty."))
		}
	})
	p.tree.OnItemClicked(func(item *qt.QTreeWidgetItem, _ int) { p.pickPath(item) })
	p.tree.OnItemDoubleClicked(func(item *qt.QTreeWidgetItem, _ int) { p.addPath(item) })
	for _, key := range []string{"Return", "Enter"} {
		enter := qt.NewQShortcut2(qt.NewQKeySequence2(key), p.tree.QObject)
		enter.SetContext(qt.WidgetShortcut)
		enter.OnActivated(func() {
			if item := p.tree.CurrentItem(); item != nil && item.UnsafePointer() != nil {
				p.addPath(item)
			}
		})
	}
	selectRule := func(item *qt.QTreeWidgetItem) {
		if item != nil && item.UnsafePointer() != nil && p.selected != item.Text(0) {
			p.pickRule(item.Text(0))
		}
	}
	p.rules.OnItemClicked(func(item *qt.QTreeWidgetItem, _ int) { selectRule(item) })
	p.rules.OnCurrentItemChanged(func(item, _ *qt.QTreeWidgetItem) { selectRule(item) })
	p.rules.OnItemDoubleClicked(func(item *qt.QTreeWidgetItem, _ int) {
		selectRule(item)
		p.beginEdit()
	})
	// Layout and focus changes can also change Qt's current index. Only
	// actual keyboard navigation or a click should replace a rule selection.
	p.tree.OnKeyPressEvent(func(super func(*qt.QKeyEvent), event *qt.QKeyEvent) {
		old := p.tree.CurrentItem().UnsafePointer()
		super(event)
		item := p.tree.CurrentItem()
		if item != nil && item.UnsafePointer() != nil &&
			(item.UnsafePointer() != old || event.Key() == int(qt.Key_Space)) {
			p.pickPath(item)
		}
	})
	p.save.OnClicked(p.apply)
	return p
}

func (p *priorityEditor) setNotice(msg string) {
	p.notice.SetText(msg)
	p.notice.SetVisible(msg != "")
}

func priorityPath(item *qt.QTreeWidgetItem) string {
	return string(item.Data(0, int(qt.UserRole)).ToByteArray())
}

func (p *priorityEditor) add(parent *qt.QTreeWidgetItem, n app.FilePriorityNode) *qt.QTreeWidgetItem {
	label := filepath.Base(n.Path)
	cols := []string{label, strconv.Itoa(n.Priority)}
	var item *qt.QTreeWidgetItem
	if parent == nil {
		item = qt.NewQTreeWidgetItem4(p.tree, cols)
	} else {
		item = qt.NewQTreeWidgetItem7(parent, cols)
	}
	item.SetTextAlignment(1, int(qt.AlignRight|qt.AlignVCenter))
	setArchivePath(item, n.Path)
	p.items[n.Path] = item
	item.SetToolTip(0, n.Path)
	if r, ok := p.model.Match(n.Path); ok && p.selected != "" && r.Source == p.selected {
		item.SetSelected(true)
	}
	if n.IsDir {
		item.SetChildIndicatorPolicy(qt.QTreeWidgetItem__ShowIndicator)
	}
	return item
}

func (p *priorityEditor) open(path string) error {
	model, err := app.OpenFilesEditor(path)
	if err != nil {
		return err
	}
	p.model = model
	p.loadRules()
	p.reset()
	p.setNotice("")
	p.tree.Clear()
	p.items = make(map[string]*qt.QTreeWidgetItem)
	roots, err := p.model.Children("")
	if err != nil {
		p.setNotice(err.Error())
		return nil
	}
	for _, n := range roots {
		p.add(nil, n).SetExpanded(true)
	}
	return nil
}

func (p *priorityEditor) beginEdit() {
	if !p.edit.IsEnabled() {
		return
	}
	if p.editing == "" {
		p.editing = p.pattern.Text()
	}
	p.pattern.SetReadOnly(false)
	p.form.Show()
	p.pattern.SetFocus()
	p.pattern.SelectAll()
}

func (p *priorityEditor) apply() {
	p.stop()
	value, err := strconv.Atoi(p.input.Text())
	if err != nil || value < 0 {
		p.status.SetText(i18n.T("Enter a non-negative integer."))
		return
	}
	name := p.pattern.Text()
	if p.editing != "" {
		err = p.model.EditRule(p.editing, name, value)
	} else {
		err = p.model.SetRule(name, value)
	}
	if err != nil {
		p.saveError(err)
		return
	}
	p.ruleSaved(name)
}

func (p *priorityEditor) saveError(err error) {
	p.stop()
	p.status.SetText(i18n.T("Could not save the rule"))
	p.detail.SetText(err.Error())
}

func (p *priorityEditor) deleteRule(name string) {
	row := 0
	if item := p.entries[name]; item != nil {
		row = p.rules.IndexOfTopLevelItem(item)
	}
	p.stop()
	if err := p.model.DeleteRule(name); err != nil {
		p.status.SetText(i18n.T("Could not delete the rule"))
		p.detail.SetText(err.Error())
		return
	}
	p.rules.SetFocus()
	p.refreshRules()
	if n := p.rules.TopLevelItemCount(); n > 0 {
		// The next rule moves into the deleted row; if it was the last
		// row, select the previous one instead.
		p.pickRule(p.rules.TopLevelItem(max(0, min(row, n-1))).Text(0))
		return
	}
	p.reset()
	p.status.SetText(i18n.T("Rule deleted"))
}

func (p *priorityEditor) refreshRules() {
	for path, item := range p.items {
		item.SetText(1, strconv.Itoa(p.model.Priority(path)))
	}
	p.loadRules()
}

func (p *priorityEditor) ruleSaved(name string) {
	p.refreshRules()
	p.pickRule(name)
}

func (p *priorityEditor) stop() {
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	p.timer.Stop()
	p.result = nil
}

func (p *priorityEditor) reset() {
	p.stop()
	p.selected = ""
	p.editing = ""
	p.rules.SelectionModel().Clear()
	p.tree.ClearSelection()
	p.pattern.SetReadOnly(false)
	p.pattern.Clear()
	p.input.SetText("0")
	p.status.SetText(i18n.T("Select a path or rule."))
	p.detail.Clear()
	p.edit.SetEnabled(false)
	p.remove.SetEnabled(false)
	p.form.Hide()
}

func (p *priorityEditor) loadRules() {
	blocked := p.rules.BlockSignals(true)
	defer p.rules.BlockSignals(blocked)
	p.rules.Clear()
	p.entries = make(map[string]*qt.QTreeWidgetItem)
	for _, r := range p.model.Rules() {
		item := qt.NewQTreeWidgetItem4(p.rules, []string{r.Source, strconv.Itoa(r.Priority)})
		item.SetTextAlignment(1, int(qt.AlignRight|qt.AlignVCenter))
		item.SetToolTip(0, r.Source)
		p.entries[r.Source] = item
	}
}

func (p *priorityEditor) showRule(name string) {
	item := p.entries[name]
	blocked := p.rules.BlockSignals(true)
	defer p.rules.BlockSignals(blocked)
	p.rules.SetCurrentItem(item)
	item.SetSelected(true)
	p.rules.ScrollToItem(item)
	p.edit.SetEnabled(true)
	p.remove.SetEnabled(true)
	p.pattern.SetText(name)
	p.pattern.SetReadOnly(true)
	p.input.SetText(item.Text(1))
}

func (p *priorityEditor) pickPath(item *qt.QTreeWidgetItem) {
	p.reset()
	p.tree.SetCurrentItem3(item, 0, qt.QItemSelectionModel__NoUpdate)
	item.SetSelected(true)
	if r, ok := p.model.Match(priorityPath(item)); ok {
		p.showRule(r.Source)
		p.status.SetText(fmt.Sprintf(i18n.T("Priority %d"), r.Priority))
		p.describeRule(r)
	} else {
		p.status.SetText(i18n.T("No matching rule"))
		p.detail.SetText(i18n.T("Default priority: 0"))
	}
}

func (p *priorityEditor) addPath(item *qt.QTreeWidgetItem) {
	path := priorityPath(item)
	pattern := config.LiteralPattern(path)
	for _, r := range p.model.Rules() {
		if r.Pattern == pattern {
			p.pickRule(r.Source)
			return
		}
	}
	if err := p.model.SetRule(pattern, p.model.Priority(path)); err != nil {
		p.saveError(err)
		return
	}
	p.ruleSaved(pattern)
}

func (p *priorityEditor) describeRule(rule config.Rule) {
	detail := rule.Source
	if rule.Priority == 0 {
		detail += " · " + i18n.T("Excluded")
	}
	p.detail.SetText(detail)
}

func (p *priorityEditor) pickRule(name string) {
	p.reset()
	if p.entries[name] == nil {
		return
	}
	p.showRule(name)
	p.selected = name
	p.tree.SelectionModel().ClearCurrentIndex()
	for path, item := range p.items {
		if r, ok := p.model.Match(path); ok && r.Source == name {
			item.SetSelected(true)
		}
	}
	for _, rule := range p.model.Rules() {
		if rule.Source == name {
			p.describeRule(rule)
			p.count(rule)
			break
		}
	}
}

func (p *priorityEditor) count(rule config.Rule) {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	// SetRule replaces the config pointer. Count against the snapshot selected
	// here; neither the worker nor a late result can touch a Qt widget.
	snapshot := *p.model
	out := make(chan string, 1)
	p.result = out
	p.status.SetText(i18n.T("Counting matching files…"))
	p.timer.Start(100)
	go func() {
		n, b, skipped, err := snapshot.RuleStats(ctx, rule)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			out <- err.Error()
			return
		}
		msg := fmt.Sprintf(i18n.T("%d files · %d bytes"), n, b)
		if n == 1 {
			msg = fmt.Sprintf(i18n.T("1 file · %d bytes"), b)
		}
		if skipped > 0 {
			msg += fmt.Sprintf(i18n.T(" · unreadable paths: %d"), skipped)
		}
		out <- msg
	}()
}
