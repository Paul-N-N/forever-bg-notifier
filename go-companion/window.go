package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// What the companion shows in its window (app.go). See "Window and
// tray" in SPEC.md.

// quietTime is how long after a signal an update may restart the
// program: by then the pop is over.
const quietTime = signalFresh

// newApp describes the window. cfgErr is why the config could not be
// read, if so; cfg may then be nil.
func newApp(cfg *Config, cfgErr error, path string, pathGiven, dryRun, tray bool) *app {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs // a start with Windows begins in another folder
	}
	a := &app{
		name:    "Forever BG Notifier",
		id:      "ForeverBGNotifier",
		version: companionVersion,
		config:  path,
		logName: "companion.log",
		tray:    tray,
		from:    newUpdateSource(),
	}
	if pathGiven {
		a.args = append(a.args, "--config", path)
	}
	if dryRun {
		a.args = append(a.args, "--dry-run")
	}
	if cfgErr != nil {
		a.work = func() error { return cfgErr }
		a.rows = func() []row { return nil }
		a.test = func() { a.logf("no test sent: config.json could not be read") }
		return a
	}
	if dryRun = dryRun || boolVal(cfg.DryRun, false); dryRun {
		a.id += "DryRun" // may run beside the real one
		a.name += " (dry run)"
	}
	if ok, _, _, _ := validateWebhook(cfg.WebhookURL); !ok && !dryRun {
		a.setup = func() {
			runSetupWizard(cfg)
			fmt.Print("\nPress Enter to close this and open the window.")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
	}
	a.work = func() error { return watch(cfg, dryRun, false) }
	a.rows = func() []row { return windowRowsFor(cfg, dryRun) }
	a.test = func() {
		if dryRun {
			a.logf("no test sent: this is a dry run")
			return
		}
		sendTests(cfg)
	}
	a.hold = func() func() { return holdScan(cfg) }
	cfg.alert = func(title, text string) { a.notify(title, text) }
	return a
}

func windowRowsFor(cfg *Config, dryRun bool) []row {
	ok, reason, _, _ := validateWebhook(cfg.WebhookURL)
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	rows := []row{
		{Label: "Watching", Value: valueOr(cfg.shotsDir, "not yet")},
		{Label: "Last pop", Value: "none since the start"},
	}
	if cfg.lastPop != "" {
		rows[1].Value = cfg.lastPop + ", " + cfg.lastSignal.Format("Jan 2, 15:04")
	}
	discord := row{Label: "Discord", Value: "ready"}
	switch {
	case dryRun:
		discord.Value = "dry run, nothing is posted"
	case !ok:
		discord = row{"Discord", "webhook_url: " + reason, true}
	case cfg.discord == "failed":
		discord = row{"Discord", "the last message could not be posted", true}
	case !isDigits(strings.TrimSpace(cfg.MentionUserID)):
		discord.Value = "ready, but without mention_user_id your phone may stay silent"
	case cfg.discord == "posted":
		discord.Value = "last message posted"
	}
	rows = append(rows, discord)
	link := func(label, name, idle string) {
		r := row{Label: label, Value: valueOr(cfg.linkStatus[name], idle)}
		r.Bad = r.Value == "failed" || r.Value == "not answering"
		rows = append(rows, r)
	}
	for _, d := range displays(cfg) {
		idle := "connecting"
		if dryRun {
			idle = "not used in a dry run"
		}
		link(strings.ToUpper(d.name[:1])+d.name[1:], d.name, idle)
	}
	if ntfyEnabled(cfg) {
		link("ntfy", "ntfy", "ready")
	}
	return rows
}

// noteSignal remembers a decoded signal for the window.
func noteSignal(cfg *Config, payload map[string]any) {
	what := valueOr(strField(payload, "map"), "Battleground")
	if strField(payload, "type") == "test" {
		what = "test"
	}
	if char := strField(payload, "char"); char != "" {
		what += " (" + char + ")"
	}
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	cfg.lastPop, cfg.lastSignal = what, time.Now()
}

func noteDiscord(cfg *Config, posted bool) {
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	cfg.discord = map[bool]string{true: "posted", false: "failed"}[posted]
}

// alertOnce tells the user on the PC that a pop did not reach Discord,
// at the first failure: there may still be time to accept.
func alertOnce(cfg *Config, file string, payload map[string]any) {
	cfg.mu.Lock()
	known := cfg.alerted[file]
	if cfg.alerted == nil {
		cfg.alerted = map[string]bool{}
	}
	cfg.alerted[file] = true
	cfg.mu.Unlock()
	if known || cfg.alert == nil {
		return
	}
	title := "Queue popped: " + valueOr(strField(payload, "map"), "Battleground")
	if strField(payload, "type") == "test" {
		title = "Test from the game"
	}
	cfg.alert(title, "Discord could not be reached, so your phone may not have been pinged.")
}

// holdScan pauses watching when no pop is going on, so an update can
// restart the program. It returns how to go on, or nil when it is a bad
// moment.
func holdScan(cfg *Config) func() {
	cfg.scan.Lock()
	cfg.mu.Lock()
	quiet := time.Since(cfg.lastSignal) >= quietTime
	cfg.mu.Unlock()
	if !quiet || cfg.pending.Load() > 0 {
		cfg.scan.Unlock()
		return nil
	}
	return cfg.scan.Unlock
}

// sendTests sends one test to everything that is set up.
func sendTests(cfg *Config) {
	signal := map[string]any{"type": "test", "map": "Warsong Gulch", "char": "Companion"}
	cfg.pending.Add(1)
	defer cfg.pending.Add(-1)
	report := func(name string, err error) {
		if err != nil {
			errorf("test to %s failed: %v", name, err)
			return
		}
		fmt.Printf("[%s] test sent to %s\n", time.Now().Format("15:04:05"), name)
	}
	url, uid := discordConfig(cfg)
	if ok, reason, _, _ := validateWebhook(url); !ok {
		report("Discord", errors.New("webhook_url: "+reason))
	} else {
		posted, _ := sendDiscord(url, buildDiscordBody(signal, uid, cfg))
		noteDiscord(cfg, posted)
		if posted {
			report("Discord", nil)
		} // else sendDiscord has logged why
	}
	link := func(name string, err error) {
		report(name, err)
		setLinkStatus(cfg, name, map[bool]string{true: "posted", false: "failed"}[err == nil])
	}
	for _, d := range displays(cfg) {
		link(d.name, d.send("", signal, onceWindow))
	}
	if ntfyEnabled(cfg) {
		link("ntfy", sendNtfy(cfg, signal, onceWindow))
	}
}
