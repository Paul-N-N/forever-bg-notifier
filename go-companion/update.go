package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Self-update, the same in forever-bg-notifier and desk-companion. Where
// updates come from and how they are checked is in update_source.go.

const maxProgramSize = 64 << 20

// Variables so tests don't have to wait.
var (
	updateRetry = time.Hour // after a check that failed
	holdRetry   = 5 * time.Second
)

// release is a version that can be installed. fetch returns the exe and
// must have checked where it comes from.
type release struct {
	version string
	fetch   func() ([]byte, error)
}

// updateSource finds the newest release; an empty version means it is
// not known yet.
type updateSource struct {
	latest func() (release, error)
	first  time.Duration // from the start to the first check
	every  time.Duration
}

type updater struct {
	app *app
	exe string
	now chan struct{} // "Check for updates"

	// From app_windows.go, replaced in tests.
	probe   func(exe string) (version string, err error)
	handoff func(u *updater) error // returns only when the new exe did not start
	confirm func(question string) bool

	mu    sync.Mutex
	state string
}

func newUpdater(a *app) *updater {
	u := &updater{app: a, now: make(chan struct{}, 1)}
	u.exe, _ = os.Executable()
	return u
}

func (u *updater) text() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.state == "" {
		if !u.app.settings.get().autoUpdate() {
			return "automatic updates are off"
		}
		return "not checked yet"
	}
	return u.state
}

// say sets the text in the window and logs it when it is news.
func (u *updater) say(news bool, format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	u.mu.Lock()
	changed := u.state != text
	u.state = text
	u.mu.Unlock()
	if news && changed {
		u.app.logf("update: %s", text)
	}
}

func (u *updater) checkNow() {
	select {
	case u.now <- struct{}{}:
	default:
	}
}

func (u *updater) loop() {
	wait := u.app.from.first
	for {
		manual := false
		select {
		case <-time.After(wait):
		case <-u.now:
			manual = true
		}
		wait = u.app.from.every
		if !manual && !u.app.settings.get().autoUpdate() {
			u.say(false, "automatic updates are off")
			continue
		}
		if err := u.check(manual); err != nil {
			u.say(true, "%v", err)
			wait = updateRetry
		}
	}
}

// check looks for a newer version and installs it.
func (u *updater) check(manual bool) error {
	a := u.app
	rel, err := a.from.latest()
	if err != nil {
		return fmt.Errorf("could not check: %w", err)
	}
	if rel.version == "" {
		u.say(false, "waiting for the server")
		return nil
	}
	if !newer(rel.version, a.version) {
		u.say(false, "%s is up to date (checked %s)", a.version, time.Now().Format("Jan 2, 15:04"))
		return nil
	}
	if !manual && a.settings.get().SkipVersion == rel.version {
		u.say(false, "%s did not start here, staying on %s", rel.version, a.version)
		return nil
	}
	if manual && !a.settings.get().autoUpdate() &&
		!u.confirm(fmt.Sprintf("Version %s is available. You have %s.\n\nInstall it now?", rel.version, a.version)) {
		u.say(false, "%s is available", rel.version)
		return nil
	}

	u.say(true, "downloading %s", rel.version)
	program, err := rel.fetch()
	if err != nil {
		return fmt.Errorf("could not download %s: %w", rel.version, err)
	}
	fresh := besideExe(u.exe, "new")
	if err := os.WriteFile(fresh, program, 0700); err != nil {
		return fmt.Errorf("%s is available, but this folder can't be written: %w", rel.version, err)
	}
	defer os.Remove(fresh) // gone already once it is installed
	if got, err := u.probe(fresh); err != nil {
		return u.giveUp(rel.version, err)
	} else if got != rel.version {
		return u.giveUp(rel.version, fmt.Errorf("it says it is version %q", got))
	}

	resume := func() {}
	for a.hold != nil {
		if resume = a.hold(); resume != nil {
			break
		}
		u.say(true, "%s is ready and installs after the current pop", rel.version)
		time.Sleep(holdRetry)
		if !manual && !a.settings.get().autoUpdate() {
			u.say(true, "%s was not installed, automatic updates are off", rel.version)
			return nil
		}
	}
	defer resume()
	u.say(true, "installing %s", rel.version)
	if err := swapIn(u.exe); err != nil {
		return fmt.Errorf("could not install %s: %w", rel.version, err)
	}
	err = u.handoff(u)
	if back := swapBack(u.exe); back != nil {
		err = fmt.Errorf("%w; the old program could not be put back: %v", err, back)
	}
	return u.giveUp(rel.version, err)
}

// giveUp skips a version that does not work on this PC.
func (u *updater) giveUp(version string, err error) error {
	if serr := u.app.settings.change(func(s *settings) { s.SkipVersion = version }); serr != nil {
		u.app.logf("could not save the settings: %v", serr)
	}
	u.app.notify(u.app.name+" was not updated",
		fmt.Sprintf("Version %s did not start, so %s keeps running. You can install it by hand.", version, u.app.version))
	return fmt.Errorf("%s did not start here: %w", version, err)
}

// ---------------------------------------------------------------- files

// besideExe is name.exe -> name.<tag>.exe.
func besideExe(exe, tag string) string {
	ext := filepath.Ext(exe)
	return strings.TrimSuffix(exe, ext) + "." + tag + ext
}

// swapIn puts the new exe in place of the running one, which Windows
// lets us rename but not overwrite.
func swapIn(exe string) error {
	old := besideExe(exe, "old")
	if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(exe, old); err != nil {
		return err
	}
	if err := os.Rename(besideExe(exe, "new"), exe); err != nil {
		return errors.Join(err, os.Rename(old, exe))
	}
	return nil
}

// swapBack undoes swapIn. Virus scanners can hold a file for a moment.
func swapBack(exe string) (err error) {
	for try := 0; try < 20; try++ {
		if err = os.Remove(exe); err == nil || errors.Is(err, os.ErrNotExist) {
			return os.Rename(besideExe(exe, "old"), exe)
		}
		time.Sleep(250 * time.Millisecond)
	}
	return err
}

// ---------------------------------------------------------------- versions

// parseVersion reads 1.2.3 or 1.2.3-test.
func parseVersion(s string) (n [3]int, pre string, ok bool) {
	core, pre, _ := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return n, "", false
	}
	for i, p := range parts {
		v, err := strconv.ParseUint(p, 10, 31)
		if err != nil {
			return n, "", false
		}
		n[i] = int(v)
	}
	return n, pre, true
}

// newer says whether offered should replace current. Pre-releases are
// never offered, but the release replaces its own pre-release.
func newer(offered, current string) bool {
	o, opre, ok := parseVersion(offered)
	c, cpre, cok := parseVersion(current)
	if !ok || !cok || opre != "" {
		return false
	}
	for i := range o {
		if o[i] != c[i] {
			return o[i] > c[i]
		}
	}
	return cpre != ""
}
