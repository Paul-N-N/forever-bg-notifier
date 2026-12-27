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


REQUEST_MS = 2000   # time allowed for a started request to finish
CLIENT_CLOSE_MS = 300  # time for the client to hang up after a reply
MAX_REQUEST = 8192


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
    # Bytes only: MicroPython raises UnicodeError when decoding junk.
    for line in raw[:idx].split(b"\n"):
        name, _, value = line.partition(b":")
        if name.strip().lower() == b"content-length":
            try:
                need = int(value.strip())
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
        self._parts = {}  # link id -> request bytes so far
        self._link_up = False

    def connect(self, ssid, password, on_wait=None):
        self.esp.on_wait = on_wait
        try:
            ok = bool(self.esp.connect(ssid, password))
        finally:
            self.esp.on_wait = None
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
        self._parts = {}
        return bool(self.esp.start_tcp_server(port))

    def poll_request(self, timeout_ms=200):
        # Collect +IPD segments per link until one HTTP request is
        # whole. Once something has started to arrive, allow it
        # REQUEST_MS; then hand back what there is (it gets a 400).
        import time
        deadline = None
        while True:
            link, data = self.esp.receive_data(timeout_ms=timeout_ms)
            if link is not None:
                raw = self._parts.pop(link, b"") + data
                if request_complete(raw) or len(raw) > MAX_REQUEST:
                    return link, raw
                self._parts[link] = raw
            elif not self._parts and not self.esp.segment_pending():
                return None, None
            if deadline is None:
                deadline = time.ticks_add(time.ticks_ms(), REQUEST_MS)
            elif time.ticks_diff(deadline, time.ticks_ms()) <= 0:
                self.esp.drop_partial()
                if not self._parts:
                    return None, None
                link = list(self._parts)[0]
                return link, self._parts.pop(link)

    def respond(self, handle, response):
        # The ESP gives a freed link number to the next client at once,
        # so sending to or closing a link its client already left would
        # hit that next client. Let the client hang up first.
        try:
            if self.esp.wait_closed(handle, 0):
                return
            self.esp.send_to_link(handle, response)
        except Exception:
            pass
        try:
            if not self.esp.wait_closed(handle, CLIENT_CLOSE_MS):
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

    def connect(self, ssid, password, on_wait=None):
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
            if on_wait is not None:
                on_wait()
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
        while len(raw) < MAX_REQUEST:
            try:
                chunk = conn.recv(1024)
            except Exception:
                break
            if not chunk:
                break
            raw += chunk
            if request_complete(raw):
                break
        if not raw:  # connected but sent nothing (port scan, probe)
            try:
                conn.close()
            except Exception:
                pass
            return None, None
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
