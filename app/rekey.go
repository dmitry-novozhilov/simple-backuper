package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
)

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
func Rekey(ctx context.Context, env *Env) error {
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
		return fmt.Errorf("read password: %w", err)
	}
	defer clear(again)
	if !bytes.Equal(password, again) {
		return errors.New("the new passwords differ")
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
	dumps, err := s.dumps(ctx)
	if err != nil {
		return err
	}
	var latest dump
	if len(dumps) > 0 {
		latest = dumps[len(dumps)-1]
		// From the storage, whose signature tells whether a rekey cut
		// short has sealed it already, not from a local copy.
		dropCopies(s.workDir)
		d, err := s.loadDB(ctx, dumps)
		var bad badSignature
		resumed := errors.As(err, &bad)
		if resumed {
			current := s.signPub
			s.signPub = signer.Public()
			d, err = s.loadDB(ctx, dumps)
			switch {
			case err == nil:
				env.printf("The database is already sealed to the new password, finishing\n")
			case errors.As(err, &bad):
				s.signPub = current
				return cutByOther(s.cfg.Storage, dumps)
			}
		}
		if err != nil {
			return err
		}
		if !resumed {
			err = d.ResealParts(func(id [32]byte, sealed []byte) ([]byte, error) {
				key, err := old.Open(sealed)
				if err != nil {
					return nil, fmt.Errorf("part %x: %w", id, err)
				}
				return crypt.Seal(secrets.EncPub, key), nil
			})
			if err != nil {
				d.Close()
				return err
			}
			s.signer = signer
			if latest.size, err = s.uploadDB(ctx, d, latest.n); err != nil {
				d.Close()
				return err
			}
		}
		if err := d.Close(); err != nil {
			return err
		}
	}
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
	if len(dumps) > 0 {
		// The older dumps are signed by the old key: useless now.
		for _, o := range dumps[:len(dumps)-1] {
			if err := s.st.Delete(ctx, meta.DBName(o.n)); err != nil {
				env.errorf("delete %s, which the old keys signed: %v\n", meta.DBName(o.n), err)
			}
		}
		if err := s.keepCopy(latest); err != nil {
			env.errorf("keep a local copy of the database: %v\n", err)
		}
	}
	if err := config.WriteKeys(s.cfg.Path, secrets.EncPub, secrets.SignSeed, hk); err != nil {
		return fmt.Errorf("%w; the storage is rekeyed, connect writes the keys again", err)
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
