# Spec — forever-bg-notifier

Living spec (PRD+SRS in one): the source of truth agents and humans
build against. Update it in the same change as any behaviour change.

## Vision
A phone ping the moment a battleground queue pops in WoW Forever, so the
player can tab out or leave the room during a long queue instead of
watching the screen.

## Users & success
A Forever player (typically DPS) who alt-tabs during queues. Success =
the Discord ping (with @mention push) arrives within a few seconds of the
pop, in windowed **and** fullscreen play, with the right map and waited
time (and, optionally, on a Pico-driven OLED on the desk) — and the
player's own screenshots are never touched or uploaded.

## Capabilities
- Addon detects queue pops from `UPDATE_BATTLEFIELD_STATUS` ("queued" →
  "confirm" transition) per battlefield slot; captures map name while
  queued and waited time at confirm
- In-game feedback on every pop: chat line + alert sound, regardless of
  companion state
- Signal transport: the addon paints a black/white bit strip in the top
  rows of a screenshot (temporary TGA screenshot format, restored after)
- Companion (Go) watches the Screenshots folder, decodes the
  strip, posts a Discord webhook message @mentioning the configured user
  (map, character, waited, time-to-accept), and deletes the signal file
- Optional Pico display: the companion also pushes each pop and a heartbeat, as plain
  HTTP on the LAN, to a Pico W running a tiny MicroPython HTTP server
  that shows it on an SSD1306 OLED (see "Pico display link" below)
- Optional tablet display: the same pushes to a second address, meant for the
  separate desk-companion agent (see "Tablet display link" below)
- Optional ntfy push: one phone notification per pop through an ntfy server
  (see "ntfy push" below)
- A signal is worth posting for 2 minutes after its screenshot was taken
  (the accept window is about 90 s). Within that time the companion posts
  signals already waiting at startup, and retries a post that failed on a
  network error, HTTP 429 or 5xx on later scans; other HTTP errors are
  not retried. Time-to-accept is reduced by the signal's age. With
  `delete_after_post` off, a restart inside the 2 minutes can ping twice
- Older leftover signals are deleted at startup without posting (newest
  20 per start), unless `delete_after_post` is off
- On Windows the companion has a small window and a tray icon, and keeps
  itself up to date (see "Window and tray" and "Updates" below)
- `--once` does the same startup handling and a single scan, then exits;
  `--dry-run` decodes and logs but never posts or deletes
- Config via local `config.json` (webhook URL, mention user ID,
  screenshots dir, poll interval, delete-after-post, ntfy, displays);
  `--status`, `--version`, `--window`, `--tray`, `--test-discord`, `--test-ntfy`, `--test-pico`, `--test-tablet`, `--dry-run`, `--once`, `--self-test` diagnostics;
  timestamped `[warn]`/`[error]` log lines

## Wire protocol (v1)
Mirrored in `ForeverBGNotifier/Core.lua` (`Encode`) and
`go-companion/codec.go`. Any change updates both plus this spec in the same commit; a format change bumps `VERSION`.

- Grid: rows of bits (`1` = white block, `0` = black) over a black
  backing, drawn at nominal 4-unit blocks from the top-left corner.
  `COLS` (grid width in blocks) is re-derived from the current client
  size on every signal and clamped to 256–1200 — the grid is rebuilt
  whenever window size/scale changes (monitor switch, resize,
  fullscreen toggle).
- Row 0: sync (16 bits, `1010101010110011`) + header (9 bytes) +
  zero padding to `COLS`. Header bytes: `version<<4 | flags`,
  `cols>>8`, `cols`, `dataRows`, `len>>8`, `len`, `payloadCRC16>>8`,
  `payloadCRC16`, then `headerCRC8` over the first 8 header bytes.
- Rows 1..N: payload bits, MSB-first, row-major, zero-padded to
  `dataRows * COLS` bits. Limits: payload ≤ 512 bytes, rows ≤ 32.
- CRC16: XMODEM (init `0xFFFF`, poly `0x1021`). CRC8: init `0x00`,
  poly `0x07`, over the 8 header bytes.
- Payload: UTF-8 JSON — `v` (protocol version), `type` (`"pop"` |
  `"test"`), `map`, `char` (name + surname), `waited` (seconds queued),
  `expires` (seconds to accept), `queueType` (diagnostic).
- Rendered pitch varies with display: pitch ≈ `4 × screenshotHeight /
  768` px at grid scale 1 (e.g. 11.25px at 3840×2160, cols 340).
  Companion decoding crops the top-left 8192×512 grayscale, estimates
  pitch from run lengths, sweeps pitches 0.8–16px (0.05 steps, offsets
  0–6px), ranks candidates by (sync score, offset, pitch closeness) —
  offset-first matters: alias pitches score 16/16 at wrong offsets and
  must not starve the true pitch at (0,0) — then tries fixed-grid
  sampling (header CRC + payload CRC validated). Fallback: run-length
  following, immune to cumulative pitch drift, ignoring sub-0.4-block
  runs (1px texture seams would otherwise shift every following bit).
