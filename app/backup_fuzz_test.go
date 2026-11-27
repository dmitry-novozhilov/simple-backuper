package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/part"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

const (
	fuzzClean byte = iota
	fuzzCancel
	fuzzPartPut
	fuzzCheckpoint
	fuzzFinalPut
	fuzzCrashDelta
	fuzzCrashDuringDump
	fuzzCrashAfterDump
)

const (
	fuzzMode    = 7
	fuzzVariant = 1 << 3 // a different stop point, or a lost reply after PUT
	fuzzCold    = 1 << 4 // resume without the local database copy
	fuzzRekey   = 1 << 5
	fuzzReplica = 1 << 6
	fuzzExclude = 1 << 7 // toggle a files rule
)

type fuzzLayout struct {
	frames                    cdc.Params
	packThreshold, packTarget int64
	partLimit, uploads        int
}

func decodeFuzzLayout(options byte) fuzzLayout {
	frames := [...]cdc.Params{
		testCDC,
		{Min: 2 << 10, Avg: 4 << 10, Max: 8 << 10},
		{Min: 8 << 10, Avg: 16 << 10, Max: 32 << 10},
		{Min: 16 << 10, Avg: 32 << 10, Max: 32 << 10},
	}[options&3]
	threshold := int64(frames.Min) >> ((options >> 2) & 1)
	return fuzzLayout{
		frames:        frames,
		packThreshold: threshold,
		packTarget:    threshold * (4 << ((options >> 3) & 1)),
		partLimit:     [...]int{64 << 10, 32 << 10, 96 << 10, 128 << 10}[options>>4&3],
		uploads:       [...]int{8, 1, 2, 4}[options>>6],
	}
}

func (l fuzzLayout) boundary(i int) int {
	// The packing probe fits in one CDC frame. Account for the overhead
	// so a raw frame lands on the stored-byte cutoff, not just near it.
	return [...]int{l.frames.Min, l.frames.Avg, l.frames.Max,
		int(l.packThreshold) - part.HeaderLen - part.TagLen, l.partLimit}[i]
}

type fuzzRound struct {
	flags, before, second, after, retry, afterRetry byte
}

const fuzzRoundSize = 6

