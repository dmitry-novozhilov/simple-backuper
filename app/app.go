// Package app is the commands of the tool (spec, section 10). Each is a
// function of a context and an Env: main parses the command line and
// calls one, tests call them with canned passwords and a cheap KDF.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/dmitry-novozhilov/simple-backuper/storage"
)

// Env is what a command gets from the outside world.
type Env struct {
	ConfigPath string
	Stdout     io.Writer // nil means os.Stdout
	Stderr     io.Writer // nil means os.Stderr
	// Password asks the user for a password; prompt says which one.
	Password func(prompt string) ([]byte, error)
	// KDF returns the Argon2id parameters, salt included, of a new
	// storage. nil means crypt.NewKDFParams; tests pass something cheaper.
	KDF func() crypt.KDFParams
	// CDC is the frame cutting of a new storage; the zero value means
	// cdc.Default. Tests use small frames.
	CDC cdc.Params

	// Progress lets a frontend poll the command's progress. Supply a fresh
	// reader per command. It replaces the implicit terminal status line;
	// stdout and stderr still carry the usual messages and final report.
	Progress *ProgressReader
	// StorageStats receives the result of Stats with Storage set, instead
	// of a rendered report. It runs once on the command goroutine after a
	// successful query and release of the database and its local lock.
	StorageStats func(*db.StorageStats)
	// ReportTable receives each ls or compression stats table instead of
	// its text rendering. The first row contains headers; a frontend may
	// retain the rows after the callback returns.
	ReportTable func(title string, rows [][]string)

	diagnostics *progress                             // nonterminal frontend: record diagnostics where they originate
	wrap        func(storage.Backend) storage.Backend // tests: stands between the command and the storage
	zmin        int64                                 // tests: the plaintext a compression class needs measured, compression.MinMeasured if 0
}

func (e *Env) out() io.Writer {
	if e.Stdout == nil {
		return os.Stdout
	}
	return e.Stdout
}

func (e *Env) printf(format string, args ...any) {
	fmt.Fprintf(e.out(), i18n.T(format), args...)
}

func (e *Env) err() io.Writer {
	if e.Stderr == nil {
		return os.Stderr
	}
	return e.Stderr
}

func (e *Env) errorf(format string, args ...any) {
	format = i18n.T(format)
	if e.diagnostics != nil {
		msg := fmt.Sprintf(format, args...)
		e.diagnostics.event(evError, "", strings.TrimSuffix(msg, "\n"))
		io.WriteString(e.err(), msg)
		return
	}
	fmt.Fprintf(e.err(), format, args...)
}

// password asks for a non-empty password.
func (e *Env) password(prompt string) ([]byte, error) {
	p, err := e.Password(prompt)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("read password: %w"), err)
	}
	if len(p) == 0 {
		return nil, errors.New(i18n.T("empty password"))
	}
	return p, nil
}

// loadConfig loads the config and prints its warnings.
func loadConfig(env *Env) (*config.Config, error) {
	cfg, err := config.Load(env.ConfigPath)
	if err != nil {
		return nil, err
	}
	for _, w := range cfg.Warnings {
		env.errorf("%s\n", w)
	}
	return cfg, nil
}

// open loads the config and opens the storage it names.
func open(env *Env) (*config.Config, storage.Backend, error) {
	cfg, err := loadConfig(env)
	if err != nil {
		return nil, nil, err
	}
	st, err := cfg.OpenStorage()
	if err != nil {
		return nil, nil, err
	}
	if env.wrap != nil {
		st = env.wrap(st)
	}
	return cfg, st, nil
}

// maxSmall bounds the objects read whole into memory: meta and lock are
// under a kilobyte, and the storage is not trusted to keep them so.
const maxSmall = 1 << 20

// readSmall returns a whole small object.
func readSmall(ctx context.Context, st storage.Backend, name string) ([]byte, error) {
	r, err := st.Get(ctx, name, 0, -1)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, maxSmall+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if len(data) > maxSmall {
		return nil, fmt.Errorf("read %s: longer than %d bytes", name, maxSmall)
	}
	return data, nil
}

// derive runs the KDF, telling the user why the next seconds are silent.
func (e *Env) derive(password []byte, p crypt.KDFParams) (*crypt.Secrets, error) {
	e.printf("Deriving the keys from the password: a few seconds and %d MiB of memory...\n", p.Memory>>10)
	return crypt.Derive(password, p)
}

// fmtSize renders a byte count with a decimal unit, as the config's
// space_limit is written.
func fmtSize(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v := float64(n)
	i := 0
	for v >= 1000 && i < len(units)-1 {
		v /= 1000
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}
