#!/usr/bin/env python3
"""Sends the same requests to APISIX and fuseone-gw and compares status,
body and selected headers. Creates its own routes and consumers (prefix
/conf/) through the APISIX Admin API; fuseone-gw reads the same API.

Usage: ./conformance.py [--apisix URL] [--gw URL] [--admin URL]
"""
import argparse, base64, hashlib, hmac, json, re, sys, time, urllib.error, urllib.request

ADMIN_KEY = "bench-admin-key-0123456789abcdef"
COMPARED_HEADERS = ["www-authenticate", "x-ratelimit-limit", "x-ratelimit-remaining"]


def b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode()


def jwt(claims, secret=b"jwt-secret", alg="HS256"):
    digest = {"HS256": hashlib.sha256, "HS512": hashlib.sha512}[alg]
    head = b64url(json.dumps({"alg": alg, "typ": "JWT"}).encode())
    body = b64url(json.dumps(claims).encode())
    sig = hmac.new(secret, f"{head}.{body}".encode(), digest).digest()
    return f"{head}.{body}.{b64url(sig)}"


def basic(user_pass: str) -> str:
    return "Basic " + base64.b64encode(user_pass.encode()).decode()


def http(method, url, headers=None, body=None):
    req = urllib.request.Request(url, method=method, headers=headers or {},
                                 data=body.encode() if body else None)
    try:
        with urllib.request.urlopen(req, timeout=5) as r:
            return r.status, {k.lower(): v for k, v in r.headers.items()}, r.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, {k.lower(): v for k, v in e.headers.items()}, e.read().decode()


def admin(base, path, value):
    status, _, body = http("PUT", f"{base}/apisix/admin/{path}",
                           {"X-API-KEY": ADMIN_KEY, "Content-Type": "application/json"},
                           json.dumps(value))
    if status >= 300:
        sys.exit(f"admin {path}: {status} {body}")


def setup(base):
    up = {"upstream_id": "bench"}
    admin(base, "consumer_groups/conf-trial", {"plugins": {"limit-count": {
        "count": 1, "time_window": 60, "rejected_code": 429, "key": "consumer_name",
        "group": "conf-trial"}}})
    admin(base, "consumers", {"username": "confann", "plugins": {
        "key-auth": {"key": "conf-ann-key"},
        "basic-auth": {"username": "conf-ann", "password": "s3cret"},
        "jwt-auth": {"key": "conf-ann-jwt", "secret": "jwt-secret"}}})
    admin(base, "consumers", {"username": "confbob", "group_id": "conf-trial", "plugins": {
        "key-auth": {"key": "conf-bob-key"}}})
    admin(base, "plugin_configs/conf-pc", {"plugins": {"key-auth": {}}})
    routes = {
        "conf-limited": {"uri": "/conf/limited", "plugins": {"limit-count": {
            "count": 2, "time_window": 60, "rejected_code": 429, "policy": "local"}}},
        "conf-rewrite": {"uri": "/conf/old/*", "plugins": {"proxy-rewrite": {
            "regex_uri": ["^/conf/old/(.*)", "/new/$1"]}}},
        "conf-key": {"uri": "/conf/key", "plugins": {"key-auth": {}}},
        "conf-basic": {"uri": "/conf/basic", "plugins": {"basic-auth": {}}},
        "conf-jwt": {"uri": "/conf/jwt", "plugins": {"jwt-auth": {}}},
        "conf-jwt-exp": {"uri": "/conf/jwt-exp", "plugins": {"jwt-auth": {"claims_to_verify": ["exp"]}}},
        "conf-white": {"uri": "/conf/white", "plugins": {"key-auth": {},
            "consumer-restriction": {"whitelist": ["confann"]}}},
        "conf-black": {"uri": "/conf/black", "plugins": {"key-auth": {},
            "consumer-restriction": {"blacklist": ["confbob"], "rejected_code": 451,
                                     "rejected_msg": "go away"}}},
        "conf-route-id": {"uri": "/conf/route-id", "plugins": {
            "consumer-restriction": {"type": "route_id", "blacklist": ["conf-route-id"]}}},
        "conf-group": {"uri": "/conf/group", "plugins": {"key-auth": {}}},
        "conf-pc": {"uri": "/conf/pc", "plugin_config_id": "conf-pc"},
    }
    for rid, route in routes.items():
        admin(base, f"routes/{rid}", {**route, **up})


