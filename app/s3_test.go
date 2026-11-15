package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestS3Env runs the commands against the S3 server of SB_TEST_S3_*: two
// backups with a split in between, a restore, a deep check and a
// replication to a directory. Skipped without the variables;
// scripts/test-s3.sh runs it on Garage and RustFS.
func TestS3Env(t *testing.T) {
	bs := backupSite(t, newS3Site(t))
	big := randomBytes(1, 300<<10)
	bs.write("big.bin", big)
	bs.write("text.txt", bytes.Repeat([]byte("line\n"), 2000))
	if err := os.Symlink("big.bin", filepath.Join(bs.data, "link")); err != nil {
		t.Fatal(err)
	}
	out := bs.mustBackup(BackupOptions{Name: "one"})
	if !strings.Contains(out, "2 files, 1 directories, 1 symlinks; 4 new versions") {
		t.Errorf("first backup:\n%s", out)
	}

	// A byte in the middle: the part is split on the server, or through
	// the client with a warning, and a copy reuses every part.
	time.Sleep(10 * time.Millisecond)
	big2 := append([]byte(nil), big...)
	big2[150<<10] ^= 1
	bs.write("big.bin", big2)
	bs.write("copy.bin", big2)
	out = bs.mustBackup(BackupOptions{Verbose: true})
	if !strings.Contains(out, "big.bin: stored in 3 parts: 1 new, 2 reused, 2 splits") || !strings.Contains(out, "copy.bin: stored in 3 parts: 0 new, 3 reused, 0 splits") {
		t.Errorf("second backup:\n%s", out)
	}
	if w := bs.errs.String(); w != "" {
		t.Logf("warnings of the second backup:\n%s", w)
	}

	to := filepath.Join(bs.dir, "restored")
	bs.mustRestore(RestoreOptions{Path: bs.data, To: to, Write: true})
	sameTree(t, bs.data, to)
	sameTree(t, to, bs.data)

	out, err := bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Check(ctx, env, CheckOptions{Deep: true}) })
	if err != nil || !strings.Contains(out, "No problems found") {
		t.Errorf("deep check: %v\n%s", err, out)
	}

	replica := filepath.Join(bs.dir, "replica")
	out, err = bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Replicate(ctx, env, ReplicateOptions{To: replica}) })
	if err != nil || strings.Contains(out, "leaves out") {
		t.Errorf("replicate: %v\n%s", err, out)
	}
	rcfg := filepath.Join(bs.dir, "replica-config")
	raw, _ := os.ReadFile(bs.cfg)
	raw = bytes.Replace(raw, []byte(`"storage": "`+bs.storage+`"`), []byte(`"storage": "`+replica+`"`), 1)
	if err := os.WriteFile(rcfg, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = bs.run(rcfg, func(ctx context.Context, env *Env) error { return Check(ctx, env, CheckOptions{Deep: true}) })
	if err != nil || !strings.Contains(out, "No problems found") {
		t.Errorf("deep check of the replica: %v\n%s", err, out)
	}
}
