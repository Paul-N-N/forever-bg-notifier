package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeSignal drops a valid signal screenshot of the given age into dir.
func writeSignal(t *testing.T, dir, name string, age time.Duration) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"v": 1, "type": "pop", "map": "Arathi Basin", "char": "Flano Wren",
		"waited": 754, "expires": 88,
	})
	rows, err := encodeRows(raw, 480)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, renderTGA(rows, 4), 0600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return path
}

// discordStub answers each POST with the next status (the last repeats)
// and records the bodies it was sent.
func discordStub(t *testing.T, statuses ...int) (string, *[]map[string]any) {
	t.Helper()
	bodies := &[]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		status := statuses[min(len(*bodies), len(statuses)-1)]
		*bodies = append(*bodies, body)
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/hook", bodies
}

func fastRetries(t *testing.T) {
	t.Helper()
	old := discordBaseDelay
	discordBaseDelay = 0.001
	t.Cleanup(func() { discordBaseDelay = old })
}

// runOnce runs the real entry point with --once plus any extra flags.
func runOnce(t *testing.T, webhook, shots string, extra ...string) {
	t.Helper()
	for _, v := range []string{"DISCORD_WEBHOOK_URL", "DISCORD_USER_ID", "SCREENSHOTS_DIR"} {
		t.Setenv(v, "")
	}
	raw, _ := json.Marshal(map[string]any{
		"webhook_url": webhook, "mention_user_id": "111222333", "screenshots_dir": shots,
	})
	cfg := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfg, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if code := run(append([]string{"--config", cfg, "--once"}, extra...)); code != 0 {
		t.Fatalf("run exited %d", code)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestNetworkErrorDoesNotLogWebhook(t *testing.T) {
	fastRetries(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	dead := srv.URL
	srv.Close()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	for _, base := range []string{dead, "http://bad host"} {
		sendDiscord(base+"/api/webhooks/123/SUPERSECRETTOKEN", map[string]any{})
	}
	os.Stderr = old
	w.Close()
	logged, _ := io.ReadAll(r)
	if len(logged) == 0 {
		t.Fatal("expected the failures to be logged")
	}
	if strings.Contains(string(logged), "SUPERSECRETTOKEN") {
		t.Fatalf("webhook token leaked to the log: %s", logged)
	}
}

func TestDryRunKeepsSignals(t *testing.T) {
	url, bodies := discordStub(t, 204)
	dir := t.TempDir()
	fresh := writeSignal(t, dir, "fresh.tga", 0)
	stale := writeSignal(t, dir, "stale.tga", time.Hour)
	runOnce(t, url, dir, "--dry-run")
	if len(*bodies) != 0 {
		t.Errorf("dry run posted %d message(s)", len(*bodies))
	}
	if !exists(fresh) || !exists(stale) {
		t.Errorf("dry run deleted a signal: fresh kept=%v stale kept=%v", exists(fresh), exists(stale))
	}
}

func TestOncePostsFreshSignalAndDropsStale(t *testing.T) {
	url, bodies := discordStub(t, 204)
	dir := t.TempDir()
	fresh := writeSignal(t, dir, "fresh.tga", 30*time.Second)
	stale := writeSignal(t, dir, "stale.tga", time.Hour)
	runOnce(t, url, dir)
	if len(*bodies) != 1 {
		t.Fatalf("want exactly the fresh signal posted, got %d posts", len(*bodies))
	}
	if exists(fresh) || exists(stale) {
		t.Errorf("signals should be gone: fresh kept=%v stale kept=%v", exists(fresh), exists(stale))
	}
	// 88s to accept, taken ~30s ago: the ping must not promise 1:28.
	raw, _ := json.Marshal((*bodies)[0])
	if strings.Contains(string(raw), `"1:28"`) || !strings.Contains(string(raw), `"5`) {
		t.Errorf("accept time not adjusted for the delay: %s", raw)
	}
}

func TestStaleSignalsKeptWhenDeleteDisabled(t *testing.T) {
	dir := t.TempDir()
	stale := writeSignal(t, dir, "stale.tga", time.Hour)
	cfg := &Config{DeleteAfterPost: boolPtr(false)}
	cleanupStaleSignals(cfg, dir)
	if !exists(stale) {
		t.Error("cleanup ignored delete_after_post=false")
	}
}

func TestFailedPostIsRetriedNextScan(t *testing.T) {
	fastRetries(t)
	url, bodies := discordStub(t, 500, 500, 500, 500, 204)
	dir := t.TempDir()
	sig := writeSignal(t, dir, "sig.tga", 0)
	cfg := &Config{WebhookURL: url, configDir: t.TempDir()}
	seen := map[string]bool{}
	scanOnce(cfg, dir, seen, false)
	if !exists(sig) {
		t.Fatal("unposted signal was deleted")
	}
	scanOnce(cfg, dir, seen, false)
	if len(*bodies) != 5 || exists(sig) {
		t.Fatalf("want 5 POSTs and the file deleted, got %d, kept=%v", len(*bodies), exists(sig))
	}
}

func TestRejectedPostIsNotRetried(t *testing.T) {
	fastRetries(t)
	url, bodies := discordStub(t, 404)
	dir := t.TempDir()
	writeSignal(t, dir, "sig.tga", 0)
	cfg := &Config{WebhookURL: url, configDir: t.TempDir()}
	seen := map[string]bool{}
	scanOnce(cfg, dir, seen, false)
	scanOnce(cfg, dir, seen, false)
	if len(*bodies) != 1 {
		t.Fatalf("a 404 webhook must not be hammered, got %d POSTs", len(*bodies))
	}
}

// Regression: an ordinary screenshot whose top row has only 4-8
// light/dark runs crashed the companion (slice out of range).
func TestFewRunsDoNotPanic(t *testing.T) {
	for n := 1; n <= 12; n++ {
		row := make([]uint8, 300)
		for i := range row {
			row[i] = uint8(i * n / len(row) % 2)
		}
		img := decodeTGA(renderTGA([][]uint8{row}, 1))
		if got := decodeSignal(img); got != nil {
			t.Errorf("%d runs: false positive %q", n, got)
		}
	}
}

// Regression: a file that cannot be stat'ed (deleted mid-scan; here a
// dangling link) crashed the sort.
func TestListImagesSkipsVanishedFiles(t *testing.T) {
	dir := t.TempDir()
	keep := writeSignal(t, dir, "keep.tga", 0)
	if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "dangling.tga")); err != nil {
		t.Skip("symlinks unavailable")
	}
	if got := listImages(dir); len(got) != 1 || got[0] != keep {
		t.Fatalf("listImages = %v, want only %s", got, keep)
	}
}

// The display must not wait for Discord, and Discord retries must not
// push the same pop to it again.
func TestPicoPushIsPromptAndNotRepeated(t *testing.T) {
	picoHit := make(chan map[string]any, 10)
	pico := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		picoHit <- body
	}))
	defer pico.Close()
	picoFirst := make(chan bool, 1)
	calls := 0
	discord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 { // hold Discord's answer until the Pico was reached
			select {
			case b := <-picoHit:
				picoHit <- b
				picoFirst <- true
			case <-time.After(3 * time.Second):
				picoFirst <- false
			}
		}
		if calls <= 4 {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(204)
	}))
	defer discord.Close()

	fastRetries(t)
	dir := t.TempDir()
	sig := writeSignal(t, dir, "sig.tga", 0)
	cfg := &Config{WebhookURL: discord.URL, PicoURL: pico.URL, configDir: t.TempDir()}
	seen := map[string]bool{}
	scanOnce(cfg, dir, seen, false)
	scanOnce(cfg, dir, seen, false)
	if !<-picoFirst {
		t.Error("the Pico push waited for Discord")
	}
	if exists(sig) {
		t.Error("signal should be posted and deleted on the second scan")
	}
	if len(picoHit) != 1 {
		t.Errorf("want 1 Pico push, got %d", len(picoHit))
	}
}

func TestUnknownExpiryIsLeftOut(t *testing.T) {
	path := writeSignal(t, t.TempDir(), "sig.tga", 30*time.Second)
	unknown := map[string]any{"expires": 0.0}
	adjustExpires(unknown, path)
	if _, ok := unknown["expires"]; ok {
		t.Errorf("0 from the game means unknown, got %v", unknown)
	}
	late := map[string]any{"expires": 10.0}
	adjustExpires(late, path)
	if late["expires"] != 0.0 {
		t.Errorf("a pop past its window must be 0, got %v", late)
	}
}
