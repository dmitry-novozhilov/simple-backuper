//go:build gui && cgo

// Command simple-backuper-gui runs the backup commands in a Qt Widgets
// window. Build with make gui. The main CLI does not depend on Qt.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/dmitry-novozhilov/simple-backuper/config"
	"github.com/dmitry-novozhilov/simple-backuper/internal/buildinfo"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"
)

var version string // set by make, like the CLI

func versionString() string { return buildinfo.Version(version) }

func main() {
	path := flag.String("config", config.DefaultPath(), i18n.T("configuration file"))
	showVersion := flag.Bool("version", false, i18n.T("print the version"))
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if *showVersion {
		fmt.Println("simple-backuper-gui", versionString())
		return
	}
	qt.NewQApplication(os.Args[:1])
	w := newWindow(*path)
	w.widget.Show()
	// A signal has the same graceful behavior as closing the window:
	// in particular a backup gets to save before the event loop exits.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(interrupt)
	go func() {
		<-interrupt
		signal.Stop(interrupt) // a second signal takes its normal action
		mainthread.Start(func() { w.widget.Close() })
	}()
	qt.QApplication_Exec()
}
