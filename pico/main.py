# Forever BG Notifier -- Pico display firmware.
#
# Joins WiFi, serves a tiny HTTP endpoint on the LAN, and shows queue
# pops on the SSD1306 OLED. The PC companion POSTs each pop as plain
# HTTP (no TLS -- the ESP8285-based clone WiFi stack can't do HTTPS,
# and doesn't need to: the companion owns all internet traffic).
#
# Files to copy to the Pico (see README.md in this folder):
#   main.py, lib/, secrets.json (from secrets.example.json, on-device only)

import socket
import time

try:
    import ujson as json
except ImportError:
    import json

import network

from lib.display import Display
from lib.http_server import handle_request
from lib.state import PopState

PORT = 8080
CONNECT_TIMEOUT_MS = 10000


def _now():
    return time.ticks_ms() / 1000.0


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


def connect_wifi(wlan, display, secrets):
    """Try each configured SSID once. Returns True when joined."""
    ssids = secrets.get("ssids") or {}
    if not ssids:
        display.show(["Forever BG Notifier", "No WiFi configured",
                      "see secrets.json"])
        time.sleep(5)
        return False
    wlan.active(True)
    for ssid, password in ssids.items():
        display.show(["Forever BG Notifier", "WiFi: joining",
                      str(ssid)[:16]])
        print("WiFi: joining", ssid)
        try:
            wlan.connect(ssid, password)
        except Exception as e:
            print("WiFi: connect error", e)
            continue
        deadline = time.ticks_add(time.ticks_ms(), CONNECT_TIMEOUT_MS)
        while not wlan.isconnected():
            if time.ticks_diff(deadline, time.ticks_ms()) <= 0:
                break
            time.sleep_ms(100)
        if wlan.isconnected():
            print("WiFi: connected", wlan.ifconfig()[0])
            display.show(["Forever BG Notifier", "WiFi OK",
                          wlan.ifconfig()[0][:16]])
            time.sleep(1)
            return True
    display.show(["Forever BG Notifier", "WiFi failed", "retrying..."])
    time.sleep(5)
    return False


def _send_all(conn, data):
    while data:
        try:
            n = conn.send(data)
        except Exception:
            return
        if not n:  # some builds return None on success
            return
        data = data[n:]


def _read_request(conn):
    conn.settimeout(2)
    data = b""
    while len(data) < 8192:
        try:
            chunk = conn.recv(1024)
        except Exception:
            break
        if not chunk:
            break
        data += chunk
        head_end = data.find(b"\r\n\r\n")
        if head_end < 0:
            head_end = data.find(b"\n\n")
            if head_end < 0:
                continue
            sep = 2
        else:
            sep = 4
        # Complete once the body matches Content-Length (or the peer
        # already half-closed and recv returns nothing more).
        need = None
        for line in data[:head_end].decode("ascii", "ignore").splitlines():
            if line.lower().startswith("content-length:"):
                try:
                    need = int(line.split(":", 1)[1].strip())
                except ValueError:
                    need = None
        if need is None or len(data) >= head_end + sep + need:
            break
    return data


def serve(wlan, display, state, token, led):
    """Accept loop. Returns when WiFi drops (caller reconnects)."""
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    except Exception:
        pass
    s.bind(("0.0.0.0", PORT))
    s.listen(5)
    print("HTTP server listening on port", PORT)
    s.settimeout(0.2)
    last_sec = -1
    try:
        while True:
            if not wlan.isconnected():
                return
            try:
                conn, _addr = s.accept()
            except OSError:
                conn = None  # accept timeout: fall through to tick
            if conn is not None:
                try:
                    raw = _read_request(conn)
                    if raw:
                        resp = handle_request(raw, state, token, _now())
                        print("request:", resp.split(b"\r\n", 1)[0].decode())
                        _send_all(conn, resp)
                except Exception:
                    pass
                try:
                    conn.close()
                except Exception:
                    pass
            now = _now()
            sec = int(now)
            if sec != last_sec:
                last_sec = sec
                if led is not None:
                    try:
                        led.toggle()
                    except Exception:
                        pass
                ip = wlan.ifconfig()[0] if wlan.isconnected() else ""
                display.show(state.lines(now, ip, True))
    finally:
        try:
            s.close()
        except Exception:
            pass


def main():
    print("Forever BG Notifier pico firmware starting")
    display = Display()
    led = _led()
    secrets = load_secrets()
    token = str(secrets.get("token") or "")
    state = PopState()
    display.show(["Forever BG Notifier", "starting..."])
    wlan = network.WLAN(network.STA_IF)
    while True:
        if connect_wifi(wlan, display, secrets):
            if led is not None:
                try:
                    led.on()
                except Exception:
                    pass
            serve(wlan, display, state, token, led)
        time.sleep(1)


main()
