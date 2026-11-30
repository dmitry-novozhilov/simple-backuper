package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

// The database in the storage (spec, section 6): full dumps db/<n>, the
// end of each backup's, and deltas on the newest, what a backup's saves of
// its progress wrote since. A delta names the dump it goes on by number
// and by the start of the dump's signature, so that it never goes on
// another dump of the name. Loading takes the newest dump and its deltas
// in order.

// dump is a db/<n> object.
type dump struct{ n, size int64 }

// delta is a delta on the newest dump.
type delta struct {
	name string
	k    int
	size int64
}

// dbState is what the storage holds of the database.
type dbState struct {
	dumps  []dump   // full dumps, oldest first
	deltas []delta  // on the newest, from 1 in order
	stale  []string // deltas on another dump: left by a full save cut short
	sig    []byte   // the newest dump's signature, zeros when there is none
}

// noDump is the signature deltas name when there is no dump yet.
var noDump = make([]byte, crypt.SigLen)

func (st *dbState) newest() dump {
	if len(st.dumps) == 0 {
		return dump{}
	}
	return st.dumps[len(st.dumps)-1]
}

// empty tells whether the storage has no database at all.
func (st *dbState) empty() bool { return len(st.dumps) == 0 && len(st.deltas) == 0 }

// bytes is what the database takes in the storage.
func (st *dbState) bytes() int64 {
	var n int64
	for _, d := range st.dumps {
		n += d.size
	}
	for _, d := range st.deltas {
		n += d.size
	}
	return n
}

