# SSD1306 OLED wrapper: same tolerant pattern as BabyScout -- a
# missing/broken display must never affect the app (every call a
# no-op when ok is False).
#
# Wiring (4-pin I2C SSD1306 module):
#   GND -> GND, VCC -> 3V3(OUT), SDA -> GP14, SCL -> GP15
# GP14/GP15 is mandatory on this build: I2C1 only accepts fixed
# (sda, scl) pin pairs, and (14, 15) is the free one.

from machine import I2C, Pin

DISPLAY_SDA_PIN = 14
DISPLAY_SCL_PIN = 15
DISPLAY_WIDTH = 128
DISPLAY_HEIGHT = 64
DISPLAY_ADDRS = (0x3C, 0x3D)
DISPLAY_CONTRAST = 0x7F  # ~50%: the panel dims after ~1000h at max
LINE_CHARS = DISPLAY_WIDTH // 8  # 8px font -> 16 chars per line
LINE_H = 11                      # px per line (6 lines fit 64px)
MAX_LINES = 6


class Display:
    def __init__(self):
        self.buf = None
        self.ok = False
        self.last = None
        self.broken = False
        try:
            from lib.ssd1306 import SSD1306_I2C
            i2c = None
            for constructor in (
                lambda: I2C(1, sda=Pin(DISPLAY_SDA_PIN),
                            scl=Pin(DISPLAY_SCL_PIN), baudrate=400000),
                lambda: I2C(1, 400000, sda=Pin(DISPLAY_SDA_PIN),
                            scl=Pin(DISPLAY_SCL_PIN)),
            ):
                try:
                    i2c = constructor()
                    break
                except (TypeError, ValueError):
                    continue
            if i2c is None:
                raise RuntimeError("I2C constructor not supported")
            found = i2c.scan()
            addr = None
            for candidate in DISPLAY_ADDRS:
                if candidate in found:
                    addr = candidate
                    break
            if addr is None:
                return  # no display fitted: stay a silent no-op
            self.buf = SSD1306_I2C(DISPLAY_WIDTH, DISPLAY_HEIGHT, i2c, addr)
            self.ok = True
            try:
                self.buf.contrast(DISPLAY_CONTRAST)
            except Exception:
                pass  # contrast is a nicety, never fatal
        except Exception:
            self.buf = None
            self.ok = False

    def show(self, lines):
        """Draw up to 6 lines; skips the I2C transfer when unchanged.
        Never raises."""
        if not self.ok or self.buf is None:
            return
        try:
            capped = tuple(str(l)[:LINE_CHARS] for l in list(lines)[:MAX_LINES])
            if capped == self.last:
                return
            if self.broken:  # the panel may have lost its settings
                self.buf.init_display()
                self.buf.contrast(DISPLAY_CONTRAST)
                self.broken = False
            self.buf.fill(0)
            for i, line in enumerate(capped):
                if line:
                    self.buf.text(line, 0, i * LINE_H, 1)
            self.buf.show()
            self.last = capped
        except Exception:
            # Try again on the next call: one I2C glitch must not
            # leave an old pop on screen until the next reboot.
            self.broken = True
            self.last = None
