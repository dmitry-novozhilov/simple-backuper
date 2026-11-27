package db

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStorageStats(t *testing.T) {
	d := open(t)
	asOf := time.Date(2026, 11, 26, 12, 0, 0, 0, time.FixedZone("local", 3*60*60))
	read := func() *StorageStats {
		t.Helper()
		s, err := d.StorageStats(context.Background(), asOf)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := read(); s.All.Total() != 0 || len(s.ByPriority) != 0 {
		t.Fatal("empty database:", s)
	}
	file := func(name string, priority int) int64 {
		t.Helper()
		id, err := d.AddFile(0, []byte(name), priority)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	const day = 24 * time.Hour
	ages := []time.Duration{500 * day, 365 * day, 365*day - time.Second, 90 * day, 30 * day, 7 * day, day, day - time.Second, -time.Hour}
	for i, age := range ages {
		start := asOf.Add(-age).Format(time.DateTime)
		n, err := d.AddBackup(fmt.Sprint(i+1), start)
		if err != nil {
			t.Fatal(err)
		}
		if i < len(ages)-1 { // the saved portion of the last, unfinished backup also counts
			if err := d.FinishBackup(n, start); err != nil {
				t.Fatal(err)
			}
		}
		addVersion(t, d, file(fmt.Sprint(i+1), 5), n, n)
	}
	f := file("changing", 50)
	old := addVersion(t, d, f, 1, 5)
	addVersion(t, d, f, 7, 8)
	addVersion(t, d, file("unchanged", 50), 1, 9)
	file("bare", 100) // parent above a root, or a file with no versions left
	other := func(id, n int64, mode uint32) {
		t.Helper()
		if err := d.AddVersion(&Version{FileID: id, FirstN: n, LastN: n, Mode: mode}, nil); err != nil {
			t.Fatal(err)
		}
	}
	other(file("dir", 10), 1, syscall.S_IFDIR)
	other(file("link", 10), 1, syscall.S_IFLNK)
	mixed := file("was a directory, then a file, now a symlink", 0)
	other(mixed, 1, syscall.S_IFDIR)
	addVersion(t, d, mixed, 5, 6)
	other(mixed, 8, syscall.S_IFLNK)

	s := read()
	five := PriorityAges{5, AgeCounts{2, 1, 1, 1, 2, 2}}
	want := []PriorityAges{{50, AgeCounts{0, 0, 0, 0, 0, 2}}, five, {0, AgeCounts{0, 0, 0, 1, 0, 0}}}
	if s.AsOf != asOf || s.FromDays != [6]int{0, 1, 7, 30, 90, 365} ||
		!slices.Equal(s.ByPriority, want) || s.All != (AgeCounts{2, 1, 1, 2, 2, 4}) || s.All.Total() != 12 {
		t.Errorf("storage stats: %+v; want priorities %v", s, want)
	}
	// Space pressure removes the first version, and the next walk excludes
	// the file. Its remaining history moves on both axes, still just once.
	if _, err := d.DeleteVersion(old); err != nil {
		t.Fatal(err)
	}
	if err := d.SetPriority(f, 0); err != nil {
		t.Fatal(err)
	}
	want[0].Files[5]--
	want[2].Files[1]++
	if s := read(); !slices.Equal(s.ByPriority, want) || s.All != (AgeCounts{2, 2, 1, 2, 2, 3}) {
		t.Errorf("after pruning: %+v; want priorities %v", s, want)
	}
}

func TestStorageStatsErrors(t *testing.T) {
	d := open(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.StorageStats(ctx, time.Now()); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled query: %v", err)
	}
	f, err := d.AddFile(0, []byte("orphaned version"), 1)
	if err != nil {
		t.Fatal(err)
	}
	addVersion(t, d, f, 42, 43)
	if _, err := d.StorageStats(context.Background(), time.Now()); err == nil || !strings.Contains(err.Error(), "backup 42") {
		t.Errorf("oldest version with no such backup: %v", err)
	}
}
