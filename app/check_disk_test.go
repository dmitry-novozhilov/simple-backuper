package app

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

func TestCheckDisk(t *testing.T) {
	packing(t, 1<<10, 1<<20)
	oldMax := maxPartLen
	maxPartLen = 64 << 10
	t.Cleanup(func() { maxPartLen = oldMax })
	bs := newBackupSite(t)
	big := randomBytes(17, 256<<10) // several parts, each with ordered frames
	bs.write("big.bin", big)
	bs.write("empty", nil)
	bs.write("keep.hi", []byte("also matched by a glob"))
	bs.write("mode", []byte("only the permissions will change"))
	bs.write("dir/gone", []byte("not reachable through the original directory anymore"))
	bs.write("skip/keep/included", []byte("a root inside an excluded directory"))
	bs.write("skip/ignored", []byte("not in the backup"))
	bs.write("old/excluded", []byte("in the backup, but excluded from the check"))
	path := func(rel string) string { return filepath.Join(bs.data, rel) }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Chmod(path("mode"), 0o644))
	must(os.Symlink("nonexistent", path("link")))
	must(syscall.Mkfifo(path("fifo"), 0o600))
	bs.mustBackup(BackupOptions{Name: "original"})
	if parts, packs := bs.objectsByKind(); parts < 2 || packs < 1 {
		t.Fatalf("test needs multiple standalone parts and a pack, got %d parts, %d packs", parts, packs)
	}

	// Current exclusions apply even to paths whose versions are still
	// in the snapshot. Changes entirely inside excluded trees are ignored.
	bs.addRule(fmt.Sprintf("%q: 0", path("old")))
	must(os.Remove(path("old/excluded")))
	bs.write("skip/untracked", []byte("new but excluded"))
	prog := newProgress()
	out, reads, err := bs.checkReading(CheckOptions{Disk: true, prog: prog})
	if err != nil || len(reads) != 0 || !strings.Contains(out, "No problems found") ||
		!strings.Contains(out, `Compared backup 1 "original" with disk: 10 paths`) {
		t.Fatalf("check of a matching tree: %v; fetched %v\n%s", err, reads, out)
	}
	if task := prog.read(time.Now()).task; task.stage != "checking disk" || task.items != task.itemsTotal || task.items != 10 {
		t.Errorf("disk check progress: %+v", task)
	}

	info, err := os.Stat(path("big.bin"))
	must(err)
	big[len(big)-100] ^= 1
	bs.write("big.bin", big)
	must(os.Chtimes(path("big.bin"), info.ModTime(), info.ModTime()))
	must(os.Chmod(path("mode"), 0o600))
	must(os.Remove(path("link")))
	must(os.Symlink("big.bin", path("link")))
	outside := filepath.Join(bs.dir, "outside")
	must(os.Rename(path("dir"), outside))
	must(os.Symlink(outside, path("dir")))
	bs.write("new.hi", []byte("new, reached from two rules"))

	out, reads, err = bs.checkReading(CheckOptions{Disk: true})
	if err == nil || len(reads) != 0 {
		t.Fatalf("check of a changed tree: %v; fetched %v\n%s", err, reads, out)
	}
	for _, want := range []string{
		fmt.Sprintf("%q: contents differ", path("big.bin")), // size and mtime match
		fmt.Sprintf("%q: mode differs", path("mode")),
		fmt.Sprintf("%q: type differs (now a symlink)", path("dir")),
		"symlink target differs",
		fmt.Sprintf("backup path missing from disk: 1\n  %q", path("dir/gone")),
		fmt.Sprintf("path on disk missing from backup: 1\n  %q", path("new.hi")),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("disk check lacks %q:\n%s", want, out)
		}
	}
	if got := bs.read("big.bin"); !bytes.Equal(got, big) {
		t.Fatal("check modified a file on disk")
	}
	if out, _, err := bs.checkReading(CheckOptions{}); err != nil || !strings.Contains(out, "No problems found") {
		t.Errorf("a plain storage check should ignore the changed tree: %v\n%s", err, out)
	}
}

func TestCheckDiskBackupSelection(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("file", []byte("first"))
	bs.mustBackup(BackupOptions{Name: "first"})
	bs.recoveryEdit("file", []byte("second version"))
	bs.mustBackup(BackupOptions{Name: "second"})
	ctx, hook := stopAfter("file", 1)
	if _, err := bs.backupCtx(ctx, BackupOptions{Name: "third", hook: hook}); err == nil || ctx.Err() == nil {
		t.Fatalf("backup was not interrupted: %v", err)
	}
	for _, tc := range []struct {
		name, out, err string
	}{
		{"", `Compared backup 2 "second" with disk`, ""},
		{"second", `Compared backup 2 "second" with disk`, ""},
		{"1", `Compared backup 1 "first" with disk`, "1 disk differences found"},
		{"third", "", "it is unfinished"},
		{"3", "", "it is unfinished"},
		{"absent", "", `no backup "absent"`},
	} {
		out, reads, err := bs.checkReading(CheckOptions{Disk: true, Backup: tc.name})
		if (tc.err == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.err) ||
			!strings.Contains(out, tc.out) || len(reads) != 0 {
			t.Errorf("disk check of %q: %v; fetched %v\n%s", tc.name, err, reads, out)
		}
	}
	if _, _, err := bs.checkReading(CheckOptions{Backup: "first"}); err == nil || !strings.Contains(err.Error(), "needs --disk") {
		t.Errorf("--backup without --disk: %v", err)
	}
}

