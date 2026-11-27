package app

import (
	"bytes"
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestStats: the newest version of each regular file counts once, by its
// extension; text compresses, random data is stored as is, and small
// extensions go to one row. The decisions and the signatures come from the
// compression statistics of the backups.
func TestStats(t *testing.T) {
	bs := newBackupSite(t)
	out, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Stats(ctx, env, StatsOptions{}) })
	if err == nil || !strings.Contains(err.Error(), "holds no backups") {
		t.Errorf("stats of an empty storage: %v\n%s", err, out)
	}
	bs.zmin = 256 << 10
	text := bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog\n"), 30000)
	bs.write("a.txt", text[:600<<10])
	bs.write("sub/b.TXT", text[:500<<10])
	bs.write("c.dat", randomBytes(20, 1100<<10))
	bs.write("d.bin", randomBytes(21, 1200<<10))
	bs.write("Makefile", []byte("all:\n"))
	bs.write("e.log", []byte{})
	bs.mustBackup(BackupOptions{})
	time.Sleep(10 * time.Millisecond)
	bs.write("c.dat", randomBytes(22, 1050<<10))
	bs.mustBackup(BackupOptions{})

	out, err = bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Stats(ctx, env, StatsOptions{}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "The newest versions of 6 files, by extension:") {
		t.Errorf("header:\n%s", out)
	}
	rows := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		f := regexp.MustCompile(` {2,}`).Split(strings.TrimSpace(line), -1)
		if len(f) >= 4 {
			rows[f[0]] = f
		}
	}
	for ext, want := range map[string][]string{
		"txt":        {"txt", "2", "1.1 MB"},
		"bin":        {"bin", "1", "1.2 MB", "1.2 MB", "1.000"},
		"dat":        {"dat", "1", "1.1 MB", "1.1 MB", "1.000"},
		"(2 others)": {"(2 others)", "2", "5 B"},
		"total":      {"total", "6"},
		"text":       {"text"},
	} {
		got := rows[ext]
		if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
			t.Errorf("row %s: %q, want it to start with %q\n%s", ext, got, want, out)
		}
	}
	if r := rows["txt"]; len(r) != 7 || r[4] >= "0.050" || r[6] != "best" {
		t.Errorf("txt row %q: want a ratio under 0.050, compressed at best\n%s", r, out)
	}
	for _, ext := range []string{"bin", "dat"} {
		if r := rows[ext]; len(r) != 7 || r[6] != "as is" {
			t.Errorf("%s row %q: want it stored as is\n%s", ext, r, out)
		}
	}
	if r := rows["text"]; len(r) != 4 || r[3] != "best" {
		t.Errorf("text signature %q: want it compressed at best\n%s", r, out)
	}
	if !regexp.MustCompile(`(?m)^[0-9a-f]{8} +\d.* as is$`).MatchString(out) {
		t.Errorf("no signature of random data stored as is:\n%s", out)
	}
	if i, j := strings.Index(out, "\nbin"), strings.Index(out, "\ntxt"); i < 0 || j < 0 || i > j {
		t.Errorf("rows not by plaintext, largest first:\n%s", out)
	}
}
