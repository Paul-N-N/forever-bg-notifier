"""
ESP8285 WiFi module communication driver for Pico W knockoffs.
Uses UART AT commands to control the ESP8285 chipset.
The AT start-up sequence was learned from the examples in
https://github.com/mocacinno/rp2040_with_esp8285
"""
from machine import UART
import utime
import time


def _at_escape(text):
    """Escape the characters that are special in an AT string."""
    text = str(text)
    for ch in ("\\", '"', ","):
        text = text.replace(ch, "\\" + ch)
    return text


class ESP8285:
    """Core driver for ESP8285 via AT commands over UART0."""

    def __init__(self, uart_id=0, baudrate=115200):
        # The default 256-byte buffer overflows (losing part of a
        # request) while the main loop is drawing or replying.
        try:
            self._uart = UART(uart_id, baudrate, rxbuf=2048)
        except TypeError:
            self._uart = UART(uart_id, baudrate)
        self._rxbuf = b""
        self._connected = False
        self.on_wait = None  # called while a command waits for its reply

    # ------------------------------------------------------------------ #
    #  Low-level AT command helpers
    # ------------------------------------------------------------------ #

    def _command(self, cmd, ack="OK", timeout=5000):
        """Send an AT command; returns (acknowledged, reply bytes).

        cmd=None only waits. Stops early on ERROR/FAIL. Everything
        read is also kept, in order, for receive_data(): a client's
        +IPD segment can arrive before, inside or after the reply.
        """
        if cmd is not None:
            self._uart.write(cmd + "\r\n")
        # Match the bare status line, not e.g. an echoed SSID "BROOKLYN".
        ack_b = b"\nOK\r\n" if ack == "OK" else ack.encode()
        data = b""
        ok = False
        deadline = utime.ticks_add(utime.ticks_ms(), timeout)
        while utime.ticks_diff(deadline, utime.ticks_ms()) > 0:
            n = self._uart.any()
            if n:
                data += self._uart.read(n)
                if ack_b in data:
                    ok = True
                    break
                if b"\nERROR\r\n" in data or b"\nFAIL\r\n" in data:
                    break
            elif self.on_wait is not None:
                self.on_wait()
        self._rxbuf += data
        return ok, data

    def _send_cmd(self, cmd, ack, timeout=5000):
        """Send an AT command and wait for *ack* in the response."""
        return self._command(cmd, ack, timeout)[0]

    def _flush_uart(self):
        """Drain any leftover data from the UART buffer."""
        self._rxbuf = b""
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

    # ------------------------------------------------------------------ #
    #  WiFi operations
    # ------------------------------------------------------------------ #

    def connect(self, ssid, password, timeout=20000):
        """Connect to a WiFi network. Returns True on success."""
        cmd = f'AT+CWJAP="{_at_escape(ssid)}","{_at_escape(password)}"'
        # OK comes after "WIFI GOT IP", so DHCP is done too.
        self._connected = self._send_cmd(cmd, "OK", timeout)
        return self._connected

    def isconnected(self):
        """Check current connection status via AT+CIPSTATUS."""
        _, data = self._command("AT+CIPSTATUS", "OK", 2000)
        # 2 = got IP, 3 = TCP open, 4 = TCP closed again: WiFi is up in
        # all three (4 is the normal state after serving a request).
        self._connected = (b"STATUS:2" in data or b"STATUS:3" in data
                           or b"STATUS:4" in data)
        return self._connected

    def get_ip(self):
        """Return the current IP address as a string, or None."""
        _, data = self._command("AT+CIFSR", "OK", 3000)
        start = data.find(b'STAIP,"')
        if start < 0:
            return None
        start += 7
        end = data.find(b'"', start)
        return data[start:end].decode() if end > start else None

    # ------------------------------------------------------------------ #
    #  TCP server
    # ------------------------------------------------------------------ #

    def start_tcp_server(self, port=80):
        """Start a TCP server on the given port."""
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

        Returns (link_id, data_bytes) or (None, None) on timeout.
        Format: +IPD,<len>:<data>  or  +IPD,<link_id>,<len>:<data>.

        Accumulation is stateful (self._rxbuf): UART chunks can split
        anywhere, including inside the +IPD header, so a segment is
        only returned once the announced byte count has arrived. Bytes,
        not str: a segment can end in the middle of a UTF-8 character.
        """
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
                continue  # body incomplete; wait for the rest
            data = buf[colon + 1:colon + 1 + length]
            self._rxbuf = buf[colon + 1 + length:]
            return (link_id, data)
        return (None, None)

    def segment_pending(self):
        """True while a segment has started arriving but isn't whole."""
        return b"+IPD" in self._rxbuf

    def drop_partial(self):
        """Give up on a segment whose rest was lost in transit."""
        self._rxbuf = b""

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
        return self._command(None, "SEND OK", 2000)[0]

    def wait_closed(self, link_id, timeout_ms):
        """True once the client has closed link_id, keeping all input.

        timeout_ms=0 only checks what has already been received.
        """
        mark = ("%d,CLOSED" % link_id).encode()
        deadline = utime.ticks_add(utime.ticks_ms(), timeout_ms)
        while True:
            n = self._uart.any()
            if n:
                self._rxbuf += self._uart.read(n)
            if mark in self._rxbuf:
                return True
            if utime.ticks_diff(deadline, utime.ticks_ms()) <= 0:
                return False

    def close_link(self, link_id):
        """Close a specific TCP connection."""
        return self._send_cmd(f"AT+CIPCLOSE={link_id}", "OK")
