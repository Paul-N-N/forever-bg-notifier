package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Pico display link: plain HTTP on the LAN (the Pico clone's WiFi chip
// can't do TLS). See "Pico display link" in SPEC.md.

const (
	picoTimeout       = 5 * time.Second
	picoDefaultWindow = 90 * time.Second // the Pico assumes the same
	picoMaxWindow     = 10 * time.Minute
	picoTestWindow    = 15 * time.Second
	picoOnceWindow    = 10 * time.Second // --once must not linger
)

// Variables so tests don't have to wait.
var (
	picoRetryDelay = 3 * time.Second
	picoHeartbeat  = 30 * time.Second
)

// errPicoRejected marks an answer that trying again won't change.
var errPicoRejected = errors.New("rejected")

func picoEnabled(cfg *Config) bool { return strings.TrimSpace(cfg.PicoURL) != "" }

// picoPayload is the subset of a signal sent to the Pico display.
func picoPayload(payload map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"type", "map", "char", "waited", "expires", "queueType"} {
		if v, ok := payload[k]; ok {
			out[k] = v
		}
	}
	return out
}

// picoRequest makes one attempt and returns the Pico's reply.
func picoRequest(cfg *Config, target string, body map[string]any) (map[string]any, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errPicoRejected, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ForeverBGNotifier-companion/"+companionVersion)
	if tok := strings.TrimSpace(cfg.PicoToken); tok != "" {
		req.Header.Set("X-FBN-Token", tok)
	}
	resp, err := (&http.Client{Timeout: picoTimeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, fmt.Errorf("%w: HTTP 401, pico_token does not match the token in its secrets.json", errPicoRejected)
	case resp.StatusCode >= 500:
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, fmt.Errorf("%w: HTTP %d %s", errPicoRejected, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var reply map[string]any
	_ = json.Unmarshal(raw, &reply)
	return reply, nil
}

// picoWindow is how long a signal is worth delivering.
func picoWindow(payload map[string]any) time.Duration {
	if strField(payload, "type") == "test" {
		return picoTestWindow
	}
	if secs, ok := payload["expires"].(float64); ok {
		if w := time.Duration(secs) * time.Second; secs <= picoMaxWindow.Seconds() {
			return w
		}
	}
	return picoDefaultWindow
}

// sendPico delivers one signal, trying again until its window closes
// (or limit, when set). At least one attempt is always made.
func sendPico(cfg *Config, id string, payload map[string]any, limit time.Duration) error {
	body := picoPayload(payload)
	if id != "" {
		body["id"] = fmt.Sprintf("%08x", crc32.ChecksumIEEE([]byte(id)))
	}
	start := time.Now()
	window := picoWindow(payload)
	expires, counting := payload["expires"].(float64)
	if limit > 0 && window > limit {
		window = limit
	}
	for attempt := 1; ; attempt++ {
		if counting && expires <= picoMaxWindow.Seconds() {
			body["expires"] = max(0, expires-float64(int(time.Since(start).Seconds())))
		}
		_, err := picoRequest(cfg, strings.TrimSpace(cfg.PicoURL), body)
		if err == nil {
			return nil
		}
		if errors.Is(err, errPicoRejected) || time.Since(start)+picoRetryDelay >= window {
			return err
		}
		if attempt == 1 {
			warnf("pico: %v; trying again until the pop runs out", err)
		}
		time.Sleep(picoRetryDelay)
	}
}

// picoPingURL is pico_url with its last path element replaced by ping.
func picoPingURL(cfg *Config) (string, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.PicoURL))
	if err != nil {
		return "", err
	}
	u.Path = u.Path[:strings.LastIndex(u.Path, "/")+1] + "ping"
	if !strings.HasPrefix(u.Path, "/") {
		u.Path = "/" + u.Path
	}
	return u.String(), nil
}

// pingPico sends one heartbeat and returns the firmware version.
func pingPico(cfg *Config) (string, error) {
	target, err := picoPingURL(cfg)
	if err != nil {
		return "", err
	}
	reply, err := picoRequest(cfg, target, map[string]any{})
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return "", fmt.Errorf("%w (its firmware may be too old for heartbeats)", err)
		}
		return "", err
	}
	return strField(reply, "version"), nil
}

// watchPico sends heartbeats until stop closes, logging only changes.
func watchPico(cfg *Config, stop <-chan struct{}) {
	failures, up := 0, false
	for {
		version, err := pingPico(cfg)
		if err == nil {
			if !up {
				fmt.Printf("[%s] pico: connected (firmware %s)\n",
					time.Now().Format("15:04:05"), valueOr(version, "unknown"))
			}
			failures, up = 0, true
			setPicoStatus(cfg, "connected")
		} else {
			failures++
			// One lost heartbeat is normal on this WiFi chip.
			if failures == 2 {
				warnf("pico: not answering: %v", err)
				setPicoStatus(cfg, "not answering")
				up = false
			}
		}
		select {
		case <-stop:
			return
		case <-time.After(picoHeartbeat):
		}
	}
}

func setPicoStatus(cfg *Config, s string) {
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	if cfg.picoLast != s {
		cfg.picoLast = s
		saveStatus(cfg)
	}
}
