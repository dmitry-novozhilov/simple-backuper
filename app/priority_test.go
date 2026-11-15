package app

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

// addRule puts a rule in front of the files section of the config.
func (bs *bsite) addRule(rule string) {
	bs.t.Helper()
	raw, err := os.ReadFile(bs.cfg)
	if err != nil {
		bs.t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"files": {`)) {
		bs.t.Fatalf("no files section in the config:\n%s", raw)
	}
	raw = bytes.Replace(raw, []byte(`"files": {`), []byte(`"files": {`+rule+`, `), 1)
	if err := os.WriteFile(bs.cfg, raw, 0o600); err != nil {
		bs.t.Fatal(err)
	}
}

// TestRefreshPriorities: a directory the config stops covering keeps its
// versions, but with priority 0 they are the first to go for space, ahead
// of the old version of a file that is still covered and weighs more.
func TestRefreshPriorities(t *testing.T) {
	bs := newBackupSite(t)
	bs.write("keep.bin", randomBytes(10, 200<<10))
	bs.write("old/x.bin", randomBytes(11, 100<<10))
	bs.mustBackup(BackupOptions{})
	bs.write("keep.bin", randomBytes(12, 200<<10))
	out := bs.mustBackup(BackupOptions{})
	if strings.Contains(out, "Priorities from the config changed") {
		t.Errorf("priorities changed with the same config:\n%s", out)
	}

	// Without the refresh the queue would take keep.bin v1 first: the
	// same priority 5 as old/x.bin, and twice the size and the age.
	bs.addRule(`"` + filepath.Join(bs.data, "old") + `": 0`)
	bs.write("new.bin", randomBytes(13, 100<<10))
	d := bs.dump(2)
	used, err := d.PartsSize()
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range bs.objects(meta.DBPrefix) {
		used += o.Size
	}
	bs.setLimit(used + 20<<10)
	prog := newProgress()
	var phases []string
	prog.onPhase = func(p string) { phases = append(phases, p) }
	out = bs.mustBackup(BackupOptions{prog: prog})
	// The display says what goes on, with the paths counted.
	for _, want := range []string{`^updating priorities from the config: reading the paths$`,
		`^updating priorities from the config: 0 of \d+ paths$`, `^updating priorities from the config: writing 2 changed$`,
		`^ordering the versions for deletion under the space limit$`, `^ordering the parts for replicas$`} {
		if !slices.ContainsFunc(phases, regexp.MustCompile(want).MatchString) {
			t.Errorf("no phase like %q among %q", want, phases)
		}
	}
	if texts := said(prog, evDeleted); !anySaid(texts, `/old/x\.bin: version of backups 1-2 deleted for space, .* freed$`) {
		t.Errorf("no event of the deletion for space among %q", texts)
	}
	if !strings.Contains(out, "Priorities from the config changed for 2 paths") || !strings.Contains(out, "Deleted for space: 1 versions") {
		t.Errorf("summary:\n%s", out)
	}
	d = bs.dump(3)
	bs.consistent(d)
	tree := bs.tree(d)
	for _, path := range []string{"old", "old/x.bin"} {
		if p := tree[path].Priority; p != 0 {
			t.Errorf("%s: priority %d, want 0", path, p)
		}
	}
	if vs := tree["old/x.bin"].versions; len(vs) != 0 {
		t.Errorf("old/x.bin versions, want none: %+v", vs)
	}
	vs := tree["keep.bin"].versions
	if len(vs) != 2 || tree["keep.bin"].Priority != 5 {
		t.Fatalf("keep.bin: priority %d, versions %+v", tree["keep.bin"].Priority, vs)
	}
	if got := bs.readBack(d, vs[0]); !bytes.Equal(got, randomBytes(10, 200<<10)) {
		t.Error("keep.bin v1 reads back wrong")
	}

	// Covered again, the directory gets its priority back, before the walk
	// reaches it.
	raw, err := os.ReadFile(bs.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bs.cfg, bytes.Replace(raw, []byte(`"`+filepath.Join(bs.data, "old")+`": 0, `), nil, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	bs.setLimit(0)
	out = bs.mustBackup(BackupOptions{})
	if !strings.Contains(out, "Priorities from the config changed for 2 paths") {
		t.Errorf("summary:\n%s", out)
	}
	if p := bs.tree(bs.dump(4))["old"].Priority; p != 5 {
		t.Errorf("old: priority %d, want 5", p)
	}
}
