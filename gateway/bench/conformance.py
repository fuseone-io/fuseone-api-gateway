#!/usr/bin/env python3
"""Sends the same requests to APISIX and fuseone-gw and compares status,
body and selected headers. Creates its own routes and consumers (prefix
/conf/) through the APISIX Admin API; fuseone-gw reads the same API.

Usage: ./conformance.py [--apisix URL] [--gw URL] [--admin URL]
"""
import argparse, base64, hashlib, hmac, json, re, sys, time, urllib.error, urllib.request

ADMIN_KEY = "bench-admin-key-0123456789abcdef"
COMPARED_HEADERS = [
    "www-authenticate", "x-ratelimit-limit", "x-ratelimit-remaining", "content-type", "location",
    "vary", "access-control-allow-origin", "access-control-allow-methods",
    "access-control-allow-headers", "access-control-expose-headers", "access-control-max-age",
    "access-control-allow-credentials", "timing-allow-origin", "x-fault", "x-mocked",
]
# Random values: only their presence is compared.
PRESENT_HEADERS = ["x-request-id"]


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


OPENER = urllib.request.build_opener(NoRedirect)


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
        with OPENER.open(req, timeout=5) as r:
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
    routes.update(wave1_routes())
    for rid, route in routes.items():
        admin(base, f"routes/{rid}", {**route, **up})


def wave1_routes():
    cors_list = {"allow_origins": "https://a.test,https://b.test", "allow_methods": "GET,POST",
                 "allow_headers": "x-a", "expose_headers": "x-b", "max_age": 60,
                 "allow_credential": True, "timing_allow_origins": "https://a.test"}
    return {
        "w1-cors": {"uri": "/conf/w1/cors", "plugins": {"cors": {}}},
        "w1-cors-list": {"uri": "/conf/w1/cors-list", "plugins": {"cors": cors_list}},
        "w1-cors-regex": {"uri": "/conf/w1/cors-regex", "plugins": {"cors": {
            "allow_origins_by_regex": [".*\\.example\\.com$"]}}},
        "w1-cors-echo": {"uri": "/conf/w1/cors-echo", "plugins": {"cors": {
            "allow_origins": "**", "allow_methods": "**", "allow_headers": "**"}}},
        "w1-cors-auth": {"uri": "/conf/w1/cors-auth", "plugins": {
            "cors": {"allow_origins": "https://a.test"}, "key-auth": {}}},
        "w1-ip-white": {"uri": "/conf/w1/ip-white", "plugins": {
            "real-ip": {"source": "http_x_real_ip"},
            "ip-restriction": {"whitelist": ["203.0.113.0/24"]}}},
        "w1-ip-black": {"uri": "/conf/w1/ip-black", "plugins": {"ip-restriction": {
            "blacklist": ["0.0.0.0/0"], "message": "not you", "response_code": 404}}},
        "w1-ua-deny": {"uri": "/conf/w1/ua-deny", "plugins": {"ua-restriction": {
            "denylist": ["bad-bot", "^curl/"]}}},
        "w1-ua-allow": {"uri": "/conf/w1/ua-allow", "plugins": {"ua-restriction": {
            "allowlist": ["^Mozilla/"], "message": "browsers only"}}},
        "w1-referer": {"uri": "/conf/w1/referer", "plugins": {"referer-restriction": {
            "whitelist": ["good.test", "*.good.test"]}}},
        "w1-referer-bypass": {"uri": "/conf/w1/referer-bypass", "plugins": {"referer-restriction": {
            "blacklist": ["evil.test"], "bypass_missing": True, "message": "no evil"}}},
        "w1-blocker": {"uri": "/conf/w1/blk/*", "plugins": {"uri-blocker": {
            "block_rules": ["\\.php$", "/admin"], "case_insensitive": True}}},
        "w1-blocker-msg": {"uri": "/conf/w1/blkmsg/*", "plugins": {"uri-blocker": {
            "block_rules": ["secret"], "rejected_code": 410, "rejected_msg": "gone"}}},
        "w1-limit-req": {"uri": "/conf/w1/limit-req", "plugins": {"limit-req": {
            "rate": 0.1, "burst": 0, "key": "remote_addr", "nodelay": True, "rejected_code": 429}}},
        "w1-limit-req-msg": {"uri": "/conf/w1/limit-req-msg", "plugins": {"limit-req": {
            "rate": 0.1, "burst": 0, "key": "http_x_user", "rejected_msg": "slow"}}},
        "w1-limit-conn": {"uri": "/conf/w1/limit-conn", "plugins": {"limit-conn": {
            "conn": 1, "burst": 0, "default_conn_delay": 0.1, "key": "remote_addr"}}},
        "w1-request-id": {"uri": "/conf/w1/request-id", "plugins": {"request-id": {}}},
        "w1-mock": {"uri": "/conf/w1/mock", "plugins": {"mocking": {
            "response_example": "id=$arg_id", "response_status": 201, "content_type": "text/plain",
            "with_mock_header": False, "response_headers": {"x-mocked": "$arg_id"}}}},
        "w1-redirect": {"uri": "/conf/w1/redirect", "plugins": {"redirect": {
            "uri": "/new/$arg_to", "ret_code": 301, "append_query_string": True}}},
        "w1-redirect-re": {"uri": "/conf/w1/redirect-re/*", "plugins": {"redirect": {
            "regex_uri": ["^/conf/w1/redirect-re/(.*)", "/moved/$1"]}}},
        "w1-https": {"uri": "/conf/w1/https", "plugins": {"redirect": {"http_to_https": True}}},
        "w1-fault": {"uri": "/conf/w1/fault", "plugins": {"fault-injection": {"abort": {
            "http_status": 418, "body": "nope $arg_x", "headers": {"x-fault": "yes"}}}}},
        "w1-fault-bare": {"uri": "/conf/w1/fault-bare", "plugins": {"fault-injection": {"abort": {
            "http_status": 503}}}},
        "w1-fault-vars": {"uri": "/conf/w1/fault-vars", "plugins": {"fault-injection": {"abort": {
            "http_status": 403, "vars": [[["arg_name", "==", "jack"]]]}}}},
        "w1-vars-beta": {"uri": "/conf/w1/vars", "priority": 1, "vars": [["http_x_beta", "==", "1"]],
            "plugins": {"mocking": {"response_example": "beta", "response_status": 202,
                                    "content_type": "text/plain", "with_mock_header": False}}},
        "w1-vars-stable": {"uri": "/conf/w1/vars"},
        "w1-remote": {"uri": "/conf/w1/remote", "remote_addrs": ["10.255.255.1"]},
    }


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
    ] + wave1_cases()


