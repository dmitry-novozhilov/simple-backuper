package app

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/dmitry-novozhilov/simple-backuper/config"
)

// FilesEditor browses the host filesystem, not a stored backup. No keys,
// database, password or connection to the storage are needed.
type FilesEditor struct {
	cfg *config.Config
}

// FilePriorityNode reports the effective priority, including inherited rules.
type FilePriorityNode struct {
	Path     string
	IsDir    bool
	Priority int
}

// OpenFilesEditor opens the selected host config without touching its storage.
func OpenFilesEditor(configPath string) (*FilesEditor, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	return &FilesEditor{cfg: cfg}, nil
}

// Priority returns the current effective priority without filesystem I/O.
func (e *FilesEditor) Priority(path string) int { return e.cfg.Priority(path) }

// Children lists only one level (directories first). The virtual parent ""
// exposes / itself, so it can be selected like any other path. As in a
// backup walk, symbolic links are leaves.
func (e *FilesEditor) Children(dir string) ([]FilePriorityNode, error) {
	node := func(path string, isDir bool) FilePriorityNode {
		return FilePriorityNode{Path: path, IsDir: isDir, Priority: e.cfg.Priority(path)}
	}
	if dir == "" {
		return []FilePriorityNode{node("/", true)}, nil
	}
	if !filepath.IsAbs(dir) {
		return nil, &os.PathError{Op: "readdir", Path: dir, Err: os.ErrInvalid}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, &os.PathError{Op: "readdir", Path: dir, Err: syscall.ENOTDIR}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	nodes := make([]FilePriorityNode, 0, len(entries))
	// ReadDir sorts by name; keep that order within each group.
	for _, dirs := range []bool{true, false} {
		for _, ent := range entries {
			if ent.IsDir() == dirs {
				nodes = append(nodes, node(filepath.Join(dir, ent.Name()), dirs))
			}
		}
	}
	return nodes, nil
}

// SetPriority saves the change and reloads the config, so the next listing
// shows the same priorities a new backup would use.
func (e *FilesEditor) SetPriority(path string, priority int) error {
	if err := config.WriteFilePriority(e.cfg.Path, path, priority); err != nil {
		return err
	}
	return e.reload()
}

func (e *FilesEditor) Rules() []config.Rule                  { return slices.Clone(e.cfg.Rules) }
func (e *FilesEditor) Match(path string) (config.Rule, bool) { return e.cfg.Match(path) }
func (e *FilesEditor) SetRule(pattern string, priority int) error {
	if err := config.WriteRule(e.cfg.Path, pattern, priority); err != nil {
		return err
	}
	return e.reload()
}

func (e *FilesEditor) EditRule(original, pattern string, priority int) error {
	if err := config.ReplaceRule(e.cfg.Path, original, pattern, priority); err != nil {
		return err
	}
	return e.reload()
}

func (e *FilesEditor) DeleteRule(pattern string) error {
	if err := config.DeleteRule(e.cfg.Path, pattern); err != nil {
		return err
	}
	return e.reload()
}

func (e *FilesEditor) reload() error {
	cfg, err := config.Load(e.cfg.Path)
	if err != nil {
		return err
	}
	e.cfg = cfg
	return nil
}
