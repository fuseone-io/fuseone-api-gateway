#!/usr/bin/env python3
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0
"""oha's JSON on stdin -> "rps p50_ms p99_ms ok% requests"."""
import json, sys
d = json.load(sys.stdin)
s, p = d["summary"], d["latencyPercentiles"]
c = d.get("statusCodeDistribution", {})
t = sum(c.values()) or 1
ok = sum(v for k, v in c.items() if k.startswith("2"))
print(f'{s["requestsPerSec"]:.0f} {p["p50"]*1000:.3f} {p["p99"]*1000:.3f} {100*ok/t:.2f} {sum(c.values())}')
