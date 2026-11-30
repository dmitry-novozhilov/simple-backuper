package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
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
	phase   func(string)   // tells the display what is going on, nil without one
	// uploading is the upload of the database going on, if any: it
	// shows the failed attempts of the storage too.
	uploadPhase func(string, int64, int64)
	uploading   atomic.Pointer[uploadProgress]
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
		s3.Warn = func(msg string) { s.env.errorf("%s\n", msg) } // through the display once it is up
		s3.Retry = s.retried
	}
	data, err := readSmall(ctx, st, meta.MetaName)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, fmt.Errorf(i18n.T("storage %s has no %s: not initialized, or the wrong place"), cfg.Storage, meta.MetaName)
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
		return fmt.Errorf(i18n.T("config %s has no keys: run init or connect first"), s.cfg.Path)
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
		return nil, fmt.Errorf(i18n.T("wrong password, or %s was not written by the owner of this password: %w"), meta.MetaName, err)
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
		text := fmt.Sprintf(i18n.T("downloading %s: %s of %s"), p.name, fmtSize(p.n), fmtSize(p.total))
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
	total    int64
	measured func(string, int64, int64)
	r        io.Reader
	name     string
	start    time.Time
	phase    func(string)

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
	if now := time.Now(); now.Sub(p.last) >= publishEvery || (n > 0 && p.n == p.total) {
		p.last = now
		p.show(now)
	}
	return n, err
}

func (p *uploadProgress) retried(r storage.Retry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failed = fmt.Sprintf(i18n.T("attempt %d of %d failed: %s"), r.Attempt, r.Of, r.Why)
	if r.Part > 0 {
		p.failed = fmt.Sprintf(i18n.T("part %d, %s"), r.Part, p.failed)
	}
	p.show(time.Now())
}

func (p *uploadProgress) show(now time.Time) {
	var text string
	if p.total > 0 {
		text = fmt.Sprintf(i18n.T("uploading %s: %s of %s"), p.name, fmtSize(p.n), fmtSize(p.total))
	} else {
		text = fmt.Sprintf(i18n.T("uploading %s: %s"), p.name, fmtSize(p.n))
	}
	if secs := now.Sub(p.start).Seconds(); secs >= 1 {
		text += fmt.Sprintf(", %s/s", fmtSize(int64(float64(p.n)/secs)))
	}
	if p.failed != "" {
		text += "; " + p.failed
	}
	if p.measured != nil {
		p.measured(text, p.n, p.total)
	} else {
		p.phase(text)
	}
}

// dropCopies removes the local copies of dumps: after connect or rekey
// they may name a dump another host has since replaced.
func dropCopies(workDir string) {
	stale, _ := filepath.Glob(filepath.Join(workDir, "db-*.sqlite"))
	for _, p := range stale {
		os.Remove(p)
	}
}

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

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
