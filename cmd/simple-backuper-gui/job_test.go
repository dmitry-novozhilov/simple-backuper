//go:build gui && cgo

package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/app"
)

func TestCancelPassword(t *testing.T) {
	for _, opened := range []bool{false, true} {
		// Cancel with the request waiting for the UI, or with the UI
		// waiting for the user. Neither case may strand the worker.
		j := startJob(t.Context(), "", request{run: func(ctx context.Context, e *app.Env) error {
			_, err := e.Password("Password:")
			return err
		}})
		if opened {
			select {
			case <-j.ask:
			case <-time.After(3 * time.Second):
				t.Fatal("no password prompt")
			}
		}
		j.cancel()
		select {
		case <-j.done:
			if !errors.Is(j.err, context.Canceled) {
				t.Fatalf("cancel: %v", j.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("cancel blocked (dialog opened: %v)", opened)
		}
	}
}

func TestOutputKeepsTail(t *testing.T) {
	var out pendingOutput
	out.Write([]byte("hello "))
	out.Write([]byte("world"))
	if s := out.drain(); s != "hello world" || out.drain() != "" {
		t.Fatalf("small writes: %q", s)
	}
	buf := bytes.Repeat([]byte{'a'}, outputLimit+50)
	n, err := out.Write(buf)
	if n != len(buf) || err != nil {
		t.Fatalf("large write returned %d, %v", n, err)
	}
	out.Write([]byte("last"))
	s := out.drain()
	if !strings.HasPrefix(s, "\n[… 54 earlier bytes omitted …]\n") || !strings.HasSuffix(s, "last") ||
		strings.Count(s, "aaaa") != (outputLimit-4)/4 {
		t.Fatal("oversized stream did not keep the latest output and mark what it omitted")
	}
}

func TestJobReportTables(t *testing.T) {
	j := startJob(t.Context(), "", request{run: func(_ context.Context, e *app.Env) error {
		e.Stdout.Write([]byte("a  b\n1  2\n"))
		e.ReportTable("entries", [][]string{{"name"}, {"a  b"}})
		return nil
	}})
	<-j.done
	if len(j.tables) != 1 || j.tables[0].title != "entries" || j.tables[0].rows[1][0] != "a  b" {
		t.Fatalf("collected tables: %#v", j.tables)
	}
}
