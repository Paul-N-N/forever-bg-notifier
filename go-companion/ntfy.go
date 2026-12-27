package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Phone push through an ntfy server. See "ntfy push" in SPEC.md.

const ntfyTimeout = 10 * time.Second

func ntfyEnabled(cfg *Config) bool {
	return strings.TrimSpace(cfg.NtfyURL) != "" && strings.TrimSpace(cfg.NtfyTopic) != ""
}

func ntfyServer(cfg *Config) string {
	return strings.TrimRight(strings.TrimSpace(cfg.NtfyURL), "/")
}

// ntfyMessage is the JSON ntfy publishes for one signal.
func ntfyMessage(cfg *Config, payload map[string]any) map[string]any {
	msg := map[string]any{"topic": strings.TrimSpace(cfg.NtfyTopic)}
	char := strField(payload, "char")
	if strField(payload, "type") == "test" {
		msg["title"] = "Forever BG Notifier test"
		msg["message"] = "Signal received from " + valueOr(char, "your character") + "."
		msg["priority"] = 3
		return msg
	}
	msg["title"] = truncate("Queue popped: "+valueOr(strField(payload, "map"), "Battleground"), 200)
	parts := []string{truncate(valueOr(char, "Your character"), 200)}
	if w, ok := fmtDuration(payload["waited"]); ok {
		parts = append(parts, "waited "+w)
	}
	if e, ok := fmtDuration(payload["expires"]); ok {
		parts = append(parts, e+" left to enter")
	}
	msg["message"] = strings.Join(parts, " · ")
	msg["priority"] = 5
	msg["tags"] = []string{"crossed_swords"}
	return msg
}

// ntfyClient reports redirects instead of following them: Go would
// repeat the POST as a GET, and the web page it gets looks like success.
func ntfyClient() *http.Client {
	return &http.Client{
		Timeout: ntfyTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func publishNtfy(cfg *Config, payload map[string]any) error {
	data, err := json.Marshal(ntfyMessage(cfg, payload))
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, ntfyServer(cfg)+"/", bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%w: ntfy_url is not a valid address", errRejected)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ForeverBGNotifier-companion/"+companionVersion)
	if tok := strings.TrimSpace(cfg.NtfyToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := ntfyClient().Do(req)
	if err != nil {
		return errors.New(withoutURL(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	switch code := resp.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return fmt.Errorf("%w: HTTP %d, check ntfy_token and its write access to ntfy_topic", errRejected, code)
	case code >= 300 && code < 400:
		return fmt.Errorf("%w: HTTP %d, the server redirects; set ntfy_url to its final address (often https://)", errRejected, code)
	case code == http.StatusTooManyRequests || code >= 500:
		return fmt.Errorf("HTTP %d", code)
	case code < 200 || code >= 300:
		return fmt.Errorf("%w: HTTP %d %s", errRejected, code, truncate(strings.TrimSpace(string(raw)), 200))
	}
	var reply map[string]any
	if json.Unmarshal(raw, &reply) != nil || strField(reply, "id") == "" {
		return fmt.Errorf("%w: the answer is not from ntfy, check ntfy_url (is there a login page in front of it?)", errRejected)
	}
	return nil
}

func sendNtfy(cfg *Config, payload map[string]any, limit time.Duration) error {
	return deliver("ntfy", payload, limit, func(current map[string]any) error {
		return publishNtfy(cfg, current)
	})
}

// ntfyHealth asks the server whether it is up; it says nothing about
// the topic or token.
func ntfyHealth(cfg *Config) error {
	resp, err := ntfyClient().Get(ntfyServer(cfg) + "/v1/health")
	if err != nil {
		return errors.New(withoutURL(err))
	}
	defer resp.Body.Close()
	var reply struct {
		Healthy bool `json:"healthy"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&reply)
	if resp.StatusCode != http.StatusOK || err != nil || !reply.Healthy {
		return fmt.Errorf("HTTP %d, not a healthy ntfy server", resp.StatusCode)
	}
	return nil
}
