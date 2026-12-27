# SSD1306 OLED wrapper: a missing/broken display must never affect the
# app, so nothing here raises.
#
# Wiring (4-pin I2C SSD1306 module):
#   GND -> GND, VCC -> 3V3(OUT), SDA -> GP14, SCL -> GP15
#
# Layout is made for two-colour panels: the top 16 pixel rows are yellow
# and the rest blue, so the title stays inside the first 16 rows and
# everything else starts at row 16.

import time

from machine import I2C, Pin

DISPLAY_SDA_PIN = 14
DISPLAY_SCL_PIN = 15
DISPLAY_WIDTH = 128
DISPLAY_HEIGHT = 64
DISPLAY_ADDRS = (0x3C, 0x3D)
LEVELS = {"dim": 0x10, "normal": 0x7F, "bright": 0xFF}
RETRY_MS = 5000         # between looks for a missing panel
FONT = 8
BAND_H = 16             # yellow rows
BODY_ROWS = (16, 26, 36, 46, 56)
FOOT_Y = 56


def _pitch(text):
    """Pixels per character: 8, or 7 to squeeze in up to 18."""
    return FONT if len(text) * FONT <= DISPLAY_WIDTH else FONT - 1


class Display:
    def __init__(self):
        self.i2c = None
        self.buf = None
        self.ok = False
        self.last = None
        self.level = None
        self.broken = False
        self.probed = None    # ticks_ms of the last look for a panel
        self.reported = None  # last scan result logged
        self._probe()

    def _probe(self):
        self.probed = time.ticks_ms()
        try:
            from lib.ssd1306 import SSD1306_I2C
            if self.i2c is None:
                self.i2c = I2C(1, sda=Pin(DISPLAY_SDA_PIN),
                               scl=Pin(DISPLAY_SCL_PIN), freq=400000)
            found = self.i2c.scan()
            addr = None
            for candidate in DISPLAY_ADDRS:
                if candidate in found:
                    addr = candidate
                    break
            self._report("OLED: %s (I2C devices: %s)" % (
                "found at " + hex(addr) if addr else "not found",
                ", ".join(hex(a) for a in found[:8]) or "none"))
            if addr is None:
                return
            self.buf = SSD1306_I2C(DISPLAY_WIDTH, DISPLAY_HEIGHT,
                                   self.i2c, addr)
            self.ok = True
        except Exception as e:
            self._report("OLED: error %s" % (e,))
            self.buf = None
            self.ok = False

    def _report(self, message):
        if message != self.reported:  # not every 5 s
            self.reported = message
            print(message)

    def show(self, screen):
        """Draw a screen; skips the I2C transfer when unchanged.

        screen is a dict: title, lines, and optionally bar (title in
        an inverted bar), big (large text), foot, shift (0-3, moves the
        text against burn-in) and level (a LEVELS key). A plain list
        means [title, line, line...].
        """
        if not isinstance(screen, dict):
            screen = {"title": screen[0] if screen else "",
                      "lines": list(screen[1:])}
        if not self.ok:
            if time.ticks_diff(time.ticks_ms(), self.probed) < RETRY_MS:
                return
            self._probe()
            if not self.ok:
                return
        if screen == self.last:
            return
        try:
            if self.broken:  # the panel may have lost its settings
                self.buf.init_display()
                self.level = None
                self.broken = False
            level = LEVELS[screen.get("level") or "normal"]
            if level != self.level:
                self.buf.contrast(level)
                self.level = level
            self._draw(screen)
            self.buf.show()
            self.last = screen
        except Exception:
            # Try again on the next call: one I2C glitch must not
            # leave an old pop on screen until the next reboot.
            self.broken = True
            self.last = None

    def _draw(self, screen):
        buf = self.buf
        buf.fill(0)
        shift = screen.get("shift") or 0
        title = str(screen.get("title") or "")
        bar = screen.get("bar")
        if bar:
            buf.fill_rect(0, 0, DISPLAY_WIDTH, BAND_H, 1)
        if "bar" in screen:
            self._text(title, None, 4, 0 if bar else 1)
        else:
            self._text(title, shift, 1 + shift * 2)
        big = screen.get("big")
        lines = screen.get("lines") or []
        if big:
            for i, line in enumerate(lines[:2]):
                self._text(line, None, 17 + i * 9)
            # 3x digits; the word "Expired!" only fits at 2x.
            scale = 3 if len(big) * FONT * 3 <= DISPLAY_WIDTH else 2
            top = 37 if len(lines) > 1 else 29
            self._big(big, top + (3 - scale) * 4, scale)
            self._text(screen.get("foot") or "", None, FOOT_Y)
        else:
            for y, line in zip(BODY_ROWS, lines):
                self._text(line, shift, y + shift * 2)

    def _text(self, text, x, y, color=1):
        """One line of text; x=None centres it."""
        text = str(text)[:DISPLAY_WIDTH // (FONT - 1)]
        pitch = _pitch(text)
        room = DISPLAY_WIDTH - len(text) * pitch
        x = room // 2 if x is None else min(x, room)
        if pitch == FONT:
            self.buf.text(text, x, y, color)
        else:
            for i, ch in enumerate(text):
                self.buf.text(ch, x + i * pitch, y, color)

    def _big(self, text, y, scale):
        """Centred text with every font pixel drawn scale x scale."""
        import framebuf
        glyph = framebuf.FrameBuffer(bytearray(FONT), FONT, FONT,
                                     framebuf.MONO_VLSB)
        x = (DISPLAY_WIDTH - len(text) * FONT * scale) // 2
        for ch in text:
            glyph.fill(0)
            glyph.text(ch, 0, 0, 1)
            for gx in range(FONT):
                for gy in range(FONT):
                    if glyph.pixel(gx, gy):
                        self.buf.fill_rect(x + gx * scale, y + gy * scale,
                                           scale, scale, 1)
            x += FONT * scale
