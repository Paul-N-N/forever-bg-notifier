# Forever BG Notifier -- Pico display firmware.
#
# Joins WiFi, serves a tiny HTTP endpoint on the LAN, and shows queue
# pops on the SSD1306 OLED. The PC companion POSTs each pop as plain
# HTTP (no TLS -- the ESP8285-clone WiFi stack can't do HTTPS, and
# doesn't need to: the companion owns all internet traffic).
#
# Networking goes through lib/net_link.py: ESP8285 AT driver on clone
# boards (their network.WLAN is a CYW43 stub that raises EPERM),
# standard WLAN/sockets on a genuine Pico W.
#
# Files to copy to the Pico (see README.md in this folder):
#   main.py, lib/, secrets.json (from secrets.example.json, on-device only)

import time

try:
    import ujson as json
except ImportError:
    import json

from lib.display import Display
from lib.http_server import handle_request
from lib.net_link import make_net
from lib.state import PopState

PORT = 8080
WIFI_CHECK_S = 10       # seconds between serve-loop health checks
IDLE_CHECK_S = 60       # only probe the link after this long without a request
FAILURES_TO_RECONNECT = 2


class Clock:
    """Whole seconds since boot.

    ticks_ms() wraps after ~12 days, so add up differences instead.
    Integers, because the Pico's 32-bit floats lose precision. Must be
    read more often than every ~6 days; the serve loop is.
    """

    def __init__(self):
        self._last = time.ticks_ms()
        self._ms = 0

    def __call__(self):
        t = time.ticks_ms()
        self._ms += time.ticks_diff(t, self._last)
        self._last = t
        return self._ms // 1000


_now = Clock()


def _led():
    try:
        from machine import Pin
        return Pin("LED", Pin.OUT)
    except Exception:
        try:
            from machine import Pin
            return Pin("WL_GPIO0", Pin.OUT)
        except Exception:
            return None  # clone builds differ; the OLED is the indicator


def load_secrets():
    try:
        with open("secrets.json") as f:
            data = json.load(f)
        if isinstance(data, dict):
            return data
    except Exception as e:
        print("secrets.json missing/unreadable:", e)
    return {}


def connect_wifi(net, display, secrets):
    """Try each configured SSID once. Returns True when joined."""
    ssids = secrets.get("ssids") or {}
    if not ssids:
        display.show(["Forever BG Notifier", "No WiFi configured",
                      "see secrets.json"])
        time.sleep(5)
        return False
    for ssid, password in ssids.items():
        print("WiFi: joining", ssid)
        display.show(["Forever BG Notifier", "WiFi: joining",
                      str(ssid)[:16]])
        try:
            ok = net.connect(ssid, password)
        except Exception as e:
            print("WiFi: connect error", e)
            ok = False
        if ok:
            ip = net.ip()
            print("WiFi: connected", ip)
            display.show(["Forever BG Notifier", "WiFi OK", ip[:16]])
            time.sleep(1)
            return True
    display.show(["Forever BG Notifier", "WiFi failed", "retrying..."])
    print("WiFi: all SSIDs failed; retrying")
    time.sleep(5)
    return False


def serve(net, display, state, token, led):
    """Request loop. Returns when WiFi drops (caller reconnects)."""
    if not net.start_server(PORT):
        print("HTTP server failed to start on port", PORT)
        time.sleep(2)
        return
    print("HTTP server listening on port", PORT)
    last_sec = -1
    last_check = _now()
    last_activity = _now()
    failures = 0
    try:
        while True:
            handle, raw = net.poll_request()
            if raw:
                resp = handle_request(raw, state, token, _now())
                # Draw first: replying can take a while on the ESP.
                display.show(state.lines(_now(), net.ip(), net.isconnected()))
                print("request:", resp.split(b"\r\n", 1)[0].decode())
                net.respond(handle, resp)
                last_activity = _now()
                failures = 0
            now = _now()
            if now - last_check >= WIFI_CHECK_S:
                last_check = now
                # isconnected() is cached/cheap; only spend a real AT
                # probe when the link has been quiet for a while, and
                # require repeated failures before reconnecting (a
                # single probe can race an arriving segment).
                if now - last_activity >= IDLE_CHECK_S and not net.check_connection():
                    failures += 1
                    if failures >= FAILURES_TO_RECONNECT:
                        print("WiFi: connection lost; reconnecting")
                        return
                else:
                    failures = 0
            if now != last_sec:
                last_sec = now
                if led is not None:
                    try:
                        led.toggle()
                    except Exception:
                        pass
                display.show(state.lines(now, net.ip(), net.isconnected()))
    finally:
        net.close_server()


def main():
    print("Forever BG Notifier pico firmware starting")
    display = Display()
    led = _led()
    secrets = load_secrets()
    token = str(secrets.get("token") or "")
    state = PopState()
    display.show(["Forever BG Notifier", "starting..."])
    net = make_net()
    print("net backend:", type(net).__name__)
    while True:
        if connect_wifi(net, display, secrets):
            if led is not None:
                try:
                    led.on()
                except Exception:
                    pass
            try:
                serve(net, display, state, token, led)
            except Exception as e:
                print("serve error; restarting the server:", e)
        time.sleep(1)


if __name__ == "__main__":
    main()
