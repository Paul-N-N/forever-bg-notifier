package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func decodeFixture(t *testing.T, path string) map[string]any {
	t.Helper()
	img, err := loadGray(path)
	if err != nil {
		t.Fatalf("loadGray(%s): %v", path, err)
	}
	raw := decodeSignal(img)
	if len(raw) == 0 {
		t.Fatalf("no payload decoded from %s", path)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("payload not JSON: %v (%s)", err, raw)
	}
	return payload
}

func TestPythonFixtures(t *testing.T) {
	for _, path := range []string{"testdata/pop.tga", "testdata/scaled.tga"} {
		p := decodeFixture(t, path)
		if p["map"] != "Darkspear Islands" || p["char"] != "Flano Wren" || p["type"] != "pop" {
			t.Errorf("%s: unexpected payload %+v", path, p)
		}
	}
}

// Regression: 4K fullscreen renders the grid at 11.25px pitch
// (4 UI units * 2160/768). The exact pitch must be tried at offset
// (0,0) despite alias pitches scoring 16/16 at wrong offsets, and a
// 1px texture-seam column through the strip must not shift the RLE
// fallback's bits.
func TestLargePitchWithSeam(t *testing.T) {
	raw := []byte(`{"map":"Arathi Basin","type":"pop","queueType":"BATTLEGROUND","waited":238,"expires":88,"char":"Flano Wren","v":1}`)
	rows, err := encodeRows(raw, 340)
	if err != nil {
		t.Fatal(err)
	}
	img := decodeTGA(renderTGA(rows, 9))
	if img == nil {
		t.Fatal("decodeTGA(renderTGA) returned nil")
	}
	img = scaleGrayBilinear(img, 1.25) // 9px blocks -> 11.25px pitch
	for y := 0; y < img.Height; y++ {
		img.Data[y*img.Stride+1642] = 0 // 1px seam column
	}
	got := decodeSignal(img)
	if string(got) != string(raw) {
		t.Fatalf("11.25px-pitch decode failed:\n got %q\nwant %q", got, raw)
	}
}

func TestWebhookValidation(t *testing.T) {
	good := "https://discord.com/api/webhooks/123456789012345678/AbCDefGhIjKlMnOpQrStUvWx"
	if ok, _, id, _ := validateWebhook(good); !ok || id != "123456789012345678" {
		t.Fatalf("valid webhook rejected")
	}
	obf := obfuscateWebhook(good)
	if strings.Contains(obf, "AbCDefGhIjKlMnOpQrStUvWx") || !strings.HasSuffix(obf, "••••UvWx") {
		t.Fatalf("obfuscation wrong: %s", obf)
	}
	for _, bad := range []string{
		"http://discord.com/api/webhooks/1/x",
		"https://discord.com/api/webhooks/abc/x",
		"",
		good + " has spaces",
		"https://example.com/api/webhooks/123456789012345678/AbCDefGhIjKlMnOpQrStUvWx",
	} {
		if ok, _, _, _ := validateWebhook(bad); ok {
			t.Errorf("malformed webhook accepted: %q", bad)
		}
	}
}

func TestDiscordConfigFromConfigFile(t *testing.T) {
	good := "https://discord.com/api/webhooks/123456789012345678/AbCDefGhIjKlMnOpQrStUvWx"
	cfg := &Config{WebhookURL: good, MentionUserID: "111222333"}
	url, uid := discordConfig(cfg)
	if url != good || uid != "111222333" {
		t.Fatalf("discordConfig must return config.json values, got %q %q", url, uid)
	}
}

