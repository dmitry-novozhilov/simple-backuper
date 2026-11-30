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
