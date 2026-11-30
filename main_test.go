package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Start a new process because the locale is selected once at startup.
func TestCLIMessage(t *testing.T) {
	if os.Getenv("BACKUPER_TEST_CLI") == "1" {
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
		return
	}
	for _, tc := range []struct {
		lang string
		args []string
		want []string
	}{
		{"C", []string{"configure", "--tui", "--help"}, []string{"open the terminal editor (default)"}},
		{"ru", []string{"help"}, []string{"Использование:", "--decrypt", "AWS_ACCESS_KEY_ID"}},
		{"es", []string{"backup", "--help"}, []string{"Opciones de backup:", "mostrar cada archivo", "--name"}},
		{"ru", []string{"check", "--sample", "0"}, []string{"неверное значение", "укажите процент"}},
		{"es", []string{"backup", "--value"}, []string{"opción desconocida: -value"}},
		{"C", []string{"not-a-command"}, []string{"unknown command", "Usage:"}},
	} {
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestCLIMessage$", "--"}, tc.args...)...)
		cmd.Env = append(os.Environ(), "BACKUPER_TEST_CLI=1", "LC_ALL="+tc.lang)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 {
			t.Fatalf("%s %v: want exit 2, got %v: %s", tc.lang, tc.args, err, out)
		}
		for _, want := range tc.want {
			if !strings.Contains(string(out), want) {
				t.Errorf("%s %v: missing %q in %s", tc.lang, tc.args, want, out)
			}
		}
	}
}
