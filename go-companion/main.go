// Forever BG Notifier companion (Go, stdlib only).
//
// Watches the WoW Forever Screenshots folder for signal screenshots
// taken by the ForeverBGNotifier addon (a black/white strip encoded
// in the top rows), decodes them, posts a Discord webhook message
// @mentioning you, and deletes the signal file. Your own screenshots
// are never touched: only files with a valid grid are decoded/deleted
// (valid signals too old to act on are cleaned up at startup without
// posting).
//
// Usage:
//
//	forever-bg-notifier-companion              watch forever (first-run setup if unconfigured)
//	forever-bg-notifier-companion --tray       same, hidden in the tray (Windows)
//	forever-bg-notifier-companion --status     print config/status summary and exit
//	forever-bg-notifier-companion --test-discord
//	forever-bg-notifier-companion --self-test
//	forever-bg-notifier-companion --once
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const companionVersion = "1.2.0-test"

type Config struct {
	WebhookURL      string  `json:"webhook_url"`
	MentionUserID   string  `json:"mention_user_id"`
	ScreenshotsDir  string  `json:"screenshots_dir,omitempty"`
	PollSeconds     float64 `json:"poll_seconds"`
	DeleteAfterPost *bool   `json:"delete_after_post"`
	DryRun          *bool   `json:"dry_run"`
	PicoURL         string  `json:"pico_url,omitempty"`
	PicoToken       string  `json:"pico_token,omitempty"`
	TabletURL       string  `json:"tablet_url,omitempty"`
	TabletToken     string  `json:"tablet_token,omitempty"`
	NtfyURL         string  `json:"ntfy_url,omitempty"`
	NtfyTopic       string  `json:"ntfy_topic,omitempty"`
	NtfyToken       string  `json:"ntfy_token,omitempty"`

	configPath string
	configDir  string
	shotsDir   string

	mu         sync.Mutex        // guards the fields below, status.json and "seen"
	linkStatus map[string]string // by name: pico, tablet, ntfy
	lastEvent  string
	lastDetail string

	// For the window; also guarded by mu.
	discord    string // "", "posted" or "failed"
	lastPop    string
	lastSignal time.Time
	alerted    map[string]bool // signal files the user was told about

	pending atomic.Int32             // deliveries under way
	scan    sync.Mutex               // held while scanning; an update holds it to pause
	alert   func(title, text string) // shows a Windows notification, or nil
}

