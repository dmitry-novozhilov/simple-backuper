package app

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

// TestS3Env runs the commands against the S3 server of SB_TEST_S3_*: two
// backups with a split in between, a restore, a deep check and a
// replication to a directory. Skipped without the variables;
// scripts/test-s3.sh runs it on Garage and RustFS.
func TestS3Env(t *testing.T) {
	bs := backupSite(t, newS3Site(t))
	packing(t, 64<<10, 1<<30) // small files in a pack, read by ranges
	big := randomBytes(1, 300<<10)
	bs.write("big.bin", big)
	bs.write("text.txt", bytes.Repeat([]byte("line\n"), 2000))
	bs.write("small.bin", randomBytes(2, 20<<10))
	if err := os.Symlink("big.bin", filepath.Join(bs.data, "link")); err != nil {
		t.Fatal(err)
	}
	out := bs.mustBackup(BackupOptions{Name: "one"})
	if !strings.Contains(out, "3 files, 1 directories, 1 symlinks; 5 new versions") {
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

	// Strays are found wherever they are, each once, by the listings of
	// the prefixes of parts and those by directories.
	st := bs.backend()
	for _, name := range []string{"parts/junk", "parts/0junk", "parts/zz/y", "other/x", "junk"} {
		if err := st.Put(context.Background(), name, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}
	}
	out, err = bs.run(bs.cfg, func(ctx context.Context, env *Env) error { return Check(ctx, env, CheckOptions{}) })
	if err == nil || !strings.Contains(out, "stray object: 5") {
		t.Errorf("check with strays: %v\n%s", err, out)
	}
}

// init creates a bucket that does not exist; one that the key may not
// create gives the server's reason and what to do.
func TestInitMakesBucket(t *testing.T) {
	fake := gofakes3.New(s3mem.New(), gofakes3.WithLogger(gofakes3.DiscardLog())).Server()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.TrimSuffix(r.URL.Path, "/") == "/refused" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Key is not allowed to create buckets</Message></Error>`)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	site := func(bucket string) *site {
		return &site{t: t, dir: t.TempDir(), storage: "s3://" + bucket + "/laptop",
			s3: &config.S3{Endpoint: u.Host, Region: "us-east-1", AccessKey: "GKtest", SecretKey: "secret", Insecure: true}}
	}
	s := site("fresh")
	cfg := s.config("config")
	if err := Init(context.Background(), s.env(cfg, testPassword, testPassword)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.out.String(), "Created the bucket of s3://fresh/laptop") {
		t.Errorf("output:\n%s", s.out.String())
	}
	if o, err := s.backend().List(context.Background(), meta.MetaName); err != nil || len(o) != 1 {
		t.Errorf("meta in the new bucket: %v, %v", o, err)
	}
	s = site("refused")
	err = Init(context.Background(), s.env(s.config("config")))
	for _, want := range []string{"Key is not allowed to create buckets", "GKtest", "create this one on the server"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("init where the bucket may not be created: %v, want it to mention %q", err, want)
		}
	}
}
