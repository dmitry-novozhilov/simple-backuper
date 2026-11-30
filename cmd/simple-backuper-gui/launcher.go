//go:build gui && cgo

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

const overviewPage = "overview"
const storagePage = "storage"

type taskLink struct {
	name, title string
}

var tasks = []taskLink{
	{overviewPage, "Overview"},
	{"configure", "Rules"},
	{filesView, "Archive files"},
	{"restore", "Restore files"},
	{"check", "Verify backup storage"},
	{"stats", "Statistics"},
	{storagePage, "Storage settings"},
	{"version", "About Simple Backuper"},
}

type launcher struct {
	side, workspace                  *qt.QWidget
	compact                          *qt.QComboBox
	links                            []*qt.QPushButton
	title, context, subtitle         *qt.QLabel
	state, dest                      *qt.QLabel
	last, explanation                *qt.QLabel
	rules                            int
	prepare, composition, report     *qt.QPushButton
	connect, create, rekey           *qt.QPushButton
	storageAddress                   *qt.QLineEdit
	addressRow                       *qt.QWidget
	configValid, configured, missing bool
	lastBackup                       string
	navBusy                          bool
}

func objectName(w *qt.QWidget, name string) {
	value := qt.NewQVariant14(name)
	w.SetProperty("objectName", value)
	value.Delete()
}

func shortConfigPath(path string) string {
	home, _ := os.UserHomeDir()
	if !filepath.IsAbs(path) || !filepath.IsAbs(home) {
		return path
	}
	rel, err := filepath.Rel(home, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return path
	}
	return "~/" + rel
}

const workspaceAccent = "#006c61"

func (w *window) makeShell() *qt.QVBoxLayout {
	l := &w.launcher
	root := qt.NewQVBoxLayout(w.widget)
	root.SetContentsMargins(0, 0, 0, 0)
	root.SetSpacing(0)
	l.compact = qt.NewQComboBox2()
	l.compact.SetAccessibleName(i18n.T("Tasks"))
	l.compact.SetStyleSheet("QComboBox { padding: 5px 8px; }")
	root.AddWidget(l.compact.QWidget)
	body := qt.NewQHBoxLayout2()
	body.SetSpacing(0)
	root.AddLayout2(body.QLayout, 1)
	l.side, l.workspace = qt.NewQWidget2(), qt.NewQWidget2()
	l.workspace.SetAutoFillBackground(true)
	if pal := l.workspace.Palette(); pal.Base().Color().Lightness() > 160 {
		workspacePalette := qt.NewQPalette7(pal)
		for _, color := range []struct {
			role qt.QPalette__ColorRole
			hex  string
		}{
			{qt.QPalette__Window, "#f5f8f6"},
			{qt.QPalette__WindowText, "#20343a"},
			{qt.QPalette__AlternateBase, "#eaf2ee"},
			{qt.QPalette__Highlight, workspaceAccent},
			{qt.QPalette__HighlightedText, "#ffffff"},
			{qt.QPalette__Mid, "#bdceca"},
		} {
			c := qt.NewQColor6(color.hex)
			workspacePalette.SetColor2(color.role, c)
			c.Delete()
		}
		l.workspace.SetPalette(workspacePalette)
		workspacePalette.Delete()
	}
	body.AddWidget(l.side)
	body.AddWidget2(l.workspace, 1)
	nav := qt.NewQVBoxLayout(l.side)
	nav.SetContentsMargins(9, 18, 9, 14)
	nav.SetSpacing(5)
	brand := headingLabel("Backuper")
	objectName(brand.QWidget, "brand")
	nav.AddWidget(brand.QWidget)
	nav.AddSpacing(8)
	for i, task := range tasks {
		l.compact.AddItem(i18n.T(task.title))
		link := qt.NewQPushButton3(i18n.T(task.title))
		link.SetCheckable(true)
		link.SetMinimumWidth(172)
		link.OnClicked(func() { w.navigate(i) })
		if task.name == "version" {
			nav.AddStretch()
		}
		nav.AddWidget(link.QWidget)
		l.links = append(l.links, link)
	}
	l.compact.OnActivated(func(i int) { w.navigate(i) })
	l.compact.Hide()
	l.side.SetStyleSheet(`
	QWidget {background:#1e343b; color:#e7f1ef;}
	QLabel#brand {font-size:17pt; font-weight:600; padding:8px;}
	QPushButton {text-align:left; padding:9px; border:1px solid transparent; border-radius:5px;}
	QPushButton:hover {background:#29464c;}
	QPushButton:checked {background:#35545a; border-left:3px solid #a9e8d6; color:white;}
	QPushButton:focus {border-color:#a9e8d6;}
	QPushButton:disabled {color:#9fb3b4;}`)
	w.widget.OnResizeEvent(func(super func(*qt.QResizeEvent), e *qt.QResizeEvent) {
		super(e)
		w.updateNavigationVisibility()
	})
	workspace := qt.NewQVBoxLayout(l.workspace)
	workspace.SetContentsMargins(0, 0, 0, 0)
	return workspace
}

