#!/usr/bin/env python3
"""Host tests for the Pico networking and main loop (no hardware).

Run: python3 pico/tests/test_net.py
Drives lib/esp8285.py, lib/net_link.py and main.py against a simulated
ESP8285 on a fake UART and a virtual clock, so nothing here waits.
"""

import importlib
import re
import sys
import time
import types
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

TICKS_PERIOD = 1 << 30  # MicroPython on rp2: wraps every ~12.4 days


class Clock:
    ms = 0

    @classmethod
    def sleep_ms(cls, n):
        cls.ms += n


def ticks_diff(a, b):
    half = TICKS_PERIOD // 2
    return ((a - b + half) % TICKS_PERIOD) - half


time.ticks_ms = lambda: Clock.ms % TICKS_PERIOD
time.ticks_add = lambda t, d: (t + d) % TICKS_PERIOD
time.ticks_diff = ticks_diff
time.sleep_ms = Clock.sleep_ms
time.sleep = lambda s: Clock.sleep_ms(int(s * 1000))
sys.modules["utime"] = time


class FakeUart:
    """Scripted ESP8285: answers AT commands, delivers timed chunks."""

    def __init__(self, *a, **kw):
        self.kw = kw
        self.incoming = []   # [due_ms, bytes]
        self.sent = []       # everything the driver wrote
        self.status = 2
        self.replies = {}    # command prefix -> reply override
        self.pending_send = 0
        FakeUart.last = self

    def feed(self, data, delay=0):
        self.incoming.append((Clock.ms + delay, data))

    def any(self):
        Clock.ms += 1
        return sum(len(d) for due, d in self.incoming if due <= Clock.ms)

    def read(self, n):
        ready = [x for x in self.incoming if x[0] <= Clock.ms]
        self.incoming = [x for x in self.incoming if x[0] > Clock.ms]
        return b"".join(d for _, d in ready)

    def write(self, data):
        if isinstance(data, str):
            data = data.encode()
        self.sent.append(data)
        if self.pending_send:
            self.pending_send = 0
            self.feed(b"\r\nRecv bytes\r\n\r\nSEND OK\r\n", 5)
            return
        cmd = data.decode().strip()
        for prefix, reply in self.replies.items():
            if cmd.startswith(prefix):
                self.feed(reply, 5)
                return
        if cmd.startswith("AT+CIPSENDEX"):
            self.pending_send = int(cmd.split(",")[1])
            self.feed(b"\r\nOK\r\n\r\n>", 5)
        elif cmd == "AT+CIPSTATUS":
            self.feed(b"STATUS:%d\r\n\r\nOK\r\n" % self.status, 5)
        elif cmd == "AT+CIFSR":
            self.feed(b'+CIFSR:STAIP,"192.168.1.50"\r\n'
                      b'+CIFSR:STAMAC,"aa:bb"\r\n\r\nOK\r\n', 5)
        elif cmd.startswith("AT"):
            self.feed(b"\r\nOK\r\n", 5)


machine = types.ModuleType("machine")
machine.UART = FakeUart


class _NoPin:
    OUT = 1

    def __init__(self, *a, **kw):
        raise ValueError("no pin on the host")


machine.Pin = _NoPin
machine.I2C = None
sys.modules["machine"] = machine

from lib.net_link import EspNet, StdNet, request_complete  # noqa: E402
from lib.state import PopState  # noqa: E402
from lib.http_server import handle_request  # noqa: E402


def make_net():
    net = EspNet()
    return net, FakeUart.last


def request(body, token="tok"):
    if isinstance(body, str):
        body = body.encode()
    return (b"POST /pop HTTP/1.1\r\nHost: pico\r\nContent-Length: %d\r\n"
            b"X-FBN-Token: %s\r\n\r\n" % (len(body), token.encode())) + body


def ipd(link, data):
    return b"+IPD,%d,%d:" % (link, len(data)) + data


def elapsed(fn):
    start = Clock.ms
    out = fn()
    return Clock.ms - start, out


def test_link_stays_up_after_tcp_closes():
    net, uart = make_net()
    for status, up in ((2, True), (3, True), (4, True), (5, False), (1, False)):
        uart.status = status
        assert net.check_connection() is up, "STATUS:%d" % status


