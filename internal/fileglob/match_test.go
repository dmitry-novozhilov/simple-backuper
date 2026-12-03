package fileglob

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMatchAncestor(t *testing.T) {
	for _, tc := range []struct {
		pattern, path string
		want          bool
	}{
		{"/a/**/myfile", "/a/myfile", true},
		{"/a/**/myfile", "/a/b/myfile", true},
		{"/a/**/myfile", "/a/b/c/myfile", true},
		{"/a/**/myfile", "/a/b/c/myfile/child", true},
		{"/a/**/myfile", "/a/b/c/myfile.txt", false},
		{"/a/**/myfile", "/other/a/b/myfile", false},
		{"/a/**/myfile", "/ab/myfile", false},
		{"/a/*/myfile", "/a/myfile", false},
		{"/a/*/myfile", "/a/b/myfile", true},
		{"/a/*/myfile", "/a/b/c/myfile", false},
		{"/a/***/myfile", "/a/b/c/myfile", false},
		{"/a/**.txt", "/a/b/c.txt", false},
		{`/a/\*\*/myfile`, "/a/**/myfile", true},
		{`/a/\*\*/myfile`, "/a/b/myfile", false},
		{"/a/**", "/a", true},
		{"/**", "/", true},
		{"/**/myfile", "/myfile", true},
		{"/a/**/**/myfile", "/a/myfile", true},
		{"/a/**/b/**/myfile", "/a/x/b/z/b/w/myfile", true},
		{"/a/**/b/**/myfile", "/a/x/z/myfile", false},
		{"/a/**/b?/x[0-9]", "/a/z/b1/x2", true},
		{"/a/**/b?/x[0-9]", "/a/z/b1/xx", false},
	} {
		if got := MatchAncestor(tc.pattern, tc.path); got != tc.want {
			t.Errorf("MatchAncestor(%q, %q) = %t, want %t", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func FuzzMatchAncestor(f *testing.F) {
	f.Add("/a/**/myfile", "/a/myfile")
	f.Add("/a/**/myfile", "/a/b/c/myfile")
	f.Add("/a/**/b/**/myfile", "/a/x/b/z/b/w/myfile/child")
	f.Add("/a/**/b/**/myfile", "/a/x/z/myfile")
	f.Add(`/a/**/**/\*\*/f[0-9]`, "/a/x/**/f7/child")
	f.Add("/a/**/b?/x[0-9]", "/a/z/b1/x2")
	f.Add("/**/a/**", "/")
	f.Add("/**", "/")
	f.Fuzz(func(t *testing.T, pattern, path string) {
		if len(pattern) > 160 || len(path) > 160 ||
			!filepath.IsAbs(pattern) || !filepath.IsAbs(path) ||
			filepath.Clean(pattern) != pattern || filepath.Clean(path) != path {
			return
		}
		parts := strings.Split(pattern[1:], "/")
		if !slices.Contains(parts, "**") || len(parts) > 12 || strings.Count(path, "/") > 12 {
			return
		}
		for _, part := range parts {
			if _, err := filepath.Match(part, ""); err != nil {
				return
			}
		}

		// Try matching each ancestor exactly. For **, enumerate the
		// lengths it can consume rather than advancing a set of states.
		var exact func([]string, []string) bool
		exact = func(rule, names []string) bool {
			if len(rule) == 0 {
				return len(names) == 0
			}
			if rule[0] == "**" {
				for n := 0; n <= len(names); n++ {
					if exact(rule[1:], names[n:]) {
						return true
					}
				}
				return false
			}
			if len(names) == 0 {
				return false
			}
			ok, _ := filepath.Match(rule[0], names[0])
			return ok && exact(rule[1:], names[1:])
		}
		var names []string
		if path != "/" {
			names = strings.Split(path[1:], "/")
		}
		want := false
		for n := len(names); n >= 0; n-- {
			if exact(parts, names[:n]) {
				want = true
				break
			}
		}
		if got := MatchAncestor(pattern, path); got != want {
			t.Fatalf("MatchAncestor(%q, %q) = %t, want %t", pattern, path, got, want)
		}
	})
}
