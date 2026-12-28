package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The parts of the window that don't need Windows. app.go, update.go and
// app_windows.go are the same in forever-bg-notifier and desk-companion:
// change both.

// row is one status line in the window.
type row struct {
	Label, Value string
	Bad          bool // shown in red, and the tray icon gets its red dot
}

// app is a program with a window. The functions are called from other
// goroutines than work.
type app struct {
	name    string // for people
	id      string // for Windows: letters only
	version string
	config  string   // config.json; settings.json and the log go beside it
	logName string   // file name of the log
	args    []string // repeated when the program restarts itself
	tray    bool     // start hidden

	setup func()        // first-run questions in a console, or nil
	work  func() error  // runs until it fails
	rows  func() []row  // the current state
	test  func()        // "Send test"
	hold  func() func() // pauses work for a restart and returns how to go on; nil when it is a bad moment
	from  *updateSource // nil: no updates

	log      *logbook
	settings *settingsFile
	updates  *updater

	mu     sync.Mutex
	failed string                   // why work ended
	alert  func(title, text string) // set once there is a tray icon
}

// notify shows a Windows notification.
func (a *app) notify(title, text string) {
	a.mu.Lock()
	alert := a.alert
	a.mu.Unlock()
	if alert != nil {
		alert(title, text)
	}
}

func (a *app) logf(format string, args ...any) {
	a.log.add(fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...)))
}

func (a *app) setFailed(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failed = err.Error()
}

func (a *app) failure() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.failed
}

// status is every line for the window, and whether something is wrong.
func (a *app) status() (rows []row, bad bool) {
	if f := a.failure(); f != "" {
		first, _, _ := strings.Cut(f, "\n")
		rows = append(rows, row{"Stopped", first, true})
	}
	rows = append(rows, a.rows()...)
	if a.updates != nil {
		rows = append(rows, row{Label: "Updates", Value: a.updates.text()})
	}
	for _, r := range rows {
		bad = bad || r.Bad
	}
	return rows, bad
}

// ---------------------------------------------------------------- settings

// settings are the choices made in the window. They are apart from
// config.json so that file, with its secrets, is never rewritten.
type settings struct {
	CloseToTray *bool  `json:"close_to_tray,omitempty"` // nil: ask at the first X
	AutoUpdate  *bool  `json:"auto_update,omitempty"`   // nil: on
	SkipVersion string `json:"skip_version,omitempty"`  // did not start here
	HintShown   bool   `json:"tray_hint_shown,omitempty"`
}

func (s settings) autoUpdate() bool { return s.AutoUpdate == nil || *s.AutoUpdate }

type settingsFile struct {
	path string
	mu   sync.Mutex
	now  settings
}

// openSettings never fails: an unreadable file means the defaults.
func openSettings(path string) *settingsFile {
	f := &settingsFile{path: path}
	if raw, err := os.ReadFile(path); err == nil && json.Unmarshal(raw, &f.now) != nil {
		f.now = settings{}
	}
	return f
}

func (f *settingsFile) get() settings {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *settingsFile) change(edit func(*settings)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	edit(&f.now)
	raw, err := json.MarshalIndent(f.now, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(f.path+".tmp", append(raw, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(f.path+".tmp", f.path)
}

// ---------------------------------------------------------------- log

const (
	logLines   = 300 // kept for the window
	maxLogSize = 1 << 20
)

// logbook keeps the newest lines for the window and all of them, up to
// a limit, in a file.
type logbook struct {
	path string
	max  int64

	mu    sync.Mutex
	lines []string
	count int // lines ever added
	file  *os.File
	size  int64
	day   string
}

func newLogbook(path string) *logbook {
	l := &logbook{path: path, max: maxLogSize}
	l.open()
	return l
}

// open starts writing to the file. Without a file the window still works.
func (l *logbook) open() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		return
	}
	// Not O_APPEND: Windows then refuses to shorten the file.
	f, err := os.OpenFile(l.path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return
	}
	if l.size, err = f.Seek(0, io.SeekEnd); err != nil {
		f.Close()
		return
	}
	l.file, l.day = f, ""
}

// close lets another process write the file.
func (l *logbook) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		l.file.Close()
		l.file = nil
	}
}

func (l *logbook) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	if len(l.lines) > logLines {
		l.lines = append([]string{}, l.lines[len(l.lines)-logLines:]...)
	}
	l.count++
	if l.file == nil {
		return
	}
	text := line + "\n"
	if day := time.Now().Format("2006-01-02"); day != l.day { // the lines only have the time
		l.day = day
		text = "==== " + day + " ====\n" + text
	}
	n, err := l.file.WriteString(text)
	l.size += int64(n)
	if err == nil && l.size > l.max {
		l.shorten()
	}
}

// shorten drops the older half of the file; the caller holds mu.
func (l *logbook) shorten() {
	tail := make([]byte, l.max/2)
	n, err := l.file.ReadAt(tail, l.size-int64(len(tail)))
	if err != nil && err != io.EOF {
		return
	}
	tail = tail[:n]
	for i, c := range tail { // start with a whole line
		if c == '\n' {
			tail = tail[i+1:]
			break
		}
	}
	if l.file.Truncate(0) != nil {
		return
	}
	if _, err := l.file.Seek(0, io.SeekStart); err != nil {
		return
	}
	n, _ = l.file.Write(tail)
	l.size = int64(n)
}

// since returns the lines added after the first seen ones, as far as
// they are kept, and the new count.
func (l *logbook) since(seen int) ([]string, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := min(l.count-seen, len(l.lines))
	return append([]string{}, l.lines[len(l.lines)-n:]...), l.count
}

// capture sends everything the program prints to the logbook.
func (l *logbook) capture() error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	os.Stdout, os.Stderr = w, w
	go func() {
		in := bufio.NewReader(r)
		for {
			line, err := in.ReadString('\n')
			if line = strings.TrimRight(line, "\r\n"); line != "" {
				l.add(line)
			}
			if err != nil {
				return
			}
		}
	}()
	return nil
}

// prepare opens the files beside the config.
func (a *app) prepare() {
	dir := filepath.Dir(a.config)
	a.settings = openSettings(filepath.Join(dir, "settings.json"))
	a.log = newLogbook(filepath.Join(dir, a.logName))
	if a.from != nil {
		a.updates = newUpdater(a)
	}
}
