//go:build gui && cgo

package main

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

type archiveBrowser struct {
	widget                       *qt.QWidget
	tree                         *qt.QTreeWidget
	files                        *activityTable
	snapshot                     *qt.QComboBox
	context, folder, selection   *qt.QLineEdit
	restore                      *qt.QPushButton
	empty                        *qt.QLabel
	backups                      []db.Backup
	keys                         []string
	storage, path, backup        string
	entries                      []app.DirectoryEntry // one per file row, preserving raw names
	metaWidths                   [6]int
	selectedPath, selectedBackup string
	load, restoreSelection       func(path, backup string)
	updating                     bool
}

func newArchiveBrowser(load func(path, backup string)) *archiveBrowser {
	b := &archiveBrowser{widget: qt.NewQWidget2(), load: load, path: "/",
		tree: qt.NewQTreeWidget2(), snapshot: qt.NewQComboBox2(),
		files:     newActivityTable(i18n.T("Archive files"), i18n.T("Name"), i18n.T("Mode"), i18n.T("Owner"), i18n.T("Group"), i18n.T("Size"), i18n.T("Modified"), i18n.T("Backups")),
		context:   archivePathField(i18n.T("Archive location")),
		folder:    archivePathField(i18n.T("Archive folder")),
		selection: archivePathField(i18n.T("Selected path:")),
		restore:   qt.NewQPushButton3(i18n.T("Restore selected version")),
		empty:     plainLabel(i18n.T("No files in this folder."))}
	b.widget.SetAccessibleName(i18n.T("Archive files"))
	layout := qt.NewQVBoxLayout(b.widget)
	layout.SetContentsMargins(10, 8, 10, 8)
	layout.SetSpacing(12)

	title := operationHeading(i18n.T("Archive files"), 1.85)
	objectName(title.QWidget, "archiveTitle")
	objectName(b.context.QWidget, "archiveContext")
	layout.AddWidget(title.QWidget)
	layout.AddWidget(b.context.QWidget)

	b.snapshot.SetAccessibleName(i18n.T("Archive snapshot"))
	b.snapshot.SetSizeAdjustPolicy(qt.QComboBox__AdjustToMinimumContentsLengthWithIcon)
	b.snapshot.SetMinimumContentsLength(14)
	layout.AddWidget(b.snapshot.QWidget)

	b.tree.SetAccessibleName(i18n.T("Folders"))
	b.tree.SetHeaderHidden(true)
	b.tree.SetUniformRowHeights(true)
	b.tree.SetTextElideMode(qt.ElideMiddle)
	b.tree.SetHorizontalScrollMode(qt.QAbstractItemView__ScrollPerPixel)
	b.files.SetSelectionBehavior(qt.QAbstractItemView__SelectRows)
	b.files.SetSelectionMode(qt.QAbstractItemView__SingleSelection)
	b.files.SetShowGrid(false)
	b.files.SetWordWrap(false)
	b.files.SetTextElideMode(qt.ElideMiddle)
	b.files.SetHorizontalScrollMode(qt.QAbstractItemView__ScrollPerPixel)
	header := b.files.HorizontalHeader()
	header.SetStretchLastSection(false)
	header.SetDefaultAlignment(qt.AlignLeft | qt.AlignVCenter)
	header.SetSectionResizeMode(qt.QHeaderView__Interactive)
	header.SetResizeContentsPrecision(100)

	split := qt.NewQSplitter3(qt.Horizontal)
	split.SetChildrenCollapsible(false)
	split.SetHandleWidth(6)
	folders, foldersBox := archiveCard()
	folders.SetMinimumWidth(150)
	foldersBox.AddWidget(operationHeading(i18n.T("Folders"), 1.18).QWidget)
	foldersBox.AddWidget2(b.tree.QWidget, 1)
	files, filesBox := archiveCard()
	files.SetMinimumWidth(230)
	objectName(b.folder.QWidget, "archivePanelTitle")
	filesBox.AddWidget(b.folder.QWidget)
	filesBox.AddWidget(b.empty.QWidget)
	filesBox.AddWidget2(b.files.QWidget, 1)
	split.AddWidget(folders.QWidget)
	split.AddWidget(files.QWidget)
	split.SetSizes([]int{180, 710})
	split.SetStretchFactor(0, 0)
	split.SetStretchFactor(1, 1)
	layout.AddWidget2(split.QWidget, 1)

	selectionRow := qt.NewQHBoxLayout2()
	selectedLabel := plainLabel(i18n.T("Selected path:"))
	selectedLabel.SetBuddy(b.selection.QWidget)
	b.selection.SetPlaceholderText(i18n.T("No file selected"))
	selectionRow.AddWidget(selectedLabel.QWidget)
	selectionRow.AddWidget2(b.selection.QWidget, 1)
	layout.AddLayout(selectionRow.QLayout)

	actionRow := qt.NewQHBoxLayout2()
	objectName(b.restore.QWidget, "archiveRestore")
	actionRow.AddWidget(b.restore.QWidget)
	actionRow.AddStretch()
	layout.AddLayout(actionRow.QLayout)
	hint := plainLabel(i18n.T("Read-only view · Use Restore to write to disk."))
	objectName(hint.QWidget, "archiveHint")
	layout.AddWidget(hint.QWidget)

	styleArchive(b.widget)
	b.files.OnResizeEvent(func(super func(*qt.QResizeEvent), event *qt.QResizeEvent) {
		super(event)
		b.fitColumns()
	})
	b.tree.OnCurrentItemChanged(func(item, _ *qt.QTreeWidgetItem) {
		if !b.updating && item != nil && item.UnsafePointer() != nil {
			b.openFolder(archivePath(item))
		}
	})
	b.snapshot.OnCurrentIndexChanged(b.chooseSnapshot)
	b.files.OnItemSelectionChanged(func() {
		if !b.updating {
			b.updateSelection()
		}
	})
	b.restore.OnClicked(func() {
		if b.restoreSelection != nil && b.restore.IsEnabled() {
			b.restoreSelection(b.selectedPath, b.selectedBackup)
		}
	})
	qt.QWidget_SetTabOrder(b.snapshot.QWidget, b.tree.QWidget)
	qt.QWidget_SetTabOrder(b.tree.QWidget, b.folder.QWidget)
	qt.QWidget_SetTabOrder(b.folder.QWidget, b.files.QWidget)
	qt.QWidget_SetTabOrder(b.files.QWidget, b.selection.QWidget)
	qt.QWidget_SetTabOrder(b.selection.QWidget, b.restore.QWidget)
	b.updating = true
	b.setSnapshots(nil)
	b.updating = false
	b.updateLocation()
	b.updateSelection()
	b.empty.Hide()
	return b
}

