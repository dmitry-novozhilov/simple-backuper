// Package config is the host's configuration file (spec, section 11):
// JSON with comments and trailing commas, by default at
// ~/.simple-backuper/config. The user writes it; init and connect add the
// keys to it.
package config

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/internal/fileglob"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
	"github.com/tailscale/hujson"
)

// S3 is the "s3" section: how to reach the service named by storage.
type S3 struct {
	Endpoint  string `json:"endpoint"`   // host[:port] or URL; AWS_ENDPOINT_URL, then s3.amazonaws.com
	Region    string `json:"region"`     // may be empty
	AccessKey string `json:"access_key"` // AWS_ACCESS_KEY_ID if empty
	SecretKey string `json:"secret_key"` // AWS_SECRET_ACCESS_KEY if empty
	Insecure  bool   `json:"insecure"`   // plain HTTP, for local test servers
}

// replica is the "replica" section: where replicate copies to.
type replica struct {
	Storage    string `json:"storage"`
	S3         S3     `json:"s3"` // the main "s3" section when empty
	SpaceLimit string `json:"space_limit"`
}

// file is the shape of the JSON.
type file struct {
	Storage     string          `json:"storage"`
	S3          S3              `json:"s3"`
	SpaceLimit  string          `json:"space_limit"`
	Uploads     *int            `json:"uploads"`
	Compression json.RawMessage `json:"compression"` // gone: see Config.Warnings
	Files       map[string]int  `json:"files"`
	Replica     replica         `json:"replica"`
	EncPub      string          `json:"enc_pub"`
	SignSeed    string          `json:"sign_seed"`
	HK          string          `json:"hk"`
}

// Replica is the destination of replicate.
type Replica struct {
	Storage    string // as Config.Storage; empty if none is configured
	S3         S3
	SpaceLimit int64 // bytes, 0 for no limit
}

// Rule gives a priority to the paths matching a glob or lying under one.
type Rule struct {
	Source   string // pattern as written in files
	Pattern  string // absolute, with ~ expanded
	Priority int    // 0 excludes
}

// Config is a loaded configuration.
type Config struct {
	Path       string
	Storage    string // as written: s3://bucket/prefix or a directory
	S3         S3
	SpaceLimit int64  // bytes, 0 for no limit
	Uploads    int    // new parts going up to the storage at once
	Rules      []Rule // longest pattern first
	Replica    Replica
	HasKeys    bool // EncPub, SignSeed and HK are set
	EncPub     [32]byte
	SignSeed   [32]byte
	HK         [32]byte
	// Warnings are about the config, for the commands to print: fields
	// that are no longer used.
	Warnings []string
}

// DefaultUploads is how many new parts go up at once when the config does
// not say: enough to hide the latency of a request to a remote server
// behind the others.
const DefaultUploads = 8

// DefaultPath is ~/.simple-backuper/config.
func DefaultPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".simple-backuper", "config")
}

// Load reads and checks a configuration file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("config: %w"), err)
	}
	return decode(path, raw)
}

func decode(path string, raw []byte) (*Config, error) {
	std, err := hujson.Standardize(raw)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("config %s: %w"), path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(std))
	dec.DisallowUnknownFields()
	var f file
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf(i18n.T("config %s: %w"), path, err)
	}
	c := &Config{Path: path, Storage: f.Storage, S3: f.S3, Uploads: DefaultUploads}
	if f.Storage == "" {
		return nil, fmt.Errorf(i18n.T("config %s: storage is not set"), path)
	}
	if f.Uploads != nil {
		if *f.Uploads < 1 {
			return nil, fmt.Errorf(i18n.T("config %s: uploads %d, want 1 or more"), path, *f.Uploads)
		}
		c.Uploads = *f.Uploads
	}
	if c.SpaceLimit, err = ParseSize(f.SpaceLimit); err != nil {
		return nil, fmt.Errorf(i18n.T("config %s: space_limit: %w"), path, err)
	}
	c.Replica = Replica{Storage: f.Replica.Storage, S3: f.Replica.S3}
	if c.Replica.S3 == (S3{}) {
		c.Replica.S3 = f.S3
	}
	if c.Replica.SpaceLimit, err = ParseSize(f.Replica.SpaceLimit); err != nil {
		return nil, fmt.Errorf(i18n.T("config %s: replica.space_limit: %w"), path, err)
	}
	if f.Compression != nil {
		// Not an error: a backup run by cron should not stop on it.
		c.Warnings = append(c.Warnings, fmt.Sprintf(i18n.T("config %s: the compression section is no longer used, the compression is chosen from the data; remove it"), path))
	}
	for pattern, priority := range f.Files {
		if priority < 0 {
			return nil, fmt.Errorf(i18n.T("config %s: priority %d for %q, want 0 or more"), path, priority, pattern)
		}
		abs, err := expand(pattern)
		if err != nil {
			return nil, fmt.Errorf(i18n.T("config %s: files: %w"), path, err)
		}
		if err := fileglob.Validate(abs); err != nil {
			return nil, fmt.Errorf(i18n.T("config %s: files pattern %q: %w"), path, pattern, err)
		}
		c.Rules = append(c.Rules, Rule{Pattern: abs, Priority: priority, Source: pattern})
	}
	sort.Slice(c.Rules, func(i, j int) bool {
		a, b := c.Rules[i].Pattern, c.Rules[j].Pattern
		if a == b {
			return c.Rules[i].Source < c.Rules[j].Source
		}
		return len(a) > len(b) || len(a) == len(b) && a < b
	})
	if err := c.loadKeys(f); err != nil {
		return nil, fmt.Errorf(i18n.T("config %s: %w"), path, err)
	}
	return c, nil
}