- A file whose sync matches (≥14/16) but fails CRC/decode is kept
  untouched and logged as a warning — never posted, never deleted.

## Pico display link (LAN push)
The Pico firmware (`pico/`) joins WiFi and listens on TCP 8080. Both
requests are JSON POSTs with an `X-FBN-Token` header (`pico_token`):
- `/pop` (the configured `pico_url`, e.g. `http://192.168.1.50:8080/pop`):
  one decoded signal, `{id, type, map, char, waited, expires, queueType}`.
  `id` is the same for every attempt to deliver one signal.
- `/ping` (same address): the companion's heartbeat, sent at startup and
  every 30 s while watching (not in a dry run). The reply carries the
  firmware `version`.

Responses: `200`, `401` (bad/missing token, or no token set on the Pico),
`400` (bad JSON), `404` (wrong path/method; for `/ping`, old firmware).

**Delivery.** Discord and the Pico are independent: neither delays the
other, a later pop, or the file scan. A pop that did not get through
(network error or 5xx) is tried again every few seconds until its accept
window closes (test signals: 15 s; `--once`: 10 s). Each attempt sends the
time left at that moment. Discord retries do not repeat the push. Two
missed heartbeats in a row log one timestamped warning, and recovery logs
one line. `--test-pico` sends one test push without Discord; `--status`
says whether the Pico answers.

**Time left.** `expires` 0 means already expired. When it is missing,
unusable or over 10 minutes the Pico assumes 90 s.

**Several pops.** Open pops are kept side by side (an `id` seen before
replaces its earlier copy). The one that runs out first is shown, titled
`2 QUEUES POPPED!`. The last one stays up as `Time up!` for 10 s. The Pico is not told whether the
player entered, so the wording must not say the pop was missed. A test
shows TEST PING for 10 s but never covers an open pop.

Screen layout (128x64, made for two-colour panels whose top 16 pixel rows
are yellow and the rest blue): one title line inside the top 16 rows,
everything else from row 16 down, so no text crosses the colour split.
- Pop: `QUEUE POPPED!` in a bar that flashes every second, the map name,
  a large countdown (`Time up!` at zero), and a bottom line alternating
  between waited time and character. Names up to 18 characters fit one
  line; longer ones take two and replace the bottom line. Full brightness.
  Accented letters are drawn without the accent, others as `?`.
- Idle: `BG Notifier`, then `Ready for pops` only when WiFi is up and the
  companion was heard from in the last 75 s, otherwise `PC not connected`
  or `Not ready` (WiFi down); then WiFi state and IP. The Pico is not told
  whether the player is queued, so the screen must not suggest it. Dimmed
  and moved a few pixels every minute to limit OLED burn-in.
- Sleep: the panel turns off after 10 minutes without the companion, and
  back on at its next request.

**Recovery.** The Pico must not need a power cycle:
- No request for 90 s: it restarts its HTTP server (the WiFi chip can
  restart and rejoin by itself, which silently drops the server).
- WiFi lost or not joined: it looks for the WiFi chip again before each
  round. An open pop stays on screen and keeps counting meanwhile.
- The panel's settings are sent again with every redraw, and a missing
  panel is looked for every 5 s and logged on the serial console.

The link is **plain HTTP on the trusted LAN only** — the ESP8285-clone
WiFi stack cannot do TLS reliably, and doesn't need to: the companion
owns all internet traffic. After replying, the Pico lets the client close
the connection and closes it itself only if that takes longer than 300 ms
(the WiFi chip reuses connection numbers at once).

## Tablet display link (LAN push)
`tablet_url` and `tablet_token` name a second display that gets exactly the
same `/pop` and `/ping` requests, headers and delivery rules as the Pico. It
is meant for the desk-companion agent on the same PC or LAN; its `send_token`
goes in `tablet_token`. Any receiver of this link must follow the Pico's
rules above. Each display has its own deliveries, retries, heartbeat and
`status.json` entry, so one that is missing never delays the other.
`--test-tablet` sends one test push.

