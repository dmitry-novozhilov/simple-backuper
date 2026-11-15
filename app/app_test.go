package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// cheapKDF keeps the tests fast: 64 KiB and one pass instead of a
// gigabyte and three.
func cheapKDF() crypt.KDFParams {
	p := crypt.KDFParams{Salt: make([]byte, crypt.SaltLen), Memory: 64, Time: 1, Threads: 1}
	rand.Read(p.Salt)
	return p
}

// site is a storage with a config file pointing at it: a directory, or
// an S3 prefix on the server SB_TEST_S3_* names.
type site struct {
	t       *testing.T
	dir     string
	storage string     // a directory, or s3://bucket/prefix with s3 set
	s3      *config.S3 // how to reach the S3 server, nil for a directory
	out     bytes.Buffer
	zmin    int64 // Env.zmin of the commands
}

func newSite(t *testing.T) *site {
	t.Helper()
	dir := t.TempDir()
	return &site{t: t, dir: dir, storage: filepath.Join(dir, "storage")}
}

// newS3Site is a site on the S3 server of SB_TEST_S3_*, under a fresh
// prefix that is emptied at the end; without the variables the test is
// skipped. scripts/test-s3.sh sets them for Garage and RustFS.
func newS3Site(t *testing.T) *site {
	t.Helper()
	endpoint := os.Getenv("SB_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("SB_TEST_S3_ENDPOINT is not set")
	}
	s := &site{t: t, dir: t.TempDir(),
		storage: fmt.Sprintf("s3://%s/simple-backuper-test-%d", os.Getenv("SB_TEST_S3_BUCKET"), time.Now().UnixNano()),
		s3: &config.S3{Endpoint: endpoint, Region: os.Getenv("SB_TEST_S3_REGION"), AccessKey: os.Getenv("SB_TEST_S3_ACCESS"),
			SecretKey: os.Getenv("SB_TEST_S3_SECRET"), Insecure: os.Getenv("SB_TEST_S3_INSECURE") == "1"}}
	t.Cleanup(func() {
		ctx := context.Background()
		st := s.backend()
		objs, err := st.List(ctx, "")
		if err != nil {
			t.Error(err)
		}
		for _, o := range objs {
			if err := st.Delete(ctx, o.Name); err != nil {
				t.Error(err)
			}
		}
	})
	return s
}

// storageJSON is the storage and, for S3, the s3 member of a config.
func (s *site) storageJSON() string {
	text := `"storage": "` + s.storage + `",`
	if s.s3 != nil {
		text += fmt.Sprintf(`
  "s3": {"endpoint": %q, "region": %q, "access_key": %q, "secret_key": %q, "insecure": %v},`,
			s.s3.Endpoint, s.s3.Region, s.s3.AccessKey, s.s3.SecretKey, s.s3.Insecure)
	}
	return text
}

// config writes a fresh config file with the given name and returns its
// path. The file carries a comment, which WriteKeys must keep.
func (s *site) config(name string) string {
	s.t.Helper()
	path := filepath.Join(s.dir, name)
	text := "{\n  // host config\n  " + s.storageJSON() + "\n  \"files\": {\"" + s.dir + "\": 5},\n}\n"
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		s.t.Fatal(err)
	}
	return path
}

// env returns an Env answering password prompts with the given strings
// in order.
func (s *site) env(cfg string, passwords ...string) *Env {
	return &Env{
		ConfigPath: cfg,
		Stdout:     &s.out,
		KDF:        cheapKDF,
		zmin:       s.zmin,
		Password: func(prompt string) ([]byte, error) {
			if len(passwords) == 0 {
				s.t.Fatalf("unexpected password prompt %q", prompt)
			}
			p := passwords[0]
			passwords = passwords[1:]
			return []byte(p), nil
		},
	}
}

func (s *site) backend() storage.Backend {
	s.t.Helper()
	var st storage.Backend
	var err error
	if s.s3 != nil {
		st, err = config.OpenStorageSpec(s.storage, *s.s3)
	} else {
		st, err = storage.OpenLocal(s.storage)
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return st
}

func (s *site) keys(cfg string) *config.Config {
	s.t.Helper()
	c, err := config.Load(cfg)
	if err != nil {
		s.t.Fatal(err)
	}
	return c
}

func wantErr(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one mentioning %q", substr)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("error %q does not mention %q", err, substr)
	}
}