// One layout byte for the storage, then six bytes per round: the flags,
// two initial edits, an edit after the first failure, the optional
// second failure's flags, and its edit. The oracle records the tree on
// disk without consulting the backup's walk, database or part index.
func FuzzBackupHistory(f *testing.F) {
	add := func(seed int64, layout byte, rounds ...fuzzRound) {
		program := []byte{layout}
		for _, r := range rounds {
			program = append(program, r.flags, r.before, r.second, r.after, r.retry, r.afterRetry)
		}
		f.Add(seed, program)
	}
	add(1, 0x00,
		fuzzRound{before: fuzzEdit(fuzzBelow, 5), second: fuzzEdit(fuzzAt, 8)},
		fuzzRound{before: fuzzEdit(fuzzAbove, 7), second: fuzzEdit(fuzzInsert, 1)})
	// Delete a path already checkpointed by the interrupted run. Cover
	// both a newly recorded version and one extended from backup 1.
	add(2, 0x52, fuzzRound{flags: fuzzCancel | fuzzCold, before: fuzzEdit(fuzzText, 0),
		after: fuzzEdit(fuzzRemove, 0), retry: fuzzCheckpoint | fuzzVariant | fuzzCold, afterRetry: fuzzEdit(fuzzFlip, 1)})
	add(3, 0xae,
		fuzzRound{flags: fuzzCancel, after: fuzzEdit(fuzzRemove, 0), retry: fuzzCrashDelta},
		fuzzRound{before: fuzzEdit(fuzzDirectory, 0), second: fuzzEdit(fuzzLink, 1)})
	add(4, 0xf5, fuzzRound{flags: fuzzPartPut | fuzzReplica, before: fuzzEdit(fuzzCopy, 5),
		after: fuzzEdit(fuzzDirectory, 0), retry: fuzzPartPut | fuzzVariant | fuzzCold, afterRetry: fuzzEdit(fuzzEmpty, 4)})
	add(5, 0xdb,
		fuzzRound{flags: fuzzCheckpoint, before: fuzzEdit(fuzzChmod, 4), after: fuzzEdit(fuzzHalve, 1),
			retry: fuzzFinalPut | fuzzVariant, afterRetry: fuzzEdit(fuzzRename, 0)},
		fuzzRound{flags: fuzzFinalPut | fuzzRekey, before: fuzzEdit(fuzzCopy, 3), second: fuzzEdit(fuzzDirectory, 2),
			after: fuzzEdit(fuzzFlip, 2)})
	add(6, 0x21,
		fuzzRound{flags: fuzzCrashDelta, before: fuzzEdit(fuzzFlip, 1), after: fuzzEdit(fuzzRemove, 1), retry: fuzzCrashDuringDump},
		fuzzRound{flags: fuzzCrashAfterDump | fuzzReplica, before: fuzzEdit(fuzzRename, 1), after: fuzzEdit(fuzzText, 2)})
	add(7, 0x8c,
		fuzzRound{flags: fuzzClean | fuzzExclude, before: fuzzEdit(fuzzDirectory, 3)},
		fuzzRound{flags: fuzzCrashDuringDump | fuzzExclude, before: fuzzEdit(fuzzText, 4), retry: fuzzCancel | fuzzVariant},
		fuzzRound{flags: fuzzClean | fuzzExclude, before: fuzzEdit(fuzzLink, 13)})
	f.Fuzz(func(t *testing.T, seed int64, program []byte) {
		const maxRounds = 5
		if len(program) < 1+fuzzRoundSize || len(program) > 1+fuzzRoundSize*maxRounds {
			t.Skip("want a layout and one to five rounds")
		}
		layout := decodeFuzzLayout(program[0])
		program = program[1:]
		t.Logf("layout: %+v", layout)
		packing(t, layout.packThreshold, layout.packTarget)
		testPartLimit(t, layout.partLimit)
		bs := backupSiteWith(t, newSite(t), layout.frames, layout.uploads)
		h := &fuzzHistory{bsite: bs, layout: layout, seed: seed, password: testPassword, excluded: true}
		h.write("source.bin", h.random(96<<10))
		h.write("b-large.bin", bs.read("source.bin"))
		h.write("a-early.txt", []byte("original"))
		h.write("nested/empty", nil)
		h.write("nested/keep.txt", bytes.Repeat([]byte("keep\n"), 300))
		h.write("skip/included.txt", []byte("subject to the files rule"))
		for i, path := range fuzzEditPaths[5:10] {
			delta := int((uint64(seed)+uint64(i))%3) - 1
			h.write(path, h.random(layout.boundary(i)+delta))
		}
		if seed&1 == 0 {
			h.toggleExclusion()
		}
		bs.mustBackup(BackupOptions{Name: "snapshot-1"})
		h.remember()

		for len(program) >= fuzzRoundSize {
			t.Logf("backup %d: round=% x", h.next(), program[:fuzzRoundSize])
			h.round(fuzzRound{program[0], program[1], program[2], program[3], program[4], program[5]})
			program = program[fuzzRoundSize:]
		}
		h.restoreOffline()
	})
}

type fuzzHistory struct {
	*bsite
	layout    fuzzLayout
	seed      int64
	edit      int64
	password  string
	excluded  bool
	snapshots []map[string]fileImage
	replica   *site
}

func (h *fuzzHistory) next() int64 { return int64(len(h.snapshots) + 1) }

func fuzzBackupName(n int64) string { return fmt.Sprintf("snapshot-%d", n) }

func (h *fuzzHistory) remember() {
	h.snapshots = append(h.snapshots, readImage(h.t, h.data, h.excluded))
}

func (h *fuzzHistory) round(r fuzzRound) {
	t := h.t
	t.Helper()
	h.apply(r.before)
	h.apply(r.second)
	resume := false
	if r.flags&fuzzMode != fuzzClean {
		resume = h.failAttempt(r.flags, false)
		h.apply(r.after)
	}
	if r.flags&fuzzExclude != 0 {
		h.toggleExclusion()
	}
	if resume && r.retry&fuzzMode != fuzzClean {
		resume = h.failAttempt(r.retry, true)
		h.apply(r.afterRetry)
		if r.retry&fuzzExclude != 0 {
			h.toggleExclusion()
		}
	}

	n := h.next()
	name := fuzzBackupName(n)
	out := h.mustBackup(BackupOptions{Name: name})
	h.expectResume(out, n, resume)
	if !strings.Contains(out, fmt.Sprintf("Backup %d %q", n, name)) {
		t.Fatalf("unexpected finished backup number or name:\n%s\n%s", out, h.errs.String())
	}
	h.remember()

	if r.flags&fuzzRekey != 0 {
		newPassword := testPassword + "-" + name
		out, err := h.run(h.cfg, rekey, h.password, newPassword, newPassword)
		if err != nil {
			t.Fatalf("rekey: %v\n%s\n%s", err, out, h.errs.String())
		}
		h.password = newPassword
	}
	h.checkLatest()
	if r.flags&fuzzReplica != 0 {
		if h.replica == nil {
			h.replica = newSite(t)
		}
		out, err := h.run(fuzzStorageConfig(h.site), func(ctx context.Context, env *Env) error {
			return Replicate(ctx, env, ReplicateOptions{To: h.replica.storage})
		})
		if err != nil {
			t.Fatalf("replicate: %v\n%s\n%s", err, out, h.errs.String())
		}
		h.restoreAll(h.replica)
	}
}

