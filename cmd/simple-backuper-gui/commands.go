//go:build gui && cgo

package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/mappu/miqt/qt6"
)

type commands struct {
	widget       *qt6.QWidget
	tabs         *qt6.QTabWidget
	descriptions map[string]string

	backupName *qt6.QLineEdit

	restorePath, restoreTo, restoreBackup *qt6.QLineEdit
	restoreWrite, restoreVerbose          *qt6.QCheckBox

	checkMode                *qt6.QComboBox
	checkDisk                *qt6.QCheckBox
	checkSample, checkBackup *qt6.QLineEdit

	initPage *qt6.QWidget
}

func newCommands() *commands {
	c := &commands{widget: qt6.NewQWidget2(), descriptions: make(map[string]string)}
	column := qt6.NewQVBoxLayout(c.widget)
	column.SetContentsMargins(0, 0, 0, 0)
	c.tabs = qt6.NewQTabWidget(c.widget)
	c.tabs.SetAccessibleName(i18n.T("Commands"))
	column.AddWidget(c.tabs.QWidget)
	c.tabs.TabBar().Hide()
	page := func(name, summary string) commandForm {
		body := qt6.NewQWidget(c.widget)
		body.SetAccessibleName(fmt.Sprintf(i18n.T("%s options"), name))
		f := commandForm{qt6.NewQFormLayout(body)}
		f.SetContentsMargins(0, 0, 0, 0)
		f.SetRowWrapPolicy(qt6.QFormLayout__WrapLongRows)
		f.SetVerticalSpacing(12)
		f.SetFieldGrowthPolicy(qt6.QFormLayout__AllNonFixedFieldsGrow)
		f.SetFormAlignment(qt6.AlignTop)
		c.descriptions[name] = summary
		c.tabs.AddTab(body, name)
		return f
	}

	initForm := page("init", i18n.T("Initialize empty storage and save its keys in the selected configuration. Keep the new password safe: it cannot be recovered."))
	c.initPage = initForm.ParentWidget()
	page("connect", i18n.T("Join existing storage using its password. This saves the keys in the selected configuration."))

	f := page("backup", i18n.T("Back up the configured paths, continuing an interrupted backup if necessary. The storage’s space limit and retention rules apply."))
	c.backupName = f.text(i18n.T("&Name:"), i18n.T("Start time by default"), i18n.T("Optional name for the backup (--name)."))

	f = page("restore", i18n.T("Preview a restore using the storage password. Nothing is written to the destination unless you select Write changes to disk. Writing can replace existing files and their attributes."))
	c.restorePath = f.text(i18n.T("&Path in backup:"), i18n.T("Absolute path"), i18n.T("The absolute path of a file or directory in the backup (--path)."))
	c.restoreBackup = f.text(i18n.T("&Backup name or number:"), i18n.T("Newest by default"), i18n.T("Optional backup to read from (--backup)."))
	c.restoreTo = f.text(i18n.T("&Destination on disk:"), i18n.T("Local destination path"), i18n.T("Where the backed-up path should appear on this computer (--to). Required even for a preview."))
	c.restoreVerbose = f.flag(i18n.T("&Report unchanged entries"), i18n.T("Also report paths that do not need to be restored (--verbose)."))
	c.restoreWrite = f.flag(i18n.T("&Write changes to disk"), i18n.T("Apply the restore instead of previewing it (--write). This can overwrite files on disk."))

	page("configure", i18n.T("Browse local files and edit their backup priorities."))
	page(filesView, i18n.T("Browse folders and files saved in your backups."))

	c.buildCheck(page("check", i18n.T("Compare storage with its database without repairing anything. Optionally read parts or compare the configured files on disk.")))

	page("rekey", i18n.T("Use the current password to set a new storage password and reseal the keys. Keep the new password safe. Other hosts must connect again."))

	page("stats", "")
	page("version", "simple-backuper "+versionString())
	c.tabs.AddTab(qt6.NewQWidget2(), overviewPage)
	c.tabs.AddTab(qt6.NewQWidget2(), storagePage)
	c.selectCommand(overviewPage)
	return c
}

