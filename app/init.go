package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// Init creates a storage: asks for a password twice, generates the salt
// and the host key, writes meta and adds the keys to the config. The
// storage must be empty and the config must have no keys yet. A bucket
// that does not exist is created.
func Init(ctx context.Context, env *Env) error {
	cfg, st, err := open(env)
	if err != nil {
		return err
	}
	if cfg.HasKeys {
		return fmt.Errorf(i18n.T("config %s already holds keys: remove enc_pub, sign_seed and hk to init another storage"), cfg.Path)
	}
	objs, err := st.List(ctx, "")
	if mk, ok := st.(storage.BucketMaker); ok && errors.Is(err, storage.ErrNoBucket) {
		if err := mk.MakeBucket(ctx); err != nil {
			return fmt.Errorf("%w; if the key may not create buckets, create this one on the server and let the key read and write it", err)
		}
		env.printf("Created the bucket of %s\n", cfg.Storage)
		objs, err = nil, nil
	}
	if err != nil {
		return err
	}
	if len(objs) > 0 {
		return fmt.Errorf(i18n.T("storage %s is not empty: %d objects, the first is %s; connect joins an existing storage"), cfg.Storage, len(objs), objs[0].Name)
	}

	password, err := env.password("Password for the new storage: ")
	if err != nil {
		return err
	}
	defer clear(password)
	again, err := env.Password("The same password again: ")
	if err != nil {
		return fmt.Errorf(i18n.T("read password: %w"), err)
	}
	defer clear(again)
	if !bytes.Equal(password, again) {
		return errors.New(i18n.T("the passwords differ"))
	}

	newKDF := crypt.NewKDFParams
	if env.KDF != nil {
		newKDF = env.KDF
	}
	m := &meta.Meta{Format: meta.Format, KDF: newKDF(), CDC: env.CDC}
	if m.CDC == (cdc.Params{}) {
		m.CDC = cdc.Default
	}
	secrets, err := env.derive(password, m.KDF)
	if err != nil {
		return err
	}
	signer := crypt.NewSigner(secrets.SignSeed)
	signPub := signer.Public()
	m.SignPub = signPub[:]
	hk := crypt.NewHostKey().Bytes()
	m.HKSealed = crypt.Seal(secrets.EncPub, hk[:])
	data, err := m.Encode(signer)
	if err != nil {
		return err
	}
	if err := st.Put(ctx, meta.MetaName, bytes.NewReader(data), int64(len(data))); err != nil {
		return err
	}
	if err := config.WriteKeys(cfg.Path, secrets.EncPub, secrets.SignSeed, hk); err != nil {
		return fmt.Errorf(i18n.T("%w; meta is already in the storage, connect writes the keys again"), err)
	}
	env.printf("Storage %s is initialized, the keys are in %s.\n", cfg.Storage, cfg.Path)
	env.printf("The password is the only way to read the backups: nothing in the storage or on this host recovers it.\n")
	return nil
}
