//go:build gui && cgo

package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

type storageCompressionPage struct {
	widget        *qt.QWidget
	reports       *qt.QStackedWidget
	detail        *qt.QPushButton
	summaryHeight int
	empty         *qt.QLabel
}

func newStorageCompressionPage() *storageCompressionPage {
	page, layout := newStorageReportPage(i18n.T("Data compression"))
	p := &storageCompressionPage{widget: page}
	layout.AddWidget(plainLabel(i18n.T("Storage statistics by file extension.")).QWidget)
	card, body := newStorageReportCard()
	layout.AddWidget2(card.QWidget, 1)

	p.empty = plainLabel(i18n.T("Compression statistics require the storage keys."))
	body.AddWidget(p.empty.QWidget)
	p.reports = qt.NewQStackedWidget(card.QWidget)
	body.AddWidget2(p.reports.QWidget, 1)
	separator := qt.NewQFrame2()
	separator.SetFrameShape(qt.QFrame__HLine)
	body.AddWidget(separator.QWidget)
	body.AddWidget(storageReportHeading(i18n.T("Report scope"), false).QWidget)
	body.AddWidget(plainLabel(i18n.T("This report uses the newest retained file versions. Savings compare compressed payloads with original data and exclude frame overhead. For new data from one run, open that backup’s result.")).QWidget)

	p.detail = qt.NewQPushButton3(i18n.T("Compression details"))
	p.detail.OnClicked(func() {
		details := p.reports.CurrentIndex() == 0
		if details {
			p.reports.SetCurrentIndex(1)
			p.reports.SetMaximumHeight(qtWidgetSizeMax)
			p.detail.SetText(i18n.T("Compression summary"))
		} else {
			p.reports.SetCurrentIndex(0)
			p.reports.SetMaximumHeight(p.summaryHeight)
			p.detail.SetText(i18n.T("Compression details"))
		}
	})
	p.detail.Hide()
	body.AddStretch()
	operationAction(p.detail)
	body.AddWidget(p.detail.QWidget)
	p.setReports(nil)
	return p
}

const storageReportTableStyle = `
	QHeaderView, QTableCornerButton::section { background: palette(base); border: none; }
	QHeaderView::section { background: palette(base); color: palette(text); border: none; }
	QHeaderView::section:hover { background: palette(alternate-base); }
`

// Keep the raw report and signature measurements available in Details.
// The primary view follows the prototype without dropping existing stats.
func (p *storageCompressionPage) setReports(reports []reportTable) {
	for p.reports.Count() > 0 {
		w := p.reports.Widget(0)
		p.reports.RemoveWidget(w)
		w.Hide()
		w.DeleteLater()
	}
	p.detail.Hide()
	p.detail.SetText(i18n.T("Compression details"))
	p.empty.SetVisible(len(reports) == 0)
	if len(reports) == 0 {
		p.reports.Hide()
		return
	}

	rows := compressionSummaryRows(reports[0].rows)
	summary := resultTable(rows)
	summary.SetAccessibleName(i18n.T("Compression summary"))
	summary.SetFrameShape(qt.QFrame__NoFrame)
	summary.SetShowGrid(false)
	summary.SetAlternatingRowColors(false)
	summary.SetStyleSheet(storageReportTableStyle)
	summary.HorizontalHeader().SetDefaultAlignment(qt.AlignLeft | qt.AlignVCenter)
	summary.HorizontalHeader().SetSectionResizeMode(qt.QHeaderView__Stretch)
	resizeSummary := func() {
		em := summary.FontMetrics().Height()
		rowHeight, headerHeight := em+18, em+12
		summary.VerticalHeader().SetDefaultSectionSize(rowHeight)
		summary.HorizontalHeader().SetFixedHeight(headerHeight)
		p.summaryHeight = qtWidgetSizeMax
		if len(rows) <= 7 {
			p.summaryHeight = headerHeight + rowHeight*max(1, len(rows)-1) + 8
		}
		if p.reports.CurrentIndex() != 1 {
			p.reports.SetMaximumHeight(p.summaryHeight)
		}
	}
	summary.OnChangeEvent(func(super func(*qt.QEvent), e *qt.QEvent) {
		super(e)
		if e.Type() == qt.QEvent__FontChange || e.Type() == qt.QEvent__StyleChange {
			resizeSummary()
		}
	})
	p.reports.AddWidget(summary.QWidget)
	resizeSummary()
	details := qt.NewQTabWidget2()
	for _, report := range reports {
		if len(report.rows) == 0 {
			continue
		}
		view := resultTable(report.rows)
		view.SetAccessibleName(report.title)
		details.AddTab(view.QWidget, strings.ReplaceAll(report.title, "&", "&&"))
	}
	p.reports.AddWidget(details.QWidget)
	p.reports.SetCurrentIndex(0)
	p.reports.Show()
	p.detail.SetVisible(details.Count() > 0)
}

// The existing compression report's ratio is payload / original (not the
// stored byte count, which also includes frame overhead). Preserve that
// distinction and derive savings from the ratio rather than rounded sizes.
func compressionSummaryRows(source [][]string) [][]string {
	rows := [][]string{{i18n.T("Extension"), i18n.T("Original"), i18n.T("Stored"), i18n.T("Space saved")}}
	for _, row := range source[min(1, len(source)):] {
		if len(row) < 5 {
			continue
		}
		saved := "—"
		if ratio, err := strconv.ParseFloat(row[4], 64); err == nil {
			saved = fmt.Sprintf("%.1f %%", (1-ratio)*100)
		}
		rows = append(rows, []string{row[0], row[2], row[3], saved})
	}
	return rows
}
