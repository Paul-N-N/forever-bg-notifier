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

VERSION = "1.1.0-test2"
PORT = 8080
WIFI_CHECK_S = 10       # seconds between serve-loop health checks
IDLE_CHECK_S = 60       # only probe the link after this long without a request
FAILURES_TO_RECONNECT = 2
QUIET_RESTART_S = 90    # restart the server after this long without a request
EXAMPLE_TOKEN = "change-me-to-a-shared-secret"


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


class Status:
    """Progress messages that never hide a pop or wake a sleeping panel."""

    def __init__(self, display, state):
        self.display = display
        self.state = state
        self.lines = None

    def show(self, *lines):
        self.lines = ["BG Notifier"] + [str(l)[:16] for l in lines]
        self.refresh()

    def refresh(self):
        now = _now()
        screen = self.state.screen(now)
        if self.state.busy(now) or screen["level"] == "off":
            self.display.show(screen)
        else:
            self.display.show(self.lines)

    def pause(self, seconds):
        """Sleep, keeping a countdown moving."""
        for _ in range(seconds * 5):
            self.refresh()
            time.sleep(0.2)


def connect_wifi(net, status, secrets):
    """Try each configured SSID once. Returns True when joined."""
    ssids = secrets.get("ssids")
    if not ssids or not isinstance(ssids, dict):
        status.show("No WiFi set", "see secrets.json")
        status.pause(5)
        return False
    for ssid, password in ssids.items():
        print("WiFi: joining", ssid)
        status.show("WiFi: joining", ssid)
        try:
            ok = net.connect(ssid, password, status.refresh)
        except Exception as e:
            print("WiFi: connect error", e)
            ok = False
        if ok:
            ip = net.ip()
            print("WiFi: connected", ip)
            status.show("WiFi OK", ip)
            status.pause(1)
            return True
    status.show("WiFi failed", "retrying...")
    print("WiFi: all SSIDs failed; retrying")
    status.pause(5)
    return False


def serve(net, display, state, token, led):
    """Request loop. Returns when WiFi drops (caller reconnects)."""
    if not net.start_server(PORT):
        print("HTTP server failed to start on port", PORT)
        time.sleep(2)
        return
    print("HTTP server listening on port", PORT)
    last_sec = -1
    last_check = last_activity = last_start = _now()
    failures = 0
    try:
        while True:
            handle, raw = net.poll_request()
            if raw:
                resp = handle_request(raw, state, token, _now(), VERSION)
                # Draw first: replying can take a while on the ESP.
                display.show(state.screen(_now(), net.ip(), net.isconnected()))
                line = resp.split(b"\r\n", 1)[0].decode()
                if b" /ping " not in raw[:16] or " 200 " not in line:
                    print("request:", line)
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
                # The WiFi chip can restart and rejoin by itself, which
                # drops the server while WiFi still looks fine.
                if now - max(last_activity, last_start) >= QUIET_RESTART_S:
                    last_start = now
                    net.close_server()
                    if not net.start_server(PORT):
                        print("HTTP server did not restart; reconnecting")
                        return
            if now != last_sec:
                last_sec = now
                if led is not None:
                    try:
                        led.toggle()
                    except Exception:
                        pass
                display.show(state.screen(now, net.ip(), net.isconnected()))
    finally:
        net.close_server()


def main():
    print("Forever BG Notifier pico firmware", VERSION)
    display = Display()
    led = _led()
    secrets = load_secrets()
    token = str(secrets.get("token") or "")
    if token == EXAMPLE_TOKEN:
        token = ""
    state = PopState()
    status = Status(display, state)
    status.show("v" + VERSION, "starting...")
    if not token:
        print("No token in secrets.json: all requests will be refused")
        status.show("No token set", "see secrets.json")
        status.pause(5)
    net = None
    while True:
        try:
            if net is None:
                net = make_net()
                print("net backend:", type(net).__name__)
            if connect_wifi(net, status, secrets):
                if led is not None:
                    try:
                        led.on()
                    except Exception:
                        pass
                serve(net, display, state, token, led)
            else:
                # Look for the WiFi chip again: if it was not answering
                # at power-on, make_net() picked the wrong backend.
                net = None
        except Exception as e:
            print("error; starting over:", e)
            net = None
        time.sleep(1)


if __name__ == "__main__":
    main()