func boolVal(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// warnf / errorf log to stderr with a [HH:MM:SS] timestamp prefix.
func warnf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[%s] [warn] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

func errorf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[%s] [error] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

func defaultConfigPath(flagVal string) string {
	if flagVal != "" {
		return flagVal
	}
	if env := os.Getenv("FBN_CONFIG"); env != "" {
		return env
	}
	exe, err := os.Executable()
	if err != nil {
		return "config.json"
	}
	return filepath.Join(filepath.Dir(exe), "config.json")
}

func loadConfig(path string) (*Config, error) {
	cfg := &Config{PollSeconds: 1.0, DeleteAfterPost: boolPtr(true)}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if v := os.Getenv("DISCORD_WEBHOOK_URL"); v != "" {
		cfg.WebhookURL = v
	}
	if v := os.Getenv("DISCORD_USER_ID"); v != "" {
		cfg.MentionUserID = v
	}
	if v := os.Getenv("SCREENSHOTS_DIR"); v != "" {
		cfg.ScreenshotsDir = v
	}
	if cfg.PollSeconds <= 0 {
		cfg.PollSeconds = 1.0
	}
	cfg.configPath = path
	cfg.configDir = filepath.Dir(path)
	return cfg, nil
}

func boolPtr(b bool) *bool { return &b }

func saveConfig(cfg *Config) error {
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(cfg.configPath, append(raw, '\n'), 0600)
}

// ---------------------------------------------------------------- Discord config

var webhookRe = regexp.MustCompile(`^https://(?:(?:canary|ptb)\.)?(?:discord|discordapp)\.com/api/webhooks/(\d+)/([\w-]+)$`)

func validateWebhook(url string) (bool, string, string, string) {
	url = strings.TrimSpace(url)
	if url == "" {
		return false, "not configured", "", ""
	}
	if strings.ContainsAny(url, " \t\r\n") {
		return false, "contains whitespace", "", ""
	}
	m := webhookRe.FindStringSubmatch(url)
	if m == nil {
		return false, "expected https://discord.com/api/webhooks/<id>/<token>", "", ""
	}
	if len(m[2]) < 20 {
		return false, "token looks too short", m[1], m[2]
	}
	return true, "format OK", m[1], m[2]
}

func obfuscateWebhook(url string) string {
	_, _, id, token := validateWebhook(url)
	if id != "" && token != "" {
		return fmt.Sprintf("discord.com/api/webhooks/%s/••••%s", id, token[len(token)-4:])
	}
	if strings.TrimSpace(url) == "" {
		return "(not configured)"
	}
	return "(malformed webhook URL)"
}

// discordConfig is the sole source of Discord settings: config.json.
// The addon never sees the webhook (see Core.lua), so a payload can
// never override these values.
func discordConfig(cfg *Config) (string, string) {
	return cfg.WebhookURL, strings.TrimSpace(cfg.MentionUserID)
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func statusPath(cfg *Config) string {
	return filepath.Join(cfg.configDir, "status.json")
}

func writeStatus(cfg *Config, event, detail string) {
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	cfg.lastEvent, cfg.lastDetail = event, detail
	saveStatus(cfg)
}

// saveStatus writes status.json; the caller holds cfg.mu.
func saveStatus(cfg *Config) {
	url, uid := discordConfig(cfg)
	ok, reason, _, _ := validateWebhook(url)
	data := map[string]any{
		"updated_at":           time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		"event":                cfg.lastEvent,
		"detail":               cfg.lastDetail,
		"watching":             cfg.shotsDir,
		"webhook":              obfuscateWebhook(url),
		"webhook_valid_format": ok,
		"webhook_reason":       reason,
		"mention_user_id_set":  isDigits(uid),
		"companion_version":    companionVersion,
		"dry_run":              boolVal(cfg.DryRun, false),
		"pico_configured":      picoDisplay(cfg).enabled(),
		"pico_status":          cfg.linkStatus["pico"],
		"tablet_configured":    tabletDisplay(cfg).enabled(),
		"tablet_status":        cfg.linkStatus["tablet"],
		"ntfy_configured":      ntfyEnabled(cfg),
		"ntfy_status":          cfg.linkStatus["ntfy"],
	}
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(statusPath(cfg), append(raw, '\n'), 0600)
}

// ---------------------------------------------------------------- Discord posting

func fmtDuration(v any) (string, bool) {
	var s int64
	switch t := v.(type) {
	case float64:
		s = int64(t)
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			return "", false
		}
		s = n
	default:
		return "", false
	}
	if s < 0 {
		return "", false
	}
	m, sec := s/60, s%60
	if m > 0 {
		return fmt.Sprintf("%d:%02d", m, sec), true
	}
	return fmt.Sprintf("%ds", sec), true
}

func strField(payload map[string]any, key string) string {
	if s, ok := payload[key].(string); ok {
		return s
	}
	return ""
}

func buildDiscordBody(payload map[string]any, mentionUID string, cfg *Config) map[string]any {
	ptype := strField(payload, "type")
	if ptype == "" {
		ptype = "pop"
	}
	char := strField(payload, "char")
	if char == "" {
		char = "Your character"
	}
	var title, desc string
	var fields []map[string]any
	if ptype == "test" {
		title = "ForeverBGNotifier test"
		desc = fmt.Sprintf("Signal received from %s. Your queue-pop pings are wired up.", char)
		if cfg != nil {
			url, uid := discordConfig(cfg)
			ok, reason, _, _ := validateWebhook(url)
			verdict := "format OK"
			if !ok {
				verdict = "WARNING: " + reason
			}
			fields = append(fields, map[string]any{
				"name": "Webhook", "value": obfuscateWebhook(url) + " — " + verdict, "inline": false,
			})
			mentionVal := uid
			if !isDigits(uid) {
				mentionVal = "WARNING: not set — phone push may not happen"
			}
			fields = append(fields, map[string]any{
				"name": "Mention user", "value": mentionVal, "inline": true,
			})
			if cfg.shotsDir != "" {
				fields = append(fields, map[string]any{
					"name": "Companion watching", "value": truncate(cfg.shotsDir, 200), "inline": false,
				})
			}
		}
	} else {
		mapName := strField(payload, "map")
		if mapName == "" {
			mapName = "Battleground"
		}
		title = "Battleground queue popped!"
		desc = fmt.Sprintf("%s — %s is ready to enter.", char, mapName)
		fields = append(fields, map[string]any{
			"name": "Map", "value": truncate(mapName, 200), "inline": true,
		})
		if w, ok := fmtDuration(payload["waited"]); ok {
			fields = append(fields, map[string]any{"name": "Waited", "value": w, "inline": true})
		}
		if e, ok := fmtDuration(payload["expires"]); ok {
			fields = append(fields, map[string]any{"name": "Accept within", "value": e, "inline": true})
		}
	}
	embed := map[string]any{
		"title":       title,
		"description": truncate(desc, 400),
		"color":       0xE8A33D,
		"footer":      map[string]any{"text": "Forever BG Notifier"},
		"timestamp":   time.Now().UTC().Format("2006-01-02T15:04:05Z"),
	}
	if len(fields) > 0 {
		embed["fields"] = fields
	}
	body := map[string]any{"embeds": []any{embed}}
	if isDigits(strings.TrimSpace(mentionUID)) {
		body["content"] = "<@" + strings.TrimSpace(mentionUID) + ">"
		body["allowed_mentions"] = map[string]any{"users": []string{strings.TrimSpace(mentionUID)}}
	} else {
		body["allowed_mentions"] = map[string]any{"parse": []string{}}
	}
	return body
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// discordBaseDelay is the first retry delay in seconds (doubled each
// attempt); a variable so tests don't have to wait.
var discordBaseDelay = 1.0

// withoutURL drops the request URL that net/http and net/url put in
// their errors: for Discord that URL is the webhook secret.
func withoutURL(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}

// sendDiscord posts body, retrying briefly. When it fails, retryable
// says whether trying again later could help (network error, 429, 5xx)
// or Discord rejected the request outright.
func sendDiscord(webhookURL string, body map[string]any) (posted, retryable bool) {
	data, _ := json.Marshal(body)
	client := &http.Client{Timeout: 10 * time.Second}
	delay := discordBaseDelay
	var lastErr string
	for attempt := 0; attempt < 4; attempt++ {
		req, err := http.NewRequest(http.MethodPost, webhookURL, bytes.NewReader(data))
		if err != nil {
			lastErr = withoutURL(err)
			break
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "ForeverBGNotifier-companion/"+companionVersion)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = withoutURL(err)
			retryable = true
		} else {
			detailBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return true, false
			}
			retryable = resp.StatusCode == 429 || resp.StatusCode >= 500
			lastErr = fmt.Sprintf("HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(detailBytes)))
			if resp.StatusCode == 429 {
				if ra := resp.Header.Get("Retry-After"); ra != "" {
					if secs, perr := strconv.ParseFloat(ra, 64); perr == nil {
						delay = minFloat(secs, 30)
					}
				}
			} else if resp.StatusCode < 500 {
				break
			}
		}
		if attempt < 3 {
			time.Sleep(time.Duration(delay * float64(time.Second)))
			delay = minFloat(delay*2, 30)
		}
	}
	errorf("Discord webhook failed: %s", lastErr)
	return false, retryable
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

// ---------------------------------------------------------------- screenshots dir

func findScreenshotsDir(cfg *Config) string {
	var candidates []string
	if cfg.ScreenshotsDir != "" {
		candidates = append(candidates, expandPath(cfg.ScreenshotsDir))
	}
	if v := os.Getenv("SCREENSHOTS_DIR"); v != "" {
		candidates = append(candidates, expandPath(v))
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, "Documents", "World of Warcraft", "_forever_", "Screenshots"))
	}
	candidates = append(candidates,
		"/mnt/c/Program Files (x86)/World of Warcraft/_forever_/Screenshots",
		"/mnt/c/Program Files/World of Warcraft/_forever_/Screenshots",
		filepath.Join(cfg.configDir, "..", "Screenshots"))
	if pf := os.Getenv("ProgramFiles(x86)"); pf != "" {
		candidates = append(candidates, filepath.Join(pf, "World of Warcraft", "_forever_", "Screenshots"))
	}
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		candidates = append(candidates, filepath.Join(pf, "World of Warcraft", "_forever_", "Screenshots"))
	}
	if up := os.Getenv("USERPROFILE"); up != "" {
		candidates = append(candidates,
			filepath.Join(up, "Documents", "World of Warcraft", "_forever_", "Screenshots"))
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if st, err := os.Stat(c); err == nil && st.IsDir() {
			return c
		}
	}
	return ""
}

