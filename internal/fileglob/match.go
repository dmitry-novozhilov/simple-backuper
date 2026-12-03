// Package fileglob extends filepath globbing for absolute Linux paths with
// a standalone ** component, which matches zero or more path components.
package fileglob

import (
	"path/filepath"
	"strings"
)

func Recursive(pattern string) bool {
	return strings.Contains(pattern, "/**/") || strings.HasSuffix(pattern, "/**")
}

func Validate(pattern string) error {
	if !Recursive(pattern) {
		_, err := filepath.Match(pattern, "")
		return err
	}
	for part := range strings.SplitSeq(pattern[1:], "/") {
		if _, err := filepath.Match(part, ""); err != nil {
			return err
		}
	}
	return nil
}

// MatchAncestor reports whether the pattern matches path or a parent of path.
func MatchAncestor(pattern, path string) bool {
	if !Recursive(pattern) {
		for {
			if ok, _ := filepath.Match(pattern, path); ok {
				return true
			}
			parent := filepath.Dir(path)
			if parent == path {
				return false
			}
			path = parent
		}
	}
	if !filepath.IsAbs(path) {
		return false
	}
	p := split(pattern)
	cur, next := p.start(), make([]bool, len(p)+1)
	if cur[len(p)] {
		return true
	}
	for part := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		if part == "" {
			continue
		}
		if !p.step(next, cur, part) {
			return false
		}
		if next[len(p)] {
			return true
		}
		cur, next = next, cur
	}
	return false
}

// Each active state is an offset of the next component to match. Carry all
// possible offsets forward together so multiple ** never cause backtracking.
type components []string

func split(pattern string) components {
	if pattern == "/" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(pattern, "/"), "/")
}

func (p components) start() []bool {
	state := make([]bool, len(p)+1)
	state[0] = true
	for i, part := range p {
		if part != "**" {
			break
		}
		state[i+1] = true
	}
	return state
}

// step reports whether the new state has any active offsets.
func (p components) step(next, cur []bool, name string) (active bool) {
	next[0] = false
	for i, part := range p {
		if part == "**" {
			// Consume this name and stay on **, or skip ** entirely.
			next[i] = next[i] || cur[i]
			next[i+1] = next[i]
		} else {
			next[i+1] = false
			if cur[i] {
				next[i+1], _ = filepath.Match(part, name)
			}
		}
		active = active || next[i]
	}
	return active || next[len(p)]
}
