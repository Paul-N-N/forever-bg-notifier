#!/usr/bin/env python3
"""Host tests for the Pico firmware logic (no hardware).

Run: python3 pico/tests/test_pico.py
Mocks `machine` / the SSD1306 driver so lib/display.py can be
exercised on a PC exactly like BabyScout's host tests.
"""

import importlib
import sys
import time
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
    st.heard(100.0)
    idle = st.screen(100.0, "192.168.1.50", True)
    assert idle["title"] == "BG Notifier", idle
    assert idle["lines"] == ["Ready for pops", "WiFi OK", "192.168.1.50"], idle
    assert idle["level"] == "dim", idle
    assert st.screen(100.0, "", False)["lines"][:2] == ["Not ready", "WiFi down"]
    st.apply({"type": "pop", "map": "Warsong Gulch", "char": "Flano Wren",
              "waited": 754, "expires": 84}, now=1000.0)
    s = st.screen(1000.0)
    assert s["title"] == "QUEUE POPPED!" and s["level"] == "bright", s
    assert s["lines"] == ["Warsong Gulch"] and s["big"] == "1:24", s
    seen = [st.screen(1000.0 + i) for i in range(6)]
    assert {x["foot"] for x in seen} == {"Waited 12:34", "Flano Wren"}, seen
    assert seen[0]["bar"] != seen[1]["bar"], "the bar should flash"
    assert st.screen(1083.0)["big"] == "0:01"
    assert st.screen(1084.0)["big"] == "Expired!"
    # clear_at = deadline (1084) + 10s hold
    assert st.screen(1093.9)["title"] == "QUEUE POPPED!"
    assert st.screen(1094.0)["title"] == "BG Notifier"


def test_state_test_and_defaults():
    st = PopState()
    st.apply({"type": "test", "map": "Warsong Gulch", "char": "Flano"}, now=50.0)
    assert st.screen(50.0)["title"] == "TEST PING"
    assert st.screen(60.0)["title"] == "BG Notifier"  # 10s hold elapsed
    st.apply({"type": "pop", "map": "Arathi Basin"}, now=100.0)  # no expires
    assert st.screen(100.0)["big"] == "1:30"  # DEFAULT_EXPIRES=90
    st.apply({"type": "pop"}, now=0.0)  # missing fields must not crash
    assert st.screen(0.0, "", False)["lines"] == ["Battleground"]


def test_idle_screen_moves():
    st = PopState()
    assert len({st.screen(m * 60)["shift"] for m in range(4)}) == 4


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
    assert st.screen(10.0)["lines"] == ["Arathi Basin"]

    st2 = PopState()
    resp = handle_request(_raw(token="wrong", body=body), st2, "s3cr3t", now=10.0)
    assert resp.startswith(b"HTTP/1.0 401"), resp
    assert not st2.busy(10.0) and st2.contact is None  # state untouched

    resp = handle_request(_raw(method="GET", body=b""), PopState(), "", now=0.0)
    assert resp.startswith(b"HTTP/1.0 404"), resp
    resp = handle_request(_raw(body=b"not json"), PopState(), "s3cr3t", now=0.0)
    assert resp.startswith(b"HTTP/1.0 400"), resp
    resp = handle_request(_raw(path="/other", body=body), PopState(), "", now=0.0)
    assert resp.startswith(b"HTTP/1.0 404"), resp
    resp = handle_request(b"garbage", PopState(), "", now=0.0)
    assert resp.startswith(b"HTTP/1.0 400"), resp


def test_ping_and_missing_token():
    st = PopState()
    resp = handle_request(_raw(path="/ping", body=b"{}"), st, "s3cr3t", 5, "1.2")
    assert resp.startswith(b"HTTP/1.0 200") and b'"1.2"' in resp, resp
    assert st.contact == 5
    for sent in ("", "x", None):  # no token on the Pico: refuse everything
        resp = handle_request(_raw(token=sent, body=b"{}"), PopState(), "", 0)
        assert resp.startswith(b"HTTP/1.0 401"), resp


def test_idle_says_whether_the_pc_is_there():
    st = PopState()
    assert st.screen(0)["lines"][0] == "PC not connected"
    st.heard(10)
    assert st.screen(85)["lines"][0] == "Ready for pops"
    assert st.screen(86)["lines"][0] == "PC not connected"
    assert st.screen(609)["level"] == "dim"
    assert st.screen(610) == {"level": "off"}
    st.heard(700)
    assert st.screen(700)["lines"][0] == "Ready for pops"
    fresh = PopState()
    fresh.screen(0)
    assert fresh.screen(600) == {"level": "off"}, "never heard from the PC"


def test_pops_side_by_side():
    st = PopState()
    st.apply({"id": "a", "type": "pop", "map": "A", "expires": 90}, 0)
    st.apply({"id": "b", "type": "pop", "map": "B", "expires": 20}, 5)
    s = st.screen(6)
    assert s["title"] == "2 QUEUES POPPED!" and s["lines"] == ["B"], s
    s = st.screen(30)
    assert s["title"] == "QUEUE POPPED!" and s["lines"] == ["A"], s
    st.apply({"id": "a", "type": "pop", "map": "A", "expires": 55}, 30)  # resent
    assert st.screen(30)["title"] == "QUEUE POPPED!"
    assert st.screen(30)["big"] == "0:55"
    st.apply({"type": "test", "map": "T"}, 31)
    assert st.screen(32)["lines"] == ["A"], "a test must not hide a pop"
    for i in range(20):
        st.apply({"id": str(i), "type": "pop"}, 40)
    assert len(st.pops) == 5