func expandPath(p string) string {
	p = os.ExpandEnv(p)
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// ---------------------------------------------------------------- watcher

var imageSuffixes = map[string]bool{".tga": true, ".jpg": true, ".jpeg": true, ".png": true}

func fileKey(path string) (string, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("%s|%d|%d", filepath.Base(path), st.Size(), st.ModTime().UnixNano()), true
}

func waitStable(path string) (string, bool) {
	deadline := time.Now().Add(6 * time.Second)
	last, ok := fileKey(path)
	if !ok {
		return "", false
	}
	stableSince := time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		cur, ok := fileKey(path)
		if !ok {
			return "", false
		}
		if cur != last {
			last = cur
			stableSince = time.Now()
		} else if time.Since(stableSince) >= 600*time.Millisecond {
			return last, true
		}
	}
	return last, true
}

func listImages(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var paths []string
	mtimes := map[string]time.Time{}
	for _, e := range entries {
		if e.IsDir() || !imageSuffixes[strings.ToLower(filepath.Ext(e.Name()))] {
			continue
		}
		p := filepath.Join(dir, e.Name())
		st, err := os.Stat(p)
		if err != nil {
			continue // deleted since ReadDir
		}
		paths = append(paths, p)
		mtimes[p] = st.ModTime()
	}
	sort.Slice(paths, func(i, j int) bool {
		return mtimes[paths[i]].Before(mtimes[paths[j]])
	})
	return paths
}

// signalFresh is how long a signal stays worth posting. The accept
// window is about 90s, so older ones are pops the player already missed.
const signalFresh = 2 * time.Minute

