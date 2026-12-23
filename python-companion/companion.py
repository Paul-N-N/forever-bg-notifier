#!/usr/bin/env python3
"""Forever BG Notifier companion.

Watches the WoW Forever Screenshots folder for signal screenshots taken
by the ForeverBGNotifier addon (a black/white strip encoded in the top
rows), decodes them, posts a Discord webhook message @mentioning you,
and deletes the signal file. Your own screenshots are never touched:
only files with a valid ForeverBGNotifier grid are decoded/deleted.

Runs on Windows (native Python) or in WSL against the Windows install.

Usage:
  python companion.py                 # watch forever
  python companion.py --test-discord  # send one test ping and exit
  python companion.py --self-test     # encode->render->decode a fixture
  python companion.py --once          # one scan pass and exit
"""

import argparse
import json
import os
import re
import statistics
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

# ---------------------------------------------------------------- grid codec
# Mirrors Core.lua: 4px blocks, row 0 = sync(16) + header(9 bytes):
#   version<<4|flags, cols>>8, cols, dataRows, len>>8, len, crc16>>8, crc16
# then header CRC8. Payload bits follow MSB-first, row-major.

SYNC = [1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 1, 0, 0, 1, 1]
VERSION = 1
MIN_COLS, MAX_COLS = 256, 1200
MAX_ROWS, MAX_PAYLOAD = 32, 512
HEADER_LEN = 8  # bytes before the header CRC


def _now():
    return time.strftime("%H:%M:%S")


def warn(msg):
    print(f"[{_now()}] [warn] {msg}", file=sys.stderr)


def error(msg):
    print(f"[{_now()}] [error] {msg}", file=sys.stderr)


def crc16(data: bytes) -> int:
    crc = 0xFFFF
    for b in data:
        crc ^= b << 8
        for _ in range(8):
            crc = ((crc << 1) ^ 0x1021) & 0xFFFF if crc & 0x8000 else (crc << 1) & 0xFFFF
    return crc


def crc8(data: bytes) -> int:
    crc = 0
    for b in data:
        crc ^= b
        for _ in range(8):
            crc = ((crc << 1) ^ 0x07) & 0xFF if crc & 0x80 else (crc << 1) & 0xFF
    return crc


def _bits_of(data: bytes):
    bits = []
    for b in data:
        for i in range(7, -1, -1):
            bits.append((b >> i) & 1)
    return bits


