package main

import (
	"strings"
	"testing"
	"time"
)

func TestWindowRows(t *testing.T) {
	cfg := &Config{WebhookURL: "https://discord.com/api/webhooks/1/" + strings.Repeat("x", 30), MentionUserID: "1",
		PicoURL: "http://192.0.2.1/pop", NtfyURL: "https://ntfy.example", NtfyTopic: "secret-topic"}
	find := func(label string) row {
		t.Helper()
		for _, r := range windowRowsFor(cfg, false) {
			if strings.Contains(r.Value, "xxxx") || strings.Contains(r.Value, "secret-topic") {
				t.Fatalf("secret shown: %v", r)
			}
			if r.Label == label {
				return r
			}
		}
		t.Fatalf("no %s", label)
		return row{}
	}
	if find("Discord").Bad || find("Pico").Bad || find("ntfy").Bad {
		t.Fatal("bad before anything happened")
	}
	noteDiscord(cfg, false)
	cfg.linkStatus = map[string]string{"pico": "not answering"}
	if !find("Discord").Bad || !find("Pico").Bad {
		t.Fatal("failures not shown")
	}
	noteSignal(cfg, map[string]any{"map": "Arathi Basin", "char": "Flano"})
	if v := find("Last pop").Value; !strings.HasPrefix(v, "Arathi Basin (Flano), ") {
		t.Fatal(v)
	}
}

func TestOneAlertPerLostPop(t *testing.T) {
	defer func(d float64) { discordBaseDelay = d }(discordBaseDelay)
	discordBaseDelay = 0.001
	url, _ := discordStub(t, 500)
	dir := t.TempDir()
	cfg := &Config{WebhookURL: url, configDir: dir}
	var titles []string
	cfg.alert = func(title, _ string) { titles = append(titles, title) }
	writeSignal(t, dir, "a.tga", 0)
	seen := map[string]bool{}
	scanOnce(cfg, dir, seen, false)
	scanOnce(cfg, dir, seen, false) // a retry of the same signal
	if len(titles) != 1 || titles[0] != "Queue popped: Arathi Basin" {
		t.Fatalf("%q", titles)
	}
}

func TestUpdateWaitsForThePop(t *testing.T) {
	cfg := &Config{}
	resume := holdScan(cfg)
	if resume == nil {
		t.Fatal("nothing is going on")
	}
	if cfg.scan.TryLock() {
		t.Fatal("scanning is not paused")
	}
	resume()
	cfg.pending.Add(1)
	if holdScan(cfg) != nil {
		t.Fatal("a delivery is under way")
	}
	cfg.pending.Add(-1)
	cfg.lastSignal = time.Now().Add(-quietTime / 2)
	if holdScan(cfg) != nil {
		t.Fatal("a pop is open")
	}
	cfg.lastSignal = time.Now().Add(-quietTime)
	if holdScan(cfg) == nil {
		t.Fatal("the pop is over")
	}
}
