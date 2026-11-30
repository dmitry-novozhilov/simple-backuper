package app

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// failingSave fails the uploads of database dumps from the failFrom-th
// on, counted from 1; 0 fails none.
type failingSave struct {
	storage.Backend
	failFrom, puts int
}

var errNoAnswer = errors.New("injected: no answer from the server")

func (f *failingSave) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if strings.HasPrefix(name, meta.DBPrefix) {
		f.puts++
		if f.failFrom > 0 && f.puts >= f.failFrom {
			return errNoAnswer
		}
	}
	return f.Backend.Put(ctx, name, r, size)
}

func (bs *bsite) backupFailingSave(st *failingSave, opts BackupOptions) (string, error) {
	bs.out.Reset()
	bs.errs.Reset()
	env := &Env{ConfigPath: bs.cfg, Stdout: &bs.out, Stderr: &bs.errs, wrap: func(b storage.Backend) storage.Backend {
		st.Backend = b
		return st
	}}
	err := Backup(context.Background(), env, opts)
	return bs.out.String(), err
}

// kept lists the files of the work directory that hold databases.
func (bs *bsite) kept() []string {
	bs.t.Helper()
	var names []string
	for _, pattern := range []string{"*.sqlite", "*.sqlite.dump"} {
		found, err := filepath.Glob(filepath.Join(filepath.Dir(bs.cfg), pattern))
		if err != nil {
			bs.t.Fatal(err)
		}
		for _, p := range found {
			names = append(names, filepath.Base(p))
		}
	}
	slices.Sort(names)
	return names
}

// A checkpoint that fails is not tried again on the way out, and the
// database stays on this host: the next backup continues from it and
// keeps every part uploaded since the last checkpoint that went through.
func TestSaveFailsInTheWalk(t *testing.T) {
	bs := newBackupSite(t)
	content := bs.writeFiles(6, 1)
	// Saves come after every path and part: the 4th follows a part.
	st := &failingSave{failFrom: 4}
	_, err := bs.backupFailingSave(st, BackupOptions{checkpointEvery: -1})
	if !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "save the progress: ") ||
		!strings.Contains(err.Error(), "the database is kept in "+filepath.Dir(bs.cfg)+", and the next backup on this host continues from it") {
		t.Fatalf("backup with a failing save: %v", err)
	}
	if st.puts != 4 {
		t.Errorf("%d uploads of the database, want 4: the failed one is not tried again", st.puts)
	}
	// The saves that went through are deltas on no dump yet.
	saved := bs.objects(meta.DBPrefix)
	if len(saved) != 3 || !strings.HasPrefix(saved[0].Name, "db/0.0000000000000000.") {
		t.Fatalf("saves: %v", saved)
	}
	metaRaw := get(t, bs.backend(), meta.MetaName)
	want := unsavedName(metaRaw)
	if got := bs.kept(); !slices.Equal(got, []string{want}) {
		t.Errorf("kept %q, want %q", got, want)
	}
	parts := bs.objects(meta.PartPrefix)
	if len(parts) <= countParts(bs.saved()) {
		t.Fatalf("%d parts in the storage, %d saved: none uploaded since the last save", len(parts), countParts(bs.saved()))
	}

	// One kept for another storage or password is dropped.
	stale := filepath.Join(filepath.Dir(bs.cfg), unsavedName([]byte("another meta")))
	if err := os.WriteFile(stale, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := bs.mustBackup(BackupOptions{})
	if !strings.Contains(out, "Database from the local copy that an earlier backup could not upload") || !strings.Contains(out, "Continuing backup 1") {
		t.Errorf("continued backup:\n%s", out)
	}
	if strings.Contains(out, "stray objects deleted") {
		t.Errorf("the continued backup deleted parts:\n%s", out)
	}
	if !strings.Contains(bs.errs.String(), "dropping "+stale) {
		t.Errorf("stale copy not dropped:\n%s", bs.errs.String())
	}
	for _, p := range parts {
		if !slices.ContainsFunc(bs.objects(meta.PartPrefix), func(o storage.Object) bool { return o.Name == p.Name }) {
			t.Errorf("%s is gone", p.Name)
		}
	}
	if got := bs.kept(); !slices.Equal(got, []string{copyDB}) {
		t.Errorf("after a backup that went through: %q, want the copy alone", got)
	}
	if saved := bs.objects(meta.DBPrefix); len(saved) != 1 || saved[0].Name != "db/1" {
		t.Errorf("after a backup that went through: %v, want db/1 alone", saved)
	}
	bs.readsBack(1, content)
}

