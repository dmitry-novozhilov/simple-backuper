package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

const (
	recoveryOriginal  = "original"
	recoveryNext      = "incremental"
	recoveryChildArg  = "--backup-recovery-child"
	recoveryCrashExit = 86
)

// recoverySite saves an initial tree, then changes it for the next backup.
// The edit in the middle of big.bin forces a split of a standalone part.
// Small files go in packs, and the second tree adds and removes paths.
func recoverySite(t *testing.T, seed int64) (*bsite, string) {
	t.Helper()
	packing(t, 16<<10, 64<<10)
	bs := newBackupSite(t)
	big := randomBytes(seed, 160<<10)
	bs.write("big.bin", big)
	bs.write("a.txt", bytes.Repeat([]byte("A line of text.\n"), 128))
	bs.write("nested/empty", nil)
	bs.write("nested/keep.bin", randomBytes(seed+1, 1024+int(uint64(seed)%2048)))
	bs.write("removed.bin", randomBytes(seed+2, 4096))
	link := filepath.Join(bs.data, "link")
	if err := os.Symlink("big.bin", link); err != nil {
		t.Fatal(err)
	}
	bs.mustBackup(BackupOptions{Name: recoveryOriginal})
	original := filepath.Join(bs.dir, "original")
	copyTree(t, bs.data, original)

	big[len(big)/2+int(uint64(seed)%4096)] ^= 1
	bs.recoveryEdit("big.bin", big)
	bs.recoveryEdit("a.txt", bytes.Repeat([]byte("A line of TEXT.\n"), 128))
	bs.write("nested/new", []byte("a new file"))
	for _, path := range []string{filepath.Join(bs.data, "removed.bin"), link} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("nested/keep.bin", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(bs.data, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	return bs, original
}

// recoveryEdit makes even same-size edits distinguishable without a sleep.
func (bs *bsite) recoveryEdit(rel string, data []byte) {
	bs.t.Helper()
	path := filepath.Join(bs.data, rel)
	info, err := os.Stat(path)
	if err != nil {
		bs.t.Fatal(err)
	}
	bs.write(rel, data)
	mtime := info.ModTime().Add(time.Minute)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		bs.t.Fatal(err)
	}
}

// restoreCold uses only the password and the storage, not the backup
// host's keys or database. It compares in both directions to catch extra
// paths as well as missing ones.
func (bs *bsite) restoreCold(backup, want string) {
	t := bs.t
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	if err := os.WriteFile(cfg, []byte("{"+bs.storageJSON()+"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	bs.out.Reset()
	bs.errs.Reset()
	env := bs.env(cfg, testPassword)
	env.Stderr = &bs.errs
	to := filepath.Join(dir, "restore")
	if err := Restore(context.Background(), env, RestoreOptions{Backup: backup, Path: bs.data, To: to, Write: true}); err != nil {
		t.Fatalf("restore of %q: %v\n%s\n%s", backup, err, bs.out.String(), bs.errs.String())
	}
	sameTree(t, want, to)
	sameTree(t, to, want)
}

func (bs *bsite) verifyRecovery(original string) {
	bs.t.Helper()
	if locks := bs.objects(meta.LockName); len(locks) != 0 {
		bs.t.Fatalf("lock left behind: %v", locks)
	}
	for _, o := range bs.objects(meta.DBPrefix) {
		if _, ok := meta.ParseDBName(o.Name); !ok {
			bs.t.Errorf("object left after completing backup: %s", o.Name)
		}
	}
	bs.check(false)

	// Make the original path unavailable to the restore process.
	latest := filepath.Join(bs.dir, "latest")
	if err := os.Rename(bs.data, latest); err != nil {
		bs.t.Fatal(err)
	}
	bs.restoreCold(recoveryOriginal, original)
	bs.restoreCold(recoveryNext, latest)
}

// FuzzBackupResume varies the data and stop point with replayable inputs.
// The seed corpus is also run by go test without -fuzz.
func FuzzBackupResume(f *testing.F) {
	f.Add(int64(1), uint8(0))  // after the first uploaded part
	f.Add(int64(2), uint8(2))  // during the large file
	f.Add(int64(3), uint8(1))  // after the large file
	f.Add(int64(-1), uint8(7)) // late in the walk
	f.Fuzz(func(t *testing.T, seed int64, point uint8) {
		bs, original := recoverySite(t, seed)
		kind, n := "part", 1+int(point/2%2)
		if point%2 != 0 {
			kind, n = "file", 3+int(point/2%4)
		}
		ctx, hook := stopAfter(kind, n)
		out, err := bs.backupCtx(ctx, BackupOptions{Name: recoveryNext, checkpointEvery: -1, hook: hook})
		if ctx.Err() == nil || err == nil || !strings.Contains(err.Error(), "the next backup continues backup 2") {
			t.Fatalf("stop at %s %d: %v\n%s\n%s", kind, n, err, out, bs.errs.String())
		}
		// While backup 2 is unfinished, the default is still backup 1.
		bs.restoreCold("", original)
		// Change a path already encountered before resuming.
		bs.recoveryEdit("a.txt", bytes.Repeat([]byte("B line of TEXT.\n"), 128))
		out = bs.mustBackup(BackupOptions{})
		if !strings.Contains(out, `Continuing backup 2 "incremental"`) {
			t.Fatalf("backup did not resume:\n%s", out)
		}
		bs.verifyRecovery(original)
	})
}

func TestBackupCrashRecovery(t *testing.T) {
	for _, point := range []string{"after-delta", "after-split", "during-dump", "after-dump"} {
		t.Run(point, func(t *testing.T) {
			bs, original := recoverySite(t, 27)
			bs.crashBackup(2, recoveryNext, point)
			if locks := bs.objects(meta.LockName); len(locks) != 1 {
				t.Fatalf("crash did not leave the storage lock: %v", locks)
			}
			if point == "after-dump" {
				// The full dump is authoritative even before the old
				// deltas have been deleted. Neither backup is lost.
				bs.restoreCold("", bs.data)
			} else {
				bs.restoreCold("", original)
			}
			resumed := bs.mustBackup(BackupOptions{})
			if !strings.Contains(bs.errs.String(), "taking over the lock") {
				t.Fatalf("backup did not take over the crashed run's lock:\n%s\n%s", resumed, bs.errs.String())
			}
			want := `Continuing backup 2 "incremental"`
			if point == "after-dump" {
				want = "Backup 3 "
			}
			if !strings.Contains(resumed, want) {
				t.Fatalf("backup after the crash, want %q:\n%s", want, resumed)
			}
			bs.verifyRecovery(original)
		})
	}
}

func (bs *bsite) crashBackup(n int64, name, point string) string {
	t := bs.t
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestBackupRecoveryChild$", "--",
		recoveryChildArg, bs.cfg, point, strconv.FormatInt(n, 10), name,
		fmt.Sprintf("%d %d %d", packThreshold, packTarget, maxPartLen))
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != recoveryCrashExit {
		t.Fatalf("child missed crash point %q of backup %d: %v\n%s", point, n, err, out)
	}
	return string(out)
}

// TestBackupRecoveryChild runs only in the subprocess. os.Exit at the
// injected point bypasses all defers, leaving the real locks, work DB
// and storage objects for the parent to recover.
func TestBackupRecoveryChild(t *testing.T) {
	i := slices.Index(os.Args, recoveryChildArg)
	if i == -1 {
		t.Skip("subprocess helper")
	}
	if len(os.Args) != i+6 {
		t.Fatal("want config, crash point, backup number and name, packing and part limits")
	}
	n, err := strconv.ParseInt(os.Args[i+3], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	var threshold, target int64
	var partLimit int
	if _, err := fmt.Sscan(os.Args[i+5], &threshold, &target, &partLimit); err != nil {
		t.Fatal(err)
	}
	packing(t, threshold, target)
	testPartLimit(t, partLimit)
	env := &Env{
		ConfigPath: os.Args[i+1],
		wrap: func(st storage.Backend) storage.Backend {
			return &crashStore{Backend: st, point: os.Args[i+2], n: n}
		},
	}
	err = Backup(context.Background(), env, BackupOptions{Name: os.Args[i+4], checkpointEvery: -1})
	t.Fatalf("backup returned instead of crashing: %v", err)
}

type crashStore struct {
	storage.Backend
	point  string
	n      int64
	deltas int // checkpoints by this attempt, not the chain's absolute index
}

func (s *crashStore) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	final := name == meta.DBName(s.n)
	if final && s.point == "during-dump" {
		r = &crashDumpReader{r: r}
	}
	err := s.Backend.Put(ctx, name, r, size)
	if err == nil {
		if final && s.point == "after-dump" {
			os.Exit(recoveryCrashExit)
		}
		if _, _, _, delta := meta.ParseDeltaName(name); delta && s.point == "after-delta" {
			s.deltas++
			if s.deltas == 2 {
				os.Exit(recoveryCrashExit)
			}
		}
	}
	return err
}

// crashDumpReader lets the local backend write one byte of the dump to
// its temporary file, then stops the process before the atomic rename.
type crashDumpReader struct {
	r     io.Reader
	began bool
}

func (r *crashDumpReader) Read(p []byte) (int, error) {
	if r.began {
		os.Exit(recoveryCrashExit)
	}
	n, err := r.r.Read(p[:min(len(p), 1)])
	r.began = n > 0
	return n, err
}

func (s *crashStore) Split(ctx context.Context, src string, off int64, a, b string) error {
	err := s.Backend.Split(ctx, src, off, a, b)
	if err == nil && s.point == "after-split" {
		os.Exit(recoveryCrashExit)
	}
	return err
}