func TestCheckDiskTimingReport(t *testing.T) {
	bs := newBackupSite(t)
	path := func(name string) string { return filepath.Join(bs.data, name) }
	finish := time.Now().Truncate(time.Second).Add(-2 * time.Minute)
	start := finish.Add(-2 * time.Minute)
	before, during, after := start.Add(-time.Minute), start.Add(time.Minute), finish.Add(time.Minute)
	stamp := func(p string, when time.Time) {
		t.Helper()
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"changed-during", "changed-later", "preserved-mtime", "removed"} {
		bs.write(name, []byte("before"))
		stamp(path(name), before)
	}
	stamp(bs.data, before)
	bs.mustBackup(BackupOptions{Name: "timing"})
	// Backdate the run in the signed dump so the test need not wait for
	// the next second and the live inode times are past the cutoff.
	bs.editDump(1, "UPDATE backups SET started = ?, finished = ? WHERE n = 1", start.Format(meta.TimeFormat), finish.Format(meta.TimeFormat))
	bs.write("changed-during", []byte("edited"))
	stamp(path("changed-during"), during)
	bs.write("changed-later", []byte("edited"))
	stamp(path("changed-later"), after)
	bs.write("preserved-mtime", []byte("edited"))
	stamp(path("preserved-mtime"), before)
	bs.write("new-file", []byte("new"))
	stamp(path("new-file"), before) // mtime of a new inode is not its creation date
	if err := os.Remove(path("removed")); err != nil {
		t.Fatal(err)
	}
	stamp(bs.data, before)

	out, reads, err := bs.checkReading(CheckOptions{Disk: true})
	if err == nil || err.Error() != "5 disk differences found" || len(reads) != 0 {
		t.Fatalf("disk check: %v; fetched %v\n%s", err, reads, out)
	}
	_, sections, ok := strings.Cut(out, "Disk differences with unclear timing: ")
	unclear, sections, okDuring := strings.Cut(sections, "Likely changes during backup: ")
	inWindow, later, okLater := strings.Cut(sections, "Likely changes after backup: ")
	if !ok || !okDuring || !okLater ||
		!strings.Contains(out, fmt.Sprintf("(started %s, finished %s, local time)", start.Format(meta.TimeFormat), finish.Format(meta.TimeFormat))) ||
		!strings.Contains(unclear, fmt.Sprintf("%q: contents differ [ctime after backup: ", path("preserved-mtime"))) ||
		!strings.Contains(unclear, "; timing not confirmed]") ||
		!strings.Contains(unclear, fmt.Sprintf("backup path missing from disk: 1\n  %q", path("removed"))) ||
		!strings.HasPrefix(inWindow, "1\n") ||
		!strings.Contains(inWindow, fmt.Sprintf("%q: mtime differs, contents differ [mtime during backup: %s]", path("changed-during"), during.Format(meta.TimeFormat))) ||
		!strings.Contains(later, fmt.Sprintf("%q: mtime differs, contents differ [mtime after backup: %s]", path("changed-later"), after.Format(meta.TimeFormat))) {
		t.Fatalf("misclassified disk differences:\n%s", out)
	}
	if !strings.Contains(unclear, fmt.Sprintf("%q [ctime after backup: ", path("new-file"))) &&
		!strings.Contains(later, fmt.Sprintf("%q [creation time after backup: ", path("new-file"))) {
		t.Errorf("new path not classified by creation time or the ctime fallback:\n%s", out)
	}
}

