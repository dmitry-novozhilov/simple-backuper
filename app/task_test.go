package app

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// sampleTask is a restore well under way: 4 paths done in 40 s, one of
// them a file of 100 MB that took 30 s.
func sampleTask() screen {
	now := time.Date(2026, 11, 15, 10, 30, 0, 0, time.Local)
	t := &taskView{title: `restore of backup 3 "nightly"`, from: "/home/me", to: "/tmp/r", started: now.Add(-2 * time.Minute),
		stage: "restoring", unit: "paths", items: 4, itemsTotal: 10, bytes: 100e6, bytesTotal: 400e6, current: "/home/me/videos/holiday.mkv",
		figures: []figure{{"written", 3, false}, {"unchanged", 1, false}, {"failed", 0, true}, {"incomplete", 2, true}}}
	for range 3 {
		t.fit.add(0, 10*time.Second/3)
	}
	t.fit.add(100e6, 30*time.Second+10*time.Second/3)
	return screen{task: t, now: now, rate: 2e6,
		events: []event{{now, evInfo, "docs/" + strings.Repeat("deep/", 30) + "a.txt", "file of 1 KB written"}, {now, evError, "", "/home/me/b: incomplete"}}}
}

func TestRenderTask(t *testing.T) {
	s := sampleTask()
	// 6 paths at 3.33 s and 300 MB at 0.3 s a MB: 110 s.
	l := renderTaskStatus(s, 140).render(140, noColor)
	if want := "█25.0% · restoring · ETA 1m50s · 2.0 MB/s · 100.0 MB of 400.0 MB · 4 of 10 paths · /home/me/videos/holiday.mkv░"; !strings.HasPrefix(l, want) {
		t.Errorf("status line %q, want it to start with %q", l, want)
	}
	if n := utf8.RuneCountInString(l); n != 140 {
		t.Errorf("status line of %d cells in 140", n)
	}
	s.phase = "loading the database"
	if l := renderTaskStatus(s, 120).render(120, noColor); !strings.Contains(l, "25.0% · loading the database…") || strings.Contains(l, "holiday") || strings.Contains(l, "ETA") {
		t.Errorf("status line in a phase: %q", l)
	}
	s.phase = ""

	lines := renderTaskTUI(s, 100, 20)
	if len(lines) != 20 {
		t.Fatalf("%d lines in 20", len(lines))
	}
	var text []string
	for _, l := range lines {
		text = append(text, l.render(100, noColor))
	}
	all := strings.Join(text, "\n")
	for _, want := range []string{`simple-backuper  restore of backup 3 "nightly"`, "00:02:00", "From      /home/me", "To        /tmp/r", "Progress", "ETA 1m50s",
		"Done      3 written · 1 unchanged · 0 failed · 2 incomplete", "Now       /home/me/videos/holiday.mkv", "Recent", "deep/a.txt  file of 1 KB written", "q: stop"} {
		if !strings.Contains(all, want) {
			t.Errorf("full screen lacks %q:\n%s", want, all)
		}
	}
	// A figure that alarms is red when not 0, and only then.
	for _, l := range lines {
		for _, sg := range l {
			if strings.Contains(sg.text, "incomplete") && sg.st != red || strings.Contains(sg.text, "failed") && sg.st == red {
				t.Errorf("figure %q in style %v", sg.text, sg.st)
			}
		}
	}
	s.stopping = true
	if l := renderTaskTUI(s, 100, 20)[19].render(100, noColor); !strings.Contains(l, "Stopping") {
		t.Errorf("footer while stopping: %q", l)
	}
	// Before its stage a task shows what it does, without counts.
	s.task = &taskView{title: "check", started: s.now}
	if l := renderTaskStatus(s, 80).render(80, noColor); !strings.Contains(l, "0.0% · starting…") {
		t.Errorf("status line before the stage: %q", l)
	}
}
