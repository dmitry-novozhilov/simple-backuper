package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

// RekeyOptions are the options of Rekey.
type RekeyOptions struct {
	TUI bool // show the progress on a full screen instead of a status line

	prog *progress // tests: what the display would read
}

// Rekey changes the password (spec, section 10): every part key and the
// host key are sealed to the new keys, the dump and meta are signed by
// them. Parts, hashes and names stay. Every other host of the storage
// must connect again afterwards: its keys no longer sign or seal for
// this storage, which its next command tells it.
//
// The order is the dump first, then meta, then the cleanup, so that a run
// cut short is finished by running rekey again with the same passwords:
// meta still takes the current one, the new keys come out the same (see
// crypt.HostKey.RekeySalt), and a dump already signed by them is only
// left to be named in meta. Until meta is written the older dumps stay,
// under the current password, and the database is not kept on this host:
// another command would take it for that of the current keys.
func Rekey(ctx context.Context, env *Env, opts RekeyOptions) error {
	if err := canShow(env, opts.TUI); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s, err := newSession(ctx, env)
	if err != nil {
		return err
	}
	old, err := s.keysFromPassword("Current password: ")
	if err != nil {
		return err
	}
	password, err := env.password("New password: ")
	if err != nil {
		return err
	}
	defer clear(password)
	again, err := env.Password("The new password again: ")
	if err != nil {
		return fmt.Errorf(i18n.T("read password: %w"), err)
	}
	defer clear(again)
	if !bytes.Equal(password, again) {
		return errors.New(i18n.T("the new passwords differ"))
	}
	newKDF := crypt.NewKDFParams
	if env.KDF != nil {
		newKDF = env.KDF
	}
	kdf := newKDF()
	kdf.Salt = s.hk.RekeySalt(s.meta.KDF.Salt)
	secrets, err := env.derive(password, kdf)
	if err != nil {
		return err
	}
	signer := crypt.NewSigner(secrets.SignSeed)

	prog := opts.prog
	if prog == nil {
		prog = newProgress()
	}
	disp, err := s.show(opts.TUI, prog, cancel, "rekey", s.cfg.Storage, "")
	if err != nil {
		return err
	}
	defer disp.stop()
	env = s.env
	var finishing bool
	flock, err := s.lockLocal()
	if err != nil {
		return err
	}
	defer flock.Close()
	unlock, err := s.lockStorage(ctx, time.Now())
	if err != nil {
		return err
	}
	defer unlock()
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	var saved int64 // the full dump that holds the database now
	if !st.empty() {
		s.setPhase("loading the database")
		// From the storage, whose signature tells whether a rekey cut
		// short has sealed it already, not from a local copy.
		dropCopies(s.workDir)
		d, err := s.loadDB(ctx, st)
		var bad badSignature
		resumed := errors.As(err, &bad)
		if resumed {
			current := s.signPub
			s.signPub = signer.Public()
			d, err = s.loadDB(ctx, st)
			switch {
			case err == nil:
				finishing = true
			case errors.As(err, &bad):
				s.signPub = current
				return cutByOther(s.cfg.Storage, st.dumps)
			}
		}
		if err != nil {
			return err
		}
		saved = st.newest().n
		if !resumed {
			s.setPhase("sealing the keys to the new password")
			if err := reseal(d, old, secrets); err != nil {
				d.Close()
				return err
			}
			s.signer = signer
			// The deltas go into the full dump: they are signed by the
			// old key. A backup cut short names it.
			last, err := d.LastN()
			if err == nil {
				saved = max(saved, last)
				_, err = s.uploadDB(ctx, d, saved)
			}
			if err != nil {
				d.Close()
				return err
			}
		}
		if err := d.Close(); err != nil {
			return err
		}
	}
	s.setPhase("writing " + meta.MetaName)
	hk := s.hk.Bytes()
	signPub := signer.Public()
	m := &meta.Meta{Format: meta.Format, KDF: kdf, CDC: s.meta.CDC, SignPub: signPub[:], HKSealed: crypt.Seal(secrets.EncPub, hk[:])}
	data, err := m.Encode(signer)
	if err != nil {
		return err
	}
	if err := s.st.Put(ctx, meta.MetaName, bytes.NewReader(data), int64(len(data))); err != nil {
		return fmt.Errorf("%w; run rekey again with the same passwords to finish", err)
	}
	if saved > 0 {
		// The other dumps and the deltas are signed by the old key:
		// useless now.
		s.setPhase("deleting the dumps the old keys signed")
		objs, err := s.st.List(ctx, meta.DBPrefix)
		if err != nil {
			env.errorf("list the dumps the old keys signed: %v\n", err)
		}
		for _, o := range objs {
			if o.Name != meta.DBName(saved) {
				if err := s.st.Delete(ctx, o.Name); err != nil {
					env.errorf("delete %s, which the old keys signed: %v\n", o.Name, err)
				}
			}
		}
		if err := s.keepCopy(); err != nil {
			env.errorf("keep a local copy of the database: %v\n", err)
		}
	}
	if err := config.WriteKeys(s.cfg.Path, secrets.EncPub, secrets.SignSeed, hk); err != nil {
		return fmt.Errorf("%w; the storage is rekeyed, connect writes the keys again", err)
	}
	disp.stop()
	if finishing {
		env.printf("The database was already sealed to the new password: a rekey cut short is finished\n")
	}
	env.printf("Storage %s is sealed to the new password, the keys are in %s.\n", s.cfg.Storage, s.cfg.Path)
	env.printf("Every other host of this storage must remove enc_pub, sign_seed and hk from its config and run connect with the new password.\n")
	return nil
}

