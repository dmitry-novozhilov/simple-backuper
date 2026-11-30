package app

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestReportTables(t *testing.T) {
	bs := newBackupSite(t)
	const name = "two  columns.txt"
	bs.write(name, []byte("abc"))
	bs.mustBackup(BackupOptions{Name: "one"})

	var titles []string
	var tables [][][]string
	run := func(cmd func(context.Context, *Env) error) string {
		t.Helper()
		titles, tables = nil, nil
		out, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error {
			env.ReportTable = func(title string, rows [][]string) {
				titles = append(titles, title)
				tables = append(tables, rows)
			}
			return cmd(ctx, env)
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	run(func(ctx context.Context, env *Env) error { return Ls(ctx, env, LsOptions{}) })
	if !slices.Equal(titles, []string{"Backups", "Entries of /"}) ||
		!slices.Equal(tables[0][0], []string{"N", "name", "started", "finished"}) || tables[0][1][1] != "one" {
		t.Fatalf("backup report: %q %q", titles, tables)
	}

	out := run(func(ctx context.Context, env *Env) error { return Ls(ctx, env, LsOptions{Path: bs.data}) })
	if !slices.Equal(titles, []string{"Versions of " + bs.data, "Entries of " + bs.data}) ||
		len(tables[1]) != 2 || tables[1][0][6] != "name" || tables[1][1][6] != name || strings.Contains(out, name) {
		t.Fatalf("path report: %q %q; stdout %q", titles, tables, out)
	}

	out = run(func(ctx context.Context, env *Env) error { return Stats(ctx, env, StatsOptions{}) })
	if len(titles) != 2 || tables[0][0][0] != "ext" ||
		!slices.Equal(tables[0][len(tables[0])-1][:3], []string{"total", "1", "3 B"}) ||
		!slices.Equal(tables[1][0], []string{"signature", "measured", "ratio", "decision"}) || strings.Contains(out, "total") {
		t.Fatalf("compression report: %q %q; stdout %q", titles, tables, out)
	}
}
