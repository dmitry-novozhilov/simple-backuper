package config

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

const sample = `{
    // Where the backups go.
    "storage": "~/store",
    "space_limit": "100G",
    "files": {
        "~":                         5,
        "~/.gnupg":                  50,
        "~/.cache":                  0,
        "~/.cache/keep":             7,
        "~/.mozilla/firefox/*/Cache": 0,
        "~/absent":                  3,
    },
}
`

// write puts a config into a fresh home directory and returns its path
// and the home.
func write(t *testing.T, text string) (path, home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	path = filepath.Join(home, "config")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path, home
}

func TestLoad(t *testing.T) {
	path, home := write(t, sample)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Storage != "~/store" || c.SpaceLimit != 100e9 || c.HasKeys || c.Uploads != DefaultUploads {
		t.Errorf("loaded %+v", c)
	}
	if len(c.Warnings) != 0 {
		t.Errorf("warnings: %q", c.Warnings)
	}
	if len(c.Rules) != 6 || c.Rules[0].Pattern != filepath.Join(home, ".mozilla/firefox/*/Cache") || c.Rules[5].Pattern != home {
		t.Errorf("rules: %+v", c.Rules)
	}
	for p, want := range map[string]int{
		"docs/a":                           5,
		".gnupg/key":                       50,
		".gnupg":                           50,
		".cache/x":                         0,
		".cache/keep/y":                    7,
		".mozilla/firefox/abc/Cache/f":     0,
		".mozilla/firefox/abc/Cache":       0,
		".mozilla/firefox/abc/places":      5,
		".mozilla/firefox/abc/def/Cache/z": 5,
		"/etc/passwd":                      0,
		"/":                                0,
	} {
		if !filepath.IsAbs(p) {
			p = filepath.Join(home, p)
		}
		if got := c.Priority(p); got != want {
			t.Errorf("Priority(%s) = %d, want %d", p, got, want)
		}
	}
	for _, d := range []string{".gnupg", ".cache/keep", ".mozilla/firefox/abc/Cache", "docs"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	roots, missing, err := c.Roots()
	wantRoots := []string{home, filepath.Join(home, ".cache/keep"), filepath.Join(home, ".gnupg")}
	if err != nil || !reflect.DeepEqual(roots, wantRoots) || !reflect.DeepEqual(missing, []string{filepath.Join(home, "absent")}) {
		t.Errorf("Roots: %v, missing %v, %v", roots, missing, err)
	}
}

func TestLoadErrors(t *testing.T) {
	for _, c := range []struct {
		text string
		want string
	}{
		{`{"storage": "/s",`, "config"},
		{`{"storag": "/s"}`, `unknown field "storag"`},
		{`{"space_limit": "1G"}`, "storage is not set"},
		{`{"storage": "/s", "space_limit": "100X"}`, `size "100X"`},
		{`{"storage": "/s", "uploads": 0}`, "uploads 0, want 1 or more"},
		{`{"storage": "/s", "uploads": "4"}`, "uploads"},
		{`{"storage": "/s", "files": {"/x": -1}}`, `priority -1 for "/x"`},
		{`{"storage": "/s", "files": {"docs": 1}}`, `"docs" is not absolute`},
		{`{"storage": "/s", "files": {"/d[": 1}}`, `pattern "/d["`},
		{`{"storage": "/s", "files": {"/a/**/d[": 1}}`, `pattern "/a/**/d["`},
		{`{"storage": "/s", "enc_pub": "AA=="}`, "1 of 3"},
		{`{"storage": "/s", "enc_pub": "AA==", "sign_seed": "AA==", "hk": "AA=="}`, "enc_pub: 1 bytes, want 32"},
		{`{"storage": "/s", "enc_pub": "!!", "sign_seed": "AA==", "hk": "AA=="}`, `enc_pub "!!"`},
	} {
		path, _ := write(t, c.text)
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.text, err, c.want)
		}
	}
	if _, err := Load(filepath.Join(t.TempDir(), "none")); err == nil || !strings.Contains(err.Error(), "none") {
		t.Errorf("missing file: %v", err)
	}
}