func fileAge(path string) (time.Duration, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return time.Since(st.ModTime()), true
}

func isFresh(path string) bool {
	age, ok := fileAge(path)
	return ok && age <= signalFresh
}

// adjustExpires takes the time since the screenshot off the accept
// window, so a late ping doesn't overstate how long is left. The game
// can report 0 for "unknown"; that is dropped, so 0 means expired.
func adjustExpires(payload map[string]any, path string) {
	expires, ok := payload["expires"].(float64)
	age, ageOK := fileAge(path)
	if ok && expires <= 0 {
		delete(payload, "expires")
		return
	}
	if !ok || !ageOK || age <= 0 {
		return
	}
	payload["expires"] = max(0, expires-float64(int(age.Seconds())))
}

// scanOnce handles every new signal in shotsDir and waits until all of
// them are delivered or given up on.
func scanOnce(cfg *Config, shotsDir string, seen map[string]bool, dryRun bool) {
	var wg sync.WaitGroup
	startScan(cfg, shotsDir, seen, dryRun, onceWindow, &wg)
	wg.Wait()
}

// startScan decodes new signals and delivers each in the background, so
// a slow receiver never holds up the next pop or another receiver. seen
// is guarded by cfg.mu. limit caps the display and ntfy retries (0 =
// until the pop ends).
func startScan(cfg *Config, shotsDir string, seen map[string]bool, dryRun bool, limit time.Duration, wg *sync.WaitGroup) {
	cfg.scan.Lock()
	defer cfg.scan.Unlock()
	if cfg.shotsDir != shotsDir {
		cfg.mu.Lock()
		cfg.shotsDir = shotsDir
		cfg.mu.Unlock()
	}
	// claim marks key as handled; false when it already was.
	claim := func(key string) bool {
		cfg.mu.Lock()
		defer cfg.mu.Unlock()
		if seen[key] {
			return false
		}
		seen[key] = true
		return true
	}
	for _, p := range listImages(shotsDir) {
		key, ok := fileKey(p)
		if !ok || !claim(key) {
			continue
		}
		finalKey, ok := waitStable(p)
		if !ok {
			continue
		}
		claim(finalKey)
		img, err := loadGray(p)
		var payloadBytes []byte
		var diag Diag
		if err != nil {
			warnf("%s: could not decode (%v)", filepath.Base(p), err)
		} else if img != nil {
			payloadBytes, diag = decodeSignalDiag(img)
		}
		if len(payloadBytes) == 0 {
			if diag.Sync >= 14 {
				warnf("%s: looks like a ForeverBGNotifier signal (sync %d/16 at block=%vpx offset=(%d,%d)) but failed CRC/decode -- file kept.",
					filepath.Base(p), diag.Sync, diag.Block, diag.OffsetX, diag.OffsetY)
				writeStatus(cfg, "decode_failed", filepath.Base(p))
			}
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(payloadBytes, &payload); err != nil {
			warnf("%s: signal payload is not JSON, ignoring", filepath.Base(p))
			continue
		}
		adjustExpires(payload, p)
		fmt.Printf("[%s] signal in %s: %s %s (%s)\n", time.Now().Format("15:04:05"), filepath.Base(p),
			strField(payload, "type"), strField(payload, "map"), strField(payload, "char"))
		noteSignal(cfg, payload)
		if dryRun {
			_, effUID := discordConfig(cfg)
			raw, _ := json.Marshal(buildDiscordBody(payload, effUID, cfg))
			fmt.Printf("[dry-run] would post: %s\n", truncate(string(raw), 400))
			for _, d := range displays(cfg) {
				raw, _ := json.Marshal(displayPayload(payload))
				fmt.Printf("[dry-run] would post to %s: %s\n", d.name, truncate(string(raw), 400))
			}
			if ntfyEnabled(cfg) {
				fmt.Printf("[dry-run] would push to ntfy: %v\n", ntfyMessage(cfg, payload)["title"])
			}
			continue // nothing was posted, so the file stays
		}
		// Once per signal, even if Discord is retried on a later scan.
		push := func(name string, send func() error) {
			if !claim(name + "|" + finalKey) {
				return
			}
			wg.Add(1)
			cfg.pending.Add(1)
			go func() {
				defer wg.Done()
				defer cfg.pending.Add(-1)
				if err := send(); err != nil {
					errorf("%s: %s not delivered: %v", name, strField(payload, "map"), err)
					setLinkStatus(cfg, name, "failed")
					return
				}
				fmt.Printf("[%s] %s: posted %s\n", time.Now().Format("15:04:05"), name, strField(payload, "map"))
				setLinkStatus(cfg, name, "posted")
			}()
		}
		for _, d := range displays(cfg) {
			push(d.name, func() error { return d.send(finalKey, payload, limit) })
		}
		if ntfyEnabled(cfg) {
			push("ntfy", func() error { return sendNtfy(cfg, payload, limit) })
		}
		wg.Add(1)
		cfg.pending.Add(1)
		go func() {
			defer wg.Done()
			defer cfg.pending.Add(-1)
			if postSignal(cfg, p, payload) {
				cfg.mu.Lock()
				delete(seen, key)
				delete(seen, finalKey)
				cfg.mu.Unlock()
			}
		}()
	}
}

// postSignal posts one signal to Discord and deletes its file. It
// returns true when a later scan should try again.
func postSignal(cfg *Config, p string, payload map[string]any) (again bool) {
	effURL, effUID := discordConfig(cfg)
	body := buildDiscordBody(payload, effUID, cfg)
	posted, retryable := false, false
	event, detail := "post_failed", fmt.Sprintf("%s %s", strField(payload, "type"), strField(payload, "map"))
	okFmt, reason, _, _ := validateWebhook(effURL)
	if strings.TrimSpace(effURL) == "" {
		warnf("no webhook configured. Set webhook_url in config.json.")
		event, detail = "webhook_invalid", reason
	} else {
		if !okFmt {
			warnf("webhook URL looks malformed: %s (%s); attempting anyway.",
				reason, obfuscateWebhook(effURL))
		}
		posted, retryable = sendDiscord(effURL, body)
		if posted {
			event = "posted"
		}
	}
	noteDiscord(cfg, posted)
	if !posted {
		alertOnce(cfg, p, payload)
	}
	writeStatus(cfg, event, detail)
	stamp := time.Now().Format("15:04:05")
	if posted && boolVal(cfg.DeleteAfterPost, true) {
		if err := os.Remove(p); err == nil {
			fmt.Printf("[%s] posted to Discord and deleted %s\n", stamp, filepath.Base(p))
		} else {
			warnf("posted but could not delete %s: %v", filepath.Base(p), err)
		}
	} else if posted {
		fmt.Printf("[%s] posted to Discord (keeping %s)\n", stamp, filepath.Base(p))
	} else if retryable && isFresh(p) {
		warnf("post failed; will retry %s", filepath.Base(p))
		return true
	} else {
		warnf("post failed; leaving %s in place (ignored this run)", filepath.Base(p))
	}
	return false
}

// baseline marks the files already in dir as seen, except ones recent
// enough to be a pop that can still be accepted: the first scan
// handles those.
func baseline(dir string) map[string]bool {
	seen := map[string]bool{}
	for _, p := range listImages(dir) {
		if isFresh(p) {
			continue
		}
		if k, ok := fileKey(p); ok {
			seen[k] = true
		}
	}
	return seen
}

// cleanupStaleSignals deletes valid signal screenshots left over from
// previous sessions (companion was not running) without posting them.
// Fresh ones are left for the first scan to post.
func cleanupStaleSignals(cfg *Config, dir string) int {
	if !boolVal(cfg.DeleteAfterPost, true) {
		return 0
	}
	var tgas []string
	for _, p := range listImages(dir) {
		if strings.EqualFold(filepath.Ext(p), ".tga") && !isFresh(p) {
			tgas = append(tgas, p)
		}
	}
	// cap the work: newest 20 (listImages sorts oldest first)
	if len(tgas) > 20 {
		tgas = tgas[len(tgas)-20:]
	}
	n := 0
	for _, p := range tgas {
		img, err := loadGray(p)
		if err != nil || img == nil {
			continue
		}
		if payload := decodeSignal(img); len(payload) > 0 {
			if err := os.Remove(p); err == nil {
				n++
			}
		}
	}
	return n
}

// ---------------------------------------------------------------- status / setup

func printStatus(cfg *Config) int {
	url := cfg.WebhookURL
	uid := strings.TrimSpace(cfg.MentionUserID)
	ok, reason, _, _ := validateWebhook(url)
	shots := findScreenshotsDir(cfg)
	fmt.Printf("webhook_url: %s\n", obfuscateWebhook(url))
	if ok {
		fmt.Println("webhook format: OK")
	} else {
		fmt.Printf("webhook format: WARNING: %s\n", reason)
	}
	if isDigits(uid) {
		fmt.Printf("mention_user_id: %s\n", uid)
	} else if uid != "" {
		fmt.Printf("mention_user_id: WARNING not numeric: %q\n", uid)
	} else {
		fmt.Println("mention_user_id: WARNING not set -- phone push may not happen")
	}
	if shots != "" {
		fmt.Printf("screenshots_dir: %s\n", shots)
	} else {
		fmt.Println("screenshots_dir: NOT FOUND (set screenshots_dir in config.json)")
	}
	setOrNot := map[bool]string{true: "set", false: "not set"}
	for _, d := range []display{picoDisplay(cfg), tabletDisplay(cfg)} {
		if !d.enabled() {
			fmt.Printf("%s_url: not configured (optional display disabled)\n", d.name)
			continue
		}
		fmt.Printf("%s_url: %s (token %s)\n", d.name, d.url, setOrNot[d.token != ""])
		if version, err := d.ping(); err == nil {
			fmt.Printf("%s: answering (version %s)\n", d.name, valueOr(version, "unknown"))
		} else {
			fmt.Printf("%s: WARNING not answering: %v\n", d.name, err)
		}
	}
	if ntfyEnabled(cfg) {
		fmt.Printf("ntfy_url: %s (topic set, token %s)\n", ntfyServer(cfg), setOrNot[strings.TrimSpace(cfg.NtfyToken) != ""])
		if err := ntfyHealth(cfg); err == nil {
			fmt.Println("ntfy: server answering (topic and token not checked; use --test-ntfy)")
		} else {
			fmt.Printf("ntfy: WARNING: %v\n", err)
		}
	} else if strings.TrimSpace(cfg.NtfyURL+cfg.NtfyTopic) != "" {
		fmt.Println("ntfy: WARNING off, it needs both ntfy_url and ntfy_topic")
	} else {
		fmt.Println("ntfy_url: not configured (optional phone push disabled)")
	}
	fmt.Printf("poll_seconds: %v  dry_run: %v  delete_after_post: %v\n",
		cfg.PollSeconds, boolVal(cfg.DryRun, false), boolVal(cfg.DeleteAfterPost, true))
	sp := statusPath(cfg)
	if raw, err := os.ReadFile(sp); err == nil {
		var last map[string]any
		if json.Unmarshal(raw, &last) == nil {
			fmt.Printf("last heartbeat (%s): [%v] %v %v\n", filepath.Base(sp),
				last["updated_at"], last["event"], last["detail"])
		}
	} else {
		fmt.Printf("last heartbeat: none yet (written to %s on startup/post)\n", sp)
	}
	fmt.Println("note: webhook_url/mention_user_id come only from config.json; the addon never stores Discord settings.")
	if ok && shots != "" {
		return 0
	}
	return 2
}

func isTTY() bool {
	st, err := os.Stdin.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// runSetupWizard prompts for webhook/user/screenshots dir, writes the
// config, and sends a test ping. Returns true if it ran.
func runSetupWizard(cfg *Config) bool {
	if !isTTY() {
		return false
	}
	r := bufio.NewReader(os.Stdin)
	read := func() string {
		line, _ := r.ReadString('\n')
		return strings.TrimSpace(line)
	}
	fmt.Println("Forever BG Notifier — first-run setup")
	fmt.Println("Paste your Discord webhook URL (Discord: Server Settings -> Integrations -> Webhooks -> New Webhook -> Copy URL).")
	var url string
	for attempts := 0; attempts < 3; attempts++ {
		fmt.Print("Webhook URL: ")
		url = read()
		if ok, reason, _, _ := validateWebhook(url); ok {
			break
		} else {
			fmt.Printf("Warning: %s. Try again (Ctrl-C to abort).\n", reason)
		}
	}
	if url == "" {
		fmt.Println("No webhook entered; aborting setup.")
		return false
	}
	cfg.WebhookURL = url
	fmt.Print("Your Discord user ID (Enter to skip): ")
	if id := read(); id != "" {
		if !isDigits(id) {
			fmt.Println("Warning: not numeric; saving anyway, mention may not work.")
		}
		cfg.MentionUserID = id
	}
	if found := findScreenshotsDir(cfg); found != "" {
		fmt.Printf("Screenshots folder auto-detected: %s\n", found)
		cfg.ScreenshotsDir = found
	} else {
		fmt.Print("Path to the WoW _forever_\\Screenshots folder: ")
		cfg.ScreenshotsDir = read()
	}
	if err := saveConfig(cfg); err != nil {
		errorf("Could not write %s: %v", cfg.configPath, err)
		return false
	}
	fmt.Printf("Saved %s\nwebhook: %s\n", cfg.configPath, obfuscateWebhook(cfg.WebhookURL))
	cfg.shotsDir = cfg.ScreenshotsDir
	body := buildDiscordBody(map[string]any{"type": "test", "char": "companion"}, cfg.MentionUserID, cfg)
	if ok, _ := sendDiscord(cfg.WebhookURL, body); ok {
		fmt.Println("Test ping sent — check Discord. Setup complete; starting watcher.")
	} else {
		fmt.Println("Test ping FAILED (see above). Setup saved anyway; fix the webhook and restart.")
	}
	return true
}

// ---------------------------------------------------------------- self-test

func selfTest() int {
	payload := map[string]any{
		"v": 1, "type": "pop", "map": "Warsong Gulch",
		"char": "Flano Wren", "waited": 754, "expires": 84,
	}
	raw, _ := json.Marshal(payload)
	// round-trip at 2px blocks via TGA file
	rows, err := encodeRows(raw, 960)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	dir, err := os.MkdirTemp("", "fbn-selftest-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "WoW_test.tga")
	if err := os.WriteFile(path, renderTGA(rows, 2), 0600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	img, err := loadGray(path)
	if err != nil || decodeSignal(img) == nil || !bytes.Equal(decodeSignal(img), raw) {
		fmt.Fprintln(os.Stderr, "round-trip mismatch")
		return 1
	}
	// plain image must not decode
	plain := filepath.Join(dir, "plain.tga")
	if err := os.WriteFile(plain, renderTGA([][]uint8{make([]uint8, 300), make([]uint8, 300)}, 2), 0600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pimg, _ := loadGray(plain)
	if p, diag := decodeSignalDiag(pimg); p != nil || diag.Sync >= 14 {
		fmt.Fprintf(os.Stderr, "false positive on plain image (diag=%+v)\n", diag)
		return 1
	}
	// scaled grid: render at 4px, downscale to 66% (monitor-switch mode)
	big := decodeTGA(renderTGA(mustEncode(raw, 960), 4))
	scaled := scaleGrayBilinear(big, 0.66)
	if got := decodeSignal(scaled); !bytes.Equal(got, raw) {
		fmt.Fprintf(os.Stderr, "scaled-grid decode failed: %q\n", got)
		return 1
	}
	// webhook validation / obfuscation / config sourcing
	goodURL := "https://discord.com/api/webhooks/123456789012345678/AbCDefGhIjKlMnOpQrStUvWx"
	if ok, _, id, _ := validateWebhook(goodURL); !ok || id != "123456789012345678" {
		fmt.Fprintln(os.Stderr, "valid webhook rejected")
		return 1
	}
	if obf := obfuscateWebhook(goodURL); strings.Contains(obf, "AbCDefGhIjKlMnOpQrStUvWx") || !strings.HasSuffix(obf, "••••UvWx") {
		fmt.Fprintf(os.Stderr, "obfuscation wrong: %s\n", obf)
		return 1
	}
	for _, bad := range []string{"http://discord.com/api/webhooks/1/x", "https://discord.com/api/webhooks/abc/x", "", goodURL + " has spaces"} {
		if ok, _, _, _ := validateWebhook(bad); ok {
			fmt.Fprintf(os.Stderr, "malformed webhook accepted: %q\n", bad)
			return 1
		}
	}
	cfg0 := &Config{WebhookURL: goodURL, MentionUserID: "111222333"}
	url, uid := discordConfig(cfg0)
	if url != goodURL || uid != "111222333" {
		fmt.Fprintln(os.Stderr, "config webhook/user not returned by discordConfig")
		return 1
	}
	fmt.Println("self-test OK: encode -> TGA -> decode round-trips (incl. 66% scaled grid); plain image rejected; webhook checks pass")
	return 0
}

func mustEncode(payload []byte, cols int) [][]uint8 {
	rows, err := encodeRows(payload, cols)
	if err != nil {
		panic(err)
	}
	return rows
}

// ---------------------------------------------------------------- main

func run(args []string) int {
	fs := flag.NewFlagSet("forever-bg-notifier-companion", flag.ContinueOnError)
	configFlag := fs.String("config", "", "path to config.json")
	dryRunFlag := fs.Bool("dry-run", false, "decode and log, but do not post to Discord")
	testDiscordFlag := fs.Bool("test-discord", false, "send one test ping to Discord and exit")
	testPicoFlag := fs.Bool("test-pico", false, "send one test ping to the Pico display and exit")
	testTabletFlag := fs.Bool("test-tablet", false, "send one test ping to the tablet display and exit")
	testNtfyFlag := fs.Bool("test-ntfy", false, "send one test push to ntfy and exit")
	statusFlag := fs.Bool("status", false, "print config/status summary and exit")
	selfTestFlag := fs.Bool("self-test", false, "run the encode/decode fixture test and exit")
	onceFlag := fs.Bool("once", false, "one scan pass and exit")
	versionFlag := fs.Bool("version", false, "print the version and exit")
	windowFlag := fs.Bool("window", false, "open the window, also from a terminal (Windows)")
	trayFlag := fs.Bool("tray", false, "start hidden in the tray (Windows)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *versionFlag {
		fmt.Println(companionVersion)
		return 0
	}
	if *selfTestFlag {
		return selfTest()
	}
	cfgPath := defaultConfigPath(*configFlag)
	cfg, err := loadConfig(cfgPath)
	task := *statusFlag || *testDiscordFlag || *testPicoFlag || *testTabletFlag || *testNtfyFlag || *onceFlag
	if !task && wantsWindow(*windowFlag, *trayFlag) {
		if werr := runApp(newApp(cfg, err, cfgPath, *configFlag+os.Getenv("FBN_CONFIG") != "", *dryRunFlag, *trayFlag)); werr != nil {
			errorf("%v", werr)
			return 1
		}
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	dryRun := *dryRunFlag || boolVal(cfg.DryRun, false)

	if *statusFlag {
		return printStatus(cfg)
	}
	if *testDiscordFlag {
		effURL, effUID := discordConfig(cfg)
		if strings.TrimSpace(effURL) == "" {
			fmt.Fprintln(os.Stderr, "No webhook configured. Set webhook_url in config.json.")
			return 2
		}
		if ok, reason, _, _ := validateWebhook(effURL); !ok {
			fmt.Printf("Warning: webhook looks malformed: %s (%s); attempting anyway.\n", reason, obfuscateWebhook(effURL))
		}
		if shots := findScreenshotsDir(cfg); shots != "" {
			cfg.shotsDir = shots
		}
		body := buildDiscordBody(map[string]any{"type": "test", "char": "companion"}, effUID, cfg)
		if ok, _ := sendDiscord(effURL, body); ok {
			fmt.Println("test ping sent")
			return 0
		}
		fmt.Println("test ping FAILED (see above)")
		return 1
	}

	testSignal := map[string]any{"type": "test", "map": "Warsong Gulch", "char": "Companion"}
	testResult := func(name string, err error) int {
		if err == nil {
			fmt.Printf("test ping sent to %s\n", name)
			return 0
		}
		errorf("%s: %v", name, err)
		fmt.Println("test ping FAILED (see above)")
		return 1
	}
	if *testPicoFlag || *testTabletFlag {
		d := picoDisplay(cfg)
		if *testTabletFlag {
			d = tabletDisplay(cfg)
		}
		if !d.enabled() {
			fmt.Fprintf(os.Stderr, "No %[1]s_url configured. Set %[1]s_url (and %[1]s_token) in config.json.\n", d.name)
			return 2
		}
		return testResult(d.name, d.send("", testSignal, onceWindow))
	}
	if *testNtfyFlag {
		if !ntfyEnabled(cfg) {
			fmt.Fprintln(os.Stderr, "ntfy is not configured. Set ntfy_url and ntfy_topic (and ntfy_token) in config.json.")
			return 2
		}
		return testResult("ntfy", sendNtfy(cfg, testSignal, onceWindow))
	}

	// First-run setup wizard (watch mode only, interactive terminal).
	if !dryRun && !*onceFlag {
		if ok, _, _, _ := validateWebhook(cfg.WebhookURL); !ok {
			runSetupWizard(cfg)
		}
	}

	if err := watch(cfg, dryRun, *onceFlag); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	return 0
}

// watch handles signals until the program ends, or once.
func watch(cfg *Config, dryRun, once bool) error {
	shotsDir := findScreenshotsDir(cfg)
	if shotsDir == "" {
		return errors.New("Could not find the WoW Forever Screenshots folder.\n" +
			"Set screenshots_dir in config.json to e.g.\n" +
			`  Windows: C:\Program Files (x86)\World of Warcraft\_forever_\Screenshots` + "\n" +
			"  WSL:     /mnt/c/Program Files (x86)/World of Warcraft/_forever_/Screenshots")
	}
	cfg.mu.Lock()
	cfg.shotsDir = shotsDir
	cfg.mu.Unlock()
	if !dryRun {
		if ok, reason, _, _ := validateWebhook(cfg.WebhookURL); !ok {
			warnf("config webhook_url: %s (%s). Continuing anyway; fix webhook_url in config.json for pings to post.",
				reason, obfuscateWebhook(cfg.WebhookURL))
		}
		if !isDigits(strings.TrimSpace(cfg.MentionUserID)) {
			warnf("mention_user_id not set/invalid -- pings will post without @mention and may not push to your phone.")
		}
	}

	if !dryRun {
		if n := cleanupStaleSignals(cfg, shotsDir); n > 0 {
			fmt.Printf("Cleaned up %d stale signal screenshot(s) from previous sessions.\n", n)
		}
	}

	poll := cfg.PollSeconds
	seen := baseline(shotsDir)
	mode := "posting to Discord"
	if dryRun {
		mode = "DRY RUN"
	}
	fmt.Printf("Watching %s every %gs (%s).\n", shotsDir, poll, mode)
	fmt.Printf("webhook: %s | mention_user_id: %s\n", obfuscateWebhook(cfg.WebhookURL),
		valueOr(cfg.MentionUserID, "(not set)"))
	for _, d := range displays(cfg) {
		fmt.Printf("%s: %s\n", d.name, d.url)
	}
	if ntfyEnabled(cfg) {
		fmt.Printf("ntfy: %s\n", ntfyServer(cfg))
	}
	writeStatus(cfg, "startup", shotsDir)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	go func() {
		<-sigCh
		fmt.Println("\nStopped.")
		os.Exit(0)
	}()

	if once {
		scanOnce(cfg, shotsDir, seen, dryRun)
		return nil
	}
	if !dryRun {
		for _, d := range displays(cfg) {
			go watchDisplay(cfg, d, nil)
		}
	}
	var wg sync.WaitGroup
	for {
		startScan(cfg, shotsDir, seen, dryRun, 0, &wg)
		time.Sleep(time.Duration(poll * float64(time.Second)))
	}
}

func valueOr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func main() {
	os.Exit(run(os.Args[1:]))
}
