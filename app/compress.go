package app

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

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

// compressWorkers is how many frames are compressed at once: one per
// core, as the second thread of a core adds little to compressing and
// each goroutine keeps some 50 MiB of an encoder at the best level (spec,
// section 9.5); no more than the processors Go runs on, which the
// GOMAXPROCS variable can lower.
var compressWorkers = workers()

func workers() int {
	n := runtime.GOMAXPROCS(0)
	if c := cores(); c > 0 {
		n = min(n, c)
	}
	return n
}

// cores counts the cores of the machine by the topology Linux gives of
// its processors, 0 when it does not.
func cores() int {
	ids, err := filepath.Glob("/sys/devices/system/cpu/cpu[0-9]*/topology/core_id")
	if err != nil {
		return 0
	}
	seen := map[string]bool{}
	for _, path := range ids {
		core, err := os.ReadFile(path)
		if err != nil {
			return 0
		}
		pkg, err := os.ReadFile(filepath.Join(filepath.Dir(path), "physical_package_id"))
		if err != nil {
			return 0
		}
		seen[strings.TrimSpace(string(pkg))+"/"+strings.TrimSpace(string(core))] = true
	}
	return len(seen)
}

// encoders are the zstd encoders of a run, one per level used: creating
// one costs more than compressing a small file. n goroutines may use each
// at once.
type encoders struct {
	best, fastest *zstd.Encoder
}

func newEncoders(n int) (*encoders, error) {
	best, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithEncoderConcurrency(n))
	if err != nil {
		return nil, err
	}
	fastest, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(n))
	if err != nil {
		best.Close()
		return nil, err
	}
	return &encoders{best, fastest}, nil
}

// rawFrames, for tests, stores every frame as is, as backups before
// section 5.1 did with what the config said not to compress.
var rawFrames bool

// compress compresses a frame of a class as chosen and measures it. It
// returns nil when the choice is to store it as is or when it did not
// shrink. Any goroutine may call it.
func (b *backup) compress(ext, sig string, c compression.Choice, plain []byte) []byte {
	enc := b.enc.best
	switch {
	case rawFrames || c == compression.AsIs:
		return nil
	case c == compression.Probe:
		enc = b.enc.fastest
	}
	z := enc.EncodeAll(plain, nil)
	if len(z) >= len(plain) {
		z = nil
	}
	out := len(plain)
	if z != nil {
		out = len(z)
	}
	b.zstats.Add(ext, sig, int64(len(plain)), int64(out))
	return z
}

func (e *encoders) close() {
	e.best.Close()
	e.fastest.Close()
}