func archiveCard() (*qt.QFrame, *qt.QVBoxLayout) {
	card := qt.NewQFrame2()
	objectName(card.QWidget, "archiveCard")
	box := qt.NewQVBoxLayout(card.QWidget)
	box.SetContentsMargins(10, 8, 10, 8)
	return card, box
}

// Path text stays selectable and does not force the layout wider for long names.
func archivePathField(name string) *qt.QLineEdit {
	field := qt.NewQLineEdit2()
	field.SetAccessibleName(name)
	field.SetReadOnly(true)
	field.SetFrame(false)
	return field
}

func showArchivePath(field *qt.QLineEdit, path string) {
	field.SetText(path)
	field.SetToolTip(path)
	field.SetCursorPosition(0)
}

func styleArchive(widget *qt.QWidget) {
	css := `
 QFrame#archiveCard {background: palette(base); border: 1px solid palette(mid); border-radius: 7px;}
 QLineEdit#archivePanelTitle {font-weight: 600;}
 QLineEdit {background: transparent;}
 QLineEdit:focus {border-bottom: 2px solid palette(highlight);}
 QTreeWidget, QTableWidget {border: none; background: palette(base); show-decoration-selected: 1;}
 QTreeWidget::item {padding: 6px 3px;}
 QTableWidget::item {padding: 0 2px;}
 QHeaderView::section {padding: 5px; border: none; background: palette(alternate-base);}
 QPushButton {padding: 7px 10px;}
 QPushButton#archiveRestore:enabled {background: palette(highlight); color: palette(highlighted-text);}`
	if widget.Palette().Base().Color().Lightness() > 160 {
		css += `
 QFrame#archiveCard {border-color: #bdceca;}
 QLabel#archiveTitle {color: #20343a;}
 QLabel#archiveHint, QLineEdit#archiveContext {color: #49636d;}
 QHeaderView::section {background: #ecf2ef; color: #38555f;}
 QTreeWidget, QTableWidget {selection-background-color: #d9efe6; selection-color: #20343a;}
 QTreeWidget::item:selected, QTableWidget::item:selected {background: #d9efe6; color: #20343a;}
 QPushButton {background: palette(base); border: 2px solid #bdceca; border-radius: 5px;}
 QPushButton:hover {background: #ecf2ef;}
 QPushButton#archiveRestore:enabled {background: #00695d; border-color: #00695d; color: white;}
 QPushButton:focus, QPushButton#archiveRestore:enabled:focus {border-color: #42a990;}
 QPushButton:disabled {color: palette(mid);}`
	}
	widget.SetStyleSheet(css)
}

