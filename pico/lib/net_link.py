# Network abstraction for the companion -> Pico push link.
#
# Two backends, same interface (connect/isconnected/ip/start_server/
# poll_request/respond/close_server):
#   EspNet -- ESP8285-clone boards: WiFi + TCP server over AT commands
#             (UART0) via lib/esp8285.py. This is the board this
#             project targets: its network.WLAN (CYW43) is absent and
#             connect() raises EPERM.
#   StdNet -- genuine Pico W: standard network.WLAN + socket server.
#
# poll_request() returns (handle, complete_raw_request_bytes) or
# (None, None) on timeout. respond(handle, bytes) sends + closes.
# Hardware imports are lazy so the pure helpers below stay
# host-testable.


def request_complete(raw):
    """True when raw holds a full HTTP request (headers + body)."""
    if isinstance(raw, str):
        raw = raw.encode()
    idx = raw.find(b"\r\n\r\n")
    sep = 4
    if idx < 0:
        idx = raw.find(b"\n\n")
        sep = 2
    if idx < 0:
        return False
    need = None
    for line in raw[:idx].decode("ascii", "ignore").splitlines():
        if line.lower().startswith("content-length:"):
            try:
                need = int(line.split(":", 1)[1].strip())
            except ValueError:
                need = None
    if need is None:
        return True  # no body expected; headers alone are complete
    return len(raw) >= idx + sep + need


class EspNet:
    """ESP8285 AT-command backend (clone boards)."""

    def __init__(self):
        from lib.esp8285 import ESP8285
        self.esp = ESP8285(uart_id=0, baudrate=115200)
        if not self.esp.init():
            raise RuntimeError("ESP8285 not responding")
        self.esp.set_sta_mode()
        self._ip = ''
        self._link_up = False

    def connect(self, ssid, password):
        ok = bool(self.esp.connect(ssid, password))
        self._link_up = ok
        if ok:
            try:
                self._ip = (self.esp.get_ip() or "").strip('"')
            except Exception:
                pass
        return ok

    def isconnected(self):
        # Cached: an AT query here would interleave with +IPD server
        # traffic on the single UART (and a flush could eat a segment).
        return self._link_up

    def check_connection(self):
        """Real AT+CIPSTATUS probe; call sparingly (idle-only path)."""
        try:
            ok = bool(self.esp.isconnected())
        except Exception:
            ok = False
        self._link_up = ok
        if ok:
            try:
                self._ip = (self.esp.get_ip() or "").strip('"')
            except Exception:
                pass
        return ok

    def ip(self):
        # Cached at connect/check time: querying the ESP every call
        # (e.g. once per display redraw) floods the UART and eats
        # incoming +IPD segments.
        return self._ip

    def start_server(self, port):
        return bool(self.esp.start_tcp_server(port))

    def poll_request(self, timeout_ms=200):
        # Accumulate +IPD segments until the HTTP request is whole
        # (the driver returns one TCP segment per receive_data call).
        raw = b""
        link_id = None
        for _ in range(10):  # ~2s budget at 200ms slices
            try:
                link, data = self.esp.receive_data(timeout_ms=timeout_ms)
            except Exception:
                link, data = None, None
            if link is None:
                break
            link_id = link
            if data:
                raw += data.encode() if isinstance(data, str) else data
            if raw and request_complete(raw):
                return link_id, raw
        if raw:
            return link_id, raw
        return None, None

    def respond(self, handle, response):
        try:
            self.esp.send_to_link(handle, response)
        except Exception:
            pass
        try:
            self.esp.close_link(handle)
        except Exception:
            pass

    def close_server(self):
        try:
            self.esp.stop_tcp_server()
        except Exception:
            pass


class StdNet:
    """Standard MicroPython WLAN + socket backend (genuine Pico W)."""

    def __init__(self):
        import network
        self._network = network
        self.wlan = network.WLAN(network.STA_IF)
        self.sock = None

    def connect(self, ssid, password):
        import time
        self.wlan.active(True)
        try:
            self.wlan.connect(ssid, password)
        except Exception:
            return False
        deadline = time.ticks_add(time.ticks_ms(), 10000)
        while not self.wlan.isconnected():
            if time.ticks_diff(deadline, time.ticks_ms()) <= 0:
                return False
            time.sleep_ms(100)
        return True

    def isconnected(self):
        return self.wlan.isconnected()

    def check_connection(self):
        return self.wlan.isconnected()

    def ip(self):
        try:
            return self.wlan.ifconfig()[0]
        except Exception:
            return ""

    def start_server(self, port):
        import socket
        self.sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        try:
            self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        except Exception:
            pass
        self.sock.bind(("0.0.0.0", port))
        self.sock.listen(5)
        self.sock.settimeout(0.2)
        return True

    def poll_request(self, timeout_ms=200):
        try:
            conn, _addr = self.sock.accept()
        except OSError:
            return None, None
        conn.settimeout(2)
        raw = b""
        while len(raw) < 8192:
            try:
                chunk = conn.recv(1024)
            except Exception:
                break
            if not chunk:
                break
            raw += chunk
            if request_complete(raw):
                break
        return conn, raw

    def respond(self, handle, response):
        try:
            data = response
            while data:
                n = handle.send(data)
                if not n:
                    break
                data = data[n:]
        except Exception:
            pass
        try:
            handle.close()
        except Exception:
            pass

    def close_server(self):
        if self.sock is not None:
            try:
                self.sock.close()
            except Exception:
                pass
            self.sock = None


def make_net():
    """Prefer the ESP8285 clone driver; fall back to standard WLAN."""
    try:
        return EspNet()
    except Exception as e:
        print("ESP8285 net unavailable (%s); using standard WLAN" % (e,))
        return StdNet()
