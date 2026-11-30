package app

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTerminalBrowserLocale(t *testing.T) {
	const child = "SB_TEST_TERMINAL_LOCALE"
	if os.Getenv(child) == "" {
		for _, lang := range []string{"ru", "es"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestTerminalBrowserLocale$")
			cmd.Env = append(os.Environ(), child+"=1", "LC_ALL="+lang)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v\n%s", lang, err, out)
			}
		}
		return
	}
	b := terminalBrowser{
		fileFocus: true,
		tree:      []folderRow{{path: "/Folders"}},
		files:     []DirectoryEntry{{DisplayName: "Folders"}},
		listing:   &DirectoryListing{},
	}
	want := map[string]string{"ru": "Папки", "es": "Carpetas"}[os.Getenv("LC_ALL")]
	frame := b.frame(96, 5)
	if !strings.Contains(frame, want) || !strings.Contains(frame, "/Folders") || !strings.Contains(frame, "> Folders") {
		t.Fatalf("translated headings must not rename entries: %q", frame)
	}
	for width := 2; width < 32; width++ {
		if !utf8.ValidString(b.frame(width, 5)) {
			t.Fatalf("invalid UTF-8 at width %d", width)
		}
	}
}