func (c *Config) loadKeys(f file) error {
	set := 0
	for _, k := range []string{f.EncPub, f.SignSeed, f.HK} {
		if k != "" {
			set++
		}
	}
	switch set {
	case 0:
		return nil
	case 3:
	default:
		return fmt.Errorf(i18n.T("enc_pub, sign_seed and hk must be set together, %d of 3 are"), set)
	}
	for _, k := range []struct {
		name  string
		value string
		dst   *[32]byte
	}{{"enc_pub", f.EncPub, &c.EncPub}, {"sign_seed", f.SignSeed, &c.SignSeed}, {"hk", f.HK, &c.HK}} {
		b, err := base64.StdEncoding.DecodeString(k.value)
		if err != nil {
			return fmt.Errorf("%s %q: %w", k.name, k.value, err)
		}
		if len(b) != 32 {
			return fmt.Errorf(i18n.T("%s: %d bytes, want 32"), k.name, len(b))
		}
		copy(k.dst[:], b)
	}
	c.HasKeys = true
	return nil
}

// expand makes a pattern absolute, replacing a leading ~ with the home
// directory.
func expand(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = home + p[1:]
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf(i18n.T("path %q is not absolute"), p)
	}
	return filepath.Clean(p), nil
}

// ParseSize parses "100G": a number with an optional K, M, G or T, in
// powers of 1000 as in the Perl version. Empty means 0.
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	mult := int64(1)
	switch strings.ToUpper(s[len(s)-1:]) {
	case "K":
		mult = 1e3
	case "M":
		mult = 1e6
	case "G":
		mult = 1e9
	case "T":
		mult = 1e12
	}
	digits := s
	if mult > 1 {
		digits = strings.TrimSpace(s[:len(s)-1])
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf(i18n.T("size %q: want a number with an optional K, M, G or T"), s)
	}
	return n * mult, nil
}

// Priority is the priority of a path: that of the longest rule whose
// pattern matches the path or one of its ancestors, 0 when none does.
func (c *Config) Priority(path string) int {
	r, _ := c.Match(path)
	return r.Priority
}

// Match identifies the rule supplying the effective priority, including exclusions.
func (c *Config) Match(path string) (Rule, bool) {
	for _, r := range c.Rules {
		if fileglob.MatchAncestor(r.Pattern, path) {
			return r, true
		}
	}
	return Rule{}, false
}

// Roots returns the paths the backup walks from: the patterns with a
// positive priority, expanded against the file system, sorted and without
// duplicates. Patterns that match nothing come back as missing.
func (c *Config) Roots() (roots, missing []string, err error) {
	return c.RootsContext(context.Background())
}

// RootsContext is like Roots, with cancellation during recursive expansion.
func (c *Config) RootsContext(ctx context.Context) (roots, missing []string, err error) {
	seen := map[string]bool{}
	add := func(path string) {
		if !seen[path] {
			seen[path] = true
			roots = append(roots, path)
		}
	}
	for _, r := range c.Rules {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if r.Priority == 0 {
			continue
		}
		if fileglob.Recursive(r.Pattern) {
			matched := false
			err := fileglob.Walk(ctx, r.Pattern, func(path string, _ os.FileInfo, err error) bool {
				if err == nil {
					matched = true
					add(path)
				}
				// A matching directory's descendants inherit this rule;
				// another rule that overrides it gets its own roots.
				return false
			})
			if err != nil {
				return nil, nil, err
			}
			if !matched {
				missing = append(missing, r.Pattern)
			}
			continue
		}
		matches, err := filepath.Glob(r.Pattern)
		if err != nil {
			return nil, nil, fmt.Errorf(i18n.T("config: files pattern %q: %w"), r.Pattern, err)
		}
		if len(matches) == 0 {
			missing = append(missing, r.Pattern)
		}
		for _, m := range matches {
			add(m)
		}
	}
	sort.Strings(roots)
	sort.Strings(missing)
	return roots, missing, nil
}

// OpenStorage opens the storage the config names: "s3://bucket/prefix",
// or a directory as "/path", "~/path" or "file:///path".
func (c *Config) OpenStorage() (storage.Backend, error) {
	return OpenStorageSpec(c.Storage, c.S3)
}