def test_wrong_wifi_password_fails_fast():
    net, uart = make_net()
    for reply in (b"+CWJAP:1\r\n\r\nFAIL\r\n", b"+CWJAP:2\r\n\r\nERROR\r\n"):
        uart.replies["AT+CWJAP"] = reply
        took, ok = elapsed(lambda: net.connect("home", "nope"))
        assert not ok and took < 1000, took


def test_connect_waits_for_ip():
    net, uart = make_net()
    uart.replies["AT+CWJAP"] = b""
    write = uart.write

    def slow_join(data):
        write(data)
        if b"CWJAP" in (data if isinstance(data, bytes) else data.encode()):
            uart.feed(b"WIFI CONNECTED\r\n", 50)
            uart.feed(b"WIFI GOT IP\r\n\r\nOK\r\n", 3000)
            joined.append(Clock.ms + 3000)
    joined = []
    uart.write = slow_join
    assert net.connect("BROOKLYN", "pw")
    assert Clock.ms >= joined[0], "reported connected before DHCP finished"
    assert net.ip() == "192.168.1.50", net.ip()


def test_wifi_credentials_are_escaped():
    net, uart = make_net()
    net.connect('my "home", 2', "a\\b")
    assert b'AT+CWJAP="my \\"home\\"\\, 2","a\\\\b"\r\n' in uart.sent, uart.sent


def test_closing_a_closed_link_is_quick():
    net, uart = make_net()
    uart.replies["AT+CIPCLOSE"] = b"\r\nERROR\r\n"
    took, _ = elapsed(lambda: net.respond(0, b"HTTP/1.0 200 OK\r\n\r\n"))
    assert took < 1000, "respond blocked for %d ms" % took


def test_reply_does_not_close_the_next_client():
    """Seen on the real board: the client hangs up after the reply and
    a new one gets the same link number; closing it lost the request."""
    net, uart = make_net()
    raw = request('{"type":"test"}')
    uart.feed(ipd(0, raw))
    link, _ = net.poll_request()
    uart.feed(b"0,CLOSED\r\n0,CONNECT\r\n\r\n" + ipd(0, raw), 40)
    net.respond(link, b"HTTP/1.0 200 OK\r\n\r\n")
    assert not any(b"CIPCLOSE" in s for s in uart.sent)
    assert net.poll_request() == (0, raw)


def test_client_that_left_early_gets_no_reply():
    """Its link number may already belong to somebody else."""
    net, uart = make_net()
    raw = request('{"type":"test"}')
    uart.feed(ipd(0, raw) + b"0,CLOSED\r\n0,CONNECT\r\n\r\n" + ipd(0, raw))
    link, _ = net.poll_request()
    net.respond(link, b"HTTP/1.0 200 OK\r\n\r\n")
    assert not any(b"CIPSEND" in s or b"CIPCLOSE" in s for s in uart.sent)
    assert net.poll_request() == (0, raw)


def test_client_that_stays_connected_is_closed():
    net, uart = make_net()
    uart.feed(ipd(2, request("{}")))
    link, _ = net.poll_request()
    took, _ = elapsed(lambda: net.respond(link, b"HTTP/1.0 200 OK\r\n\r\n"))
    assert any(b"AT+CIPCLOSE=2" in s for s in uart.sent)
    assert took < 1000, took


def test_request_arriving_during_at_commands_is_kept():
    # Before the ack, during a reply and during a health check.
    body = '{"type":"pop","map":"Alterac"}'
    req = request(body)
    net, uart = make_net()
    uart.replies["AT+CIPCLOSE"] = ipd(1, req) + b"\r\nOK\r\n"
    net.respond(0, b"x")
    assert net.poll_request() == (1, req)
    uart.replies = {"AT+CIPSTATUS": b"STATUS:3\r\n" + ipd(2, req) + b"\r\nOK\r\n"}
    assert net.check_connection()
    assert net.poll_request() == (2, req)


def test_split_utf8_and_slow_body():
    body = '{"type":"pop","map":"Tal\u00e9n"}'
    req = request(body)
    cut = req.index("\u00e9".encode()) + 1  # inside the character
    net, uart = make_net()
    uart.feed(ipd(0, req[:cut]))
    uart.feed(ipd(0, req[cut:]), 700)  # longer than one poll slice
    assert net.poll_request() == (0, req)