func TestInitConnect(t *testing.T) {
	ctx := context.Background()
	s := newSite(t)
	cfg1 := s.config("config1")
	if err := Init(ctx, s.env(cfg1, "secret", "secret")); err != nil {
		t.Fatal(err)
	}
	c1 := s.keys(cfg1)
	if !c1.HasKeys {
		t.Fatal("init left no keys in the config")
	}
	raw, _ := os.ReadFile(cfg1)
	if !strings.Contains(string(raw), "// host config") {
		t.Fatalf("init lost the comment:\n%s", raw)
	}
	if info, _ := os.Stat(cfg1); info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode %v, want 0600", info.Mode().Perm())
	}
	if !strings.Contains(s.out.String(), "is initialized") {
		t.Fatalf("output %q", s.out.String())
	}

	// What init wrote is a valid meta signed by the derived key and
	// sealing the host key of the config.
	data, err := readSmall(ctx, s.backend(), meta.MetaName)
	if err != nil {
		t.Fatal(err)
	}
	m, err := meta.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Verify(crypt.NewSigner(c1.SignSeed).Public()); err != nil {
		t.Fatal(err)
	}
	secrets, err := crypt.Derive([]byte("secret"), m.KDF)
	if err != nil {
		t.Fatal(err)
	}
	if secrets.EncPub != c1.EncPub || secrets.SignSeed != c1.SignSeed {
		t.Fatal("the keys in the config are not the ones derived from the password")
	}
	hk, err := secrets.Open(m.HKSealed)
	if err != nil {
		t.Fatal(err)
	}
	if [32]byte(hk) != c1.HK {
		t.Fatal("hk_sealed in meta is not the hk of the config")
	}
	if objs, _ := s.backend().List(ctx, ""); len(objs) != 1 || objs[0].Name != meta.MetaName {
		t.Fatalf("storage holds %v, want only %s", objs, meta.MetaName)
	}

	// A second host connects with the password and ends up with the
	// same keys.
	cfg2 := s.config("config2")
	if err := Connect(ctx, s.env(cfg2, "secret")); err != nil {
		t.Fatal(err)
	}
	c2 := s.keys(cfg2)
	if c2.EncPub != c1.EncPub || c2.SignSeed != c1.SignSeed || c2.HK != c1.HK {
		t.Fatal("connect wrote keys that differ from init's")
	}
	if !strings.Contains(s.out.String(), "Connected to") {
		t.Fatalf("output %q", s.out.String())
	}

	// The wrong password fails before anything is written.
	cfg3 := s.config("config3")
	wantErr(t, Connect(ctx, s.env(cfg3, "Secret")), "wrong password")
	if s.keys(cfg3).HasKeys {
		t.Fatal("connect with the wrong password wrote keys")
	}
}

func TestInitRefusals(t *testing.T) {
	ctx := context.Background()
	s := newSite(t)
	cfg := s.config("config")

	wantErr(t, Init(ctx, s.env(cfg, "a", "b")), "passwords differ")
	wantErr(t, Init(ctx, s.env(cfg, "", "")), "empty password")
	if objs, _ := s.backend().List(ctx, ""); len(objs) != 0 {
		t.Fatalf("a refused init wrote %v", objs)
	}
	if s.keys(cfg).HasKeys {
		t.Fatal("a refused init wrote keys")
	}

	st := s.backend()
	if err := st.Put(ctx, "parts/stray", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	wantErr(t, Init(ctx, s.env(cfg)), "not empty: 1 objects, the first is parts/stray")
	if err := st.Delete(ctx, "parts/stray"); err != nil {
		t.Fatal(err)
	}

	if err := Init(ctx, s.env(cfg, "secret", "secret")); err != nil {
		t.Fatal(err)
	}
	wantErr(t, Init(ctx, s.env(cfg)), "already holds keys")
	wantErr(t, Connect(ctx, s.env(cfg)), "already holds keys")

	// A storage with a meta is not empty either.
	wantErr(t, Init(ctx, s.env(s.config("other"))), "not empty: 1 objects, the first is meta")
}

func TestConnectRefusals(t *testing.T) {
	ctx := context.Background()
	s := newSite(t)
	cfg := s.config("config")
	wantErr(t, Connect(ctx, s.env(cfg)), "has no meta")

	st := s.backend()
	if err := st.Put(ctx, meta.MetaName, strings.NewReader("not a meta at all"), -1); err != nil {
		t.Fatal(err)
	}
	wantErr(t, Connect(ctx, s.env(cfg)), "shorter than a signature")

	// A meta signed by someone else's password: the password derives a
	// different key, so the signature fails before hk is touched.
	if err := Init(ctx, s.env(cfg, "secret", "secret")); err == nil {
		t.Fatal("init on a storage with a stray meta succeeded")
	}
	if err := st.Delete(ctx, meta.MetaName); err != nil {
		t.Fatal(err)
	}
	if err := Init(ctx, s.env(cfg, "secret", "secret")); err != nil {
		t.Fatal(err)
	}
	wantErr(t, Connect(ctx, s.env(s.config("other"), "")), "empty password")
	wantErr(t, Connect(ctx, s.env(s.config("other"), "wrong")), "wrong password")

	// An oversized object is refused before parsing.
	big := bytes.Repeat([]byte("x"), maxSmall+1)
	if err := st.Put(ctx, meta.MetaName, bytes.NewReader(big), int64(len(big))); err != nil {
		t.Fatal(err)
	}
	wantErr(t, Connect(ctx, s.env(s.config("other"))), "longer than")
}
