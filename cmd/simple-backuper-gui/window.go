//go:build gui && cgo

package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

// All fields of window belong to the Qt thread. One job at a time also
// means a statistics calculation never competes with a backup for the local DB.
type window struct {
	widget     *qt.QWidget
	configPath string
	home       *qt.QWidget
	previous   *qt.QPushButton
	run        *qt.QPushButton
	pause      *qt.QPushButton
	gate       *app.PauseController
	stop       *qt.QPushButton
	status     *qt.QLabel
	*commandScreen
	screens  map[string]*commandScreen
	stack    *qt.QStackedWidget
	form     *commands
	browser  *archiveBrowser
	editor   *priorityEditor
	launcher launcher
	history  *charts
	timer    *qt.QTimer

	job      *job
	dialog   *qt.QInputDialog
	stopping bool
	closing  bool
}

func newWindow(configPath string) *window {
	w := &window{widget: qt.NewQWidget2(), configPath: configPath,
		pause: qt.NewQPushButton3(i18n.T("Pause")),
		run:   qt.NewQPushButton3(i18n.T("Run command")), stop: qt.NewQPushButton3(i18n.T("Stop")),
		screens: make(map[string]*commandScreen), stack: qt.NewQStackedWidget2(), form: newCommands(), history: newCharts(),
		status: plainLabel(i18n.T("Ready."))}
	w.widget.SetWindowTitle("Simple Backuper")
	w.widget.Resize(1180, 760)
	root := w.makeShell()
	w.home = w.buildLauncher()
	w.stack.AddWidget(w.home)
	root.AddWidget2(w.stack.QWidget, 1)
	for i := 0; i < w.form.tabs.Count(); i++ {
		name := w.form.tabs.TabText(i)
		if name == overviewPage || name == storagePage {
			continue
		}
		page := newCommandScreen(name)
		w.screens[name] = page
		w.stack.AddWidget(page.widget)
		if name == "configure" {
			w.editor = newPriorityEditor(page)
		}
		if name == filesView {
			w.browser = newArchiveBrowser(func(path, backup string) {
				w.start(request{name: filesView, directory: &directoryRequest{path: path, backup: backup}})
			})
			w.browser.onRestore(func(path, backup string) {
				if w.job != nil || w.closing {
					return
				}
				w.form.restorePath.SetText(path)
				w.form.restoreBackup.SetText(backup)
				w.form.restoreTo.Clear()
				w.form.restoreWrite.SetChecked(false)
				w.form.selectCommand("restore")
				w.showHome()
				w.form.restoreTo.SetFocus()
			})
			page.layout.AddWidget2(w.browser.widget, 1)
		}
		if name == "stats" {
			page.layout.AddWidget2(w.history.widget, 1)
		}
		if name == "backup" {
			page.openArchive = func() {
				if w.job != nil || w.closing || page.resultBackup <= 0 {
					return
				}
				w.browser.openBackup(fmt.Sprint(page.resultBackup))
			}
		}
		switch name {
		case "backup", "restore", "check", "rekey":
			page.live = newActivity()
			page.layout.AddWidget2(page.live.widget, 1)
			page.live.widget.Hide()
		}

	}
	w.form.tabs.OnCurrentChanged(func(i int) {
		name := w.form.tabs.TabText(i)
		if w.stack.CurrentWidget().UnsafePointer() == w.home.UnsafePointer() {
			w.commandScreen = w.screens[name]
			w.updateLauncher(name)
		}
	})
	w.form.restoreWrite.OnToggled(func(write bool) {
		if w.form.currentCommand() == "restore" {
			w.run.SetText(restoreAction(write))
		}
	})

	footer := qt.NewQHBoxLayout2()
	footer.SetContentsMargins(10, 4, 10, 4)
	footer.AddWidget2(w.status.QWidget, 1)
	footer.AddWidget(w.pause.QWidget)
	footer.AddWidget(w.stop.QWidget)
	root.AddLayout(footer.QLayout)
	w.previous.OnClicked(func() { w.openPrevious(w.form.currentCommand()) })
	w.showHome()
	w.busy(false)
	w.run.OnClicked(func() {
		name := w.form.currentCommand()
		if name == "configure" {
			if err := w.editor.open(w.configPath); err != nil {
				w.status.SetText(err.Error())
				return
			}
			w.status.SetText(i18n.T("Local configuration") + " · " + shortConfigPath(w.configPath))
			w.status.SetToolTip(w.configPath)
			w.showCommand("configure")
			return
		}
		if name == filesView {
			w.browser.open()
			return
		}
		if (name == "init" || name == "connect") && w.launcher.missing {
			if err := writeStarterConfig(w.configPath, w.launcher.storageAddress.Text()); err != nil {
				w.status.SetText(err.Error())
				return
			}
			w.loadLauncherConfig()
			w.updateLauncher(name)
		}
		r, err := w.form.selected()
		if err != nil {
			w.status.SetText(err.Error())
			return
		}
		w.start(r)
	})
	w.pause.OnClicked(func() {
		if w.job == nil || w.gate == nil || w.stopping {
			return
		}
		if w.gate.Toggle() {
			w.pause.SetText(i18n.T("Resume"))
			w.status.SetText(i18n.T("Pause requested — waiting at safe points."))
			w.live.setControlPhase(activityPauseRequested)
		} else {
			w.pause.SetText(i18n.T("Pause"))
			w.status.SetText(fmt.Sprintf(i18n.T("Running %s…"), w.job.name))
			w.live.setControlPhase(activityRunning)
		}
	})
	w.stop.OnClicked(w.stopJob)
	w.timer = qt.NewQTimer2(w.widget.QObject)
	w.timer.OnTimeout(w.tick)
	w.widget.OnCloseEvent(func(super func(*qt.QCloseEvent), e *qt.QCloseEvent) {
		w.closing = true
		w.editor.stop()
		if w.job != nil {
			e.Ignore()
			w.stopJob()
			return
		}
		super(e)
	})
	return w
}