// The final upload failing keeps the database too, with the backup
// finished in it: the next backup is a new one, and nothing is lost.
func TestSaveFailsAtTheEnd(t *testing.T) {
	bs := newBackupSite(t)
	content := bs.writeFiles(4, 1)
	_, err := bs.backupFailingSave(&failingSave{failFrom: 1}, BackupOptions{})
	if !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "upload the database: ") || !strings.Contains(err.Error(), "the database is kept in") {
		t.Fatalf("backup with a failing final upload: %v", err)
	}
	if dumps := bs.objects(meta.DBPrefix); len(dumps) != 0 {
		t.Fatalf("dumps: %v", dumps)
	}
	if got, want := bs.kept(), []string{unsavedName(get(t, bs.backend(), meta.MetaName))}; !slices.Equal(got, want) {
		t.Errorf("kept %q, want %q", got, want)
	}
	out := bs.mustBackup(BackupOptions{})
	if !strings.Contains(out, "Database from the local copy that an earlier backup could not upload") || strings.Contains(out, "Continuing") {
		t.Errorf("backup after the failed one:\n%s", out)
	}
	d := bs.dump(2)
	if backups, err := d.Backups(); err != nil || len(backups) != 2 || backups[0].Finished == "" {
		t.Errorf("backups in db/2: %+v, %v; want 1 finished and 2", backups, err)
	}
	bs.readsBack(2, content)
}

// The phase of an upload of the database shows a failed attempt until
// the next bytes go, which they do once its part has landed.
func TestUploadProgress(t *testing.T) {
	var phase string
	p := &uploadProgress{r: strings.NewReader(strings.Repeat("x", 3000)), name: "db/7", start: time.Now(), phase: func(s string) { phase = s }}
	buf := make([]byte, 1000)
	if _, err := p.Read(buf); err != nil {
		t.Fatal(err)
	}
	if phase != "uploading db/7: 1.0 KB" {
		t.Errorf("phase %q", phase)
	}
	p.retried(storage.Retry{Request: "PUT s3://b/db/7", Part: 2, Attempt: 3, Of: 10, Why: "no answer from the server for 1m0s"})
	if want := "uploading db/7: 1.0 KB; part 2, attempt 3 of 10 failed: no answer from the server for 1m0s"; phase != want {
		t.Errorf("phase %q, want %q", phase, want)
	}
	p.last = time.Time{}
	if _, err := p.Read(buf); err != nil {
		t.Fatal(err)
	}
	if phase != "uploading db/7: 2.0 KB" {
		t.Errorf("phase after the next bytes: %q", phase)
	}
}

func TestMeasuredUploadSnapshot(t *testing.T) {
	model := newProgress()
	u := &uploadProgress{r: strings.NewReader("abcdef"), name: "db/1", total: 6, start: time.Now(), measured: model.uploadPhase}
	buf := make([]byte, 3)
	for _, want := range []float64{.5, 1} {
		if _, err := io.ReadFull(u, buf); err != nil {
			t.Fatal(err)
		}
		frame := model.read(time.Now())
		s := frame.snapshot()
		if !s.FractionKnown || s.Fraction != want || s.BytesTotal != 6 || s.ItemsTotal != 0 || !strings.Contains(s.Phase, "of 6 B") {
			t.Fatalf("upload snapshot: %+v", s)
		}
	}
}