// failAttempt returns true if the backup is still unfinished and the
// next run must reuse its number and name, even if that run fails too.
func (h *fuzzHistory) failAttempt(flags byte, resume bool) bool {
	t := h.t
	t.Helper()
	n, mode, variant := h.next(), flags&fuzzMode, flags&fuzzVariant != 0
	name := fuzzBackupName(n)
	var out string
	switch mode {
	case fuzzCancel:
		stop := 3 // a-early.txt, if present, has already been recorded
		if variant {
			stop = 4
		}
		ctx, hook := stopAfter("file", stop)
		var err error
		out, err = h.backupCtx(ctx, BackupOptions{Name: name, checkpointEvery: -1, hook: hook})
		if ctx.Err() == nil || err == nil || !strings.Contains(err.Error(), "interrupted") {
			t.Fatalf("cancel at path %d: %v\n%s\n%s", stop, err, out, h.errs.String())
		}
	case fuzzPartPut, fuzzCheckpoint, fuzzFinalPut:
		if mode == fuzzPartPut {
			// Ensure a new data PUT even if the regular edits all deduplicate,
			// including when this fault already ran once for backup n.
			h.write("z-upload.bin", h.random(80<<10))
		}
		out = h.failUpload(mode, variant, n, name)
	case fuzzCrashDelta, fuzzCrashDuringDump, fuzzCrashAfterDump:
		point := [...]string{"after-delta", "during-dump", "after-dump"}[mode-fuzzCrashDelta]
		out = h.crashBackup(n, name, point)
	}
	h.expectResume(out, n, resume)

	// A successful PUT of the final dump publishes n regardless of the
	// caller's exit status. A delta (even one whose reply was lost) never
	// makes an unfinished snapshot visible to the default restore.
	finished := mode == fuzzFinalPut || mode == fuzzCrashAfterDump
	published := mode == fuzzCrashAfterDump || mode == fuzzFinalPut && variant
	if published {
		h.remember()
	}
	h.restore(h.site, "", h.next()-1)
	if finished && !published {
		// Only the host has the finished dump. The next successful backup
		// must publish both snapshots.
		h.remember()
	}
	if flags&fuzzCold != 0 {
		// Keep unsaved-*.sqlite: only the reusable cache can go.
		mustFSIfPresent(t, os.Remove(filepath.Join(filepath.Dir(h.cfg), copyDB)))
	}
	return !finished
}

func (h *fuzzHistory) expectResume(out string, n int64, resume bool) {
	h.t.Helper()
	if resume != strings.Contains(out, "Continuing backup ") ||
		resume && !strings.Contains(out, fmt.Sprintf("Continuing backup %d %q", n, fuzzBackupName(n))) {
		h.t.Fatalf("want backup %d, resume=%t:\n%s\n%s", n, resume, out, h.errs.String())
	}
}

func (h *fuzzHistory) checkLatest() {
	t := h.t
	t.Helper()
	out, err := h.run(h.cfg, func(ctx context.Context, env *Env) error {
		return Check(ctx, env, CheckOptions{Decrypt: true, Disk: true})
	}, h.password)
	if err != nil {
		t.Fatalf("check after backup %d: %v\n%s\n%s", h.next()-1, err, out, h.errs.String())
	}
}

func (h *fuzzHistory) failUpload(mode byte, lostReply bool, n int64, name string) string {
	t := h.t
	t.Helper()
	fault := &fuzzUploadFault{mode: mode, n: n, lostReply: lostReply}
	opts := BackupOptions{Name: name}
	if mode == fuzzCheckpoint {
		opts.checkpointEvery = -1
	}
	out, err := h.run(h.cfg, func(ctx context.Context, env *Env) error {
		env.wrap = func(st storage.Backend) storage.Backend {
			fault.Backend = st
			return fault
		}
		return Backup(ctx, env, opts)
	})
	if !fault.hit.Load() || !errors.Is(err, errNoAnswer) {
		t.Fatalf("injected upload failure (mode %d): %v\n%s\n%s", mode, err, out, h.errs.String())
	}
	return out
}