func (w *window) updateNavigationVisibility() {
	l := &w.launcher
	compact := w.widget.Width() < 940
	l.side.SetVisible(!l.navBusy && !compact)
	l.compact.SetVisible(!l.navBusy && compact)
}

func (w *window) navigate(index int) {
	if w.job != nil || w.closing || index < 0 || index >= len(tasks) {
		return
	}
	name := tasks[index].name
	if name == "restore" {
		w.form.restoreWrite.SetChecked(false)
	}
	w.form.selectCommand(name)
	w.showHome()
	switch name {
	case "stats":
		w.openStatistics()
	case "configure", filesView:
		w.run.Click()
	}
}

func (l *launcher) selectNav(name string) {
	switch name {
	case "backup":
		name = overviewPage
	case "init", "connect", "rekey":
		name = storagePage
	}
	i := slices.IndexFunc(tasks, func(task taskLink) bool { return task.name == name })
	if i < 0 {
		return
	}
	l.compact.SetCurrentIndex(i)
	for j, link := range l.links {
		link.SetChecked(i == j)
	}
}

func taskTitle(name string) string {
	switch name {
	case "backup":
		return i18n.T("New backup")
	case "init":
		return i18n.T("New storage")
	case "connect":
		return i18n.T("Connect to an archive")
	case "rekey":
		return i18n.T("Change storage password")
	}
	for _, task := range tasks {
		if task.name == name {
			return i18n.T(task.title)
		}
	}
	return name
}

func taskAction(name string) string {
	switch name {
	case "backup":
		return i18n.T("Start backup")
	case "init":
		return i18n.T("Create storage")
	case "connect":
		return i18n.T("Connect this host")
	case "rekey":
		return i18n.T("Change password")
	case "restore":
		return i18n.T("Preview restore")
	case "check":
		return i18n.T("Start verification")
	case filesView:
		return i18n.T("Open files")
	case "configure":
		return i18n.T("Open rules")
	}
	return ""
}