func (b *archiveBrowser) setStorage(storage string) {
	b.storage = storage
	b.updateLocation()
}

// onRestore registers a handoff to the restore form; the browser itself is read-only.
func (b *archiveBrowser) onRestore(restore func(path, backup string)) {
	b.restoreSelection = restore
	b.updateSelection()
}

func (b *archiveBrowser) busy(on bool) { b.widget.SetEnabled(!on) }

func (b *archiveBrowser) updateLocation() {
	version := i18n.T("Latest versions")
	if b.backup != "" {
		version = archiveBackupNumber(b.backup)
	}
	parts := []string{version, b.path}
	if b.storage != "" {
		parts = append([]string{b.storage}, parts...)
	}
	showArchivePath(b.context, strings.Join(parts, "  ›  "))
	showArchivePath(b.folder, b.path)
}

func archiveBackupNumber(number string) string {
	if len(number) < 3 {
		number = strings.Repeat("0", 3-len(number)) + number
	}
	return "#" + number
}

func (b *archiveBrowser) setSnapshots(backups []db.Backup) {
	b.backups = backups
	b.snapshot.Clear()
	b.keys = []string{""}
	b.snapshot.AddItem(i18n.T("Latest version of each file"))
	for _, backup := range backups {
		key := strconv.FormatInt(backup.N, 10)
		b.keys = append(b.keys, key)
		label := archiveBackupNumber(key)
		if backup.Name != "" && backup.Name != backup.Started {
			label += " — " + backup.Name
		}
		if backup.Started != "" {
			label += " · " + backup.Started
		}
		b.snapshot.AddItem(label)
	}
	b.syncSnapshotSelection()
}

func (b *archiveBrowser) syncSnapshotSelection() {
	index := slices.Index(b.keys, b.backup)
	b.snapshot.SetCurrentIndex(index)
	b.snapshot.SetToolTip(b.snapshot.ItemText(index))
}

func (b *archiveBrowser) chooseSnapshot(index int) {
	if b.updating || index < 0 || index >= len(b.keys) {
		return
	}
	if key := b.keys[index]; key != b.backup {
		b.openBackup(key)
	}
}

// openBackup opens the root of a snapshot, including one not yet loaded
// into the selector (for example, a just-finished backup from the result page).
func (b *archiveBrowser) openBackup(backup string) {
	b.backup = backup
	b.updating = true
	b.syncSnapshotSelection()
	b.updating = false
	b.open()
}

func (b *archiveBrowser) open() {
	b.updating = true
	b.tree.Clear()
	root := qt.NewQTreeWidgetItem4(b.tree, []string{"/"})
	setArchivePath(root, "/")
	b.tree.SetCurrentItem(root)
	b.updating = false
	b.openFolder("/")
}

func (b *archiveBrowser) openFolder(path string) {
	b.updating = true
	b.path, b.entries = path, nil
	b.files.show(nil)
	b.empty.Hide()
	b.updateLocation()
	b.updateSelection()
	b.updating = false
	b.load(path, b.backup)
}