## ntfy push
Set `ntfy_url` (the server's address, without the topic) and `ntfy_topic`;
`ntfy_token` is an access token for a protected topic. Empty = off. Discord
stays required: the signal file is still deleted after the Discord post.

- One message per pop: title `Queue popped: <map>`, then character, time
  waited and time left, at priority 5 (max). Tests use priority 3.
- Published as JSON to the server's root address, so names with accents need
  no special encoding and the topic is not in an address or a log.
- Independent of Discord and the displays, with the displays' delivery rules:
  network errors, 5xx and 429 are tried again until the accept window closes,
  other answers are final. An attempt whose answer was lost can ring twice.
- An answer counts only if it is ntfy's own (JSON with an `id`). Redirects are
  not followed: an `http://` address sent on to `https://` would turn the
  message into a page request that looks like a success.
- `--test-ntfy` sends one test; `--status` asks the server's `/v1/health`,
  which does not check the topic or token. The token is never printed.

## Window and tray (Windows)
Double-clicking the exe opens a small native window. Started from a terminal
without flags it stays there and logs as before; `--window` and `--tray`
(start hidden) override that. All other flags always run in the terminal.

- **Window:** the watched folder, last pop, and the state of Discord and of
  each configured display and ntfy; the recent log; `Send test` (one test to
  every configured receiver), `Open config` and `Quit`. Config changes need a
  restart. A startup error stays visible here instead of ending the program.
- **Minimise** always hides to the tray; the first time, a notification says so.
- **X** asks once whether to keep running in the tray or quit, and remembers it.
- **Tray icon:** a click opens the window. The menu has `Open`, `Send test`,
  `X hides to tray`, `Start with Windows` (off until ticked; a per-user `Run`
  entry with `--tray`), `Update automatically`, `Check for updates`, `Quit`.
  The icon gets a red dot while a receiver is failing or startup failed.
- **Notification:** one per signal that could not be posted to Discord, at the
  first failure. None for normal pops.
- **One copy:** a second start shows the running one's window and ends. A dry
  run counts separately. Copies in a terminal are not checked.
- First-run setup asks its questions in a console, then the window opens.
- The answers above are kept in `settings.json` beside `config.json`; the
  window never writes `config.json`. The log is `companion.log` there, cut
  back to its newest half at 1 MB.

Windows calls come from Go's standard library: no UI framework, no web view,
no open port. The exe stays a console program so the flags work in a terminal;
its manifest stops the console appearing on Windows 11 24H2 and later. Older
versions show one briefly.

## Updates (Windows, window mode only)
- Checked a minute after the start and then daily, from this project's
  latest public GitHub release. Nothing about the user is sent. On by default.
  Off means no checks except `Check for updates`, which then asks first.
- Only a higher version is installed; never a pre-release or a downgrade.
- `companion-windows-amd64.zip` is downloaded over HTTPS and must match
  `SHA256SUMS`. That proves the download is intact and comes from the
  release, not who built it: the exe is unsigned.
- The new exe must answer `--version` with the release's version. A tag must
  therefore match `companionVersion`; the release workflow checks that.
- It waits until no delivery is running and 2 minutes have passed since the
  last signal, then swaps the exe and starts it, hidden or open as before. A
  pop during the restart is posted by the new one, which handles signals up to
  2 minutes old.
- If the new exe ends, or doesn't report within 30 s that it runs, the old one
  is put back and carries on, that version is skipped, and a notification says
  so. `Check for updates` tries it again. The previous exe stays as `*.old.exe`.
- The addon and the Pico firmware are not updated.

## Stack
WoW addon in Lua (Interface 16001); Go companion (stdlib only, Windows
exe is the shipped binary); Pico firmware in MicroPython (raw `socket` HTTP
server + SSD1306 I2C driver, no TLS). No network in the addon — the screenshot strip is
the only channel out of the game; the companion owns all Discord I/O.

## Constraints & boundaries
- Discord webhook URL and mention user ID live **only** in the
  companion's `config.json`. The addon never stores them (they must not
  sit in SavedVariables under WTF); on upgrade the addon clears any
  legacy stored values it finds.
- No credentials in git: `config.json`, `status.json`, SavedVariables,
  and the Pico's `secrets.json` (WiFi passwords + token) are
  gitignored/untracked; only `config.example.json` /
  `secrets.example.json` (placeholder values) and synthetic test
  webhooks are committed. The Pico `pico_token` is a shared LAN secret
  stored in both `config.json` and the Pico's `secrets.json`.
  `ntfy_token` and `tablet_token` live only in `config.json`.
- Forever queues are battlegrounds; a `confirm` transition is a pop.
  There is no arena/skirmish queue to filter.
- User's own screenshots are never read beyond the strip check, never
  uploaded, never deleted; only valid signal files are deleted (after a
  successful post, or at startup once too old to post), and only when
  `delete_after_post` is on.
- The webhook URL is never logged in full, including in network errors.
- Native screenshots stay on the PC; only decoded text is posted.
- Windows exe is unsigned: first launch shows a SmartScreen prompt —
  documented in README/QUICKSTART; downloads verified via SHA256SUMS.
- Nothing prevents the ~30-minute AFK logout; the companion cannot keep
  the client logged in.
- If the client blocks screenshots in some situation, the player still
  gets chat line + sound but no Discord ping.

## Success criteria
- `go test ./...` (in `go-companion/`) and `--self-test` green (incl. scaled-grid and 11.25px-pitch/seam regressions)
- In-game manual verification (windowed **and** fullscreen): `/fbgn test`
  and a real queue pop post to Discord within a few seconds, correct map,
  signal file deleted, own screenshots untouched
- Fresh clone builds the Windows exe (`go build`) with no extra setup
- Pico host tests green (`test_pico.py`, `test_net.py` in `pico/tests/`); on the
  bench: WiFi join shows the IP, a token-authenticated POST (or
  `--test-pico`) lights the OLED, `/fbgn test` shows TEST PING,
  countdown expires back to idle
