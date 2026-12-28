package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The tests of app.go and update.go are the same in forever-bg-notifier
// and desk-companion.

func testApp(t *testing.T) *app {
	t.Helper()
	a := &app{name: "Test", id: "Test", version: "1.2.0", logName: "test.log",
		config: filepath.Join(t.TempDir(), "config.json"), rows: func() []row { return nil }}
	a.prepare()
	t.Cleanup(a.log.close)
	return a
}

func TestSettingsSurviveARestart(t *testing.T) {
	a := testApp(t)
	if s := a.settings.get(); !s.autoUpdate() || s.CloseToTray != nil {
		t.Fatalf("defaults: %+v", s)
	}
	no := false
	if err := a.settings.change(func(s *settings) { s.AutoUpdate, s.CloseToTray = &no, &no }); err != nil {
		t.Fatal(err)
	}
	s := openSettings(a.settings.path).get()
	if s.autoUpdate() || s.CloseToTray == nil || *s.CloseToTray {
		t.Fatalf("read back: %+v", s)
	}
	if err := os.WriteFile(a.settings.path, []byte(`{"auto_update": 5`), 0600); err != nil {
		t.Fatal(err)
	}
	if !openSettings(a.settings.path).get().autoUpdate() {
		t.Fatal("a broken file should mean the defaults")
	}
}

func TestLogbookKeepsTheNewestLines(t *testing.T) {
	l := newLogbook(filepath.Join(t.TempDir(), "x.log"))
	defer l.close()
	l.max = 4000
	for i := 0; i < 1000; i++ {
		l.add(fmt.Sprintf("line %d", i))
	}
	lines, seen := l.since(0)
	if len(lines) != logLines || lines[len(lines)-1] != "line 999" || seen != 1000 {
		t.Fatalf("%d lines, last %q, seen %d", len(lines), lines[len(lines)-1], seen)
	}
	l.add("one more")
	if lines, _ = l.since(seen); len(lines) != 1 || lines[0] != "one more" {
		t.Fatalf("since: %q", lines)
	}
	raw, err := os.ReadFile(l.path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 4000 || !strings.HasSuffix(string(raw), "line 999\none more\n") || !strings.HasPrefix(string(raw), "line ") {
		t.Fatalf("file has %d bytes, starts %.20q", len(raw), raw)
	}
}

func TestLogbookContinuesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	for _, line := range []string{"first run", "second run"} {
		l := newLogbook(path)
		l.add(line)
		l.close()
		l.add("not in the file")
	}
	raw, _ := os.ReadFile(path)
	if s := string(raw); !strings.Contains(s, "first run\n") || !strings.HasSuffix(s, "second run\n") || strings.Contains(s, "not in") {
		t.Fatalf("%q", s)
	}
}

func TestStatusShowsWhyItStopped(t *testing.T) {
	a := testApp(t)
	if _, bad := a.status(); bad {
		t.Fatal("bad without a reason")
	}
	a.setFailed(errors.New("no folder\nmore help"))
	rows, bad := a.status()
	if !bad || rows[0] != (row{"Stopped", "no folder", true}) {
		t.Fatalf("%v %v", rows, bad)
	}
}