def encode_rows(payload: bytes, cols: int = 960, flags: int = 0):
    if len(payload) > MAX_PAYLOAD:
        raise ValueError("payload too long")
    if not (MIN_COLS <= cols <= MAX_COLS):
        raise ValueError("cols out of range")
    data_rows = max(1, -(-len(payload) * 8 // cols))
    pc = crc16(payload)
    header = bytes([
        (VERSION << 4) | (flags & 0x0F),
        (cols >> 8) & 0xFF, cols & 0xFF,
        data_rows,
        (len(payload) >> 8) & 0xFF, len(payload) & 0xFF,
        (pc >> 8) & 0xFF, pc & 0xFF,
    ])
    row0 = list(SYNC) + _bits_of(header) + _bits_of(bytes([crc8(header)]))
    row0 += [0] * (cols - len(row0))
    data = _bits_of(payload)
    data += [0] * (data_rows * cols - len(data))
    rows = [row0[:cols]]
    for r in range(data_rows):
        rows.append(data[r * cols:(r + 1) * cols])
    return rows


def render_tga(rows, path: Path, block: int = 2) -> None:
    """Render rows as an uncompressed truecolor TGA (bottom-up)."""
    height_blocks = len(rows) + 1
    width_blocks = len(rows[0]) + 1
    w, h = width_blocks * block, height_blocks * block
    header = bytes([
        0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0,
        w & 0xFF, (w >> 8) & 0xFF, h & 0xFF, (h >> 8) & 0xFF,
        24, 0,
    ])
    black = b"\x00\x00\x00"
    white = b"\xff\xff\xff"
    out = [header]
    for y in range(h - 1, -1, -1):
        r = y // block
        row = rows[r] if r < len(rows) else []
        line = bytearray()
        for x in range(w):
            c = x // block
            line += white if c < len(row) and row[c] else black
        out.append(bytes(line))
    path.write_bytes(b"".join(out))


# ---------------------------------------------------------------- image loading

class GrayImage:
    """Top-left grayscale crop with fast random access."""

    def __init__(self, width, height, stride, data: bytes):
        self.width = width
        self.height = height
        self.stride = stride
        self.data = data

    def get(self, x, y) -> int:
        if 0 <= x < self.stride and 0 <= y < (len(self.data) // self.stride if self.stride else 0):
            return self.data[y * self.stride + x]
        return 0


# Full width: at 4px blocks a 4K strip is ~3840px wide; rows are thin,
# so only the top 512 rows are kept.
CROP_W, CROP_H = 8192, 512


def _load_with_pillow(path: Path):
    from PIL import Image  # optional accelerator

    with Image.open(path) as img:
        w, h = img.size
        crop = img.crop((0, 0, min(w, CROP_W), min(h, CROP_H))).convert("L")
        data = crop.tobytes()
        return GrayImage(w, h, crop.width, data)


def _decode_tga_stdlib(path: Path):
    raw = path.read_bytes()
    if len(raw) < 18:
        return None
    idlen, cmap_type, img_type = raw[0], raw[1], raw[2]
    if cmap_type != 0 or img_type not in (2, 10):
        return None
    width = raw[12] | (raw[13] << 8)
    height = raw[14] | (raw[15] << 8)
    depth = raw[16]
    descriptor = raw[17]
    if depth not in (24, 32) or width == 0 or height == 0:
        return None
    bpp = depth // 8
    offset = 18 + idlen
    top_origin = bool(descriptor & 0x20)
    right_origin = bool(descriptor & 0x10)
    crop_w = min(width, CROP_W)
    crop_h = min(height, CROP_H)
    data = bytearray(crop_w * crop_h)

    def to_gray(px, i):
        b, g, r = px[i], px[i + 1], px[i + 2]
        return (299 * r + 587 * g + 114 * b) // 1000

    if img_type == 2:  # uncompressed
        stride = width * bpp
        for stored_row in range(height):
            y = stored_row if top_origin else height - 1 - stored_row
            if y >= crop_h:
                continue
            base = offset + stored_row * stride
            for x in range(crop_w):
                sx = width - 1 - x if right_origin else x
                data[y * crop_w + x] = to_gray(raw, base + sx * bpp)
    else:  # RLE (type 10)
        pos = offset
        idx = 0
        total = width * height
        while idx < total and pos + bpp <= len(raw) + bpp:
            if pos >= len(raw):
                break
            packet = raw[pos]
            pos += 1
            count = (packet & 0x7F) + 1
            if packet & 0x80:  # run packet
                px = raw[pos:pos + bpp]
                pos += bpp
                if len(px) < bpp:
                    break
                for _ in range(count):
                    _tga_put(data, idx, width, height, top_origin, right_origin,
                             crop_w, crop_h, to_gray(px, 0))
                    idx += 1
            else:  # raw packet
                for _ in range(count):
                    if pos + bpp > len(raw):
                        break
                    _tga_put(data, idx, width, height, top_origin, right_origin,
                             crop_w, crop_h, to_gray(raw, pos))
                    pos += bpp
                    idx += 1
    return GrayImage(width, height, crop_w, bytes(data))


def _tga_put(data, idx, width, height, top, right, crop_w, crop_h, gray):
    x = idx % width
    stored_row = idx // width
    y = stored_row if top else height - 1 - stored_row
    if right:
        x = width - 1 - x
    if 0 <= x < crop_w and 0 <= y < crop_h:
        data[y * crop_w + x] = gray


def load_gray(path: Path):
    try:
        return _load_with_pillow(path)
    except ImportError:
        pass
    except Exception:
        pass  # fall through to the stdlib TGA decoder (jpg/png need Pillow)
    if path.suffix.lower() == ".tga":
        return _decode_tga_stdlib(path)
    return None


# ---------------------------------------------------------------- grid decoding

def _sync_score(img: GrayImage, x0, y0, b) -> int:
    """How many of the 16 sync blocks match, sampling block centres."""
    score = 0
    cy = int(y0 + 0.5 * b)
    for c, want in enumerate(SYNC):
        cx = int(x0 + (c + 0.5) * b)
        if (1 if img.get(cx, cy) >= 128 else 0) == want:
            score += 1
    return score


def _estimate_block(img: GrayImage):
    """Rough block width from run lengths in the first rows.

    The sync pattern starts with alternating blocks, so early runs are
    ~one block wide. Used only to order decode candidates.
    """
    estimates = []
    for y in range(0, 4):
        runs = []
        prev = None
        run = 0
        for x in range(min(img.width, 512)):
            v = 1 if img.get(x, y) >= 128 else 0
            if prev is None:
                prev, run = v, 1
            elif v == prev:
                run += 1
            else:
                runs.append(run)
                prev, run = v, 1
                if len(runs) >= 10:
                    break
        # First run may be a partial block if the grid is offset.
        vals = runs[1:9] if len(runs) > 3 else runs[:8]
        if vals:
            estimates.append(statistics.median(vals))
    return statistics.median(estimates) if estimates else None


def _try_grid(img: GrayImage, x0, y0, b):
    side = max(1, int(round(b / 2)))

    def bit(r, c):
        cx = x0 + (c + 0.5) * b
        cy = y0 + (r + 0.5) * b
        half = side / 2
        sx, sy = int(cx - half + 0.5), int(cy - half + 0.5)
        vals = [img.get(x, y) for y in range(sy, sy + side) for x in range(sx, sx + side)]
        if not vals:
            return None
        return 1 if statistics.mean(vals) >= 128 else 0

    # Cheap centre-sample sync screen first (the mean above is only
    # worth paying once the geometry looks right).
    for c, want in enumerate(SYNC):
        cx = int(x0 + (c + 0.5) * b)
        cy = int(y0 + 0.5 * b)
        if (1 if img.get(cx, cy) >= 128 else 0) != want:
            return None

    def read_bytes(first_row, start, n, cols):
        out = bytearray(n)
        for i in range(n * 8):
            pos = start + i
            v = bit(first_row + pos // cols, pos % cols)
            if v is None:
                return None
            out[i // 8] |= v << (7 - i % 8)
        return bytes(out)

    h = read_bytes(0, len(SYNC), HEADER_LEN + 1, MAX_COLS)
    if h is None or crc8(h[:HEADER_LEN]) != h[HEADER_LEN] or h[0] >> 4 != VERSION:
        return None
    cols = (h[1] << 8) | h[2]
    rows = h[3]
    n = (h[4] << 8) | h[5]
    if not (MIN_COLS <= cols <= MAX_COLS) or not (1 <= rows <= MAX_ROWS):
        return None
    if n > MAX_PAYLOAD or n > rows * cols // 8:
        return None
    payload = read_bytes(1, 0, n, cols)
    if payload is None or crc16(payload) != ((h[6] << 8) | h[7]):
        return None
    return payload


def _decode_rle(img: GrayImage, dx, dy, b):
    """Decode by following each row's black/white runs.

    Fixed-grid sampling drifts when the true block size is fractional
    (e.g. grid built for 4K, screenshot taken on a 1440p window):
    over ~1000 columns even a 0.01px pitch error walks off the blocks.
    Run lengths are measured from the pixels themselves, so errors
    don't accumulate -- each run is rounded to a whole number of
    blocks independently.
    """
    def row_bits(r, max_blocks):
        y_lo = int(dy + r * b + 0.25 * b)
        y_hi = int(dy + (r + 1) * b - 0.25 * b)
        if y_hi <= y_lo:
            ys = [int(dy + (r + 0.5) * b)]
        else:
            ys = list(range(y_lo, y_hi))
        def val_at(xx):
            return 1 if statistics.mean(img.get(xx, yy) for yy in ys) >= 128 else 0

        # Sample the row once, then walk its runs. Runs shorter than
        # 0.4 block are texture seams (1px dark columns at tile
        # boundaries on large renders), not blocks: rounding one to a
        # whole block shifts every following bit by one. Merge them
        # into the previous run (or the next, at row start).
        x0 = int(round(dx))
        x_limit = min(img.width, x0 + int(max_blocks * b * 1.4) + int(4 * b) + 16)
        runs = []  # [value, length_px]
        for x in range(x0, x_limit):
            v = val_at(x)
            if runs and runs[-1][0] == v:
                runs[-1][1] += 1
            else:
                runs.append([v, 1])
        i = 0
        while i < len(runs):
            if runs[i][1] < 0.4 * b and len(runs) > 1:
                if i > 0:
                    runs[i - 1][1] += runs[i][1]
                    del runs[i]
                else:
                    runs[1][1] += runs[0][1]
                    del runs[0]
                continue
            i += 1
        bits = []
        for v, length in runs:
            if len(bits) >= max_blocks:
                break
            k = max(1, int(round(length / b)))
            bits.extend([v] * min(k, max_blocks - len(bits)))
        return bits[:max_blocks]

    def bits_to_bytes(bits):
        out = bytearray(len(bits) // 8)
        for i, v in enumerate(bits[:len(out) * 8]):
            out[i // 8] |= v << (7 - i % 8)
        return bytes(out)

    row0 = row_bits(0, MAX_COLS)
    if len(row0) < len(SYNC) + (HEADER_LEN + 1) * 8:
        return None
    if row0[:len(SYNC)] != SYNC:
        return None
    h = bits_to_bytes(row0[len(SYNC):len(SYNC) + (HEADER_LEN + 1) * 8])
    if len(h) < HEADER_LEN + 1 or crc8(h[:HEADER_LEN]) != h[HEADER_LEN] \
            or h[0] >> 4 != VERSION:
        return None
    cols = (h[1] << 8) | h[2]
    rows = h[3]
    n = (h[4] << 8) | h[5]
    if not (MIN_COLS <= cols <= MAX_COLS) or not (1 <= rows <= MAX_ROWS):
        return None
    if n > MAX_PAYLOAD or n > rows * cols // 8:
        return None
    bits = []
    for r in range(1, rows + 1):
        bits.extend(row_bits(r, cols))
    if len(bits) < n * 8:
        return None
    payload = bits_to_bytes(bits[:n * 8])
    if crc16(payload) != ((h[6] << 8) | h[7]):
        return None
    return payload


def decode_signal_diag(img: GrayImage):
    """Decode a signal; also return the best sync diagnostics found.

    Returns (payload_or_None, {"sync": best_score_0_to_16,
    "block": best_b, "offset": (dx, dy), "estimated_block": ...}).
    A high sync score with no payload means a real signal whose grid
    geometry/CRC failed -- worth logging, never silently skipping.
    """
    diag = {"sync": 0, "block": None, "offset": (0, 0), "estimated_block": None}
    if img is None:
        return None, diag
    est = _estimate_block(img)
    diag["estimated_block"] = est

    # Candidate block sizes: the sizes the addon draws, then a fine
    # sweep (0.8px..16px) for clients that scale the grid (window on a
    # different-sized monitor than the one the grid was built for,
    # render-scale < 100%, UI scaling, ...).
    sweep = []
    seen_b = set()
    for b in [4, 2, 3, 6, 8, 5, 1, 1.5, 12, 16] + [i / 20 for i in range(16, 321)]:
        kb = round(b, 3)
        if kb not in seen_b:
            seen_b.add(kb)
            sweep.append(kb)

    candidates = []
    for b in sweep:
        for dy in range(0, 7):
            for dx in range(0, 7):
                s = _sync_score(img, dx, dy, b)
                if s > diag["sync"]:
                    diag.update(sync=s, block=b, offset=(dx, dy))
                if s >= 15:
                    candidates.append((s, b, dx, dy))
    # Rank by score, then offset, then closeness to the estimated
    # pitch. The grid is anchored at the top-left corner, so offsets
    # near (0,0) are overwhelmingly likely; ranking by pitch alone
    # fills the try budget with alias pitches at wrong offsets
    # (e.g. a true 11.25px pitch at 4K scored 16/16 at offset (5,0)
    # with pitch 10.6, and the exact candidate ranked past the
    # budget). Trying every pitch at (0,0) first reaches the true
    # pitch within a handful of attempts.
    if est is not None:
        candidates.sort(key=lambda t: (-t[0], t[2] + t[3], abs(t[1] - est), t[1]))
    else:
        candidates.sort(key=lambda t: (-t[0], t[2] + t[3], t[1]))
    if candidates and candidates[0][0] >= diag["sync"]:
        s, b, dx, dy = candidates[0]
        diag.update(sync=s, block=b, offset=(dx, dy))
    for _s, b, dx, dy in candidates[:400]:
        out = _try_grid(img, dx, dy, b)
        if out is not None:
            return out, diag
    # Fractional pitch: fixed-grid sampling drifts over a full-width
    # row; follow the runs instead (see _decode_rle).
    for _s, b, dx, dy in candidates[:40]:
        out = _decode_rle(img, dx, dy, b)
        if out is not None:
            return out, diag
    return None, diag


def decode_signal(img: GrayImage):
    payload, _diag = decode_signal_diag(img)
    return payload


# ---------------------------------------------------------------- Discord

_WEBHOOK_RE = re.compile(
    r"^https://(?:(?:canary|ptb)\.)?(?:discord|discordapp)\.com"
    r"/api/webhooks/(\d+)/([\w-]+)$")


def validate_webhook(url):
    """(ok, reason, webhook_id, token) -- format check only; reachability
    is proven by an actual test ping."""
    url = str(url or "").strip()
    if not url:
        return False, "not configured", None, None
    if any(c.isspace() for c in url):
        return False, "contains whitespace", None, None
    m = _WEBHOOK_RE.match(url)
    if not m:
        return (False,
                "expected https://discord.com/api/webhooks/<id>/<token>",
                None, None)
    if len(m.group(2)) < 20:
        return False, "token looks too short", m.group(1), m.group(2)
    return True, "format OK", m.group(1), m.group(2)


def obfuscate_webhook(url):
    """Safe-to-display form: webhook id + last 4 of the token only."""
    ok, _reason, wid, token = validate_webhook(url)
    if ok:
        return f"discord.com/api/webhooks/{wid}/••••{token[-4:]}"
    if wid and token:
        return f"discord.com/api/webhooks/{wid}/••••{token[-4:]} (malformed)"
    return "(not configured)" if not str(url or "").strip() else "(malformed webhook URL)"


def discord_config(cfg):
    """(webhook_url, mention_user_id) from config.json -- the sole
    source. The addon never sees the webhook (see Core.lua), so a
    signal payload can never override these values."""
    return (str(cfg.get("webhook_url", "") or ""),
            str(cfg.get("mention_user_id", "") or "").strip())


def _status_path(cfg):
    if cfg.get("_config_dir"):
        return Path(cfg["_config_dir"]) / "status.json"
    return Path(__file__).resolve().parent / "status.json"


def write_status(cfg, event, detail=""):
    url, uid = discord_config(cfg)
    ok, reason, _id, _tok = validate_webhook(url)
    data = {
        "updated_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "event": event,
        "detail": detail,
        "watching": cfg.get("_shots_dir", ""),
        "webhook": obfuscate_webhook(url),
        "webhook_valid_format": ok,
        "webhook_reason": reason,
        "mention_user_id_set": bool(uid and uid.isdigit()),
        "dry_run": bool(cfg.get("dry_run")),
        "pico_configured": bool(str(cfg.get("pico_url", "") or "").strip()),
        "pico_status": cfg.get("_pico_status", ""),
    }
    try:
        _status_path(cfg).write_text(json.dumps(data, indent=2), encoding="utf-8")
    except OSError:
        pass
    return data


def _fmt_duration(seconds):
    try:
        s = int(seconds)
    except (TypeError, ValueError):
        return None
    if s < 0:
        return None
    m, sec = divmod(s, 60)
    return f"{m}:{sec:02d}" if m else f"{sec}s"


def build_discord_body(payload: dict, mention_user_id: str, cfg=None):
    ptype = payload.get("type", "pop")
    char = payload.get("char") or "Your character"
    if ptype == "test":
        title = "ForeverBGNotifier test"
        desc = f"Signal received from {char}. Your queue-pop pings are wired up."
        fields = []
        if cfg is not None:
            url, uid = discord_config(cfg)
            ok, reason, _id, _tok = validate_webhook(url)
            fields.append({
                "name": "Webhook",
                "value": f"{obfuscate_webhook(url)} — "
                         f"{'format OK' if ok else 'WARNING: ' + reason}",
                "inline": False,
            })
            fields.append({
                "name": "Mention user",
                "value": uid if uid.isdigit() else
                         "WARNING: not set — phone push may not happen",
                "inline": True,
            })
            watching = cfg.get("_shots_dir", "")
            if watching:
                fields.append({"name": "Companion watching",
                               "value": str(watching)[:200], "inline": False})
    else:
        map_name = payload.get("map") or "Battleground"
        title = "Battleground queue popped!"
        desc = f"{char} — {map_name} is ready to enter."
        fields = [{"name": "Map", "value": str(map_name)[:200], "inline": True}]
        waited = _fmt_duration(payload.get("waited"))
        if waited:
            fields.append({"name": "Waited", "value": waited, "inline": True})
        expires = _fmt_duration(payload.get("expires"))
        if expires:
            fields.append({"name": "Accept within", "value": expires, "inline": True})
    embed = {
        "title": title,
        "description": desc[:400],
        "color": 0xE8A33D,
        "footer": {"text": "Forever BG Notifier"},
        "timestamp": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    }
    if fields:
        embed["fields"] = fields
    body = {"embeds": [embed]}
    uid = str(mention_user_id or "").strip()
    if uid.isdigit():
        body["content"] = f"<@{uid}>"
        # NB: "users" and parse:["users"] are mutually exclusive in the
        # Discord API (HTTP 400); listing users alone also blocks
        # @everyone/@here/role mentions from the webhook.
        body["allowed_mentions"] = {"users": [uid]}
    else:
        body["allowed_mentions"] = {"parse": []}
    return body


def send_discord(webhook_url, body, retries=4):
    data = json.dumps(body).encode("utf-8")
    delay = 1.0
    last_exc = None
    for attempt in range(retries):
        req = urllib.request.Request(
            webhook_url, data=data, method="POST",
            headers={
                "Content-Type": "application/json",
                "User-Agent": "ForeverBGNotifier-companion/1.0.0",
            },
        )
        try:
            with urllib.request.urlopen(req, timeout=10) as resp:
                if 200 <= resp.status < 300:
                    return True
                last_exc = f"HTTP {resp.status}"
        except urllib.error.HTTPError as e:
            detail = e.read()[:300].decode("utf-8", "replace") if e.fp else ""
            retry_after = e.headers.get("Retry-After") if e.headers else None
            last_exc = f"HTTP {e.code} {detail}"
            if e.code == 429 and retry_after:
                try:
                    delay = min(float(retry_after), 30.0)
                except ValueError:
                    pass
            elif e.code < 500:
                break
        except Exception as e:  # network hiccup: retry
            last_exc = str(e)
        if attempt < retries - 1:
            time.sleep(delay)
            delay = min(delay * 2, 30.0)
    error(f"Discord webhook failed after retries: {last_exc}")
    return False


def pico_payload(payload):
    """Subset of a signal sent to the Pico display."""
    return {k: payload[k] for k in
            ("type", "map", "char", "waited", "expires", "queueType")
            if k in (payload or {})}


def send_pico(cfg, payload, retries=2):
    """POST a pop to the Pico's LAN HTTP server (plain HTTP, no TLS --
    the Pico clone's WiFi stack can't do HTTPS; LAN only). Short
    retries; logs its own failure like send_discord."""
    url = str(cfg.get("pico_url", "") or "").strip()
    if not url:
        return False
    data = json.dumps(pico_payload(payload)).encode("utf-8")
    headers = {
        "Content-Type": "application/json",
        "User-Agent": "ForeverBGNotifier-companion/1.0.0",
    }
    tok = str(cfg.get("pico_token", "") or "").strip()
    if tok:
        headers["X-FBN-Token"] = tok
    last_exc = None
    for attempt in range(retries):
        req = urllib.request.Request(url, data=data, method="POST", headers=headers)
        try:
            with urllib.request.urlopen(req, timeout=5) as resp:
                if 200 <= resp.status < 300:
                    return True
                last_exc = f"HTTP {resp.status}"
                if resp.status < 500:
                    break
        except urllib.error.HTTPError as e:
            detail = e.read()[:300].decode("utf-8", "replace") if e.fp else ""
            last_exc = f"HTTP {e.code} {detail}"
            if e.code < 500:
                break
        except Exception as e:  # network hiccup: retry once
            last_exc = str(e)
        if attempt < retries - 1:
            time.sleep(0.5)
    error(f"Pico display post failed after retries: {last_exc}")
    return False


# ---------------------------------------------------------------- config

def find_screenshots_dir(cfg):
    explicit = cfg.get("screenshots_dir") or os.environ.get("SCREENSHOTS_DIR")
    candidates = []
    if explicit:
        candidates.append(os.path.expandvars(os.path.expanduser(str(explicit))))
    here = Path(__file__).resolve().parent
    candidates += [
        Path.home() / "Documents" / "World of Warcraft" / "_forever_" / "Screenshots",
        Path("/mnt/c/Program Files (x86)/World of Warcraft/_forever_/Screenshots"),
        Path("/mnt/c/Program Files/World of Warcraft/_forever_/Screenshots"),
        here.parent / "Screenshots",
    ]
    if os.name == "nt":
        userprofile = os.environ.get("USERPROFILE", "")
        prog = os.environ.get("ProgramFiles(x86)", r"C:\Program Files (x86)")
        programfiles = os.environ.get("ProgramFiles", r"C:\Program Files")
        candidates += [
            Path(prog) / "World of Warcraft" / "_forever_" / "Screenshots",
            Path(programfiles) / "World of Warcraft" / "_forever_" / "Screenshots",
            Path(userprofile) / "Documents" / "World of Warcraft" / "_forever_" / "Screenshots"
            if userprofile else Path("_nonexistent_"),
        ]
    for c in candidates:
        if c and Path(c).is_dir():
            return Path(c)
    return None


def load_config(path):
    cfg = {}
    if path and Path(path).is_file():
        cfg = json.loads(Path(path).read_text(encoding="utf-8"))
    if os.environ.get("DISCORD_WEBHOOK_URL"):
        cfg["webhook_url"] = os.environ["DISCORD_WEBHOOK_URL"]
    if os.environ.get("DISCORD_USER_ID"):
        cfg["mention_user_id"] = os.environ["DISCORD_USER_ID"]
    cfg.setdefault("poll_seconds", 1.0)
    cfg.setdefault("delete_after_post", True)
    cfg.setdefault("dry_run", False)
    return cfg


def default_config_path(cli_value):
    if cli_value:
        return Path(cli_value)
    env = os.environ.get("FBN_CONFIG")
    if env:
        return Path(env)
    return Path(__file__).resolve().parent / "config.json"


# ---------------------------------------------------------------- watcher

IMAGE_SUFFIXES = {".tga", ".jpg", ".jpeg", ".png"}


def _file_key(p: Path):
    try:
        st = p.stat()
        return (p.name, st.st_size, st.st_mtime_ns)
    except OSError:
        return None


def _wait_stable(p: Path, timeout=6.0):
    deadline = time.time() + timeout
    last = _file_key(p)
    stable_since = time.time()
    while time.time() < deadline:
        time.sleep(0.3)
        cur = _file_key(p)
        if cur is None:
            return None
        if cur != last:
            last = cur
            stable_since = time.time()
        elif time.time() - stable_since >= 0.6:
            return last
    return last


def scan_once(cfg, shots_dir: Path, seen: set, dry_run: bool):
    try:
        entries = sorted(
            (p for p in shots_dir.iterdir()
             if p.is_file() and p.suffix.lower() in IMAGE_SUFFIXES),
            key=lambda p: p.stat().st_mtime if p.exists() else 0,
        )
    except OSError as e:
        error(f"cannot list {shots_dir}: {e}")
        return
    for p in entries:
        key = _file_key(p)
        if key is None or key in seen:
            continue
        seen.add(key)
        final_key = _wait_stable(p)
        if final_key is None:
            continue
        if final_key != key:
            seen.add(final_key)
        img = None
        payload_bytes = None
        diag = None
        try:
            img = load_gray(p)
            if img:
                payload_bytes, diag = decode_signal_diag(img)
        except Exception as e:
            warn(f"{p.name}: could not decode ({e})")
        if not payload_bytes:
            if diag and diag["sync"] >= 14:
                warn(f"{p.name}: looks like a ForeverBGNotifier signal "
                     f"(sync {diag['sync']}/16 at block={diag['block']}px "
                     f"offset={diag['offset']}) but failed CRC/decode -- "
                     f"file kept.")
                cfg["_shots_dir"] = str(shots_dir)
                write_status(cfg, "decode_failed", p.name)
            continue  # not one of ours (e.g. your own screenshot): leave it
        try:
            payload = json.loads(payload_bytes.decode("utf-8", "replace"))
        except ValueError:
            warn(f"{p.name}: signal payload is not JSON, ignoring")
            continue
        stamp = time.strftime("%H:%M:%S")
        print(f"[{stamp}] signal in {p.name}: {payload.get('type')} "
              f"{payload.get('map', '')} ({payload.get('char', '')})")
        eff_url, eff_uid = discord_config(cfg)
        cfg["_shots_dir"] = str(shots_dir)
        body = build_discord_body(payload, eff_uid, cfg)
        posted = True
        if not dry_run:
            ok_fmt, reason, _id, _tok = validate_webhook(eff_url)
            if not str(eff_url).strip():
                warn("no webhook configured. Set webhook_url in "
                     "config.json.")
                write_status(cfg, "webhook_invalid", reason)
                posted = False
            else:
                if not ok_fmt:
                    # Warn, but still attempt: a local relay URL is also
                    # "malformed" by Discord standards, and Discord's own
                    # 4xx is the authoritative verdict for real typos.
                    warn(f"webhook URL looks malformed: {reason} "
                         f"({obfuscate_webhook(eff_url)}); attempting anyway.")
                posted = send_discord(eff_url, body)
                write_status(cfg, "posted" if posted else "post_failed",
                             f"{payload.get('type')} {payload.get('map', '')}")
        else:
            print("[dry-run] would post:", json.dumps(body)[:400])
        # Pico display push: independent of the Discord outcome. A
        # Pico failure never blocks Discord or the signal deletion.
        if str(cfg.get("pico_url", "") or "").strip():
            if dry_run:
                print("[dry-run] would post to pico:",
                      json.dumps(pico_payload(payload))[:400])
            elif send_pico(cfg, payload):
                cfg["_pico_status"] = "posted"
                print(f"[{stamp}] pico: posted {payload.get('map', '')} to display")
            else:
                cfg["_pico_status"] = "failed"
                warn("pico post failed; leaving Discord/file handling unchanged")
            if not dry_run:
                write_status(cfg, "posted" if posted else "post_failed",
                             f"{payload.get('type')} {payload.get('map', '')}")
        if posted and cfg.get("delete_after_post", True):
            try:
                p.unlink()
                print(f"[{stamp}] posted to Discord and deleted {p.name}")
            except OSError as e:
                warn(f"posted but could not delete {p.name}: {e}")
        elif posted:
            print(f"[{stamp}] posted to Discord (keeping {p.name})")
        else:
            warn(f"post failed; leaving {p.name} in place (ignored this run)")


def baseline(shots_dir: Path):
    seen = set()
    try:
        for p in shots_dir.iterdir():
            if p.is_file() and p.suffix.lower() in IMAGE_SUFFIXES:
                k = _file_key(p)
                if k:
                    seen.add(k)
    except OSError:
        pass
    return seen


# ---------------------------------------------------------------- main

def print_status(cfg):
    url = str(cfg.get("webhook_url", "") or "")
    uid = str(cfg.get("mention_user_id", "") or "").strip()
    ok, reason, _id, _tok = validate_webhook(url)
    shots = find_screenshots_dir(cfg)
    print(f"webhook_url: {obfuscate_webhook(url)}")
    print(f"webhook format: {'OK' if ok else 'WARNING: ' + reason}")
    if uid.isdigit():
        print(f"mention_user_id: {uid}")
    elif uid:
        print(f"mention_user_id: WARNING not numeric: {uid!r}")
    else:
        print("mention_user_id: WARNING not set -- phone push may not happen")
    print(f"screenshots_dir: {shots if shots else 'NOT FOUND (set screenshots_dir in config.json)'}")
    try:
        import PIL  # noqa: F401
        print("Pillow: installed")
    except ImportError:
        print("Pillow: not installed (stdlib TGA fallback in use)")
    pico_url = str(cfg.get("pico_url", "") or "").strip()
    if pico_url:
        tok = "set" if str(cfg.get("pico_token", "") or "").strip() else "not set"
        print(f"pico_url: {pico_url} (token {tok})")
    else:
        print("pico_url: not configured (optional Pico OLED display disabled)")
    print(f"poll_seconds: {cfg.get('poll_seconds')}  dry_run: {cfg.get('dry_run')}  "
          f"delete_after_post: {cfg.get('delete_after_post')}")
    sp = _status_path(cfg)
    if sp.is_file():
        try:
            last = json.loads(sp.read_text(encoding="utf-8"))
            print(f"last heartbeat ({sp.name}): [{last.get('updated_at')}] "
                  f"{last.get('event')} {last.get('detail', '')}".rstrip())
        except Exception:
            pass
    else:
        print(f"last heartbeat: none yet (written to {sp} on startup/post)")
    print("note: webhook_url/mention_user_id come only from config.json; "
          "the addon never stores Discord settings.")
    return 0 if (ok and shots) else 2


def self_test():
    payload = {
        "v": VERSION, "type": "pop", "map": "Warsong Gulch",
        "char": "Flano Wren", "waited": 754, "expires": 84,
    }
    raw = json.dumps(payload).encode("utf-8")
    rows = encode_rows(raw, cols=960)
    import tempfile
    with tempfile.TemporaryDirectory() as td:
        path = Path(td) / "WoW_test.tga"
        render_tga(rows, path, block=2)
        img = load_gray(path)
        decoded = decode_signal(img) if img else None
        assert decoded == raw, f"round-trip mismatch: {decoded!r} != {raw!r}"
        # stdlib TGA path explicitly (no Pillow)
        img2 = _decode_tga_stdlib(path)
        assert img2 is not None and decode_signal(img2) == raw, "stdlib TGA decode failed"
        # a plain (non-signal) image must not decode
        plain = Path(td) / "plain.tga"
        render_tga([[0] * 300, [0] * 300], plain, block=2)
        _payload, diag = decode_signal_diag(load_gray(plain))
        assert _payload is None and diag["sync"] < 14, \
            f"false positive on plain image (diag={diag})"
        # webhook validation / obfuscation / config sourcing
        good_url = ("https://discord.com/api/webhooks/123456789012345678/"
                    "AbCDefGhIjKlMnOpQrStUvWx")
        ok, _reason, wid, _tok = validate_webhook(good_url)
        assert ok and wid == "123456789012345678"
        obf = obfuscate_webhook(good_url)
        assert "AbCDefGhIjKlMnOpQrStUvWx" not in obf and obf.endswith("••••UvWx"), obf
        assert not validate_webhook("http://discord.com/api/webhooks/1/x")[0]
        assert not validate_webhook("https://discord.com/api/webhooks/abc/x")[0]
        assert not validate_webhook("")[0]
        assert not validate_webhook(good_url + " has spaces")[0]
        cfg0 = {"webhook_url": good_url, "mention_user_id": "111222333"}
        url, uid = discord_config(cfg0)
        assert url == good_url and uid == "111222333", "config webhook/user mismatch"
        # scaled grid: render at 4px blocks, downscale to 66% (the
        # 4K -> 1440p monitor-switch failure mode), must still decode
        try:
            from PIL import Image
        except ImportError:
            Image = None
        if Image is not None:
            big = Path(td) / "big.tga"
            render_tga(encode_rows(raw, cols=960), big, block=4)
            with Image.open(big) as im:
                scaled = im.resize((int(im.width * 0.66), int(im.height * 0.66)),
                                   Image.BILINEAR)
                spath = Path(td) / "scaled.tga"
                scaled.save(spath)
            got = decode_signal(load_gray(spath))
            assert got == raw, f"scaled-grid decode failed: {got!r}"
            # 4K fullscreen regression: render at 9px, upscale to an
            # 11.25px pitch, punch a 1px black seam column through
            # the strip (texture tile boundary) -- must still decode.
            big2 = Path(td) / "big2.tga"
            render_tga(encode_rows(raw, cols=340), big2, block=9)
            seam_path = Path(td) / "seam.tga"
            with Image.open(big2) as im:
                up = im.resize((int(im.width * 1.25), int(im.height * 1.25)),
                               Image.NEAREST).convert("RGB")
                px = up.load()
                for yy in range(up.height):
                    px[1642, yy] = (0, 0, 0)
                up.save(seam_path)
            got = decode_signal(load_gray(seam_path))
            assert got == raw, f"11.25px-pitch/seam decode failed: {got!r}"
        # Pico push: local HTTP server captures the POST (localhost
        # only); assert token header + payload subset, and that an
        # unreachable pico returns False instead of raising.
        import http.server
        import threading
        captured = {}

        class _PicoHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                n = int(self.headers.get("Content-Length", 0))
                captured["body"] = json.loads(self.rfile.read(n))
                captured["token"] = self.headers.get("X-FBN-Token")
                self.send_response(200)
                self.send_header("Content-Length", "2")
                self.end_headers()
                self.wfile.write(b"ok")

            def log_message(self, *a):
                pass

        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _PicoHandler)
        th = threading.Thread(target=srv.serve_forever, daemon=True)
        th.start()
        try:
            pico_cfg = {
                "pico_url": f"http://127.0.0.1:{srv.server_address[1]}/pop",
                "pico_token": "s3cr3t-token",
            }
            assert send_pico(pico_cfg, {"type": "pop", "map": "Warsong Gulch",
                                        "char": "Flano Wren", "waited": 754,
                                        "expires": 84, "queueType": "BATTLEGROUND",
                                        "content": "must not leak"}), \
                "send_pico to local server failed"
            assert captured.get("token") == "s3cr3t-token", captured
            assert captured["body"]["map"] == "Warsong Gulch", captured
            assert "content" not in captured["body"], captured
            assert not send_pico({"pico_url": "http://127.0.0.1:1/pop"}, {"type": "test"}), \
                "send_pico to dead port must return False"
        finally:
            srv.shutdown()
            srv.server_close()
    print("self-test OK: encode -> TGA -> decode round-trips (incl. 66% scaled "
          "grid); plain image rejected; pico push OK")
    return 0


def main(argv=None):
    try:
        sys.stdout.reconfigure(line_buffering=True)
    except Exception:
        pass
    ap = argparse.ArgumentParser(description="Forever BG Notifier companion")
    ap.add_argument("--config", help="path to config.json")
    ap.add_argument("--dry-run", action="store_true",
                    help="decode and log, but do not post to Discord")
    ap.add_argument("--test-discord", action="store_true",
                    help="send one test ping to Discord and exit")
    ap.add_argument("--test-pico", action="store_true",
                    help="send one test ping to the Pico display and exit")
    ap.add_argument("--status", action="store_true",
                    help="print config/status summary (webhook obfuscated) and exit")
    ap.add_argument("--self-test", action="store_true",
                    help="run the encode/decode fixture test and exit")
    ap.add_argument("--once", action="store_true", help="one scan pass and exit")
    args = ap.parse_args(argv)

    if args.self_test:
        return self_test()

    cfg_path = default_config_path(args.config)
    cfg = load_config(cfg_path)
    cfg["_config_dir"] = str(cfg_path.resolve().parent)
    dry_run = args.dry_run or bool(cfg.get("dry_run"))

    if args.status:
        return print_status(cfg)

    if args.test_discord:
        eff_url, eff_uid = discord_config(cfg)
        if not str(eff_url).strip():
            print("No webhook configured. Set webhook_url in config.json.",
                  file=sys.stderr)
            return 2
        ok_fmt, reason, _id, _tok = validate_webhook(eff_url)
        if not ok_fmt:
            print(f"Warning: webhook looks malformed: {reason} "
                  f"({obfuscate_webhook(eff_url)}); attempting anyway.")
        shots = find_screenshots_dir(cfg)
        if shots:
            cfg["_shots_dir"] = str(shots)
        body = build_discord_body({"type": "test", "char": "companion"}, eff_uid, cfg)
        ok = send_discord(eff_url, body)
        print("test ping sent" if ok else "test ping FAILED (see above)")
        return 0 if ok else 1

    if args.test_pico:
        if not str(cfg.get("pico_url", "") or "").strip():
            print("No pico_url configured. Set pico_url (and pico_token) "
                  "in config.json.", file=sys.stderr)
            return 2
        ok = send_pico(cfg, {"type": "test", "map": "Warsong Gulch",
                             "char": "Companion"})
        print("test ping sent to pico" if ok else "test ping FAILED (see above)")
        return 0 if ok else 1

    shots_dir = find_screenshots_dir(cfg)
    if shots_dir is None:
        print("Could not find the WoW Forever Screenshots folder.\n"
              "Set screenshots_dir in config.json to e.g.\n"
              '  Windows: C:\\\\Program Files (x86)\\\\World of Warcraft\\\\_forever_\\\\Screenshots\n'
              "  WSL:     /mnt/c/Program Files (x86)/World of Warcraft/_forever_/Screenshots",
              file=sys.stderr)
        return 2
    cfg["_shots_dir"] = str(shots_dir)
    if not dry_run:
        ok_fmt, reason, _id, _tok = validate_webhook(cfg.get("webhook_url", ""))
        if not ok_fmt:
            warn(f"config.json webhook_url: {reason} "
                 f"({obfuscate_webhook(cfg.get('webhook_url', ''))}). "
                 "Continuing anyway; fix webhook_url in config.json "
                 "for pings to post.")
        if not str(cfg.get("mention_user_id", "")).strip().isdigit():
            warn("mention_user_id not set/invalid -- pings will post "
                 "without @mention and may not push to your phone.")

    poll = float(cfg.get("poll_seconds", 1.0) or 1.0)
    seen = baseline(shots_dir)
    print(f"Watching {shots_dir} every {poll}s "
          f"({'DRY RUN' if dry_run else 'posting to Discord'}). Ctrl-C to stop.")
    print(f"webhook: {obfuscate_webhook(cfg.get('webhook_url', ''))} | "
          f"mention_user_id: {cfg.get('mention_user_id', '') or '(not set)'}")
    if str(cfg.get("pico_url", "") or "").strip():
        print(f"pico: {cfg.get('pico_url')}")
    write_status(cfg, "startup", str(shots_dir))
    try:
        while True:
            scan_once(cfg, shots_dir, seen, dry_run)
            if args.once:
                break
            time.sleep(max(0.2, poll))
    except KeyboardInterrupt:
        print("\nStopped.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