func TestRecursiveRoots(t *testing.T) {
	path, home := write(t, `{
		"storage": "/s",
		"files": {
			"~/a/**/**/myfile": 5,
			"~/a/b/myfile": 10,
			"~/a/**/absent": 1,
			"~/a/**/neighbour": 0,
			"~/other/**": 3
		}
	}`)
	for _, rel := range []string{
		"a/myfile", "a/b/myfile", "a/b/c/myfile", "a/b/c/neighbour",
		"other/deep/file", "outside/folder/myfile",
	} {
		name := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"a/link": "outside", "a/b/loop": "a"} {
		if err := os.Symlink(filepath.Join(home, target), filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	roots, missing, err := c.Roots()
	wantRoots := []string{
		filepath.Join(home, "a/b/c/myfile"),
		filepath.Join(home, "a/b/myfile"),
		filepath.Join(home, "a/myfile"),
		filepath.Join(home, "other"),
	}
	wantMissing := []string{filepath.Join(home, "a/**/absent")}
	if err != nil || !reflect.DeepEqual(roots, wantRoots) || !reflect.DeepEqual(missing, wantMissing) {
		t.Fatalf("Roots: %v, missing %v, %v; want %v, missing %v", roots, missing, err, wantRoots, wantMissing)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := c.RootsContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RootsContext with canceled context: %v", err)
	}
}

func TestLoadUploads(t *testing.T) {
	path, _ := write(t, `{"storage": "/s", "uploads": 3}`)
	c, err := Load(path)
	if err != nil || c.Uploads != 3 {
		t.Errorf("uploads: %+v, %v", c, err)
	}
}

func TestParseSize(t *testing.T) {
	for s, want := range map[string]int64{"": 0, "0": 0, "12345": 12345, "7k": 7000, "7K": 7000, "3M": 3e6, "100G": 100e9, "2T": 2e12, " 5 G ": 5e9} {
		if got, err := ParseSize(s); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", s, got, err, want)
		}
	}
	for _, s := range []string{"G", "-1", "1.5G", "1GB", "x"} {
		if _, err := ParseSize(s); err == nil {
			t.Errorf("ParseSize(%q) succeeded", s)
		}
	}
}

func TestWriteKeys(t *testing.T) {
	path, _ := write(t, sample)
	enc, seed, hk := [32]byte{1}, [32]byte{2}, [32]byte{3}
	if err := WriteKeys(path, enc, seed, hk); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("// Where the backups go.")) || !bytes.Contains(raw, []byte(`"~/.gnupg":                  50,`)) {
		t.Errorf("comments or layout lost:\n%s", raw)
	}
	// Each key sits on its own line, indented like the rest, and the
	// trailing comma of the sample is kept.
	want := "    },\n    \"enc_pub\": \"" + base64.StdEncoding.EncodeToString(enc[:]) + "\",\n    \"sign_seed\": \"" +
		base64.StdEncoding.EncodeToString(seed[:]) + "\",\n    \"hk\": \"" + base64.StdEncoding.EncodeToString(hk[:]) + "\",\n}\n"
	if !bytes.HasSuffix(raw, []byte(want)) {
		t.Errorf("keys are not laid out as members:\n%s", raw)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %o, want 600", info.Mode().Perm())
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !c.HasKeys || c.EncPub != enc || c.SignSeed != seed || c.HK != hk {
		t.Errorf("keys after write: %+v", c)
	}
	// Writing again replaces them.
	if err := WriteKeys(path, hk, enc, seed); err != nil {
		t.Fatal(err)
	}
	if c, err := Load(path); err != nil || c.EncPub != hk || c.SignSeed != enc || c.HK != seed {
		t.Errorf("keys after second write: %+v, %v", c, err)
	}
	if raw, _ := os.ReadFile(path); bytes.Count(raw, []byte(`"hk"`)) != 1 {
		t.Errorf("second write did not replace in place:\n%s", raw)
	}
	// A one-line file without a trailing comma gets the default indent
	// and no trailing comma.
	path, _ = write(t, `{"storage": "~/s", "files": {"~": 1}}`)
	if err := WriteKeys(path, enc, seed, hk); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path)
	if want := `{"storage": "~/s", "files": {"~": 1},` + "\n    \"enc_pub\": "; !bytes.HasPrefix(raw, []byte(want)) || !bytes.HasSuffix(raw, []byte("\"\n}")) {
		t.Errorf("one-line file after write:\n%s", raw)
	}
	path, _ = write(t, `[1]`)
	if err := WriteKeys(path, enc, seed, hk); err == nil || !strings.Contains(err.Error(), "want an object") {
		t.Errorf("WriteKeys on an array: %v", err)
	}
	if err := WriteKeys(filepath.Join(t.TempDir(), "none"), enc, seed, hk); err == nil {
		t.Error("WriteKeys on a missing file succeeded")
	}
}

