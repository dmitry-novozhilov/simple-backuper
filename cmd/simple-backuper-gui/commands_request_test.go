//go:build gui && cgo

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/dmitry-novozhilov/simple-backuper/app"
)

func TestCheckFormOptions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   int
		sample string
		disk   bool
		backup string
		want   app.CheckOptions
	}{
		{"inventory", checkInventory, "", false, "", app.CheckOptions{}},
		{"inactive fields ignored", checkInventory, "not a percent", false, "old", app.CheckOptions{}},
		{"all parts", checkDeep, "", false, "", app.CheckOptions{Deep: true}},
		{"sample", checkDeep, " 0.125% ", false, "", app.CheckOptions{Deep: true, Sample: 0.125}},
		{"compare disk", checkInventory, "", true, "nightly", app.CheckOptions{Disk: true, Backup: "nightly"}},
		{"decrypt and compare newest", checkDecrypt, "100", true, "", app.CheckOptions{Decrypt: true, Sample: 100, Disk: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := checkOptions(tc.mode, tc.sample, tc.disk, tc.backup)
			if err != nil || got != tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
	for _, s := range []string{"0", "-1", "100.01", "%", "NaN", "+Inf", "lots"} {
		if _, err := checkOptions(checkDeep, s, false, ""); err == nil {
			t.Errorf("accepted sample %q", s)
		}
	}
}

func TestRestoreRequestNeedsExplicitWrite(t *testing.T) {
	for _, opts := range []app.RestoreOptions{
		{}, {Path: "relative", To: "/target"}, {Path: "/source"}, {Path: "/source", To: "   ", Write: true},
	} {
		if r, err := restoreRequest(opts); err == nil || r.run != nil {
			t.Errorf("accepted invalid restore options %+v", opts)
		}
	}

	opts := app.RestoreOptions{Path: "/stored file", To: "local destination", Backup: "Friday"}
	r, err := restoreRequest(opts)
	if err != nil || r.confirm != "" || r.name != "restore" || r.run == nil {
		t.Fatalf("dry-run restore: name %q, confirmation %q, error %v", r.name, r.confirm, err)
	}
	opts.Write = true
	r, err = restoreRequest(opts)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := filepath.Abs(opts.To)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{opts.Path, opts.Backup, dst, "replaced"} {
		if !strings.Contains(r.confirm, s) {
			t.Errorf("confirmation %q does not mention %q", r.confirm, s)
		}
	}
}

func TestRekeyRequest(t *testing.T) {
	if r := rekeyRequest(); r.run == nil || !strings.Contains(r.confirm, "old password") {
		t.Errorf("rekey confirmation %q", r.confirm)
	}
}