def test_interleaved_clients_are_not_mixed():
    a, b = request('{"map":"A"}'), request('{"map":"B"}')
    net, uart = make_net()
    uart.feed(ipd(0, a[:30]) + ipd(1, b[:40]) + ipd(0, a[30:]) + ipd(1, b[40:]))
    assert [net.poll_request(), net.poll_request()] == [(0, a), (1, b)]


def test_stalled_request_does_not_poison_the_next():
    req = request('{"map":"A"}')
    net, uart = make_net()
    uart.feed(b"+IPD,0,500:POST /pop")  # rest lost in transit
    net.poll_request()
    Clock.ms += 5000
    net.poll_request()
    uart.feed(ipd(1, req))
    assert net.poll_request() == (1, req)


def test_uart_buffer_holds_a_whole_request():
    _, uart = make_net()
    assert uart.kw.get("rxbuf", 256) >= 1024, uart.kw


def test_bad_bytes_do_not_crash():
    # MicroPython raises UnicodeError on invalid UTF-8 even with
    # errors="ignore"; emulate that by refusing to be decoded.
    class Strict(bytes):
        def decode(self, *a):
            return bytes(self).decode("utf-8")

        def __getitem__(self, k):
            got = bytes.__getitem__(self, k)
            return Strict(got) if isinstance(k, slice) else got

    assert request_complete(Strict(b"\xff\xfe junk\r\n\r\n"))
    st = PopState()
    for body in (b'{"type":"pop","expires":1e999}', b'{"waited":1e999}'):
        resp = handle_request(request(body), st, "tok", 0)
        assert resp.startswith(b"HTTP/1.0 200"), resp


def test_std_net_closes_empty_connections():
    class Conn:
        closed = False

        def settimeout(self, s):
            pass

        def recv(self, n):
            return b""

        def close(self):
            self.closed = True

    conn = Conn()
    net = StdNet.__new__(StdNet)
    net.sock = types.SimpleNamespace(accept=lambda: (conn, None))
    assert net.poll_request() == (None, None)
    assert conn.closed


# ------------------------------------------------------------ main.py

class Stop(BaseException):
    pass


def load_main():
    if "main" in sys.modules:
        return sys.modules["main"]
    return importlib.import_module("main")


class FakeDisplay:
    def __init__(self):
        self.shown = []

    def show(self, lines):
        if not isinstance(lines, dict):
            lines = {"title": lines[0], "lines": lines[1:]}
        self.shown.append((Clock.ms, lines))


class FakeNet:
    """Hands out scripted requests at given times, then stops."""

    def __init__(self, script, stop_at):
        self.script, self.stop_at = list(script), stop_at
        self.responded = []
        self.display = None

    def start_server(self, port):
        return True

    def close_server(self):
        pass

    def ip(self):
        return "192.168.1.50"

    def isconnected(self):
        return True

    check_connection = isconnected

    def poll_request(self):
        Clock.ms += 200
        if Clock.ms >= self.stop_at:
            raise Stop
        if self.script and Clock.ms >= self.script[0][0]:
            return 0, self.script.pop(0)[1]
        return None, None

    def respond(self, handle, resp):
        self.responded.append((Clock.ms, len(self.display.shown)))
        Clock.ms += 3000  # slow chip


def run_serve(script, run_ms):
    main = load_main()
    start = Clock.ms
    net = FakeNet([(start + t, r) for t, r in script], start + run_ms)
    display = net.display = FakeDisplay()
    try:
        main.serve(net, display, PopState(), "tok", None)
    except Stop:
        pass
    return start, net, display


def test_pop_shows_before_the_reply_is_sent():
    pop = request('{"type":"pop","map":"Alterac","expires":60}')
    _, net, display = run_serve([(1000, pop)], 2000)
    before = display.shown[:net.responded[0][1]]
    assert before[-1][1]["title"] == "QUEUE POPPED!", before[-1]


