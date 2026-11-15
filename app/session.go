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
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// session is what every command on an initialized storage starts from:
// the config, the storage, the verified meta, the host key and the
// signer. The keys come from the config (keysFromConfig) or from the
// password (keysFromPassword): a host restoring after a loss has only the
// latter.
type session struct {
	env     *Env
	cfg     *config.Config
	st      storage.Backend
	meta    *meta.Meta
	metaRaw []byte         // the object as read, for replicate
	hk      *crypt.HostKey // nil without keys: names stay encrypted
	signer  *crypt.Signer  // nil without keys
	signPub [32]byte       // verifies the dumps: the signer's, or meta's word
	workDir string         // the config's directory: database copy, local lock
	phase   func(string)   // tells the display of backup what is going on, nil without one
	// uploading is the upload of the database going on, if any: it
	// shows the failed attempts of the storage too.
	uploading atomic.Pointer[uploadProgress]
}

// setPhase tells the display, if any, what is going on.
func (s *session) setPhase(phase string) {
	if s.phase != nil {
		s.phase(phase)
	}
}

// newSession loads the config, opens the storage and reads meta, not yet
// verified: the key to verify it with is chosen by the caller.
func newSession(ctx context.Context, env *Env) (*session, error) {
	cfg, st, err := open(env)
	if err != nil {
		return nil, err
	}
	s := &session{env: env, cfg: cfg, st: st, workDir: filepath.Dir(cfg.Path)}
	if s3, ok := st.(*storage.S3); ok {
		s3.Warn = func(msg string) { env.errorf("%s\n", msg) }
		s3.Retry = s.retried
	}
	data, err := readSmall(ctx, st, meta.MetaName)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, fmt.Errorf("storage %s has no %s: not initialized, or the wrong place", cfg.Storage, meta.MetaName)
	}
	if err != nil {
		return nil, err
	}
	if s.meta, err = meta.Decode(data); err != nil {
		return nil, err
	}
	s.metaRaw = data
	return s, nil
}

// openSession is a session with the keys of the config.
func openSession(ctx context.Context, env *Env) (*session, error) {
	s, err := newSession(ctx, env)
	if err != nil {
		return nil, err
	}
	return s, s.keysFromConfig()
}

func (s *session) keysFromConfig() error {
	if !s.cfg.HasKeys {
		return fmt.Errorf("config %s has no keys: run init or connect first", s.cfg.Path)
	}
	s.hk, s.signer = crypt.HostKeyFrom(s.cfg.HK), crypt.NewSigner(s.cfg.SignSeed)
	s.signPub = s.signer.Public()
	if err := s.meta.Verify(s.signPub); err != nil {
		return fmt.Errorf("storage %s was not initialized with the keys of %s: %w", s.cfg.Storage, s.cfg.Path, err)
	}
	return nil
}

// keysFromMeta is for commands that need no keys, check and replicate:
// the dumps are verified by the key meta names, which only says they
// and meta come from one signer, and names stay encrypted. With keys in
// the config they are used instead.
func (s *session) keysFromMeta() error {
	if s.cfg.HasKeys {
		return s.keysFromConfig()
	}
	s.signPub = [32]byte(s.meta.SignPub)
	if err := s.meta.Verify(s.signPub); err != nil {
		return err
	}
	return nil
}

// keysFromPassword asks for the password, derives the secrets, verifies
// meta with them and unseals the host key. The secrets are what reads
// content.
func (s *session) keysFromPassword(prompt string) (*crypt.Secrets, error) {
	password, err := s.env.password(prompt)
	if err != nil {
		return nil, err
	}
	defer clear(password)
	secrets, err := s.env.derive(password, s.meta.KDF)
	if err != nil {
		return nil, err
	}
	s.signer = crypt.NewSigner(secrets.SignSeed)
	s.signPub = s.signer.Public()
	if err := s.meta.Verify(s.signPub); err != nil {
		return nil, fmt.Errorf("wrong password, or %s was not written by the owner of this password: %w", meta.MetaName, err)
	}
	hk, err := secrets.Open(s.meta.HKSealed)
	if err != nil {
		return nil, fmt.Errorf("%s: hk_sealed: %w", meta.MetaName, err)
	}
	if len(hk) != 32 {
		return nil, fmt.Errorf("%s: hk_sealed opens to %d bytes, want 32", meta.MetaName, len(hk))
	}
	s.hk = crypt.HostKeyFrom([32]byte(hk))
	return secrets, nil
}

