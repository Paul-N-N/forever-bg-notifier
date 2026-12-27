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
- Optional Pico display: the companion also pushes each pop, as plain
  HTTP on the LAN, to a Pico W running a tiny MicroPython HTTP server
  that shows it on an SSD1306 OLED (see "Pico display link" below)
- A signal is worth posting for 2 minutes after its screenshot was taken
  (the accept window is about 90 s). Within that time the companion posts
  signals already waiting at startup, and retries a post that failed on a
  network error, HTTP 429 or 5xx on later scans; other HTTP errors are
  not retried. Time-to-accept is reduced by the signal's age. With
  `delete_after_post` off, a restart inside the 2 minutes can ping twice
- Older leftover signals are deleted at startup without posting (newest
  20 per start), unless `delete_after_post` is off
- `--once` does the same startup handling and a single scan, then exits;
  `--dry-run` decodes and logs but never posts or deletes
- Config via local `config.json` (webhook URL, mention user ID,
  screenshots dir, poll interval, delete-after-post); `--status`,
  `--test-discord`, `--dry-run`, `--once`, `--self-test` diagnostics;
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
The Pico firmware (`pico/`) joins WiFi and listens on TCP 8080. For
every decoded signal the companion POSTs the payload subset
`{type, map, char, waited, expires, queueType}` as JSON to the
configured `pico_url` (e.g. `http://192.168.1.50:8080/pop`) with an
`X-FBN-Token` header when `pico_token` is set. Responses: `200`
(display updated), `401` (bad/missing token), `400` (bad JSON),
`404` (wrong path/method). The Pico shows map, waited time, and a
locally ticking accept countdown from `expires`, then returns to idle
after expiry + 10 s; `test` payloads show a TEST PING screen for 10 s.
`expires` is the time left when the companion sends it: `0` means already
expired, and it is left out when the game reported no usable value (the
Pico then assumes 90 s).

Screen layout (128x64, made for two-colour panels whose top 16 pixel rows
are yellow and the rest blue): one title line inside the top 16 rows,
everything else from row 16 down, so no text crosses the colour split.
- Pop: `QUEUE POPPED!` in a bar that flashes every second, the map name,
  a large countdown (`Expired!` at zero), and a bottom line alternating
  between waited time and character. Names up to 18 characters fit one
  line; longer ones take two and replace the bottom line. Full brightness.
- Idle: `BG Notifier`, `Ready for pops` (`Not ready` while WiFi is
  down), WiFi state and IP. The Pico is not told whether the player is
  queued, so the screen must not suggest it. Dimmed and moved a few
  pixels every minute to limit OLED burn-in.
- A panel missing at boot is looked for again every 5 s and logged on the
  serial console; it never stops the firmware from serving requests.

The link is **plain HTTP on the trusted LAN only** — the ESP8285-clone
WiFi stack cannot do TLS reliably, and doesn't need to: the companion
owns all internet traffic. The push is independent of Discord: it is sent
at the same time, once per signal (Discord retries do not repeat it), and a
Pico failure logs a timestamped warning and never blocks the Discord post
or signal deletion. After replying, the Pico lets the client close the
connection and closes it itself only if that takes longer than 300 ms (the
WiFi chip reuses connection numbers at once). `--test-pico` sends one test
push without Discord.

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
