package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
)

// Local is a Backend over a directory: objects are files, "/" in a name is
// a subdirectory. Writes go to a temporary file renamed into place, so a
// listing never shows a half-written object.
type Local struct {
	dir  string
	sent atomic.Int64
}

const tmpPrefix = ".put-"

// OpenLocal opens or creates the directory.
func OpenLocal(dir string) (*Local, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("storage: open %s: %w", dir, err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("storage: open: %w", err)
	}
	return &Local{dir: abs}, nil
}

func (l *Local) path(name string) (string, error) {
	if err := checkName(name); err != nil {
		return "", err
	}
	return filepath.Join(l.dir, filepath.FromSlash(name)), nil
}

func (l *Local) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	p, err := l.path(name)
	if err != nil {
		return err
	}
	return writeTemp(p, func(f *os.File) error {
		n, err := io.Copy(f, counted{r, &l.sent})
		if err != nil {
			return fmt.Errorf("storage: put %s: %w", name, err)
		}
		if size >= 0 && n != size {
			return fmt.Errorf("storage: put %s: read %d bytes, want %d", name, n, size)
		}
		return nil
	})
}

// Sent is the bytes written by Put so far.
func (l *Local) Sent() int64 { return l.sent.Load() }

// writeTemp writes p through a temporary file in its directory that fill
// fills, and renames it into place; on an error nothing is left behind.
// The directory is created when missing: parts live in parts/ab/.
func writeTemp(p string, fill func(*os.File) error) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("storage: write %s: %w", p, err)
	}
	f, err := os.CreateTemp(filepath.Dir(p), tmpPrefix+"*")
	if err != nil {
		return fmt.Errorf("storage: write %s: %w", p, err)
	}
	defer os.Remove(f.Name())
	if err := fill(f); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("storage: write %s: %w", p, err)
	}
	if err := os.Rename(f.Name(), p); err != nil {
		return fmt.Errorf("storage: write: %w", err)
	}
	return nil
}

func (l *Local) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	p, err := l.path(name)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, notFound(name)
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get: %w", err)
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			f.Close()
			return nil, fmt.Errorf("storage: get %s at %d: %w", name, offset, err)
		}
	}
	if length < 0 {
		return f, nil
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, length), f}, nil
}

func (l *Local) Delete(ctx context.Context, name string) error {
	p, err := l.path(name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("storage: delete: %w", err)
	}
	return nil
}

func (l *Local) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	err := filepath.WalkDir(l.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(l.dir, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if d.IsDir() {
			// Only the directories on the way to the prefix and under
			// it: a listing of parts/ab/ does not walk the other parts.
			if name != "." && !strings.HasPrefix(name+"/", prefix) && !strings.HasPrefix(prefix, name+"/") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), tmpPrefix) || !strings.HasPrefix(name, prefix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, Object{Name: name, Size: info.Size()})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list %s: %w", prefix, err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ListDir lists one directory of the storage.
func (l *Local) ListDir(ctx context.Context, prefix string) ([]Object, []string, error) {
	p := l.dir
	if prefix != "" {
		var err error
		if p, err = l.path(strings.TrimSuffix(prefix, "/")); err != nil {
			return nil, nil, err
		}
	}
	entries, err := os.ReadDir(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("storage: list %s: %w", prefix, err)
	}
	var objs []Object
	var dirs []string
	for _, e := range entries {
		switch {
		case e.IsDir():
			dirs = append(dirs, prefix+e.Name()+"/")
		case strings.HasPrefix(e.Name(), tmpPrefix):
		default:
			info, err := e.Info()
			if err != nil {
				return nil, nil, fmt.Errorf("storage: list %s: %w", prefix, err)
			}
			objs = append(objs, Object{Name: prefix + e.Name(), Size: info.Size()})
		}
	}
	return objs, dirs, nil
}

func (l *Local) Split(ctx context.Context, src string, offset int64, dstA, dstB string) error {
	ps, err := l.path(src)
	if err != nil {
		return err
	}
	pa, err := l.path(dstA)
	if err != nil {
		return err
	}
	pb, err := l.path(dstB)
	if err != nil {
		return err
	}
	f, err := os.Open(ps)
	if errors.Is(err, fs.ErrNotExist) {
		return notFound(src)
	}
	if err != nil {
		return fmt.Errorf("storage: split: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("storage: split: %w", err)
	}
	if offset <= 0 || offset >= info.Size() {
		return fmt.Errorf("storage: split %s at %d: object has %d bytes", src, offset, info.Size())
	}
	for _, h := range []struct {
		p    string
		n    int64
		name string
	}{{pa, offset, dstA}, {pb, info.Size() - offset, dstB}} {
		err := writeTemp(h.p, func(w *os.File) error {
			n, err := io.Copy(w, &io.LimitedReader{R: f, N: h.n})
			if err != nil {
				return fmt.Errorf("storage: split %s into %s: %w", src, h.name, err)
			}
			if n != h.n {
				return fmt.Errorf("storage: split %s into %s: copied %d bytes, want %d", src, h.name, n, h.n)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
