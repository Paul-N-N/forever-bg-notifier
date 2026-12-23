# Pop display state machine (pure logic, host-testable).
# Times are seconds from any monotonic clock (main.py's Clock on the
# Pico, fakes in tests).

DEFAULT_EXPIRES = 90   # seconds to accept, when the payload has none
TEST_HOLD = 10         # seconds a test screen stays up
EXPIRED_HOLD = 10      # extra seconds the expired pop stays on screen
LINE_CHARS = 16        # 128px panel / 8px font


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
    """Idle -> pop/test (on payload) -> idle (after hold)."""

    def __init__(self):
        self.mode = "idle"  # idle | pop | test
        self.map = ""
        self.char = ""
        self.waited = 0
        self.deadline = 0.0
        self.clear_at = 0.0

    def apply(self, payload, now):
        if not isinstance(payload, dict):
            payload = {}
        self.map = str(payload.get("map") or "Battleground")
        self.char = str(payload.get("char") or "")
        try:
            self.waited = int(payload.get("waited") or 0)
        except (TypeError, ValueError, OverflowError):
            self.waited = 0
        if payload.get("type") == "test":
            self.mode = "test"
            self.deadline = now + TEST_HOLD
            self.clear_at = self.deadline
        else:
            try:
                # 0 means already expired; only a missing or unusable
                # value gets the default.
                expires = max(0, int(payload.get("expires")))
            except (TypeError, ValueError, OverflowError):
                expires = DEFAULT_EXPIRES
            self.mode = "pop"
            self.deadline = now + expires
            self.clear_at = self.deadline + EXPIRED_HOLD

    def tick(self, now):
        if self.mode != "idle" and now >= self.clear_at:
            self.mode = "idle"
            self.map = ""
            self.char = ""
            self.waited = 0

    def lines(self, now, ip="", wifi_ok=True):
        """Screen lines (max 6, each <=16 chars) for the given time."""
        self.tick(now)
        if self.mode == "test":
            out = ["TEST PING"]
            out += wrap_words(self.map)
            if self.char:
                out.append(self.char[:LINE_CHARS])
            return out[:6]
        if self.mode == "pop":
            remaining = int(self.deadline - now)
            if remaining < 0:
                remaining = 0
            out = ["QUEUE POPPED!"]
            out += wrap_words(self.map)
            out.append("Waited " + fmt_duration(self.waited))
            out.append("Accept in " + fmt_duration(remaining)
                       if remaining > 0 else "Expired!")
            if self.char:
                out.append(self.char[:LINE_CHARS])
            return out[:6]
        return ["BG queue: waiting",
                "WiFi OK" if wifi_ok else "WiFi down",
                str(ip or "no IP")[:LINE_CHARS]]
