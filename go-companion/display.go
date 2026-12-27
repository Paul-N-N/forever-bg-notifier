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

// Display link: plain HTTP on the LAN (the Pico clone's WiFi chip can't
// do TLS), to the Pico and to the desk-companion tablet agent. See
// "Pico display link" and "Tablet display link" in SPEC.md.

const (
	displayTimeout = 5 * time.Second
	defaultWindow  = 90 * time.Second // the displays assume the same
	maxWindow      = 10 * time.Minute
	testWindow     = 15 * time.Second
	onceWindow     = 10 * time.Second // --once must not linger
)

// Variables so tests don't have to wait.
var (
	retryDelay = 3 * time.Second
	heartbeat  = 30 * time.Second
)

// errRejected marks an answer that trying again won't change.
var errRejected = errors.New("rejected")

// display is one receiver of the display link.
type display struct {
	name      string // config prefix, log prefix and status.json prefix
	url       string
	token     string
	tokenHome string // where the receiver keeps its copy of the token
}

func picoDisplay(cfg *Config) display {
	return display{"pico", strings.TrimSpace(cfg.PicoURL), strings.TrimSpace(cfg.PicoToken),
		"the token in its secrets.json"}
}

func tabletDisplay(cfg *Config) display {
	return display{"tablet", strings.TrimSpace(cfg.TabletURL), strings.TrimSpace(cfg.TabletToken),
		"send_token in desk-companion's config.json"}
}

func (d display) enabled() bool { return d.url != "" }

// displays lists the configured displays.
func displays(cfg *Config) []display {
	var out []display
	for _, d := range []display{picoDisplay(cfg), tabletDisplay(cfg)} {
		if d.enabled() {
			out = append(out, d)
		}
	}
	return out
}

// displayPayload is the subset of a signal sent to a display.
func displayPayload(payload map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"type", "map", "char", "waited", "expires", "queueType"} {
		if v, ok := payload[k]; ok {
			out[k] = v
		}
	}
	return out
}

// request makes one attempt and returns the display's reply.
func (d display) request(target string, body map[string]any) (map[string]any, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errRejected, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ForeverBGNotifier-companion/"+companionVersion)
	if d.token != "" {
		req.Header.Set("X-FBN-Token", d.token)
	}
	resp, err := (&http.Client{Timeout: displayTimeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, fmt.Errorf("%w: HTTP 401, %s_token does not match %s", errRejected, d.name, d.tokenHome)
	case resp.StatusCode >= 500:
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, fmt.Errorf("%w: HTTP %d %s", errRejected, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var reply map[string]any
	_ = json.Unmarshal(raw, &reply)
	return reply, nil
}

// deliveryWindow is how long a signal is worth delivering.
func deliveryWindow(payload map[string]any) time.Duration {
	if strField(payload, "type") == "test" {
		return testWindow
	}
	if secs, ok := payload["expires"].(float64); ok {
		if w := time.Duration(secs) * time.Second; secs <= maxWindow.Seconds() {
			return w
		}
	}
	return defaultWindow
}

// deliver calls attempt until it succeeds, is rejected, or the signal's
// window closes (or limit, when set). At least one attempt is always
// made. Each attempt gets its own copy of payload with the time left at
// that moment.
func deliver(name string, payload map[string]any, limit time.Duration, attempt func(map[string]any) error) error {
	start := time.Now()
	window := deliveryWindow(payload)
	expires, counting := payload["expires"].(float64)
	if limit > 0 && window > limit {
		window = limit
	}
	for n := 1; ; n++ {
		current := make(map[string]any, len(payload))
		for k, v := range payload {
			current[k] = v
		}
		if counting && expires <= maxWindow.Seconds() {
			current["expires"] = max(0, expires-float64(int(time.Since(start).Seconds())))
		}
		err := attempt(current)
		if err == nil {
			return nil
		}
		if errors.Is(err, errRejected) || time.Since(start)+retryDelay >= window {
			return err
		}
		if n == 1 {
			warnf("%s: %v; trying again until the pop runs out", name, err)
		}
		time.Sleep(retryDelay)
	}
}

// send delivers one signal. id identifies it across attempts.
func (d display) send(id string, payload map[string]any, limit time.Duration) error {
	return deliver(d.name, payload, limit, func(current map[string]any) error {
		body := displayPayload(current)
		if id != "" {
			body["id"] = fmt.Sprintf("%08x", crc32.ChecksumIEEE([]byte(id)))
		}
		_, err := d.request(d.url, body)
		return err
	})
}

// pingURL is the display's address with its last path element replaced
// by ping.
func (d display) pingURL() (string, error) {
	u, err := url.Parse(d.url)
	if err != nil {
		return "", err
	}
	u.Path = u.Path[:strings.LastIndex(u.Path, "/")+1] + "ping"
	if !strings.HasPrefix(u.Path, "/") {
		u.Path = "/" + u.Path
	}
	return u.String(), nil
}

// ping sends one heartbeat and returns the display's version.
func (d display) ping() (string, error) {
	target, err := d.pingURL()
	if err != nil {
		return "", err
	}
	reply, err := d.request(target, map[string]any{})
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return "", fmt.Errorf("%w (check %s_url; or its software is too old for heartbeats)", err, d.name)
		}
		return "", err
	}
	return strField(reply, "version"), nil
}

// watchDisplay sends heartbeats until stop closes, logging only changes.
func watchDisplay(cfg *Config, d display, stop <-chan struct{}) {
	failures, up := 0, false
	for {
		version, err := d.ping()
		if err == nil {
			if !up {
				fmt.Printf("[%s] %s: connected (version %s)\n",
					time.Now().Format("15:04:05"), d.name, valueOr(version, "unknown"))
			}
			failures, up = 0, true
			setLinkStatus(cfg, d.name, "connected")
		} else {
			failures++
			// One lost heartbeat is normal on the Pico's WiFi chip.
			if failures == 2 {
				warnf("%s: not answering: %v", d.name, err)
				setLinkStatus(cfg, d.name, "not answering")
				up = false
			}
		}
		select {
		case <-stop:
			return
		case <-time.After(heartbeat):
		}
	}
}

// setLinkStatus records the state of "pico", "tablet" or "ntfy" for
// status.json.
func setLinkStatus(cfg *Config, name, s string) {
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	if cfg.linkStatus[name] == s {
		return
	}
	if cfg.linkStatus == nil {
		cfg.linkStatus = map[string]string{}
	}
	cfg.linkStatus[name] = s
	saveStatus(cfg)
}