// Locks

// lockLocal takes an exclusive flock on a file in the work directory, so
// that two runs with one config do not race. The lock lasts until the
// file is closed.
func (s *session) lockLocal() (*os.File, error) {
	path := filepath.Join(s.workDir, "lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another simple-backuper holds %s: %w", path, err)
	}
	return f, nil
}

// lockStorage writes the lock object, refusing while another run holds
// one that is not stale. It is called with the local flock held, so a
// lock of this host and this work directory is a leftover of a run that
// died, and is taken over at once: a crashed backup continues without
// waiting for the lock to expire. The returned function removes it.
func (s *session) lockStorage(ctx context.Context, now time.Time) (func(), error) {
	host, _ := os.Hostname()
	data, err := readSmall(ctx, s.st, meta.LockName)
	switch {
	case err == nil:
		l, err := meta.DecodeLock(data)
		if err != nil {
			return nil, err
		}
		switch {
		case l.Host == host && l.Dir == s.workDir:
			s.env.errorf("taking over the lock a stopped run of this host left at %s\n", l.Started)
		case !l.Expired(now):
			return nil, fmt.Errorf("storage %s is locked by host %q since %s; a lock expires after %v", s.cfg.Storage, l.Host, l.Started, meta.LockTTL)
		default:
			s.env.errorf("ignoring the stale lock of host %q since %s\n", l.Host, l.Started)
		}
	case !errors.Is(err, storage.ErrNotFound):
		return nil, err
	}
	l := meta.NewLock(host, now)
	l.Dir = s.workDir
	lock := l.Encode()
	if err := s.st.Put(ctx, meta.LockName, bytes.NewReader(lock), int64(len(lock))); err != nil {
		return nil, err
	}
	return func() {
		// The run may be ending because ctx was cancelled.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.st.Delete(ctx, meta.LockName); err != nil {
			s.env.errorf("remove %s: %v\n", meta.LockName, err)
		}
	}, nil
}

// Database dumps

// dump is a db/<n> object.
type dump struct{ n, size int64 }

// dumps lists the database dumps in the storage, oldest first.
func (s *session) dumps(ctx context.Context) ([]dump, error) {
	objs, err := s.st.List(ctx, meta.DBPrefix)
	if err != nil {
		return nil, err
	}
	var out []dump
	for _, o := range objs {
		if n, ok := meta.ParseDBName(o.Name); ok {
			out = append(out, dump{n, o.Size})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].n < out[j].n })
	return out, nil
}

// The database is worked on as workDB in the work directory. After a
// successful upload the file is renamed to name the dump it equals, and
// the next run opens it instead of downloading when that dump is still
// the newest. A leftover workDB is a crashed run's and is discarded.
const workDB = "db.sqlite"

func copyName(d dump) string { return fmt.Sprintf("db-%d-%d.sqlite", d.n, d.size) }

// loadDB opens the database as of the newest dump: the local copy when
// it is exactly that dump, else the dump downloaded and verified. With no
// dump the database is new.
func (s *session) loadDB(ctx context.Context, dumps []dump) (*db.DB, error) {
	work := filepath.Join(s.workDir, workDB)
	if err := os.Remove(work); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var d *db.DB
	var err error
	if len(dumps) == 0 {
		d, err = db.Open(work)
	} else {
		latest := dumps[len(dumps)-1]
		d, err = s.openCopy(latest, work)
		if d == nil && err == nil {
			d, err = s.downloadDB(ctx, latest, work)
		}
	}
	if err != nil {
		return nil, err
	}
	dropCopies(s.workDir) // whatever remains is not the newest dump
	return d, nil
}

// openCopy opens the local copy of a dump if there is one, moving it to
// work. A copy that does not open is dropped: nil, nil means download.
func (s *session) openCopy(latest dump, work string) (*db.DB, error) {
	copy := filepath.Join(s.workDir, copyName(latest))
	if err := os.Rename(copy, work); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	d, err := db.Open(work)
	if err != nil {
		s.env.errorf("local copy of %s: %v; downloading instead\n", meta.DBName(latest.n), err)
		os.Remove(work)
		return nil, nil
	}
	s.env.printf("Database %s from the local copy\n", meta.DBName(latest.n))
	return d, nil
}