def cases():
    now = int(time.time())
    ann = lambda **c: jwt({"key": "conf-ann-jwt", **c})
    return [
        ("unknown route", "GET", "/nope", {}),
        ("plain", "GET", "/bench/plain", {}),
        ("plain POST", "POST", "/bench/plain", {}),
        ("limited #1", "GET", "/conf/limited", {}),
        ("limited #2", "GET", "/conf/limited", {}),
        ("limited #3", "GET", "/conf/limited", {}),
        ("rewrite prefix", "GET", "/conf/old/users?id=7", {}),
        # key-auth
        ("key-auth missing", "GET", "/conf/key", {}),
        ("key-auth invalid", "GET", "/conf/key", {"apikey": "nope"}),
        ("key-auth header", "GET", "/conf/key", {"apikey": "conf-ann-key"}),
        ("key-auth query", "GET", "/conf/key?apikey=conf-ann-key", {}),
        # basic-auth
        ("basic missing", "GET", "/conf/basic", {}),
        ("basic bearer", "GET", "/conf/basic", {"Authorization": "Bearer x"}),
        ("basic bad base64", "GET", "/conf/basic", {"Authorization": "Basic !!!"}),
        ("basic no colon", "GET", "/conf/basic", {"Authorization": basic("conf-ann")}),
        ("basic unknown user", "GET", "/conf/basic", {"Authorization": basic("x:y")}),
        ("basic wrong password", "GET", "/conf/basic", {"Authorization": basic("conf-ann:nope")}),
        ("basic valid", "GET", "/conf/basic", {"Authorization": basic("conf-ann:s3cret")}),
        ("basic lowercase", "GET", "/conf/basic", {"Authorization": basic("conf-ann:s3cret").replace("Basic", "basic")}),
        ("basic spaces", "GET", "/conf/basic", {"Authorization": basic("conf-ann: s3 cret")}),
        # jwt-auth
        ("jwt missing", "GET", "/conf/jwt", {}),
        ("jwt garbage", "GET", "/conf/jwt", {"Authorization": "Bearer garbage"}),
        ("jwt no key claim", "GET", "/conf/jwt", {"Authorization": "Bearer " + jwt({"sub": 1})}),
        ("jwt unknown key", "GET", "/conf/jwt", {"Authorization": "Bearer " + jwt({"key": "zz"})}),
        ("jwt wrong secret", "GET", "/conf/jwt", {"Authorization": "Bearer " + jwt({"key": "conf-ann-jwt"}, b"bad")}),
        ("jwt alg mismatch", "GET", "/conf/jwt", {"Authorization": "Bearer " + jwt({"key": "conf-ann-jwt"}, alg="HS512")}),
        ("jwt expired", "GET", "/conf/jwt", {"Authorization": "Bearer " + ann(exp=now - 100)}),
        ("jwt not yet valid", "GET", "/conf/jwt", {"Authorization": "Bearer " + ann(nbf=now + 100)}),
        ("jwt exp not a number", "GET", "/conf/jwt", {"Authorization": "Bearer " + ann(exp="x")}),
        ("jwt valid bearer", "GET", "/conf/jwt", {"Authorization": "Bearer " + ann(exp=now + 100)}),
        ("jwt valid raw", "GET", "/conf/jwt", {"Authorization": ann()}),
        ("jwt valid query", "GET", "/conf/jwt?jwt=" + ann(), {}),
        ("jwt valid cookie", "GET", "/conf/jwt", {"Cookie": "a=1; jwt=" + ann()}),
        ("jwt required exp missing", "GET", "/conf/jwt-exp", {"Authorization": "Bearer " + ann()}),
        ("jwt required exp ok", "GET", "/conf/jwt-exp", {"Authorization": "Bearer " + ann(exp=now + 100)}),
        # consumer-restriction
        ("whitelist allowed", "GET", "/conf/white", {"apikey": "conf-ann-key"}),
        ("whitelist denied", "GET", "/conf/white", {"apikey": "conf-bob-key"}),
        ("blacklist allowed", "GET", "/conf/black", {"apikey": "conf-ann-key"}),
        ("blacklist custom", "GET", "/conf/black", {"apikey": "conf-bob-key"}),
        ("route_id blacklist", "GET", "/conf/route-id", {}),
        # consumer group plugins and plugin configs
        ("group limit #1", "GET", "/conf/group", {"apikey": "conf-bob-key"}),
        ("group limit #2", "GET", "/conf/group", {"apikey": "conf-bob-key"}),
        ("not in group", "GET", "/conf/group", {"apikey": "conf-ann-key"}),
        ("plugin config no key", "GET", "/conf/pc", {}),
        ("plugin config key", "GET", "/conf/pc", {"apikey": "conf-ann-key"}),
    ]


# Default error pages end with the server's signature ("openresty" and
# "Powered by APISIX" vs "fuseone-gw"); everything before it must match.
SIGNATURE = re.compile(r"<hr><center>.*?</center>.*?</body>", re.S)


def comparable(resp):
    status, headers, body = resp
    body = SIGNATURE.sub("<hr>SIGNATURE</body>", body) if status != 200 else ""
    return status, body, [headers.get(h) for h in COMPARED_HEADERS]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--apisix", default="http://127.0.0.1:19080")
    ap.add_argument("--gw", default="http://127.0.0.1:29080")
    ap.add_argument("--admin", default="http://127.0.0.1:19180")
    args = ap.parse_args()
    setup(args.admin)
    time.sleep(1.5)  # fuseone-gw polls the Admin API
    failures = 0
    for name, method, path, headers in cases():
        a = http(method, args.apisix + path, headers)
        g = http(method, args.gw + path, headers)
        # bodies of proxied 200s come from the same upstream; compare errors
        fields_a, fields_g = comparable(a), comparable(g)
        if fields_a == fields_g:
            print(f"  ok   {name:<28} {a[0]}")
        else:
            failures += 1
            print(f"  DIFF {name:<28}\n       apisix:     {fields_a}\n       fuseone-gw: {fields_g}")
    print(f"\n{len(cases()) - failures}/{len(cases())} identical")
    sys.exit(1 if failures else 0)


if __name__ == "__main__":
    main()
