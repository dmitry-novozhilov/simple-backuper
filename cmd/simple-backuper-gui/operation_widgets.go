//go:build gui && cgo

package main

import (
	"html"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
)

// Use the workspace palette and font sizes relative to the application font. A report
// must remain legible with the platform palette and with larger system fonts.
func operationHeading(text string, scale float64) *qt.QLabel {
	label := headingLabel(text)
	label.SetSizePolicy2(qt.QSizePolicy__Ignored, qt.QSizePolicy__Preferred)
	font := qt.NewQFont5(label.Font())
	font.SetBold(true)
	if pt := font.PointSizeF(); pt > 0 {
		font.SetPointSizeF(pt * scale)
	} else if px := font.PixelSize(); px > 0 {
		font.SetPixelSize(int(float64(px) * scale))
	}
	label.SetFont(font)
	font.Delete()
	return label
}

func operationValue(text string) *qt.QLabel {
	label := plainLabel(text)
	label.SetSizePolicy2(qt.QSizePolicy__Ignored, qt.QSizePolicy__Preferred)
	label.SetTextInteractionFlags(qt.TextSelectableByMouse | qt.TextSelectableByKeyboard)
	return label
}

// Keep changing paths on one line without losing the text for copying.
func operationPath() *qt.QLineEdit {
	field := qt.NewQLineEdit2()
	field.SetReadOnly(true)
	field.SetFrame(false)
	field.SetSizePolicy2(qt.QSizePolicy__Ignored, qt.QSizePolicy__Fixed)
	field.SetStyleSheet("QLineEdit { background: transparent; }")
	return field
}

func setOperationPath(field *qt.QLineEdit, path string) {
	if field.Text() != path {
		// SetText scrolls to the end, so the filename is visible first.
		field.SetText(path)
		field.SetToolTip(operationTooltip(path))
	}
}

// Keep the native groove, fill and split-contrast text used by the
// compression table, but apply the workspace accent to all progress bars.
func operationProgressBar() *qt.QProgressBar {
	bar := qt.NewQProgressBar2()
	if pal := bar.Palette(); pal.Base().Color().Lightness() > 160 {
		accent := qt.NewQColor6(workspaceAccent)
		palette := qt.NewQPalette7(pal)
		palette.SetColor2(qt.QPalette__Highlight, accent)
		bar.SetPalette(palette)
		palette.Delete()
		accent.Delete()
	}
	return bar
}

func operationScroll(widget *qt.QWidget) *qt.QScrollArea {
	scroll := qt.NewQScrollArea2()
	scroll.SetFrameShape(qt.QFrame__NoFrame)
	scroll.SetWidgetResizable(true)
	scroll.SetWidget(widget)
	return scroll
}

func operationCard() (*qt.QFrame, *qt.QVBoxLayout) {
	frame := qt.NewQFrame2()
	objectName(frame.QWidget, "operationCard")
	frame.SetStyleSheet("QFrame#operationCard { background: palette(base); border: 1px solid palette(mid); border-radius: 8px; }")
	col := qt.NewQVBoxLayout(frame.QWidget)
	col.SetContentsMargins(12, 12, 12, 12)
	return frame, col
}

func operationForm() *qt.QFormLayout {
	form := qt.NewQFormLayout2()
	form.SetRowWrapPolicy(qt.QFormLayout__WrapLongRows)
	form.SetFieldGrowthPolicy(qt.QFormLayout__AllNonFixedFieldsGrow)
	form.SetLabelAlignment(qt.AlignLeft | qt.AlignTop)
	return form
}

func operationField(form *qt.QFormLayout, key string, value *qt.QWidget) {
	key = i18n.T(key)
	label := qt.NewQLabel3(key)
	label.SetTextFormat(qt.PlainText)
	label.SetBuddy(value)
	value.SetAccessibleName(key)
	form.AddRow(label.QWidget, value)
}

func operationRow(form *qt.QFormLayout, key, value string) {
	if value != "" {
		operationField(form, key, operationValue(value).QWidget)
	}
}

// Align actions left without imposing an artificial minimum width for the
// entire workspace when the controls have long translations.
func operationAction(button *qt.QPushButton) {
	button.SetSizePolicy2(qt.QSizePolicy__Maximum, qt.QSizePolicy__Fixed)
}

// Qt tooltips interpret rich text; force escaping for paths and diagnostics.
func operationTooltip(text string) string {
	if text == "" {
		return ""
	}
	return "<qt>" + strings.ReplaceAll(html.EscapeString(text), "\n", "<br>") + "</qt>"
}
