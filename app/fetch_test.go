package app

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// countGets counts the reads of the objects of parts and packs.
type countGets struct {
	storage.Backend
	mu   sync.Mutex
	gets map[string]int
}

func (c *countGets) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if strings.HasPrefix(name, meta.PartPrefix) {
		c.mu.Lock()
		c.gets[name]++
		c.mu.Unlock()
	}
	return c.Backend.Get(ctx, name, offset, length)
}

func (bs *bsite) restoreCounting(opts RestoreOptions) (map[string]int, string) {
	bs.t.Helper()
	bs.out.Reset()
	bs.errs.Reset()
	c := &countGets{gets: map[string]int{}}
	env := bs.env(bs.cfg, testPassword)
	env.Stderr = &bs.errs
	env.wrap = func(b storage.Backend) storage.Backend {
		c.Backend = b
		return c
	}
	if err := Restore(context.Background(), env, opts); err != nil {
		bs.t.Fatalf("restore: %v\n%s", err, bs.errs.String())
	}
	return c.gets, bs.out.String()
}

// TestRestoreFetchAhead: the small parts of the files to write are
// fetched ahead, a pack with one request for all its parts; a budget too
// small for the next unit does not stop restore, which fetches what it
// needs itself; files already on disk are not fetched at all.
func TestRestoreFetchAhead(t *testing.T) {
	packing(t, 64<<10, 200<<10)
	bs := newBackupSite(t)
	content := map[string][]byte{"big.bin": randomBytes(1, 300<<10)}
	for i := range 40 {
		name := "d" + string(rune('a'+i%4)) + "/f" + string(rune('a'+i)) + ".bin"
		content[name] = randomBytes(int64(10+i), 5<<10+i*300)
	}
	// The last file restored is a copy of the first small one: their
	// pack is needed again at the end, held through the budget.
	content["zz.bin"] = content["da/fa.bin"]
	for name, data := range content {
		bs.write(name, data)
	}
	bs.mustBackup(BackupOptions{})
	_, packs := bs.objectsByKind()
	if packs < 2 {
		t.Fatalf("%d packs", packs)
	}

	for _, budget := range []int64{fetchBytes, 1} {
		func() {
			defer func(v int64) { fetchBytes = v }(fetchBytes)
			fetchBytes = budget
			to := filepath.Join(t.TempDir(), "restored")
			gets, _ := bs.restoreCounting(RestoreOptions{Path: bs.data, To: to, Write: true})
			sameTree(t, bs.data, to)
			for name, n := range gets {
				if n != 1 {
					t.Errorf("budget %d: %s read %d times", budget, name, n)
				}
			}
			if len(gets) != packs+1 {
				t.Errorf("budget %d: %d objects read, want %d packs and the big part", budget, len(gets), packs)
			}
			// Again over itself: nothing to write, nothing fetched.
			gets, out := bs.restoreCounting(RestoreOptions{Path: bs.data, To: to, Write: true})
			if len(gets) != 0 || !strings.Contains(out, "0 B to write, 42 files unchanged") {
				t.Errorf("budget %d: restore over itself read %v\n%s", budget, gets, out)
			}
		}()
	}
}
