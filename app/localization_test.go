package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Exercise the same startup locale selection as the CLI in a new process.
// "name" is both a translated column header and user data; only the
// header should be translated, even after saving to and reading from disk.
func TestLocalizedBackupListing(t *testing.T) {
	const child = "SB_TEST_LOCALIZED_LISTING"
	if os.Getenv(child) == "" {
		for _, lang := range []string{"ru", "es"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestLocalizedBackupListing$")
			cmd.Env = append(os.Environ(), child+"=1", "LC_ALL="+lang)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v\n%s", lang, err, out)
			}
		}
		return
	}
	site := newBackupSite(t)
	site.write("name", []byte("sample"))
	prog := newProgress()
	var phases []string
	prog.onPhase = func(phase string) { phases = append(phases, phase) }
	site.mustBackup(BackupOptions{Name: "name", prog: prog})
	// Formatted phases are localized before they reach the display. The
	// database object name must still be shown verbatim.
	prefixes := map[string][]string{
		"es": {"enumerando partes en el almacenamiento: 0 objetos", "preparando db/1", "subiendo db/1: "},
		"ru": {"получение списка частей в хранилище: объектов — 0", "подготовка db/1", "отправка db/1: "},
	}
	for _, prefix := range prefixes[os.Getenv("LC_ALL")] {
		if !slices.ContainsFunc(phases, func(phase string) bool { return strings.HasPrefix(phase, prefix) }) {
			t.Errorf("missing phase starting with %q among %q", prefix, phases)
		}
	}
	var header, filename string
	env := site.env(site.cfg)
	env.ReportTable = func(_ string, rows [][]string) {
		last := len(rows[0]) - 1
		if len(rows) > 1 && last == 6 {
			header, filename = rows[0][last], rows[1][last]
		}
	}
	if err := Ls(context.Background(), env, LsOptions{Path: site.data, Backup: "name"}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"es": "nombre", "ru": "имя"}[os.Getenv("LC_ALL")]
	if !strings.EqualFold(header, want) || filename != "name" {
		t.Errorf("got header %q, filename %q; want %q, name", header, filename, want)
	}
	dest := filepath.Join(site.dir, "restored")
	if err := Restore(context.Background(), site.env(site.cfg, testPassword), RestoreOptions{
		Backup: "name", Path: filepath.Join(site.data, "name"), To: dest, Write: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != "sample" {
		t.Fatalf("restored %q, err %v", got, err)
	}
}
