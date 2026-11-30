package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestFilesEditor(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	sub := filepath.Join(tree, "z")
	file := filepath.Join(tree, "a")
	link := filepath.Join(tree, "link")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sub, link); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(base, "config")
	raw, err := json.Marshal(map[string]any{"storage": "s3://unreachable", "files": map[string]int{tree: 3, file: 7}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conf, raw, 0600); err != nil {
		t.Fatal(err)
	}
	e, err := OpenFilesEditor(conf)
	if err != nil {
		t.Fatal(err)
	}
	check := func(dir string, want []FilePriorityNode) {
		t.Helper()
		got, err := e.Children(dir)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("Children(%q) = %+v, %v; want %+v", dir, got, err, want)
		}
	}
	check("", []FilePriorityNode{{"/", true, 0}})
	children := []FilePriorityNode{{sub, true, 3}, {file, false, 7}, {link, false, 3}}
	check(tree, children)
	if _, err := e.Children(link); err == nil {
		t.Fatal("followed a symbolic link")
	}
	if err := e.SetPriority(tree, 0); err != nil {
		t.Fatal(err)
	}
	children[0].Priority, children[2].Priority = 0, 0
	check(tree, children)
	e, err = OpenFilesEditor(conf)
	if err != nil {
		t.Fatal(err)
	}
	check(tree, children)
}

// An editor may remain open while a user edits the config elsewhere. Saving a
// row must not replace those edits with the snapshot from when it was opened.
func TestFilesEditorKeepsInterveningEdits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"storage":"/local"}`)
	e, err := OpenFilesEditor(path)
	if err != nil {
		t.Fatal(err)
	}
	write(`{"storage":"/local","files":{"/one/*": 7}}`)
	if err := e.SetPriority("/two", 4); err != nil {
		t.Fatal(err)
	}
	if got := e.Priority("/one/file"); got != 7 {
		t.Fatalf("lost intervening rule: priority = %d", got)
	}
	if got := e.Priority("/two/child"); got != 4 {
		t.Fatalf("new rule not inherited: priority = %d", got)
	}
}

// A path chosen under an excluded folder must become its own backup root;
// shell metacharacters in its name must not bring its neighbours along.
func TestEditedPriorityInNextBackup(t *testing.T) {
	bs := newBackupSite(t)
	const selected = "skip/plan[1]*"
	const neighbour = "skip/plan1draft"
	bs.write(selected, []byte("selected"))
	bs.write(neighbour, []byte("excluded"))
	editor, err := OpenFilesEditor(bs.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := editor.SetPriority(filepath.Join(bs.data, selected), 8); err != nil {
		t.Fatal(err)
	}
	bs.mustBackup(BackupOptions{})
	tree := bs.tree(bs.dump(1))
	if n := tree[selected]; n.Priority != 8 || len(n.versions) != 1 {
		t.Errorf("selected node = %+v", n)
	}
	if _, ok := tree[neighbour]; ok {
		t.Error("literal filename treated as glob")
	}
}

func TestTerminalPriorityEdit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, []byte(`{"storage":"/offline"}`), 0600); err != nil {
		t.Fatal(err)
	}
	model, err := OpenFilesEditor(path)
	if err != nil {
		t.Fatal(err)
	}
	view := priorityView{editor: model}
	if err := view.enter(dir); err != nil {
		t.Fatal(err)
	}
	for _, k := range []byte("e23c") {
		view.key(k)
	}
	if view.rows[0].Priority != 0 || view.editing {
		t.Fatal("cancel failed")
	}
	for _, k := range []byte("e42\r") {
		view.key(k)
	}
	if view.rows[0].Priority != 42 || view.editing {
		t.Fatal("save failed", view.message)
	}
}
