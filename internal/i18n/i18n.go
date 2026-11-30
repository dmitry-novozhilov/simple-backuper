// Package i18n translates human-facing messages. Command names, paths,
// configuration keys and stored data must not pass through T.
package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// The catalogs are compiled into both binaries; no locale installation is required.
//
//go:embed *.json
var files embed.FS

type message struct {
	Russian string `json:"ru"`
	Spanish string `json:"es"`
}

var catalog = load()
var language = preferred(os.Getenv)

func preferred(getenv func(string) string) string {
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		s := strings.ToLower(strings.TrimSpace(getenv(key)))
		if s == "" {
			continue
		}
		if end := strings.IndexAny(s, "_.@-"); end >= 0 {
			s = s[:end]
		}
		switch s {
		case "ru", "es":
			return s
		}
		// An explicit but unsupported locale (including C/POSIX)
		// overrides lower-precedence settings.
		break
	}
	return "en"
}

func load() map[string]message {
	names, err := fs.Glob(files, "*.json")
	if err != nil {
		panic(err)
	}
	all := make(map[string]message)
	for _, name := range names {
		b, err := files.ReadFile(name)
		if err != nil {
			panic(err)
		}
		var entries map[string]message
		if err := json.Unmarshal(b, &entries); err != nil {
			panic(fmt.Errorf("%s: %w", name, err))
		}
		for source, m := range entries {
			if old, found := all[source]; found && old != m {
				panic(fmt.Errorf("%s: conflicting translation for %q", name, source))
			}
			all[source] = m
		}
	}
	return all
}

func translate(lang, source string) string {
	switch lang {
	case "ru":
		if s := catalog[source].Russian; s != "" {
			return s
		}
	case "es":
		if s := catalog[source].Spanish; s != "" {
			return s
		}
	}
	return source
}

// T translates an English message (or format string) in the startup locale.
// Missing translations fall back to the original English message.
func T(source string) string { return translate(language, source) }
