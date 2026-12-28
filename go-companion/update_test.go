package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		offered, current string
		want             bool
	}{
		{"1.2.0", "1.1.9", true}, {"1.10.0", "1.9.0", true}, {"2.0.0", "1.9.9", true},
		{"1.2.0", "1.2.0", false}, {"1.1.0", "1.2.0", false},
		{"1.2.0", "1.2.0-test", true}, {"1.1.0", "1.2.0-test", false}, {"1.3.0-rc1", "1.2.0", false},
		{"", "1.2.0", false}, {"1.3", "1.2.0", false}, {"1.3.x", "1.2.0", false}, {"1.-3.0", "1.2.0", false},
	} {
		if got := newer(c.offered, c.current); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.offered, c.current, got)
		}
	}
}

// testUpdater offers version, whose program says it is probed.
func testUpdater(t *testing.T, version, probed string) (*updater, *int) {
	t.Helper()
	a := testApp(t)
	exe := filepath.Join(t.TempDir(), "app.exe")
	if err := os.WriteFile(exe, []byte("old"), 0700); err != nil {
		t.Fatal(err)
	}
	fetched := 0
	a.from = &updateSource{latest: func() (release, error) {
		return release{version, func() ([]byte, error) { fetched++; return []byte("new"), nil }}, nil
	}}
	u := &updater{app: a, exe: exe, now: make(chan struct{}, 1),
		probe:   func(string) (string, error) { return probed, nil },
		confirm: func(string) bool { t.Error("asked"); return false },
		handoff: func(*updater) error { t.Error("handed off"); return nil }}
	a.updates = u
	return u, &fetched
}

func content(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "(none)"
	} else if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestUpdateSwapsTheProgram(t *testing.T) {
	u, _ := testUpdater(t, "1.3.0", "1.3.0")
	type ended struct{}
	u.handoff = func(*updater) error {
		if content(t, u.exe) != "new" || content(t, besideExe(u.exe, "old")) != "old" {
			t.Error("the files were not swapped")
		}
		panic(ended{}) // the real one ends the process
	}
	defer func() {
		if _, ok := recover().(ended); !ok {
			t.Fatal("no handoff")
		}
		if content(t, u.exe) != "new" {
			t.Error("the new program is gone")
		}
	}()
	t.Fatal(u.check(false))
}

func TestFailedUpdateIsUndoneAndSkipped(t *testing.T) {
	u, fetched := testUpdater(t, "1.3.0", "1.3.0")
	alerts, resumed, handoffs := 0, 0, 0
	u.app.alert = func(string, string) { alerts++ }
	u.app.hold = func() func() { return func() { resumed++ } }
	u.handoff = func(*updater) error { handoffs++; return errors.New("it ended right away") }
	if err := u.check(false); err == nil || !strings.Contains(err.Error(), "ended right away") {
		t.Fatal(err)
	}
	if content(t, u.exe) != "old" || content(t, besideExe(u.exe, "new")) != "(none)" {
		t.Fatal("the old program is not back")
	}
	if alerts != 1 || resumed != 1 || u.app.settings.get().SkipVersion != "1.3.0" {
		t.Fatalf("alerts %d, resumed %d, %+v", alerts, resumed, u.app.settings.get())
	}
	if err := u.check(false); err != nil || *fetched != 1 {
		t.Fatalf("tried a skipped version again: %v", err)
	}
	if err := u.check(true); err == nil || handoffs != 2 {
		t.Fatal("asking for it should try again")
	}
}

func TestWrongProgramIsNotInstalled(t *testing.T) {
	u, _ := testUpdater(t, "1.3.0", "1.2.0")
	if err := u.check(false); err == nil || content(t, u.exe) != "old" {
		t.Fatalf("%v", err)
	}
}

func TestNoDowngrade(t *testing.T) {
	u, fetched := testUpdater(t, "1.1.0", "")
	if err := u.check(true); err != nil || *fetched != 0 || !strings.Contains(u.text(), "up to date") {
		t.Fatalf("%v %q", err, u.text())
	}
}

func TestUpdateWaitsForAQuietMoment(t *testing.T) {
	defer func(d time.Duration) { holdRetry = d }(holdRetry)
	holdRetry = time.Millisecond
	u, _ := testUpdater(t, "1.3.0", "1.3.0")
	tries := 0
	u.app.hold = func() func() {
		if tries++; tries < 3 {
			return nil
		}
		return func() {}
	}
	u.handoff = func(*updater) error { return errors.New("x") }
	if u.check(false); tries != 3 {
		t.Fatalf("%d tries", tries)
	}
	// Turning updates off while waiting calls it off.
	u, _ = testUpdater(t, "1.3.0", "1.3.0")
	u.app.hold = func() func() {
		off := false
		_ = u.app.settings.change(func(s *settings) { s.AutoUpdate = &off })
		return nil
	}
	if err := u.check(false); err != nil || content(t, u.exe) != "old" {
		t.Fatal(err)
	}
}

func TestManualCheckAsksWhenAutomaticIsOff(t *testing.T) {
	u, fetched := testUpdater(t, "1.3.0", "1.3.0")
	off, asked := false, 0
	_ = u.app.settings.change(func(s *settings) { s.AutoUpdate = &off })
	u.confirm = func(string) bool { asked++; return false }
	if err := u.check(true); err != nil || asked != 1 || *fetched != 0 {
		t.Fatalf("%v, asked %d, fetched %d", err, asked, *fetched)
	}
}