func TestDiskWindow(t *testing.T) {
	now := time.Now()
	finish := now.Truncate(time.Second).Add(-time.Minute)
	start := finish.Add(-time.Minute)
	w := diskWindow{start, finish}
	for _, tc := range []struct {
		name  string
		stamp time.Time
		want  diskPeriod
	}{
		{"before start", start.Add(-time.Nanosecond), diskUnknown},
		{"in start second", start.Add(time.Second - time.Nanosecond), diskUnknown},
		{"after start second", start.Add(time.Second), diskDuring},
		{"just before finish", finish.Add(-time.Nanosecond), diskDuring},
		{"at finish second", finish, diskUnknown},
		{"in finish second", finish.Add(time.Second - time.Nanosecond), diskUnknown},
		{"after finish second", finish.Add(time.Second), diskAfter},
		{"future", now.Add(time.Hour), diskUnknown},
		{"unavailable", time.Time{}, diskUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := w.timing("mtime", tc.stamp).period; got != tc.want {
				t.Errorf("period %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDiskTiming(t *testing.T) {
	finish := time.Now().Truncate(time.Second).Add(-time.Minute)
	start := finish.Add(-time.Minute)
	w := diskWindow{start, finish}
	old, during, later := start.Add(-time.Second), start.Add(time.Second), finish.Add(time.Second)
	for _, tc := range []struct {
		name string
		got  diskTiming
		want diskTiming
	}{
		{"prefer changed mtime over ctime", w.changedTiming(old.UnixNano(), during, later), diskTiming{diskDuring, "mtime", during}},
		{"unchanged mtime", w.changedTiming(later.UnixNano(), later, later), diskTiming{diskAfter, "ctime", later}},
		{"new inode during backup", w.extraTiming(during, later), diskTiming{diskDuring, "creation time", during}},
		{"new inode after backup", w.extraTiming(later, later), diskTiming{diskAfter, "creation time", later}},
		{"old inode with fresh ctime", w.extraTiming(old, during), diskTiming{diskDuring, "ctime", during}},
		{"no birth time", w.extraTiming(time.Time{}, later), diskTiming{diskAfter, "ctime", later}},
		{"no start time", (diskWindow{finished: finish}).extraTiming(during, during), diskTiming{}},
		{"no start time but later than finish", (diskWindow{finished: finish}).extraTiming(later, later), diskTiming{diskAfter, "creation time", later}},
		{"no finish time", (diskWindow{started: start}).extraTiming(later, later), diskTiming{}},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: timing %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func TestCheckDiskMissingGlobRoot(t *testing.T) {
	bs := newBackupSite(t)
	path := filepath.Join(bs.data, "name.txt")
	// Replace the directory rule with a glob. Its only match will go away.
	text, err := os.ReadFile(bs.cfg)
	if err != nil {
		t.Fatal(err)
	}
	text = bytes.Replace(text, fmt.Appendf(nil, "%q: 5", bs.data), fmt.Appendf(nil, "%q: 5", filepath.Join(bs.data, "*.txt")), 1)
	if err := os.WriteFile(bs.cfg, text, 0o600); err != nil {
		t.Fatal(err)
	}
	bs.write("name.txt", []byte("before"))
	bs.mustBackup(BackupOptions{})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	out, reads, err := bs.checkReading(CheckOptions{Disk: true})
	if err == nil || len(reads) != 0 || !strings.Contains(out, fmt.Sprintf("backup path missing from disk: 1\n  %q", path)) {
		t.Errorf("removed root: %v; fetched %v\n%s", err, reads, out)
	}
}

func TestCheckDiskKeys(t *testing.T) {
	bs := newBackupSite(t)
	if out, _, err := bs.checkReading(CheckOptions{Disk: true}); err == nil || !strings.Contains(out, "there are no backups yet") {
		t.Errorf("disk check before a backup: %v\n%s", err, out)
	}
	bs.write("file", []byte("content"))
	bs.mustBackup(BackupOptions{})
	bs.cfg = filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(bs.cfg, []byte(fmt.Sprintf(`{%s "files": {%q: 5}}`, bs.storageJSON(), bs.data)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := bs.checkReading(CheckOptions{Disk: true}); err == nil || !strings.Contains(err.Error(), "needs the keys in the config") {
		t.Errorf("disk check without keys: %v", err)
	}
	out, reads, err := bs.checkReading(CheckOptions{Disk: true, Decrypt: true}, testPassword)
	if err != nil || len(reads) != 1 || !strings.Contains(out, "Read and decrypted 1 parts in 1 objects") ||
		!strings.Contains(out, "with disk: 2 paths") || !strings.Contains(out, "No problems found") {
		t.Errorf("disk check with password: %v; fetched %v\n%s", err, reads, out)
	}
}

func TestCheckDiskCannotListDirectory(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("dir/file", []byte("present but cannot be listed"))
	bs.mustBackup(BackupOptions{})
	dir := filepath.Join(bs.data, "dir")
	if err := os.Chmod(dir, 0o700&^0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := os.ReadDir(dir); !errors.Is(err, os.ErrPermission) {
		t.Skipf("this process can list the directory without read permission: %v", err)
	}
	out, _, err := bs.checkReading(CheckOptions{Disk: true})
	if err == nil || !strings.Contains(out, "cannot walk path on disk: 1") || strings.Contains(out, "backup path missing from disk") {
		t.Errorf("unreadable directory: %v\n%s", err, out)
	}
}
