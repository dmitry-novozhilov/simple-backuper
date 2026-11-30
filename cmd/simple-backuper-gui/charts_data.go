//go:build gui && cgo

package main

import (
	"fmt"
	"strconv"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/db"
)

type chartRow struct {
	Priority int
	Files    map[int]int64 // counts by whole day of age
}

type chartData struct {
	stats *db.StorageStats
	rows  []chartRow
	days  int
	peak  int64
}

func newChartData(s *db.StorageStats) chartData {
	d := chartData{stats: s, days: 7} // show a week of context for a new archive
	if s == nil {
		return d
	}
	ages := make(map[int64]int, len(s.Backups))
	zone := s.AsOf.Location()
	// JSON keeps the snapshot's numeric offset but not the time-zone rules.
	// On the original host use local rules (including DST) for backup dates.
	if zone.String() == "" {
		_, stored := s.AsOf.Zone()
		_, local := s.AsOf.Local().Zone()
		if stored == local {
			zone = time.Local
		}
	}
	for _, b := range s.Backups {
		if started, err := time.ParseInLocation(time.DateTime, b.Started, zone); err == nil {
			ages[b.N] = max(0, int(s.AsOf.Sub(started)/(24*time.Hour)))
		}
	}
	for _, pr := range s.ByPriority { // highest priority first
		row := chartRow{Priority: pr.Priority, Files: make(map[int]int64)}
		for n, count := range s.OldestByPriority[pr.Priority] {
			if day, ok := ages[n]; ok && count > 0 {
				row.Files[day] += count
				d.days = max(d.days, day+1)
				d.peak = max(d.peak, row.Files[day])
			}
		}
		d.rows = append(d.rows, row)
	}
	return d
}

// ageAxis keeps one column per day until the plot runs out of pixels. Then
// each column covers the corresponding range of whole days on a linear axis.
type ageAxis struct{ days, cols int }

func (a ageAxis) column(day int) int {
	return int(int64(day) * int64(a.cols) / int64(a.days))
}

func (a ageAxis) label(col int) string {
	firstDay := func(col int) int {
		return int((int64(col)*int64(a.days) + int64(a.cols) - 1) / int64(a.cols))
	}
	from, to := firstDay(col), firstDay(col+1)-1
	if from == to {
		return strconv.Itoa(from)
	}
	return fmt.Sprintf("%d–%d", from, to)
}

func ageTickStep(days, slots int) int {
	minStep := (days + slots - 1) / slots
	for magnitude := 1; ; magnitude *= 10 {
		for _, unit := range [...]int{1, 2, 5} {
			if step := unit * magnitude; step >= minStep {
				return step
			}
		}
	}
}

type heatMapData struct {
	axis ageAxis
	rows []chartRow
	peak int64
}

func (d chartData) fitWidth(width int) heatMapData {
	a := ageAxis{days: d.days, cols: min(width, d.days)}
	if a.cols == a.days {
		return heatMapData{axis: a, rows: d.rows, peak: d.peak}
	}
	h := heatMapData{axis: a}
	for _, daily := range d.rows {
		row := chartRow{Priority: daily.Priority, Files: make(map[int]int64)}
		for day, count := range daily.Files {
			col := a.column(day)
			row.Files[col] += count
			h.peak = max(h.peak, row.Files[col])
		}
		h.rows = append(h.rows, row)
	}
	return h
}
