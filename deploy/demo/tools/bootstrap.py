# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""One-shot setup of the demo, safe to run again (install.sh and update.sh do).

1. The admin user: replaces the seeded password (changeme) with ADMIN_PASSWORD.
2. The default environment: points it at this compose's APISIX.
3. Sample APIs (orders, customers, payments) over tools/upstream.py, created or
   updated through the backend, then deployed.
4. The comparison global rule, straight on APISIX: proxy-mirror to fuseone-gw,
   http-logger to logsink. fuseone-gw reads the same rule and runs http-logger;
   it drops proxy-mirror (FUSEONE_GW_SKIP_PLUGINS). The request id that pairs
   the two logs, X-Correlation-Id, comes from the backend's own global rule
   (fuseone_platform), which owns request-id.
"""
import json
import os
import sys
import time
import urllib.error
import urllib.request
import uuid

BACKEND = os.environ["BACKEND"]
APISIX_ADMIN = os.environ["APISIX_ADMIN"]
APISIX_KEY = os.environ["APISIX_ADMIN_KEY"]
ADMIN_PASSWORD = os.environ["ADMIN_PASSWORD"]
UPSTREAM = [{"host": "upstream", "port": 8080, "weight": 1}]


def call(method, url, body=None, headers=None, ok=(200, 201)):
    req = urllib.request.Request(url, method=method, data=None if body is None else json.dumps(body).encode())
    req.add_header("Content-Type", "application/json")
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            status, raw = r.status, r.read()
    except urllib.error.HTTPError as e:
        status, raw = e.code, e.read()
    if status not in ok:
        raise RuntimeError(f"{method} {url}: {status} {raw[:300]!r}")
    return status, (json.loads(raw) if raw else None)


def wait_ready():
    for _ in range(90):
        try:
            call("GET", BACKEND + "/health/ready")
            return
        except Exception:
            time.sleep(2)
    sys.exit("backend not ready after 3 minutes")


def login():
    for password in (ADMIN_PASSWORD, "changeme"):
        status, body = call("POST", BACKEND + "/api/auth/login",
                            {"username": "admin", "password": password}, ok=(200, 401))
        if status == 200:
            token = body["data"]["access_token"]
            if password == "changeme":
                call("POST", BACKEND + "/api/auth/profile/password",
                     {"current_password": "changeme", "new_password": ADMIN_PASSWORD}, auth(token))
                print("admin password replaced")
            return token
    sys.exit("admin login failed with both the configured and the seeded password")


def auth(token):
    return {"Authorization": "Bearer " + token}


def configure_environment(token):
    _, body = call("GET", BACKEND + "/api/environments", headers=auth(token))
    envs = body["data"] if isinstance(body, dict) else body
    default = next((e for e in envs if e.get("is_default")), envs[0])
    call("PUT", f"{BACKEND}/api/environments/{default['id']}", {
        "admin_url": "http://apisix:9180",
        "api_key": APISIX_KEY,
        "control_url": "http://apisix:9090",
        "metrics_url": "http://apisix:9091/apisix/prometheus/metrics",
    }, auth(token))
    print(f"environment {default['name']} -> apisix")


def flow(name, uri, methods, policies):
    return {"id": str(uuid.uuid4()), "name": name, "entrypoint": {"uri": uri, "hosts": [], "methods": methods},
            "policies": [{"id": str(uuid.uuid4()), "name": n, "phase": "response" if n == "data-masking" else "request",
                          "enabled": True, "config": c} for n, c in policies]}


APIS = [
    ("Orders API", "Order lifecycle for the storefront and partners", "/orders", [
        flow("List orders", "/*", ["GET"], [
            ("threat-protection", {"action": "reject"}),
            ("limit-count", {"count": 6000, "time_window": 60, "rejected_code": 429}),
            ("cors", {})]),
        flow("Create order", "/", ["POST"], [
            ("threat-protection", {"action": "reject"}),
            ("limit-count", {"count": 1200, "time_window": 60, "rejected_code": 429})]),
    ]),
    ("Customers API", "Customer profiles, with personal data masked at the gateway", "/customers", [
        flow("Get customer", "/*", ["GET"], [("data-masking", {"rules": [
            {"path": "$.cpf", "strategy": "partial", "visible_chars": 3},
            {"path": "$.email", "strategy": "email"},
            {"path": "$.phone", "strategy": "phone"}]})]),
    ]),
    ("Payments API", "Card and PIX payments", "/payments", [
        flow("Authorize payment", "/*", ["POST", "GET"], [
            ("limit-req", {"rate": 20, "burst": 10, "key": "remote_addr", "rejected_code": 429})]),
    ]),
]


def seed_apis(token):
    _, body = call("GET", BACKEND + "/api/apis", headers=auth(token))
    existing = {a["name"]: a for a in body["data"]}
    for name, desc, ctx, flows in APIS:
        d = {"name": name, "description": desc, "status": "enabled", "context_path": ctx, "routing_mode": "none",
             "endpoint": {"nodes": UPSTREAM, "type": "roundrobin", "scheme": "http"}, "flows": flows,
             "labels": {"team": "commerce", "demo": "true"}}
        if name in existing:
            old = existing[name]["definition"]
            d["serviceId"] = old.get("serviceId")
            for f, of in zip(d["flows"], old.get("flows", [])):
                f["id"] = of.get("id", f["id"])
                f["routeId"], f["routeIds"] = of.get("routeId"), of.get("routeIds")
            _, rec = call("PUT", f"{BACKEND}/api/apis/{existing[name]['id']}",
                          {"name": name, "description": desc, "definition": d}, auth(token))
        else:
            _, rec = call("POST", BACKEND + "/api/apis", {"name": name, "description": desc, "definition": d}, auth(token))
        api_id = rec["data"]["id"]
        call("POST", f"{BACKEND}/api/apis/{api_id}/deploy", {}, auth(token))
        print(f"api {name} deployed")


def comparison_rule():
    call("PUT", APISIX_ADMIN + "/apisix/admin/global_rules/fuseone-gw-demo", {
        "plugins": {
            "proxy-mirror": {"host": "http://fuseone-gw:9080"},
            "http-logger": {"uri": "http://logsink:8080/log", "batch_max_size": 20,
                            "inactive_timeout": 2, "timeout": 5},
        }
    }, {"X-API-KEY": APISIX_KEY})
    print("global rule fuseone-gw-demo: proxy-mirror, http-logger")


wait_ready()
tok = login()
configure_environment(tok)
seed_apis(tok)
comparison_rule()
print("bootstrap done")
