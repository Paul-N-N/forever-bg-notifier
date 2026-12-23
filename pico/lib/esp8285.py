"""
ESP8285 WiFi module communication driver for Pico W knockoffs.
Uses UART AT commands to control the ESP8285 chipset.
Based on https://github.com/mocacinno/rp2040_with_esp8285
"""
from machine import UART
import utime
import time


class ESP8285:
    """Core driver for ESP8285 via AT commands over UART0."""

    def __init__(self, uart_id=0, baudrate=115200):
        self._uart = UART(uart_id, baudrate)
        self._connected = False

    # ------------------------------------------------------------------ #
    #  Low-level AT command helpers
    # ------------------------------------------------------------------ #

    def _send_cmd(self, cmd, ack, timeout=5000):
        """Send an AT command and wait for *ack* in the response."""
        self._uart.write(cmd + "\r\n")
        data = b""
        deadline = utime.ticks_add(utime.ticks_ms(), timeout)
        ack_b = ack.encode() if isinstance(ack, str) else ack
        while utime.ticks_diff(deadline, utime.ticks_ms()) > 0:
            n = self._uart.any()
            if n:
                data += self._uart.read(n)
                if ack_b in data:
                    # Stash anything past the ack (e.g. a +IPD segment
                    # that arrived while we were responding to the
                    # previous request) for receive_data(), instead of
                    # discarding it with this local buffer.
                    idx = data.index(ack_b) + len(ack_b)
                    if idx < len(data):
                        self._rxbuf = data[idx:] + getattr(self, "_rxbuf", b"")
                    return True
        return False

    def _flush_uart(self):
        """Drain any leftover data from the UART buffer."""
        while self._uart.any():
            self._uart.read(self._uart.any())

    # ------------------------------------------------------------------ #
    #  Initialization / connection helpers
    # ------------------------------------------------------------------ #

    def init(self):
        """Test whether the ESP8285 chip responds to AT commands."""
        self._uart.write("+++")
        time.sleep(1)
        self._flush_uart()
        ok = self._send_cmd("AT", "OK")
        if not ok:
            print("ESP8285 not responding to AT commands")
            return False
        return True

    def set_sta_mode(self):
        """Set the ESP8285 to station mode (AT+CWMODE=1)."""
        return self._send_cmd("AT+CWMODE=1", "OK")

    def set_ap_mode(self):
        """Set the ESP8285 to access-point mode (AT+CWMODE=2)."""
        return self._send_cmd("AT+CWMODE=2", "OK")

    # ------------------------------------------------------------------ #
    #  WiFi operations
    # ------------------------------------------------------------------ #

    def connect(self, ssid, password, timeout=20000):
        """Connect to a WiFi network. Returns True on success."""
        cmd = f'AT+CWJAP="{ssid}","{password}"'
        ok = self._send_cmd(cmd, "WIFI CONNECTED", timeout)
        if not ok:
            return False
        time.sleep(1)
        ok2 = self._send_cmd("AT+CIFSR", "OK", 10000)
        self._connected = ok and ok2
        return self._connected

    def disconnect(self):
        """Disconnect from the current WiFi network."""
        self._flush_uart()
        ok = self._send_cmd("AT+CWQAP", "OK", 5000)
        self._connected = False
        return ok

    def isconnected(self):
        """Check current connection status via AT+CIPSTATUS."""
        # Flush first: a stale "OK" from the previous AT command made
        # the old loop break before STATUS: ever arrived (observed on
        # the Forever BG Notifier board: false "connection lost" every
        # health check while the TCP server was running).
        time.sleep(0.1)
        data = b""
        self._uart.write("AT+CIPSTATUS\r\n")
        deadline = utime.ticks_add(utime.ticks_ms(), 2000)
        while utime.ticks_diff(deadline, utime.ticks_ms()) > 0:
            n = self._uart.any()
            if n:
                chunk = self._uart.read(n)
                data += chunk
                # Require the digit too: UART chunks can split right
                # after "STATUS:" (observed: "STATUS:" then "2"), and
                # breaking there made every check report disconnected.
                if any(b"STATUS:%d" % d in data for d in range(6)):
                    break
        txt = data.decode() if data else ""
        self._connected = "STATUS:2" in txt or "STATUS:3" in txt
        return self._connected

    def get_ip(self):
        """Return the current IP address as a string, or None."""
        self._flush_uart()
        self._uart.write("AT+CIFSR\r\n")
        data = b""
        deadline = utime.ticks_add(utime.ticks_ms(), 3000)
        while utime.ticks_diff(deadline, utime.ticks_ms()) > 0:
            n = self._uart.any()
            if n:
                chunk = self._uart.read(n)
                data += chunk
                txt = data.decode()
                if "OK" in txt or "error" in txt:
                    break
        txt = data.decode() if data else ""
        for line in txt.split("\n"):
            if "STAIP," in line or "AIPIF" in line:
                try:
                    ip = line.strip().split(",")[-1]
                    return ip.strip().strip('"')
                except Exception:
                    pass
        return None

    def scan(self):
        """Scan for nearby WiFi networks. Returns list of SSID strings."""
        ssids = []
        self._uart.write("AT+CWLAP\r\n")
        data = b""
        deadline = utime.ticks_add(utime.ticks_ms(), 10000)
        while utime.ticks_diff(deadline, utime.ticks_ms()) > 0:
            n = self._uart.any()
            if n:
                chunk = self._uart.read(n)
                data += chunk
                txt = data.decode()
                if "OK" in txt or "no change" in txt:
                    break
        txt = data.decode() if data else ""
        for line in txt.split("\n"):
            if "+CWLAP:" in line:
                try:
                    start = line.index('"', 8) + 1
                    end = line.index('"', start)
                    ssid = line[start:end]
                    if ssid:
                        ssids.append(ssid)
                except Exception:
                    pass
        return ssids

    def status(self):
        """Return numeric status (3 = connected, 0+ = disconnected)."""
        if not self.isconnected():
            return 0
        return 3

    # ------------------------------------------------------------------ #
    #  AP mode helpers
    # ------------------------------------------------------------------ #

    def setup_ap(self, essid, password):
        """Configure the ESP8285 as an access point. Returns True on success."""
        self._flush_uart()
        if not self.set_ap_mode():
            return False
        cmd = f'AT+CWSAP="{essid}","{password}",5,4'
        return self._send_cmd(cmd, "OK", 5000)

    def get_ap_ip(self):
        """Return the AP interface IP address."""
        self._uart.write("AT+CIPAP\r\n")
        data = b""
        deadline = utime.ticks_add(utime.ticks_ms(), 3000)
        while utime.ticks_diff(deadline, utime.ticks_ms()) > 0:
            n = self._uart.any()
            if n:
                chunk = self._uart.read(n)
                data += chunk
                txt = data.decode()
                if "OK" in txt:
                    break
        txt = data.decode() if data else ""
        for line in txt.split("\n"):
            if "+CIPAP:" in line:
                try:
                    parts = line.strip().split(",")
                    return parts[-1].strip('"')
                except Exception:
                    pass
        # Default AP IP is usually 192.168.4.1
        return "192.168.4.1"

    def start_tcp_server(self, port=80):
        """Start a TCP server on the given port (for AP-mode web serving)."""
        self._flush_uart()
        # Enable multiple connections
        self._send_cmd("AT+CIPMUX=1", "OK")
        ok = self._send_cmd(f"AT+CIPSERVER=1,{port}", "OK")
        return ok

    def stop_tcp_server(self):
        """Stop the TCP server."""
        self._send_cmd("AT+CIPSERVER=0", "OK")

    def receive_data(self, timeout_ms=5000):
        """Wait for a full TCP segment from a connected link.

        Returns (link_id, data_string) or (None, None) on timeout.
        Format: +IPD,<len>:<data>  or  +IPD,<link_id>,<len>:<data>.

        Accumulation is stateful (self._rxbuf): UART chunks can split
        anywhere, including inside the +IPD header, and the previous
        implementation returned (or raised) on the first partial chunk,
        losing the segment. Here we only return once the announced
        byte count has arrived; on timeout with a partial body we
        return what we have so the caller can keep assembling.
        """
        if not hasattr(self, "_rxbuf"):
            self._rxbuf = b""
        deadline = utime.ticks_add(utime.ticks_ms(), timeout_ms)
        while utime.ticks_diff(deadline, utime.ticks_ms()) > 0:
            n = self._uart.any()
            if n:
                self._rxbuf += self._uart.read(n)
            buf = self._rxbuf
            if b"+IPD" not in buf:
                # Header not seen yet; drop anything before a possible
                # partial "+IPD" at the tail to bound the buffer.
                if len(buf) > 64:
                    keep = b""
                    for i in range(1, 4):
                        if buf.endswith(b"+IPD"[:i]):
                            keep = b"+IPD"[:i]
                    self._rxbuf = keep
                continue
            start = buf.index(b"+IPD")
            if start:
                buf = buf[start:]
                self._rxbuf = buf
            colon = buf.find(b":")
            if colon < 0:
                continue  # header incomplete; wait for more
            try:
                raw_header = buf[4:colon]
                if raw_header.startswith(b","):
                    raw_header = raw_header[1:]
                parts = raw_header.split(b",")
                if len(parts) == 2:
                    link_id, length = int(parts[0]), int(parts[1])
                elif len(parts) == 1:
                    link_id, length = 0, int(parts[0])
                else:
                    raise ValueError("bad +IPD header")
            except Exception:
                # Garbled header: drop through the colon and resync.
                self._rxbuf = buf[colon + 1:]
                continue
            if len(buf) < colon + 1 + length:
                if utime.ticks_diff(deadline, utime.ticks_ms()) > 0:
                    continue  # body incomplete; wait for the rest
                # Timed out mid-segment: hand back the partial payload
                # (caller assembles) and keep the buffer clean.
                data = buf[colon + 1:]
                self._rxbuf = b""
                return (link_id, data.decode())
            data = buf[colon + 1:colon + 1 + length]
            self._rxbuf = buf[colon + 1 + length:]
            return (link_id, data.decode())
        return (None, None)

    def send_to_link(self, link_id, data):
        """Send data back to a specific TCP connection."""
        if isinstance(data, str):
            data = data.encode("utf-8")
        length = len(data)
        ok = self._send_cmd(f"AT+CIPSENDEX={link_id},{length}", ">")
        if not ok:
            # Fallback: try without EX variant
            return False
        self._uart.write(data)
        time.sleep(0.2)
        return True

    def close_link(self, link_id):
        """Close a specific TCP connection."""
        return self._send_cmd(f"AT+CIPCLOSE={link_id}", "OK")

    # ------------------------------------------------------------------ #
    #  HTTP client (station mode)
    # ------------------------------------------------------------------ #

    def _ensure_normal_mode(self):
        """Make sure we're in non-transparent (normal) CIP mode."""
        self._send_cmd("AT+CIPMODE=0", "OK")

    def http_request(self, method, host, port, path, headers=None, body=None, use_ssl=False):
        """Perform a single HTTP/HTTPS request via the ESP8285.
        
        Returns tuple of (response_body_string, success_bool).
        """
        self._ensure_normal_mode()
        # Close any existing connection
        self._send_cmd("AT+CIPCLOSE", "OK")
        time.sleep(0.3)

        # Protocol type: "TCP,SSL" for HTTPS, "TCP" for plain HTTP
        proto = "TCP,SSL" if use_ssl else "TCP"
        # Establish connection
        if not self._send_cmd(
            f'AT+CIPSTART="{proto}","{host}",{port}', "LINK OK", 15000
        ):
            # Diagnostics: dump what the chip actually said
            self._flush_uart()
            self._uart.write(f'AT+CIPSTART="{proto}","{host}",{port}\r\n')
            deadline = utime.ticks_add(utime.ticks_ms(), 10000)
            raw = b""
            while utime.ticks_diff(deadline, utime.ticks_ms()) > 0:
                n = self._uart.any()
                if n:
                    chunk = self._uart.read(n)
                    raw += chunk
                    if "OK" in raw.decode() or "ERROR" in raw.decode():
                        break
            print(f"[DEBUG] AT+CIPSTART response: {raw.decode(errors='replace')}")
            print(f"Failed to start {proto} connection to {host}:{port}")
            return ("", False)

        # Build HTTP request
        header_lines = []
        if headers:
            for k, v in headers.items():
                header_lines.append(f"{k}: {v}")

        content_len = 0
        if body:
            content_len = len(body)

        http_req = f"{method} {path} HTTP/1.1\r\n"
        http_req += f"Host: {host}\r\n"
        http_req += "Connection: close\r\n"
        for h in header_lines:
            http_req += f"{h}\r\n"
        if body:
            http_req += f"Content-Length: {content_len}\r\n"
        http_req += "\r\n"
        if body:
            http_req += body

        # Send the HTTP request
        if not self._send_cmd(f"AT+CIPSEND={len(http_req)}", ">"):
            print("Failed to initiate data send")
            return ("", False)

        self._uart.write(http_req)

        # Wait for and read the response
        time.sleep(0.5)
        resp_data = b""
        deadline = utime.ticks_add(utime.ticks_ms(), 15000)
        while utime.ticks_diff(deadline, utime.ticks_ms()) > 0:
            n = self._uart.any()
            if n:
                chunk = self._uart.read(n)
                resp_data += chunk
                txt = resp_data.decode()
                if "CLOSED" in txt:
                    break

        return self._extract_body(resp_data)

    def http_get(self, host, port, path, headers=None, use_ssl=False):
        """Convenience wrapper for an HTTP GET request."""
        return self.http_request("GET", host, port, path, headers, None, use_ssl)

    def http_post(self, host, port, path, body, headers=None, use_ssl=False):
        """Convenience wrapper for an HTTP POST request."""
        if isinstance(body, dict):
            import ujson as json
            body = json.dumps(body)
        return self.http_request("POST", host, port, path, headers, body, use_ssl)

    @staticmethod
    def _extract_body(resp_data):
        """Extract the HTTP response body from raw ESP8285 UART data."""
        try:
            txt = resp_data.decode()
        except Exception:
            return ("", False)
        # Split on blank line between headers and body
        parts = txt.split("\r\n\r\n", 1)
        if len(parts) < 2:
            parts = txt.split("\n\n", 1)
        if len(parts) >= 2:
            body = parts[1]
            for sentinel in ["\r\nCLOSED\r\n", "\nCLOSED\n", "\r\nCLOSED"]:
                idx = body.rfind(sentinel)
                if idx > 0:
                    body = body[:idx]
            return (body.strip(), True)
        # Fallback: everything after the status line
        lines = txt.split("\n")
        for i, line in enumerate(lines):
            if line.startswith("HTTP/"):
                return ("\n".join(lines[i + 1:]), True)
        return (txt, False)

    def reset(self):
        """Reset the ESP8285 module."""
        ok = self._send_cmd("AT+RST", "ready")
        time.sleep(2)
        return ok


def parse_url(url_string):
    """Parse a URL into (scheme, host, port, path)."""
    url = url_string.rstrip("/")
    scheme = "http"
    if "://" in url:
        scheme, rest = url.split("://", 1)
    else:
        rest = url

    if ":" in rest:
        host, port_str = rest.split(":", 1)
    else:
        host = rest
        port_str = None

    if "/" in host:
        host, path = host.split("/", 1)
        path = "/" + path
    else:
        path = "/"

    if port_str:
        try:
            port = int(port_str)
        except ValueError:
            port = 443 if scheme == "https" else 80
    else:
        port = 443 if scheme == "https" else 80

    return (scheme, host, port, path)


def make_host_path(url_string):
    """Given a full URL, return (host, port, full_path)."""
    scheme, host, port, path = parse_url(url_string)
    return (host, port, path)