def wave1_cases():
    a, b, evil = {"Origin": "https://a.test"}, {"Origin": "https://b.test"}, {"Origin": "https://evil.test"}
    return [
        ("cors default", "GET", "/conf/w1/cors", a),
        ("cors default no origin", "GET", "/conf/w1/cors", {}),
        ("cors preflight", "OPTIONS", "/conf/w1/cors", a),
        ("cors listed", "GET", "/conf/w1/cors-list", b),
        ("cors listed timing", "GET", "/conf/w1/cors-list", a),
        ("cors not listed", "GET", "/conf/w1/cors-list", evil),
        ("cors listed preflight", "OPTIONS", "/conf/w1/cors-list", b),
        ("cors regex match", "GET", "/conf/w1/cors-regex", {"Origin": "https://api.example.com"}),
        ("cors regex miss", "GET", "/conf/w1/cors-regex", evil),
        ("cors echo", "GET", "/conf/w1/cors-echo", {**a, "Access-Control-Request-Headers": "x-y"}),
        ("cors on auth failure", "GET", "/conf/w1/cors-auth", a),
        ("real-ip allowed", "GET", "/conf/w1/ip-white", {"X-Real-IP": "203.0.113.5"}),
        ("real-ip denied", "GET", "/conf/w1/ip-white", {"X-Real-IP": "198.51.100.5"}),
        ("real-ip bad header", "GET", "/conf/w1/ip-white", {"X-Real-IP": "nope"}),
        ("ip blacklist", "GET", "/conf/w1/ip-black", {}),
        ("ua denied", "GET", "/conf/w1/ua-deny", {"User-Agent": "bad-bot/1"}),
        ("ua denied regex", "GET", "/conf/w1/ua-deny", {"User-Agent": "curl/8.0"}),
        ("ua allowed", "GET", "/conf/w1/ua-deny", {"User-Agent": "Mozilla/5.0"}),
        ("ua allowlist miss", "GET", "/conf/w1/ua-allow", {"User-Agent": "curl/8.0"}),
        ("ua allowlist hit", "GET", "/conf/w1/ua-allow", {"User-Agent": "Mozilla/5.0"}),
        ("referer allowed", "GET", "/conf/w1/referer", {"Referer": "https://good.test/x"}),
        ("referer wildcard", "GET", "/conf/w1/referer", {"Referer": "https://a.good.test/"}),
        ("referer denied", "GET", "/conf/w1/referer", {"Referer": "https://evil.test/"}),
        ("referer missing", "GET", "/conf/w1/referer", {}),
        ("referer malformed", "GET", "/conf/w1/referer", {"Referer": "garbage"}),
        ("referer bypass missing", "GET", "/conf/w1/referer-bypass", {}),
        ("referer blacklisted", "GET", "/conf/w1/referer-bypass", {"Referer": "http://evil.test"}),
        ("uri blocked", "GET", "/conf/w1/blk/x.php", {}),
        ("uri blocked case", "GET", "/conf/w1/blk/ADMIN/x", {}),
        ("uri blocked query", "GET", "/conf/w1/blk/x?f=a.php", {}),
        ("uri allowed", "GET", "/conf/w1/blk/x.html", {}),
        ("uri blocked message", "GET", "/conf/w1/blkmsg/secret", {}),
        ("limit-req #1", "GET", "/conf/w1/limit-req", {}),
        ("limit-req #2", "GET", "/conf/w1/limit-req", {}),
        ("limit-req msg #1", "GET", "/conf/w1/limit-req-msg", {"X-User": "u1"}),
        ("limit-req msg #2", "GET", "/conf/w1/limit-req-msg", {"X-User": "u1"}),
        ("limit-req other key", "GET", "/conf/w1/limit-req-msg", {"X-User": "u2"}),
        ("limit-conn", "GET", "/conf/w1/limit-conn", {}),
        ("request-id generated", "GET", "/conf/w1/request-id", {}),
        ("request-id kept", "GET", "/conf/w1/request-id", {"X-Request-Id": "abc"}),
        ("mocking", "GET", "/conf/w1/mock?id=42", {}),
        ("redirect template", "GET", "/conf/w1/redirect?to=x&y=1", {}),
        ("redirect regex", "GET", "/conf/w1/redirect-re/a/b?q=1", {}),
        ("redirect regex miss", "GET", "/conf/w1/redirect-re", {}),
        ("http to https GET", "GET", "/conf/w1/https?a=1", {}),
        ("http to https POST", "POST", "/conf/w1/https", {}),
        ("http to https behind TLS proxy", "GET", "/conf/w1/https", {"X-Forwarded-Proto": "https"}),
        ("fault abort", "GET", "/conf/w1/fault?x=1", {}),
        ("fault abort bare", "GET", "/conf/w1/fault-bare", {}),
        ("fault vars hit", "GET", "/conf/w1/fault-vars?name=jack", {}),
        ("fault vars miss", "GET", "/conf/w1/fault-vars?name=rose", {}),
        ("route vars match", "GET", "/conf/w1/vars", {"X-Beta": "1"}),
        ("route vars fallback", "GET", "/conf/w1/vars", {}),
        ("route remote_addrs", "GET", "/conf/w1/remote", {}),
    ]


# Default error pages end with the server's signature ("openresty" and
# "Powered by APISIX" vs "fuseone-gw"); everything before it must match.
JSON_ERROR = re.compile(r'^\{"(message|error_msg)":')
SIGNATURE = re.compile(r"<hr><center>.*?</center>.*?</body>", re.S)


def comparable(resp):
    status, headers, body = resp
    body = SIGNATURE.sub("<hr>SIGNATURE</body>", body) if status != 200 else ""
    compared = {h: headers.get(h) for h in COMPARED_HEADERS if headers.get(h) is not None}
    # Deliberate differences: APISIX's nginx appends "; charset=utf-8" to text
    # types (even the upstream's), and labels its JSON error bodies text/plain
    # where fuseone-gw says application/json. Compare the media type of
    # everything else.
    if "content-type" in compared:
        if JSON_ERROR.match(body):
            del compared["content-type"]
        else:
            compared["content-type"] = compared["content-type"].split(";")[0].strip()
    present = [h for h in PRESENT_HEADERS if h in headers]
    return status, body, compared, present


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