// state lists the database in the storage. The newest dump's signature
// is read with one small request, to match its deltas and a local copy.
func (s *session) state(ctx context.Context) (*dbState, error) {
	objs, err := s.st.List(ctx, meta.DBPrefix)
	if err != nil {
		return nil, err
	}
	st := &dbState{sig: noDump}
	type found struct {
		delta
		base  int64
		start []byte
	}
	var deltas []found
	for _, o := range objs {
		if n, ok := meta.ParseDBName(o.Name); ok {
			st.dumps = append(st.dumps, dump{n, o.Size})
		} else if base, start, k, ok := meta.ParseDeltaName(o.Name); ok {
			deltas = append(deltas, found{delta{o.Name, k, o.Size}, base, start})
		}
	}
	slices.SortFunc(st.dumps, func(a, b dump) int { return int(a.n - b.n) })
	newest := st.newest()
	if newest.n > 0 {
		if st.sig, err = s.dumpSig(ctx, newest); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(deltas, func(a, b found) int { return a.k - b.k })
	for _, d := range deltas {
		if d.base == newest.n && meta.DeltaSigMatches(d.start, st.sig) && d.k == len(st.deltas)+1 {
			st.deltas = append(st.deltas, d.delta)
		} else {
			st.stale = append(st.stale, d.name)
		}
	}
	return st, nil
}

// dumpSig reads the signature at the end of a dump.
func (s *session) dumpSig(ctx context.Context, d dump) ([]byte, error) {
	if d.size < crypt.SigLen {
		return nil, fmt.Errorf("storage %s: %s of %d bytes is shorter than a signature", s.cfg.Storage, meta.DBName(d.n), d.size)
	}
	r, err := s.st.Get(ctx, meta.DBName(d.n), d.size-crypt.SigLen, crypt.SigLen)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	sig := make([]byte, crypt.SigLen)
	if _, err := io.ReadFull(r, sig); err != nil {
		return nil, fmt.Errorf("read the signature of %s: %w", meta.DBName(d.n), err)
	}
	return sig, nil
}

// The database is worked on as workDB in the work directory. After a
// save, or when a command is done with it, it is kept as copyDB, which
// the next command opens instead of downloading if it is on the newest
// dump: the deltas it lacks are downloaded alone. A leftover workDB is a
// crashed run's and is discarded.
const (
	workDB = "db.sqlite"
	copyDB = "db-copy.sqlite"
)

// loadDB opens the database as the storage holds it: the local copy with
// what deltas it lacks, else the newest dump and its deltas downloaded and
// verified. With nothing in the storage the database is new. With the host
// key at hand, names of before are rewritten (spec, section 3).
func (s *session) loadDB(ctx context.Context, st *dbState) (*db.DB, error) {
	work := filepath.Join(s.workDir, workDB)
	if err := os.Remove(work); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	d, err := s.openCopy(ctx, st, work)
	if d == nil && err == nil {
		d, err = s.downloadDB(ctx, st, work)
	}
	if err != nil {
		return nil, err
	}
	dropCopies(s.workDir) // whatever remains is not of the newest dump
	if s.hk != nil {
		if err := s.convertNames(d); err != nil {
			d.Close()
			return nil, err
		}
	}
	return d, nil
}

// openCopy opens the local copy if it is on the newest dump and holds no
// more deltas than the storage, applying those it lacks. nil, nil means
// download.
func (s *session) openCopy(ctx context.Context, st *dbState, work string) (*db.DB, error) {
	if err := os.Rename(filepath.Join(s.workDir, copyDB), work); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	d, err := db.Open(work)
	if err == nil {
		var j db.Journal
		if j, err = d.Journal(); err == nil && (j.BaseN != st.newest().n || !bytes.Equal(j.BaseSig, st.sig) || j.Deltas > len(st.deltas)) {
			err = fmt.Errorf("it is of another state of the storage")
		}
		if err == nil {
			err = s.applyDeltas(ctx, d, st, j.Deltas)
		}
		if err != nil {
			d.Close()
		}
	}
	if err != nil {
		if errors.As(err, new(badSignature)) {
			return nil, err
		}
		s.env.errorf("local copy of the database: %v; downloading instead\n", err)
		os.Remove(work)
		return nil, nil
	}
	s.env.printf("Database %s from the local copy\n", st.name())
	return d, nil
}

// name is how a state is called in messages: its newest object.
func (st *dbState) name() string {
	switch {
	case len(st.deltas) > 0:
		return st.deltas[len(st.deltas)-1].name
	case len(st.dumps) > 0:
		return meta.DBName(st.newest().n)
	}
	return "new"
}

// downloadDB fetches the newest dump, verifies its signature before
// parsing a byte of it, loads it into work and applies the deltas on it.
func (s *session) downloadDB(ctx context.Context, st *dbState, work string) (*db.DB, error) {
	var d *db.DB
	if newest := st.newest(); newest.n == 0 {
		var err error
		if d, err = db.Open(work); err != nil {
			return nil, err
		}
		if len(st.deltas) == 0 { // a new database
			if err := d.SetBlob(namesBlob, []byte(namesSIV)); err != nil {
				d.Close()
				return nil, err
			}
		}
	} else {
		err := s.fetch(ctx, meta.DBName(newest.n), newest.size, work, func(r io.Reader) error {
			var err error
			d, err = db.Load(r, work)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	if err := d.SetJournal(db.Journal{BaseN: st.newest().n, BaseSig: st.sig}); err != nil {
		d.Close()
		return nil, err
	}
	if err := s.applyDeltas(ctx, d, st, 0); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// applyDeltas downloads and applies the deltas of st from the one after
// done.
func (s *session) applyDeltas(ctx context.Context, d *db.DB, st *dbState, done int) error {
	for _, dl := range st.deltas[done:] {
		err := s.fetch(ctx, dl.name, dl.size, filepath.Join(s.workDir, workDB), d.ApplyDelta)
		if err != nil {
			return err
		}
		j, err := d.Journal()
		if err != nil {
			return err
		}
		j.Deltas = dl.k
		if err := d.SetJournal(j); err != nil {
			return err
		}
	}
	return nil
}

// fetch downloads a signed object into a file next to work, verifies its
// signature, and gives use what it signs.
func (s *session) fetch(ctx context.Context, name string, size int64, work string, use func(io.Reader) error) error {
	s.env.printf("Downloading %s, %s\n", name, fmtSize(size))
	r, err := s.st.Get(ctx, name, 0, -1)
	if err != nil {
		return err
	}
	defer r.Close()
	tmp := work + ".download"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	defer f.Close()
	var src io.Reader = r
	if s.phase != nil {
		src = &downloadProgress{r: r, name: name, total: size, start: time.Now(), phase: s.phase}
	}
	n, err := io.Copy(f, src)
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	if n < crypt.SigLen {
		return fmt.Errorf("storage %s: %s of %d bytes is shorter than a signature", s.cfg.Storage, name, n)
	}
	h := sha512.New()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.CopyN(h, f, n-crypt.SigLen); err != nil {
		return err
	}
	sig := make([]byte, crypt.SigLen)
	if _, err := io.ReadFull(f, sig); err != nil {
		return err
	}
	if err := crypt.VerifyDigest(s.signPub, [64]byte(h.Sum(nil)), sig); err != nil {
		return badSignature{fmt.Errorf("storage %s: %s was not signed by this host's key: %w; if a change of password was cut short, run rekey again", s.cfg.Storage, name, err)}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return use(io.LimitReader(f, n-crypt.SigLen))
}

// uploadDB signs and uploads the whole database as db/<n> as one stream,
// which makes it the base of the deltas to come, and returns the size of
// the object.
func (s *session) uploadDB(ctx context.Context, d *db.DB, n int64) (int64, error) {
	size, sig, err := s.signedPut(ctx, meta.DBName(n), d.Dump)
	if err != nil {
		return 0, err
	}
	if err := d.ClearChanges(); err != nil {
		return 0, err
	}
	return size, d.SetJournal(db.Journal{BaseN: n, BaseSig: sig})
}

// uploadDelta signs and uploads what was written since the last save as
// the next delta on the database's base, and returns its size.
func (s *session) uploadDelta(ctx context.Context, d *db.DB) (int64, error) {
	j, err := d.Journal()
	if err != nil {
		return 0, err
	}
	sig := j.BaseSig
	if j.BaseN == 0 {
		sig = noDump
	}
	j.Deltas++
	size, _, err := s.signedPut(ctx, meta.DeltaName(j.BaseN, sig, j.Deltas), d.ExportDelta)
	if err != nil {
		return 0, err
	}
	if err := d.ClearChanges(); err != nil {
		return 0, err
	}
	return size, d.SetJournal(j)
}

// The final size of a compressed dump or delta is not known until it has
// been written. Stage the exact signed object once, without buffering it
// in RAM. Unlink the private scratch file immediately (also safe on crash).
func (s *session) signedPut(ctx context.Context, name string, write func(io.Writer) error) (int64, []byte, error) {
	s.setPhase(fmt.Sprintf(i18n.T("preparing %s"), name))
	f, err := os.CreateTemp(s.workDir, ".signed-db-*")
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	if err = os.Remove(f.Name()); err != nil {
		return 0, nil, err
	}
	h := sha512.New()
	if err = write(contextWriter{ctx, io.MultiWriter(f, h)}); err != nil {
		return 0, nil, err
	}
	if err = ctx.Err(); err != nil {
		return 0, nil, err
	}
	sig := s.signer.SignDigest([64]byte(h.Sum(nil)))
	if _, err = f.Write(sig); err != nil {
		return 0, nil, err
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, nil, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return 0, nil, err
	}
	var src io.Reader = f
	if s.phase != nil {
		p := &uploadProgress{r: f, name: name, total: size, start: time.Now(), phase: s.phase, measured: s.uploadPhase}
		p.show(p.start)
		s.uploading.Store(p)
		defer s.uploading.Store(nil)
		src = p
	}
	if err = s.st.Put(ctx, name, src, size); err != nil {
		return 0, nil, err
	}
	return size, sig, nil
}

type contextWriter struct {
	ctx context.Context
	w   io.Writer
}

func (w contextWriter) Write(b []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.w.Write(b)
}

// keepCopy keeps the closed work database as the local copy.
func (s *session) keepCopy() error { return s.keepWork(copyDB) }

// A backup that could not upload its database keeps it as unsavedName
// instead: everything that landed is in it, so it agrees with the
// storage, and the next backup continues from it rather than from what
// the storage holds, which would leave the parts uploaded since to be
// deleted as strays. Its journal binds it to the dump and the deltas it
// is on, and the name to the storage's meta, which a new init or a rekey
// changes: with any other it is of no use and the next backup drops it.
// Only backup takes it; the other commands read what the storage has.
func unsavedName(metaRaw []byte) string {
	h := sha256.Sum256(metaRaw)
	return fmt.Sprintf("unsaved-%x.sqlite", h[:8])
}

// loadUnsaved opens the database an earlier backup on this host kept for
// lack of an upload, if it continues what the storage holds. nil, nil
// means there is none to continue from.
func (s *session) loadUnsaved(st *dbState) (*db.DB, error) {
	want := filepath.Join(s.workDir, unsavedName(s.metaRaw))
	kept, err := filepath.Glob(filepath.Join(s.workDir, "unsaved-*.sqlite"))
	if err != nil {
		return nil, err
	}
	var d *db.DB
	for _, p := range kept {
		if p != want {
			s.env.errorf("dropping %s: the database an earlier backup could not upload, made for another storage or password\n", p)
			os.Remove(p)
			continue
		}
		work := filepath.Join(s.workDir, workDB)
		if err := os.Rename(p, work); err != nil {
			return nil, err
		}
		if d, err = db.Open(work); err == nil {
			var j db.Journal
			if j, err = d.Journal(); err == nil && (j.BaseN != st.newest().n || !bytes.Equal(j.BaseSig, st.sig) || j.Deltas != len(st.deltas)) {
				err = fmt.Errorf("the storage has gone on without it, or was made anew")
			}
			if err != nil {
				d.Close()
			}
		}
		if err != nil {
			s.env.errorf("dropping the database an earlier backup could not upload: %v; using the storage's instead\n", err)
			os.Remove(work)
			d = nil
			continue
		}
		s.env.printf("Database from the local copy that an earlier backup could not upload\n")
		dropCopies(s.workDir) // older than it
	}
	return d, nil
}

// keepDumps is how many full dumps stay in the storage.
const keepDumps = 3

// pruneDumps deletes, after the full dump db/<n> is saved, the dumps older
// than the keepDumps newest and every delta: those were on older dumps.
func (s *session) pruneDumps(ctx context.Context, n int64) error {
	objs, err := s.st.List(ctx, meta.DBPrefix)
	if err != nil {
		return err
	}
	for _, o := range objs {
		_, isDelta, _ := deltaOrDump(o.Name)
		if dn, ok := meta.ParseDBName(o.Name); (ok && dn <= n-keepDumps) || isDelta {
			if err := s.st.Delete(ctx, o.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// deltaOrDump tells what a name under db/ is.
func deltaOrDump(name string) (isDump, isDelta bool, n int64) {
	if n, ok := meta.ParseDBName(name); ok {
		return true, false, n
	}
	if base, _, _, ok := meta.ParseDeltaName(name); ok {
		return false, true, base
	}
	return false, false, 0
}
