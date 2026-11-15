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
// extension; text compresses, random data is stored as is whatever its
// level, and small extensions go to one row.
func TestStats(t *testing.T) {
	bs := newBackupSite(t)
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

	out, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Stats(ctx, env) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "The newest versions of 6 files, by extension:") {
		t.Errorf("header:\n%s", out)
	}
	rows := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		f := regexp.MustCompile(` {2,}`).Split(strings.TrimSpace(line), -1)
		if len(f) >= 5 {
			rows[f[0]] = f
		}
	}
	for ext, want := range map[string][]string{
		"txt":        {"txt", "2", "1.1 MB"},
		"bin":        {"bin", "1", "1.2 MB", "1.2 MB", "1.000", "0"},
		"dat":        {"dat", "1", "1.1 MB", "1.1 MB", "1.000", "3"},
		"(2 others)": {"(2 others)", "2", "5 B"},
		"total":      {"total", "6"},
	} {
		got := rows[ext]
		if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
			t.Errorf("row %s: %q, want it to start with %q\n%s", ext, got, want, out)
		}
	}
	if r := rows["txt"]; len(r) < 6 || r[4] >= "0.050" || r[5] != "3" {
		t.Errorf("txt row %q: want a ratio under 0.050 and level 3\n%s", r, out)
	}
	if i, j := strings.Index(out, "\nbin"), strings.Index(out, "\ntxt"); i < 0 || j < 0 || i > j {
		t.Errorf("rows not by plaintext, largest first:\n%s", out)
	}
}