def test_countdown_survives_the_clock_wrap():
    Clock.ms = TICKS_PERIOD - 20000  # wraps 20s from now
    pop = request('{"type":"pop","map":"Alterac","expires":60}')
    _, _, display = run_serve([(1000, pop)], 90000)
    assert display.shown[-1][1]["title"] == "BG Notifier", display.shown[-1]


def test_expired_pop_is_not_given_a_new_countdown():
    st = PopState()
    st.apply({"type": "pop", "map": "Alterac", "expires": 0}, 100)
    assert st.screen(100)["big"] == "Expired!", st.screen(100)


def test_firmware_survives_a_network_error():
    main = load_main()

    class Broken(FakeNet):
        calls = 0

        def connect(self, ssid, password, on_wait=None):
            return True

        def poll_request(self):
            Broken.calls += 1
            if Broken.calls == 3:
                raise Stop
            raise OSError("uart hiccup")

    net = Broken([], 0)
    main.make_net = lambda: net
    main.Display = FakeDisplay
    main.load_secrets = lambda: {"ssids": {"home": "pw"}, "token": "tok"}
    try:
        main.main()
    except Stop:
        pass
    assert Broken.calls == 3, "main loop died after the first error"


def test_display_recovers_from_a_glitch():
    from lib import display as mod

    class Panel:
        broken = True
        shows = 0

        def fill(self, v):
            pass

        def text(self, s, x, y, c):
            pass

        def configure(self, contrast):
            if self.broken:
                raise OSError("i2c")

        def show(self):
            self.shows += 1

    d = mod.Display.__new__(mod.Display)
    d.buf, d.ok, d.last = Panel(), True, None
    d.show(["a"])  # must not raise
    d.buf.broken = False
    d.show(["a"])
    assert d.buf.shows == 1


def ping():
    return request("{}").replace(b"/pop", b"/ping")


def test_quiet_server_is_restarted():
    main = load_main()
    starts = []

    class Net(FakeNet):
        def start_server(self, port):
            starts.append(Clock.ms)
            return True

    def run(script):
        del starts[:]
        t0 = Clock.ms
        net = Net([(t0 + at, r) for at, r in script], t0 + 200000)
        net.display = FakeDisplay()
        try:
            main.serve(net, net.display, PopState(), "tok", None)
        except Stop:
            pass
        return len(starts)

    assert run([]) == 3, starts          # at 0, ~90 and ~180 s
    beats = [(s * 1000, ping()) for s in range(0, 200, 30)]
    assert run(beats) == 1, starts       # heartbeats: left alone


def test_wifi_chip_is_looked_for_again():
    """A chip that misses the first probe must not need a power cycle."""
    main = load_main()
    made = []

    class WrongBackend(FakeNet):
        def connect(self, *a):
            raise OSError("EPERM")

    class Good(FakeNet):
        def connect(self, *a):
            raise Stop

    def make():
        made.append(1)
        if len(made) == 1:
            raise RuntimeError("no chip at all")
        return WrongBackend([], 0) if len(made) == 2 else Good([], 0)

    main.make_net, main.Display = make, FakeDisplay
    main.load_secrets = lambda: {"ssids": {"home": "pw"}, "token": "tok"}
    try:
        main.main()
    except Stop:
        pass
    assert len(made) == 3, made


def test_countdown_keeps_running_while_rejoining():
    main = load_main()
    net, uart = make_net()
    uart.replies["AT+CWJAP"] = b""  # the join never answers
    display, st = FakeDisplay(), PopState()
    st.apply({"type": "pop", "map": "Alterac", "expires": 90}, main._now())
    assert not main.connect_wifi(net, main.Status(display, st), {"ssids": {"h": "p"}})
    bigs = {s.get("big") for _, s in display.shown}
    assert len(bigs) >= 20 and None not in bigs, bigs


if __name__ == "__main__":
    only = sys.argv[1:]
    failed = 0
    for name, fn in list(globals().items()):
        if not name.startswith("test_") or (only and name not in only):
            continue
        try:
            fn()
        except Exception as e:
            failed += 1
            print("FAIL %s: %s: %s" % (name, type(e).__name__, str(e)[:200]))
    if failed:
        sys.exit("%d test(s) failed" % failed)
    print("pico net tests OK")
