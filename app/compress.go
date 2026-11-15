package app

import (
	"github.com/dmitry-novozhilov/simple-backuper/compression"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/klauspost/compress/zstd"
)

// statsBlob is the name of the compression statistics among the blobs of
// the database, sealed with the host key (spec, section 5.1).
const statsBlob = "compression"

// loadStats reads the compression statistics of the database for backup
// n. A database without them, as of a new storage, gives empty ones, and
// so do statistics that do not read, with a warning: they only steer the
// compression.
func (s *session) loadStats(d *db.DB, n int64) *compression.Stats {
	st, err := s.readStats(d, n)
	if err != nil {
		s.env.errorf("the compression statistics are not used, they are gathered anew: %v\n", err)
	}
	if st == nil {
		st = s.withMin(compression.New(n))
	}
	return st
}

// withMin applies the threshold of the tests.
func (s *session) withMin(st *compression.Stats) *compression.Stats {
	if s.env.zmin > 0 {
		st.Min = s.env.zmin
	}
	return st
}

// readStats returns the statistics of the database, nil if it has none.
func (s *session) readStats(d *db.DB, n int64) (*compression.Stats, error) {
	sealed, ok, err := d.Blob(statsBlob)
	if err != nil || !ok {
		return nil, err
	}
	plain, err := s.hk.OpenBlob(statsBlob, sealed)
	if err != nil {
		return nil, err
	}
	st, err := compression.Unmarshal(plain, n)
	if err != nil {
		return nil, err
	}
	return s.withMin(st), nil
}

// saveStats puts the compression statistics into the database, before
// each save of it.
func (b *backup) saveStats() error {
	return b.d.SetBlob(statsBlob, b.hk.SealBlob(statsBlob, b.zstats.Marshal()))
}

// encoders are the zstd encoders of a run, one per level used: creating
// one costs more than compressing a small file.
type encoders struct {
	best, fastest *zstd.Encoder
}

func newEncoders() (*encoders, error) {
	best, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	fastest, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		best.Close()
		return nil, err
	}
	return &encoders{best, fastest}, nil
}

// of returns the encoder of a choice, nil to store as is.
func (e *encoders) of(c compression.Choice) *zstd.Encoder {
	switch c {
	case compression.Best:
		return e.best
	case compression.Probe:
		return e.fastest
	}
	return nil
}

func (e *encoders) close() {
	e.best.Close()
	e.fastest.Close()
}
