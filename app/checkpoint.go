package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

// Checkpoints and resumption (spec, section 9). While a backup runs, its
// database goes to the storage as db/<N> now and then, with the backup
// unfinished in it, and once more when the run stops on an error or an
// interruption. The next run finds the unfinished backup and continues it
// instead of starting another, so a long first backup survives a crash.

// checkpointEvery is the least time between checkpoints. A checkpoint
// uploads the whole database, so the interval also grows to ten times
// what the last one took: saving takes at most a tenth of the run.
const checkpointEvery = 10 * time.Minute

// begin continues the last backup if a run left it unfinished, else
// starts a new one named name, its start time by default.
func (b *backup) begin(name string, now time.Time) error {
	backups, err := b.d.Backups()
	if err != nil {
		return err
	}
	if k := len(backups); k > 0 && backups[k-1].Finished == "" {
		last := backups[k-1]
		b.n, b.name, b.resumed = last.N, last.Name, true
		if b.unseen, err = b.d.VersionIDsEndingAt(b.n); err != nil {
			return err
		}
		b.env.printf("Continuing backup %d %q, started at %s and interrupted\n", b.n, b.name, last.Started)
		if name != "" && name != last.Name {
			b.env.errorf("the name %q is not used: the backup continued keeps its own\n", name)
		}
	} else {
		if name == "" {
			name = now.Format(meta.TimeFormat)
		}
		if b.n, err = b.d.AddBackup(name, now.Format(meta.TimeFormat)); err != nil {
			return err
		}
		b.name = name
	}
	// Files changed since the start of the previous finished backup are
	// the ones expected to be read: see expectRead.
	for i := len(backups) - 1; i >= 0; i-- {
		if bk := backups[i]; bk.Finished != "" && bk.N < b.n {
			if t, err := time.ParseInLocation(meta.TimeFormat, bk.Started, time.Local); err == nil {
				b.cutoff = t
			}
			break
		}
	}
	b.lastCheckpoint = now
	b.live.n, b.live.name, b.live.resumed = b.n, b.name, b.resumed
	b.live.nextCheckpoint = now.Add(b.checkpointEvery)
	b.publish(true)
	return nil
}

// maybeCheckpoint saves when it is time to. A negative interval, for
// tests, saves after every path and part.
func (b *backup) maybeCheckpoint(ctx context.Context) error {
	if b.checkpointBase >= 0 && time.Since(b.lastCheckpoint) < b.checkpointEvery {
		return nil
	}
	return b.checkpoint(ctx)
}

// checkpoint uploads the database of the unfinished backup as db/<N>.
// Parts of a file half stored are in it without a version: the next run
// finds them by their frames when it reads the file again, and drops
// them at its end if nothing lists them.
func (b *backup) checkpoint(ctx context.Context) error {
	start := time.Now()
	defer b.prog.setPhase(b.prog.getPhase()) // the walk's, or the upkeep's
	b.prog.setPhase("saving the database")
	if err := b.up.drain(); err != nil {
		return err
	}
	// group_seq is recounted before the full dump at the end alone: it
	// moves with every version added, and a delta would hold every part.
	if err := b.saveStats(); err != nil {
		return err
	}
	var size int64
	if changed, err := b.d.Changed(); err != nil {
		return err
	} else if changed > 0 {
		if size, err = b.uploadDelta(ctx, b.d); err != nil {
			if ctx.Err() == nil {
				return saveFailed{err}
			}
			return err
		}
	}
	b.emptyTrash(ctx)
	b.space.used += size
	b.checkpointSize += size
	b.stats.checkpoints++
	b.lastCheckpoint = time.Now()
	b.checkpointEvery = max(b.checkpointBase, 10*b.lastCheckpoint.Sub(start))
	b.live.checkpoints, b.live.lastCheckpoint, b.live.checkpointSize = b.stats.checkpoints, b.lastCheckpoint, size
	b.live.nextCheckpoint = b.lastCheckpoint.Add(b.checkpointEvery)
	b.publish(true)
	return nil
}

// saveFailed is a checkpoint whose upload failed by itself, not for an
// interruption: the storage has been through all its attempts.
type saveFailed struct{ err error }

func (e saveFailed) Error() string { return "save the progress: " + e.err.Error() }
func (e saveFailed) Unwrap() error { return e.err }

