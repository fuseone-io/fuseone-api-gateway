# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""Pairs the access logs of APISIX and its fuseone-gw mirror.

Both gateways run the same http-logger global rule, posting here. A log entry
is attributed by the peer address (APISIX_ADDR, FUSEONE_GW_ADDR), and the two
entries of one request are joined by X-Correlation-Id, which APISIX sets
(request-id, in the backend's fuseone_platform global rule) and the mirrored
copy carries. A pair whose status codes differ is a disagreement,
kept in /data/mismatches.jsonl.

GET /summary   counters and latency percentiles of each side
GET /mismatches   the latest disagreements
"""
import json
import os
import threading
import time
from collections import deque
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

SIDES = {os.environ["APISIX_ADDR"]: "apisix", os.environ["FUSEONE_GW_ADDR"]: "fuseone_gw"}
# Seconds to wait for the other side before counting a request as unpaired:
# the two gateways' log batches leave at different times.
PAIR_WAIT = 120
MISMATCH_FILE = "/data/mismatches.jsonl"
MISMATCH_FILE_MAX = 20 << 20

lock = threading.Lock()
pending = {}  # request id -> (received_at, side, entry)
COMPARED = ("status", "route_id")
counts = {"paired": 0, "agree": 0, "disagree": 0, "apisix_only": 0, "fuseone_gw_only": 0, "no_request_id": 0}
# Unpaired requests by status: APISIX mirrors only what it proxies, so a
# request it rejects itself (403 threat-protection, 429 rate limit...) never
# reaches fuseone-gw and shows up here, not as a disagreement.
unpaired_status = {"apisix_only": {}, "fuseone_gw_only": {}}
latency = {"apisix": deque(maxlen=5000), "fuseone_gw": deque(maxlen=5000)}
recent_mismatches = deque(maxlen=100)
started = time.time()


def brief(entry):
    req, resp = entry.get("request") or {}, entry.get("response") or {}
    return {"status": resp.get("status"), "route_id": entry.get("route_id"),
            "method": req.get("method"), "uri": req.get("uri"),
            "latency_ms": entry.get("latency"), "response_size": resp.get("size")}


def request_id(entry):
    headers = (entry.get("request") or {}).get("headers") or {}
    return headers.get("x-correlation-id") or headers.get("X-Correlation-Id")


def record(side, entry):
    rid = request_id(entry)
    lat = entry.get("latency")
    with lock:
        if isinstance(lat, (int, float)):
            latency[side].append(lat)
        if not rid:
            counts["no_request_id"] += 1
            return
        other = pending.pop(rid, None)
        if other is None or other[1] == side:
            pending[rid] = (time.time(), side, entry)
            return
        counts["paired"] += 1
        a, b = (entry, other[2]) if side == "apisix" else (other[2], entry)
        sa, sb = brief(a), brief(b)
        # what a pair compares: the status and the route that served it (not
        # the URI sent upstream nor the bodies: see gateway/bench)
        if all(sa[k] == sb[k] for k in COMPARED):
            counts["agree"] += 1
            return
        counts["disagree"] += 1
        m = {"at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "request_id": rid,
             "apisix": sa, "fuseone_gw": sb}
        recent_mismatches.append(m)
    try:
        if os.path.exists(MISMATCH_FILE) and os.path.getsize(MISMATCH_FILE) > MISMATCH_FILE_MAX:
            os.replace(MISMATCH_FILE, MISMATCH_FILE + ".1")
        with open(MISMATCH_FILE, "a") as f:
            f.write(json.dumps(m) + "\n")
    except OSError:
        pass


def expire():
    while True:
        time.sleep(5)
        cutoff = time.time() - PAIR_WAIT
        with lock:
            for rid in [r for r, v in pending.items() if v[0] < cutoff]:
                _, side, entry = pending.pop(rid)
                key = side + "_only"
                counts[key] += 1
                status = str(brief(entry)["status"])
                unpaired_status[key][status] = unpaired_status[key].get(status, 0) + 1


def pct(values, p):
    if not values:
        return None
    s = sorted(values)
    return s[min(len(s) - 1, int(len(s) * p))]


class Handler(BaseHTTPRequestHandler):
    def _json(self, status, body):
        data = json.dumps(body, indent=2).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        side = SIDES.get(self.client_address[0])
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(min(length, 16 << 20))
        if side is None:
            return self._json(403, {"error": "unknown sender"})
        try:
            body = json.loads(raw)
        except ValueError:
            return self._json(400, {"error": "not json"})
        for entry in body if isinstance(body, list) else [body]:
            if isinstance(entry, dict):
                record(side, entry)
        self._json(200, {"ok": True})

    def do_GET(self):
        with lock:
            if self.path.startswith("/mismatches"):
                return self._json(200, list(recent_mismatches)[-50:])
            seen = counts["paired"] + counts["apisix_only"] + counts["fuseone_gw_only"] + counts["no_request_id"]
            summary = dict(counts, compared=list(COMPARED),
                           paired_share=round(counts["paired"] / seen, 4) if seen else None,
                           unpaired_by_status=unpaired_status, pending=len(pending),
                           uptime_s=int(time.time() - started))
            for side, values in latency.items():
                v = list(values)
                summary[side + "_latency_ms"] = {"p50": pct(v, 0.5), "p95": pct(v, 0.95), "p99": pct(v, 0.99), "n": len(v)}
        self._json(200, summary)

    def log_message(self, *args):
        pass


threading.Thread(target=expire, daemon=True).start()
ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
