# Pico OLED display (optional companion target)

Shows battleground queue pops on a SSD1306 OLED attached to a
Raspberry Pi Pico W (tested on an "RP2040 Pico W-2023" clone with an
ESP8285 WiFi chip), in addition to the
Discord webhook ping. The PC companion pushes each pop to the Pico
over plain HTTP on your LAN — no TLS (the clone's WiFi stack can't do
HTTPS reliably, and doesn't need to: the companion owns all internet
traffic). See `wiring.md` for hardware.

## How it works

```
Companion (PC) ──POST /pop (JSON + X-FBN-Token)──▶ Pico HTTP server :8080 ──▶ OLED
```

Payload: `{"type","map","char","waited","expires","queueType"}` — the
same fields as the Discord ping. The Pico replies `200` and shows the
map, waited time, character, and a large ticking accept countdown; a `test`
signal shows a TEST PING screen for 10 s. Wrong/missing token → `401`,
nothing displayed.

The companion also checks in every 30 s (`POST /ping`). The idle screen
says `Ready for pops` while it does, and `PC not connected` when it hasn't
for 75 s. After 10 minutes without the companion the screen turns off; it
comes back when the companion does.

## Setup

1. Wire the OLED per `wiring.md` (SDA GP14, SCL GP15).
2. Copy `secrets.example.json` to `secrets.json`, set your WiFi
   SSID/password(s) and a shared `token` (required: without one the
   Pico refuses every request), and copy these files to the
   Pico (e.g. with `mpremote`):

   ```bash
   mpremote cp pico/main.py :main.py
   mpremote cp -r pico/lib :
   mpremote cp pico/secrets.json :secrets.json
   mpremote reset
   ```

   `secrets.json` is gitignored — it never leaves the device.
3. Give the Pico a **DHCP reservation** (or note the IP shown on its
   idle screen).
4. In the companion's `config.json` set:

   ```json
   "pico_url": "http://192.168.1.50:8080/pop",
   "pico_token": "the same token as secrets.json"
   ```

5. Test: `forever-bg-notifier-companion --test-pico`, then `/fbgn test` in game.

## Notes
- LAN only by design: anyone on your WiFi who knows the token can
  trigger the display; the token keeps casual scans out. Don't port-
  forward 8080.
- If the Pico is off/unreachable, the companion logs a timestamped
  `[warn]`, keeps trying to deliver a pop until its accept window closes,
  and the Discord ping still posts normally.
- The firmware version is on the start screen, in the companion's
  `pico: connected` line and in `--status`.
- Firmware is plain MicroPython (`socket` HTTP server — no
  `urequests`, no TLS), matching what the clone build handles well.
- Host-side tests (no hardware): `python3 pico/tests/test_pico.py` and
  `python3 pico/tests/test_net.py` (simulated WiFi chip)
