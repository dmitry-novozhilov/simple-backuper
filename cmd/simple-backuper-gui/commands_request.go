//go:build gui && cgo

package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/app"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

// A request is a snapshot. In particular, run must not read a widget: it
// runs on the command goroutine, not the Qt thread that built the request.
type request struct {
	name      string
	run       func(context.Context, *app.Env) error
	directory *directoryRequest
	confirm   string // empty if no additional confirmation is needed
}

func withOptions[T any](name string, run func(context.Context, *app.Env, T) error, opts T) request {
	return request{name: name, run: func(ctx context.Context, env *app.Env) error {
		return run(ctx, env, opts)
	}}
}

func restoreRequest(opts app.RestoreOptions) (request, error) {
	if !filepath.IsAbs(opts.Path) {
		return request{}, errors.New(i18n.T("enter an absolute path in the backup, such as /home/user"))
	}
	if strings.TrimSpace(opts.To) == "" {
		return request{}, errors.New(i18n.T("enter the destination path, even for a dry run"))
	}
	// A relative destination is legal. Resolve it so the confirmation names
	// the actual target and the job uses exactly the path that was shown.
	to, err := filepath.Abs(opts.To)
	if err != nil {
		return request{}, fmt.Errorf(i18n.T("resolve the restore destination: %w"), err)
	}
	opts.To = to
	r := withOptions("restore", app.Restore, opts)
	if opts.Write {
		source := i18n.T("the newest backup")
		if opts.Backup != "" {
			source = fmt.Sprintf(i18n.T("backup %q"), opts.Backup)
		}
		r.confirm = fmt.Sprintf(i18n.T("Write %q from %s to %q? This is not a dry run. Existing files and their attributes at the destination can be replaced."), opts.Path, source, to)
	}
	return r, nil
}

const filesView = "files"

type directoryRequest struct{ path, backup string }

const (
	checkInventory = iota
	checkDeep
	checkDecrypt
)

// Disabled fields may still contain an earlier choice. Include the sample
// only when reading parts, and the backup selector only when comparing disk.
func checkOptions(mode int, sample string, disk bool, backup string) (app.CheckOptions, error) {
	opts := app.CheckOptions{Disk: disk}
	if disk {
		opts.Backup = backup
	}
	switch mode {
	case checkInventory:
		return opts, nil
	case checkDeep:
		opts.Deep = true
	case checkDecrypt:
		opts.Decrypt = true // app.Check also verifies the frames in this mode
	default:
		return app.CheckOptions{}, errors.New(i18n.T("choose a part verification mode"))
	}
	if s := strings.TrimSpace(sample); s != "" {
		p, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(s, "%")), 64)
		if err != nil || !(p > 0 && p <= 100) {
			return app.CheckOptions{}, errors.New(i18n.T("leave the sample empty for all parts, or enter a percentage greater than 0 and at most 100"))
		}
		opts.Sample = p
	}
	return opts, nil
}

func rekeyRequest() request {
	r := withOptions("rekey", app.Rekey, app.RekeyOptions{})
	r.confirm = i18n.T("Change the storage password and reseal its keys? The old password will no longer open this storage. Keep the new password safe; other hosts must connect again.")
	return r
}
