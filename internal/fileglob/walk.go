package fileglob

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Walk visits existing matches without following directory symlinks. Returning
// true for a matched directory visits all its descendants (the match is
// inherited); returning false prunes that subtree. Read errors other than
// disappearance are reported to visit even at paths that don't match.
func Walk(ctx context.Context, pattern string, visit func(path string, info os.FileInfo, err error) bool) error {
	p := split(pattern)
	var walk func(string, []bool) error
	walk = func(path string, state []bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				visit(path, nil, err)
			}
			return nil
		}
		if state == nil || state[len(p)] {
			if !visit(path, info, nil) {
				return nil
			}
			state = nil // descendants inherit the match
		}
		if !info.IsDir() {
			return nil
		}

		var next []bool
		if state != nil {
			next = make([]bool, len(state))
			// Don't list a directory if there's only one literal name to try.
			if name := p.literalNext(state); name != "" {
				p.step(next, state, name)
				return walk(filepath.Join(path, name), next)
			}
		}
		dir, err := os.Open(path)
		if err != nil {
			visit(path, nil, err)
			return nil
		}
		defer dir.Close()
		for {
			entries, readErr := dir.ReadDir(128)
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				if state == nil || p.step(next, state, entry.Name()) && (next[len(p)] || entry.IsDir()) {
					if err := walk(filepath.Join(path, entry.Name()), next); err != nil {
						return err
					}
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					visit(path, nil, readErr)
				}
				return nil
			}
		}
	}
	if err := walk("/", p.start()); err != nil {
		return err
	}
	return ctx.Err()
}

func (p components) literalNext(state []bool) (name string) {
	for i, part := range p {
		if !state[i] {
			continue
		}
		if name != "" || strings.ContainsAny(part, `*?[\`) {
			return ""
		}
		name = part
	}
	return name
}