// OpenStorageSpec opens the storage a string names, as OpenStorage, with
// the given S3 access.
func OpenStorageSpec(spec string, s3 S3) (storage.Backend, error) {
	if rest, ok := strings.CutPrefix(spec, "s3://"); ok {
		bucket, prefix, _ := strings.Cut(rest, "/")
		if bucket == "" {
			return nil, fmt.Errorf(i18n.T("config: storage %q: no bucket"), spec)
		}
		if s3.AccessKey == "" {
			s3.AccessKey, s3.SecretKey = os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY")
		}
		if s3.AccessKey == "" {
			return nil, fmt.Errorf(i18n.T("config: storage %q: no credentials in s3.access_key or AWS_ACCESS_KEY_ID"), spec)
		}
		if s3.Endpoint == "" {
			s3.Endpoint = os.Getenv("AWS_ENDPOINT_URL")
		}
		if s3.Endpoint == "" {
			s3.Endpoint = "s3.amazonaws.com"
		}
		if host, ok := strings.CutPrefix(s3.Endpoint, "http://"); ok {
			s3.Endpoint, s3.Insecure = host, true
		} else {
			s3.Endpoint = strings.TrimPrefix(s3.Endpoint, "https://")
		}
		return storage.OpenS3(storage.S3Config{
			Endpoint: s3.Endpoint, Insecure: s3.Insecure, Region: s3.Region,
			AccessKey: s3.AccessKey, SecretKey: s3.SecretKey, Bucket: bucket, Prefix: prefix,
		})
	}
	dir := strings.TrimPrefix(spec, "file://")
	if dir == spec && !strings.HasPrefix(dir, "/") && !strings.HasPrefix(dir, "~") {
		return nil, fmt.Errorf(i18n.T("config: storage %q: want s3://bucket/prefix or a directory"), spec)
	}
	dir, err := expand(dir)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("config: storage: %w"), err)
	}
	return storage.OpenLocal(dir)
}

// WriteKeys stores the keys in the configuration file, keeping its
// comments and layout, and makes the file readable by its owner only. A
// key already present is replaced; a new one goes on its own line at the
// end, indented like the other members.
func WriteKeys(path string, encPub, signSeed, hk [32]byte) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf(i18n.T("config: %w"), err)
	}
	v, err := hujson.Parse(raw)
	if err != nil {
		return fmt.Errorf(i18n.T("config %s: %w"), path, err)
	}
	obj, ok := v.Value.(*hujson.Object)
	if !ok {
		return fmt.Errorf(i18n.T("config %s: top level is %q, want an object"), path, v.Value.Kind())
	}
	indent, trailingComma := memberLayout(obj)
	for _, k := range []struct {
		name string
		key  [32]byte
	}{{"enc_pub", encPub}, {"sign_seed", signSeed}, {"hk", hk}} {
		value := hujson.String(base64.StdEncoding.EncodeToString(k.key[:]))
		if m := member(obj, k.name); m != nil {
			m.Value.Value = value
			continue
		}
		obj.Members = append(obj.Members, hujson.ObjectMember{
			Name:  hujson.Value{BeforeExtra: hujson.Extra("\n" + indent), Value: hujson.String(k.name)},
			Value: hujson.Value{BeforeExtra: hujson.Extra(" "), Value: value},
		})
		if trailingComma {
			obj.Members[len(obj.Members)-1].Value.AfterExtra = hujson.Extra{}
		}
		if !bytes.ContainsRune(obj.AfterExtra, '\n') {
			obj.AfterExtra = append(obj.AfterExtra, '\n') // the brace closed a one-line object
		}
	}
	return replaceConfig(path, v.Pack())
}

func replaceConfig(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return fmt.Errorf(i18n.T("config: %w"), err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf(i18n.T("config %s: %w"), path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf(i18n.T("config %s: %w"), path, err)
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return fmt.Errorf(i18n.T("config %s: %w"), path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf(i18n.T("config: %w"), err)
	}
	return nil
}

// member finds a member of an object by name.
func member(obj *hujson.Object, name string) *hujson.ObjectMember {
	for i := range obj.Members {
		if lit, ok := obj.Members[i].Name.Value.(hujson.Literal); ok && lit.String() == name {
			return &obj.Members[i]
		}
	}
	return nil
}

// memberLayout reads how the members of an object are laid out: the
// indentation of its first member (four spaces if the object is empty or
// on one line) and whether the last member ends with a comma. In hujson
// a trailing comma is emitted when the last value's AfterExtra is non-nil.
func memberLayout(obj *hujson.Object) (indent string, trailingComma bool) {
	indent = "    "
	if len(obj.Members) == 0 {
		return indent, false
	}
	before := string(obj.Members[0].Name.BeforeExtra)
	if i := strings.LastIndexByte(before, '\n'); i >= 0 {
		indent = before[i+1:]
	}
	return indent, obj.Members[len(obj.Members)-1].Value.AfterExtra != nil
}
