package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	"github.com/tailscale/hujson"
)

// WriteFilePriority edits a literal node, never a glob shared by several
// files. Validate the resulting effective priority before replacing the config.
func WriteFilePriority(path, node string, priority int) error {
	if !filepath.IsAbs(node) || !utf8.ValidString(node) || priority < 0 {
		return fmt.Errorf(i18n.T("invalid path or priority: %q, %d"), node, priority)
	}
	node = filepath.Clean(node)
	return writePriority(path, LiteralPattern(node), node, priority)
}

// LiteralPattern quotes a host path for use as a files rule.
func LiteralPattern(node string) string {
	return strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[").Replace(node)
}

// WriteRule adds or updates one pattern as written; do not edit other patterns
// just because they happen to expand to the same path.
func WriteRule(path, pattern string, priority int) error {
	if priority < 0 || !utf8.ValidString(pattern) || strings.ContainsRune(pattern, 0) {
		return fmt.Errorf(i18n.T("invalid path or priority: %q, %d"), pattern, priority)
	}
	return writePriority(path, pattern, "", priority)
}

func writePriority(path, pattern, node string, priority int) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	_, err = decode(path, bytes.Clone(raw))
	if err != nil {
		return err
	}
	v, err := hujson.Parse(raw)
	if err != nil {
		return err
	}
	obj := v.Value.(*hujson.Object)
	var rules *hujson.Object
	for i := range obj.Members {
		m := &obj.Members[i]
		if strings.EqualFold(m.Name.Value.(hujson.Literal).String(), "files") {
			if rules != nil {
				return errors.New(i18n.T("ambiguous files section"))
			}
			if m.Value.Value.Kind() == 'n' {
				m.Value.Value = &hujson.Object{}
			}
			rules = m.Value.Value.(*hujson.Object)
		}
	}
	if rules == nil {
		rules = &hujson.Object{}
		prependMember(obj, "files", rules)
	}
	found := false
	value := hujson.Literal(strconv.Itoa(priority))
	for i := range rules.Members {
		m := &rules.Members[i]
		key := m.Name.Value.(hujson.Literal).String()
		abs, err := expand(key)
		if err != nil {
			return err
		}
		if node != "" && abs == pattern || node == "" && key == pattern {
			m.Value.Value = value
			found = true
		}
	}
	if !found {
		prependMember(rules, pattern, value)
	}
	candidate := v.Pack()
	next, err := decode(path, bytes.Clone(candidate))
	if err != nil {
		return err
	}
	if node != "" && next.Priority(node) != priority {
		return fmt.Errorf(i18n.T("a higher-precedence pattern overrides the priority for %q"), node)
	}
	if bytes.Equal(candidate, raw) {
		return nil
	}
	return replaceConfig(path, candidate)
}

func prependMember(obj *hujson.Object, name string, val hujson.ValueTrimmed) {
	var before hujson.Extra
	if len(obj.Members) > 0 {
		extra := string(obj.Members[0].Name.BeforeExtra)
		if i := strings.LastIndexByte(extra, '\n'); i >= 0 {
			indent := extra[i+1:]
			before = hujson.Extra("\n" + indent[:len(indent)-len(strings.TrimLeft(indent, " \t"))])
		}
	}
	m := hujson.ObjectMember{Name: hujson.Value{BeforeExtra: before, Value: hujson.String(name)}, Value: hujson.Value{BeforeExtra: hujson.Extra(" "), Value: val}}
	obj.Members = append([]hujson.ObjectMember{m}, obj.Members...)
}