func TestOpenStorage(t *testing.T) {
	path, home := write(t, sample)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.OpenStorage()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.(*storage.Local); !ok {
		t.Fatalf("storage is %T", b)
	}
	if err := b.Put(context.Background(), "meta", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "store", "meta")); err != nil {
		t.Errorf("object not under ~/store: %v", err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	for _, cs := range []struct {
		storage, want string
	}{
		{"s3://", "no bucket"},
		{"s3://bucket/x", "no credentials"},
		{"ftp://host/x", `"ftp://host/x"`},
		{"relative/dir", `"relative/dir"`},
	} {
		c.Storage = cs.storage
		if _, err := c.OpenStorage(); err == nil || !strings.Contains(err.Error(), cs.want) {
			t.Errorf("%s: %v, want %q", cs.storage, err, cs.want)
		}
	}
	c.Storage = "s3://bucket/pre/fix"
	c.S3 = S3{Endpoint: "http://127.0.0.1:9000", AccessKey: "k", SecretKey: "s"}
	if b, err := c.OpenStorage(); err != nil {
		t.Errorf("s3 from config: %v", err)
	} else if _, ok := b.(*storage.S3); !ok {
		t.Errorf("storage is %T", b)
	}
	c.S3 = S3{}
	t.Setenv("AWS_ACCESS_KEY_ID", "k")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s")
	if _, err := c.OpenStorage(); err != nil {
		t.Errorf("s3 from the environment: %v", err)
	}
	c.Storage = "file://" + filepath.Join(home, "other")
	if b, err := c.OpenStorage(); err != nil {
		t.Errorf("file URL: %v", err)
	} else if _, ok := b.(*storage.Local); !ok {
		t.Errorf("storage is %T", b)
	}
}

func TestReplica(t *testing.T) {
	path, _ := write(t, `{"storage": "/s", "s3": {"access_key": "a", "secret_key": "b"}, "replica": {"storage": "s3://b/p", "space_limit": "2G"}}`)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Replica.Storage != "s3://b/p" || c.Replica.SpaceLimit != 2e9 || c.Replica.S3.AccessKey != "a" {
		t.Errorf("replica: %+v", c.Replica)
	}
	path, _ = write(t, `{"storage": "/s", "replica": {"storage": "/r", "s3": {"endpoint": "e"}}}`)
	if c, err := Load(path); err != nil || c.Replica.S3.Endpoint != "e" || c.Replica.SpaceLimit != 0 {
		t.Errorf("replica with its own s3: %+v, %v", c.Replica, err)
	}
	path, _ = write(t, `{"storage": "/s"}`)
	if c, err := Load(path); err != nil || c.Replica.Storage != "" {
		t.Errorf("no replica: %+v, %v", c.Replica, err)
	}
	path, _ = write(t, `{"storage": "/s", "replica": {"space_limit": "x"}}`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "replica.space_limit") {
		t.Errorf("bad replica limit: %v", err)
	}
	if st, err := OpenStorageSpec("s3://b/p", S3{}); err == nil || !strings.Contains(err.Error(), "no credentials") {
		t.Errorf("OpenStorageSpec without credentials: %v, %v", st, err)
	}
}

// TestObsoleteCompression: the compression section of older configs is
// a warning, not an error.
func TestObsoleteCompression(t *testing.T) {
	path, _ := write(t, `{"storage": "/s", "compression": {"default": 8, "jpg": 0}}`)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "config "+path+": the compression section is no longer used") {
		t.Errorf("warnings: %q", c.Warnings)
	}
}
