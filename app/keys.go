package app

import (
	"fmt"

	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/part"
)

// Keys of parts (spec, section 3): a backup draws one key for its run,
// seals it to enc_pub into the table keys on its first part, and derives
// the key of each part it writes from it and a number. The host forgets it
// at the end of the run, as it forgot each part's key before.
type runKey struct {
	key [32]byte
	n   int64 // its row in keys, 0 until the first part
	seq int64 // the number of the last part
}

// partKey gives the key of a new part and how the database derives it.
func (b *backup) partKey() (part.Key, db.PartKey, error) {
	if b.run.n == 0 {
		b.run.key = crypt.RandomKey()
		n, err := b.d.AddKey(crypt.Seal(b.cfg.EncPub, b.run.key[:]))
		if err != nil {
			return part.Key{}, db.PartKey{}, err
		}
		b.run.n = n
	}
	b.run.seq++
	k, err := crypt.PartKey(b.run.key, b.run.seq, nil)
	return part.Key(k), db.PartKey{Run: b.run.n, Seq: b.run.seq}, err
}

// partKeys unseals the keys of parts with the password's secrets,
// unsealing the key of each run once.
type partKeys struct {
	secrets *crypt.Secrets
	d       *db.DB
	runs    map[int64][32]byte
}

func newPartKeys(secrets *crypt.Secrets, d *db.DB) *partKeys {
	return &partKeys{secrets, d, map[int64][32]byte{}}
}

func (pk *partKeys) of(p *db.Part) (part.Key, error) {
	if p.Key.Sealed != nil {
		key, err := pk.secrets.Open(p.Key.Sealed)
		if err != nil {
			return part.Key{}, fmt.Errorf("part %x: %w", p.ID, err)
		}
		return part.Key(key), nil
	}
	run, ok := pk.runs[p.Key.Run]
	if !ok {
		sealed, err := pk.d.Key(p.Key.Run)
		if err != nil {
			return part.Key{}, fmt.Errorf("part %x: %w", p.ID, err)
		}
		key, err := pk.secrets.Open(sealed)
		if err != nil {
			return part.Key{}, fmt.Errorf("part %x: key %d: %w", p.ID, p.Key.Run, err)
		}
		run = [32]byte(key)
		pk.runs[p.Key.Run] = run
	}
	k, err := crypt.PartKey(run, p.Key.Seq, p.Key.Wrapped)
	if err != nil {
		return part.Key{}, fmt.Errorf("part %x: %w", p.ID, err)
	}
	return part.Key(k), nil
}
