//go:build gui && cgo

package main

import (
	"fmt"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

const qtWidgetSizeMax = 16777215

var chartAgeHelp = i18n.T("Each regular-file path is counted once. Age is measured from the first backup of its oldest retained version.")

type charts struct {
	widget, plot           *qt.QWidget
	tabs                   *qt.QTabWidget
	subtitle, empty, axisY *qt.QLabel
	compression            *storageCompressionPage
	storage                string
	data                   chartData
	heatMap                heatMapData
}

func newCharts() *charts {
	page := qt.NewQWidget2()
	layout := qt.NewQVBoxLayout(page)
	c := &charts{widget: page, tabs: qt.NewQTabWidget2(), subtitle: plainLabel("")}
	layout.AddWidget(storageReportHeading(i18n.T("Statistics"), true).QWidget)
	layout.AddWidget(c.subtitle.QWidget)
	layout.AddWidget2(c.tabs.QWidget, 1)

	history, col := newStorageReportPage(i18n.T("Retained file count by age and priority"))
	card, body := newStorageReportCard()
	col.AddWidget2(card.QWidget, 1)
	body.AddWidget(plainLabel(chartAgeHelp).QWidget)
	c.axisY = headingLabel(i18n.T("Priority"))
	body.AddWidget(c.axisY.QWidget)
	c.plot = qt.NewQWidget2()
	c.plot.SetSizePolicy2(qt.QSizePolicy__Ignored, qt.QSizePolicy__Expanding)
	c.plot.SetAccessibleName(i18n.T("Heat map"))
	c.plot.SetAccessibleDescription(chartAgeHelp)
	c.plot.OnPaintEvent(func(_ func(*qt.QPaintEvent), _ *qt.QPaintEvent) { c.paint() })
	c.plot.SetMouseTracking(true)
	c.plot.OnMouseMoveEvent(func(super func(*qt.QMouseEvent), e *qt.QMouseEvent) {
		super(e)
		c.plot.SetToolTip(operationTooltip(c.cellDescription(int(e.Position().X()), int(e.Position().Y()))))
	})
	body.AddWidget2(c.plot, 1)
	c.empty = plainLabel("")
	body.AddWidget(c.empty.QWidget)
	c.tabs.AddTab(history, i18n.T("Storage history"))
	c.compression = newStorageCompressionPage()
	c.tabs.AddTab(c.compression.widget, i18n.T("Compression"))
	c.setLoading()
	return c
}

func (c *charts) setLoading() {
	c.tabs.SetCurrentIndex(0)
	c.tabs.SetTabEnabled(1, false)
	c.setStats(nil)
	c.compression.setReports(nil)
}

func (c *charts) showSnapshot(snapshot *app.PreparedStatistics) {
	c.setStats(snapshot.History)
	var tables []reportTable
	snapshot.CompressionTables(func(title string, rows [][]string) {
		tables = append(tables, reportTable{title, rows})
	})
	c.compression.setReports(tables)
	c.tabs.SetTabEnabled(1, true)
}

func (c *charts) setStorage(storage string) {
	c.storage = storage
	c.updateSubtitle()
}

func (c *charts) updateSubtitle() {
	text := c.storage
	if s := c.data.stats; s != nil && !s.AsOf.IsZero() {
		at := fmt.Sprintf(i18n.T("Snapshot as of %s"), s.AsOf.Local().Format(i18n.T("2006-01-02 15:04 MST")))
		if text == "" {
			text = at
		} else {
			text = at + "  ·  " + text
		}
	}
	c.subtitle.SetText(text)
	c.subtitle.SetVisible(text != "")
}

func (c *charts) setStats(s *db.StorageStats) {
	c.data = newChartData(s)
	c.heatMap = heatMapData{}
	c.updateSubtitle()
	c.plot.SetToolTip("")
	active := c.data.peak > 0
	c.plot.SetVisible(active)
	c.axisY.SetVisible(active)
	c.empty.SetVisible(!active)
	switch {
	case s == nil:
		c.empty.SetText(i18n.T("Loading statistics…"))
	case !active:
		c.empty.SetText(i18n.T("No retained regular files."))
	}
	if active {
		f := c.plot.FontMetrics()
		// Keep every priority legible; the report scrolls if there are many rows.
		c.plot.SetMinimumHeight(len(c.data.rows)*max(28, f.Height()+8) + heatMapFooterHeight(f.Height()))
	}
	c.plot.Update()
}

func newStorageReportPage(title string) (*qt.QWidget, *qt.QVBoxLayout) {
	scroll := qt.NewQScrollArea2()
	scroll.SetFrameShape(qt.QFrame__NoFrame)
	scroll.SetWidgetResizable(true)
	content := qt.NewQWidget2()
	layout := qt.NewQVBoxLayout(content)
	layout.SetContentsMargins(4, 4, 4, 4)
	layout.SetSpacing(12)
	layout.AddWidget(storageReportHeading(title, true).QWidget)
	scroll.SetWidget(content)
	return scroll.QWidget, layout
}

func storageReportHeading(text string, main bool) *qt.QLabel {
	label := headingLabel(text)
	font := qt.NewQFont5(label.Font())
	defer font.Delete()
	font.SetBold(true)
	if main {
		if font.PointSizeF() > 0 {
			font.SetPointSizeF(font.PointSizeF() * 1.65)
		} else if font.PixelSize() > 0 {
			font.SetPixelSize(int(float64(font.PixelSize()) * 1.65))
		}
	}
	label.SetFont(font)
	return label
}

func newStorageReportCard() (*qt.QFrame, *qt.QVBoxLayout) {
	card := qt.NewQFrame2()
	objectName(card.QWidget, "storageReportCard")
	card.SetStyleSheet("QFrame#storageReportCard { background: palette(base); border: 1px solid palette(mid); border-radius: 8px; }")
	body := qt.NewQVBoxLayout(card.QWidget)
	body.SetContentsMargins(16, 14, 16, 14)
	body.SetSpacing(10)
	return card, body
}
