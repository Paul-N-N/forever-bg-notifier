package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type picoHit struct {
	path, token string
	body        map[string]any
	at          time.Time
}

// picoStub answers with the given statuses in order, then 200.
func picoStub(t *testing.T, statuses ...int) (string, func() []picoHit) {
	t.Helper()
	var mu sync.Mutex
	var hits []picoHit
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		n := len(hits)
		hits = append(hits, picoHit{r.URL.Path, r.Header.Get("X-FBN-Token"), body, time.Now()})
		mu.Unlock()
		if n < len(statuses) && statuses[n] != 200 {
			w.WriteHeader(statuses[n])
			return
		}
		_, _ = io.WriteString(w, `{"ok": true, "version": "9.9"}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/pop", func() []picoHit {
		mu.Lock()
		defer mu.Unlock()
		return append([]picoHit(nil), hits...)
	}
}

func fastPico(t *testing.T, retry, beat time.Duration) {
	t.Helper()
	oldRetry, oldBeat := picoRetryDelay, picoHeartbeat
	picoRetryDelay, picoHeartbeat = retry, beat
	t.Cleanup(func() { picoRetryDelay, picoHeartbeat = oldRetry, oldBeat })
}

func TestSendPicoRetriesWhileThePopIsOpen(t *testing.T) {
	fastPico(t, 600*time.Millisecond, time.Hour)
	url, hits := picoStub(t, 503, 503)
	pop := map[string]any{"type": "pop", "map": "Warsong Gulch", "expires": 60.0}
	if err := sendPico(&Config{PicoURL: url, PicoToken: "tok"}, "sig", pop, 0); err != nil {
		t.Fatal(err)
	}
	got := hits()
	if len(got) != 3 {
		t.Fatalf("want 3 attempts, got %d", len(got))
	}
	if got[0].body["id"] == nil || got[0].body["id"] != got[2].body["id"] {
		t.Errorf("attempts must share an id: %v / %v", got[0].body, got[2].body)
	}
	if got[0].body["expires"] != 60.0 || got[2].body["expires"] != 59.0 {
		t.Errorf("time left must be current: %v then %v", got[0].body["expires"], got[2].body["expires"])
	}
	if got[0].token != "tok" {
		t.Errorf("token = %q", got[0].token)
	}
	if pop["expires"] != 60.0 {
		t.Error("the signal shared with Discord was modified")
	}
}

func TestSendPicoGivesUp(t *testing.T) {
	fastPico(t, 50*time.Millisecond, time.Hour)
	url, hits := picoStub(t, 401)
	err := sendPico(&Config{PicoURL: url}, "", map[string]any{"type": "pop"}, 0)
	if !errors.Is(err, errPicoRejected) || !strings.Contains(err.Error(), "pico_token") {
		t.Errorf("a wrong token should be explained, got %v", err)
	}
	if n := len(hits()); n != 1 {
		t.Errorf("a wrong token must not be retried, got %d attempts", n)
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	dead := srv.URL
	srv.Close()
	start := time.Now()
	err = sendPico(&Config{PicoURL: dead}, "", map[string]any{"type": "pop", "expires": 1.0}, 0)
	if err == nil || time.Since(start) > 1500*time.Millisecond {
		t.Errorf("want an error once the pop has run out, got %v after %v", err, time.Since(start))
	}
}

// A Discord outage must not delay the next pop's way to the screen.
func TestSecondPopReachesPicoDuringDiscordOutage(t *testing.T) {
	url, hits := picoStub(t)
	release := make(chan struct{})
	discord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(204)
	}))
	defer discord.Close()
	dir := t.TempDir()
	cfg := &Config{WebhookURL: discord.URL, PicoURL: url, configDir: t.TempDir()}
	seen := map[string]bool{}
	var wg sync.WaitGroup
	writeSignal(t, dir, "a.tga", 0)
	startScan(cfg, dir, seen, false, 0, &wg)
	writeSignal(t, dir, "b.tga", 0)
	startScan(cfg, dir, seen, false, 0, &wg)
	deadline := time.Now().Add(3 * time.Second)
	for len(hits()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(hits()); n != 2 {
		t.Errorf("want both pops on the Pico while Discord hangs, got %d", n)
	}
	startScan(cfg, dir, seen, false, 0, &wg) // in flight: not picked up again
	close(release)
	wg.Wait()
	if n := len(hits()); n != 2 {
		t.Errorf("a pop was sent twice, got %d", n)
	}
	if left := listImages(dir); len(left) != 0 {
		t.Errorf("posted signals should be deleted, left %v", left)
	}
}

func TestHeartbeat(t *testing.T) {
	fastPico(t, time.Hour, 20*time.Millisecond)
	url, hits := picoStub(t, 200, 503, 200, 503, 503, 503)
	cfg := &Config{PicoURL: url, PicoToken: "tok", configDir: t.TempDir()}
	status := func() string {
		raw, _ := os.ReadFile(filepath.Join(cfg.configDir, "status.json"))
		var s map[string]any
		_ = json.Unmarshal(raw, &s)
		return strField(s, "pico_status")
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { watchPico(cfg, stop); close(done) }()
	saw := map[string]bool{}
	for end := time.Now().Add(2 * time.Second); len(hits()) < 9 && time.Now().Before(end); {
		saw[status()] = true
		time.Sleep(2 * time.Millisecond)
	}
	close(stop)
	<-done
	if h := hits()[0]; h.path != "/ping" || h.token != "tok" {
		t.Errorf("heartbeat went to %s with token %q", h.path, h.token)
	}
	if !saw["not answering"] || status() != "connected" {
		t.Errorf("saw %v, ended %q", saw, status())
	}
	if v, err := pingPico(cfg); err != nil || v != "9.9" {
		t.Errorf("version = %q, %v", v, err)
	}
}

func TestPicoPingURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://10.0.0.5:8080/pop": "http://10.0.0.5:8080/ping",
		"http://10.0.0.5:8080":     "http://10.0.0.5:8080/ping",
		" http://10.0.0.5:8080/ ":  "http://10.0.0.5:8080/ping",
	} {
		if got, err := picoPingURL(&Config{PicoURL: in}); err != nil || got != want {
			t.Errorf("%q -> %q, %v", in, got, err)
		}
	}
}
