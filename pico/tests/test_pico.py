#!/usr/bin/env python3
"""Host tests for the Pico firmware logic (no hardware).

Run: python3 pico/tests/test_pico.py
Mocks `machine` / the SSD1306 driver so lib/display.py can be
exercised on a PC exactly like BabyScout's host tests.
"""

import importlib
import sys
import types
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from lib.state import PopState, fmt_duration, wrap_words  # noqa: E402
from lib.http_server import handle_request  # noqa: E402
from lib.net_link import request_complete  # noqa: E402


def test_fmt_and_wrap():
    assert fmt_duration(0) == "0:00"
    assert fmt_duration(65) == "1:05"
    assert fmt_duration(754) == "12:34"
    assert fmt_duration(-5) == "0:00"
    assert wrap_words("Darkspear Islands") == ["Darkspear", "Islands"]
    assert wrap_words("Warsong Gulch") == ["Warsong Gulch"]
    assert wrap_words("") == [""]
    long_word = wrap_words("Supercalifragilistic")
    assert all(len(l) <= 16 for l in long_word), long_word


def test_state_pop_lifecycle():
    st = PopState()
    assert st.lines(100.0, "192.168.1.50", True) == [
        "BG queue: waiting", "WiFi OK", "192.168.1.50"]
    st.apply({"type": "pop", "map": "Warsong Gulch", "char": "Flano Wren",
              "waited": 754, "expires": 84}, now=1000.0)
    lines = st.lines(1000.0, "", True)
    assert lines[0] == "QUEUE POPPED!", lines
    assert "Warsong Gulch" in lines, lines
    assert "Waited 12:34" in lines, lines
    assert "Accept in 1:24" in lines, lines
    assert "Flano Wren" in lines, lines
    assert "Accept in 0:01" in st.lines(1083.0, "", True)
    assert "Expired!" in st.lines(1084.0, "", True)
    # clear_at = deadline (1084) + 10s hold
    assert "QUEUE POPPED!" in st.lines(1093.9, "", True)
    assert st.lines(1094.0, "", True)[0] == "BG queue: waiting"


def test_state_test_and_defaults():
    st = PopState()
    st.apply({"type": "test", "map": "Warsong Gulch", "char": "Flano"}, now=50.0)
    assert st.lines(50.0)[0] == "TEST PING"
    assert st.lines(60.0)[0] == "BG queue: waiting"  # 10s hold elapsed
    st.apply({"type": "pop", "map": "Arathi Basin"}, now=100.0)  # no expires
    assert "Accept in 1:30" in st.lines(100.0)  # DEFAULT_EXPIRES=90
    st.apply({"type": "pop"}, now=0.0)  # missing fields must not crash
    lines = st.lines(0.0, "", False)
    assert "Battleground" in lines and "WiFi down" not in lines, lines


def _raw(method="POST", path="/pop", token="s3cr3t", body=b""):
    lines = [f"{method} {path} HTTP/1.0", "Content-Type: application/json",
             f"Content-Length: {len(body)}"]
    if token is not None:
        lines.append(f"X-FBN-Token: {token}")
    return ("\r\n".join(lines) + "\r\n\r\n").encode() + body


def test_http_handler():
    import json as _json
    body = _json.dumps({"type": "pop", "map": "Arathi Basin",
                        "waited": 12, "expires": 30}).encode()
    st = PopState()
    resp = handle_request(_raw(body=body), st, "s3cr3t", now=10.0)
    assert resp.startswith(b"HTTP/1.0 200"), resp
    assert st.mode == "pop" and st.map == "Arathi Basin"

    st2 = PopState()
    resp = handle_request(_raw(token="wrong", body=body), st2, "s3cr3t", now=10.0)
    assert resp.startswith(b"HTTP/1.0 401"), resp
    assert st2.mode == "idle"  # rejected: state untouched

    resp = handle_request(_raw(method="GET", body=b""), PopState(), "", now=0.0)
    assert resp.startswith(b"HTTP/1.0 404"), resp
    resp = handle_request(_raw(body=b"not json"), PopState(), "", now=0.0)
    assert resp.startswith(b"HTTP/1.0 400"), resp
    resp = handle_request(_raw(path="/other", body=body), PopState(), "", now=0.0)
    assert resp.startswith(b"HTTP/1.0 404"), resp
    resp = handle_request(b"garbage", PopState(), "", now=0.0)
    assert resp.startswith(b"HTTP/1.0 400"), resp


class _FakePin:
    def __init__(self, *a, **kw):
        pass


class _FakeI2C:
    scan_result = [0x3C]
    instances = []

    def __init__(self, *a, **kw):
        _FakeI2C.instances.append((a, kw))

    def scan(self):
        return list(_FakeI2C.scan_result)


class _FakeSSD1306:
    def __init__(self, w, h, i2c, addr):
        self.calls = []
        self.width = w

    def contrast(self, v):
        self.calls.append(("contrast", v))

    def fill(self, v):
        self.calls.append(("fill", v))

    def text(self, s, x, y, c):
        self.calls.append(("text", s, x, y))

    def show(self):
        self.calls.append(("show",))


def test_display_wrapper():
    machine = types.ModuleType("machine")
    machine.Pin = _FakePin
    machine.I2C = _FakeI2C
    sys.modules["machine"] = machine
    ssd = types.ModuleType("lib.ssd1306")
    ssd.SSD1306_I2C = _FakeSSD1306
    sys.modules["lib.ssd1306"] = ssd
    display_mod = importlib.import_module("lib.display")

    _FakeI2C.scan_result = [0x3C]
    d = display_mod.Display()
    assert d.ok, "display should init against the fake bus"
    d.show(["QUEUE POPPED!", "Warsong Gulch"])
    n_calls = len(d.buf.calls)
    d.show(["QUEUE POPPED!", "Warsong Gulch"])  # unchanged: no redraw
    assert len(d.buf.calls) == n_calls
    d.show(["x" * 40])  # truncated to 16 chars
    texts = [c for c in d.buf.calls if c[0] == "text"]
    assert texts[-1][1] == "x" * 16, texts[-1]

    _FakeI2C.scan_result = []  # nothing on the bus: silent no-op
    d2 = display_mod.Display()
    assert not d2.ok
    d2.show(["anything"])  # must not raise


def test_request_complete():
    body = b'{"type":"pop"}'
    full = (b"POST /pop HTTP/1.0\r\nContent-Length: " +
            str(len(body)).encode() + b"\r\n\r\n" + body)
    assert request_complete(full)
    assert not request_complete(full[:10])          # headers partial
    assert not request_complete(full[:-2])          # body partial
    assert request_complete(b"GET / HTTP/1.0\r\n\r\n")  # no body
    assert not request_complete(b"garbage")
    assert request_complete(full.decode())          # str accepted


if __name__ == "__main__":
    test_fmt_and_wrap()
    test_state_pop_lifecycle()
    test_state_test_and_defaults()
    test_http_handler()
    test_display_wrapper()
    test_request_complete()
    print("pico host tests OK")
