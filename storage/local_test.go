package storage

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocal(t *testing.T) {
	l, err := OpenLocal(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	testBackend(t, l)
}

func TestLocalDetails(t *testing.T) {
	ctx := context.Background()
	l, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A short stream with a declared size is refused and leaves nothing.
	err = l.Put(ctx, "parts/x", bytes.NewReader([]byte("abc")), 99)
	if err == nil || !strings.Contains(err.Error(), "read 3 bytes, want 99") {
		t.Errorf("put with wrong size: %v", err)
	}
	// Temporary files are invisible.
	if err := os.WriteFile(filepath.Join(l.dir, "parts", tmpPrefix+"123"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if objs, err := l.List(ctx, ""); err != nil || len(objs) != 0 {
		t.Errorf("list: %v, %v; want nothing", objs, err)
	}
}