// downloadDB fetches a dump into a file next to work, verifies its
// signature before parsing a byte of it, and loads it into work.
func (s *session) downloadDB(ctx context.Context, o dump, work string) (*db.DB, error) {
	name := meta.DBName(o.n)
	s.env.printf("Downloading %s, %s\n", name, fmtSize(o.size))
	r, err := s.st.Get(ctx, name, 0, -1)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	tmp := work + ".dump"
	f, err := os.Create(tmp)
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp)
	defer f.Close()
	var src io.Reader = r
	if s.phase != nil {
		src = &downloadProgress{r: r, name: name, total: o.size, start: time.Now(), phase: s.phase}
	}
	n, err := io.Copy(f, src)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	s.setPhase("loading the database")
	if n != o.size {
		return nil, fmt.Errorf("download %s: got %d bytes, listed as %d", name, n, o.size)
	}
	if n < crypt.SigLen {
		return nil, fmt.Errorf("%s: %d bytes is shorter than a signature, %d", name, n, crypt.SigLen)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	h := sha512.New()
	if _, err := io.CopyN(h, f, n-crypt.SigLen); err != nil {
		return nil, err
	}
	sig := make([]byte, crypt.SigLen)
	if _, err := io.ReadFull(f, sig); err != nil {
		return nil, err
	}
	if err := crypt.VerifyDigest(s.signPub, [64]byte(h.Sum(nil)), sig); err != nil {
		return nil, badSignature{fmt.Errorf("storage %s: %s was not signed by this host's key: %w; if a change of password was cut short, run rekey again", s.cfg.Storage, name, err)}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return db.Load(io.LimitReader(f, n-crypt.SigLen), work)
}

// downloadProgress tells the display how a download goes, at most every
// publishEvery: a large database takes a while on a slow link.
type downloadProgress struct {
	r           io.Reader
	name        string
	total, n    int64
	start, last time.Time
	phase       func(string)
}

func (p *downloadProgress) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.n += int64(n)
	if now := time.Now(); now.Sub(p.last) >= publishEvery {
		p.last = now
		text := fmt.Sprintf("downloading %s: %s of %s", p.name, fmtSize(p.n), fmtSize(p.total))
		if secs := now.Sub(p.start).Seconds(); secs >= 1 {
			text += fmt.Sprintf(", %s/s", fmtSize(int64(float64(p.n)/secs)))
		}
		p.phase(text)
	}
	return n, err
}

// badSignature is a dump that does not verify: rekey tells it from other
// failures.
type badSignature struct{ error }

func (b badSignature) Unwrap() error { return b.error }

// retried tells about a failed attempt of a request to the storage, which
// the client sends again: as a message, and in the phase while the
// database goes up.
func (s *session) retried(r storage.Retry) {
	s.env.errorf("%s\n", r)
	if p := s.uploading.Load(); p != nil {
		p.retried(r)
	}
}

// uploadProgress tells the display how an upload of the database goes:
// the bytes handed to the storage, and the last failed attempt until the
// next bytes go, which they do once the part it was of has landed.
type uploadProgress struct {
	r     io.Reader
	name  string
	start time.Time
	phase func(string)

	mu     sync.Mutex
	n      int64
	last   time.Time
	failed string
}

func (p *uploadProgress) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.mu.Lock()
	defer p.mu.Unlock()
	if n > 0 {
		p.n += int64(n)
		p.failed = ""
	}
	if now := time.Now(); now.Sub(p.last) >= publishEvery {
		p.last = now
		p.show(now)
	}
	return n, err
}

func (p *uploadProgress) retried(r storage.Retry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failed = fmt.Sprintf("attempt %d of %d failed: %s", r.Attempt, r.Of, r.Why)
	if r.Part > 0 {
		p.failed = fmt.Sprintf("part %d, %s", r.Part, p.failed)
	}
	p.show(time.Now())
}

func (p *uploadProgress) show(now time.Time) {
	text := fmt.Sprintf("uploading %s: %s", p.name, fmtSize(p.n))
	if secs := now.Sub(p.start).Seconds(); secs >= 1 {
		text += fmt.Sprintf(", %s/s", fmtSize(int64(float64(p.n)/secs)))
	}
	if p.failed != "" {
		text += "; " + p.failed
	}
	p.phase(text)
}

// dropCopies removes the local copies of dumps: after connect or rekey
// they may name a dump another host has since replaced.
func dropCopies(workDir string) {
	stale, _ := filepath.Glob(filepath.Join(workDir, "db-*.sqlite"))
	for _, p := range stale {
		os.Remove(p)
	}
}