type fuzzUploadFault struct {
	storage.Backend
	mode      byte
	n         int64
	lostReply bool
	hit       atomic.Bool
}

func (s *fuzzUploadFault) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	_, _, _, delta := meta.ParseDeltaName(name)
	match := s.mode == fuzzPartPut && strings.HasPrefix(name, meta.PartPrefix) ||
		s.mode == fuzzCheckpoint && delta ||
		s.mode == fuzzFinalPut && name == meta.DBName(s.n)
	if !match || !s.hit.CompareAndSwap(false, true) {
		return s.Backend.Put(ctx, name, r, size)
	}
	if s.lostReply {
		if err := s.Backend.Put(ctx, name, r, size); err != nil {
			return err
		}
	}
	return errNoAnswer
}

func (h *fuzzHistory) toggleExclusion() {
	t := h.t
	t.Helper()
	path := strconv.Quote(h.data + "/skip")
	in, out := path+": 4", path+": 0"
	if !h.excluded {
		in, out = out, in
	}
	raw, err := os.ReadFile(h.cfg)
	mustFS(t, err)
	if !bytes.Contains(raw, []byte(out)) {
		t.Fatalf("missing rule %s", out)
	}
	mustFS(t, os.WriteFile(h.cfg, bytes.Replace(raw, []byte(out), []byte(in), 1), 0o600))
	h.excluded = !h.excluded
}

func (h *fuzzHistory) write(rel string, data []byte) {
	h.t.Helper()
	// Distinguish even same-length edits without depending on clock
	// granularity (unchanged size and mtime intentionally skip reading).
	h.edit++
	h.bsite.write(rel, data)
	stamp := time.Unix(1_700_000_000+h.edit, 0)
	mustFS(h.t, os.Chtimes(filepath.Join(h.data, rel), stamp, stamp))
}

func fuzzBytes(seed, stream int64, n int) []byte {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:8], uint64(seed))
	binary.LittleEndian.PutUint64(key[8:16], uint64(stream))
	b := make([]byte, n)
	rand.NewChaCha8(key).Read(b)
	return b
}

func (h *fuzzHistory) random(n int) []byte {
	return fuzzBytes(h.seed, h.edit, n)
}

const (
	fuzzNoEdit byte = iota
	fuzzRemove
	fuzzText
	fuzzDirectory
	fuzzLink
	fuzzFlip
	fuzzChmod
	fuzzCopy
	fuzzRename
	fuzzHalve
	fuzzEmpty
	fuzzBelow
	fuzzAt
	fuzzAbove
	fuzzInsert
	fuzzRandom
)

var fuzzEditPaths = [...]string{
	"a-early.txt", "b-large.bin", "nested/node", "switch.hi", "skip/included.txt",
	"sizes/cdc-min.bin", "sizes/cdc-avg.bin", "sizes/cdc-max.bin", "sizes/pack.bin", "sizes/part.bin",
	"nested/empty", "nested/keep.txt", "skip/another", "space name.txt", "nested/雪", "nested/more.hi",
}

func fuzzEdit(kind, slot byte) byte { return kind<<4 | slot }

func (h *fuzzHistory) apply(op byte) {
	t := h.t
	t.Helper()
	slot, kind := int(op&15), op>>4
	rel := fuzzEditPaths[slot]
	path := filepath.Join(h.data, rel)
	remove := func() { mustFS(t, os.RemoveAll(path)) }
	put := func(data []byte) { remove(); h.write(rel, data) }
	switch kind {
	case fuzzNoEdit:
	case fuzzRemove:
		remove()
	case fuzzText:
		put(bytes.Repeat([]byte{op, '\n'}, 256+16*int(op)))
	case fuzzDirectory:
		remove()
		h.write(rel+"/leaf", h.random(1<<10))
	case fuzzLink:
		remove()
		target := "a missing target"
		if slot%2 == 0 {
			var err error
			target, err = filepath.Rel(filepath.Dir(path), filepath.Join(h.data, "source.bin"))
			mustFS(t, err)
		}
		mustFS(t, os.Symlink(target, path))
	case fuzzFlip:
		data := h.readRegular(path)
		if len(data) == 0 {
			data = h.read("source.bin")
		}
		data[len(data)/2] ^= op
		put(data)
	case fuzzChmod:
		info, err := os.Lstat(path)
		if !errors.Is(err, fs.ErrNotExist) {
			mustFS(t, err)
			if info.Mode()&os.ModeSymlink == 0 {
				mustFS(t, os.Chmod(path, info.Mode().Perm()^0o044))
			}
		}
	case fuzzCopy:
		put(h.read("source.bin"))
	case fuzzRename:
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			return
		} else {
			mustFS(t, err)
		}
		dest := filepath.Join(h.data, fuzzEditPaths[(slot+1)%len(fuzzEditPaths)])
		mustFS(t, os.RemoveAll(dest))
		mustFS(t, os.Rename(path, dest))
	case fuzzHalve:
		data := h.readRegular(path)
		put(data[:len(data)/2])
	case fuzzEmpty:
		put(nil)
	case fuzzBelow, fuzzAt, fuzzAbove:
		size := h.layout.boundary(slot%5) + int(kind) - int(fuzzAt)
		put(h.random(size))
	case fuzzInsert:
		data := h.readRegular(path)
		put(slices.Insert(data, len(data)/2, h.random(1+16*slot)...))
	case fuzzRandom:
		put(h.random(512 + 512*slot))
	}
}

