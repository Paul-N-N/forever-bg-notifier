package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type ntfyHit struct {
	method, path, auth string
	body               map[string]any
}

// ntfyStub answers with the given statuses in order, then like ntfy.
func ntfyStub(t *testing.T, statuses ...int) (string, func() []ntfyHit) {
	t.Helper()
	var mu sync.Mutex
	var hits []ntfyHit
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" {
			_, _ = io.WriteString(w, `{"healthy":true}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		n := len(hits)
		hits = append(hits, ntfyHit{r.Method, r.URL.Path, r.Header.Get("Authorization"), body})
		mu.Unlock()
		if n < len(statuses) && statuses[n] != 200 {
			w.WriteHeader(statuses[n])
			return
		}
		_, _ = io.WriteString(w, `{"id":"xE73Iyuabi","time":1673542291,"event":"message"}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []ntfyHit {
		mu.Lock()
		defer mu.Unlock()
		return append([]ntfyHit(nil), hits...)
	}
}

func TestNtfyRetriesAndSaysWhatIsLeft(t *testing.T) {
	fastLinks(t, 550*time.Millisecond, time.Hour)
	url, hits := ntfyStub(t, 503, 429)
	cfg := &Config{NtfyURL: url + "/", NtfyTopic: "pops", NtfyToken: "tk_x"}
	pop := map[string]any{"type": "pop", "map": "Warsong Gulch", "char": "Fläno Wren", "waited": 754.0, "expires": 60.0}
	if err := sendNtfy(cfg, pop, 0); err != nil {
		t.Fatal(err)
	}
	got := hits()
	if len(got) != 3 {
		t.Fatalf("want 3 attempts, got %d", len(got))
	}
	h := got[2]
	if h.method != "POST" || h.path != "/" || h.auth != "Bearer tk_x" || h.body["topic"] != "pops" || h.body["priority"] != 5.0 {
		t.Errorf("request = %+v", h)
	}
	if h.body["title"] != "Queue popped: Warsong Gulch" || h.body["message"] != "Fläno Wren · waited 12:34 · 59s left to enter" {
		t.Errorf("text = %v / %v", h.body["title"], h.body["message"])
	}
}

func TestNtfyFinalAnswers(t *testing.T) {
	fastLinks(t, 10*time.Millisecond, time.Hour)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<html>please log in</html>")
	}))
	defer page.Close()
	redirect := httptest.NewServer(http.RedirectHandler(page.URL, http.StatusMovedPermanently))
	defer redirect.Close()
	denied, hits := ntfyStub(t, 403)
	for url, want := range map[string]string{
		page.URL: "not from ntfy", redirect.URL: "redirects", denied: "ntfy_token", "://bad": "not a valid address",
	} {
		err := sendNtfy(&Config{NtfyURL: url, NtfyTopic: "secret-topic", NtfyToken: "tk_secret"}, map[string]any{"type": "pop"}, 0)
		if !errors.Is(err, errRejected) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", url, err, want)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("secret in %v", err)
		}
	}
	if len(hits()) != 1 {
		t.Errorf("a refused push was retried: %d attempts", len(hits()))
	}
}

// ntfy gets one push per pop, whatever Discord does.
func TestNtfyIsIndependentOfDiscord(t *testing.T) {
	fastRetries(t)
	url, hits := ntfyStub(t)
	discord, _ := discordStub(t, 500, 500, 500, 500, 204)
	dir := t.TempDir()
	writeSignal(t, dir, "a.tga", 0)
	cfg := &Config{WebhookURL: discord, NtfyURL: url, NtfyTopic: "pops", configDir: t.TempDir()}
	seen := map[string]bool{}
	scanOnce(cfg, dir, seen, true)
	if len(hits()) != 0 {
		t.Error("a dry run pushed to ntfy")
	}
	seen = map[string]bool{}
	scanOnce(cfg, dir, seen, false)
	scanOnce(cfg, dir, seen, false)
	if len(hits()) != 1 {
		t.Errorf("want one push, got %d", len(hits()))
	}
	if len(listImages(dir)) != 0 {
		t.Error("the signal should be deleted once Discord has it")
	}
}

func TestNtfyConfigAndHealth(t *testing.T) {
	url, _ := ntfyStub(t)
	if ntfyEnabled(&Config{NtfyURL: url}) || ntfyEnabled(&Config{NtfyTopic: "x"}) {
		t.Error("ntfy needs both an address and a topic")
	}
	if err := ntfyHealth(&Config{NtfyURL: url}); err != nil {
		t.Error(err)
	}
	if err := ntfyHealth(&Config{NtfyURL: url + "/elsewhere"}); err == nil {
		t.Error("a wrong address passed the health check")
	}
	test := ntfyMessage(&Config{NtfyTopic: "x"}, map[string]any{"type": "test"})
	if test["priority"] != 3 {
		t.Errorf("a test should not ring at full priority: %v", test)
	}
}