def test_odd_values():
    for value in (90000, 10 ** 12, float("inf"), "abc", None, [], {}):
        st = PopState()
        st.apply({"type": "pop", "expires": value, "waited": value}, 0)
        s = st.screen(0)
        assert s["big"] == "1:30" and len(s["foot"]) <= 18, (value, s)


def test_accents():
    st = PopState()
    st.apply({"type": "pop", "map": "Zo\xeb's F\xf8rt \u4e2d", "expires": 9}, 0)
    assert st.screen(0)["lines"] == ["Zoe's Fort ?"], st.screen(0)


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


class _FakeFrame:
    """Records text and rectangles; a glyph is a solid 8x8 block."""

    def __init__(self, *a):
        self.calls = []

    def fill(self, v):
        self.calls = []

    def text(self, s, x, y, c):
        self.calls.append(("text", s, x, y, len(s) * 8, 8))

    def fill_rect(self, x, y, w, h, c):
        self.calls.append(("rect", "", x, y, w, h))

    def pixel(self, x, y):
        return 1


class _FakeSSD1306(_FakeFrame):
    def __init__(self, w, h, i2c, addr):
        super().__init__()
        self.levels = []
        self.shows = 0

    def configure(self, contrast):
        self.levels.append(contrast)

    def poweroff(self):
        self.levels.append("off")

    def show(self):
        self.shows += 1


class _Ticks:
    ms = 0


def _display(scan):
    time.ticks_ms = lambda: _Ticks.ms
    time.ticks_diff = lambda a, b: a - b
    machine = types.ModuleType("machine")
    machine.Pin = _FakePin
    machine.I2C = _FakeI2C
    sys.modules["machine"] = machine
    ssd = types.ModuleType("lib.ssd1306")
    ssd.SSD1306_I2C = _FakeSSD1306
    sys.modules["lib.ssd1306"] = ssd
    fb = types.ModuleType("framebuf")
    fb.FrameBuffer, fb.MONO_VLSB = _FakeFrame, 0
    sys.modules["framebuf"] = fb
    _FakeI2C.scan_result = scan
    return importlib.import_module("lib.display").Display()


def test_display_skips_unchanged_screens():
    d = _display([0x3C])
    assert d.ok, "display should init against the fake bus"
    d.show(["BG Notifier", "starting..."])
    d.show(["BG Notifier", "starting..."])
    assert d.buf.shows == 1


def test_display_layout_respects_the_colour_split():
    d = _display([0x3C])
    screens = [["BG Notifier", "WiFi: joining", "x" * 16]]
    for kind in ("pop", "test"):
        for name in ("Warsong Gulch", "Darkspear Islands", "x" * 18,
                     "The Battle for Gilneas City"):
            st = PopState()
            st.apply({"type": kind, "map": name, "char": "Flano Wren",
                      "waited": 754, "expires": 5}, 0)
            screens += [st.screen(t) for t in range(9)]
    st = PopState()
    screens += [st.screen(m * 60, "192.168.100.200") for m in range(4)]
    for i in range(3):
        st.apply({"id": i, "type": "pop", "map": "x" * 18, "waited": 10 ** 9}, 0)
    screens += [st.screen(0), st.screen(1)]
    for s in screens:
        d.show(s)
        assert d.last is not None, s
        assert d.buf.calls, s
        for call in d.buf.calls:
            _, _, x, y, w, h = call
            assert x >= 0 and y >= 0 and y + h <= 64, (s, call)
            # A tight glyph's blank last column may fall off the edge.
            assert x + w <= 129, (s, call)
            assert y + h <= 16 or y >= 16, (s, call)
        rows = sorted({(c[3], c[3] + c[5]) for c in d.buf.calls
                       if c[0] == "text"})
        for (_, end), (start, _) in zip(rows, rows[1:]):
            assert end <= start, ("lines overlap", s, rows)


def test_display_full_map_name_on_one_line():
    d = _display([0x3C])
    st = PopState()
    st.apply({"type": "pop", "map": "Darkspear Islands"}, 0)
    d.show(st.screen(0))
    row = [c[1] for c in d.buf.calls if c[0] == "text" and c[3] == 17]
    assert "".join(row) == "Darkspear Islands", row


def test_display_brightness():
    d = _display([0x3C])
    st = PopState()
    d.show(st.screen(0))
    d.show({"level": "off"})
    d.show({"level": "off"})
    st.apply({"type": "pop"}, 0)
    d.show(st.screen(0))
    d.show(st.screen(1))  # settings are sent again with every redraw
    assert d.buf.levels == [0x10, "off", 0xFF, 0xFF], d.buf.levels


def test_display_found_later():
    d = _display([])
    assert not d.ok
    d.show(["anything"])  # must not raise
    _FakeI2C.scan_result = [0x3D]
    d.show(["too soon"])
    assert not d.ok
    _Ticks.ms += 5000
    d.show(["now"])
    assert d.ok and d.buf.shows == 1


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
    for name, fn in list(globals().items()):
        if name.startswith("test_"):
            fn()
    print("pico host tests OK")