// readRegular does not follow symlinks and treats a missing or non-file
// slot as empty, so every edit is defined on every earlier state.
func (h *fuzzHistory) readRegular(path string) []byte {
	h.t.Helper()
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	mustFS(h.t, err)
	if !info.Mode().IsRegular() {
		return nil
	}
	data, err := os.ReadFile(path)
	mustFS(h.t, err)
	return data
}

func fuzzStorageConfig(s *site) string {
	s.t.Helper()
	cfg := filepath.Join(s.t.TempDir(), "config")
	mustFS(s.t, os.WriteFile(cfg, []byte("{"+s.storageJSON()+"}"), 0o600))
	return cfg
}

func (h *fuzzHistory) restoreOffline() {
	h.t.Helper()
	// No original files, host keys or host database are available to
	// these restores, including those of versions replaced long ago.
	mustFS(h.t, os.Rename(h.data, filepath.Join(h.dir, "source-offline")))
	h.restoreAll(h.site)
}

func (h *fuzzHistory) restoreAll(s *site) {
	h.t.Helper()
	for i := range h.snapshots {
		n := int64(i + 1)
		selector := fuzzBackupName(n)
		if n%2 == 0 {
			selector = strconv.FormatInt(n, 10)
		}
		h.restore(s, selector, n)
	}
}

func (h *fuzzHistory) restore(s *site, selector string, n int64) {
	t := h.t
	t.Helper()
	cfg := fuzzStorageConfig(s)
	to := filepath.Join(filepath.Dir(cfg), "tree")
	out, err := h.run(cfg, func(ctx context.Context, env *Env) error {
		return Restore(ctx, env, RestoreOptions{Path: h.data, To: to, Backup: selector, Write: true})
	}, h.password)
	if err != nil || !strings.Contains(out, fmt.Sprintf("of backup %d %q", n, fuzzBackupName(n))) {
		t.Fatalf("restore %q of backup %d from %s: %v\n%s\n%s", selector, n, s.storage, err, out, h.errs.String())
	}
	want, got := h.snapshots[n-1], readImage(t, to, false)
	for path, spec := range want {
		actual, ok := got[path]
		if !ok {
			t.Errorf("backup %d from %s is missing %q", n, s.storage, path)
		} else if actual != spec {
			t.Errorf("backup %d from %s, %q: mode %v (want %v), mtime %d (want %d), data or target equal: %v (%d vs %d bytes)",
				n, s.storage, path, actual.mode, spec.mode, actual.mtime, spec.mtime, actual.data == spec.data, len(actual.data), len(spec.data))
		}
	}
	for path := range got {
		if _, ok := want[path]; !ok {
			t.Errorf("backup %d from %s contains unexpected %q", n, s.storage, path)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

type fileImage struct {
	mode  fs.FileMode
	mtime int64
	data  string // file bytes or symlink target
}

func readImage(t *testing.T, root string, excludeSkip bool) map[string]fileImage {
	t.Helper()
	image := map[string]fileImage{}
	mustFS(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if excludeSkip && rel == "skip" {
			return fs.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		v := fileImage{mode: info.Mode(), mtime: info.ModTime().UnixNano()}
		if v.mode&os.ModeSymlink != 0 {
			v.mtime = 0 // restore does not set symlink timestamps
			v.data, err = os.Readlink(path)
		} else if v.mode.IsRegular() {
			var data []byte
			data, err = os.ReadFile(path)
			v.data = string(data)
		}
		image[rel] = v
		return err
	}))
	return image
}

func mustFS(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustFSIfPresent(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, fs.ErrNotExist) {
		mustFS(t, err)
	}
}
