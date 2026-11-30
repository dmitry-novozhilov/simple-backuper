package app

import (
	"context"
	"fmt"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

// Connect joins this host to an existing storage: reads meta, derives the
// keys from the password, verifies the signature, unseals the host key
// and adds the keys to the config.
func Connect(ctx context.Context, env *Env) error {
	cfg, err := loadConfig(env)
	if err != nil {
		return err
	}
	if cfg.HasKeys {
		return fmt.Errorf(i18n.T("config %s already holds keys: remove enc_pub, sign_seed and hk to connect to another storage"), cfg.Path)
	}
	s, err := newSession(ctx, env)
	if err != nil {
		return err
	}
	secrets, err := s.keysFromPassword("Password: ")
	if err != nil {
		return err
	}
	if err := config.WriteKeys(cfg.Path, secrets.EncPub, secrets.SignSeed, s.hk.Bytes()); err != nil {
		return err
	}
	dropCopies(s.workDir)
	env.printf("Connected to %s, the keys are in %s.\n", cfg.Storage, cfg.Path)
	return nil
}