// Paths, storage messages and filenames are plain text, never rich text.
func plainLabel(text string) *qt.QLabel {
	l := headingLabel(text)
	l.SetTextInteractionFlags(qt.TextSelectableByMouse)
	return l
}

// Headings are static text, not copyable values.
func headingLabel(text string) *qt.QLabel {
	l := qt.NewQLabel2()
	l.SetTextFormat(qt.PlainText)
	l.SetWordWrap(true)
	l.SetTextInteractionFlags(qt.NoTextInteraction)
	l.SetText(text)
	return l
}

func textPane(name string) *qt.QPlainTextEdit {
	e := qt.NewQPlainTextEdit2()
	e.SetAccessibleName(name)
	e.SetReadOnly(true)
	e.SetUndoRedoEnabled(false)
	e.SetLineWrapMode(qt.QPlainTextEdit__NoWrap)
	e.SetFont(qt.QFontDatabase_SystemFont(qt.QFontDatabase__FixedFont))
	return e
}

func (w *window) showHome() {
	w.editor.stop()
	if w.job != nil {
		return
	}
	// Read only the local config: do not contact storage from the launcher.
	w.loadLauncherConfig()
	name := w.form.currentCommand()
	if w.launcher.configured && (name == "init" || name == "connect") {
		name = storagePage
		w.form.selectCommand(name)
	}
	w.form.tabs.SetTabVisible(w.form.tabs.IndexOf(w.form.initPage), !w.launcher.configured)
	w.stack.SetCurrentWidget(w.home)
	w.commandScreen = w.screens[w.form.currentCommand()]
	w.updateLauncher(w.form.currentCommand())

	w.pause.Hide()
	w.stop.Hide()
	w.status.SetToolTip("")
	w.status.SetText(i18n.T("Ready."))
}
func (w *window) showCommand(name string) {
	w.commandScreen = w.screens[name]
	w.launcher.selectNav(name)
	w.stack.SetCurrentWidget(w.commandScreen.widget)
}

// A cache hit switches pages immediately, without starting a storage job.
func (w *window) openStatistics() {
	snapshot, err := app.ReadPreparedStatistics(w.configPath)
	if snapshot == nil && err == nil {
		w.start(request{name: "stats"})
		return
	}
	w.showCommand("stats")
	w.resetResult()
	if err != nil {
		w.history.widget.Hide()
		msg := i18n.T("Cannot load statistics.") + " " + firstLine(err.Error())
		w.finishResult(&job{name: "stats", err: err}, msg)
		w.status.SetText(msg)
		return
	}
	w.history.showSnapshot(snapshot)
	w.history.widget.Show()
	w.status.SetText(i18n.T("Statistics ready."))
}

func (w *window) openPrevious(name string) {
	if w.job != nil || w.closing {
		return
	}
	w.showCommand(name)
	if w.resultTitle != "" {
		w.showPrevious()
	}
}
func (w *window) busy(on bool) {
	w.stop.SetVisible(on)
	w.pause.SetVisible(false)
	w.browser.busy(on)
	w.form.widget.SetEnabled(!on)
	w.launcher.navBusy = on
	w.updateNavigationVisibility()
	w.run.SetEnabled(!on)
	if !on {
		w.gate = nil
		w.pause.SetEnabled(false)
		w.pause.SetText(i18n.T("Pause"))
	}
	w.stop.SetEnabled(on)
}

