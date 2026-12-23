# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""Steady demo traffic through APISIX (and, by the mirror, fuseone-gw).

A storefront-like mix over the sample APIs, a few attack-shaped requests for
threat-protection, and a burst every few minutes to trip the rate limits.
"""
import os
import random
import threading
import time
import urllib.error
import urllib.request

TARGET = os.environ.get("TARGET", "http://apisix:9080")
RPS = float(os.environ.get("RPS", "5"))


def hit(method, path, body=None, headers=None):
    req = urllib.request.Request(TARGET + path, method=method, data=body)
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    try:
        urllib.request.urlopen(req, timeout=10).read()
    except urllib.error.HTTPError as e:
        e.read()
    except Exception:
        pass


JSON = {"Content-Type": "application/json"}


def one():
    r = random.random()
    if r < 0.35:
        hit("GET", f"/orders/list?page={random.randint(1, 9)}", headers={"User-Agent": "storefront/2.4"})
    elif r < 0.60:
        hit("GET", f"/customers/{random.randint(1000, 1100)}", headers={"User-Agent": "crm-app/1.8"})
    elif r < 0.78:
        hit("POST", f"/payments/pay_{random.randint(1, 999)}", b'{"amount": 99.9}', JSON)
    elif r < 0.88:
        hit("POST", "/orders", b'{"item": "sku-42", "qty": 2}', JSON)
    elif r < 0.92:
        hit("GET", "/orders/fail")
    elif r < 0.96:
        hit("GET", "/orders/list?q=1%20UNION%20SELECT%20password%20FROM%20users")
    else:
        hit("GET", "/orders/list?q=%3Cscript%3Ealert(1)%3C/script%3E")


def burst():
    while True:
        time.sleep(300)
        threads = [threading.Thread(target=lambda: [hit("POST", "/payments/pay_burst", b"{}", JSON) for _ in range(30)])
                   for _ in range(5)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()


threading.Thread(target=burst, daemon=True).start()
while True:
    threading.Thread(target=one, daemon=True).start()
    time.sleep(random.expovariate(RPS))
