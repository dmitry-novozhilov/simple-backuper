package app

import (
	"context"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/db"
)

func (s *session) showStorageStats(ctx context.Context, disp *display) error {
	var stats *db.StorageStats
	err := s.withStatsDB(ctx, func(d *db.DB) error {
		s.setPhase("counting the oldest retained file versions")
		var err error
		stats, err = d.StorageStats(ctx, time.Now())
		return err
	})
	if err != nil {
		return err
	}
	if deliver := s.env.StorageStats; deliver != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		disp.stop()
		deliver(stats)
		return nil
	}
	report := renderStorageStats(stats)
	if err := disp.review(ctx, report); err != nil {
		return err
	}
	disp.stop()
	_, err = io.WriteString(s.env.out(), report)
	return err
}

// renderStorageStats draws the same age axis for all priorities. The
// overview profiles share a scale, so they can be compared vertically;
// the bars below each use their own peak so small priorities stay legible.
func renderStorageStats(s *db.StorageStats) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Age of the oldest retained regular-file version, as of %s\n", s.AsOf.Format(time.RFC3339))
	if len(s.ByPriority) == 0 {
		out.WriteString("No retained regular files.\n")
		return out.String()
	}
	out.WriteString("Age is measured from the start of its first backup, in whole days.\n\n")
	var labels []string
	for i, from := range s.FromDays {
		switch {
		case i == len(s.FromDays)-1:
			labels = append(labels, fmt.Sprintf("%dd+", from))
		case i == 0:
			labels = append(labels, fmt.Sprintf("<%dd", s.FromDays[i+1]))
		default:
			labels = append(labels, fmt.Sprintf("%d-%dd", from, s.FromDays[i+1]-1))
		}
	}
	var peak int64
	for _, p := range s.ByPriority {
		peak = max(peak, slices.Max(p.Files[:]))
	}
	header := slices.Concat([]string{"priority"}, labels, []string{"files", "by age"})
	rows := [][]string{header}
	counts := func(name string, files db.AgeCounts) []string {
		row := []string{name}
		for _, n := range files {
			row = append(row, fmt.Sprint(n))
		}
		return append(row, fmt.Sprint(files.Total()))
	}
	levels := []rune("·▁▂▃▄▅▆▇█")
	for _, p := range s.ByPriority {
		var profile strings.Builder
		for _, n := range p.Files {
			profile.WriteRune(levels[barLength(n, peak, len(levels)-1)])
		}
		rows = append(rows, append(counts(fmt.Sprint(p.Priority), p.Files), profile.String()))
	}
	rows = append(rows, counts("all", s.All))
	right := make([]int, len(header)-1)
	for i := range right {
		right[i] = i
	}
	table(&out, rows, right...)
	fmt.Fprintf(&out, "by age: youngest to oldest; · = 0, ▁ to █ = up to %d files (one scale for all priorities).\n", peak)

	for _, p := range s.ByPriority {
		peak := slices.Max(p.Files[:])
		fmt.Fprintf(&out, "\nPriority %d: %d files (longest bar = %d)\n", p.Priority, p.Files.Total(), peak)
		rows := [][]string{{"age", "files", ""}}
		for i, n := range p.Files {
			rows = append(rows, []string{labels[i], fmt.Sprint(n), strings.Repeat("█", barLength(n, peak, 32))})
		}
		table(&out, rows, 1)
	}
	return out.String()
}

// barLength keeps even one file visible next to a large count.
func barLength(n, peak int64, width int) int {
	if n == 0 {
		return 0
	}
	return int(math.Ceil(float64(n) / float64(peak) * float64(width)))
}
