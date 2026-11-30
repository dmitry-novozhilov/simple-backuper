package db

import (
	"context"
	"fmt"
	"syscall"
	"time"
)

// ageDays are inclusive lower bounds, in whole 24-hour periods.
var ageDays = [...]int{0, 1, 7, 30, 90, 365}

// AgeCounts is a file count for each age interval in StorageStats.FromDays.
type AgeCounts [len(ageDays)]int64

func (a AgeCounts) Total() int64 {
	var total int64
	for _, n := range a {
		total += n
	}
	return total
}

type PriorityAges struct {
	Priority int
	Files    AgeCounts
}

// StorageStats is a snapshot of the retained history, independent of its
// display. The last age interval is open-ended; priorities are highest first.
type StorageStats struct {
	Backups          []Backup                // oldest first, including runs with no new files
	OldestByPriority map[int]map[int64]int64 // priority -> oldest retained backup -> path count
	AsOf             time.Time
	FromDays         [len(ageDays)]int
	ByPriority       []PriorityAges
	All              AgeCounts
}

// StorageStats counts each path with a retained regular-file version once,
// at its recorded priority. Its age starts with the first backup of the
// oldest such version still in the database, not with the file's mtime.
// Only counts by priority and backup leave SQLite; no names or parts read.
func (d *DB) StorageStats(ctx context.Context, asOf time.Time) (*StorageStats, error) {
	backups, err := d.Backups()
	if err != nil {
		return nil, err
	}
	rows, err := d.sql.QueryContext(ctx, `
WITH oldest AS (
	SELECT file_id, MIN(first_n) AS n FROM versions
	WHERE (mode & ?) = ? GROUP BY file_id
), counts AS (
	SELECT f.priority, o.n, COUNT(*) AS files FROM oldest o
	JOIN files f ON f.id = o.file_id GROUP BY f.priority, o.n
)
SELECT c.priority, c.n, COALESCE(b.started, ''), c.files FROM counts c
LEFT JOIN backups b ON b.n = c.n ORDER BY c.priority DESC`, syscall.S_IFMT, syscall.S_IFREG)
	if err != nil {
		return nil, fmt.Errorf("db: storage stats: %w", err)
	}
	defer rows.Close()
	stats := &StorageStats{AsOf: asOf, FromDays: ageDays, Backups: backups, OldestByPriority: make(map[int]map[int64]int64)}
	for rows.Next() {
		var priority int
		var n, files int64
		var started string
		if err := rows.Scan(&priority, &n, &started, &files); err != nil {
			return nil, fmt.Errorf("db: storage stats: %w", err)
		}
		// Stored times are local, without an offset. A clock ahead of the
		// reader puts a backup in the youngest interval, not a negative one.
		t, err := time.ParseInLocation(time.DateTime, started, asOf.Location())
		if err != nil {
			return nil, fmt.Errorf("db: start of backup %d: %w", n, err)
		}
		days := int(asOf.Sub(t) / (24 * time.Hour))
		i := 0
		for i+1 < len(ageDays) && days >= ageDays[i+1] {
			i++
		}
		last := len(stats.ByPriority) - 1
		if last < 0 || stats.ByPriority[last].Priority != priority {
			stats.ByPriority = append(stats.ByPriority, PriorityAges{Priority: priority})
			last++
			stats.OldestByPriority[priority] = make(map[int64]int64)
		}
		stats.ByPriority[last].Files[i] += files
		stats.All[i] += files
		stats.OldestByPriority[priority][n] += files
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: storage stats: %w", err)
	}
	return stats, nil
}
