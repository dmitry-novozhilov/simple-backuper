//go:build gui && cgo

package main

import (
	"fmt"
	"image"
	"math"
	"strconv"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

func heatMapFooterHeight(lineHeight int) int { return 3*lineHeight + 32 }

func (c *charts) plotArea() image.Rectangle {
	f := c.plot.FontMetrics()
	left := 8
	for _, row := range c.data.rows {
		left = max(left, f.HorizontalAdvance(strconv.Itoa(row.Priority))+8)
	}
	return image.Rect(left, 0, max(left, c.plot.Width()), max(0, c.plot.Height()-heatMapFooterHeight(f.Height())))
}

func (c *charts) heatMapForWidth(width int) heatMapData {
	if c.heatMap.axis.cols != min(width, c.data.days) {
		c.heatMap = c.data.fitWidth(width)
	}
	return c.heatMap
}

func (c *charts) cellDescription(x, y int) string {
	a := c.plotArea()
	if c.data.peak == 0 || !image.Pt(x, y).In(a) {
		return ""
	}
	// Invert the integer pixel boundaries used when painting each cell.
	h := c.heatMapForWidth(a.Dx())
	col := ((x-a.Min.X+1)*h.axis.cols - 1) / a.Dx()
	row := h.rows[((y-a.Min.Y+1)*len(h.rows)-1)/a.Dy()]
	return fmt.Sprintf("%s\n%s: %s\n%s: %d",
		fmt.Sprintf(i18n.T("Priority %d"), row.Priority), i18n.T("Age (days)"), h.axis.label(col),
		i18n.T("Retained file count"), row.Files[col])
}

type heatMapScale struct{ low, high [3]int }

func (s heatMapScale) color(count, peak int64) *qt.QColor {
	t := float64(count) / float64(peak) // only painted when peak > 0
	channel := func(i int) int {
		return s.low[i] + int(math.Round(t*float64(s.high[i]-s.low[i])))
	}
	return qt.NewQColor3(channel(0), channel(1), channel(2))
}

func (c *charts) paint() {
	a := c.plotArea()
	if c.data.peak == 0 || a.Empty() {
		return
	}
	p := qt.NewQPainter2(c.plot.QPaintDevice)
	defer p.Delete()
	f := c.plot.FontMetrics()
	pal := c.plot.Palette()
	p.SetPen(pal.ColorWithCr(qt.QPalette__Text))
	scale := heatMapScale{low: [3]int{232, 242, 240}, high: [3]int{0, 102, 89}}
	if pal.ColorWithCr(qt.QPalette__Base).Lightness() <= 128 {
		scale = heatMapScale{low: [3]int{42, 57, 54}, high: [3]int{122, 227, 208}}
	}
	heat := c.heatMapForWidth(a.Dx())
	cols, rows := heat.axis.cols, len(heat.rows)
	xAt := func(i int) int { return a.Min.X + i*a.Dx()/cols }
	yAt := func(i int) int { return a.Min.Y + i*a.Dy()/rows }
	lo, hi := scale.color(0, heat.peak), scale.color(heat.peak, heat.peak)
	defer lo.Delete()
	defer hi.Delete()
	for i, row := range heat.rows {
		y, h := yAt(i), yAt(i+1)-yAt(i)
		label := strconv.Itoa(row.Priority)
		p.DrawText3(a.Min.X-8-f.HorizontalAdvance(label), y+(h+f.Ascent()-f.Descent())/2, label)
		p.FillRect5(a.Min.X, y, a.Dx(), h-1, lo)
		for j, count := range row.Files {
			x, w := xAt(j), xAt(j+1)-xAt(j)
			color := scale.color(count, heat.peak)
			p.FillRect5(x, y, w, h-1, color)
			color.Delete()
		}
	}
	centerText := func(x, y int, text string) {
		p.DrawText3(x-f.HorizontalAdvance(text)/2, y+f.Ascent(), text)
	}
	// Labels are thinned independently of the data columns.
	dayLabelWidth := f.HorizontalAdvance(strconv.Itoa(heat.axis.days-1)) + 12
	step := ageTickStep(heat.axis.days, max(1, a.Dx()/dayLabelWidth))
	for day := 0; day < heat.axis.days; day += step {
		label := strconv.Itoa(day)
		col := heat.axis.column(day)
		x := (xAt(col) + xAt(col+1)) / 2
		p.DrawLine2(x, a.Max.Y, x, a.Max.Y+3)
		w := f.HorizontalAdvance(label)
		p.DrawText3(max(0, min(x-w/2, c.plot.Width()-w)), a.Max.Y+4+f.Ascent(), label)
	}
	center := (a.Min.X + a.Max.X) / 2
	centerText(center, a.Max.Y+6+f.Height(), i18n.T("Age (days)"))
	centerText(center, a.Max.Y+14+2*f.Height(), i18n.T("Retained file count"))

	// The scale uses the same endpoints as every cell, across all rows.
	maxLabel := strconv.FormatInt(heat.peak, 10)
	width := min(200, a.Dx()-2*(f.HorizontalAdvance(maxLabel)+8))
	if width <= 0 {
		return
	}
	x, y := center-width/2, a.Max.Y+18+3*f.Height()
	grad := qt.NewQLinearGradient3(float64(x), 0, float64(x+width), 0)
	defer grad.Delete()
	grad.SetColorAt(0, lo)
	grad.SetColorAt(1, hi)
	brush := qt.NewQBrush10(grad.QGradient)
	defer brush.Delete()
	const barHeight = 10
	p.FillRect2(x, y, width, barHeight, brush)
	baseline := y + (barHeight+f.Ascent()-f.Descent())/2
	p.DrawText3(x-6-f.HorizontalAdvance("0"), baseline, "0")
	p.DrawText3(x+width+6, baseline, maxLabel)
}
