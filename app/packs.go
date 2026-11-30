package app

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// Packs of small parts (spec, section 13.4): a part smaller than
// packThreshold lies in a pack, an object of whole parts one after
// another, rather than in an object of its own. A pack is built up to
// packTarget. The model does not change: parts are still what versions
// list, what is split, valued and deleted; only where a part lies does.
var (
	packThreshold int64 = 1 << 20
	packTarget    int64 = 8 << 20
)

// packGarbage is the share of freed parts that makes a pack worth
// compacting.
const packGarbage = 0.25

// objectOf is where a part lies: the object and the offset in it.
func objectOf(p *db.Part) (name string, offset int64) {
	if p.Packed() {
		return meta.PackName(p.Pack), p.PackOffset
	}
	return meta.PartName(p.ID), 0
}

// readPart opens the bytes of a part.
func readPart(ctx context.Context, st storage.Backend, p *db.Part) (io.ReadCloser, error) {
	name, offset := objectOf(p)
	return st.Get(ctx, name, offset, p.Size)
}

// later deletes an object after the next save of the database: one whose
// content moved elsewhere, which the dump in the storage may still list
// (spec, section 13.4).
func (b *backup) later(name string) { b.trash = append(b.trash, name) }

// emptyTrash deletes what waited for a save, listWorkers at a time, and
// says so on the display. An object that stays is a stray for the next
// backup to delete.
func (b *backup) emptyTrash(ctx context.Context) {
	if len(b.trash) == 0 {
		return
	}
	defer b.prog.setPhase(b.prog.getPhase())
	names := make(chan string)
	var done atomic.Int64
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed []string
	for range listWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for name := range names {
				if err := b.st.Delete(ctx, name); err != nil {
					mu.Lock()
					failed = append(failed, fmt.Sprintf("delete %s, which moved: %v", name, err))
					mu.Unlock()
				}
				if n := done.Add(1); n%100 == 0 || int(n) == len(b.trash) {
					b.prog.setPhase(fmt.Sprintf(i18n.T("deleting objects whose parts moved elsewhere: %d of %d"), n, len(b.trash)))
				}
			}
		}()
	}
	b.prog.setPhase(fmt.Sprintf(i18n.T("deleting objects whose parts moved elsewhere: %d of %d"), 0, len(b.trash)))
	for _, name := range b.trash {
		names <- name
	}
	close(names)
	wg.Wait()
	for _, f := range failed {
		b.env.errorf("%s\n", f)
	}
	b.say(evUpkeep, "", "deleted %d objects whose parts moved elsewhere, now that the database is saved", len(b.trash)-len(failed))
	b.trash = b.trash[:0]
}

// free deletes the objects of parts no version lists any more, whose
// versions went on purpose: an object of its own at once. A pack goes
// once none of its parts is left, but after the next save: some of them
// may have moved out of it since the last one, into parts compressed
// again, and the dump in the storage still lists them there. A pack with
// some parts left keeps the freed bytes until it is compacted. The index
// forgets them.
func (b *backup) free(ctx context.Context, parts []db.Part) error {
	packs := map[[32]byte]bool{}
	for i := range parts {
		p := &parts[i]
		b.dict.remove(p)
		if p.Packed() {
			packs[p.Pack] = true
			continue
		}
		if err := b.st.Delete(ctx, meta.PartName(p.ID)); err != nil {
			return err
		}
	}
	for id := range packs {
		left, err := b.d.PackParts(id)
		if err != nil {
			return err
		}
		if len(left) > 0 {
			continue
		}
		b.later(meta.PackName(id))
		if err := b.d.DeletePack(id); err != nil {
			return err
		}
	}
	return nil
}
