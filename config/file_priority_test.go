package config

import (
	"os"
	"strings"
	"testing"
)

func TestWriteFilePriorityPreservesText(t *testing.T) {
	const raw = "{\n // header\n \"storage\": \"/s\",\n \"files\": {\n  // keep key\n  \"~/docs\": /* priority */ 12, // note\n },\n}\n"
	p, _ := write(t, raw)
	t.Setenv("HOME", "/home/test")
	if err := WriteFilePriority(p, "/home/test/docs", 3); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil || string(b) != strings.Replace(raw, "12", "3", 1) {
		t.Fatalf("%s, %v", b, err)
	}
}
func TestWriteFilePriorityConflict(t *testing.T) {
	const raw = `{"storage":"/s","files":{"/[abc]":2}}`
	p, _ := write(t, raw)
	if err := WriteFilePriority(p, "/a", 1); err == nil {
		t.Fatal("accepted shadowed rule")
	}
	b, err := os.ReadFile(p)
	if err != nil || string(b) != raw {
		t.Fatalf("changed config: %s, %v", b, err)
	}
}

func TestReplaceRulePreservesText(t *testing.T) {
	const raw = "{\n // header\n \"storage\": \"/s\",\n \"files\": {\n  // keep the comment\n  \"~/a/*/myfile\": /* priority */ 12, // note\n  \"~/other\": 7,\n },\n}\n"
	p, home := write(t, raw)
	if err := ReplaceRule(p, "~/a/*/myfile", "~/a/**/myfile", 3); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	want := strings.NewReplacer("~/a/*/myfile", "~/a/**/myfile", "12", "3").Replace(raw)
	if err != nil || string(b) != want {
		t.Fatalf("got %s, %v; want %s", b, err, want)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Priority(home + "/a/b/c/myfile"); got != 3 {
		t.Fatalf("priority after rename = %d, want 3", got)
	}
	if err := ReplaceRule(p, "~/a/**/myfile", "~/a/**/myfile", 5); err != nil {
		t.Fatalf("priority-only edit failed: %v", err)
	}
}

func TestReplaceRuleErrorsLeaveConfigUnchanged(t *testing.T) {
	const raw = `{"storage":"/s","files":{"/old":2,"/other":5,"/duplicate":1,"/duplicate":2}}`
	p, _ := write(t, raw)
	for _, tt := range []struct{ original, pattern, message string }{
		{"/old", "/other", "already exists"},
		{"/old", "/**/[", "pattern"},
		{"/missing", "/new", "no longer exists"},
		{"/duplicate", "/new", "more than once"},
	} {
		if err := ReplaceRule(p, tt.original, tt.pattern, 0); err == nil || !strings.Contains(err.Error(), tt.message) {
			t.Errorf("ReplaceRule(%q, %q) = %v, want %q", tt.original, tt.pattern, err, tt.message)
		}
		if b, err := os.ReadFile(p); err != nil || string(b) != raw {
			t.Fatalf("changed config: %s, %v", b, err)
		}
	}
}

func TestDeleteRulePreservesOtherRulesAndComments(t *testing.T) {
	const raw = `{
 // Storage header
 "storage": "/s",
 "files": {
  "~": 5, // default
  // obsolete exclusion
  "~/a/**/myfile": 0, // remove me
  // other rule
  "~/other": 7, // keep me
 },
}`
	p, home := write(t, raw)
	if err := DeleteRule(p, "~/a/**/myfile"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	want := strings.Replace(raw, "  // obsolete exclusion\n  \"~/a/**/myfile\": 0, // remove me\n", "", 1)
	if err != nil || string(b) != want {
		t.Fatalf("got %s, %v; want %s", b, err, want)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Priority(home + "/a/b/myfile"); got != 5 {
		t.Fatalf("priority after removal = %d, want inherited priority 5", got)
	}
}

func TestDeleteRuleFirstLastAndOnly(t *testing.T) {
	p, _ := write(t, `{"storage":"/s","Files":{"/first":1,"/middle~1":2,"/last":3}}`)
	for _, pattern := range []string{"/first", "/last", "/middle~1"} {
		if err := DeleteRule(p, pattern); err != nil {
			t.Fatalf("DeleteRule(%q): %v", pattern, err)
		}
	}
	b, err := os.ReadFile(p)
	if err != nil || string(b) != `{"storage":"/s","Files":{}}` {
		t.Fatalf("got %s, %v; want an empty files object", b, err)
	}
}

func TestDeleteRuleErrorsLeaveConfigUnchanged(t *testing.T) {
	const raw = `{"storage":"/s","files":{"/duplicate":1,"/duplicate":2}}`
	p, _ := write(t, raw)
	for _, pattern := range []string{"/missing", "/duplicate"} {
		if err := DeleteRule(p, pattern); err == nil {
			t.Errorf("DeleteRule(%q) unexpectedly succeeded", pattern)
		}
		if b, err := os.ReadFile(p); err != nil || string(b) != raw {
			t.Fatalf("changed config: %s, %v", b, err)
		}
	}
}
