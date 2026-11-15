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
// The order is the dump first, then meta, so that a run cut in between
// is finished by running rekey again: the dump then verifies with the
// new key and only meta is left to write.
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
	if len(dumps) > 0 {
		latest := dumps[len(dumps)-1]
		d, err := s.loadDB(ctx, dumps)
		var bad badSignature
		resumed := errors.As(err, &bad)
		if resumed {
			// Already signed by the new key: a run cut before meta.
			s.signPub = signer.Public()
			if d, err = s.loadDB(ctx, dumps); err == nil {
				env.printf("The database is already sealed to the new password, finishing\n")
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
		d.Close()
		if err := s.keepCopy(latest); err != nil {
			env.errorf("keep a local copy of the database: %v\n", err)
		}
		// The older dumps are signed by the old key: useless now.
		for _, o := range dumps[:len(dumps)-1] {
			if err := s.st.Delete(ctx, meta.DBName(o.n)); err != nil {
				return err
			}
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
		return err
	}
	if err := config.WriteKeys(s.cfg.Path, secrets.EncPub, secrets.SignSeed, hk); err != nil {
		return fmt.Errorf("%w; the storage is rekeyed, connect writes the keys again", err)
	}
	env.printf("Storage %s is sealed to the new password, the keys are in %s.\n", s.cfg.Storage, s.cfg.Path)
	env.printf("Every other host of this storage must remove enc_pub, sign_seed and hk from its config and run connect with the new password.\n")
	return nil
}
