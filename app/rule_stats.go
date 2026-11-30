package app

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dmitry-novozhilov/simple-backuper/config"
)

// RuleStats counts regular files by effective rule, including priority zero.
// Resolve the glob one component at a time so cancellation and read errors
// are observable and symlink directories are never traversed intentionally.
func (e *FilesEditor) RuleStats(ctx context.Context, r config.Rule) (count, size, skipped int64, err error) {
	parts := strings.Split(strings.TrimPrefix(r.Pattern, "/"), "/")
	if r.Pattern == "/" {
		parts = nil
	}
	var visit func(string, []string) error
	visit = func(path string, remaining []string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			if !os.IsNotExist(err) {
				skipped++
			}
			return nil
		}
		if len(remaining) == 0 {
			winner, ok := e.Match(path)
			if !ok || winner.Source != r.Source {
				return nil
			} // a winning ancestor applies to its whole subtree
			if info.Mode().IsRegular() {
				count++
				size += info.Size()
				return nil
			}
		}
		if !info.IsDir() {
			return nil
		}
		var component string
		if len(remaining) > 0 {
			component, remaining = remaining[0], remaining[1:]
			if !strings.ContainsAny(component, `*?[\`) {
				return visit(filepath.Join(path, component), remaining)
			}
		}
		f, err := os.Open(path)
		if err != nil {
			skipped++
			return nil
		}
		defer f.Close()
		for {
			entries, readErr := f.ReadDir(128)
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				if component != "" {
					ok, _ := filepath.Match(component, entry.Name())
					if !ok {
						continue
					}
				}
				if err := visit(filepath.Join(path, entry.Name()), remaining); err != nil {
					return err
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					skipped++
				}
				return nil
			}
		}
	}
	err = visit("/", parts)
	return
}
