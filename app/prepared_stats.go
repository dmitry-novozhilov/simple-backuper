package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

// PreparedStatistics is a locale-independent snapshot of a finished backup.
// It is separate from the measurements used to choose compression levels.
type PreparedStatistics struct {
	History     *db.StorageStats
	Compression *compressionReport
}

// CompressionTables renders the saved measurements in the current locale.
// It never reads the database or accesses the archive.
func (p *PreparedStatistics) CompressionTables(deliver func(string, [][]string)) {
	if p.Compression != nil {
		p.Compression.render(&Env{Stdout: io.Discard, ReportTable: deliver})
	}
}

func statisticsCache(cfg *config.Config) (path, name string) {
	// The config directory may contain several configs. Bind the data to
	// both the storage address and the archive's signing identity.
	pub := crypt.NewSigner(cfg.SignSeed).Public()
	id := sha256.Sum256(append(pub[:], cfg.Storage...))
	name = fmt.Sprintf("statistics-v1-%x", id[:16])
	return filepath.Join(filepath.Dir(cfg.Path), name+".cache"), name
}

func readStatistics(cfg *config.Config) (*PreparedStatistics, error) {
	if !cfg.HasKeys {
		return nil, nil
	}
	path, name := statisticsCache(cfg)
	sealed, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	raw, err := crypt.HostKeyFrom(cfg.HK).OpenBlob(name, sealed)
	if err != nil {
		return nil, nil // Invalid cache, e.g. an interrupted write or changed key.
	}
	var snapshot PreparedStatistics
	if json.Unmarshal(raw, &snapshot) != nil || snapshot.History == nil || snapshot.Compression == nil {
		return nil, nil
	}
	return &snapshot, nil
}

// ReadPreparedStatistics only reads local files. A nil snapshot means there
// is no prepared data for the selected storage.
func ReadPreparedStatistics(configPath string) (*PreparedStatistics, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	return readStatistics(cfg)
}

// saveStatistics publishes both reports together, under the local lock.
func (s *session) saveStatistics(snapshot *PreparedStatistics) error {
	path, name := statisticsCache(s.cfg)
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.workDir, ".statistics-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(s.hk.SealBlob(name, data))
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s *session) collectStatistics(ctx context.Context, d *db.DB) (*PreparedStatistics, error) {
	s.setPhase("counting the oldest retained file versions")
	history, err := d.StorageStats(ctx, time.Now())
	if err != nil {
		return nil, err
	}
	result := &PreparedStatistics{History: history}
	if s.hk != nil {
		result.Compression, err = s.collectCompression(ctx, d, nil)
	}
	if err == nil {
		err = ctx.Err()
	}
	return result, err
}

// LoadStatistics returns prepared data if possible. On a cache miss, it
// reads the latest finished dump (not in-progress checkpoint deltas) and
// prepares both reports once. Without host keys only history is available.
func LoadStatistics(ctx context.Context, env *Env) (*PreparedStatistics, error) {
	if snapshot, err := ReadPreparedStatistics(env.ConfigPath); snapshot != nil || err != nil {
		return snapshot, err
	}
	s, err := newSession(ctx, env)
	if err != nil {
		return nil, err
	}
	if err := s.keysFromMeta(); err != nil {
		return nil, err
	}
	lock, err := s.lockLocal()
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if snapshot, err := readStatistics(s.cfg); snapshot != nil || err != nil {
		return snapshot, err
	}
	st, err := s.state(ctx)
	if err != nil {
		return nil, err
	}
	if st.newest().n == 0 {
		return nil, fmt.Errorf(i18n.T("storage %s holds no backups"), s.cfg.Storage)
	}
	st.deltas = nil
	d, err := s.loadDB(ctx, st)
	if err != nil {
		return nil, err
	}
	defer func() {
		d.Close()
		if err := s.keepCopy(); err != nil {
			env.errorf("keep a local copy of the database: %v\n", err)
		}
	}()
	snapshot, err := s.collectStatistics(ctx, d)
	if err == nil && s.hk != nil {
		if saveErr := s.saveStatistics(snapshot); saveErr != nil {
			env.errorf("save prepared statistics: %v\n", saveErr)
		}
	}
	return snapshot, err
}

// A failed refresh leaves a cache miss, not statistics for the previous
// backup masquerading as the current result.
func (s *session) updateStatistics(ctx context.Context, d *db.DB) error {
	snapshot, err := s.collectStatistics(ctx, d)
	if err == nil {
		err = s.saveStatistics(snapshot)
	}
	if err != nil {
		path, _ := statisticsCache(s.cfg)
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	return err
}