// cutByOther is the refusal when the newest dump is signed neither by the
// current keys nor by those of the new password given: a rekey cut short
// sealed it to another new password.
func cutByOther(storage string, dumps []dump) error {
	latest := meta.DBName(dumps[len(dumps)-1].n)
	msg := fmt.Sprintf("storage %s: %s is signed neither by the current keys nor by those of this new password: a rekey cut short has sealed it to another new password; run rekey again with that one", storage, latest)
	if len(dumps) > 1 {
		msg += fmt.Sprintf(". If it is lost, delete %s from the storage: backups go on from %s under the current password, and the next backup stores again what has changed since", latest, meta.DBName(dumps[len(dumps)-2].n))
	}
	return errors.New(msg)
}

// reseal is rekey's work on the database: the keys of runs are sealed to
// the new password, and the keys of parts' own, written before keys of
// runs, are wrapped under a new key of a run (spec, section 3), which
// takes 32 bytes a part rather than 80.
func reseal(d *db.DB, old, secrets *crypt.Secrets) error {
	run := crypt.RandomKey()
	runN, err := d.AddKey(crypt.Seal(secrets.EncPub, run[:]))
	if err != nil {
		return err
	}
	var seq int64
	err = d.Rekey(func(n int64, sealed []byte) ([]byte, error) {
		if n == runN {
			return sealed, nil
		}
		key, err := old.Open(sealed)
		if err != nil {
			return nil, fmt.Errorf("key %d: %w", n, err)
		}
		return crypt.Seal(secrets.EncPub, key), nil
	}, func(id [32]byte, sealed []byte) (db.PartKey, error) {
		own, err := old.Open(sealed)
		if err != nil {
			return db.PartKey{}, fmt.Errorf("part %x: %w", id, err)
		}
		if len(own) != 32 {
			return db.PartKey{}, fmt.Errorf("part %x: a key of %d bytes", id, len(own))
		}
		seq++
		return db.PartKey{Run: runN, Seq: seq, Wrapped: crypt.WrapKey(run, seq, [32]byte(own))}, nil
	})
	if err != nil {
		return err
	}
	return d.PruneKeys()
}
