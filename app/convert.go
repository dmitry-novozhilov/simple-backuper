package app

import (
	"github.com/dmitry-novozhilov/simple-backuper/db"
)

// Names were encrypted as AES-GCM with a derived nonce until 2026-11-15
// and are SIV since, 12 bytes shorter each (spec, section 3). The blob
// namesBlob says a database holds the new ones; loading one without it
// rewrites them all, which the next save of a backup takes to the storage.
const (
	namesBlob = "names"
	namesSIV  = "siv"
)

func (s *session) convertNames(d *db.DB) error {
	v, ok, err := d.Blob(namesBlob)
	if err != nil || ok && string(v) == namesSIV {
		return err
	}
	s.setPhase("rewriting the names in the database in a shorter form")
	defer s.setPhase("")
	err = d.RewriteNames(func(kind db.NameKind, id int64, enc []byte) ([]byte, error) {
		var ctx []byte
		if kind != db.Owner {
			ctx = idCtx(id)
		}
		plain, err := s.hk.DecryptNameV1(ctx, enc)
		if err != nil {
			return nil, err
		}
		return s.hk.EncryptName(ctx, plain), nil
	})
	if err != nil {
		return err
	}
	return d.SetBlob(namesBlob, []byte(namesSIV))
}
