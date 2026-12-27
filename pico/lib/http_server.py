# Minimal HTTP handling for the companion -> Pico push link.
# Pure logic (no sockets here): main.py reads a request off the wire
# and hands the raw bytes to handle_request(). Plain HTTP on the LAN
# only -- the Pico clone's WiFi stack does not do TLS, and doesn't
# need to: the PC companion owns all internet/HTTPS traffic.

try:
    import ujson as json
except ImportError:
    import json


def _response(code, reason, ok, version=""):
    reply = {"ok": ok}
    if version:
        reply["version"] = version
    body = json.dumps(reply).encode()
    head = ("HTTP/1.0 %d %s\r\n"
            "Content-Type: application/json\r\n"
            "Content-Length: %d\r\n"
            "Connection: close\r\n\r\n") % (code, reason, len(body))
    return head.encode() + body


def parse_request(raw):
    """Parse a raw HTTP request into (method, path, headers, body).

    Raises ValueError on anything malformed. Header names are
    lowercased; the body is sliced to Content-Length when present.
    """
    if isinstance(raw, str):
        raw = raw.encode()
    idx = raw.find(b"\r\n\r\n")
    sep = 4
    if idx < 0:
        idx = raw.find(b"\n\n")
        sep = 2
    if idx < 0:
        raise ValueError("no header terminator")
    head = raw[:idx].decode("ascii", "ignore")
    lines = head.replace("\r\n", "\n").split("\n")
    parts = lines[0].split()
    if len(parts) < 2:
        raise ValueError("bad request line")
    method, path = parts[0], parts[1].split("?", 1)[0]
    headers = {}
    for line in lines[1:]:
        if ":" in line:
            k, v = line.split(":", 1)
            headers[k.strip().lower()] = v.strip()
    body_start = idx + sep
    try:
        n = int(headers.get("content-length") or 0)
    except ValueError:
        n = 0
    body = raw[body_start:body_start + n] if n > 0 else raw[body_start:]
    return method, path, headers, body


def handle_request(raw, state, token, now, version=""):
    """Handle one raw request; returns the HTTP response bytes.

    /pop shows a signal, /ping is the companion's heartbeat. Without a
    token on the Pico every request is refused.
    """
    try:
        method, path, headers, body = parse_request(raw)
    except Exception:
        return _response(400, "Bad Request", False)
    if method != "POST" or path not in ("/pop", "/ping"):
        return _response(404, "Not Found", False)
    if not token or headers.get("x-fbn-token") != token:
        return _response(401, "Unauthorized", False)
    if path == "/ping":
        state.heard(now)
        return _response(200, "OK", True, version)
    try:
        payload = json.loads(body)
    except Exception:
        return _response(400, "Bad Request", False)
    if not isinstance(payload, dict):
        return _response(400, "Bad Request", False)
    state.apply(payload, now)
    return _response(200, "OK", True, version)
