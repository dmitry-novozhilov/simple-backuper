package i18n

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestPreferred(t *testing.T) {
	for _, tc := range []struct {
		all, messages, lang, want string
	}{
		{"", "", "", "en"},
		{"", "", "ru_RU.UTF-8", "ru"},
		{"", "ES-mx", "ru", "es"},
		{"C.UTF-8", "ru", "es", "en"},
		{"es@custom", "ru", "ru", "es"},
		{"", "de_DE", "ru", "en"},
	} {
		env := map[string]string{"LC_ALL": tc.all, "LC_MESSAGES": tc.messages, "LANG": tc.lang}
		if got := preferred(func(key string) string { return env[key] }); got != tc.want {
			t.Errorf("%v: got %q, want %q", env, got, tc.want)
		}
	}
}

func TestCatalog(t *testing.T) {
	if len(catalog) == 0 {
		t.Fatal("empty catalog")
	}
	// A translated format still receives the English call site's arguments.
	verbs := regexp.MustCompile(`%(?:%|[-+#0]*[0-9]*(?:\.[0-9]+)?[bcdeEfFgGopqstTvwxX])`)
	for source, m := range catalog {
		want := verbs.FindAllString(source, -1)
		for _, dst := range []string{m.Russian, m.Spanish} {
			if got := verbs.FindAllString(dst, -1); !slices.Equal(got, want) {
				t.Errorf("%q: format verbs %v; translation %q uses %v", source, want, dst, got)
			}
		}
		if strings.TrimSpace(source) == "" || strings.TrimSpace(m.Russian) == "" || strings.TrimSpace(m.Spanish) == "" {
			t.Errorf("incomplete entry: %q", source)
		}
		if translate("ru", source) != m.Russian || translate("es", source) != m.Spanish || translate("en", source) != source {
			t.Errorf("lookup failed: %q", source)
		}
	}
	if got := translate("es", "a missing message"); got != "a missing message" {
		t.Errorf("missing message: %q", got)
	}
}