func TestWatcherE2E(t *testing.T) {
	var captured []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		captured = append(captured, body)
		w.WriteHeader(204)
	}))
	defer srv.Close()

	var picoCaptured []map[string]any
	var picoToken string
	picoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		picoCaptured = append(picoCaptured, body)
		picoToken = r.Header.Get("X-FBN-Token")
		w.WriteHeader(200)
	}))
	defer picoSrv.Close()

	dir := t.TempDir()
	cfg := &Config{
		WebhookURL: srv.URL + "/hook", MentionUserID: "111222333",
		PicoURL: picoSrv.URL + "/pop", PicoToken: "s3cr3t-token",
		PollSeconds: 0.5, DeleteAfterPost: boolPtr(true),
		configDir: dir,
	}
	seen := map[string]bool{}
	// user's own screenshot: plain black image, must be untouched
	manual := filepath.Join(dir, "WoW_manual.tga")
	if err := os.WriteFile(manual, renderTGA([][]uint8{make([]uint8, 300), make([]uint8, 300)}, 2), 0600); err != nil {
		t.Fatal(err)
	}
	// signal; mention comes from cfg (config.json), never the payload
	payload := map[string]any{
		"v": 1, "type": "pop", "map": "Darkspear Islands", "char": "Flano Wren",
		"waited": 754, "expires": 88,
	}
	raw, _ := json.Marshal(payload)
	rows, err := encodeRows(raw, 960)
	if err != nil {
		t.Fatal(err)
	}
	signal := filepath.Join(dir, "WoW_signal.tga")
	if err := os.WriteFile(signal, renderTGA(rows, 4), 0600); err != nil {
		t.Fatal(err)
	}
	scanOnce(cfg, dir, seen, false)
	if len(captured) != 1 {
		t.Fatalf("expected 1 POST, got %d", len(captured))
	}
	if captured[0]["content"] != "<@111222333>" {
		t.Fatalf("mention should come from config, got %v", captured[0]["content"])
	}
	if len(picoCaptured) != 1 {
		t.Fatalf("expected 1 pico POST, got %d", len(picoCaptured))
	}
	if picoToken != "s3cr3t-token" {
		t.Fatalf("pico token header wrong: %q", picoToken)
	}
	if picoCaptured[0]["map"] != "Darkspear Islands" || picoCaptured[0]["type"] != "pop" {
		t.Fatalf("pico payload wrong: %+v", picoCaptured[0])
	}
	if _, leaked := picoCaptured[0]["content"]; leaked {
		t.Fatalf("discord embed fields leaked into pico payload: %+v", picoCaptured[0])
	}
	if _, err := os.Stat(signal); !os.IsNotExist(err) {
		t.Fatalf("signal file should be deleted")
	}
	if _, err := os.Stat(manual); err != nil {
		t.Fatalf("manual screenshot must be untouched: %v", err)
	}
	st, err := os.ReadFile(filepath.Join(dir, "status.json"))
	if err != nil {
		t.Fatalf("status.json not written: %v", err)
	}
	if !strings.Contains(string(st), `"posted"`) {
		t.Fatalf("status.json should record posted event: %s", st)
	}
}

func TestSendPicoFailures(t *testing.T) {
	// Unreachable pico: false, fast (connection refused).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := srv.URL + "/pop"
	srv.Close()
	cfg := &Config{PicoURL: deadURL, PicoToken: "x"}
	if sendPico(cfg, map[string]any{"type": "test"}) {
		t.Fatal("sendPico to dead server returned true")
	}
	// No token configured: header absent.
	var gotToken string
	got := false
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-FBN-Token")
		got = true
		w.WriteHeader(204)
	}))
	defer srv2.Close()
	cfg2 := &Config{PicoURL: srv2.URL + "/pop"}
	if !sendPico(cfg2, map[string]any{"type": "test", "map": "Warsong Gulch"}) || !got {
		t.Fatal("sendPico to live server failed")
	}
	if gotToken != "" {
		t.Fatalf("unexpected token header with no token configured: %q", gotToken)
	}
	// Empty pico_url: false without any HTTP attempt.
	if sendPico(&Config{}, map[string]any{"type": "test"}) {
		t.Fatal("sendPico with empty pico_url returned true")
	}
}
