# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""One-shot setup of the demo, safe to run again (install.sh and update.sh do).

1. The admin user: replaces the seeded password (changeme) with ADMIN_PASSWORD.
2. The default environment: on fuseone-gw (the console writes Postgres alone,
   the control plane streams it), its metrics from fuseone-gw. Existing
   installations must migrate on the previous release before shipping.
3. Sample APIs (orders, customers, payments) over tools/upstream.py, created or
   updated through the backend, then deployed.
4. The log engine of the environment: the log store of this compose.
5. A WAF profile, "demo", in detect mode over the sample APIs' services, made
   once: later console edits are kept.
6. The comparison global rule of the APISIX side-by-side days, removed.
"""
import json
import os
import sys
import time
import urllib.error
import urllib.request
import uuid

BACKEND = os.environ["BACKEND"]
ADMIN_PASSWORD = os.environ["ADMIN_PASSWORD"]
LOGSTORE_QUERY_TOKEN = os.environ["LOGSTORE_QUERY_TOKEN"]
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
        "engine": "fuseone-gw",
        "metrics_url": "http://fuseone-gw:9091/metrics",
    }, auth(token))
    print(f"environment {default['name']}: on fuseone-gw, metrics from fuseone-gw")
    return default["id"]


def log_engine(token, env_id):
    call("PUT", f"{BACKEND}/api/environments/{env_id}/log-engine", {
        "engine": "logstore", "url": "http://logstore:9095",
        "token": LOGSTORE_QUERY_TOKEN, "store_environment": "default",
    }, auth(token))
    print("log engine: logstore")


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
    """Creates or updates the sample APIs; returns the ids of their services."""
    services = []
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
        _, now = call("GET", f"{BACKEND}/api/apis/{api_id}", headers=auth(token))
        service = (now["data"].get("definition") or {}).get("serviceId")
        if service:
            services.append(service)
    return services


def waf_profile(token, services):
    status, _ = call("GET", BACKEND + "/api/waf-profiles/demo", headers=auth(token), ok=(200, 404))
    if status == 200:
        print("waf profile demo: kept as the console left it")
        return
    call("POST", BACKEND + "/api/waf-profiles", {
        "id": "demo", "name": "Demo", "desc": "Core Rule Set, paranoia level 1, detect only",
        "mode": "detect", "paranoia_level": 1, "services": services,
    }, auth(token))
    print(f"waf profile demo: detect over {len(services)} services")


def drop_comparison_rule(token):
    # The engine change converts the old comparison rule to a flow.
    # A fresh installation or a repeat run has no such flow.
    url = BACKEND + "/api/platform-flows/global-fuseone-gw-demo"
    status, body = call("GET", url, headers=auth(token), ok=(200, 404))
    if status == 404:
        return
    if body["data"].get("source_global_rule") != "fuseone-gw-demo":
        print("keeping unrelated platform flow global-fuseone-gw-demo")
        return
    call("DELETE", url, headers=auth(token), ok=(200, 204, 404))
    print("comparison flow removed")


wait_ready()
tok = login()
env = configure_environment(tok)
services = seed_apis(tok)
log_engine(tok, env)
waf_profile(tok, services)
drop_comparison_rule(tok)
print("bootstrap done")
