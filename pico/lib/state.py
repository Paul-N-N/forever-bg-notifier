# Pop display state machine (pure logic, host-testable).
# Times are seconds from any monotonic clock (main.py's Clock on the
# Pico, fakes in tests).

DEFAULT_EXPIRES = 90   # seconds to accept, when the payload has none
MAX_EXPIRES = 600      # anything longer is not a real accept window
MAX_WAITED = 359999    # 99 h, keeps the text on one line
MAX_POPS = 5
CONTACT_HOLD = 75      # PC counts as connected this long after a request
SLEEP_AFTER = 600      # turn the panel off after this long without the PC
TEST_HOLD = 10         # seconds a test screen stays up
EXPIRED_HOLD = 10      # extra seconds the expired pop stays on screen
LINE_CHARS = 16        # 128px panel / 8px font
TIGHT_CHARS = 18       # the same font drawn 7px apart
FOOT_SECONDS = 3       # how long waited time / character each stay up


_PLAIN = {}
for _base, _marked in (
        ("A", "\xc0\xc1\xc2\xc3\xc4\xc5"), ("C", "\xc7"),
        ("E", "\xc8\xc9\xca\xcb"), ("I", "\xcc\xcd\xce\xcf"), ("N", "\xd1"),
        ("O", "\xd2\xd3\xd4\xd5\xd6\xd8"), ("U", "\xd9\xda\xdb\xdc"),
        ("Y", "\xdd"), ("a", "\xe0\xe1\xe2\xe3\xe4\xe5"), ("c", "\xe7"),
        ("e", "\xe8\xe9\xea\xeb"), ("i", "\xec\xed\xee\xef"), ("n", "\xf1"),
        ("o", "\xf2\xf3\xf4\xf5\xf6\xf8"), ("u", "\xf9\xfa\xfb\xfc"),
        ("y", "\xfd\xff"), ("ss", "\xdf"), ("AE", "\xc6"), ("ae", "\xe6"),
        ("OE", "\u0152"), ("oe", "\u0153"), ("'", "\u2018\u2019")):
    for _ch in _marked:
        _PLAIN[_ch] = _base


def plain(text):
    """Text the panel's ASCII-only font can draw."""
    return "".join(ch if " " <= ch <= "~" else _PLAIN.get(ch, "?")
                   for ch in str(text or ""))


def _number(value, default):
    try:
        return int(value)
    except (TypeError, ValueError, OverflowError):
        return default


def fmt_duration(seconds):
    try:
        s = int(seconds)
    except (TypeError, ValueError):
        s = 0
    if s < 0:
        s = 0
    return "%d:%02d" % (s // 60, s % 60)


def wrap_words(text, width=LINE_CHARS, max_lines=2):
    """Word-wrap to at most max_lines lines of width chars."""
    words = str(text or "").split()
    lines = []
    cur = ""
    for w in words:
        while len(w) > width:
            if cur:
                lines.append(cur)
                cur = ""
            lines.append(w[:width])
            w = w[width:]
            if len(lines) >= max_lines:
                break
        if len(lines) >= max_lines:
            break
        if not cur:
            cur = w
        elif len(cur) + 1 + len(w) <= width:
            cur += " " + w
        else:
            lines.append(cur)
            cur = w
    if len(lines) < max_lines and cur:
        lines.append(cur)
    if not lines:
        return [""]
    if len(lines) > max_lines:
        lines = lines[:max_lines]
    # Mark truncation on the last line when more text remained.
    total = " ".join(words)
    if " ".join(lines) != total and lines:
        lines[-1] = lines[-1][:max(0, width - 2)] + ".."
    return lines


class PopState:
    """Open pops, the last test ping and when the PC was last heard."""

    def __init__(self):
        self.pops = []
        self.test = None      # (map, char, shown until)
        self.contact = None   # last request with the right token
        self.awake = None     # start of the time without the PC

    def heard(self, now):
        self.contact = self.awake = now

    def apply(self, payload, now):
        self.heard(now)
        name = plain(payload.get("map")) or "Battleground"
        char = plain(payload.get("char"))
        if payload.get("type") == "test":
            self.test = (name, char, now + TEST_HOLD)
            return
        # 0 means already expired; only a missing or unusable value
        # gets the default.
        expires = max(0, _number(payload.get("expires"), DEFAULT_EXPIRES))
        if expires > MAX_EXPIRES:
            expires = DEFAULT_EXPIRES
        pop = {"key": payload.get("id") or (name, char),
               "map": name, "char": char,
               "waited": min(MAX_WAITED,
                             max(0, _number(payload.get("waited"), 0))),
               "deadline": now + expires}
        self.pops = [p for p in self.pops if p["key"] != pop["key"]]
        self.pops = self.pops[-(MAX_POPS - 1):] + [pop]

    def tick(self, now):
        self.pops = [p for p in self.pops
                     if now < p["deadline"] + EXPIRED_HOLD]
        if self.test and now >= self.test[2]:
            self.test = None
        if self.awake is None or self.pops:
            self.awake = now

    def busy(self, now):
        """True while there is a pop or test on screen."""
        self.tick(now)
        return bool(self.pops or self.test)

    def screen(self, now, ip="", wifi_ok=True):
        """What to draw at the given time (see Display.show)."""
        self.tick(now)
        still_open = [p for p in self.pops if p["deadline"] > now]
        if self.test and not still_open:
            body = wrap_words(self.test[0])
            if self.test[1]:
                body.append(self.test[1][:LINE_CHARS])
            return {"title": "TEST PING", "lines": body, "level": "bright"}
        if self.pops:
            if still_open:
                pop = min(still_open, key=lambda p: p["deadline"])
            else:
                pop = max(self.pops, key=lambda p: p["deadline"])
            return self._pop_screen(pop, len(still_open), now)
        if now - self.awake >= SLEEP_AFTER:
            return {"level": "off"}
        if not wifi_ok:
            ready = "Not ready"
        elif self.contact is None or now - self.contact > CONTACT_HOLD:
            ready = "PC not connected"
        else:
            ready = "Ready for pops"
        return {"title": "BG Notifier",
                "lines": [ready, "WiFi OK" if wifi_ok else "WiFi down",
                          str(ip or "no IP")[:LINE_CHARS]],
                "shift": (int(now) // 60) % 4,
                "level": "dim"}

    def _pop_screen(self, pop, count, now):
        remaining = max(0, int(pop["deadline"] - now))
        name = pop["map"]
        body = [name] if len(name) <= TIGHT_CHARS else wrap_words(name)
        foot = "Waited " + fmt_duration(pop["waited"])
        if pop["char"] and (int(now) // FOOT_SECONDS) % 2:
            foot = pop["char"][:TIGHT_CHARS]
        return {"title": ("%d QUEUES POPPED!" % count if count > 1
                          else "QUEUE POPPED!"),
                "bar": int(now) % 2 == 0,
                "lines": body,
                "big": fmt_duration(remaining) if remaining else "Time up!",
                "foot": foot if len(body) == 1 else "",
                "level": "bright"}