func (w *window) start(r request) {
	if w.job != nil || w.closing {
		return
	}
	if r.confirm != "" {
		box := qt.NewQMessageBox(w.widget)
		box.SetWindowTitle(fmt.Sprintf(i18n.T("Confirm %s"), r.name))
		box.SetIcon(qt.QMessageBox__Warning)
		box.SetTextFormat(qt.PlainText)
		box.SetText(r.confirm)
		box.SetStandardButtons(qt.QMessageBox__Yes | qt.QMessageBox__No)
		box.Button(qt.QMessageBox__Yes).SetText(i18n.T("Yes"))
		box.Button(qt.QMessageBox__No).SetText(i18n.T("No"))
		box.SetDefaultButtonWithButton(qt.QMessageBox__No)
		ok := box.Exec() == int(qt.QMessageBox__Yes)
		box.DeleteLater()
		if !ok || w.closing {
			return
		}
	}
	w.stopping = false
	name := r.name
	w.form.selectCommand(name)
	w.showCommand(name)
	w.resetResult()
	if name == "stats" {
		w.history.setLoading()
		w.history.widget.Show()
	}
	if w.live != nil {
		w.live.reset(r.name)
		w.live.widget.Show()
	}
	w.busy(true)
	if r.directory != nil {
		w.status.SetText(i18n.T("Loading folder…"))
	} else if name == "stats" {
		w.status.SetText(i18n.T("Loading statistics…"))
	} else {
		w.status.SetText(fmt.Sprintf(i18n.T("Running %s…"), r.name))
	}
	ctx := context.Background()
	switch r.name {
	case "backup", "restore", "check":
		ctx, w.gate = app.WithPause(ctx)
		w.pause.Show()
		w.pause.SetEnabled(true)
	}
	w.job = startJob(ctx, w.configPath, r)
	w.timer.Start(200)
}

func (w *window) stopJob() {
	if w.job == nil || w.stopping {
		return
	}
	w.stopping = true
	w.pause.SetEnabled(false)
	w.stop.SetEnabled(false)
	w.status.SetText(fmt.Sprintf(i18n.T("Stopping %s — waiting for the command to finish…"), w.job.name))
	if w.live != nil {
		w.live.setControlPhase(activityStopping)
	}
	w.job.cancel()
	if w.dialog != nil {
		w.dialog.Reject()
	}
}

func (w *window) tick() {
	j := w.job
	if j == nil {
		return
	}
	done := false
	select {
	case <-j.done:
		done = true
	default:
	}
	if w.live != nil {
		w.live.sample(j)
	}
	if done {
		msg := fmt.Sprintf(i18n.T("%s finished"), j.name)
		if j.err != nil {
			if j.name == "stats" {
				msg = i18n.T("Cannot load statistics.")
				if w.stopping {
					msg = i18n.T("Statistics loading stopped.")
				}
				msg += " " + firstLine(j.err.Error())
			} else {
				msg = fmt.Sprintf(i18n.T("%s failed"), j.name)
				if w.stopping {
					msg = fmt.Sprintf(i18n.T("%s stopped"), j.name)
				}
				msg += ": " + firstLine(j.err.Error())
			}
		} else if j.listing != nil {
			w.browser.display(j.listing)
			msg = i18n.T("Folder loaded.")
		} else if j.statistics != nil {
			w.history.showSnapshot(j.statistics)
			msg = i18n.T("Statistics ready.")
		}
		w.status.SetText(msg)
		if j.err == nil && (j.listing != nil || j.statistics != nil) {
			// The archive and history are already the result views.
			w.summary.Hide()
		} else {
			if j.name == "stats" {
				w.history.widget.Hide()
			}
			w.finishResult(j, msg)
		}
		if j.name == "backup" && j.err == nil {
			if snap, ok := j.progress.Snapshot(); ok && snap.Backup != nil {
				w.launcher.lastBackup = fmt.Sprintf("#%d  ·  %s", snap.Backup.Number, snap.Backup.Name)
			}
		}
		w.commandScreen.hasResult = true
		if w.live != nil {
			w.live.finish(j.err == nil)
		}
		w.timer.Stop()
		w.job = nil
		w.busy(false)
		if w.closing {
			w.widget.Close()
		}
		return
	}
	select {
	case p := <-j.ask:
		if !w.stopping {
			w.prompt(j, p)
		}
	default:
	}
}

// Keep a long server error out of the footer. The result retains the full diagnostic.
func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	runes := []rune(line)
	if len(runes) > 160 {
		return string(runes[:160]) + "…"
	}
	return line
}

func (w *window) prompt(j *job, p passwordRequest) {
	d := qt.NewQInputDialog(w.widget)
	w.dialog = d
	d.SetWindowTitle(j.name)
	d.SetLabelText(i18n.T(p.label))
	d.SetOkButtonText(i18n.T("OK"))
	d.SetCancelButtonText(i18n.T("Cancel"))
	d.SetTextEchoMode(qt.QLineEdit__Password)
	d.OnFinished(func(result int) {
		w.dialog = nil
		if result == int(qt.QDialog__Accepted) {
			secret := []byte(d.TextValue())
			select {
			case p.reply <- secret:
			case <-j.ctx.Done():
				clear(secret)
			}
		} else {
			w.stopJob()
		}
		d.SetTextValue("")
		d.DeleteLater()
	})
	d.Open()
}
