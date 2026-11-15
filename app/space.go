package app

import (
	"context"
	"fmt"
	"slices"

	"github.com/dmitry-novozhilov/simple-backuper/db"
)

// space keeps the storage under the config's space_limit by deleting
// versions in the order of spec section 8: the queue is built once at the
// start from the versions of past backups, and before each new part goes
// up, the least valuable versions are deleted until the part fits.
type space struct {
	b     *backup
	limit int64 // 0: unlimited
	used  int64 // parts and dumps in the storage, as far as known
	queue []int64
	// deferred are versions put aside because the file being stored
	// reuses their parts: deleting them could free a part the new version
	// is about to list. They go back into the queue when the version is
	// in the database.
	deferred []int64
	versions int   // deleted
	bytes    int64 // freed
}

// newSpace builds the queue relative to the last finished backup and
// counts what the storage holds.
func newSpace(b *backup, lastN int64, st *dbState) (*space, error) {
	sp := &space{b: b, limit: b.cfg.SpaceLimit}
	parts, err := b.d.PartsSize()
	if err != nil {
		return nil, err
	}
	sp.used = parts + st.bytes()
	if sp.limit == 0 {
		return sp, nil
	}
	// Most valuable first; deletion takes from the end.
	b.prog.setPhase("ordering the versions for deletion under the space limit")
	if sp.queue, err = b.d.VersionsByValue(lastN); err != nil {
		return nil, err
	}
	return sp, nil
}

// ensure deletes versions until add more bytes fit under the limit.
// pending are the parts the file being stored has collected so far; the
// parts of versions waiting for their uploads are kept off as well.
func (sp *space) ensure(ctx context.Context, add int64, pending [][32]byte) error {
	for sp.limit > 0 && sp.used+add > sp.limit {
		if len(sp.queue) == 0 {
			return fmt.Errorf("space limit %s reached: %s used, %s to add, nothing left to delete", fmtSize(sp.limit), fmtSize(sp.used), fmtSize(add))
		}
		id := sp.queue[len(sp.queue)-1]
		sp.queue = sp.queue[:len(sp.queue)-1]
		v, ok, err := sp.b.d.VersionByID(id)
		if err != nil {
			return err
		}
		if !ok || v.LastN == sp.b.n {
			continue // gone with a lost part, or current in this backup
		}
		parts, err := sp.b.d.VersionParts(id)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(parts, func(p [32]byte) bool { return slices.Contains(pending, p) || sp.b.up.isHeld(p) }) {
			sp.deferred = append(sp.deferred, id)
			continue
		}
		if err := sp.deleteVersion(ctx, v); err != nil {
			return err
		}
	}
	return nil
}

// deleteVersion deletes a version for space.
func (sp *space) deleteVersion(ctx context.Context, v db.Version) error {
	b := sp.b
	path := b.pathOrID(v.FileID)
	bytes, err := b.dropVersion(ctx, v.ID)
	sp.bytes += bytes
	if err != nil {
		return err
	}
	b.say(evDeleted, path, "version of backups %s deleted for space, %s freed", backupRange(v), fmtSize(bytes))
	sp.versions++
	sp.b.publish(false)
	return nil
}

// release returns the deferred versions to the queue, least valuable at
// the end again, once the version that shared their parts is recorded.
func (sp *space) release() {
	for i := len(sp.deferred) - 1; i >= 0; i-- {
		sp.queue = append(sp.queue, sp.deferred[i])
	}
	sp.deferred = sp.deferred[:0]
}