func (c *commands) currentCommand() string { return c.tabs.TabText(c.tabs.CurrentIndex()) }

func (c *commands) selectCommand(name string) {
	for i := 0; i < c.tabs.Count(); i++ {
		if c.tabs.TabText(i) == name {
			c.tabs.SetCurrentIndex(i)
			return
		}
	}
}

func (c *commands) buildCheck(f commandForm) {
	c.checkMode = qt6.NewQComboBox2()
	c.checkMode.AddItems([]string{i18n.T("Inventory only"), i18n.T("Read and verify parts"), i18n.T("Verify and decrypt parts")})
	f.field(i18n.T("&Verification:"), c.checkMode.QWidget, i18n.T("Inventory compares stored objects with the database. Read parts to verify frames (--deep), or also decrypt using the password (--decrypt)."))
	c.checkSample = f.text(i18n.T("&Sample (%):"), i18n.T("All parts by default"), i18n.T("Optional share of parts to read: greater than 0 and at most 100. Later checks rotate through the parts (--sample)."))
	c.checkDisk = f.flag(i18n.T("Compare files on &disk"), i18n.T("Also compare local files with a finished backup. Needs keys in the configuration or decryption with the password (--disk)."))
	c.checkBackup = f.text(i18n.T("&Backup name or number:"), i18n.T("Newest finished by default"), i18n.T("Optional finished backup for the disk comparison (--backup)."))

	setSample := func(mode int) { f.enableField(c.checkSample.QWidget, mode != checkInventory) }
	setBackup := func(disk bool) { f.enableField(c.checkBackup.QWidget, disk) }
	c.checkMode.OnCurrentIndexChanged(setSample)
	c.checkDisk.OnToggled(setBackup)
	setSample(c.checkMode.CurrentIndex())
	setBackup(c.checkDisk.IsChecked())
}

type commandForm struct{ *qt6.QFormLayout }

func describeField(w *qt6.QWidget, label, help string) {
	w.SetAccessibleName(strings.TrimSuffix(strings.ReplaceAll(label, "&", ""), ":"))
	w.SetAccessibleDescription(help)
	w.SetToolTip(help)
}

func (f commandForm) field(label string, w *qt6.QWidget, help string) {
	describeField(w, label, help)
	f.AddRow3(label, w) // Qt makes the field the label’s mnemonic buddy
}

func (f commandForm) text(label, placeholder, help string) *qt6.QLineEdit {
	w := qt6.NewQLineEdit2()
	w.SetPlaceholderText(placeholder)
	f.field(label, w.QWidget, help)
	return w
}

func (f commandForm) flag(label, help string) *qt6.QCheckBox {
	w := qt6.NewQCheckBox3(label)
	describeField(w.QWidget, label, help)
	f.AddRowWithWidget(w.QWidget)
	return w
}

func (f commandForm) enableField(w *qt6.QWidget, enabled bool) {
	f.LabelForField(w).SetEnabled(enabled)
	w.SetEnabled(enabled)
}

// selected reads only the active page, on the GUI thread. Requests contain
// regular Go values and app functions, never closures over Qt controls.
func (c *commands) selected() (request, error) {
	switch c.currentCommand() {
	case "init":
		return request{name: "init", run: app.Init}, nil
	case "connect":
		return request{name: "connect", run: app.Connect}, nil
	case "backup":
		return withOptions("backup", app.Backup, app.BackupOptions{Name: c.backupName.Text()}), nil
	case "restore":
		return restoreRequest(app.RestoreOptions{
			Path: c.restorePath.Text(), To: c.restoreTo.Text(), Backup: c.restoreBackup.Text(),
			Verbose: c.restoreVerbose.IsChecked(), Write: c.restoreWrite.IsChecked(),
		})
	case "check":
		opts, err := checkOptions(c.checkMode.CurrentIndex(), c.checkSample.Text(), c.checkDisk.IsChecked(), c.checkBackup.Text())
		if err != nil {
			return request{}, err
		}
		return withOptions("check", app.Check, opts), nil
	case "rekey":
		return rekeyRequest(), nil
	default:
		return request{}, errors.New(i18n.T("choose a command"))
	}
}
