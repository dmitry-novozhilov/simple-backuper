package app

import (
	"context"
	"os"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/internal/fileglob"
)

// RuleStats counts regular files by effective rule, including priority zero.
func (e *FilesEditor) RuleStats(ctx context.Context, r config.Rule) (count, size, skipped int64, err error) {
	err = fileglob.Walk(ctx, r.Pattern, func(path string, info os.FileInfo, err error) bool {
		if err != nil {
			skipped++
			return false
		}
		winner, ok := e.Match(path)
		if !ok || winner.Source != r.Source {
			return false // the higher-priority rule also matches all descendants
		}
		if info.Mode().IsRegular() {
			count++
			size += info.Size()
		}
		return info.IsDir()
	})
	return
}
