package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

func TestPreparedStatistics(t *testing.T) {
	ctx := context.Background()
	bs := newBackupSite(t)
	read := func() *PreparedStatistics {
		t.Helper()
		p, err := ReadPreparedStatistics(bs.cfg)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := read(); p != nil {
		t.Fatal("new archive already has prepared statistics")
	}

	body := bytes.Repeat([]byte("hello\n"), 200000) // exceeds statsMinRow
	bs.write("first.txt", body)
	bs.mustBackup(BackupOptions{Name: "first"})
	p := read()
	if p == nil || p.History.All.Total() != 1 || len(p.Compression.Extensions) != 1 {
		t.Fatalf("missing one of the prepared reports: %+v", p)
	}
	if e := p.Compression.Extensions[0]; e.Name != "txt" || e.Plain != int64(len(body)) || e.Stored >= e.Plain {
		t.Fatalf("compression report: %+v", e)
	}

	bs.write("second.log", body)
	_, err := bs.backupFailingSave(&failingSave{failFrom: 1}, BackupOptions{Name: "failed"})
	if !errors.Is(err, errNoAnswer) {
		t.Fatalf("expected upload failure: %v", err)
	}
	assertSameStatistics(t, read(), p)

	cfg, err := config.Load(bs.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cachePath, _ := statisticsCache(cfg)
	env := bs.env(bs.cfg)
	env.wrap = func(storage.Backend) storage.Backend {
		t.Fatal("a cache hit must not access storage")
		return nil
	}
	offline, err := LoadStatistics(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	assertSameStatistics(t, offline, p)

	if err := os.Remove(cachePath); err != nil {
		t.Fatal(err)
	}
	lazy, err := LoadStatistics(ctx, bs.env(bs.cfg))
	if err != nil {
		t.Fatal(err)
	}
	if lazy.History.All.Total() != 1 || lazy.Compression.Total.Files != 1 {
		t.Fatal("lazy generation read unpublished changes")
	}
	assertSameStatistics(t, read(), lazy)

	bs.mustBackup(BackupOptions{Name: "next finished"})
	next := read()
	if next == nil || next.History.All.Total() != 2 || len(next.Compression.Extensions) != 2 {
		t.Fatalf("reports were not updated by the next backup: %+v", next)
	}
	if err := os.WriteFile(cachePath, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if read() != nil {
		t.Fatal("corrupt cache was treated as prepared data")
	}
	repaired, err := LoadStatistics(ctx, bs.env(bs.cfg))
	if err != nil {
		t.Fatal(err)
	}
	assertSameStatistics(t, read(), repaired)
}

func assertSameStatistics(t *testing.T, got, want *PreparedStatistics) {
	t.Helper()
	if got == nil || want == nil || !got.History.AsOf.Equal(want.History.AsOf) ||
		!reflect.DeepEqual(got.Compression, want.Compression) {
		t.Fatalf("snapshot differs: got %+v, want %+v", got, want)
	}
	history := *got.History
	history.AsOf = want.History.AsOf // JSON preserves the offset, not the Location name.
	if !reflect.DeepEqual(&history, want.History) {
		t.Fatalf("history differs: got %+v, want %+v", history, want.History)
	}
}
