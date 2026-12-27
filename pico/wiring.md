# Pico display wiring

Only the OLED is external in v1 (no buttons/encoder). Everything else
matches the BabyScout conventions for this board.

## Parts

| Part | Pins | Notes |
|---|---|---|
| SSD1306 OLED 0.96" I2C module | 4 (GND, VCC, SCL, SDA) | **I2C version, not SPI** |
| "RP2040 Pico W-2023" (ESP8285 clone) | — | powered via USB-C (5 V) |

## OLED — the only wiring

| OLED pin | Function | GPIO | Pico pin # |
|---|---|---|---|
| GND | ground | GND | any GND pin (e.g. 38) |
| VCC | 3.3 V power | 3V3(OUT) | 36 |
| SCL | I2C clock | **GP15** | 20 |
| SDA | I2C data | **GP14** | 19 |

**Pin choice:** GP14 (SDA) / GP15 (SCL) is mandatory on this build —
I2C1 only accepts fixed (sda, scl) pairs `(2,3) (10,11) (14,15)
(18,19) (22,23)`, and (14,15) is the free pair. Address 0x3C is tried
first, then 0x3D. The module has internal pull-ups + regulator: no
external parts needed. If the screen stays blank but WiFi works, the
app still runs (display wrapper is a no-op without a panel) — check
SDA/SCL aren't swapped.

Two-colour panels (top 16 rows yellow, the rest blue) are what the
layout is made for; single-colour ones work the same.

## Power
- Pico powered from USB (5 V wall charger recommended)
- 3V3(OUT) pin (36) supplies the OLED (~20–30 mA) — well within budget
- Do NOT connect VCC to VBUS (40); leave 3V3_EN (37) unconnected
- Power banks: most auto-off below ~50–150 mA draw. BabyScout's GP16
  keepalive dongle pattern applies unchanged if you ever need battery
  operation (not built into this firmware yet — wall power assumed)

## Reserved / do-not-touch
- **GP0, GP1** — on header pins (marked ESP RX/TX), but they are the
  serial link to the WiFi chip. Leave them empty.
- **GP23–GP25, GP29** — reserved for the clone's WiFi circuitry
  (internal, not header pins). Never wire here.
- **VBUS (40), VSYS (39), 3V3_EN (37), ADC_VREF (35), RUN (30)** —
  system pins, leave alone.
- The onboard LED differs by clone build (CYW43 WL_GPIO0 vs direct
  GPIO) — firmware tries both and never depends on it.

## Quick sanity checks after wiring
1. **Power on.** OLED shows `BG Notifier / starting...`, then
   `WiFi: joining / <SSID>`, then `WiFi OK / <IP>`, then the idle
   screen: `BG Notifier`, `Ready for pops`, `WiFi OK`, IP address.
2. **From the PC:** `curl -i -X POST http://<pico-ip>:8080/pop -H "X-FBN-Token: <token>" -H "Content-Type: application/json" -d '{"type":"pop","map":"Warsong Gulch","char":"Test","waited":65,"expires":90}'`
   → screen flashes `QUEUE POPPED!` with a ticking accept countdown,
   then returns to idle after expiry + 10 s. Wrong token → `401` and
   no screen change.
3. **In game:** `/fbgn test` → `TEST PING` screen.
4. **Unplug the companion PC / drop WiFi** → screen shows reconnecting;
   it rejoins on its own when the AP is back.