// abort saves what the run has done when it stops on an error or an
// interruption, so that the next run continues from here. A save that
// has just failed is not tried again: the database stays on this host
// for the next run instead, as when this save fails.
func (b *backup) abort(ctx context.Context, cause error) error {
	if ctx.Err() != nil {
		cause = errors.New("interrupted")
		if !b.tui { // the full screen says it itself
			b.env.errorf("interrupted: saving the progress; interrupt again to quit at once\n")
		}
	}
	b.prog.setStopping()
	b.pre.close() // nothing more is read
	if err := b.up.settle(); err != nil {
		return fmt.Errorf("%w; saving the progress failed too: %v", cause, err)
	}
	if !errors.As(cause, new(saveFailed)) {
		err := b.checkpoint(context.WithoutCancel(ctx))
		if err != nil {
			return b.keepUnsaved(fmt.Errorf("%w; saving the progress failed too: %v", cause, err))
		}
		// Nothing changes the database after this: it is what db/<N>
		// holds, and the next run opens it instead of downloading it.
		err = b.d.Close()
		if err == nil {
			err = b.keepCopy()
		}
		if err != nil {
			b.env.errorf("keep a local copy of the database: %v\n", err)
		}
		return fmt.Errorf("%w; the progress is saved, the next backup continues backup %d", cause, b.n)
	}
	return b.keepUnsaved(cause)
}

// keepUnsaved closes the database that could not be uploaded and keeps
// it for the next backup on this host, which continues from it: see
// unsavedName. Every upload has come back by now, so it is complete.
func (b *backup) keepUnsaved(cause error) error {
	if err := b.saveStats(); err != nil {
		b.env.errorf("keep the compression statistics: %v\n", err)
	}
	err := b.d.Close()
	if err == nil {
		err = b.keepWork(unsavedName(b.metaRaw))
	}
	if err != nil {
		b.env.errorf("keep the database that could not be uploaded: %v\n", err)
		return cause
	}
	return fmt.Errorf("%w; the database is kept in %s, and the next backup on this host continues from it", cause, b.workDir)
}

// undo takes back what this backup recorded for a file before it was
// interrupted, when the file has changed since: a version it added is
// deleted, a version it extended ends with the backup before again. It
// returns the latest version that remains.
func (b *backup) undo(ctx context.Context, v db.Version) (db.Version, bool, error) {
	// Deleting a version frees the parts no version in the database
	// lists, and a waiting version may list one.
	if err := b.up.drain(); err != nil {
		return db.Version{}, false, err
	}
	if err := b.undoVersion(ctx, v); err != nil {
		return db.Version{}, false, err
	}
	return b.d.LatestVersion(v.FileID)
}

func (b *backup) undoVersion(ctx context.Context, v db.Version) error {
	if v.FirstN == b.n {
		_, err := b.dropVersion(ctx, v.ID)
		return err
	}
	return b.d.ExtendVersion(v.ID, b.n-1)
}

// undoMissing runs after the resumed walk and its uploads are done.
// Entries only seen before the interruption may have gone away or
// become excluded. Keep their history, but not their membership in n.
func (b *backup) undoMissing(ctx context.Context) error {
	for _, id := range b.unseen {
		if err := ctx.Err(); err != nil {
			return err
		}
		v, ok, err := b.d.VersionByID(id)
		if err != nil {
			return err
		}
		if ok && v.LastN == b.n {
			if err := b.undoVersion(ctx, v); err != nil {
				return err
			}
		}
	}
	b.unseen = nil
	return nil
}

// dropVersion deletes a version and the objects of the parts only it
// listed, and returns the bytes freed.
func (b *backup) dropVersion(ctx context.Context, id int64) (int64, error) {
	freed, err := b.d.DeleteVersion(id)
	if err != nil {
		return 0, err
	}
	var bytes int64
	for _, p := range freed {
		b.space.used -= p.Size
		bytes += p.Size
	}
	return bytes, b.free(ctx, freed)
}

// dropUnreferenced deletes, at the end of the walk, the parts no version
// lists: those of files that failed half stored, or that an interrupted
// run stored and this one did not need.
func (b *backup) dropUnreferenced(ctx context.Context) error {
	freed, err := b.d.DeleteUnreferencedParts()
	if err != nil {
		return err
	}
	var bytes int64
	for _, p := range freed {
		b.space.used -= p.Size
		b.stats.dropped++
		b.stats.droppedBytes += p.Size
		bytes += p.Size
	}
	if len(freed) > 0 {
		b.say(evDeleted, "", "%d parts that no version lists, %s: of files that failed or an interrupted run stored", len(freed), fmtSize(bytes))
	}
	return b.free(ctx, freed)
}