func (w *window) buildLauncher() *qt.QWidget {
	l := &w.launcher
	body := qt.NewQWidget2()
	objectName(body, "launcher")
	page := qt.NewQVBoxLayout(body)
	page.SetContentsMargins(24, 20, 24, 26)
	page.SetSpacing(15)
	l.context = plainLabel("")
	objectName(l.context.QWidget, "context")
	l.subtitle = plainLabel("")
	objectName(l.subtitle.QWidget, "context")
	l.title = headingLabel("")
	objectName(l.title.QWidget, "title")
	page.AddWidget(l.context.QWidget)
	page.AddWidget(l.title.QWidget)
	page.AddWidget(l.subtitle.QWidget)
	card := qt.NewQFrame2()
	objectName(card.QWidget, "panel")
	panel := qt.NewQVBoxLayout(card.QWidget)
	panel.SetContentsMargins(17, 16, 17, 16)
	panel.SetSpacing(10)
	l.dest = plainLabel("")
	l.state = plainLabel("")
	l.last = plainLabel("")
	l.explanation = plainLabel("")
	objectName(l.explanation.QWidget, "explanation")
	objectName(l.state.QWidget, "context")
	panel.AddWidget(l.dest.QWidget)
	panel.AddWidget(l.state.QWidget)
	panel.AddWidget(l.last.QWidget)
	panel.AddWidget(l.explanation.QWidget)

	l.addressRow = qt.NewQWidget2()
	address := qt.NewQFormLayout(l.addressRow)
	address.SetContentsMargins(0, 0, 0, 0)
	address.SetRowWrapPolicy(qt.QFormLayout__WrapAllRows)
	l.storageAddress = qt.NewQLineEdit2()
	l.storageAddress.SetPlaceholderText("/mnt/vault  ·  s3://bucket/prefix")
	l.storageAddress.SetAccessibleName(i18n.T("Storage address"))
	address.AddRow3(i18n.T("Storage address"), l.storageAddress.QWidget)
	address.AddRowWithWidget(plainLabel(i18n.T("For S3, use the AWS environment settings or an existing configuration file.")).QWidget)
	panel.AddWidget(l.addressRow)
	panel.AddWidget(w.form.widget)
	panel.AddStretch()

	w.run.SetSizePolicy2(qt.QSizePolicy__Maximum, qt.QSizePolicy__Fixed)
	objectName(w.run.QWidget, "primary")
	w.previous = qt.NewQPushButton3(i18n.T("View last result"))
	l.prepare = qt.NewQPushButton3(i18n.T("Prepare backup"))
	objectName(l.prepare.QWidget, "primary")
	l.composition = qt.NewQPushButton3(i18n.T("Rules"))
	l.report = qt.NewQPushButton3(i18n.T("Open previous backup report"))
	l.connect = qt.NewQPushButton3(i18n.T("Connect existing storage"))
	objectName(l.connect.QWidget, "primary")
	l.create = qt.NewQPushButton3(i18n.T("Create new storage"))
	l.rekey = qt.NewQPushButton3(i18n.T("Change storage password"))

	showTask := func(name string) { w.form.selectCommand(name) }
	l.prepare.OnClicked(func() { showTask("backup"); w.form.backupName.SetFocus() })
	l.composition.OnClicked(func() { showTask("configure"); w.run.Click() })
	l.report.OnClicked(func() { w.openPrevious("backup") })
	l.create.OnClicked(func() { showTask("init") })
	l.connect.OnClicked(func() { showTask("connect") })
	l.rekey.OnClicked(func() { showTask("rekey") })
	// Two action rows keep the overview legible on narrow windows and with long translations.
	for _, pair := range [][]*qt.QPushButton{{w.run, w.previous}, {l.prepare, l.composition}, {l.report}, {l.connect, l.create}, {l.rekey}} {
		row := qt.NewQHBoxLayout2()
		for _, button := range pair {
			row.AddWidget(button.QWidget)
		}
		row.AddStretch()
		panel.AddLayout(row.QLayout)
	}
	page.AddWidget2(card.QWidget, 1)
	css := `QWidget#launcher {background:palette(window);}
	QFrame#panel {background:palette(base); border:1px solid palette(mid); border-radius:8px;}
	QLabel#title {font-size:22pt; font-weight:600;}
	QLabel#context {font-size:10pt;}
	QLabel#explanation {padding-top:12px;}
	QTabWidget::pane {border:0;}
	QPushButton {padding:7px 11px;}`
	if body.Palette().Base().Color().Lightness() > 160 {
		css += `QWidget#launcher {background:#f5f8f6; color:#20343a;}
		QFrame#panel {border-color:#bdceca;}
		QLabel#context {color:#49636d;}
		QLabel#explanation {border-top:1px solid #bdceca;}
		QPushButton {background:palette(base); border:1px solid #bdceca; border-radius:5px;}
		QPushButton:hover {background:#e9f3ee;}
		QPushButton:focus {border-color:#137d6b;}
		QPushButton#primary:enabled {background:#006c61; color:white;}
		QPushButton#primary:hover:enabled {background:#087f70;}
		QPushButton:disabled {color:palette(mid);}`
	}
	body.SetStyleSheet(css)
	scroll := qt.NewQScrollArea2()
	scroll.SetFrameShape(qt.QFrame__NoFrame)
	scroll.SetWidgetResizable(true)
	scroll.SetWidget(body)
	return scroll.QWidget
}