func (b *archiveBrowser) display(list *app.DirectoryListing) {
	parent := b.tree.CurrentItem()
	if list == nil || list.Path != b.path || parent == nil || parent.UnsafePointer() == nil {
		return
	}
	b.updating = true
	defer func() { b.updating = false }()
	b.setSnapshots(list.Backups)
	for _, child := range parent.TakeChildren() {
		child.Delete()
	}
	b.entries = nil
	var rows [][]string
	for _, entry := range list.Entries {
		path := filepath.Join(list.Path, entry.Name)
		if entry.IsDir {
			child := qt.NewQTreeWidgetItem7(parent, []string{entry.Name})
			setArchivePath(child, path)
			child.SetToolTip(0, path)
		} else {
			b.entries = append(b.entries, entry)
			rows = append(rows, []string{entry.DisplayName, entry.Mode, entry.Owner, entry.Group, entry.Size, entry.Mtime, entry.Backups})
		}
	}
	parent.SetExpanded(true)
	b.files.ClearSelection()
	b.files.show(rows)
	for row, texts := range rows {
		for col, value := range texts {
			item := b.files.Item(row, col)
			item.SetToolTip(value)
			if col == 4 { // size
				item.SetTextAlignment(int(qt.AlignRight | qt.AlignVCenter))
			}
		}
	}
	for col := 1; col < b.files.ColumnCount(); col++ {
		b.files.ResizeColumnToContents(col)
		b.metaWidths[col-1] = min(b.files.ColumnWidth(col), max(180, b.files.HorizontalHeader().SectionSizeHint(col)))
	}
	b.fitColumns()
	b.empty.SetVisible(len(rows) == 0)
	b.updateSelection()
}

// At compact widths keep a readable name column and scroll wide metadata.
// At roomy widths share space between the filename and metadata columns.
func (b *archiveBrowser) fitColumns() {
	const nameMinimum = 118
	spare := b.files.Viewport().Width() - nameMinimum
	for _, width := range b.metaWidths {
		spare -= width
	}
	padding := max(0, spare) / 10
	for i, width := range b.metaWidths {
		if width > 0 {
			b.files.SetColumnWidth(i+1, width+padding)
		}
	}
	b.files.SetColumnWidth(0, nameMinimum+max(0, spare)-padding*len(b.metaWidths))
}

func (b *archiveBrowser) updateSelection() {
	b.selectedPath, b.selectedBackup = "", ""
	if items := b.files.SelectedItems(); len(items) > 0 {
		row := items[0].Row()
		entry := b.entries[row]
		b.selectedPath = filepath.Join(b.path, entry.Name)
		b.selectedBackup = b.restoreBackup(entry)
	}
	showArchivePath(b.selection, b.selectedPath)
	var help string
	switch {
	case b.restoreSelection == nil:
		help = i18n.T("Open Restore to choose an archive path and version.")
	case b.selectedPath == "":
		help = i18n.T("Select a file first.")
	case b.selection.Text() != b.selectedPath:
		help = i18n.T("This path contains bytes that cannot be entered in the restore form.")
	case b.selectedBackup == "":
		help = i18n.T("This file’s backup version is unavailable.")
	}
	b.restore.SetEnabled(help == "")
	b.restore.SetToolTip(help)
	b.restore.SetAccessibleDescription(help)
}

func (b *archiveBrowser) restoreBackup(entry app.DirectoryEntry) string {
	key := b.backup
	if key == "" {
		// Latest versions aren't necessarily present in the newest snapshot.
		// DirectoryEntry.Backups is the raw inclusive range N or N-M.
		first, last, ranged := strings.Cut(entry.Backups, "-")
		key = first
		if ranged {
			key = last
		}
	}
	// Match findBackup's number-or-name lookup. Don't hand off an ambiguous
	// number if an earlier backup with that string as its name would win.
	for i, backup := range b.backups {
		if b.keys[i+1] == key || backup.Name == key {
			if b.keys[i+1] == key {
				return key
			}
			break
		}
	}
	return ""
}

// Keep raw path bytes separate from Qt's Unicode display text.
func setArchivePath(item *qt.QTreeWidgetItem, path string) {
	value := qt.NewQVariant12([]byte(path))
	item.SetData(0, int(qt.UserRole), value)
	value.Delete() // SetData took a copy.
}

func archivePath(item *qt.QTreeWidgetItem) string {
	// miqt attaches a finalizer to the QVariant returned by Data.
	return string(item.Data(0, int(qt.UserRole)).ToByteArray())
}
