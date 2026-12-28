# Forever BG Notifier

Get a Discord ping on your phone the moment a **battleground queue pops** in
World of Warcraft: Forever — so you can tab out (or leave the room) during a
long DPS queue instead of staring at the screen.

It's two small parts, because WoW addons can't reach the network:

```
WoW Forever (addon)                    Your PC (companion)                 Discord
---------------------                  ----------------------              -------
UPDATE_BATTLEFIELD_STATUS ──"confirm"──▶ takes a screenshot with a
  strip encoded in the top rows ──────▶ companion decodes the strip,
                                          posts webhook @mention ──────────▶ your phone buzzes
                                          deletes the signal screenshot
```

The addon detects the pop from the game's own event (no screen-scraping or
OCR). The encoded-strip format is documented in [SPEC.md](SPEC.md).

## Screenshots

The addon's settings panel (Esc → Options → AddOns → Forever BG Notifier):

![Forever BG Notifier settings panel: enable/debug checkboxes, test ping and status buttons](assets/settings-panel.png)

A companion test ping in Discord (personal IDs redacted):

![Discord test ping embed showing webhook status, mention user, and watched Screenshots folder](assets/discord-test-ping.png)

## Install

### 1. The addon

1. Copy the `ForeverBGNotifier` folder into your Forever AddOns folder:
   `World of Warcraft\_forever_\Interface\AddOns\`
2. **Fully restart WoW** (new addons aren't picked up by `/reload`).
3. Make sure it's ticked on the character-select AddOns button. It is on by
   default; `/fbgn status` in chat confirms.

### 2. The companion

The companion runs on the same PC as the game:

- **Windows** — a single static exe, no dependencies. Download
  `companion-windows-amd64.zip` from the releases page, unzip somewhere
  permanent, and double-click `forever-bg-notifier-companion.exe`. On first
  run it walks you through setup: paste your Discord webhook URL and user
  ID, it auto-detects your `_forever_\Screenshots` folder, writes
  `config.json` next to the exe, sends a test ping, then starts watching.
  See [The window and tray icon](#the-window-and-tray-icon) for the rest.

  > **⚠️ Windows SmartScreen warning (expected):** the exe is unsigned
  > (`Publisher: Unknown publisher`), so Defender SmartScreen may block its
  > first launch with a blue *"Windows protected your PC"* screen. That is
  > normal for any newly built unsigned binary — it does not mean the file
  > is malware. Before clicking **Run anyway**, verify your download
  > against `SHA256SUMS` on the release page. If you'd rather not, build
  > from source (`cd go-companion && go build .`, Go 1.22+).

Running the companion from WSL or Linux works too, but there is no
prebuilt binary: build it from source as above. (The Python companion was
dropped after v1.0.0; it's still in that release if you need it. The Go
one reads the same `config.json`.)

### The window and tray icon

On Windows the companion shows a small window with the last pop, the state of
Discord and your displays, and the log. Minimising hides it in the tray; the
first time you click X it asks whether to do the same or quit. Right-click the
tray icon for:

- **Start with Windows:** off until you tick it. It remembers where the exe is,
  so tick it again if you move the folder.
- **Update automatically:** on. The companion looks for a new release here on
  GitHub once a day, checks the download against `SHA256SUMS`, and restarts
  itself when no pop is going on. If the new version doesn't start, the old one
  comes back. The addon and the Pico are not updated this way.
- **Check for updates**, **X hides to tray**, **Send test**, **Quit**.

The red dot on the icon means something needs a look: open the window. The log
is also in `companion.log` next to `config.json`. Changes to `config.json` need
a restart. Started from a terminal, the companion stays there instead; `--window` or `--tray`
overrides that.

### Configuration

Discord settings live **only** in the companion's `config.json` — the addon
never stores your webhook. Prefer manual setup? Copy
`go-companion/config.example.json` to `config.json`, edit it, and pass
`--config config.json` to the companion.

| Field | Value |
|---|---|
| `webhook_url` | Discord webhook for a private channel: Server Settings → Integrations → Webhooks → New Webhook → Copy URL |
| `mention_user_id` | Your Discord user ID (Discord Settings → Advanced → Developer Mode, then right-click your name → Copy User ID). The ping @mentions this ID so your phone actually pushes |
| `screenshots_dir` | Your `_forever_\Screenshots` folder, e.g. `C:\Program Files (x86)\World of Warcraft\_forever_\Screenshots`, or in WSL `/mnt/c/Program Files (x86)/World of Warcraft/_forever_/Screenshots` |
| `poll_seconds` | How often to check the folder (default 1.0) |
| `delete_after_post` | Delete signal screenshots after posting (default true) |
| `pico_url` | Optional: Pico OLED display push URL, e.g. `http://192.168.1.50:8080/pop` (empty = disabled). Plain HTTP on your LAN only |
| `pico_token` | Shared secret sent as `X-FBN-Token` to the Pico (must match its `secrets.json`) |
| `tablet_url`, `tablet_token` | Optional: a second display that takes the same requests as the Pico, such as a tablet running the desk-companion agent, e.g. `http://127.0.0.1:8090/pop` |
| `ntfy_url`, `ntfy_topic` | Optional: phone push through an [ntfy](https://ntfy.sh) server: its address without the topic, e.g. `https://ntfy.example.com`, and the topic name. Both are needed |
| `ntfy_token` | ntfy access token, if the topic is protected |

`config.json` contains your webhook secret — it's gitignored; treat it like
a password. Run the companion with `--status` any time to see the effective
configuration (webhook always **obfuscated** — id + last 4 of the token) and
format warnings; `status.json` next to it is a heartbeat updated on
startup/post/failure.

**Optional: Pico OLED display.** A Raspberry Pi Pico W (tested on
an RP2040 clone with an ESP8285 WiFi chip) wired to a SSD1306 OLED can show each pop on your desk
in addition to the Discord ping — the companion pushes the payload to
the Pico over plain HTTP on your LAN (no TLS needed; the Pico never
talks to the internet). Firmware, wiring, and setup live in
[`pico/`](pico/README.md): give the Pico a DHCP reservation, set
`pico_url`/`pico_token` above, and test with `--test-pico`.

**Optional: ntfy.** Each pop can also ring your phone through ntfy, at the
highest priority and independently of Discord (which is still required). Set
the `ntfy_*` fields and test with `--test-ntfy`. The message holds the map,
your character's name, and the time waited and left.

All upgrades note: older versions could also store the webhook in the addon
(`/fbgn webhook`). That storing is gone — on first load the addon clears any
previously saved values. If you set your webhook only in game, copy the URL
into the companion's `config.json` once.

## Test it

1. `forever-bg-notifier-companion --test-discord` — sends a test
   ping straight to Discord, no game needed.
2. In game: `/fbgn test` — the addon takes a signal screenshot; the
   companion should post a test ping within a few seconds.
3. Queue a battleground, alt-tab away, and wait for the pop. The ping looks
   like: **@you — Flano Wren · Warsong Gulch is ready to enter**, with the
   time waited and time left to accept.

## Settings panel & commands (in game)

There's a native settings page at **Esc → Options → AddOns → Forever BG
Notifier** with Enable/Debug checkboxes, a Send Test Ping button, and a
live status readout. `/fbgn config` opens it. The panel and the commands
below drive the same settings:

| Command | Effect |
|---|---|
| `/fbgn` or `/fbgn status` | Show enabled state, queued signals, last screenshot result, per-slot queue status |
| `/fbgn on` / `/fbgn off` | Enable/disable notifications |
| `/fbgn test` | Send a test signal through the whole chain |
| `/fbgn debug` | Toggle verbose queue-status logging (for troubleshooting) |
| `/fbgn config` | Open the settings panel |

Companion flags: `--window` / `--tray` (open the window, or start hidden in
the tray; Windows), `--version`, `--dry-run` (decode + log; nothing is posted or
deleted), `--once` (post any signal from the last 2 minutes, then exit), `--self-test` (codec round-trip check),
`--test-discord`, `--test-pico`, `--test-tablet`, `--test-ntfy` (one test to that
receiver only), `--status` (config summary with obfuscated webhook +
warnings, and whether the displays and the ntfy server answer; no posting).

## Notes & limitations

- Forever queues are battlegrounds; a queue "confirm" event is a pop.
- Each pop briefly flashes a thin strip at the top of the screen for one
  frame and you'll see the usual "Screen captured" chat line. The companion
  deletes only screenshots carrying a valid signal; your own screenshots
  are never touched. If the companion isn't running, signal `.tga` files
  pile up in `Screenshots\` — safe to delete. On its next start it posts
  one from the last 2 minutes and deletes older ones without posting.
- The addon temporarily switches `screenshotFormat` to TGA for signal shots
  and restores your setting right after (and at login, if you reloaded
  mid-shot).
- Nothing stops the ~30-minute AFK logout — stay within it.
- If screenshots are blocked by the client in a given situation (e.g. some
  boss encounters), you'll get the in-game chat line + alert sound, but no
  Discord ping.
- The screenshots stay on your PC. The companion reads only the encoded
  strip in the top rows, posts text to Discord, and deletes the file; the
  screenshot itself is never uploaded.

## Troubleshooting

- **No ping at all:** Is the companion running? Does `/fbgn test` create a
  new `.tga` in your `Screenshots` folder? Does the companion's
  `--test-discord` reach Discord? Check `/fbgn status` (`lastShot`) and try
  `/fbgn debug`, then queue and watch the slot transitions.
- **Ping arrives but the map is wrong/generic:** the map name is captured
  while `queued` (the name at `confirm` can be a placeholder). `/fbgn debug`
  shows what the client reported.
- **Companion can't find the folder:** set `screenshots_dir` explicitly; in
  WSL remember the `/mnt/c/...` path form.
- **Pico display not updating:** `PC not connected` means the companion
  isn't running or can't reach it; its screen turns off after 10 minutes of
  that. Run the companion with `--status`, then check the IP on its idle screen matches
  `pico_url`, both are on the same LAN/WiFi band, and `pico_token`
  matches its `secrets.json` (401s log as a timestamped `[warn]`). Try
  `--test-pico` and the `curl` example in `pico/wiring.md`.
- **Character name has a surname:** handled — Forever's `UnitName` returns
  the surname second, and the full name is used in the ping.
- **A `[warn] ... looks like a signal ... but failed CRC/decode` line:**
  the companion saw a signal strip but couldn't decode it — usually a
  screenshot taken at a resolution the grid wasn't built for. Warnings are
  timestamped (`[HH:MM:SS]`). Delete the kept file; the next signal at your
  current resolution should decode. If it persists in fullscreen, that's a
  bug — please open an issue with the file's dimensions and the logged
  pitch/offset.

## Layout

```
ForeverBGNotifier/    addon (Interface 16001): queue detection + screenshot signal + Settings panel
go-companion/         Go companion (Windows exe): watches Screenshots, decodes the strip, posts to Discord
pico/                  Pico W MicroPython firmware: SSD1306 OLED queue-pop display (LAN HTTP push)
assets/               screenshots used in this README
SPEC.md               living spec: behaviour, wire protocol, constraints
AGENTS.md             instructions for AI coding agents working in this repo
```

The encoded-strip screenshot transport follows the approach proven by the
[DOINK](https://github.com/ryan-flan/DOINK) addon for WoW Forever (MIT);
the grid layout here is its own version-1 contract, mirrored between
`Core.lua` and `go-companion/codec.go`.
See [SPEC.md](SPEC.md) for the format definition.