func (w *window) loadLauncherConfig() {
	l := &w.launcher
	cfg, err := config.Load(w.configPath)
	l.missing = errors.Is(err, os.ErrNotExist)
	l.configValid = err == nil
	l.configured = l.configValid && cfg.HasKeys
	l.rules = 0
	storage := ""
	if cfg != nil {
		storage = cfg.Storage
		for _, rule := range cfg.Rules {
			if rule.Priority > 0 {
				l.rules++
			}
		}
	}
	w.browser.setStorage(storage)
	w.history.setStorage(storage)
	l.dest.SetText(i18n.T("Configuration") + "  ·  " + shortConfigPath(w.configPath))
	l.dest.SetToolTip(w.configPath)
	switch {
	case l.missing:
		l.state.SetText(i18n.T("No host configuration."))
	case err != nil:
		l.state.SetText(i18n.T("Cannot read the configuration") + "  ·  " + firstLine(err.Error()))
	case !l.configured:
		l.state.SetText(i18n.T("Storage is not connected to this host.") + "  ·  " + cfg.Storage)
	default:
		details := i18n.T("Destination") + "  ·  " + cfg.Storage
		if cfg.SpaceLimit > 0 {
			details += "  ·  " + i18n.T("Space limit") + "  " + sizeText(cfg.SpaceLimit)
		}
		l.state.SetText(details)
	}
}

func (w *window) updateLauncher(name string) {
	l := &w.launcher
	l.selectNav(name)
	host, _ := os.Hostname()
	l.context.SetText(host + "  /  " + taskTitle(name))
	l.title.SetText(taskTitle(name))
	subtitle := w.form.descriptions[name]
	l.subtitle.SetText(subtitle)
	l.subtitle.SetVisible(subtitle != "")
	overview := name == overviewPage
	storage := name == storagePage || overview && !l.configured
	setup := name == "init" || name == "connect"
	l.addressRow.SetVisible(setup && l.missing)
	l.prepare.SetVisible(overview && l.configured)
	l.composition.SetVisible(overview && l.configValid)
	l.report.SetVisible(overview && w.screens["backup"].hasResult)
	l.connect.SetVisible(storage && !l.configured)
	l.create.SetVisible(storage && !l.configured)
	l.rekey.SetVisible(storage && l.configured)
	l.connect.SetEnabled(l.configValid || l.missing)
	l.create.SetEnabled(l.configValid || l.missing)
	l.last.SetVisible(overview && l.configured)
	last := i18n.T("No completed backup in this session.")
	if l.lastBackup != "" {
		last = i18n.T("Last backup in this session") + "  ·  " + l.lastBackup
	}
	l.last.SetText(last)
	explanation := ""
	switch {
	case storage && !l.configValid && !l.missing:
		explanation = i18n.T("Correct this file or start Simple Backuper with --config to use a different one.")
	case storage && (l.missing || l.configValid && !l.configured):
		explanation = i18n.T("Already have backups? Connect to their storage. Create storage only for a new archive.")
	case overview && l.configured:
		if l.rules == 0 {
			explanation = i18n.T("No paths are included. Open Rules to choose what to back up.")
		} else {
			explanation = fmt.Sprintf(i18n.T("Inclusion rules: %d. Open Rules to see which rule applies to a path."), l.rules)
		}
	}
	l.explanation.SetText(explanation)
	l.explanation.SetVisible(explanation != "")
	w.run.SetVisible(name != "version" && name != "stats" && !overview && name != storagePage)
	w.run.SetText(taskAction(name))
	if name == "restore" {
		w.run.SetText(restoreAction(w.form.restoreWrite.IsChecked()))
	}
	w.previous.SetVisible(name != "stats" && w.commandScreen != nil && w.commandScreen.hasResult)
	w.run.SetEnabled(w.job == nil && (!setup || !l.configured && (l.configValid || l.missing)))
}

// Only the explicit create/connect action can write a missing config. Existing
// files (including a file created by another process) are never overwritten.
func writeStarterConfig(path, address string) error {
	address = strings.TrimSpace(address)
	if !filepath.IsAbs(address) && !(strings.HasPrefix(address, "s3://") && strings.SplitN(strings.TrimPrefix(address, "s3://"), "/", 2)[0] != "") {
		return errors.New(i18n.T("Enter an absolute path or an S3 address with a bucket."))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".backuper-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(struct {
		Storage string `json:"storage"`
	}{address})
	closeErr := f.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	// A hard link publishes the complete config without replacing an existing file.
	return os.Link(f.Name(), path)
}

func restoreAction(write bool) string {
	if write {
		return i18n.T("Write restored files")
	}
	return i18n.T("Preview restore")
}