// uploadDB signs and uploads the database as db/<n> as one stream and
// returns the size of the object.
func (s *session) uploadDB(ctx context.Context, d *db.DB, n int64) (int64, error) {
	pr, pw := io.Pipe()
	type result struct {
		size int64
		err  error
	}
	done := make(chan result, 1)
	go func() {
		h := sha512.New()
		cw := &countWriter{w: io.MultiWriter(pw, h)}
		err := d.Dump(cw)
		if err == nil {
			_, err = pw.Write(s.signer.SignDigest([64]byte(h.Sum(nil))))
		}
		pw.CloseWithError(err)
		done <- result{cw.n + crypt.SigLen, err}
	}()
	var src io.Reader = pr
	if s.phase != nil {
		p := &uploadProgress{r: pr, name: meta.DBName(n), start: time.Now(), phase: s.phase}
		s.uploading.Store(p)
		defer s.uploading.Store(nil)
		src = p
	}
	err := s.st.Put(ctx, meta.DBName(n), src, -1)
	pr.Close() // unblocks the dump if Put gave up early
	res := <-done
	// Put's error first: when it gives up, the dump fails only for
	// writing into the closed pipe; when the dump fails, Put has its error.
	if err != nil {
		return 0, err
	}
	if res.err != nil {
		return 0, res.err
	}
	return res.size, nil
}

// keepCopy renames the closed work database to name the dump it equals.
func (s *session) keepCopy(d dump) error { return s.keepWork(copyName(d)) }

// keepWork renames the closed work database, after making sure it is on
// disk.
func (s *session) keepWork(name string) error {
	work := filepath.Join(s.workDir, workDB)
	f, err := os.Open(work)
	if err != nil {
		return err
	}
	err = f.Sync()
	f.Close()
	if err != nil {
		return err
	}
	return os.Rename(work, filepath.Join(s.workDir, name))
}

// A backup that could not upload its database keeps it as unsavedName
// instead: everything that landed is in it, so it agrees with the
// storage, and the next backup continues from it rather than from the
// newest dump, which would leave the parts uploaded since to be deleted
// as strays. The name binds it to that dump, {0, 0} for none, and to the
// storage's meta, which a new init or a rekey changes: with any other it
// is of no use and the next backup drops it. Only backup takes it; the
// other commands read what the storage has.
func unsavedName(newest dump, metaRaw []byte) string {
	h := sha256.Sum256(metaRaw)
	return fmt.Sprintf("unsaved-%d-%d-%x.sqlite", newest.n, newest.size, h[:8])
}

// loadUnsaved opens the database an earlier backup on this host kept for
// lack of an upload, if it continues the newest dump of this storage.
// nil, nil means there is none to continue from.
func (s *session) loadUnsaved(dumps []dump) (*db.DB, error) {
	var newest dump
	if len(dumps) > 0 {
		newest = dumps[len(dumps)-1]
	}
	want := filepath.Join(s.workDir, unsavedName(newest, s.metaRaw))
	kept, err := filepath.Glob(filepath.Join(s.workDir, "unsaved-*.sqlite"))
	if err != nil {
		return nil, err
	}
	var d *db.DB
	for _, p := range kept {
		if p != want {
			s.env.errorf("dropping %s: the database an earlier backup could not upload, made for another state of the storage\n", p)
			os.Remove(p)
			continue
		}
		work := filepath.Join(s.workDir, workDB)
		if err := os.Rename(p, work); err != nil {
			return nil, err
		}
		if d, err = db.Open(work); err != nil {
			s.env.errorf("the database an earlier backup could not upload: %v; using the storage's instead\n", err)
			os.Remove(work)
			d = nil
			continue
		}
		s.env.printf("Database from the local copy that an earlier backup could not upload\n")
		dropCopies(s.workDir) // older than it
	}
	return d, nil
}

// keepDumps is how many db/<n> objects stay in the storage.
const keepDumps = 3

// pruneDumps deletes the dumps older than the keepDumps newest, n being
// the newest.
func (s *session) pruneDumps(ctx context.Context, dumps []dump, n int64) error {
	for _, d := range dumps {
		if d.n <= n-keepDumps {
			if err := s.st.Delete(ctx, meta.DBName(d.n)); err != nil {
				return err
			}
		}
	}
	return nil
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
