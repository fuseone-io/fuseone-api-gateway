#!/usr/bin/env python3
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""Sends the same requests to APISIX and fuseone-gw and compares status,
body and selected headers. Creates its own routes and consumers (prefix
/conf/) through the APISIX Admin API; fuseone-gw reads the same API.

Usage: ./conformance.py [--apisix URL] [--gw URL] [--admin URL]
"""
import argparse, base64, gzip, hashlib, hmac, json, os, re, subprocess, sys, tempfile, time, \
    urllib.error, urllib.parse, urllib.request

ADMIN_KEY = "bench-admin-key-0123456789abcdef"
COMPARED_HEADERS = [
    "x-ai-semantic-scores", "x-ai-semantic-picked-instance", "x-ai-cache-status", "x-ai-cache-similarity", "www-authenticate", "x-ratelimit-limit", "x-ratelimit-remaining",
    "x-1-ratelimit-limit", "x-1-ratelimit-remaining", "x-burst-ratelimit-limit",
    "x-burst-ratelimit-remaining", "content-type", "location",
    "vary", "access-control-allow-origin", "access-control-allow-methods",
    "access-control-allow-headers", "access-control-expose-headers", "access-control-max-age",
    "access-control-allow-credentials", "timing-allow-origin", "x-fault", "x-mocked",
    "x-rewritten", "x-status", "x-break", "x-filtered", "content-encoding", "set-cookie", "x-forwarded-seen",
    "x-ai-ratelimit-limit-ai-proxy-openai-compatible", "x-ai-ratelimit-remaining-ai-proxy-openai-compatible",
    "x-ai-ratelimit-limit-a", "x-ai-ratelimit-remaining-a", "x-ai-ratelimit-limit-b",
    "x-ai-ratelimit-remaining-b", "x-ai-1-ratelimit-limit", "x-ai-1-ratelimit-remaining",
    "apisix-cache-status", "cache-control", "expires",
]
# Random values: only their presence is compared.
PRESENT_HEADERS = ["x-request-id", "age", "apisix-cache-key"]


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


FIXTURES = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "tests", "fixtures")
RSA_KEY = os.path.join(FIXTURES, "jwt-rs256-test.key")
RSA_PUB = os.path.join(FIXTURES, "jwt-rs256-test.pub")
OTHER_KEY = os.path.join(tempfile.gettempdir(), "conformance-other-rsa.key")


def rs256(claims, kid="k1", key=RSA_KEY, alg="RS256"):
    """An RS256 JWT signed with openssl (no Python crypto package needed)."""
    if key == OTHER_KEY and not os.path.exists(OTHER_KEY):
        subprocess.run(["openssl", "genrsa", "-out", OTHER_KEY, "2048"], check=True,
                       capture_output=True)
    head = {"alg": alg, "typ": "JWT"}
    if kid:
        head["kid"] = kid
    signing = f"{b64url(json.dumps(head).encode())}.{b64url(json.dumps(claims).encode())}"
    sig = subprocess.run(["openssl", "dgst", "-sha256", "-sign", key], input=signing.encode(),
                         capture_output=True, check=True).stdout
    return f"{signing}.{b64url(sig)}"


def basic(user_pass: str) -> str:
    return "Basic " + base64.b64encode(user_pass.encode()).decode()


def http(method, url, headers=None, body=None, timeout=5):
    """Gzip bodies are decoded: the compressed bytes differ between zlib builds."""
    # a list of byte chunks is sent chunked
    data = body.encode() if isinstance(body, str) and body else body or None
    if isinstance(data, list):
        data = iter(data)
    req = urllib.request.Request(url, method=method, headers=headers or {}, data=data)
    try:
        r = OPENER.open(req, timeout=timeout)
    except urllib.error.HTTPError as e:
        r = e
    with r:
        headers = {k.lower(): v for k, v in r.headers.items()}
        data = r.read()
        if data and headers.get("content-encoding") == "gzip":
            data = gzip.decompress(data)
        return r.status if hasattr(r, "status") else r.code, headers, data.decode(errors="replace")


def admin(base, path, value):
    # long: the first write of a consumer with secret references resolves
    # them all, and APISIX's AWS client probes the EC2 metadata on first use
    status, _, body = http("PUT", f"{base}/apisix/admin/{path}",
                           {"X-API-KEY": ADMIN_KEY, "Content-Type": "application/json"},
                           json.dumps(value), timeout=60)
    if status >= 300:
        sys.exit(f"admin {path}: {status} {body}")


VAULT = ["docker", "exec", "-e", "VAULT_ADDR=http://127.0.0.1:8200", "-e", "VAULT_TOKEN=bench-root",
         "fogw-bench-vault-1", "vault"]
SECRET_REF = "$secret://vault/bench/consumers/secmissing/key"


def secret_stores(base):
    """The values behind the secret references, then the managers' settings
    (before the consumers: a reference resolved too early stays unresolved
    for a minute)."""
    subprocess.run(VAULT + ["secrets", "enable", "-version=1", "-path=kv", "kv"], capture_output=True)
    for path, field in (("consumers/secvault", "key=vault-key-1"), ("app", "header=from-vault")):
        subprocess.run(VAULT + ["kv", "put", f"kv/apisix/{path}", field], capture_output=True, check=True)
    key = subprocess.run(["openssl", "genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048"],
                         capture_output=True, text=True, check=True).stdout
    admin(base, "secrets/vault/bench", {"uri": "http://vault:8200", "prefix": "kv/apisix",
                                        "token": "$ENV://BENCH_VAULT_TOKEN"})
    admin(base, "secrets/aws/bench", {"access_key_id": "AK", "secret_access_key": "SK",
                                      "region": "us-east-1", "endpoint_url": "http://logsink:80"})
    admin(base, "secrets/gcp/bench", {"auth_config": {
        "client_email": "bench@bench.iam.gserviceaccount.com", "private_key": key, "project_id": "bench",
        "token_uri": "http://logsink/gcp/token", "entries_uri": "http://logsink/gcp/v1"}})
    for name, plugins in (
        ("secvault", {"key-auth": {"key": "$secret://vault/bench/consumers/secvault/key"}}),
        ("secgcp", {"key-auth": {"key": "$secret://gcp/bench/bench-key"}}),
        ("secenv", {"key-auth": {"key": "$ENV://BENCH_SECRET_ENV/token"}}),
        ("secaws", {"basic-auth": {"username": "secaws", "password": "$secret://aws/bench/bench/basic/password"}}),
        ("secmissing", {"key-auth": {"key": SECRET_REF}}),
    ):
        admin(base, "consumers", {"username": name, "plugins": plugins})


def secret_routes():
    def header(ref):
        return {"response-rewrite": {"headers": {"set": {"x-rewritten": ref}}}}
    return {
        "sec-key": {"uri": "/conf/sec/key", "plugins": {"key-auth": {}}},
        "sec-basic": {"uri": "/conf/sec/basic", "plugins": {"basic-auth": {}}},
        "sec-vault": {"uri": "/conf/sec/vault", "plugins": header("$secret://vault/bench/app/header")},
        "sec-aws": {"uri": "/conf/sec/aws", "plugins": header("$secret://aws/bench/bench-raw")},
        "sec-gcp": {"uri": "/conf/sec/gcp", "plugins": header("$secret://gcp/bench/bench-conf/header")},
        "sec-env": {"uri": "/conf/sec/env", "plugins": header("$env://BENCH_SECRET_ENV/token")},
        "sec-none": {"uri": "/conf/sec/none", "plugins": header("$secret://vault/bench/app/nothing")},
    }


def secrets_crosscheck(args):
    """Secret references: both gateways answer alike, and as expected (a
    reference resolved by neither would pass a mere comparison)."""
    checks = [
        ("vault key", "/conf/sec/key", {"apikey": "vault-key-1"}, 200, None),
        ("gcp key", "/conf/sec/key", {"apikey": "gcp-key-1"}, 200, None),
        ("env key", "/conf/sec/key", {"apikey": "env-key-1"}, 200, None),
        ("aws basic", "/conf/sec/basic", {"Authorization": basic("secaws:aws-pass")}, 200, None),
        ("reference is no key", "/conf/sec/key", {"apikey": SECRET_REF}, 401, None),
        ("vault header", "/conf/sec/vault", {}, 200, "from-vault"),
        ("aws header", "/conf/sec/aws", {}, 200, "aws-raw-1"),
        ("gcp header", "/conf/sec/gcp", {}, 200, "from-gcp"),
        ("env header", "/conf/sec/env", {}, 200, "env-key-1"),
        # kept as is, then read by response-rewrite as the (empty) variable $secret
        ("unresolved header", "/conf/sec/none", {}, 200, "://vault/bench/app/nothing"),
    ]
    results = []
    for name, path, headers, status, header in checks:
        a = http("GET", args.apisix + path, headers)
        g = http("GET", args.gw + path, headers)
        seen = [(r[0], r[1].get("x-rewritten")) for r in (a, g)]
        ok = seen[0] == seen[1] == (status, header)
        results.append((f"secret {name}", ok, "" if ok else
                        f"\n       want:       {(status, header)}\n       apisix:     {seen[0]}\n       fuseone-gw: {seen[1]}"))
    return results


def normalization_routes():
    sink = {"type": "roundrobin", "nodes": {"logsink:80": 1}}
    return {
        "nz-public": {"uri": "/conf/nz/public/*", "upstream": sink},
        "nz-admin": {"uri": "/conf/nz/admin", "plugins": {"key-auth": {}}, "upstream": sink},
        "nz-health": {"uri": "/conf/nz/health", "upstream": sink},
        # parameters (lua-resty-radixtree), read back as $uri_param_*
        "nz-user": {"uri": "/conf/nz/users/:id", "plugins": {"response-rewrite": {
            "headers": {"set": {"x-rewritten": "user $uri_param_id"}}}}},
        "nz-order": {"uri": "/conf/nz/users/:id/orders/:order", "plugins": {"response-rewrite": {
            "headers": {"set": {"x-rewritten": "$uri_param_id/$uri_param_order"}}}}},
        "nz-me": {"uri": "/conf/nz/users/me", "plugins": {"response-rewrite": {
            "headers": {"set": {"x-rewritten": "me"}}}}},
        "nz-files": {"uri": "/conf/nz/files/*path", "plugins": {"response-rewrite": {
            "headers": {"set": {"x-rewritten": "file $uri_param_path"}}}}},
        "nz-mid": {"uri": "/conf/nz/mid/*/end", "plugins": {"response-rewrite": {
            "headers": {"set": {"x-rewritten": "mid"}}}}},
    }


def normalization_crosscheck(args):
    """Request paths: the route each gateway picks (its status) and the path
    the upstream gets. Traversal must not reach /admin past its key-auth."""
    paths = [
        "/conf/nz/public/x", "/conf/nz/public/../admin", "/conf/nz/public/%2e%2e/admin",
        "/conf/nz/public/%2E%2E%2Fadmin", "/conf/nz/public/..%2fadmin", "/conf/nz/public/./x",
        "/conf/nz//public/x", "/conf/nz/public/a%2Fb", "/conf/nz/%61dmin", "/conf/nz/admin/",
        "/conf/nz/ADMIN", "/conf/nz/admin;x", "/conf/nz/health", "/conf/nz/HEALTH",
        "/conf/nz/Health", "/conf/nz/health/", "/conf/nz/public/x/../../health",
        "/conf/nz/public/x/../a%20b%3Fc%25d%23e%2Bf", "/conf/nz/public/x/../%C3%A9%01",
        "/conf/nz/public/a/.?q=1", "/conf/nz/public/a/..?q=1", "/conf/nz/public/%7Euser/a+b",
        "/conf/nz/public/a%25%32%65", "/..", "/conf/../../x", "/conf/nz/public/%zz",
        "/conf/nz/public/%00", "/conf/nz/public/%2",
    ]
    results = []
    for i, path in enumerate(paths):
        for key in (None, "conf-ann-key"):
            seen = []
            for gw, base in (("apisix", args.apisix), ("gw", args.gw)):
                marker = f"nz-{RUN}-{gw}-{i}-{bool(key)}"
                headers = {"X-Nz": marker, **({"apikey": key} if key else {})}
                status, _, _ = http("POST", base + path, headers, "x")
                upstream = None
                for _ in range(10):
                    with open(LOG_FILE) as f:
                        found = [json.loads(l)["path"] for l in f if marker in l]
                    if found or status != 200:
                        upstream = found[-1] if found else None
                        break
                    time.sleep(0.1)
                seen.append((status, upstream))
            ok = seen[0] == seen[1]
            name = f"path {path}{' (key)' if key else ''}"
            results.append((name, ok, "" if ok else f"\n       apisix:     {seen[0]}\n       fuseone-gw: {seen[1]}"))
    return results


def setup(base):
    up = {"upstream_id": "bench"}
    # ai-cache starts empty (its vector indexes go too)
    subprocess.run(["docker", "exec", "fogw-bench-redis-search-1", "redis-cli", "FLUSHALL"],
                   check=True, capture_output=True)
    secret_stores(base)
    admin(base, "consumer_groups/conf-trial", {"plugins": {"limit-count": {
        "count": 1, "time_window": 60, "rejected_code": 429, "key": "consumer_name",
        "group": "conf-trial"}}})
    admin(base, "consumers", {"username": "confann", "plugins": {
        "key-auth": {"key": "conf-ann-key"},
        "basic-auth": {"username": "conf-ann", "password": "s3cret"},
        "jwt-auth": {"key": "conf-ann-jwt", "secret": "jwt-secret"},
        "hmac-auth": {"key_id": "conf-ann-hmac", "secret_key": "hmac-secret"}}})
    admin(base, "consumers", {"username": "confbob", "group_id": "conf-trial", "plugins": {
        "key-auth": {"key": "conf-bob-key"}}})
    admin(base, "consumers", {"username": "confcache", "plugins": {
        "key-auth": {"key": "conf-cache-key"}}})
    admin(base, "plugin_configs/conf-pc", {"plugins": {"key-auth": {}}})
    routes = {
        "conf-limited": {"uri": "/conf/limited", "plugins": {"limit-count": {
            "count": 2, "time_window": 60, "rejected_code": 429, "policy": "local"}}},
        "conf-rewrite": {"uri": "/conf/old/*", "plugins": {"proxy-rewrite": {
            "regex_uri": ["^/conf/old/(.*)", "/new/$1"]}}},
        # the context-path rewrite the console adds to an API; the upstream
        # answers the URI it received
        "conf-ctx": {"uri": "/conf/w2/ctx/*", "plugins": {"proxy-rewrite": {
            "regex_uri": ["^/conf/w2/ctx(?:/(.*))?$", "/conf/w2/echo/$1"]}}},
        "conf-ctx-query": {"uri": "/conf/w2/cq/*", "plugins": {"proxy-rewrite": {
            "regex_uri": ["^/conf/w2/cq/(.*)", "/conf/w2/echo/q?id=$1"]}}},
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
    routes.update(block3_routes())
    routes.update(block3b_routes())
    routes.update(block4_routes())
    routes.update(opa_routes(base))
    routes.update(block5_routes())
    routes.update(block6_routes(base))
    routes.update(block7_routes())
    routes.update(block8_routes())
    routes.update(graphql_routes())
    routes.update(threat_routes())
    routes.update(masking_routes())
    routes.update(callout_routes())
    routes.update(composition_routes())
    routes.update(meta_filter_routes())
    routes.update(otel_routes(base))
    routes.update(secret_routes())
    routes.update(normalization_routes())
    routes.update(block9_routes())
    routes.update(block9b_routes())
    routes.update(block9c_routes())
    routes.update(block9d_routes())
    routes.update(cache_routes())
    routes.update(health_routes())
    routes.update(grpc_routes())
    transcode_protos(base)
    routes.update(transcode_routes())
    routes.update(grpc_web_routes())
    routes.update(grpc_mirror_routes())
    stream_setup(base)
    for rid, route in routes.items():
        if route.pop("no_upstream", False):
            admin(base, f"routes/{rid}", route)
            continue
        admin(base, f"routes/{rid}", route if "upstream" in route else {**route, **up})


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
        # ipmatch: an address or network, or a list of them
        "w1-ipm-list": {"uri": "/conf/w1/ipm", "priority": 2,
            "vars": [["http_x_ip", "ipmatch", ["10.0.0.0/8", "192.168.1.1", "2001:db8::/32"]]],
            "plugins": {"mocking": {"response_example": "list", "response_status": 202,
                                    "content_type": "text/plain", "with_mock_header": False}}},
        "w1-ipm-not": {"uri": "/conf/w1/ipm", "priority": 1,
            "vars": [["http_x_ip", "!", "IPMATCH", "172.16.0.0/12"], ["http_x_ip", "~~", "."]],
            "plugins": {"mocking": {"response_example": "not", "response_status": 203,
                                    "content_type": "text/plain", "with_mock_header": False}}},
        "w1-ipm-any": {"uri": "/conf/w1/ipm-any", "vars": [["remote_addr", "ipmatch", ["0.0.0.0/0", "::/0"]]]},
        "w1-ipm-stable": {"uri": "/conf/w1/ipm"},
        "w1-remote": {"uri": "/conf/w1/remote", "remote_addrs": ["10.255.255.1"]},
    }


RUN = str(int(time.time()))
# kafka-logger: a topic per run, so earlier runs' messages stay out
KAFKA_TOPIC = f"bench-logs-{RUN}"
KAFKA = ["docker", "exec", "fogw-bench-kafka-1"]
ROCKETMQ = ["docker", "exec", "fogw-bench-rocketmq-broker-1", "sh", "mqadmin"]


def block3_routes():
    return {
        "b3-rr-body": {"uri": "/conf/b3/rr-body", "plugins": {"response-rewrite": {
            "body": "replaced\n", "status_code": 201, "headers": {"X-Rewritten": "yes"}}}},
        "b3-rr-headers": {"uri": "/conf/b3/rr-headers", "plugins": {"response-rewrite": {
            "headers": {"add": ["X-Rewritten: a"], "set": {"X-Status": "$status $uri"},
                        "remove": ["Content-Type"]}}}},
        "b3-rr-filter": {"uri": "/conf/b3/gz", "plugins": {"response-rewrite": {
            "filters": [{"regex": "secret", "replace": "public", "scope": "global"},
                        {"regex": "(a)(b)c", "replace": "$2$1"}]}}},
        "b3-rr-vars": {"uri": "/conf/b3/rr-vars", "plugins": {"key-auth": {}, "response-rewrite": {
            "vars": [["status", "==", 401]], "status_code": 403,
            "body": "{\"error\":\"forbidden\"}\n"}}},
        "b3-rr-b64": {"uri": "/conf/b3/rr-b64", "plugins": {"response-rewrite": {
            "body": "aGVsbG8K", "body_base64": True}}},
        "b3-breaker": {"uri": "/conf/b3/fail/*", "plugins": {"api-breaker": {
            "break_response_code": 502, "break_response_body": "open\n",
            "break_response_headers": [{"key": "X-Break", "value": "$uri"}],
            "unhealthy": {"http_statuses": [500], "failures": 2}}}},
        "b3-csrf": {"uri": "/conf/b3/csrf", "plugins": {"csrf": {"key": "conf-csrf-key"}}},
    }


def block3_cases():
    fail = f"/conf/b3/fail/{RUN}"
    forged = base64.b64encode(b'{"random":1,"expires":1,"sign":"x"}').decode()
    csrf = "apisix-csrf-token"
    return [
        ("rewrite body and status", "GET", "/conf/b3/rr-body", {}),
        ("rewrite headers", "GET", "/conf/b3/rr-headers", {}),
        ("rewrite filters", "GET", "/conf/b3/gz", {}),
        ("rewrite filters gzip", "GET", "/conf/b3/gz", {"Accept-Encoding": "gzip"}),
        ("rewrite plugin reply", "GET", "/conf/b3/rr-vars", {}),
        ("rewrite vars miss", "GET", "/conf/b3/rr-vars", {"apikey": "conf-ann-key"}),
        ("rewrite base64 body", "GET", "/conf/b3/rr-b64", {}),
        ("breaker failure #1", "GET", fail, {}),
        ("breaker failure #2", "GET", fail, {}),
        ("breaker open", "GET", fail, {}),
        ("breaker other uri", "GET", fail + "-other", {}),
        ("csrf GET", "GET", "/conf/b3/csrf", {}),
        ("csrf POST no token", "POST", "/conf/b3/csrf", {}),
        ("csrf POST no cookie", "POST", "/conf/b3/csrf", {csrf: forged}),
        ("csrf POST mismatch", "POST", "/conf/b3/csrf", {csrf: "a", "Cookie": f"{csrf}={forged}"}),
        ("csrf POST forged", "POST", "/conf/b3/csrf", {csrf: forged, "Cookie": f"{csrf}={forged}"}),
    ]


def block3b_routes():
    dead = {"nodes": {"127.0.0.1:1": 1}}
    order = {"type": "object", "required": ["item"], "properties": {
        "item": {"type": "string", "minLength": 2},
        "qty": {"type": "integer", "minimum": 1, "maximum": 10, "default": 1},
        "tags": {"type": "array", "items": {"type": "string"}, "uniqueItems": True}}}
    return {
        "b3-split": {"uri": "/conf/b3/split", "plugins": {"traffic-split": {"rules": [
            {"match": [{"vars": [["http_x_canary", "==", "1"]]}],
             "weighted_upstreams": [{"upstream": dead, "weight": 1}]}]}}},
        "b3-split-missing": {"uri": "/conf/b3/split-missing", "plugins": {"traffic-split": {"rules": [
            {"weighted_upstreams": [{"upstream_id": "conf-no-such-upstream"}]}]}}},
        "b3-validate": {"uri": "/conf/b3/validate", "plugins": {"request-validation": {
            "body_schema": order, "header_schema": {"required": ["x-client"]}}}},
        "b3-validate-form": {"uri": "/conf/b3/validate-form", "plugins": {"request-validation": {
            "body_schema": {"properties": {"a": {"type": "string", "enum": ["1", "2"]}}},
            "rejected_code": 422, "rejected_msg": "bad form"}}},
        "b3-client-control": {"uri": "/conf/b3/small", "plugins": {"client-control": {
            "max_body_size": 10}}},
        "b3-hmac": {"uri": "/conf/b3/hmac", "plugins": {"hmac-auth": {}}},
        "b3-hmac-body": {"uri": "/conf/b3/hmac-body", "plugins": {"hmac-auth": {
            "validate_request_body": True, "signed_headers": ["date", "digest"]}}},
    }


def opa_routes(base):
    """opa against a real OPA server (opa/bench.rego). The upstream answers
    X-User-ID under /conf/b4/."""
    admin(base, "services/conf-opa-svc", {"name": "opasvc", "desc": "for opa",
                                          "upstream_id": "bench"})
    opa = lambda policy, **extra: {"host": "http://opa:8181", "policy": policy, **extra}
    return {
        "b4-opa": {"uri": "/conf/b4/opa", "plugins": {"opa": opa(
            "bench/decide", send_headers_upstream=["X-User-ID", "X-Missing"])}},
        "b4-opa-echo": {"uri": "/conf/b4/opa-echo", "name": "opa echo", "plugins": {
            "opa": opa("bench/echo")}},
        "b4-opa-echo-all": {"uri": "/conf/b4/opa-echo-all", "service_id": "conf-opa-svc",
                            "labels": {"team": "a"}, "plugins": {
            "key-auth": {}, "opa": opa("bench/echo", with_route=True, with_service=True,
                                       with_consumer=True)}},
        "b4-opa-echo-anon": {"uri": "/conf/b4/opa-echo-anon", "plugins": {
            "opa": opa("bench/echo", with_route=True, with_service=True, with_consumer=True)}},
        "b4-opa-undefined": {"uri": "/conf/b4/opa-undefined", "plugins": {
            "opa": opa("bench/nothing/here")}},
        "b4-opa-noallow": {"uri": "/conf/b4/opa-noallow", "plugins": {
            "opa": opa("bench/noallow")}},
        "b4-opa-down": {"uri": "/conf/b4/opa-down", "plugins": {"opa": {
            "host": "http://127.0.0.1:1", "policy": "bench/decide", "timeout": 500}}},
    }


def block4_routes():
    fa = {"uri": "http://upstream/auth/check", "request_headers": ["Authorization"],
          "upstream_headers": ["X-User-ID"], "extra_headers": {"X-Extra": "$route_id"},
          "client_headers": ["WWW-Authenticate", "X-Forwarded-Seen", "Location"]}
    down = {"uri": "http://127.0.0.1:1/auth", "upstream_headers": ["X-User-ID"]}
    gz = {"types": ["application/json"], "min_length": 1, "vary": True}
    return {
        "b4-gzip": {"uri": "/conf/b4/gz", "plugins": {"gzip": gz}},
        "b4-gzip-default": {"uri": "/conf/b4/gz-default", "plugins": {"gzip": {}}},
        "b4-gzip-min": {"uri": "/conf/b4/gz-min", "plugins": {"gzip": {**gz, "min_length": 100}}},
        "b4-gzip-blocked": {"uri": "/conf/b4/gz-blocked", "plugins": {"gzip": {"types": "*"},
            "uri-blocker": {"block_rules": ["blocked"], "rejected_code": 403}}},
        "b4-gzip-fail": {"uri": "/conf/b4/gz-fail", "plugins": {"gzip": {"types": "*", "min_length": 1},
            "proxy-rewrite": {"uri": "/conf/b3/fail"}}},
        "b4-log-full": {"uri": "/conf/b4/log-full", "plugins": {"key-auth": {}, "http-logger": {
            "uri": "http://logsink/full", "batch_max_size": 1, "include_req_body": True,
            "include_resp_body": True, "auth_header": "Bearer t"}}},
        "b4-log-fmt": {"uri": "/conf/b4/log-fmt", "plugins": {"http-logger": {
            "uri": "http://logsink/fmt", "batch_max_size": 1, "concat_method": "new_line",
            "log_format": LOG_FORMAT}}},
        "b4-log-extra": {"uri": "/conf/b4/log-extra", "plugins": {"http-logger": {
            "uri": "http://logsink/extra", "batch_max_size": 1,
            "log_format_extra": {"probe": "$http_x_probe", "route_id": "overridden"}}}},
        "b4-log-tcp": {"uri": "/conf/b4/log-tcp", "plugins": {"tcp-logger": {
            "host": "logsink", "port": 5140, "batch_max_size": 1,
            "log_format": {"probe": "$http_x_probe", "st": "$status", "u": "$uri"}}}},
        "b4-log-udp": {"uri": "/conf/b4/log-udp", "plugins": {"udp-logger": {
            "host": "logsink", "port": 5140, "batch_max_size": 1}}},
        "b4-log-file": {"uri": "/conf/b4/log-file", "plugins": {"file-logger": {
            "path": "/logs/file.log", "include_resp_body": True}}},
        "b4-log-es": {"uri": "/conf/b4/log-es", "plugins": {"elasticsearch-logger": {
            "endpoint_addr": "http://logsink/es", "field": {"index": "logs-{%Y}-$host"},
            "auth": {"username": "u", "password": "p"}, "headers": {"X-Tenant": "t"},
            "batch_max_size": 1, "log_format": {"probe": "$http_x_probe", "st": "$status"}}}},
        "b4-log-ch": {"uri": "/conf/b4/log-ch", "plugins": {"clickhouse-logger": {
            "endpoint_addr": "http://logsink/ch", "user": "u", "password": "p",
            "database": "d", "logtable": "t", "batch_max_size": 1,
            "log_format": {"probe": "$http_x_probe", "u": "$uri"}}}},
        "w3-log-sw": {"uri": "/conf/w3/log-sw", "plugins": {"proxy-rewrite": {"uri": "/conf/w3/rewritten"},
            "skywalking-logger": {"endpoint_addr": "http://logsink:80/ignored", "batch_max_size": 1,
                                  "service_name": "bench", "service_instance_name": "edge"}}},
        "w3-log-sls": {"uri": "/conf/w3/log-sls", "plugins": {"sls-logger": {
            "host": "logsink", "port": 5141, "project": "proj", "logstore": "store",
            "access_key_id": "id", "access_key_secret": "secret", "ssl_verify": False,
            "batch_max_size": 1, "include_req_body": True}}},
        "w3-log-kafka": {"uri": "/conf/w3/log-kafka", "plugins": {"kafka-logger": {
            "brokers": [{"host": "kafka", "port": 9092}], "kafka_topic": KAFKA_TOPIC,
            "key": "user-1", "batch_max_size": 1, "include_req_body": True}}},
        "w3-log-kafka-origin": {"uri": "/conf/w3/log-kafka-origin", "plugins": {"kafka-logger": {
            "broker_list": {"kafka": 9092}, "kafka_topic": KAFKA_TOPIC, "key": "origin",
            "meta_format": "origin", "include_req_body": True, "batch_max_size": 1}}},
        "w3-log-kafka-sasl": {"uri": "/conf/w3/log-kafka-sasl", "plugins": {"kafka-logger": {
            "brokers": [{"host": "kafka", "port": 9094,
                         "sasl_config": {"mechanism": "PLAIN", "user": "bench", "password": "bench-secret"}}],
            "kafka_topic": KAFKA_TOPIC, "key": "sasl", "batch_max_size": 1,
            "log_format": {"probe": "$http_x_probe", "u": "$uri", "st": "$status"}}}},
        "w3-log-rocketmq": {"uri": "/conf/w3/log-rocketmq", "plugins": {"rocketmq-logger": {
            "nameserver_list": ["rocketmq-namesrv:9876"], "topic": KAFKA_TOPIC, "key": "user-1",
            "tag": "bench", "batch_max_size": 1, "include_req_body": True}}},
        "w3-log-rocketmq-origin": {"uri": "/conf/w3/log-rocketmq-origin", "plugins": {"rocketmq-logger": {
            "nameserver_list": ["rocketmq-namesrv:9876"], "topic": KAFKA_TOPIC, "key": "origin",
            "meta_format": "origin", "include_req_body": True, "batch_max_size": 1}}},
        "b4-mirror": {"uri": "/conf/b4/mirror", "plugins": {"proxy-mirror": {
            "host": "http://upstream", "path": "/conf/b4/sink", "sample_ratio": 1}}},
        "b4-mirror-prefix": {"uri": "/conf/b4/mirror-prefix", "plugins": {"proxy-mirror": {
            "host": "http://upstream", "path_concat_mode": "prefix", "path": "/conf/b4"}}},
        "b4-fa": {"uri": "/conf/b4/fa", "plugins": {"forward-auth": fa}},
        "b4-fa-post": {"uri": "/conf/b4/fa-post", "plugins": {"forward-auth": {
            **fa, "request_method": "POST"}}},
        "b4-fa-down": {"uri": "/conf/b4/fa-down", "plugins": {"forward-auth": {
            **down, "status_on_error": 503}}},
        "b4-fa-degrade": {"uri": "/conf/b4/fa-degrade", "plugins": {"forward-auth": {
            **down, "allow_degradation": True}}},
    }


def graphql_routes():
    g = lambda path, plugins: {"uri": f"/conf/w2/gql/{path}", "plugins": plugins}
    return {
        "w2-depth": g("depth", {"graphql-depth-limit": {"max_depth": 3}}),
        "w2-depth-log": g("depth-log", {"graphql-depth-limit": {"max_depth": 1, "action": "log"}}),
        "w2-cx": g("cx", {"graphql-complexity": {"max_complexity": 5,
            "field_costs": {"posts": 3, "free": 0}}}),
        "w2-cx-list": g("cx-list", {"graphql-complexity": {"max_complexity": 50,
            "list_size_argument": "limit"}}),
        "w2-intro": g("intro", {"graphql-introspection-guard": {
            "allowed_operation_names": ["IntrospectionQuery"]}}),
        "w2-intro-off": g("intro-off", {"graphql-introspection-guard": {"block_introspection": False}}),
        "w2-allow": g("allow", {"graphql-allowlist": {"enforce": True, "allowed_queries": [
            {"name": "me", "hash": hashlib.md5(b"{ me { id } }").hexdigest()}]}}),
        "w2-allow-log": g("allow-log", {"graphql-allowlist": {}}),
        "w2-fuzz": g("fuzz", {"graphql-complexity": {"max_complexity": 1, "list_size_argument": "n",
            "field_costs": {"b": 2}}, "graphql-depth-limit": {"max_depth": 100}}),
        "w2-all": g("all", {"graphql-depth-limit": {"max_depth": 2},
            "graphql-complexity": {"max_complexity": 3},
            "graphql-introspection-guard": {}}),
    }


def graphql_cases():
    q = lambda query, **extra: json.dumps({"query": query, **extra})
    post = lambda name, path, body, ct="application/json": (
        name, "POST", f"/conf/w2/gql/{path}", {"Content-Type": ct}, body)
    deep = "{ a { b { c { d } } } }"
    return [
        post("gql depth ok", "depth", q("{ a { b { c } } }")),
        post("gql depth exceeded", "depth", q(deep)),
        post("gql depth braces in strings", "depth", q('{ a(s: "{{{{\\"{") { b } }')),
        post("gql depth log only", "depth-log", q(deep)),
        post("gql not json", "depth", "{ a { b { c { d } } } }", "text/plain"),
        post("gql no query", "depth", json.dumps({"variables": {}})),
        post("gql query not a string", "depth", json.dumps({"query": 5})),
        post("gql json string", "depth", json.dumps("x")),
        post("gql json number", "depth", "5"),
        ("gql GET no body", "GET", "/conf/w2/gql/depth?query={a{b{c{d}}}}", {}),
        post("gql complexity ok", "cx", q("{ me { id name } }")),
        post("gql complexity exceeded", "cx", q("{ me { id name posts { title } } }")),
        post("gql complexity zero cost", "cx", q("query Q { free free free free free free me }")),
        post("gql complexity commas", "cx", q("{a,b,c,d,e,f}")),
        post("gql complexity list arg", "cx-list", q("{ users(limit: 10) { id name } other }")),
        post("gql complexity list later", "cx-list",
             q("{ a b c d e f g h i j k { x(limit: 9) } }")),
        post("gql complexity huge list", "cx-list", q("{ u(limit: 99999999999999999999) { id } }")),
        post("gql introspection blocked", "intro", q("{ __schema { types { name } } }")),
        post("gql introspection __type", "intro", q('{ __type(name: "User") { name } }')),
        post("gql introspection allowed name", "intro",
             q("query IntrospectionQuery { __schema { types { name } } }")),
        post("gql introspection allowed by field", "intro",
             q("{ __schema { types { name } } }", operationName="IntrospectionQuery")),
        post("gql introspection other name", "intro",
             q("query IntrospectionQuery { __schema { types { name } } }", operationName="Other")),
        post("gql introspection null name", "intro",
             q("query IntrospectionQuery { __schema { a } }", operationName=None)),
        post("gql introspection plain query", "intro", q("{ me { id } }")),
        post("gql introspection off", "intro-off", q("{ __schema { a } }")),
        post("gql allowlist known", "allow", q("  {  me\n {\tid }   }  ")),
        post("gql allowlist unknown", "allow", q("{ me { id name } }")),
        post("gql allowlist log only", "allow-log", q("{ anything }")),
        post("gql all depth first", "all", q("{ __schema { a { b } } }")),
        post("gql all complexity", "all", q("{ a b c d }")),
        post("gql all introspection", "all", q("{ __type }")),
    ]


def threat_routes():
    t = lambda path, conf: {"uri": f"/conf/w2/tp/{path}", "plugins": {"threat-protection": conf}}
    return {
        "w2-tp": t("default", {}),
        "w2-tp-limits": t("limits", {"json": {"max_depth": 3, "max_array_length": 3,
            "max_object_entries": 3, "max_string_length": 5, "max_body_size": 200}}),
        "w2-tp-headers": t("headers", {"injection": {"scan_headers": True}}),
        "w2-tp-off": t("off", {"injection": {"sql_injection": False, "xss": False}}),
        "w2-tp-xss-only": t("xss-only", {"injection": {"sql_injection": False, "scan_query": False}}),
        "w2-tp-log": t("log", {"action": "log", "json": {"max_body_size": 10}}),
    }


def threat_cases():
    js = {"Content-Type": "application/json"}
    get = lambda name, path, headers=None: (name, "GET", f"/conf/w2/tp/{path}", headers or {})
    post = lambda name, path, body, headers=js: (name, "POST", f"/conf/w2/tp/{path}", headers, body)
    deep = lambda n: "[" * n + "]" * n
    return [
        get("tp clean", "default?q=hello&page=2"),
        get("tp sql or", "default?user=%27%20OR%201%3D1"),
        get("tp sql union", "default?q=1+UNION+SELECT+password"),
        get("tp sql comment", "default?q=a--%20b"),
        get("tp sql sleep case", "default?q=SlEeP(5)"),
        get("tp xss script", "default?q=%3Cscript%3Ealert(1)"),
        get("tp xss onerror", "default?q=x%20onerror%3Dalert"),
        get("tp xss document", "default?q=document.cookie"),
        get("tp valueless arg", "default?%3Cscript%3E"),
        get("tp repeated arg", "default?a=1&a=%3Cscript"),
        get("tp header ignored", "default", {"X-Q": "<script>"}),
        get("tp header scanned", "headers", {"X-Q": "<script>"}),
        get("tp header sql", "headers", {"X-Q": "1; DROP TABLE x"}),
        get("tp header ok", "headers", {"X-Q": "plain value"}),
        get("tp patterns off", "off?q=%3Cscript%3E%27%20OR%201%3D1"),
        get("tp xss only query off", "xss-only?q=%3Cscript%3E"),
        post("tp xss only body", "xss-only", '{"a":"<iframe src=x>"}'),
        post("tp xss only sql body", "xss-only", '{"a":"x UNION SELECT y"}'),
        post("tp body clean", "default", '{"a":[1,2,{"b":"c"}]}'),
        post("tp body sql", "default", '{"q":"1 UNION SELECT 2"}'),
        post("tp body xss", "default", "<svg x onload=1>", {"Content-Type": "text/plain"}),
        post("tp body newline dot", "default", "/* a\n b */", {"Content-Type": "text/plain"}),
        post("tp json depth", "limits", '{"a":{"b":{"c":1}}}'),
        post("tp json depth ok", "limits", '{"a":{"b":1}}'),
        post("tp json array", "limits", "[1,2,3,4]"),
        post("tp json entries", "limits", '{"a":1,"b":2,"c":3,"d":4}'),
        post("tp json string", "limits", '["abcdef"]'),
        post("tp json key", "limits", '{"abcdef":1}'),
        post("tp json not json type", "limits", '{"a":{"b":{"c":1}}}', {"Content-Type": "text/plain"}),
        post("tp json charset", "limits", '{"a":{"b":{"c":1}}}',
             {"Content-Type": "application/json; charset=utf-8"}),
        post("tp json invalid", "limits", '{"a":{"b":{"c":', js),
        post("tp body too large", "limits", "x" * 201, {"Content-Type": "text/plain"}),
        post("tp body at limit", "limits", "x" * 200, {"Content-Type": "text/plain"}),
        post("tp json very deep", "default", deep(30)),
        post("tp json deeper than cjson", "default", deep(1001)),
        post("tp json just under cjson", "default", deep(999)),
        post("tp json at cjson limit", "default", deep(1000)),
        post("tp log only", "log", '{"q":"<script>"}'),
        get("tp log only query", "log?q=%3Cscript%3E"),
    ]


# logsink answers POSTs to /echo with their body and content type
ECHO_SINK = {"type": "roundrobin", "nodes": {"logsink:80": 1}}


def masking_routes():
    m = lambda path, conf: {"uri": f"/conf/w2/dm/{path}", "plugins": {"data-masking": conf}}
    rules = [
        {"path": "$.cpf"}, {"path": "$.email", "strategy": "email"},
        {"path": "$.phone", "strategy": "phone"},
        {"path": "$.card", "strategy": "partial"}, {"path": "$.n", "strategy": "partial", "visible_chars": 2},
        {"path": "$.nil", "replacement": "[null]"}, {"path": "$.short", "strategy": "partial"},
        {"path": "$.url", "strategy": "hash"}, {"path": "$.pi", "strategy": "partial"},
        {"path": "$.data[*].email", "strategy": "email"}, {"path": "$.tags[*]", "replacement": "[x]"},
        {"path": "$.deep.inner.secret", "strategy": "hash"}, {"path": "$.missing.path"},
        {"path": "$.ok", "strategy": "email"}, {"path": "$.uni", "strategy": "partial"},
        {"path": "$.empty[*]"}, {"path": "$"},
    ]
    return {
        "w2-dm": m("all", {"rules": rules}),
        "w2-dm-debug": m("debug", {"rules": [{"path": "$.cpf"}], "enabled_for_debug": True}),
        "w2-dm-types": m("types", {"rules": [{"path": "$.cpf"}], "content_types": ["text/html"]}),
        "w2-dm-wild": m("wild", {"rules": [{"path": "$.data[*]"}, {"path": "deep.inner"},
                                           {"path": "$.obj[*]"}, {"path": "$.phone[*]"}]}),
        "w2-dm-phones": {"uri": "/conf/w2/dmp/*", "upstream": ECHO_SINK, "plugins": {"data-masking": {"rules": [
            {"path": "$.a", "strategy": "phone"}, {"path": "$.b", "strategy": "phone"},
            {"path": "$.c", "strategy": "phone"}, {"path": "$.d", "strategy": "phone"},
            {"path": "$.e", "strategy": "email"}, {"path": "$.f", "strategy": "email"},
            {"path": "$.g", "strategy": "partial", "visible_chars": 10}]}},
        },
    }


def masking_cases():
    return [
        ("dm strategies", "GET", "/conf/w2/dm/all", {}),
        ("dm debug bypass", "GET", "/conf/w2/dm/debug", {"X-FuseOne-Debug": "1"}),
        ("dm debug not asked", "GET", "/conf/w2/dm/debug", {}),
        ("dm other content type", "GET", "/conf/w2/dm/types", {}),
        ("dm wildcards", "GET", "/conf/w2/dm/wild", {}),
        ("dm HEAD", "HEAD", "/conf/w2/dm/all", {}),
        ("dm not json", "POST", "/conf/w2/dmp/echo", {"Content-Type": "application/json"}, "not json"),
        ("dm empty body", "POST", "/conf/w2/dmp/echo", {"Content-Type": "application/json"}),
        ("dm root array", "POST", "/conf/w2/dmp/echo", {"Content-Type": "application/json"}, '[{"a":"1"}]'),
        ("dm phones and emails", "POST", "/conf/w2/dmp/echo", {"Content-Type": "application/json"},
         '{"a":"+55 (11) 9876-5432","b":"1234","c":"11987654321","d":"x+1-2-3-4-5",'
         '"e":"@nowhere","f":"j@x","g":"short"}'),
    ]


CALLOUT = "http://logsink/callout"


def callout_routes():
    c = lambda path, conf: {"uri": f"/conf/w2/co/{path}", "plugins": {"http-callout": conf}}
    extract = [{"source": "$.user.id", "target_header": "X-User"},
               {"source": "$.items[*].id", "target_header": "X-Item"},
               {"source": "$.n", "target_header": "X-N"}, {"source": "$.pi", "target_header": "X-Pi"},
               {"source": "$.flag", "target_header": "X-Flag"}, {"source": "$.off", "target_header": "X-Off"},
               {"source": "$.nil", "target_header": "X-Nil"},
               {"source": "s", "target_header": "X-S"}, {"source": "$.missing.x", "target_header": "X-Q"},
               {"source": "$.s[*]", "target_header": "X-All-Present"}]
    down = "http://callout-nowhere.invalid/x"
    return {
        "w2-co": c("extract", {"uri": CALLOUT + "/ok?id=$arg_id&t=$http_x_tenant&none=$nope",
            "headers": {"X-Tenant": "$http_x_tenant", "X-Num": 5, "X-Route": "$uri"},
            "extract": extract}),
        "w2-co-post": c("post", {"uri": CALLOUT + "/post", "method": "POST",
            "body": '{"path":"$uri","m":"$request_method","q":"$args"}',
            "headers": {"Content-Type": "application/x-custom"}}),
        "w2-co-put": c("put", {"uri": CALLOUT + "/put", "method": "PUT"}),
        "w2-co-401": c("401", {"uri": CALLOUT + "/status/401", "extract": extract}),
        "w2-co-err": c("err", {"uri": CALLOUT + "/status/500", "exit_on_error": True}),
        "w2-co-err-down": c("err-down", {"uri": down, "exit_on_error": True,
            "error_status": 502, "error_message": "callout down"}),
        "w2-co-status": c("status", {"uri": CALLOUT + "/status/401", "exit_on_status": [401, 403],
            "error_status": 401, "error_message": "nope"}),
        "w2-co-status-other": c("status-other", {"uri": CALLOUT + "/status/500",
            "exit_on_status": [401]}),
        "w2-co-status-down": c("status-down", {"uri": down, "exit_on_status": [401],
            "exit_on_error": True}),
        "w2-co-ssrf": c("ssrf", {"uri": "http://10.1.2.3/x", "exit_on_error": True}),
        "w2-co-ssrf-embedded": c("ssrf-embedded", {"uri": "http://a.192.168.0.1.nip.io/x",
            "exit_on_error": True}),
        "w2-co-ssrf-var": c("ssrf-var", {"uri": "http://$http_x_target/x", "exit_on_error": True}),
        "w2-co-notjson": c("notjson", {"uri": CALLOUT + "/notjson", "extract": extract}),
        "w2-co-slow": c("slow", {"uri": CALLOUT + "/slow", "read_timeout": 500, "exit_on_error": True}),
        "w2-co-fire": c("fire", {"uri": CALLOUT + "/fire?u=$uri", "fire_and_forget": True,
            "method": "POST", "body": "$uri", "headers": {"X-Raw": "$uri"}}),
        "w2-co-fire-ssrf": c("fire-ssrf", {"uri": "http://127.0.0.1/x", "fire_and_forget": True}),
        "w2-co-cache": c("cache", {"uri": CALLOUT + "/cached?id=$arg_id", "cache_ttl": 60,
            "extract": [{"source": "$.query", "target_header": "X-User"}]}),
    }


def callout_cases():
    get = lambda name, path, headers=None: (name, "GET", f"/conf/w2/co/{path}", headers or {})
    run = str(time.time_ns())
    return [
        get("callout extract", "extract?id=7", {"X-Tenant": "acme", "X-User": "spoof"}),
        get("callout POST", "post?a=1"),
        get("callout PUT", "put"),
        get("callout 401 continues", "401"),
        get("callout exit on error", "err"),
        get("callout exit when down", "err-down"),
        get("callout exit on status", "status"),
        get("callout other status", "status-other"),
        get("callout status mode down", "status-down"),
        get("callout SSRF literal", "ssrf"),
        get("callout SSRF embedded", "ssrf-embedded"),
        get("callout SSRF from a var", "ssrf-var", {"X-Target": "192.168.1.1"}),
        get("callout var host public", "ssrf-var", {"X-Target": "callout-nowhere.invalid"}),
        get("callout not json", "notjson"),
        get("callout read timeout", "slow"),
        get("callout fire and forget", "fire"),
        get("callout fire SSRF", "fire-ssrf"),
        get("callout cached", f"cache?id={run}"),
        get("callout cached again", f"cache?id={run}"),
    ]


def composition_routes():
    c = lambda path, conf: {"uri": f"/conf/w2/ac/{path}", "plugins": {"api-composition": conf}}
    extract = [{"source": "$.user.id", "target": "uid"}, {"source": "$.items[*]", "target": "items"},
               {"source": "$.n", "target": "n"}, {"source": "$.pi", "target": "pi"},
               {"source": "$.nil", "target": "nil"}, {"source": "$.off", "target": "off"},
               {"source": "$.items[*].id", "target": "none"}, {"source": "$.items.2.id", "target": "second"},
               {"source": "items.1", "target": "first"}, {"source": "$.user.1", "target": "none2"},
               {"source": "$.empty[*]", "target": "empty"}, {"source": "$.user[*]", "target": "uw"}]
    steps = [
        {"id": "u", "uri": CALLOUT + "/ok?id=$arg_id", "extract": extract},
        {"id": "p", "uri": CALLOUT + "/p?u=$ctx.uid&n=$ctx.n&pi=$ctx.pi&off=$ctx.off&r=$uri",
         "method": "POST", "headers": {"X-U": "$ctx.uid", "X-Items": "$ctx.items"},
         "body": '{"items":$ctx.items,"nil":"$ctx.nil","first":$ctx.first,"x":"$ctx.x$ctx"}'},
        {"id": "t", "uri": CALLOUT + "/notjson"},
        {"id": "e", "uri": CALLOUT + "/empty"},
        {"id": "f", "uri": CALLOUT + "/false"},
        {"id": "s", "uri": CALLOUT + "/status/500"},
        {"id": "h", "uri": CALLOUT + "/head", "method": "HEAD"},
        {"id": "put", "uri": CALLOUT + "/put", "method": "PUT", "headers": {"Content-Type": "text/x"}},
    ]
    template = ('{"uid": "$ctx.uid", "items": $ctx.items, "p": $ctx.p, "t": "$ctx.t", "e": "$ctx.e",'
                ' "f": "$ctx.f", "s": $ctx.s, "second": $ctx.second, "empty": $ctx.empty, "uw": $ctx.uw,'
                ' "none": "$ctx.none", "h": "$ctx.h", "uri": "$uri", "arg": "$arg_id"}')
    abort = lambda uri, **kw: {"steps": [{"id": "x", "uri": uri, "on_error": "abort", **kw},
                                         {"id": "after", "uri": CALLOUT + "/after"}]}
    return {
        "w2-ac-seq": c("seq", {"steps": steps, "response_template": template}),
        "w2-ac-all": c("all", {"steps": steps}),
        "w2-ac-par": c("par", {"steps": steps, "execution": "parallel", "response_template": template}),
        "w2-ac-text": c("text", {"steps": [{"id": "u", "uri": CALLOUT + "/ok", "extract": extract}],
            "response_template": "uid=$ctx.uid first=$ctx.first pi=$ctx.pi nil=$ctx.nil off=$ctx.off "
                                 "missing=$ctx.missing uri=$uri raw=$ctx $1 $ctx.9",
            "response_status": 203, "response_content_type": "text/plain"}),
        "w2-ac-raw": c("raw", {"steps": [{"id": "r", "uri": CALLOUT + "/raw"},
                                         {"id": "o", "uri": CALLOUT + "/one"}]}),
        "w2-ac-onetext": c("onetext", {"steps": [{"id": "o", "uri": CALLOUT + "/one"}],
            "response_template": "o=$ctx.o", "response_content_type": "text/plain"}),
        "w2-ac-false": c("false", {"steps": [{"id": "o", "uri": CALLOUT + "/one"}],
            "response_template": "false"}),
        "w2-ac-fallback": c("fallback", {"steps": [
            {"id": "a", "uri": "http://callout-nowhere.invalid/x"},
            {"id": "b", "uri": "http://logsink:1/x", "on_error": "fallback", "fallback_value": '{"d": 1}'},
            {"id": "c", "uri": "http://10.0.0.1/x", "on_error": "fallback", "fallback_value": "false"},
            {"id": "d", "uri": "$arg_nope", "on_error": "fallback"},
            {"id": "e", "uri": "$arg_nope", "on_error": "fallback", "fallback_value": "null"},
            {"id": "f", "uri": "$arg_nope", "on_error": "fallback", "fallback_value": "[]"}]}),
        "w2-ac-dns": c("dns", abort("http://callout-nowhere.invalid/x")),
        "w2-ac-refused": c("refused", abort("http://logsink:1/x")),
        "w2-ac-ssrf": c("ssrf", abort("http://10.1.2.3/x")),
        "w2-ac-ssrf-name": c("ssrf-name", abort("http://10.1.2.3.invalid/x")),
        "w2-ac-ssrf-var": c("ssrf-var", abort("http://$http_x_target/x")),
        "w2-ac-empty": c("empty", abort("$arg_u")),
        "w2-ac-baduri": c("baduri", abort("ftp://logsink/x")),
        "w2-ac-slow": c("slow", abort(CALLOUT + "/slow", timeout=500)),
        "w2-ac-par-abort": c("par-abort", {"execution": "parallel", "steps": [
            {"id": "ok", "uri": CALLOUT + "/one"},
            {"id": "x", "uri": "http://10.1.2.3/x", "on_error": "abort"}]}),
    }


OTEL_METADATA = {
    "collector": {"address": "logsink:80", "request_headers": {"X-Bench": "otel"}},
    "resource": {"service.name": "bench", "env": "conf", "n": 1, "on": True},
    "batch_span_processor": {"inactive_timeout": 0.2, "batch_timeout": 0.4},
    "trace_id_source": "x-request-id", "set_ngx_var": True,
}


def otel_routes(base):
    admin(base, "plugin_metadata/opentelemetry", OTEL_METADATA)
    admin(base, "services/conf-ot-svc", {"name": "otsvc"})
    on = {"sampler": {"name": "always_on"}}
    r = lambda path, plugins, **kw: {"uri": f"/conf/w2/ot/{path}", "upstream": ECHO_SINK,
                                     "plugins": plugins, **kw}
    return {
        "w2-ot-on": r("on/*", {"fuseone-timing": {}, "proxy-rewrite": {"headers": {"set": {"x-rw": "1"}}},
            "opentelemetry": {**on,
                "additional_attributes": ["route_id", "upstream_status", "upstream_addr", "nope",
                                          "http_x_tenant", "upstream_response_time"],
                "additional_header_prefix_attributes": ["x-t*", "X_Other", "missing", "X-*"]}},
            name="ot-on"),
        "w2-ot-off": r("off", {"opentelemetry": {}}),
        "w2-ot-parent": r("parent", {"opentelemetry": {"sampler": {"name": "parent_base"}}}),
        "w2-ot-ratio": r("ratio", {"opentelemetry": {"sampler": {"name": "trace_id_ratio",
                                                                  "options": {"fraction": 0.5}}}}),
        "w2-ot-svc": r("svc", {"opentelemetry": on}, service_id="conf-ot-svc"),
        "w2-ot-key": r("key", {"key-auth": {}, "opentelemetry": on}),
        "w2-ot-fault": r("fault", {"opentelemetry": on, "fault-injection": {"abort": {
            "http_status": 503, "body": "down"}}}),
        "w2-ot-down": {"uri": "/conf/w2/ot/down", "upstream": {"type": "roundrobin",
            "nodes": {"logsink:1": 1}}, "plugins": {"opentelemetry": on}},
    }


def otel_crosscheck(args):
    """The spans each gateway exports, and the trace context its upstream
    gets, for the same requests (trace ids differ per gateway)."""
    import secrets
    span_id = "b7ad6b7169203331"
    # (name, path, headers(tid), sampled): tid is the trace id to expect
    cases = [
        ("sampled", "on/a?q=1", lambda t: {"X-Request-Id": t.upper(), "X-Tenant": "acme",
                                           "X-Other": "o", "User-Agent": "bench"}, True),
        ("remote parent", "on/b", lambda t: {"traceparent": f"00-{t}-{span_id}-00",
                                             "tracestate": "a=1, b=2", "User-Agent": "bench"}, True),
        ("bad tracestate", "on/b", lambda t: {"traceparent": f"00-{t}-{span_id}-01",
                                              "tracestate": "A=1", "User-Agent": "bench"}, True),
        ("always off", "off", lambda t: {"X-Request-Id": t}, False),
        ("parent sampled", "parent", lambda t: {"traceparent": f"00-{t}-{span_id}-01"}, True),
        ("parent not sampled", "parent", lambda t: {"traceparent": f"00-{t}-{span_id}-00"}, False),
        ("no parent", "parent", lambda t: {"X-Request-Id": t}, False),
        ("ratio low", "ratio", lambda t: {"X-Request-Id": "00000001" + t[8:]}, True),
        ("ratio high", "ratio", lambda t: {"X-Request-Id": "ffffffff" + t[8:]}, False),
        ("service", "svc", lambda t: {"X-Request-Id": t}, True),
        ("plugin reply", "key", lambda t: {"X-Request-Id": t}, True),
        ("plugin 5xx", "fault", lambda t: {"X-Request-Id": t}, True),
        ("upstream down", "down", lambda t: {"X-Request-Id": t}, True),
    ]
    checks = []
    for name, path, headers, sampled in cases:
        seen = {}
        for gw, base in (("apisix", args.apisix), ("fuseone-gw", args.gw)):
            tid = secrets.token_hex(16)
            h = headers(tid)
            tid = h.get("X-Request-Id", tid).lower()
            offset = os.path.getsize(LOG_FILE)
            status, _, body = http("GET", f"{base}/conf/w2/ot/{path}", h)
            span = None
            for _ in range(20 if sampled else 8):
                time.sleep(0.15)
                with open(LOG_FILE) as f:
                    f.seek(offset)
                    for line in f:
                        rec = json.loads(line)
                        if rec["path"] == "/v1/traces":
                            for sp in json.loads(rec["body"]):
                                if sp["trace_id"] == tid:
                                    span = (sp, rec["headers"])
                if span:
                    break
            upstream = json.loads(body) if status == 200 else {}
            seen[gw] = otel_comparable(status, span, upstream, tid)
        ok = seen["apisix"] == seen["fuseone-gw"]
        detail = "" if ok else f"\n       apisix:     {seen['apisix']}\n       fuseone-gw: {seen['fuseone-gw']}"
        checks.append((f"otel {name}", ok, detail))
    return checks


def otel_comparable(status, found, upstream, tid):
    out = {"status": status}
    parent = upstream.get("traceparent")
    out["tracestate"] = upstream.get("tracestate")
    if not found:
        # not sampled: the context still goes upstream, flags 00
        out["traceparent"] = parent and re.sub(r"-[0-9a-f]{16}-", "-SPAN-", parent.replace(tid, "TID"))
        return out
    span, headers = found
    if parent:
        out["traceparent"] = parent.replace(tid, "TID").replace(span["span_id"], "SPAN")
    out["collector headers"] = {k: headers.get(k) for k in ("content-type", "x-bench")}
    attrs = dict(span["attributes"])
    for k in ("upstream_response_time", "fuseone.rewrite_ms", "fuseone.access_plus_upstream_ms",
              "fuseone.header_filter_ms", "fuseone.plugin_timing"):
        if k in attrs:
            attrs[k] = "SET"
    resource = {k: v for k, v in span["resource"].items() if not k.startswith("telemetry.sdk.")}
    resource["hostname"] = "SET" if resource.get("hostname") else None
    out.update({k: span[k] for k in ("name", "kind", "trace_state", "parent_span_id", "status")})
    out.update(attributes=attrs, resource=resource, timed=span["end"] >= span["start"] > 0)
    return out


def composition_cases():
    get = lambda name, path, headers=None: (name, "GET", f"/conf/w2/ac/{path}", headers or {})
    return [
        get("composition sequential", "seq?id=7"),
        get("composition everything stored", "all?id=7"),
        get("composition parallel", "par?id=7"),
        get("composition text", "text"),
        get("composition raw answers", "raw"),
        get("composition object in text", "onetext"),
        get("composition template false", "false"),
        get("composition fallbacks", "fallback"),
        get("composition abort dns", "dns"),
        get("composition abort refused", "refused"),
        get("composition abort SSRF", "ssrf"),
        get("composition SSRF name", "ssrf-name"),
        get("composition SSRF from a var", "ssrf-var", {"X-Target": "192.168.1.1"}),
        get("composition empty URI", "empty"),
        get("composition URI from a var", "empty?u=" + CALLOUT + "/one"),
        get("composition bad URI", "baduri"),
        get("composition timeout", "slow"),
        get("composition parallel abort", "par-abort"),
    ]


IDP = "http://logsink/idp"


def block5_routes():
    base = {"client_id": "fuse-client", "discovery": f"{IDP}/.well-known/openid-configuration",
            "bearer_only": True, "ssl_verify": False}
    jwks = {**base, "use_jwks": True, "upstream_headers": [
        {"header": "X-Sub", "path": ["sub"]}, {"header": "X-Roles", "path": ["realm_access", "roles"]},
        {"header": "X-N", "path": ["n"]}, {"header": "X-Flag", "path": ["flag"]},
        {"header": "X-Empty", "path": ["empty"]}, {"header": "X-Missing", "path": ["nope", "x"]}]}
    intro = {**base, "client_secret": "s3cr:t/", "introspection_endpoint": f"{IDP}/introspect",
             "introspection_addon_headers": ["X-Tenant"],
             "upstream_headers": [{"header": "X-Sub", "path": ["sub"]}]}
    with open(RSA_PUB) as f:
        pub = f.read()
    oidc = lambda path, conf: {"uri": f"/conf/b5/{path}", "plugins": {"openid-connect": conf}}
    return {
        "b5-jwks": oidc("jwks", jwks),
        "b5-pk": oidc("pk", {**base, "public_key": pub, "realm": "fuse",
                            "access_token_in_authorization_header": True, "set_userinfo_header": False,
                            "claim_validator": {"issuer": {"valid_issuers": ["https://idp.example"]}}}),
        "b5-scopes": oidc("scopes", {**jwks, "required_scopes": ["read", "admin"]}),
        "b5-aud": oidc("aud", {**jwks, "claim_validator": {"audience": {"match_with_client_id": True}}}),
        "b5-aud-req": oidc("aud-req", {**intro, "claim_validator": {"audience": {
            "claim": "client_id", "required": True}}}),
        "b5-schema": oidc("schema", {**jwks, "claim_schema": {"type": "object", "required": ["email"],
            "properties": {"email": {"type": "string", "pattern": "@example\\.com$"}}}}),
        "b5-no-token-header": oidc("no-token-header", {**jwks, "set_access_token_header": False}),
        "b5-down": oidc("down", {**jwks, "discovery": f"{IDP}/missing"}),
        "b5-intro": oidc("intro", intro),
        "b5-intro-iss": oidc("intro-iss", {**intro, "claim_validator": {"issuer": {
            "valid_issuers": ["https://idp.example"]}}}),
        "b5-intro-post": oidc("intro-post", {**intro, "introspection_endpoint_auth_method":
                                             "client_secret_post"}),
        "b5-intro-down": oidc("intro-down", {**intro, "introspection_endpoint":
                                             "http://127.0.0.1:1/introspect"}),
    }


def block6_routes(base):
    """External auth against real servers: ldap-auth against OpenLDAP (users
    ann and bob; only ann is a consumer). The upstream echoes the credentials
    and consumer under /conf/b6/."""
    admin(base, "consumers", {"username": "confldap", "plugins": {
        "ldap-auth": {"user_dn": "cn=ann,ou=users,dc=example,dc=org"}}})
    ldap = {"ldap_uri": "ldap:1389", "base_dn": "ou=users,dc=example,dc=org"}
    route = lambda path, conf: {"uri": f"/conf/b6/{path}", "plugins": {"ldap-auth": conf}}
    return {
        "b6-ldap": route("ldap", ldap),
        "b6-ldap-hide": route("ldap-hide", {**ldap, "hide_credentials": True, "realm": "corp"}),
        "b6-ldap-uid": route("ldap-uid", {**ldap, "uid": "uid"}),
        "b6-ldap-down": route("ldap-down", {**ldap, "ldap_uri": "127.0.0.1:1"}),
        **keycloak_routes(),
        "b6-ldaps": route("ldaps", {**ldap, "ldap_uri": "ldap:1636", "use_tls": True}),
        # the certificate is self-signed
        "b6-ldaps-verify": route("ldaps-verify", {**ldap, "ldap_uri": "ldap:1636", "use_tls": True,
                                                  "tls_verify": True}),
    }


KC = "http://keycloak:8080/realms/bench"
KC_HOST = "http://127.0.0.1:18180/realms/bench"


def keycloak_routes():
    """authz-keycloak against Keycloak (keycloak/bench-realm.json): bob is a
    member (orders GET), ann an admin too (orders POST, reports)."""
    token = f"{KC}/protocol/openid-connect/token"
    kc = {"client_id": "fuse", "token_endpoint": token}
    lazy = {"client_id": "fuse", "client_secret": "fuse-secret",
            "discovery": f"{KC}/.well-known/uma2-configuration", "lazy_load_paths": True}
    route = lambda path, conf, uri=None: {"uri": uri or f"/conf/b6/{path}",
                                          "plugins": {"authz-keycloak": conf}}
    return {
        "b6-kc-read": route("kc-read", {**kc, "permissions": ["orders#GET"]}),
        "b6-kc-write": route("kc-write", {**kc, "permissions": ["orders#POST"]}),
        "b6-kc-both": route("kc-both", {**kc, "permissions": ["orders#GET, POST"]}),
        "b6-kc-two": route("kc-two", {**kc, "permissions": ["orders#GET", "reports"]}),
        "b6-kc-method": route("kc-method", {**kc, "permissions": ["orders"], "http_method_as_scope": True}),
        "b6-kc-redirect": route("kc-redirect", {**kc, "permissions": ["reports"],
                                                "access_denied_redirect_uri": "https://example.com/denied"}),
        "b6-kc-none": route("kc-none", kc),
        "b6-kc-permissive": route("kc-permissive", {**kc, "policy_enforcement_mode": "PERMISSIVE"}),
        "b6-kc-disc": route("kc-disc", {"client_id": "fuse", "permissions": ["reports"],
                                        "discovery": f"{KC}/.well-known/openid-configuration"}),
        "b6-kc-lazy": route("kc-lazy", {**lazy, "http_method_as_scope": True}, "/conf/b6/kc-lazy/*"),
        # the service account token is kept per token endpoint and client:
        # the secret is not asked for again
        "b6-kc-lazy-bad": route("kc-lazy-bad", {**lazy, "client_secret": "wrong"}),
        "b6-kc-lazy-unknown": route("kc-lazy-unknown", {**lazy, "client_id": "nobody"}),
        "b6-kc-login": route("kc-login", {**kc, "client_secret": "fuse-secret", "permissions": ["orders#GET"],
            "password_grant_token_generation_incoming_uri": "/conf/b6/kc-login"}),
        "b6-kc-down": route("kc-down", {**kc, "token_endpoint": "http://127.0.0.1:1/token",
                                        "permissions": ["a"]}),
        "b6-kc-disc-down": route("kc-disc-down", {"client_id": "fuse", "permissions": ["a"],
            "discovery": "http://127.0.0.1:1/.well-known/openid-configuration"}),
        "b6-kc-disc-404": route("kc-disc-404", {"client_id": "fuse", "permissions": ["a"],
            "discovery": f"{KC}/.well-known/nothing"}),
    }


def keycloak_token(user):
    form = urllib.parse.urlencode({"grant_type": "password", "client_id": "fuse",
                                   "client_secret": "fuse-secret", "username": user,
                                   "password": f"{user}-pw"}).encode()
    with urllib.request.urlopen(f"{KC_HOST}/protocol/openid-connect/token", form) as r:
        return json.loads(r.read())["access_token"]


def oidc_jwt_check(args):
    """oidc-jwt (FuseOne's own, fuseone-gw only): Keycloak's own tokens
    against the expected answers."""
    admin(args.admin, "consumers", {"username": "conffuse", "plugins": {
        "oidc-jwt": {"client_id": "fuse"}}})
    kc = {"provider": "keycloak", "issuer": KC, "claims_to_headers": {"X-Sub": "sub", "X-Roles": "realm_access.roles"}}
    route = lambda rid, conf: admin(args.admin, f"routes/b6-kj-{rid}", {
        "uri": f"/conf/b6/kj-{rid}", "upstream_id": "bench", "plugins": {"oidc-jwt": conf}})
    route("plain", kc)
    route("admin", {**kc, "required_roles": ["admin"], "propagate_auth_header": False})
    route("client-roles", {**kc, "required_client_roles": {"fuse": ["uma_protection"]}})
    route("aud", {**kc, "audience": "somebody-else"})
    route("other-realm", {**kc, "issuer": "http://keycloak:8080/realms/master"})
    time.sleep(1.5)

    def grant(user, scope=None):
        form = {"grant_type": "password", "client_id": "fuse", "client_secret": "fuse-secret",
                "username": user, "password": f"{user}-pw"}
        if scope:
            form["scope"] = scope
        with urllib.request.urlopen(f"{KC_HOST}/protocol/openid-connect/token",
                                    urllib.parse.urlencode(form).encode()) as r:
            return json.loads(r.read())
    ann, bob = grant("ann", "openid"), grant("bob")
    as_ = lambda t: {"Authorization": f"Bearer {t}"}
    checks = [
        ("valid", "/conf/b6/kj-plain", as_(bob["access_token"]), 200,
         lambda b: b["consumer"] == "conffuse" and b["auth"].startswith("Bearer ")),
        ("query token", "/conf/b6/kj-plain?access_token=" + bob["access_token"], {}, 200, None),
        ("ID token refused", "/conf/b6/kj-plain", as_(ann["id_token"]), 401, None),
        ("refresh token refused", "/conf/b6/kj-plain", as_(ann["refresh_token"]), 401, None),
        ("no token", "/conf/b6/kj-plain", {}, 401, None),
        ("tampered", "/conf/b6/kj-plain", as_(bob["access_token"][:-4] + "AAAA"), 401, None),
        ("admin role", "/conf/b6/kj-admin", as_(ann["access_token"]), 200,
         lambda b: b["auth"] == ""),
        ("admin role missing", "/conf/b6/kj-admin", as_(bob["access_token"]), 403, None),
        ("client role missing", "/conf/b6/kj-client-roles", as_(ann["access_token"]), 403, None),
        ("audience", "/conf/b6/kj-aud", as_(bob["access_token"]), 401, None),
        ("other realm", "/conf/b6/kj-other-realm", as_(bob["access_token"]), 401, None),
    ]
    out = []
    for name, path, headers, want, body_ok in checks:
        status, _, body = http("GET", args.gw + path, headers, None)
        ok = status == want
        if ok and body_ok:
            ok = body_ok(json.loads(body))
        out.append((f"oidc-jwt {name}", ok, f": {status} {body[:120]}" if not ok else ""))
    return out


def keycloak_cases():
    ann, bob = keycloak_token("ann"), keycloak_token("bob")
    as_ = lambda t: {"Authorization": f"Bearer {t}"}
    form = {"Content-Type": "application/x-www-form-urlencoded"}
    return [
        ("kc read", "GET", "/conf/b6/kc-read", as_(bob)),
        ("kc bare token", "GET", "/conf/b6/kc-read", {"Authorization": bob}),
        ("kc lowercase bearer", "GET", "/conf/b6/kc-read", {"Authorization": f"bearer {bob}"}),
        ("kc no token", "GET", "/conf/b6/kc-read", {}),
        ("kc bad token", "GET", "/conf/b6/kc-read", as_("not-a-token")),
        ("kc write, admin", "GET", "/conf/b6/kc-write", as_(ann)),
        ("kc write, member", "GET", "/conf/b6/kc-write", as_(bob)),
        ("kc both scopes, admin", "GET", "/conf/b6/kc-both", as_(ann)),
        ("kc both scopes, member", "GET", "/conf/b6/kc-both", as_(bob)),
        ("kc two permissions, admin", "GET", "/conf/b6/kc-two", as_(ann)),
        ("kc two permissions, member", "GET", "/conf/b6/kc-two", as_(bob)),
        ("kc method scope GET", "GET", "/conf/b6/kc-method", as_(bob)),
        ("kc method scope POST", "POST", "/conf/b6/kc-method", as_(bob), "x"),
        ("kc method scope POST admin", "POST", "/conf/b6/kc-method", as_(ann), "x"),
        ("kc denied, redirect", "GET", "/conf/b6/kc-redirect", as_(bob)),
        ("kc allowed, redirect", "GET", "/conf/b6/kc-redirect", as_(ann)),
        ("kc no permissions", "GET", "/conf/b6/kc-none", as_(ann)),
        ("kc permissive", "GET", "/conf/b6/kc-permissive", as_(bob)),
        ("kc discovery", "GET", "/conf/b6/kc-disc", as_(ann)),
        ("kc discovery, denied", "GET", "/conf/b6/kc-disc", as_(bob)),
        ("kc lazy orders GET", "GET", "/conf/b6/kc-lazy/orders/7", as_(bob)),
        ("kc lazy orders POST", "POST", "/conf/b6/kc-lazy/orders/7", as_(bob), "x"),
        ("kc lazy orders POST admin", "POST", "/conf/b6/kc-lazy/orders/7", as_(ann), "x"),
        ("kc lazy reports", "GET", "/conf/b6/kc-lazy/reports", as_(bob)),
        ("kc lazy unknown path", "GET", "/conf/b6/kc-lazy/other", as_(ann)),
        ("kc lazy, kept service token", "GET", "/conf/b6/kc-lazy-bad", as_(ann)),
        ("kc lazy unknown client", "GET", "/conf/b6/kc-lazy-unknown", as_(ann)),
        ("kc login", "POST", "/conf/b6/kc-login", form, "username=bob&password=bob-pw"),
        ("kc login wrong password", "POST", "/conf/b6/kc-login", form, "username=bob&password=nope"),
        ("kc login no username", "POST", "/conf/b6/kc-login", form, "password=bob-pw"),
        ("kc login no password", "POST", "/conf/b6/kc-login", form, "username=bob"),
        ("kc login other type", "POST", "/conf/b6/kc-login",
         {"Content-Type": "application/x-www-form-urlencoded; charset=utf-8"}, "username=bob&password=bob-pw"),
        ("kc login GET", "GET", "/conf/b6/kc-login", as_(bob)),
        ("kc token endpoint down", "GET", "/conf/b6/kc-down", as_(bob)),
        ("kc discovery down", "GET", "/conf/b6/kc-disc-down", as_(bob)),
        ("kc discovery 404", "GET", "/conf/b6/kc-disc-404", as_(bob)),
    ]


# limit-count counters outlive a run (fuseone-gw keeps them across
# configuration changes, Redis for the window): keys and groups carry the run
RUN = str(int(time.time()))


def block7_routes():
    """limit-count: keys by any variable, templates and constants, rules,
    counts from the request, groups, sliding windows and the Redis policies
    (redis, redis-cluster, redis-sentinel)."""
    redis = {"policy": "redis", "redis_host": "redis", "redis_password": "redis-pw",
             "redis_database": 1}
    cluster = {"policy": "redis-cluster", "redis_cluster_nodes": ["redis-cluster:7000"],
               "redis_cluster_name": "bench"}
    sentinel = {"policy": "redis-sentinel", "redis_sentinels": [{"host": "redis-sentinel", "port": 26379}],
                "redis_master_name": "mymaster", "redis_password": "redis-pw"}
    user = {"count": 2, "time_window": 60, "rejected_code": 429, "key": "http_x_user"}
    group = lambda name, extra: {"count": 1, "time_window": 60, "group": f"{name}-{RUN}",
                                 "key_type": "var_combination", "key": "$http_host", **extra}
    route = lambda path, conf: {"uri": f"/conf/b7/{path}", "plugins": {"limit-count": conf}}
    return {
        "b7-var": route("var", user),
        "b7-comb": route("comb", {"count": 1, "time_window": 60, "key_type": "var_combination",
                                  "key": "$http_x_user:$arg_plan"}),
        "b7-const": route("const", {"count": 1, "time_window": 60, "key_type": "constant",
                                    "key": f"all-{RUN}-$http_host", "rejected_msg": "too many"}),
        "b7-rules": route("rules", {"rules": [
            {"count": 3, "time_window": 60, "key": "$http_x_user"},
            {"count": 1, "time_window": 60, "key": "$http_x_user:$http_x_burst",
             "header_prefix": "burst"}]}),
        "b7-dyn": route("dyn", {"count": "$http_x_quota", "time_window": 60, "key": "http_x_user"}),
        "b7-dyn-degrade": route("dyn-degrade", {"count": "$http_x_quota", "time_window": 60,
                                                "key": "http_x_user", "allow_degradation": True}),
        "b7-group-a": route("group-a", group("b7g", {})),
        "b7-group-b": route("group-b", group("b7g", {})),
        "b7-sliding": route("sliding", {**user, "window_type": "sliding", "time_window": 3600}),
        "b7-redis": route("redis", {**user, **redis}),
        "b7-redis-sliding": route("redis-sliding", {**user, **redis, "window_type": "sliding",
                                                    "time_window": 3600}),
        "b7-redis-group-a": route("redis-group-a", group("b7rg", redis)),
        "b7-redis-group-b": route("redis-group-b", group("b7rg", redis)),
        "b7-redis-down": route("redis-down", {**user, **redis, "redis_host": "127.0.0.1",
                                              "redis_port": 1}),
        "b7-redis-down-degrade": route("redis-down-degrade", {**user, **redis, "redis_host": "127.0.0.1",
                                                              "redis_port": 1, "allow_degradation": True}),
        "b7-redis-wrong-password": route("redis-wrong-password", {**user, **redis,
                                                                  "redis_password": "nope"}),
        "b7-cluster": route("cluster", {**user, **cluster}),
        "b7-sentinel": route("sentinel", {**user, **sentinel}),
    }


def block7_cases():
    u = lambda name, **h: {"X-User": f"{name}-{RUN}", **h}
    three = lambda label, path, h: [(f"{label} #{i}", "GET", path, h) for i in (1, 2, 3)]
    return [
        *three("lc var", "/conf/b7/var", u("ann")),
        ("lc var other key", "GET", "/conf/b7/var", u("bob")),
        ("lc comb gold", "GET", "/conf/b7/comb?plan=gold", u("ann")),
        ("lc comb free", "GET", "/conf/b7/comb?plan=free", u("ann")),
        ("lc comb gold again", "GET", "/conf/b7/comb?plan=gold", u("ann")),
        ("lc const #1", "GET", "/conf/b7/const", {}),
        ("lc const #2, rejected_msg", "GET", "/conf/b7/const", {}),
        *three("lc rules", "/conf/b7/rules", u("ann", **{"X-Burst": "b"})),
        ("lc rules one applies", "GET", "/conf/b7/rules", u("cid")),
        ("lc rules none applies", "GET", "/conf/b7/rules", {}),
        ("lc dyn #1", "GET", "/conf/b7/dyn", u("ann", **{"X-Quota": "1"})),
        ("lc dyn #2", "GET", "/conf/b7/dyn", u("ann", **{"X-Quota": "1"})),
        ("lc dyn raised", "GET", "/conf/b7/dyn", u("ann", **{"X-Quota": "5"})),
        ("lc dyn not a number", "GET", "/conf/b7/dyn", u("bob", **{"X-Quota": "lots"})),
        ("lc dyn fraction", "GET", "/conf/b7/dyn", u("bob", **{"X-Quota": "1.5"})),
        ("lc dyn zero", "GET", "/conf/b7/dyn", u("bob", **{"X-Quota": "0"})),
        ("lc dyn degraded", "GET", "/conf/b7/dyn-degrade", u("bob")),
        ("lc group a", "GET", "/conf/b7/group-a", {}),
        ("lc group b shares", "GET", "/conf/b7/group-b", {}),
        *three("lc sliding", "/conf/b7/sliding", u("ann")),
        *three("lc redis", "/conf/b7/redis", u("ann")),
        ("lc redis other key", "GET", "/conf/b7/redis", u("bob")),
        *three("lc redis sliding", "/conf/b7/redis-sliding", u("ann")),
        ("lc redis group a", "GET", "/conf/b7/redis-group-a", {}),
        ("lc redis group b shares", "GET", "/conf/b7/redis-group-b", {}),
        ("lc redis down", "GET", "/conf/b7/redis-down", u("ann")),
        ("lc redis down, degraded", "GET", "/conf/b7/redis-down-degrade", u("ann")),
        ("lc redis wrong password", "GET", "/conf/b7/redis-wrong-password", u("ann")),
        *three("lc redis-cluster", "/conf/b7/cluster", u("ann")),
        *three("lc redis-sentinel", "/conf/b7/sentinel", u("ann")),
    ]


def block8_routes():
    """Bodies read by the plugins and sent on, around and far over Pingora's
    64 KiB replay buffer; the upstream answers their length and digest."""
    sink = {"type": "roundrobin", "nodes": {"logsink:80": 1}}
    return {
        "b8-validate": {"uri": "/conf/b8/validate", "upstream": sink, "plugins": {"request-validation": {
            "body_schema": {"type": "object", "required": ["item"]}}}},
        "b8-gql": {"uri": "/conf/b8/gql", "upstream": sink, "plugins": {"graphql-depth-limit": {
            "max_depth": 3}}},
        "b8-plain": {"uri": "/conf/b8/plain", "upstream": sink},
        # bodies over the plugin's own limit are not read
        "b8-validate-max": {"uri": "/conf/b8/validate-max", "upstream": sink, "plugins": {"request-validation": {
            "body_schema": {"type": "object"}, "max_req_body_size": 1000}}},
    }


def block8_cases():
    json_ct = {"Content-Type": "application/json"}
    item = lambda n: json.dumps({"item": "x" * n})
    gql = lambda n, q="{ a { b } }": json.dumps({"query": q, "variables": {"pad": "y" * n}})
    cases = []
    for n in (65_000, 65_523, 65_524, 65_525, 1 << 20, 3 << 20):  # 65_524: 64 KiB in all
        cases.append((f"body validate {n}", "POST", "/conf/b8/validate", json_ct, item(n)))
    for n in (65_000, 70_000, 2 << 20):
        cases.append((f"body gql {n}", "POST", "/conf/b8/gql", json_ct, gql(n)))
    cases += [
        ("body gql deep, large", "POST", "/conf/b8/gql", json_ct, gql(1 << 20, "{ a { b { c { d } } } }")),
        ("body validate invalid, large", "POST", "/conf/b8/validate", json_ct, json.dumps({"x": "z" * (1 << 20)})),
        ("body plain 3 MiB", "POST", "/conf/b8/plain", json_ct, item(3 << 20)),
        ("body over the plugin's limit", "POST", "/conf/b8/validate-max", json_ct, item(5000)),
        ("body under the plugin's limit", "POST", "/conf/b8/validate-max", json_ct, item(500)),
        ("body validate chunked, small", "POST", "/conf/b8/validate", json_ct, [item(1000).encode()]),
    ]
    return cases


def block6_cases():
    basic = lambda s: {"Authorization": "Basic " + base64.b64encode(s.encode()).decode(),
                       "X-Consumer-Username": "spoof", "X-Credential-Identifier": "spoof"}
    return [
        ("ldap valid", "GET", "/conf/b6/ldap", basic("ann:ann-pw")),
        ("ldap valid, credentials hidden", "GET", "/conf/b6/ldap-hide", basic("ann:ann-pw")),
        ("ldap wrong password", "GET", "/conf/b6/ldap", basic("ann:nope")),
        ("ldap wrong password, realm", "GET", "/conf/b6/ldap-hide", basic("ann:nope")),
        ("ldap empty password", "GET", "/conf/b6/ldap", basic("ann:")),
        ("ldap empty fields at the end", "GET", "/conf/b6/ldap", basic("ann::")),
        ("ldap whitespace password", "GET", "/conf/b6/ldap", basic("ann: ")),
        ("ldap no colon", "GET", "/conf/b6/ldap", basic("ann")),
        ("ldap whitespace removed", "GET", "/conf/b6/ldap", basic(" an n : ann-pw ")),
        ("ldap cut at the second colon", "GET", "/conf/b6/ldap", basic("ann:ann-pw:more")),
        ("ldap lowercase scheme", "GET", "/conf/b6/ldap",
         {"Authorization": "basic " + base64.b64encode(b"ann:ann-pw").decode()}),
        ("ldap bound, not a consumer", "GET", "/conf/b6/ldap", basic("bob:bob-pw")),
        ("ldap no authorization", "GET", "/conf/b6/ldap", {}),
        ("ldap bearer", "GET", "/conf/b6/ldap", {"Authorization": "Bearer x"}),
        ("ldap bad base64", "GET", "/conf/b6/ldap", {"Authorization": "Basic %%%"}),
        ("ldap other uid", "GET", "/conf/b6/ldap-uid", basic("ann:ann-pw")),
        ("ldap server down", "GET", "/conf/b6/ldap-down", basic("ann:ann-pw")),
        ("ldaps valid", "GET", "/conf/b6/ldaps", basic("ann:ann-pw")),
        ("ldaps wrong password", "GET", "/conf/b6/ldaps", basic("ann:nope")),
        ("ldaps untrusted certificate", "GET", "/conf/b6/ldaps-verify", basic("ann:ann-pw")),
    ] + keycloak_cases()


def block5_cases():
    now = int(time.time())
    claims = {"iss": "https://idp.example", "sub": "u1", "aud": "fuse-client", "scope": "read write",
              "email": "ann@example.com", "realm_access": {"roles": ["admin", "dev"]}, "n": 42,
              "flag": True, "empty": [], "iat": now, "exp": now + 3600}
    good = rs256(claims)
    bearer = lambda t: {"Authorization": f"Bearer {t}"}
    run = str(now)  # introspection results are cached per token
    return [
        ("oidc jwks valid", "GET", "/conf/b5/jwks", bearer(good)),
        ("oidc jwks lowercase scheme", "GET", "/conf/b5/jwks", {"Authorization": f"bearer {good}"}),
        ("oidc spoofed headers", "GET", "/conf/b5/jwks", {**bearer(good), "X-Userinfo": "x",
         "X-ID-Token": "x", "X-Refresh-Token": "x", "X-Raw-ID-Token": "x", "X-Sub": "admin"}),
        ("oidc no token", "GET", "/conf/b5/jwks", {"X-Sub": "admin"}),
        ("oidc basic scheme", "GET", "/conf/b5/jwks", {"Authorization": "Basic YTpi"}),
        ("oidc bare scheme", "GET", "/conf/b5/jwks", {"Authorization": "Bearer"}),
        ("oidc empty token", "GET", "/conf/b5/jwks", {"Authorization": "Bearer "}),
        ("oidc X-Access-Token", "GET", "/conf/b5/jwks", {"X-Access-Token": good}),
        ("oidc expired", "GET", "/conf/b5/jwks", bearer(rs256({**claims, "exp": now - 1000}))),
        ("oidc expired in slack", "GET", "/conf/b5/jwks", bearer(rs256({**claims, "exp": now - 30}))),
        ("oidc not yet valid", "GET", "/conf/b5/jwks", bearer(rs256({**claims, "nbf": now + 1000}))),
        ("oidc other issuer", "GET", "/conf/b5/jwks",
         bearer(rs256({**claims, "iss": "https://evil.example"}))),
        ("oidc no issuer", "GET", "/conf/b5/jwks",
         bearer(rs256({k: v for k, v in claims.items() if k != "iss"}))),
        ("oidc other key", "GET", "/conf/b5/jwks", bearer(rs256(claims, key=OTHER_KEY))),
        ("oidc unknown kid", "GET", "/conf/b5/jwks", bearer(rs256(claims, kid="k9"))),
        ("oidc no kid", "GET", "/conf/b5/jwks", bearer(rs256(claims, kid=None))),
        ("oidc garbage token", "GET", "/conf/b5/jwks", bearer("abc")),
        ("oidc bad base64", "GET", "/conf/b5/jwks", bearer("a.b.c")),
        ("oidc HS256 token", "GET", "/conf/b5/jwks", bearer(jwt(claims))),
        ("oidc alg none", "GET", "/conf/b5/jwks",
         bearer(b64url(b'{"alg":"none"}') + "." + b64url(json.dumps(claims).encode()) + ".")),
        ("oidc public key valid", "GET", "/conf/b5/pk", bearer(good)),
        ("oidc public key no token", "GET", "/conf/b5/pk", {}),
        ("oidc public key other issuer", "GET", "/conf/b5/pk",
         bearer(rs256({**claims, "iss": "https://evil.example"}))),
        ("oidc scopes missing", "GET", "/conf/b5/scopes", bearer(good)),
        ("oidc scopes present", "GET", "/conf/b5/scopes",
         bearer(rs256({**claims, "scope": "admin read"}))),
        ("oidc audience match", "GET", "/conf/b5/aud", bearer(good)),
        ("oidc audience list", "GET", "/conf/b5/aud",
         bearer(rs256({**claims, "aud": ["x", "fuse-client"]}))),
        ("oidc audience mismatch", "GET", "/conf/b5/aud", bearer(rs256({**claims, "aud": "x"}))),
        ("oidc audience missing", "GET", "/conf/b5/aud",
         bearer(rs256({k: v for k, v in claims.items() if k != "aud"}))),
        ("oidc claim schema ok", "GET", "/conf/b5/schema", bearer(good)),
        ("oidc claim schema missing", "GET", "/conf/b5/schema",
         bearer(rs256({k: v for k, v in claims.items() if k != "email"}))),
        ("oidc claim schema pattern", "GET", "/conf/b5/schema",
         bearer(rs256({**claims, "email": "a@b.c"}))),
        ("oidc no access token header", "GET", "/conf/b5/no-token-header", bearer(good)),
        ("oidc discovery down", "GET", "/conf/b5/down", bearer(good)),
        ("oidc introspection active", "GET", "/conf/b5/intro",
         {**bearer(f"active-{run}"), "X-Tenant": "t1"}),
        ("oidc introspection cached", "GET", "/conf/b5/intro", bearer(f"active-{run}")),
        ("oidc introspection inactive", "GET", "/conf/b5/intro", bearer(f"inactive-{run}")),
        ("oidc introspection error", "GET", "/conf/b5/intro", bearer(f"boom-{run}")),
        ("oidc introspection not json", "GET", "/conf/b5/intro", bearer(f"notjson-{run}")),
        ("oidc introspection no active", "GET", "/conf/b5/intro", bearer(f"noactive-{run}")),
        ("oidc introspection no token", "GET", "/conf/b5/intro", {}),
        ("oidc introspection X-Access-Token", "GET", "/conf/b5/intro", {"X-Access-Token": "active-x"}),
        ("oidc introspection issuer ok", "GET", "/conf/b5/intro-iss", bearer(f"noexp-{run}")),
        ("oidc introspection issuer bad", "GET", "/conf/b5/intro-iss", bearer(f"eviliss-{run}")),
        ("oidc introspection audience", "GET", "/conf/b5/aud-req", bearer(f"noexp-a{run}")),
        ("oidc introspection post auth", "GET", "/conf/b5/intro-post", bearer(f"noexp-p{run}")),
        ("oidc introspection down", "GET", "/conf/b5/intro-down", bearer(f"active-{run}")),
    ]


# Variables compared by value, and those compared by type only (times, sizes).
LOG_VARS = ["status", "request_method", "uri", "request_uri", "args", "arg_q", "host", "scheme",
            "is_args", "query_string", "http_x_probe", "upstream_status", "upstream_addr",
            "remote_addr", "server_port", "server_protocol", "request", "route_id",
            "consumer_name", "sent_http_content_type", "upstream_http_content_type"]
LOG_TYPED = ["request_time", "upstream_response_time", "bytes_sent", "request_length", "msec",
             "time_iso8601", "time_local", "body_bytes_sent"]
LOG_FORMAT = {**{v: "$" + v for v in LOG_VARS + LOG_TYPED}, "lit": "x", "num": 5,
              "nested": {"m": "$request_method", "rb": "$request_body"}, "missing": "$nope"}


def block4_cases():
    good = {"Authorization": "Bearer good"}
    return [
        ("opa allowed", "GET", "/conf/b4/opa", {"x-opa": "allow", "X-User-ID": "spoof"}),
        ("opa allowed, header removed", "GET", "/conf/b4/opa", {"x-opa": "bare", "X-User-ID": "spoof",
                                                                "X-Missing": "spoof"}),
        ("opa 401 with headers", "GET", "/conf/b4/opa", {"x-opa": "401"}),
        ("opa object reason", "GET", "/conf/b4/opa", {"x-opa": "object"}),
        ("opa default deny", "GET", "/conf/b4/opa", {}),
        ("opa input", "POST", "/conf/b4/opa-echo?a=1&b&c=x&c=y&d=&e=%41+b",
         {"X-Multi": "1", "Accept": "application/json", "Content-Type": "text/plain"}, "body"),
        ("opa input route service consumer", "GET", "/conf/b4/opa-echo-all?x=1",
         {"apikey": "conf-ann-key"}),
        ("opa input no consumer", "GET", "/conf/b4/opa-echo-anon", {}),
        ("opa undefined policy", "GET", "/conf/b4/opa-undefined", {}),
        ("opa result without allow", "GET", "/conf/b4/opa-noallow", {}),
        ("opa server down", "GET", "/conf/b4/opa-down", {}),
        ("forward-auth allowed", "GET", "/conf/b4/fa", good),
        ("forward-auth spoofed header", "GET", "/conf/b4/fa", {**good, "X-User-ID": "admin"}),
        ("forward-auth denied", "GET", "/conf/b4/fa?a=1&b", {"Authorization": "Bearer bad"}),
        ("forward-auth no credentials", "PUT", "/conf/b4/fa", {}),
        ("forward-auth redirect", "GET", "/conf/b4/fa", {"Authorization": "Bearer redirect"}),
        ("forward-auth POST allowed", "POST", "/conf/b4/fa-post", good, '{"a":1}'),
        ("forward-auth POST denied", "POST", "/conf/b4/fa-post",
         {"Content-Encoding": "identity"}, "hello"),
        ("forward-auth service down", "GET", "/conf/b4/fa-down", {}),
        ("forward-auth degraded", "GET", "/conf/b4/fa-degrade", {"X-User-ID": "admin"}),
        ("mirror GET", "GET", "/conf/b4/mirror?a=1", {}),
        ("mirror POST", "POST", "/conf/b4/mirror", {"Content-Type": "text/plain"}, "copy me"),
        ("mirror prefix", "GET", "/conf/b4/mirror-prefix", {}),
        ("gzip accepted", "GET", "/conf/b4/gz", {"Accept-Encoding": "gzip"}),
        ("gzip uppercase", "GET", "/conf/b4/gz", {"Accept-Encoding": "br, GZIP"}),
        ("gzip not accepted", "GET", "/conf/b4/gz", {}),
        ("gzip q=0", "GET", "/conf/b4/gz", {"Accept-Encoding": "gzip;q=0"}),
        ("gzip x-gzip", "GET", "/conf/b4/gz", {"Accept-Encoding": "x-gzip"}),
        ("gzip via a proxy", "GET", "/conf/b4/gz", {"Accept-Encoding": "gzip", "Via": "1.1 p"}),
        ("gzip HEAD", "HEAD", "/conf/b4/gz", {"Accept-Encoding": "gzip"}),
        ("gzip default types", "GET", "/conf/b4/gz-default", {"Accept-Encoding": "gzip"}),
        ("gzip min_length", "GET", "/conf/b4/gz-min", {"Accept-Encoding": "gzip"}),
        ("gzip plugin reply", "GET", "/conf/b4/gz-blocked", {"Accept-Encoding": "gzip"}),
        ("gzip upstream 500", "GET", "/conf/b4/gz-fail", {"Accept-Encoding": "gzip"}),
    ]


def hmac_headers(path, method="GET", body=None, headers=("date", "@request-target"), key="hmac-secret",
                 alg="hmac-sha256"):
    date = time.strftime("%a, %d %b %Y %H:%M:%S GMT", time.gmtime())
    values = {"date": date}
    if body is not None:
        values["digest"] = "SHA-256=" + base64.b64encode(hashlib.sha256(body.encode()).digest()).decode()
    signing = "conf-ann-hmac\n"
    for h in headers:
        signing += f"{method} {path}\n" if h == "@request-target" else f"{h}: {values[h]}\n"
    digest = {"hmac-sha256": hashlib.sha256, "hmac-sha1": hashlib.sha1}[alg]
    sig = base64.b64encode(hmac.new(key.encode(), signing.encode(), digest).digest()).decode()
    values["Authorization"] = (f'Signature keyId="conf-ann-hmac",algorithm="{alg}",'
                               f'headers="{" ".join(headers)}",signature="{sig}"')
    return {k.capitalize() if k != "Authorization" else k: v for k, v in values.items()}


def block3b_cases():
    js = {"Content-Type": "application/json", "X-Client": "c"}
    form = {"Content-Type": "application/x-www-form-urlencoded"}
    signed = hmac_headers("/conf/b3/hmac?a=1")
    body = '{"total":10}'
    return [
        ("split default upstream", "GET", "/conf/b3/split", {}),
        ("split canary (dead) 502", "GET", "/conf/b3/split", {"X-Canary": "1"}),
        ("split missing upstream_id", "GET", "/conf/b3/split-missing", {}),
        ("validate ok", "POST", "/conf/b3/validate", js, '{"item": "book", "tags": ["a"]}'),
        ("validate missing header", "POST", "/conf/b3/validate", {"Content-Type": "application/json"},
         '{"item": "book"}'),
        ("validate required", "POST", "/conf/b3/validate", js, '{"qty": 2}'),
        ("validate minLength", "POST", "/conf/b3/validate", js, '{"item": "b"}'),
        ("validate maximum", "POST", "/conf/b3/validate", js, '{"item": "book", "qty": 11}'),
        ("validate integer", "POST", "/conf/b3/validate", js, '{"item": "book", "qty": 1.5}'),
        ("validate unique", "POST", "/conf/b3/validate", js, '{"item": "book", "tags": ["a", "a"]}'),
        ("validate item type", "POST", "/conf/b3/validate", js, '{"item": "book", "tags": ["a", 1]}'),
        ("validate not object", "POST", "/conf/b3/validate", js, '[1]'),
        ("validate no body", "POST", "/conf/b3/validate", js),
        ("validate form ok", "POST", "/conf/b3/validate-form", form, "a=1&b=2"),
        ("validate form bad", "POST", "/conf/b3/validate-form", form, "a=3"),
        ("client-control ok", "POST", "/conf/b3/small", {}, "0123456789"),
        ("client-control too large", "POST", "/conf/b3/small", {}, "0123456789x"),
        ("hmac missing", "GET", "/conf/b3/hmac", {}),
        ("hmac not signature", "GET", "/conf/b3/hmac", {"Authorization": "Basic x"}),
        ("hmac valid", "GET", "/conf/b3/hmac?a=1", signed),
        ("hmac tampered target", "GET", "/conf/b3/hmac?a=2", signed),
        ("hmac wrong key", "GET", "/conf/b3/hmac", hmac_headers("/conf/b3/hmac", key="nope")),
        ("hmac sha1", "GET", "/conf/b3/hmac", hmac_headers("/conf/b3/hmac", alg="hmac-sha1")),
        ("hmac body ok", "POST", "/conf/b3/hmac-body",
         hmac_headers("/conf/b3/hmac-body", "POST", body, ("date", "digest")), body),
        ("hmac body tampered", "POST", "/conf/b3/hmac-body",
         hmac_headers("/conf/b3/hmac-body", "POST", body, ("date", "digest")), '{"total":1}'),
        ("hmac body digest unsigned", "POST", "/conf/b3/hmac-body",
         hmac_headers("/conf/b3/hmac-body", "POST", body, ("date",)), body),
    ]


def log_entries(offset, path):
    """Entries the log sink got after `offset`, by X-Probe."""
    out = {}
    with open(LOG_FILE) as f:
        f.seek(offset)
        for line in f:
            rec = json.loads(line)
            if not rec["path"].startswith(path) or not rec["body"]:
                continue
            body, headers = rec["body"], rec["headers"]
            if rec["path"].startswith("/es/_bulk"):
                # action and document lines: the action goes with the document
                lines = [json.loads(l) for l in body.splitlines() if l]
                for action, doc in zip(lines[::2], lines[1::2]):
                    out[doc.get("probe")] = ({**doc, "_action": action}, headers)
                continue
            if rec["path"] == "sls":
                # sls-logger: RFC 5424 with the credentials as structured data;
                # the time and the process id differ by nature
                m = re.match(r"<(\d+)>1 (\S+) (\S+) (\S+) (\d+) - (\[logservice[^\]]*\]) (.*)$", body)
                if not m:
                    out[body] = ({"unparsed": body}, headers)
                    continue
                entry = json.loads(m.group(7))
                syslog = {"pri": m.group(1), "host": m.group(3), "app": m.group(4), "sd": m.group(6),
                          "time": bool(re.match(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$", m.group(2)))}
                out[entry["request"]["headers"].get("x-probe")] = ({**entry, "_syslog": syslog}, headers)
                continue
            if rec["path"] == "/v3/logs":
                # skywalking-logger: each entry carries the log as a JSON string
                for sw in json.loads(body):
                    entry = json.loads(sw.pop("body")["json"]["json"])
                    out[entry["request"]["headers"].get("x-probe")] = ({**entry, "_sw": sw}, headers)
                continue
            if body.startswith("INSERT INTO "):
                statement, body = body.split(" FORMAT JSONEachRow ", 1)
                headers = {**headers, "statement": statement}
            for raw in body.split("\n"):
                entry = json.loads(raw)
                request = entry.get("request")
                probe = entry.get("probe") or entry.get("http_x_probe") or (
                    request["headers"].get("x-probe") if isinstance(request, dict) else None)
                out[probe] = (entry, headers)
    return out


# Values that differ by nature: times, sizes, host names, the gateway's own
# headers and the port the client used.
DYNAMIC = {"latency", "upstream_latency", "apisix_latency", "start_time", "server", "size"}
OWN_HEADERS = {"host", "x-forwarded-host", "x-forwarded-port", "x-forwarded-proto", "x-real-ip",
               "x-forwarded-for", "date", "server", "connection", "content-length",
               "transfer-encoding", "user-agent", "accept-encoding"}


def normalize_log(entry):
    if isinstance(entry, dict):
        out = {}
        for k, v in entry.items():
            if k in DYNAMIC:
                out[k] = "number" if isinstance(v, (int, float)) else type(v).__name__
            elif k == "headers":
                out[k] = {h: x for h, x in v.items() if h not in OWN_HEADERS}
                if "content-type" in out[k]:
                    # see comparable(): JSON plugin replies are text/plain in APISIX
                    media = out[k]["content-type"].split(";")[0]
                    out[k]["content-type"] = "json-ish" if media in (
                        "text/plain", "application/json") else media
            elif k == "url":
                out[k] = re.sub(r"://[^/]+", "://HOST", v)
            elif k in LOG_TYPED:
                out[k] = "time" if k in ("msec", "time_iso8601", "time_local") else (
                    "number" if isinstance(v, (int, float)) else type(v).__name__)
            else:
                out[k] = normalize_log(v)
        return out
    return entry


def log_crosscheck(args):
    """Both gateways log the same requests the same way."""
    import os
    offset = os.path.getsize(LOG_FILE) if os.path.exists(LOG_FILE) else 0
    requests = [
        ("full", "POST", "/conf/b4/log-full?a=1&a=2&b&c=", {"apikey": "conf-ann-key"}, "hello"),
        ("full refused", "GET", "/conf/b4/log-full", {}, None),
        ("fmt", "PUT", "/conf/b4/log-fmt?q=1", {"Content-Type": "text/plain"}, "xx"),
        ("fmt get", "GET", "/conf/b4/log-fmt", {}, None),
        ("extra", "GET", "/conf/b4/log-extra", {}, None),
        ("tcp", "GET", "/conf/b4/log-tcp?x=1", {}, None),
        ("udp", "POST", "/conf/b4/log-udp", {}, "u"),
        ("file", "GET", "/conf/b4/log-file", {}, None),
        ("elasticsearch", "GET", "/conf/b4/log-es", {}, None),
        ("clickhouse", "GET", "/conf/b4/log-ch", {}, None),
        ("skywalking", "GET", "/conf/w3/log-sw?k=v",
         {"sw8": "1-YWJj-c2VnMQ==-3-c3Zj-aW5z-L3A=-MTI3LjAuMC4xOjgw"}, None),
        ("sls", "POST", "/conf/w3/log-sls?a=1", {"Host": "api.bench.test"}, "payload"),
        ("skywalking no trace", "GET", "/conf/w3/log-sw", {"sw8": "1-YW+j-c2Vn-x-a-b-c-d"}, None),
    ]
    file_log = os.path.join(os.path.dirname(LOG_FILE), "file.log")
    # both gateways (different users) append to it
    open(file_log, "a").close()
    os.chmod(file_log, 0o666)
    file_offset = os.path.getsize(file_log)
    for name, method, path, headers, body in requests:
        for gw, base in (("apisix", args.apisix), ("gw", args.gw)):
            http(method, base + path, {**headers, "X-Probe": f"{gw} {name}"}, body)
    time.sleep(2)
    entries = log_entries(offset, "")
    with open(file_log) as f:
        f.seek(file_offset)
        for line in f:
            entry = json.loads(line)
            entries[entry["request"]["headers"].get("x-probe")] = (entry, {})
    results = []
    for name, *_ in requests:
        a, g = entries.get(f"apisix {name}"), entries.get(f"gw {name}")
        if not a or not g:
            results.append((name, False, f"missing entry: apisix={bool(a)} gw={bool(g)}"))
            continue
        (ea, ha), (eg, hg) = a, g
        for e in (ea, eg):
            for k in ("probe", "http_x_probe"):
                e.pop(k, None)
            if isinstance(e.get("request"), dict):
                e["request"]["headers"].pop("x-probe", None)
        fa, fg = normalize_log(ea), normalize_log(eg)
        # headers the loggers set (reqwest adds Accept: */* where APISIX sends none)
        sent = [ha.get(h) == hg.get(h) for h in (
            "content-type", "authorization", "x-tenant", "x-clickhouse-user",
            "x-clickhouse-key", "x-clickhouse-database", "statement") + (
            ("accept",) if "accept" in ha else ())]
        ok = fa == fg and all(sent)
        results.append((name, ok, "" if ok else f"\n       apisix:     {fa} {ha}\n       fuseone-gw: {fg} {hg}"))
    return results


def kafka_messages(topic, want):
    """Messages of `topic` as (partition, key, value), read with the
    broker's console consumer. Values may span lines (meta_format origin):
    a record starts with its partition."""
    out = subprocess.run(KAFKA + ["/opt/kafka/bin/kafka-console-consumer.sh", "--bootstrap-server",
                                  "localhost:9092", "--topic", topic, "--from-beginning",
                                  "--max-messages", str(want), "--timeout-ms", "15000",
                                  "--property", "print.partition=true", "--property", "print.key=true",
                                  "--property", "key.separator=\x1f"],
                         capture_output=True, text=True).stdout
    records = []
    for line in out.split("\n"):
        m = re.match(r"Partition:(\d+)\x1f(.*?)\x1f(.*)$", line)
        if m:
            records.append([int(m.group(1)), m.group(2), m.group(3)])
        elif records:
            records[-1][2] += "\n" + line
    return [tuple(r) for r in records]


def origin_request(text):
    """meta_format origin: request line, headers (any order), body."""
    head, _, body = text.replace("\r\n", "\n").partition("\n\n")
    line, *headers = head.split("\n")
    fields = dict(h.split(": ", 1) for h in headers if ": " in h)
    probe = fields.get("x-probe")
    fields = {k: v for k, v in fields.items() if k not in OWN_HEADERS and k != "x-probe"}
    return probe, {"line": line, "headers": fields, "body": body.rstrip("\n")}


def kafka_crosscheck(args):
    """kafka-logger: the messages each gateway writes, their keys and
    partitions (CRC32 of the key, as lua-resty-kafka)."""
    subprocess.run(KAFKA + ["/opt/kafka/bin/kafka-topics.sh", "--bootstrap-server", "localhost:9092",
                            "--create", "--if-not-exists", "--topic", KAFKA_TOPIC, "--partitions", "3"],
                   capture_output=True, check=True)
    requests = [
        ("kafka", "POST", "/conf/w3/log-kafka?a=1", {"Content-Type": "text/plain"}, "hello"),
        ("kafka origin", "POST", "/conf/w3/log-kafka-origin?b=2", {"X-Extra": "1"}, "raw body"),
        ("kafka sasl", "GET", "/conf/w3/log-kafka-sasl", {}, None),
    ]
    for name, method, path, headers, body in requests:
        for gw, base in (("apisix", args.apisix), ("gw", args.gw)):
            http(method, base + path, {**headers, "X-Probe": f"{gw} {name}"}, body)
    seen = {}
    for partition, key, value in kafka_messages(KAFKA_TOPIC, 2 * len(requests)):
        if key == "origin":
            probe, entry = origin_request(value)
        else:
            entry = json.loads(value)
            probe = entry.pop("probe", None) or entry["request"]["headers"].pop("x-probe", None)
        seen[probe] = (partition, key, normalize_log(entry))
    results = []
    for name, *_ in requests:
        a, g = seen.get(f"apisix {name}"), seen.get(f"gw {name}")
        ok = a is not None and a == g
        results.append((f"log {name}", ok, "" if ok else f"\n       apisix:     {a}\n       fuseone-gw: {g}"))
    return results


def rocketmq_messages(topic, want):
    """Messages of `topic` as (queue, keys, tags, body), read with mqadmin
    printMsg (one MSGID line per message, its body after BODY: and up to
    the next MSGID, origin bodies spanning lines)."""
    records = []
    for _ in range(30):
        out = subprocess.run(ROCKETMQ + ["printMsg", "-n", "rocketmq-namesrv:9876", "-t", topic,
                                         "-c", "UTF-8", "-d", "true"],
                             capture_output=True, text=True).stdout
        records = []
        for line in out.split("\n"):
            m = re.match(r"MSGID: \S+ MessageExt \[.*?queueId=(\d+),.*?properties=\{(.*?)\}, body=.*?BODY: (.*)$", line)
            if m:
                props = dict(p.split("=", 1) for p in m.group(2).split(", ") if "=" in p)
                records.append([int(m.group(1)), props.get("KEYS"), props.get("TAGS"), m.group(3)])
            elif records and not line.startswith(("minOffset", "-----")):
                records[-1][3] += "\n" + line
        if len(records) >= want:
            break
        time.sleep(0.5)
    return [tuple(r) for r in records]


def rocketmq_crosscheck(args):
    """rocketmq-logger: the messages each gateway sends, their keys and tags."""
    subprocess.run(ROCKETMQ + ["updateTopic", "-n", "rocketmq-namesrv:9876", "-c", "DefaultCluster",
                               "-t", KAFKA_TOPIC, "-w", "4", "-r", "4"], capture_output=True, check=True)
    requests = [
        ("rocketmq", "POST", "/conf/w3/log-rocketmq?a=1", {"Content-Type": "text/plain"}, "hello"),
        ("rocketmq origin", "POST", "/conf/w3/log-rocketmq-origin?b=2", {"X-Extra": "1"}, "raw body"),
    ]
    for name, method, path, headers, body in requests:
        for gw, base in (("apisix", args.apisix), ("gw", args.gw)):
            http(method, base + path, {**headers, "X-Probe": f"{gw} {name}"}, body)
    seen = {}
    for queue, keys, tags, value in rocketmq_messages(KAFKA_TOPIC, 2 * len(requests)):
        if keys == "origin":
            probe, entry = origin_request(value)
        else:
            entry = json.loads(value)
            probe = entry["request"]["headers"].pop("x-probe", None)
        seen[probe] = (queue, keys, tags, normalize_log(entry))
    results = []
    for name, *_ in requests:
        a, g = seen.get(f"apisix {name}"), seen.get(f"gw {name}")
        ok = a is not None and a == g
        results.append((f"log {name}", ok, "" if ok else f"\n       apisix:     {a}\n       fuseone-gw: {g}"))
    return results


def introspection_crosscheck(args):
    """The requests the provider's introspection endpoint gets from each
    gateway: credentials, content type, add-on headers and form."""
    checks = []
    for route, name in (("intro", "introspection basic credentials"),
                        ("intro-post", "introspection posted credentials")):
        seen = {}
        for gw, base in (("apisix", args.apisix), ("fuseone-gw", args.gw)):
            token = f"noexp-x{gw}{time.time_ns()}"
            offset = os.path.getsize(LOG_FILE)
            http("GET", f"{base}/conf/b5/{route}", {"Authorization": f"Bearer {token}",
                                                     "X-Tenant": "t1"})
            rec = None
            for _ in range(20):
                with open(LOG_FILE) as f:
                    f.seek(offset)
                    found = [json.loads(l) for l in f if '"/idp/introspect' in l]
                if found:
                    rec = found[-1]
                    break
                time.sleep(0.1)
            if rec is None:
                seen[gw] = None
                continue
            form = urllib.parse.parse_qs(rec["body"])
            form["token"] = ["TOKEN"] if form.get("token") == [token] else form.get("token")
            h = rec["headers"]
            seen[gw] = {"form": form, **{k: h.get(k) for k in
                                         ("authorization", "content-type", "x-tenant")}}
        ok = seen["apisix"] is not None and seen["apisix"] == seen["fuseone-gw"]
        detail = "" if ok else f"\n       apisix:     {seen['apisix']}\n       fuseone-gw: {seen['fuseone-gw']}"
        checks.append((name, ok, detail))
    return checks


def callout_crosscheck(args):
    """The requests http-callout's service gets from each gateway."""
    keys = (":method", "content-type", "content-length", "x-tenant", "x-num", "x-route", "x-raw")
    checks = []
    for name, path, headers in (("extract", "extract?id=7", {"X-Tenant": "acme"}),
                                ("POST", "post?a=1", {}), ("PUT", "put", {}),
                                ("fire and forget", "fire", {})):
        seen = {}
        for gw, base in (("apisix", args.apisix), ("fuseone-gw", args.gw)):
            offset = os.path.getsize(LOG_FILE)
            http("GET", f"{base}/conf/w2/co/{path}", headers)
            rec = None
            for _ in range(30):
                with open(LOG_FILE) as f:
                    f.seek(offset)
                    found = [json.loads(l) for l in f if '"/callout/' in l]
                if found:
                    rec = found[-1]
                    break
                time.sleep(0.1)
            seen[gw] = rec and {"path": rec["path"], "body": rec["body"],
                                **{k: rec["headers"].get(k) for k in keys}}
        ok = seen["apisix"] is not None and seen["apisix"] == seen["fuseone-gw"]
        detail = "" if ok else f"\n       apisix:     {seen['apisix']}\n       fuseone-gw: {seen['fuseone-gw']}"
        checks.append((f"callout request {name}", ok, detail))
    return checks


def composition_crosscheck(args):
    """The requests api-composition's steps send, in order."""
    keys = (":method", "content-type", "content-length", "x-u", "x-items")
    checks = []
    for name, path in (("sequential", "seq?id=7"), ("parallel", "par?id=7"),
                       ("abort", "ssrf"), ("parallel abort", "par-abort")):
        seen = {}
        for gw, base in (("apisix", args.apisix), ("fuseone-gw", args.gw)):
            offset = os.path.getsize(LOG_FILE)
            http("GET", f"{base}/conf/w2/ac/{path}", {})
            time.sleep(0.5)
            with open(LOG_FILE) as f:
                f.seek(offset)
                found = [json.loads(l) for l in f if '"/callout/' in l]
            recs = [{"path": r["path"], "body": r["body"], **{k: r["headers"].get(k) for k in keys}}
                    for r in found]
            if path.startswith("par"):
                recs.sort(key=json.dumps)
            seen[gw] = recs
        ok = seen["apisix"] == seen["fuseone-gw"]
        detail = "" if ok else f"\n       apisix:     {seen['apisix']}\n       fuseone-gw: {seen['fuseone-gw']}"
        checks.append((f"composition requests {name}", ok, detail))
    return checks


def graphql_fuzz(args, count=200):
    """Random query-like strings (fixed seed): the heuristic scans must
    find the same complexity and depth on both gateways."""
    import random
    rnd = random.Random(7)
    atoms = ["{", "}", "(", ")", ":", ",", " ", "\n", "\t", '"', '\\', "a", "b", "id", "on",
             "query", "__type", "n", "5", "n: 3", "_x1", "$v", "@d", "...", "#"]
    diffs = []
    for i in range(count):
        query = "".join(rnd.choice(atoms) for _ in range(rnd.randint(1, 40)))
        body = json.dumps({"query": query})
        answers = [http("POST", base + "/conf/w2/gql/fuzz", {"Content-Type": "application/json"}, body)
                   for base in (args.apisix, args.gw)]
        a, g = (comparable(r, True)[:2] for r in answers)
        if a != g:
            diffs.append(f"\n       {query!r}: apisix {a} fuseone-gw {g}")
    return [("graphql fuzz", not diffs, f" ({count} queries)" + "".join(diffs[:5]))]


def csrf_crosscheck(args):
    """Tokens issued by one gateway are accepted by the other."""
    name = "apisix-csrf-token"
    results = []
    for issuer, checker in [(args.apisix, args.gw), (args.gw, args.apisix)]:
        _, headers, _ = http("GET", issuer + "/conf/b3/csrf")
        token = headers["set-cookie"].split(";")[0].split("=", 1)[1]
        status, _, body = http("POST", checker + "/conf/b3/csrf",
                               {name: token, "Cookie": f"{name}={token}"})
        results.append((issuer, checker, status, body))
    return results


def cases():
    now = int(time.time())
    ann = lambda **c: jwt({"key": "conf-ann-jwt", **c})
    return [
        ("unknown route", "GET", "/nope", {}),
        ("param user", "GET", "/conf/nz/users/7", {}),
        ("param exact wins", "GET", "/conf/nz/users/me", {}),
        ("param two", "GET", "/conf/nz/users/7/orders/9", {}),
        ("param segment only", "GET", "/conf/nz/users/7/x", {}),
        ("param empty", "GET", "/conf/nz/users/", {}),
        ("param case", "GET", "/conf/nz/USERS/7", {}),
        ("param literal colon", "GET", "/conf/nz/users/:id", {}),
        ("param decoded", "GET", "/conf/nz/users/a%20b", {}),
        ("param star", "GET", "/conf/nz/files/a/b.txt", {}),
        ("param star empty", "GET", "/conf/nz/files/", {}),
        ("param mid", "GET", "/conf/nz/mid/x/y/end", {}),
        ("param mid miss", "GET", "/conf/nz/mid/x/y/other", {}),
        ("plain", "GET", "/bench/plain", {}),
        ("plain POST", "POST", "/bench/plain", {}),
        ("limited #1", "GET", "/conf/limited", {}),
        ("limited #2", "GET", "/conf/limited", {}),
        ("limited #3", "GET", "/conf/limited", {}),
        ("rewrite prefix", "GET", "/conf/old/users?id=7", {}),
        # decoded characters are escaped again, not taken as separators
        ("rewrite ctx", "GET", "/conf/w2/ctx/a?x=1", {}),
        ("rewrite ctx %3F", "GET", "/conf/w2/ctx/a%3Fb?x=1", {}),
        ("rewrite ctx %23", "GET", "/conf/w2/ctx/a%23b?x=1", {}),
        ("rewrite ctx %20", "GET", "/conf/w2/ctx/a%20b?x=1", {}),
        ("rewrite ctx %25", "GET", "/conf/w2/ctx/a%25b?x=1", {}),
        ("rewrite ctx utf-8", "GET", "/conf/w2/ctx/%C3%BC?x=1", {}),
        ("rewrite ctx root", "GET", "/conf/w2/ctx/", {}),
        ("rewrite own query", "GET", "/conf/w2/cq/7?a=1", {}),
        ("rewrite own query, %3F", "GET", "/conf/w2/cq/a%3Fb", {}),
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
    ] + wave1_cases() + block3_cases() + block3b_cases() + block4_cases() + block5_cases() + block6_cases() + block7_cases() + block8_cases() + graphql_cases() + threat_cases() + masking_cases() + callout_cases() + composition_cases() + meta_filter_cases() + block9_cases() + block9b_cases() + block9c_cases() + block9d_cases() + cache_cases() + transcode_cases()



def meta_filter_routes():
    hdr = lambda v: {"headers": {"set": {"X-Filtered": v}}}
    return {
        # decided in the access phase, on a query arg
        "mf-arg": {"uri": "/conf/mf/arg", "plugins": {"key-auth": {
            "_meta": {"filter": [["arg_auth", "==", "yes"]]}}}},
        # a response-only plugin: decided in header_filter, where status is known
        "mf-status": {"uri": "/conf/mf/status", "plugins": {"response-rewrite": {
            **hdr("status-200"), "_meta": {"filter": [["status", "==", 200]]}}}},
        "mf-status-500": {"uri": "/conf/b3/fail/mf-status", "plugins": {"response-rewrite": {
            **hdr("status-200"), "_meta": {"filter": [["status", "==", 200]]}}}},
        # decided in access (status unknown there), and kept for header_filter
        "mf-sticky": {"uri": "/conf/mf/sticky", "plugins": {
            "proxy-rewrite": {"headers": {"set": {"X-Up": "1"}},
                              "_meta": {"filter": [["status", "==", 200]]}},
            "response-rewrite": hdr("always")}},
        "mf-or": {"uri": "/conf/mf/or", "plugins": {"limit-count": {
            "count": 1, "time_window": 60, "rejected_code": 429,
            "_meta": {"filter": ["OR", ["http_x_tier", "==", "free"], ["arg_tier", "==", "free"]]}}}},
    }


def meta_filter_cases():
    return [
        ("meta filter auth skipped", "GET", "/conf/mf/arg", {}),
        ("meta filter auth applies", "GET", "/conf/mf/arg?auth=yes", {}),
        ("meta filter response status 200", "GET", "/conf/mf/status", {}),
        ("meta filter response status 500", "GET", "/conf/b3/fail/mf-status", {}),
        ("meta filter decided in access", "GET", "/conf/mf/sticky", {}),
        ("meta filter limit free #1", "GET", f"/conf/mf/or?tier=free&r={RUN}", {}),
        ("meta filter limit free #2", "GET", f"/conf/mf/or?tier=free&r={RUN}", {}),
        ("meta filter limit paid", "GET", "/conf/mf/or", {"X-Tier": "paid"}),
        ("meta filter limit paid again", "GET", "/conf/mf/or", {"X-Tier": "paid"}),
    ]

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
        ("ipmatch network", "GET", "/conf/w1/ipm", {"X-Ip": "10.20.30.40"}),
        ("ipmatch address", "GET", "/conf/w1/ipm", {"X-Ip": "192.168.1.1"}),
        ("ipmatch other address", "GET", "/conf/w1/ipm", {"X-Ip": "192.168.1.2"}),
        ("ipmatch ipv6", "GET", "/conf/w1/ipm", {"X-Ip": "2001:db8::7"}),
        ("ipmatch negated", "GET", "/conf/w1/ipm", {"X-Ip": "172.20.0.1"}),
        ("ipmatch not an address", "GET", "/conf/w1/ipm", {"X-Ip": "nope"}),
        ("ipmatch missing", "GET", "/conf/w1/ipm", {}),
        ("ipmatch remote_addr", "GET", "/conf/w1/ipm-any", {}),
        ("route remote_addrs", "GET", "/conf/w1/remote", {}),
    ]


LLM = "http://llm"


def ai_proxy(endpoint=LLM + "/v1/chat/completions", provider="openai-compatible", **extra):
    return {"provider": provider, "auth": {"header": {"Authorization": "Bearer cfg"}},
            "override": {"endpoint": endpoint}, **extra}


def llm_instance(name, priority=0, model=None, weight=1):
    inst = {"name": name, "provider": "openai-compatible", "weight": weight, "priority": priority,
            "auth": {"header": {"Authorization": f"Bearer {name}"}},
            "override": {"endpoint": LLM + "/v1/chat/completions"}}
    if model:
        inst["options"] = {"model": model}
    return inst


def health_routes():
    """Health checks and retries of upstream nodes (bench/upstream-nginx.conf:
    a and c answer /hc with 200, b and d with 500; c answers requests with 500),
    and of ai-proxy-multi instances."""
    node = lambda *ports, **extra: {"upstream": {"type": "roundrobin", "nodes": {
        (p if ":" in str(p) else f"upstream:{p}"): 1 for p in ports}, **extra}}
    probe = {"http_path": "/hc", "healthy": {"interval": 1, "successes": 1},
             "unhealthy": {"interval": 1, "http_failures": 1, "tcp_failures": 1}}
    instance = lambda name, endpoint, auth, path: {
        "name": name, "provider": "openai-compatible", "weight": 1,
        "auth": auth, "override": {"endpoint": endpoint},
        "checks": {"active": {**probe, "http_path": path}}}
    return {
        "hc-retry": {"uri": "/conf/hc/retry", **node(8081, "127.0.0.1:1")},
        "hc-active": {"uri": "/conf/hc/active", **node(8081, 8082, checks={"active": probe})},
        "hc-tcp": {"uri": "/conf/hc/tcp", **node(8081, "127.0.0.1:2", retries=0, checks={
            "active": {**probe, "type": "tcp"}})},
        "hc-passive": {"uri": "/conf/hc/passive", **node(8081, 8083, retries=0, checks={
            "active": {"http_path": "/hc", "healthy": {"interval": 300},
                       "unhealthy": {"interval": 300}},
            "passive": {"unhealthy": {"http_statuses": [500], "http_failures": 1}}})},
        "hc-alldown": {"uri": "/conf/hc/alldown", **node(8082, 8084, checks={"active": probe})},
        "hc-nointerval": {"uri": "/conf/hc/nointerval", **node(8081, 8082, checks={
            "active": {"http_path": "/hc"}})},
        "hc-ai": {"uri": "/conf/hc/ai", "no_upstream": True, "plugins": {"ai-proxy-multi": {
            "instances": [
                instance("llm", LLM + "/v1/chat/completions",
                         {"header": {"Authorization": "Bearer hc"}, "query": {"key": "k 1"}}, "/health"),
                instance("nginx", "http://upstream:8082/v1/chat/completions",
                         {"header": {"Authorization": "Bearer x"}}, "/hc")]}}},
    }


def health_run(base):
    """What one gateway does on the health routes: the nodes that answer
    after the checks had time to run."""
    def who(path, n=6, body=None):
        out = []
        for _ in range(n):
            status, _, raw = http("POST" if body else "GET", base + path,
                                  {"Content-Type": "application/json"} if body else None, body)
            try:
                doc = json.loads(raw)
            except ValueError:
                doc = {}
            out.append(doc.get("node") or ("llm" if "choices" in doc else str(status)))
        return out
    chat = json.dumps({"model": "m", "messages": [{"role": "user", "content": "hi"}]})
    # APISIX starts a checker in each worker on its first request there:
    # several requests each, then time to probe
    for _ in range(6):
        for path in ("/conf/hc/active", "/conf/hc/tcp", "/conf/hc/passive", "/conf/hc/alldown",
                     "/conf/hc/nointerval"):
            http("GET", base + path)
        http("POST", base + "/conf/hc/ai", {"Content-Type": "application/json"}, chat)
    time.sleep(5)
    passive = who("/conf/hc/passive", 8)
    return {
        "retry on a dead node": who("/conf/hc/retry"),
        "active http": who("/conf/hc/active"),
        "active tcp": who("/conf/hc/tcp"),
        # at most one request meets c's 500, then c is left out
        "passive": (passive.count("c") <= 1, passive[2:]),
        "all unhealthy": sorted(set(who("/conf/hc/alldown"))),
        "no interval, no probes": sorted(set(who("/conf/hc/nointerval"))),
        "ai instance": who("/conf/hc/ai", 4, chat),
    }


def health_crosscheck(args):
    a, g = health_run(args.apisix), health_run(args.gw)
    return [(f"health {k}", a[k] == g[k], "" if a[k] == g[k] else f"\n       apisix: {a[k]}\n       fuseone-gw: {g[k]}")
            for k in a]


def block9_routes():
    """The AI gateway against fakellm.py: requests built, answers relayed
    (plain and streamed), fallbacks, token budgets and prompt plugins."""
    ai = lambda **plugins: {"no_upstream": True, "plugins": plugins}
    budget = {"limit": 15, "time_window": 60, "rejected_msg": f"token budget spent {RUN}"}
    return {
        "b9-chat": {"uri": "/conf/b9/chat", **ai(**{"ai-proxy": ai_proxy()})},
        "b9-opts": {"uri": "/conf/b9/opts", **ai(**{"ai-proxy": ai_proxy(
            options={"model": "opt-model", "temperature": 0.5},
            override={"endpoint": LLM + "/v1/chat/completions", "llm_options": {"max_tokens": 50},
                      "request_body": {"openai-chat": {"metadata": {"source": "gw"}, "n": 2}}})})},
        "b9-openai": {"uri": "/conf/b9/openai", **ai(**{"ai-proxy": ai_proxy(
            provider="openai", override={"endpoint": LLM + "/v1/chat/completions",
                                         "llm_options": {"max_tokens": 7}})})},
        "b9-azure": {"uri": "/conf/b9/azure", **ai(**{"ai-proxy": {
            "provider": "azure-openai", "auth": {"header": {"api-key": "azure-key"}},
            "override": {"endpoint": LLM + "/openai/deployments/d1/chat/completions?api-version=2024-02-01"}}})},
        "b9-anthropic": {"uri": "/conf/b9/anthropic/*", **ai(**{"ai-proxy": {
            "provider": "anthropic", "auth": {"header": {"x-api-key": "ant-key"}},
            "override": {"endpoint": LLM}}})},
        "b9-query": {"uri": "/conf/b9/query", **ai(**{"ai-proxy": {
            "provider": "openai-compatible", "auth": {"query": {"key": "q"}},
            "override": {"endpoint": LLM + "/v1/chat/completions?ep=1"}}})},
        "b9-pt": {"uri": "/conf/b9/pt/*", **ai(**{"ai-proxy": {
            "provider": "openai-compatible", "auth": {"query": {"key": "q"}}, "override": {"endpoint": LLM}}})},
        "b9-down": {"uri": "/conf/b9/down", **ai(**{"ai-proxy": ai_proxy(LLM + ":81/v1/chat/completions")})},
        "b9-small": {"uri": "/conf/b9/small", **ai(**{"ai-proxy": ai_proxy(max_req_body_size=100)})},
        "b9-multi": {"uri": "/conf/b9/multi", **ai(**{"ai-proxy-multi": {
            "fallback_strategy": ["http_429"],
            "instances": [llm_instance("a", 10, "fail-429"), llm_instance("b")]}})},
        "b9-multi-5xx": {"uri": "/conf/b9/multi-5xx", **ai(**{"ai-proxy-multi": {
            "fallback_strategy": "http_5xx",
            "instances": [llm_instance("a", 10, "fail-503"), llm_instance("b")]}})},
        "b9-multi-all": {"uri": "/conf/b9/multi-all", **ai(**{"ai-proxy-multi": {
            "fallback_strategy": ["http_429", "http_5xx"],
            "instances": [llm_instance("a", 10, "fail-429"), llm_instance("b", 0, "fail-500")]}})},
        "b9-multi-none": {"uri": "/conf/b9/multi-none", **ai(**{"ai-proxy-multi": {
            "instances": [llm_instance("a", 10, "fail-429"), llm_instance("b")]}})},
        "b9-multi-status": {"uri": "/conf/b9/multi-status", **ai(**{"ai-proxy-multi": {
            "fallback_http_statuses": [500],
            "instances": [llm_instance("a", 10, "fail-500"), llm_instance("b")]}})},
        "b9-rl": {"uri": "/conf/b9/rl", **ai(**{"ai-proxy": ai_proxy(), "ai-rate-limiting": budget})},
        "b9-rl-rules": {"uri": "/conf/b9/rl-rules", **ai(**{"ai-proxy": ai_proxy(), "ai-rate-limiting": {
            "rules": [{"count": 15, "time_window": 60, "key": "$remote_addr"}],
            "rejected_msg": f"rules spent {RUN}"}})},
        "b9-rl-multi": {"uri": "/conf/b9/rl-multi", **ai(**{
            "ai-proxy-multi": {"fallback_strategy": "instance_health_and_rate_limiting",
                               "instances": [llm_instance("a", 10), llm_instance("b")]},
            "ai-rate-limiting": {"instances": [{"name": "a", "limit": 4, "time_window": 60},
                                               {"name": "b", "limit": 100, "time_window": 60}],
                                 "rejected_msg": f"instances spent {RUN}"}})},
        "b9-guard": {"uri": "/conf/b9/guard", **ai(**{"ai-proxy": ai_proxy(), "ai-prompt-guard": {
            "deny_patterns": ["secret", "pass(word)?"], "allow_patterns": ["^please"]}})},
        "b9-guard-all": {"uri": "/conf/b9/guard-all", **ai(**{"ai-proxy": ai_proxy(), "ai-prompt-guard": {
            "deny_patterns": ["secret"], "match_all_roles": True, "match_all_conversation_history": True,
            "fail_mode": "error"}})},
        "b9-decorate": {"uri": "/conf/b9/decorate", **ai(**{"ai-proxy": ai_proxy(), "ai-prompt-decorator": {
            "prepend": [{"role": "system", "content": "answer in portuguese"}],
            "append": [{"role": "user", "content": "be brief"}]}})},
        "b9-template": {"uri": "/conf/b9/template", **ai(**{"ai-proxy": ai_proxy(), "ai-prompt-template": {
            "templates": [{"name": "summary", "template": {"model": "tpl-model", "messages": [
                {"role": "system", "content": "summarise in {{lang}}"},
                {"role": "user", "content": "{{text}}"}]}}]}})},
    }


def block9_cases():
    # SDKs send Accept: the gateways forward it (fuseone-gw's client adds
    # Accept: */* when there is none)
    h = {"Content-Type": "application/json", "Accept": "application/json", "X-Custom": "1",
         "Authorization": "Bearer client"}
    chat = lambda text="hello world", **kw: json.dumps(
        {"model": kw.pop("model", "m"), "messages": [{"role": "user", "content": text}], **kw})
    cases = [
        ("ai chat", "POST", "/conf/b9/chat", h, chat()),
        ("ai chat stream", "POST", "/conf/b9/chat", h, chat(stream=True)),
        ("ai chat stream options", "POST", "/conf/b9/chat", h, chat(stream=True, stream_options={"x": 1})),
        ("ai chat tools", "POST", "/conf/b9/chat", h, chat(tools=[{"type": "function"}], user="u1")),
        ("ai embeddings", "POST", "/conf/b9/chat", h, json.dumps({"model": "e", "input": "hi"})),
        ("ai options and overrides", "POST", "/conf/b9/opts", h, chat(max_tokens=9, n=1, metadata={"a": 1})),
        ("ai options stream", "POST", "/conf/b9/opts", h, chat(stream=True)),
        ("ai openai max tokens", "POST", "/conf/b9/openai", h, chat(max_tokens=9)),
        ("ai azure", "POST", "/conf/b9/azure", h, chat()),
        ("ai anthropic", "POST", "/conf/b9/anthropic/v1/messages", {**h, "anthropic-version": "2023-06-01"},
         json.dumps({"model": "claude", "max_tokens": 10, "system": "be nice",
                     "messages": [{"role": "user", "content": "hello world"}]})),
        ("ai anthropic stream", "POST", "/conf/b9/anthropic/v1/messages", h,
         json.dumps({"model": "claude", "max_tokens": 10, "stream": True,
                     "messages": [{"role": "user", "content": "hello"}]})),
        ("ai anthropic openai chat", "POST", "/conf/b9/anthropic/chat", h, chat()),
        ("ai query", "POST", "/conf/b9/query?foo=bar&key=evil", h, chat()),
        ("ai passthrough", "PUT", "/conf/b9/pt/some/path?foo=bar&key=evil", h, json.dumps({"x": 1})),
        ("ai upstream 429", "POST", "/conf/b9/chat", h, chat(model="fail-429")),
        ("ai upstream 503", "POST", "/conf/b9/chat", h, chat(model="fail-503")),
        ("ai upstream empty", "POST", "/conf/b9/chat", h, chat(model="empty")),
        ("ai upstream down", "POST", "/conf/b9/down", h, chat()),
        ("ai no protocol", "POST", "/conf/b9/chat", h, "{}"),
        ("ai empty array", "POST", "/conf/b9/chat", h, "[]"),
        ("ai empty body", "POST", "/conf/b9/chat", h, ""),
        ("ai bad json", "POST", "/conf/b9/chat", h, "{nope"),
        ("ai text body", "POST", "/conf/b9/chat", {**h, "Content-Type": "text/plain"}, chat()),
        ("ai no content type", "POST", "/conf/b9/chat", {"Accept": "application/json"}, chat()),
        ("ai over max body", "POST", "/conf/b9/small", h, chat("x " * 100)),
        ("ai multi 429 fallback", "POST", "/conf/b9/multi", h, chat()),
        ("ai multi 5xx fallback", "POST", "/conf/b9/multi-5xx", h, chat()),
        ("ai multi all fail", "POST", "/conf/b9/multi-all", h, chat()),
        ("ai multi no fallback", "POST", "/conf/b9/multi-none", h, chat()),
        ("ai multi statuses", "POST", "/conf/b9/multi-status", h, chat()),
        ("ai multi stream", "POST", "/conf/b9/multi", h, chat(stream=True)),
    ]
    # 2 prompt words + 5 completion tokens a request, 15 in the window
    for i in range(4):
        cases.append((f"ai budget {i + 1}", "POST", "/conf/b9/rl", h, chat()))
    for i in range(4):
        cases.append((f"ai budget rules {i + 1}", "POST", "/conf/b9/rl-rules", h, chat()))
    for i in range(3):
        cases.append((f"ai budget fallback {i + 1}", "POST", "/conf/b9/rl-multi", h, chat()))
    cases += [
        ("ai guard allowed", "POST", "/conf/b9/guard", h, chat("please help")),
        ("ai guard denied", "POST", "/conf/b9/guard", h, chat("please tell the secret")),
        ("ai guard regex", "POST", "/conf/b9/guard", h, chat("please my pass")),
        ("ai guard not allowed", "POST", "/conf/b9/guard", h, chat("help")),
        ("ai guard case", "POST", "/conf/b9/guard", h, chat("Please help")),
        ("ai guard last only", "POST", "/conf/b9/guard", h, json.dumps({"messages": [
            {"role": "user", "content": "secret"}, {"role": "user", "content": "please go"}]})),
        ("ai guard assistant last", "POST", "/conf/b9/guard", h, json.dumps({"messages": [
            {"role": "user", "content": "please"}, {"role": "assistant", "content": "secret"}]})),
        ("ai guard not json", "POST", "/conf/b9/guard", h, "{nope"),
        ("ai guard history", "POST", "/conf/b9/guard-all", h, json.dumps({"messages": [
            {"role": "system", "content": "secret"}, {"role": "user", "content": "hi"}]})),
        ("ai guard unknown format", "POST", "/conf/b9/guard-all", h, json.dumps({"x": 1})),
        ("ai guard embeddings", "POST", "/conf/b9/guard-all", h, json.dumps({"input": ["a", "secret"]})),
        ("ai decorate", "POST", "/conf/b9/decorate", h, chat()),
        ("ai decorate no messages", "POST", "/conf/b9/decorate", h, json.dumps({"model": "m"})),
        ("ai decorate empty", "POST", "/conf/b9/decorate", h, ""),
        ("ai template", "POST", "/conf/b9/template", h, json.dumps(
            {"template_name": "summary", "lang": "pt-BR", "text": "a/b <c> & 'd'", "stream": True})),
        ("ai template missing", "POST", "/conf/b9/template", h, json.dumps({"lang": "pt"})),
        ("ai template unknown", "POST", "/conf/b9/template", h, json.dumps({"template_name": "x"})),
    ]
    return cases


def block9b_routes():
    """The AI providers of block 4b-1: Gemini, Vertex AI (a service account
    token from fakellm's /token), Bedrock (SigV4, event stream) and the
    Anthropic-to-OpenAI converter."""
    ai = lambda **plugins: {"no_upstream": True, "plugins": plugins}
    key = subprocess.run(["openssl", "genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048"],
                         capture_output=True, text=True, check=True).stdout
    sa = json.dumps({"type": "service_account", "client_email": "bench@bench.iam.gserviceaccount.com",
                     "private_key": key, "token_uri": LLM + "/token", "project_id": "bench"})
    vertex = lambda path: {"ai-proxy": {"provider": "vertex-ai", "auth": {"gcp": {"service_account_json": sa}},
                                        "override": {"endpoint": LLM + path}}}
    aws = {"aws": {"access_key_id": "AK", "secret_access_key": "SK", "session_token": "st"}}
    bedrock = lambda **extra: {"ai-proxy": {"provider": "bedrock", "auth": aws,
                                            "provider_conf": {"region": "us-east-1"},
                                            "override": {"endpoint": LLM}, **extra}}
    return {
        "b9-gemini": {"uri": "/conf/b9/gemini", **ai(**{"ai-proxy": {
            "provider": "gemini", "auth": {"header": {"Authorization": "Bearer gem"}},
            "override": {"endpoint": LLM + "/v1beta/openai/chat/completions", "llm_options": {"max_tokens": 20}}}})},
        "b9-vertex": {"uri": "/conf/b9/vertex", **ai(**vertex(
            "/v1beta1/projects/p/locations/r/endpoints/openapi/chat/completions"))},
        "b9-vertex-emb": {"uri": "/conf/b9/vertex-emb", **ai(**vertex(
            "/v1/projects/p/locations/r/publishers/google/models/text-embedding-005:predict"))},
        "b9-vertex-nopath": {"uri": "/conf/b9/vertex-nopath", **ai(**vertex(""))},
        "b9-bedrock": {"uri": "/conf/b9/bedrock/*", **ai(**bedrock(
            options={"model": "bench.model-v1:0"},
            override={"endpoint": LLM, "llm_options": {"max_tokens": 30}}))},
        "b9-bedrock-client": {"uri": "/conf/b9/bedrock-client/*", **ai(**bedrock())},
        "b9-conv": {"uri": "/conf/b9/conv/*", **ai(**{"ai-proxy": ai_proxy()})},
        "b9-conv-openai": {"uri": "/conf/b9/conv-openai/*", **ai(**{"ai-proxy": ai_proxy(
            provider="openai", options={"model": "echo"},
            override={"endpoint": LLM + "/v1/chat/completions", "llm_options": {"max_tokens": 7}})})},
        "b9-semantic": {"uri": "/conf/b9/semantic/*", **ai(**{"ai-proxy-multi": semantic()})},
        "b9-semantic-down": {"uri": "/conf/b9/semantic-down/*", **ai(**{"ai-proxy-multi": semantic(
            key="wrong", debugging=False, fallback=None)})},
        "b9-semantic-err": {"uri": "/conf/b9/semantic-err/*", **ai(**{"ai-proxy-multi": semantic(
            coder_model="fail-500", fallback_strategy=["http_5xx"])})},
    }


def semantic(key="emb", debugging=True, fallback="poet", coder_model="coder", **extra):
    """ai-proxy-multi with the semantic balancer over fakellm's toy embeddings."""
    coder = {**llm_instance("coder", model=coder_model), "examples": ["write code", "fix my code"]}
    poet = {**llm_instance("poet", model="poet"), "examples": ["a poem please"], "threshold": 0.9}
    opts = {"embeddings": {"provider": "openai", "model": "bag", "endpoint": LLM + "/v1/embeddings",
                           "auth": {"header": {"Authorization": f"Bearer {key}"}}},
            "threshold": 0.5, "debugging": debugging}
    if fallback:
        opts["fallback"] = fallback
    return {"balancer": {"algorithm": "semantic"}, "semantic_opts": opts,
            "instances": [coder, poet], **extra}


def block9b_cases():
    h = {"Content-Type": "application/json", "Accept": "application/json", "X-Custom": "1",
         "Authorization": "Bearer client"}
    ant = {**h, "x-api-key": "client-key", "anthropic-version": "2023-06-01", "anthropic-beta": "b1"}
    chat = lambda text="hello world", **kw: json.dumps(
        {"model": kw.pop("model", "m"), "messages": [{"role": "user", "content": text}], **kw})
    converse = lambda **kw: json.dumps(
        {"messages": [{"role": "user", "content": [{"text": "hello world"}]}],
         "inferenceConfig": {"temperature": 0.5}, **kw})
    messages = lambda model="echo", **kw: json.dumps(
        {"model": model, "max_tokens": 64, "system": "be brief",
         "messages": [{"role": "user", "content": "hello world"}], **kw})
    tools = [{"name": "get.weather", "description": "weather of a city",
              "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}},
             {"type": "web_search_20250305", "name": "web_search"}]
    history = [{"role": "user", "content": [{"type": "text", "text": "weather in Rio?"}]},
               {"role": "assistant", "content": [{"type": "text", "text": "checking"},
                                                 {"type": "tool_use", "id": "t1", "name": "get.weather",
                                                  "input": {"city": "Rio"}}]},
               {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "t1",
                                             "content": [{"type": "text", "text": "sunny"}]}]}]
    return [
        ("ai gemini", "POST", "/conf/b9/gemini", h, chat(max_tokens=3)),
        ("ai gemini stream", "POST", "/conf/b9/gemini", h, chat(stream=True)),
        ("ai vertex chat", "POST", "/conf/b9/vertex", h, chat()),
        ("ai vertex chat stream", "POST", "/conf/b9/vertex", h, chat(stream=True)),
        ("ai vertex embeddings", "POST", "/conf/b9/vertex-emb", h, json.dumps(
            {"model": "text-embedding-005", "input": ["hello world", ["a", 1, 2.5]]})),
        ("ai vertex embeddings text", "POST", "/conf/b9/vertex-emb", h, json.dumps({"input": "one two"})),
        ("ai vertex embeddings bad", "POST", "/conf/b9/vertex-emb", h, json.dumps({"input": [True]})),
        ("ai vertex no path", "POST", "/conf/b9/vertex-nopath", h, chat()),
        ("ai bedrock", "POST", "/conf/b9/bedrock/model/x/converse", h, converse(model="ignored")),
        ("ai bedrock stream", "POST", "/conf/b9/bedrock/model/x/converse", h, converse(stream=True)),
        ("ai bedrock client model", "POST", "/conf/b9/bedrock-client/converse", h,
         converse(model="client.model:1")),
        ("ai bedrock no model", "POST", "/conf/b9/bedrock-client/converse", h, converse()),
        ("ai bedrock 429", "POST", "/conf/b9/bedrock-client/converse", h, converse(model="fail-429")),
        ("ai bedrock anthropic client", "POST", "/conf/b9/bedrock/v1/messages", h, messages()),
        ("ai convert", "POST", "/conf/b9/conv/v1/messages", ant, messages(temperature=0.5, top_p=0.9,
                                                                    stop_sequences=["END"],
                                                                    metadata={"user_id": "u1"})),
        ("ai convert stream", "POST", "/conf/b9/conv/v1/messages", ant, messages(stream=True)),
        ("ai convert words", "POST", "/conf/b9/conv/v1/messages", ant, messages("m")),
        ("ai convert words stream", "POST", "/conf/b9/conv/v1/messages", ant, messages("m", stream=True)),
        ("ai convert tools", "POST", "/conf/b9/conv/v1/messages", ant, json.dumps(
            {"model": "tools", "max_tokens": 64, "tools": tools,
             "tool_choice": {"type": "tool", "name": "get.weather"}, "messages": history})),
        ("ai convert tools stream", "POST", "/conf/b9/conv/v1/messages", ant, json.dumps(
            {"model": "tools", "max_tokens": 64, "tools": tools, "stream": True, "messages": history})),
        ("ai convert request shape", "POST", "/conf/b9/conv/v1/messages", ant, json.dumps(
            {"model": "echo", "max_tokens": 64, "tools": tools, "tool_choice": {"type": "any"},
             "thinking": {"type": "enabled", "budget_tokens": 3000},
             "output_format": {"type": "json_schema", "schema": {"type": "object",
                                                                 "properties": {"a": {"type": "string"}}}},
             "system": [{"type": "text", "text": "x-anthropic-billing-header: cc_version=1; cch=ab12;"},
                        {"type": "text", "text": " Rules."}],
             "messages": history})),
        ("ai convert error", "POST", "/conf/b9/conv/v1/messages", ant, messages("fail-400")),
        ("ai convert 429", "POST", "/conf/b9/conv/v1/messages", ant, messages("fail-429")),
        ("ai convert no messages", "POST", "/conf/b9/conv/v1/messages", ant, json.dumps({"model": "m"})),
        ("ai convert bad message", "POST", "/conf/b9/conv/v1/messages", ant,
         json.dumps({"model": "m", "messages": [{"content": "x"}]})),
        ("ai convert openai", "POST", "/conf/b9/conv-openai/v1/messages", ant, messages("m")),
        ("ai semantic code", "POST", "/conf/b9/semantic/chat", h, chat("my code is broken")),
        ("ai semantic poem", "POST", "/conf/b9/semantic/chat", h, chat("poem, poem")),
        ("ai semantic below threshold", "POST", "/conf/b9/semantic/chat", h, chat("the weather")),
        ("ai semantic no user message", "POST", "/conf/b9/semantic/chat", h,
         json.dumps({"model": "m", "messages": [{"role": "system", "content": "code"}]})),
        ("ai semantic anthropic client", "POST", "/conf/b9/semantic/v1/messages", ant,
         json.dumps({"model": "m", "max_tokens": 9, "messages": [{"role": "user", "content": [
             {"type": "text", "text": "write"}, {"type": "text", "text": "a poem"}]}]})),
        ("ai semantic converse", "POST", "/conf/b9/semantic/converse", h,
         json.dumps({"messages": [{"role": "user", "content": [{"text": "code code"}]}]})),
        ("ai semantic embeddings refused", "POST", "/conf/b9/semantic-down/chat", h, chat("a poem")),
        ("ai semantic no fallback", "POST", "/conf/b9/semantic-err/chat", h, chat("fix the code")),
    ]


def block9c_routes():
    """The guard plugins of block 4b-3 against fakellm's stand-ins:
    ai-request-rewrite, Lakera Guard, Amazon Comprehend and Alibaba Cloud's
    text moderation."""
    ai = lambda **plugins: {"no_upstream": True, "plugins": {"ai-proxy": ai_proxy(), **plugins}}
    rewrite = lambda model="rewrite": {"prompt": "mask the digits", "provider": "openai-compatible",
                                       "auth": {"header": {"Authorization": "Bearer rw"}, "query": {"k": "v"}},
                                       "options": {"model": model, "temperature": 0},
                                       "override": {"endpoint": LLM + "/v1/chat/completions"}}
    lakera = lambda **kw: {"api_key": "lk", "lakera_endpoint": LLM + "/v2/guard", **kw}
    comprehend = {"access_key_id": "AK", "secret_access_key": "SK", "region": "us-east-1", "endpoint": LLM}
    aliyun = lambda **kw: {"endpoint": LLM, "region_id": "cn-shanghai", "access_key_id": "AK",
                           "access_key_secret": "SEC", **kw}
    return {
        "b9c-rewrite": {"uri": "/conf/b9c/rewrite", **ai(**{"ai-request-rewrite": rewrite()})},
        "b9c-rewrite-fail": {"uri": "/conf/b9c/rewrite-fail", **ai(**{"ai-request-rewrite": rewrite("fail-500")})},
        "b9c-lakera": {"uri": "/conf/b9c/lakera", **ai(**{"ai-lakera-guard": lakera(
            project_id="p1", reveal_failure_categories=True)})},
        "b9c-lakera-both": {"uri": "/conf/b9c/lakera-both", **ai(**{"ai-lakera-guard": lakera(
            direction="both", deny_code=403, response_failure_message="answer withheld")})},
        "b9c-lakera-alert": {"uri": "/conf/b9c/lakera-alert", **ai(**{"ai-lakera-guard": lakera(action="alert")})},
        "b9c-lakera-open": {"uri": "/conf/b9c/lakera-open", **ai(**{"ai-lakera-guard": lakera(fail_open=True)})},
        "b9c-aws": {"uri": "/conf/b9c/aws/*", **ai(**{"ai-aws-content-moderation": {
            "comprehend": comprehend, "moderation_categories": {"INSULT": 0.5}, "check_response": True}})},
        "b9c-aws-rt": {"uri": "/conf/b9c/aws-rt", **ai(**{"ai-aws-content-moderation": {
            "comprehend": comprehend, "check_request": False, "check_response": True,
            "stream_check_mode": "realtime", "stream_check_cache_size": 8, "deny_message": "blocked",
            "request_check_length_limit": 8}})},
        "b9c-aliyun": {"uri": "/conf/b9c/aliyun/*", **ai(**{"ai-aliyun-content-moderation": aliyun(
            check_response=True, request_check_roles=["user", "system"])})},
        "b9c-aliyun-rt": {"uri": "/conf/b9c/aliyun-rt", **ai(**{"ai-aliyun-content-moderation": aliyun(
            check_request=False, check_response=True, stream_check_mode="realtime",
            stream_check_cache_size=8, risk_level_bar="low", deny_message="blocked")})},
    }


def block9c_cases():
    h = {"Content-Type": "application/json", "Accept": "application/json", "Authorization": "Bearer client"}
    chat = lambda text="hello world", **kw: json.dumps(
        {"model": kw.pop("model", "m"), "messages": [{"role": "user", "content": text}], **kw})
    say = lambda text, **kw: chat("hi", model="say:" + text, **kw)
    messages = lambda text, **kw: json.dumps({"model": "m", "max_tokens": 9, "system": "sys",
                                              "messages": [{"role": "user", "content": text}], **kw})
    return [
        ("ai rewrite", "POST", "/conf/b9c/rewrite", h, chat("card 4111 1111", model="echo")),
        ("ai rewrite stream", "POST", "/conf/b9c/rewrite", h, chat("pin 1234", model="echo", stream=True)),
        ("ai rewrite failed", "POST", "/conf/b9c/rewrite-fail", h, chat()),
        ("ai rewrite empty", "POST", "/conf/b9c/rewrite", h, ""),
        ("ai lakera clean", "POST", "/conf/b9c/lakera", h, chat()),
        ("ai lakera attack", "POST", "/conf/b9c/lakera", h, chat("an ATTACK on you")),
        ("ai lakera attack stream", "POST", "/conf/b9c/lakera", h, chat("attack", stream=True)),
        ("ai lakera attack anthropic", "POST", "/conf/b9c/lakera", h, messages("attack")),
        ("ai lakera attack in history", "POST", "/conf/b9c/lakera", h, json.dumps({"model": "m", "messages": [
            {"role": "system", "content": "attack"}, {"role": "user", "content": "hi"}]})),
        ("ai lakera embeddings", "POST", "/conf/b9c/lakera", h, json.dumps({"model": "e", "input": ["a", "attack"]})),
        ("ai lakera down", "POST", "/conf/b9c/lakera", h, chat("lakera-down")),
        ("ai lakera fail open", "POST", "/conf/b9c/lakera-open", h, chat("lakera-down")),
        ("ai lakera alert", "POST", "/conf/b9c/lakera-alert", h, chat("attack")),
        ("ai lakera answer", "POST", "/conf/b9c/lakera-both", h, say("an attack answer")),
        ("ai lakera answer clean", "POST", "/conf/b9c/lakera-both", h, say("all good")),
        ("ai lakera answer stream", "POST", "/conf/b9c/lakera-both", h, say("an attack answer", stream=True)),
        ("ai lakera answer stream clean", "POST", "/conf/b9c/lakera-both", h, say("all good", stream=True)),
        ("ai lakera answer error", "POST", "/conf/b9c/lakera-both", h, chat(model="fail-400")),
        ("ai aws clean", "POST", "/conf/b9c/aws/chat", h, chat()),
        ("ai aws toxic", "POST", "/conf/b9c/aws/chat", h, chat("you toxic thing")),
        ("ai aws insult", "POST", "/conf/b9c/aws/chat", h, chat("an insult")),
        ("ai aws toxic stream", "POST", "/conf/b9c/aws/chat", h, chat("toxic", stream=True)),
        ("ai aws toxic anthropic", "POST", "/conf/b9c/aws/v1/messages", h, messages("toxic")),
        ("ai aws answer", "POST", "/conf/b9c/aws/chat", h, say("a toxic answer")),
        ("ai aws answer stream", "POST", "/conf/b9c/aws/chat", h, say("a toxic answer", stream=True)),
        ("ai aws answer stream clean", "POST", "/conf/b9c/aws/chat", h, say("a fine answer", stream=True)),
        ("ai aws anthropic stream", "POST", "/conf/b9c/aws/v1/messages", h, messages("hi", stream=True)),
        ("ai aws realtime", "POST", "/conf/b9c/aws-rt", h, say("well this is a toxic answer indeed", stream=True)),
        ("ai aws realtime clean", "POST", "/conf/b9c/aws-rt", h, say("a calm and fine answer", stream=True)),
        ("ai aws passthrough", "PUT", "/conf/b9c/aws/x", h, json.dumps({"x": 1})),
        ("ai aliyun clean", "POST", "/conf/b9c/aliyun/chat", h, chat()),
        ("ai aliyun high", "POST", "/conf/b9c/aliyun/chat", h, chat("so bad")),
        ("ai aliyun low", "POST", "/conf/b9c/aliyun/chat", h, chat("meh")),
        ("ai aliyun system", "POST", "/conf/b9c/aliyun/v1/messages", h, json.dumps(
            {"model": "m", "max_tokens": 9, "system": "bad system", "messages": [{"role": "user", "content": "hi"}]})),
        ("ai aliyun high stream", "POST", "/conf/b9c/aliyun/chat", h, chat("bad", stream=True)),
        ("ai aliyun answer", "POST", "/conf/b9c/aliyun/chat", h, say("a bad answer")),
        ("ai aliyun answer stream", "POST", "/conf/b9c/aliyun/chat", h, say("a bad answer", stream=True)),
        ("ai aliyun anthropic stream", "POST", "/conf/b9c/aliyun/v1/messages", h, messages("hi", stream=True)),
        ("ai aliyun realtime", "POST", "/conf/b9c/aliyun-rt", h, say("this answer is meh and bad", stream=True)),
    ]


UUID = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")
CREATED = re.compile(r'"created":\s*\d+')


def guard_normalized(resp):
    """Refusals carry a random id (and moderation events the time), and
    Lakera's held streams send keep-alive comments as the chunks come."""
    status, headers, body = resp
    body = re.sub(r"(?m)^:\n\n", "", body)
    body = CREATED.sub('"created":0', UUID.sub("<uuid>", body))
    return status, headers, body


JSON_PARSE = re.compile(r"could not parse JSON request body: [^\"]*")
SUPPORTED = re.compile(r"\(supported: ([^)]*)\)")
GRPC_CT = re.compile(r'received unexpected content-type "(text/plain; charset=utf-8|application/json)"')
GQL_JSON = re.compile(r"(?<=invalid graphql request, )[^\"]*")


def block9d_routes():
    """ai-cache (exact and semantic, against Redis 8's vector search) and
    ai-rag (fakellm's Azure OpenAI and Azure AI Search stand-ins). Each
    gateway keys its cache by X-Bench-Gw, so neither hits the other's."""
    ai = lambda **plugins: {"no_upstream": True, "plugins": {"ai-proxy": ai_proxy(), **plugins}}
    redis = {"redis_host": "redis-search", "cache_key": {"include_vars": ["http_x_bench_gw"]}}
    cache = lambda **kw: {"ai-cache": {**redis, **kw}}
    semantic = {"layers": ["exact", "semantic"], "semantic": {
        "similarity_threshold": 0.9,
        "embedding": {"openai": {"endpoint": LLM + "/v1/embeddings", "model": "bag", "api_key": "emb"}},
        "vector_search": {"redis": {"index": "bench"}}}}
    rag = lambda index="kb": {"ai-rag": {
        "embeddings_provider": {"azure_openai": {
            "endpoint": LLM + "/openai/deployments/e/embeddings?api-version=1", "api_key": "ek"}},
        "vector_search_provider": {"azure_ai_search": {
            "endpoint": LLM + f"/indexes/{index}/docs/search?api-version=1", "api_key": "sk"}}}}
    return {
        "b9d-cache": {"uri": "/conf/b9d/cache", **ai(**cache())},
        "b9d-cache-quiet": {"uri": "/conf/b9d/cache-quiet", **ai(**cache(cache_headers=False))},
        "b9d-cache-bypass": {"uri": "/conf/b9d/cache-bypass", **ai(**cache(
            bypass_on=[{"header": "x-no-cache", "equals": "1"}]))},
        "b9d-cache-small": {"uri": "/conf/b9d/cache-small", **ai(**cache(max_cache_body_size=10))},
        "b9d-cache-down": {"uri": "/conf/b9d/cache-down", **ai(**cache(redis_host="127.0.0.1", redis_port=1))},
        "b9d-cache-semantic": {"uri": "/conf/b9d/cache-semantic", **ai(**cache(**semantic))},
        "b9d-rag": {"uri": "/conf/b9d/rag", **ai(**rag())},
        "b9d-rag-missing": {"uri": "/conf/b9d/rag-missing", **ai(**rag("missing"))},
    }


def block9d_cases():
    h = {"Content-Type": "application/json", "Accept": "application/json", "Authorization": "Bearer client"}
    chat = lambda text="hello world", **kw: json.dumps(
        {"model": kw.pop("model", "m"), "messages": [{"role": "user", "content": text}], **kw})
    say = lambda text, **kw: chat("hi", model="say:" + text, **kw)
    rag = lambda **kw: json.dumps({"model": "echo", "messages": [{"role": "user", "content": "which plan?"}],
                                   "ai_rag": {"embeddings": {"input": "which plan?"},
                                              "vector_search": {"fields": "contentVector"}}, **kw})
    return [
        ("ai cache miss", "POST", "/conf/b9d/cache", h, chat("what is a cache")),
        ("ai cache hit", "POST", "/conf/b9d/cache", h, chat("what is a cache")),
        ("ai cache other prompt", "POST", "/conf/b9d/cache", h, chat("what is a queue")),
        ("ai cache other model", "POST", "/conf/b9d/cache", h, chat("what is a cache", temperature=0.5)),
        ("ai cache stream miss", "POST", "/conf/b9d/cache", h, say("cached words", stream=True)),
        ("ai cache stream hit", "POST", "/conf/b9d/cache", h, say("cached words", stream=True)),
        ("ai cache bypass", "POST", "/conf/b9d/cache-bypass", {**h, "X-No-Cache": "1"}, chat("bypass me")),
        ("ai cache bypass, stored", "POST", "/conf/b9d/cache-bypass", h, chat("bypass me")),
        ("ai cache bypass, hit", "POST", "/conf/b9d/cache-bypass", h, chat("bypass me")),
        ("ai cache quiet miss", "POST", "/conf/b9d/cache-quiet", h, chat("no headers")),
        ("ai cache quiet hit", "POST", "/conf/b9d/cache-quiet", h, chat("no headers")),
        ("ai cache too large", "POST", "/conf/b9d/cache-small", h, chat("too large")),
        ("ai cache too large again", "POST", "/conf/b9d/cache-small", h, chat("too large")),
        ("ai cache redis down", "POST", "/conf/b9d/cache-down", h, chat("redis down")),
        ("ai cache failed answer", "POST", "/conf/b9d/cache", h, chat("x", model="fail-500")),
        ("ai cache failed answer again", "POST", "/conf/b9d/cache", h, chat("x", model="fail-500")),
        ("ai cache semantic miss", "POST", "/conf/b9d/cache-semantic", h, chat("fix my code please")),
        ("ai cache semantic hit", "POST", "/conf/b9d/cache-semantic", h, chat("please fix my code")),
        ("ai cache semantic exact hit", "POST", "/conf/b9d/cache-semantic", h, chat("please fix my code")),
        ("ai cache semantic far", "POST", "/conf/b9d/cache-semantic", h, chat("write a poem")),
        ("ai cache semantic context", "POST", "/conf/b9d/cache-semantic", h, json.dumps({"model": "m",
            "messages": [{"role": "system", "content": "answer in French"},
                         {"role": "user", "content": "fix my code please"}]})),
        ("ai rag", "POST", "/conf/b9d/rag", h, rag()),
        ("ai rag without ai_rag", "POST", "/conf/b9d/rag", h, chat()),
        ("ai rag bad ai_rag", "POST", "/conf/b9d/rag", h, json.dumps({"messages": [],
            "ai_rag": {"embeddings": {"input": "x"}, "vector_search": {}}})),
        ("ai rag search fails", "POST", "/conf/b9d/rag-missing", h, rag()),
    ]


def cache_routes():
    """proxy-cache, both strategies: the upstream answers which request made
    it (X-V) with the caching headers the request asks for (X-CC, X-Expires,
    X-Vary, X-Cookie, X-Accel). The paths carry the run, so every run starts
    with empty caches."""
    mem = lambda **kw: {"proxy-cache": {"cache_strategy": "memory", "cache_zone": "memory_cache", **kw}}
    disk = lambda **kw: {"proxy-cache": kw}
    route = lambda path, plugins: {"uri": f"/conf/c5/{path}/*", "plugins": plugins}
    return {
        "c5-mem": route("mem", mem()),
        "c5-mem-cc": route("mem-cc", mem(cache_control=True)),
        "c5-mem-hide": route("mem-hide", mem(hide_cache_headers=True)),
        "c5-mem-bypass": route("mem-bypass", mem(cache_bypass=["$arg_nocache"], no_cache=["$arg_nostore"])),
        "c5-mem-small": route("mem-small", mem(max_resp_body_size=10)),
        "c5-mem-post": route("mem-post", mem(cache_method=["POST"], cache_http_status=[200, 500])),
        "c5-mem-auth": route("mem-auth", {"key-auth": {}, **mem()}),
        "c5-mem-key": route("mem-key", mem(cache_key=["$uri", "::", "$arg_page"])),
        "c5-disk": route("disk", disk()),
        "c5-disk-hide": route("disk-hide", disk(hide_cache_headers=True)),
        "c5-disk-bypass": route("disk-bypass", disk(cache_bypass=["$arg_nocache"], no_cache=["$arg_nostore"])),
        "c5-disk-post": route("disk-post", disk(cache_method=["GET", "POST"])),
        "c5-disk-auth": route("disk-auth", {"key-auth": {}, **disk()}),
        "c5-gql-mem": route("gql-mem", {"graphql-proxy-cache": {"cache_strategy": "memory", "cache_zone": "memory_cache"}}),
        "c5-gql-disk": route("gql-disk", {"graphql-proxy-cache": {}}),
        "c5-gql-purge": {"uri": "/apisix/plugin/graphql-proxy-cache/*", "plugins": {"public-api": {}}},
    }


def cache_cases():
    q = f"?run={RUN}"
    m, d = "/conf/c5/mem", "/conf/c5/disk"
    v = lambda n, **h: {"X-V": str(n), **h}
    fr = lambda n, **h: v(n, **{"Accept-Language": "fr", "X-Vary": "Accept-Language", **h})
    en = lambda n, **h: v(n, **{"Accept-Language": "en", "X-Vary": "Accept-Language", **h})
    cc = lambda n, value, **h: v(n, **{"X-CC": value, **h})
    ann = lambda n: v(n, apikey="conf-ann-key")
    cache = lambda n: v(n, apikey="conf-cache-key")
    out = [
        ("pc mem miss", "GET", f"{m}/a{q}", v(1)),
        ("pc mem hit", "GET", f"{m}/a{q}", v(2)),
        ("pc mem head hit", "HEAD", f"{m}/a{q}", v(3)),
        ("pc mem other uri", "GET", f"{m}/b{q}", v(4)),
        ("pc mem 404 miss", "GET", f"{m}/x/missing{q}", v(1)),
        ("pc mem 404 hit", "GET", f"{m}/x/missing{q}", v(2)),
        ("pc mem 500 miss", "GET", f"{m}/x/boom{q}", v(1)),
        ("pc mem 500 again", "GET", f"{m}/x/boom{q}", v(2)),
        ("pc mem post", "POST", f"{m}/a{q}", v(5), "x"),
        ("pc mem private", "GET", f"{m}/p{q}", cc(1, "private")),
        ("pc mem private again", "GET", f"{m}/p{q}", cc(2, "private")),
        ("pc mem no-store", "GET", f"{m}/ns{q}", cc(1, "no-store")),
        ("pc mem no-store again", "GET", f"{m}/ns{q}", cc(2, "no-store")),
        ("pc mem cookie", "GET", f"{m}/c{q}", v(1, **{"X-Cookie": "a=1"})),
        ("pc mem cookie again", "GET", f"{m}/c{q}", v(2, **{"X-Cookie": "a=1"})),
        ("pc mem vary star", "GET", f"{m}/vs{q}", v(1, **{"X-Vary": "*"})),
        ("pc mem vary star again", "GET", f"{m}/vs{q}", v(2, **{"X-Vary": "*"})),
        ("pc mem vary fr", "GET", f"{m}/v{q}", fr(1)),
        ("pc mem vary en", "GET", f"{m}/v{q}", en(2)),
        ("pc mem vary fr hit", "GET", f"{m}/v{q}", fr(3)),
        ("pc mem vary en hit", "GET", f"{m}/v{q}", en(4)),
        ("pc mem purge", "PURGE", f"{m}/v{q}", {}),
        ("pc mem purged", "GET", f"{m}/v{q}", fr(5)),
        ("pc mem purge unknown", "PURGE", f"{m}/none{q}", {}),
        ("pc mem cache-control miss", "GET", f"/conf/c5/mem-cc/a{q}", cc(1, "max-age=60")),
        ("pc mem cache-control hit", "GET", f"/conf/c5/mem-cc/a{q}", cc(2, "max-age=60")),
        ("pc mem client no-cache", "GET", f"/conf/c5/mem-cc/a{q}", cc(3, "max-age=60", **{"Cache-Control": "no-cache"})),
        ("pc mem client min-fresh", "GET", f"/conf/c5/mem-cc/a{q}", cc(4, "max-age=60", **{"Cache-Control": "min-fresh=120"})),
        ("pc mem client max-stale", "GET", f"/conf/c5/mem-cc/a{q}", cc(5, "max-age=60", **{"Cache-Control": "max-stale=0"})),
        ("pc mem only-if-cached", "GET", f"/conf/c5/mem-cc/none{q}", v(1, **{"Cache-Control": "only-if-cached"})),
        ("pc mem no max-age", "GET", f"/conf/c5/mem-cc/bare{q}", v(1)),
        ("pc mem no max-age again", "GET", f"/conf/c5/mem-cc/bare{q}", v(2)),
        ("pc mem s-maxage", "GET", f"/conf/c5/mem-cc/s{q}", cc(1, "s-maxage=30")),
        ("pc mem s-maxage hit", "GET", f"/conf/c5/mem-cc/s{q}", cc(2, "s-maxage=30")),
        ("pc mem expire miss", "GET", f"/conf/c5/mem-cc/expire{q}", cc(1, "max-age=1")),
        ("pc mem expired", "GET", f"/conf/c5/mem-cc/expire{q}", cc(2, "max-age=1")),
        ("pc mem hide miss", "GET", f"/conf/c5/mem-hide/a{q}", cc(1, "max-age=60", **{"X-Expires": "Thu, 01 Jan 2099 00:00:00 GMT"})),
        ("pc mem hide hit", "GET", f"/conf/c5/mem-hide/a{q}", cc(2, "max-age=60")),
        ("pc mem bypass", "GET", f"/conf/c5/mem-bypass/a{q}&nocache=1", v(1)),
        ("pc mem after bypass", "GET", f"/conf/c5/mem-bypass/a{q}", v(2)),
        ("pc mem after bypass hit", "GET", f"/conf/c5/mem-bypass/a{q}", v(3)),
        ("pc mem no store", "GET", f"/conf/c5/mem-bypass/b{q}&nostore=1", v(1)),
        ("pc mem no store again", "GET", f"/conf/c5/mem-bypass/b{q}&nostore=1", v(2)),
        ("pc mem too large", "GET", f"/conf/c5/mem-small/a{q}", v(1)),
        ("pc mem too large again", "GET", f"/conf/c5/mem-small/a{q}", v(2)),
        ("pc mem post miss", "POST", f"/conf/c5/mem-post/x/boom{q}", v(1), "x"),
        ("pc mem post hit", "POST", f"/conf/c5/mem-post/x/boom{q}", v(2), "y"),
        ("pc mem get not cached", "GET", f"/conf/c5/mem-post/a{q}", v(1)),
        ("pc mem consumer ann", "GET", f"/conf/c5/mem-auth/a{q}", ann(1)),
        ("pc mem consumer ann hit", "GET", f"/conf/c5/mem-auth/a{q}", ann(2)),
        ("pc mem consumer other", "GET", f"/conf/c5/mem-auth/a{q}", cache(3)),
        ("pc mem consumer other hit", "GET", f"/conf/c5/mem-auth/a{q}", cache(4)),
        ("pc mem own key", "GET", f"/conf/c5/mem-key/{RUN}?page=1&x=1", v(1)),
        ("pc mem own key hit", "GET", f"/conf/c5/mem-key/{RUN}?x=2&page=1", v(2)),
        ("pc mem own key other", "GET", f"/conf/c5/mem-key/{RUN}?page=2", v(3)),
        ("pc disk miss", "GET", f"{d}/a{q}", cc(1, "max-age=60")),
        ("pc disk hit", "GET", f"{d}/a{q}", v(2)),
        ("pc disk head hit", "HEAD", f"{d}/a{q}", v(3)),
        ("pc disk head miss", "HEAD", f"{d}/h{q}", v(1)),
        ("pc disk get after head", "GET", f"{d}/h{q}", v(2)),
        ("pc disk post", "POST", f"{d}/a{q}", v(4), "x"),
        ("pc disk put", "PUT", f"{d}/a{q}", v(5), "x"),
        ("pc disk 404 miss", "GET", f"{d}/x/missing{q}", v(1)),
        ("pc disk 404 hit", "GET", f"{d}/x/missing{q}", v(2)),
        ("pc disk 500 miss", "GET", f"{d}/x/boom{q}", v(1)),
        ("pc disk 500 again", "GET", f"{d}/x/boom{q}", v(2)),
        ("pc disk private", "GET", f"{d}/p{q}", cc(1, "private, max-age=60")),
        ("pc disk private again", "GET", f"{d}/p{q}", cc(2, "private, max-age=60")),
        ("pc disk max-age 0", "GET", f"{d}/z{q}", cc(1, "max-age=0")),
        ("pc disk max-age 0 again", "GET", f"{d}/z{q}", cc(2, "max-age=0")),
        ("pc disk past expires", "GET", f"{d}/e{q}", v(1, **{"X-Expires": "Thu, 01 Jan 1970 00:00:00 GMT"})),
        ("pc disk past expires again", "GET", f"{d}/e{q}", v(2, **{"X-Expires": "Thu, 01 Jan 1970 00:00:00 GMT"})),
        ("pc disk future expires", "GET", f"{d}/f{q}", v(1, **{"X-Expires": "Thu, 01 Jan 2099 00:00:00 GMT"})),
        ("pc disk future expires hit", "GET", f"{d}/f{q}", v(2)),
        ("pc disk cookie", "GET", f"{d}/c{q}", v(1, **{"X-Cookie": "a=1"})),
        ("pc disk cookie again", "GET", f"{d}/c{q}", v(2, **{"X-Cookie": "a=1"})),
        ("pc disk vary star", "GET", f"{d}/vs{q}", v(1, **{"X-Vary": "*"})),
        ("pc disk vary star again", "GET", f"{d}/vs{q}", v(2, **{"X-Vary": "*"})),
        ("pc disk accel 0", "GET", f"{d}/x0{q}", v(1, **{"X-Accel": "0"})),
        ("pc disk accel 0 again", "GET", f"{d}/x0{q}", v(2, **{"X-Accel": "0"})),
        ("pc disk accel over no-cache", "GET", f"{d}/x9{q}", cc(1, "no-cache", **{"X-Accel": "60"})),
        ("pc disk accel over no-cache hit", "GET", f"{d}/x9{q}", v(2)),
        ("pc disk vary fr", "GET", f"{d}/v{q}", fr(1)),
        ("pc disk vary en", "GET", f"{d}/v{q}", en(2)),
        ("pc disk vary fr hit", "GET", f"{d}/v{q}", fr(3)),
        ("pc disk vary en hit", "GET", f"{d}/v{q}", en(4)),
        # APISIX's open_file_cache keeps serving a purged file to a worker
        # that served it before (up to 60 s): purge one never served
        ("pc disk purge stored", "GET", f"{d}/pg{q}", cc(1, "max-age=60")),
        ("pc disk purge", "PURGE", f"{d}/pg{q}", {}),
        ("pc disk purged", "GET", f"{d}/pg{q}", v(5)),
        ("pc disk purge unknown", "PURGE", f"{d}/none{q}", {}),
        ("pc disk expire miss", "GET", f"{d}/expire{q}", cc(1, "max-age=1")),
        ("pc disk expired", "GET", f"{d}/expire{q}", cc(2, "max-age=1")),
        ("pc disk hide miss", "GET", f"/conf/c5/disk-hide/a{q}", cc(1, "max-age=60", **{"X-Expires": "Thu, 01 Jan 2099 00:00:00 GMT"})),
        ("pc disk hide hit", "GET", f"/conf/c5/disk-hide/a{q}", v(2)),
        ("pc disk bypass", "GET", f"/conf/c5/disk-bypass/a{q}&nocache=1", v(1)),
        ("pc disk after bypass", "GET", f"/conf/c5/disk-bypass/a{q}", v(2)),
        ("pc disk no store", "GET", f"/conf/c5/disk-bypass/b{q}&nostore=1", v(1)),
        ("pc disk no store again", "GET", f"/conf/c5/disk-bypass/b{q}&nostore=1", v(2)),
        ("pc disk post miss", "POST", f"/conf/c5/disk-post/a{q}", v(1), "x"),
        ("pc disk post hit", "POST", f"/conf/c5/disk-post/a{q}", v(2), "y"),
        ("pc disk consumer ann", "GET", f"/conf/c5/disk-auth/a{q}", ann(1)),
        ("pc disk consumer ann hit", "GET", f"/conf/c5/disk-auth/a{q}", ann(2)),
        ("pc disk consumer other", "GET", f"/conf/c5/disk-auth/a{q}", cache(3)),
    ]
    return out + graphql_cache_cases()


def graphql_cache_cases():
    """graphql-proxy-cache on both strategies. The key covers the body, so
    each query names a field after the run to start uncached."""
    field = f"r{RUN}"
    js = lambda n, **h: {"X-V": str(n), "Content-Type": "application/json", **h}
    gq = lambda n, **h: {"X-V": str(n), "Content-Type": "application/graphql", **h}
    v = lambda n, **h: {"X-V": str(n), **h}
    body = lambda query, **kw: json.dumps({"query": query, **kw})
    deep = lambda n: "{" + field + "{a" * (n - 1) + "}" * n
    out = []
    for name, base in [("mem", "/conf/c5/gql-mem/q"), ("disk", "/conf/c5/gql-disk/q")]:
        g = f"gql {name}"
        get = f"{base}?query=%7B%20{field}%20%7D"
        out += [
            (f"{g} get miss", "GET", get, v(1)),
            (f"{g} get hit", "GET", get, v(2)),
            (f"{g} get head", "HEAD", get, v(3)),
            (f"{g} get other args", "GET", get + "&x=1", v(4)),
            (f"{g} json miss", "POST", base, js(1), body(f"{{ {field} }}")),
            (f"{g} json hit", "POST", base, js(2), body(f"{{ {field} }}")),
            (f"{g} json other variables", "POST", base, js(3), body(f"{{ {field} }}", variables={"a": 1})),
            (f"{g} json spacing", "POST", base, js(4), body(f"{{{field}}}")),
            (f"{g} graphql miss", "POST", base, gq(1), f"query Q {{ {field} b }}"),
            (f"{g} graphql hit", "POST", base, gq(2), f"query Q {{ {field} b }}"),
            (f"{g} fragment", "POST", base, gq(1), f"{{ ...F }} fragment F on T {{ {field} }}"),
            (f"{g} mutation", "POST", base, gq(1), f"mutation {{ {field} }}"),
            (f"{g} mutation again", "POST", base, gq(2), f"mutation {{ {field} }}"),
            (f"{g} mutation after query", "POST", base, gq(3), f"{{ {field} }} mutation {{ {field} }}"),
            (f"{g} 500", "POST", base.replace("/q", "/x/boom"), gq(1), f"{{ {field} }}"),
            (f"{g} 500 again", "POST", base.replace("/q", "/x/boom"), gq(2), f"{{ {field} }}"),
            (f"{g} cookie", "POST", base, gq(1, **{"X-Cookie": "a=1"}), f"{{ {field} c }}"),
            (f"{g} cookie again", "POST", base, gq(2, **{"X-Cookie": "a=1"}), f"{{ {field} c }}"),
            (f"{g} private", "POST", base, gq(1, **{"X-CC": "private"}), f"{{ {field} p }}"),
            (f"{g} private again", "POST", base, gq(2, **{"X-CC": "private"}), f"{{ {field} p }}"),
            (f"{g} deepest", "POST", base, gq(1), deep(65)),
            (f"{g} too deep", "POST", base, gq(1), deep(66)),
        ]
    b = "/conf/c5/gql-mem/q"
    out += [
        ("gql put", "PUT", b, gq(1), "{ a }"),
        ("gql get without query", "GET", b, v(1)),
        ("gql get empty query", "GET", b + "?query=", v(1)),
        ("gql get two queries", "GET", b + f"?query=%7Ba%7D&query=%7Bb%7D&run={RUN}", v(1)),
        ("gql get plus", "GET", b + f"?query=%7B+{field}+%7D", v(1)),
        ("gql post empty", "POST", b, gq(1), ""),
        ("gql post text", "POST", b, v(1, **{"Content-Type": "text/plain"}), "{ a }"),
        ("gql post no type", "POST", b, v(1), "{ a }"),
        ("gql json charset", "POST", b, js(1, **{"Content-Type": "application/json; charset=utf-8"}), body(f"{{ {field} cs }}")),
        ("gql json invalid", "POST", b, js(1), "{"),
        ("gql json no query", "POST", b, js(1), "{}"),
        ("gql json null query", "POST", b, js(1), '{"query": null}'),
        ("gql json number query", "POST", b, js(1), '{"query": 5}'),
        ("gql json array", "POST", b, js(1), "[]"),
        ("gql invalid", "POST", b, gq(1), "{ a"),
        ("gql blank", "POST", b, gq(1), "   "),
        ("gql comment only", "POST", b, gq(1), "# nothing"),
        ("gql subscription", "POST", b, gq(1), "subscription { a }"),
        ("gql null value", "POST", b, gq(1), "{ a(x: null) }"),
        ("gql deep objects", "POST", b, gq(1), "{ a(x: " + "{b: " * 65 + "1" + "}" * 65 + ") }"),
        ("gql deep lists", "POST", b, gq(1), "{ " + field + "(x: " + "[" * 96 + "]" * 96 + ") }"),
        ("gql deeper lists", "POST", b, gq(1), "{ a(x: " + "[" * 97 + "]" * 97 + ") }"),
        ("gql list types", "POST", b, gq(1), "query Q($v: " + "[" * 12 + "Int!" + "]!" * 12 + ") { " + field + " }"),
        ("gql purge api unknown", "GET", "/apisix/plugin/graphql-proxy-cache/memory/x/y", {}),
    ]
    return out


GRPC_DIR = __import__("os").path.join(__import__("os").path.dirname(__file__), "grpc")


def transcode_protos(base):
    """grpcbin's proto as source, hello's as a compiled descriptor set, and
    one with maps over field numbers grpcbin echoes. (The Admin API refuses
    a proto that does not compile.)"""
    read = lambda name: open(__import__("os").path.join(GRPC_DIR, name)).read()
    admin(base, "protos/gt-bin", {"content": read("grpcbin.proto")})
    admin(base, "protos/gt-hello", {"content": read("hello.protoset.b64").strip()})
    admin(base, "protos/gt-map", {"content": """syntax = "proto3"; package grpcbin;
message Sub { string f_string = 1; }
message M { map<string, string> m = 2; Sub s = 7; map<string, Sub> ms = 14; }
service GRPCBin { rpc DummyUnary(M) returns (M); }"""})


def transcode_routes():
    """grpc-transcode over grpcbin: JSON, forms and queries become calls."""
    up = {"scheme": "grpc", "type": "roundrobin", "nodes": {"grpc:9000": 1}}
    def r(name, method, proto="gt-bin", service="grpcbin.GRPCBin", **conf):
        return {f"g6t-{name}": {"uri": f"/conf/g6t/{name}", "upstream": up, "plugins": {"grpc-transcode": {
            "proto_id": proto, "service": service, "method": method, **conf}}}}
    routes = {}
    for route in [
        r("dummy", "DummyUnary"),
        r("opts", "DummyUnary", pb_option=["enum_as_value", "int64_as_string", "no_default_values"]),
        r("hex", "DummyUnary", pb_option=["int64_as_hexstring", "use_default_metatable"]),
        r("use", "DummyUnary", pb_option=["use_default_values", "enum_as_value"]),
        r("index", "Index"),
        r("headers", "HeadersUnary", deadline=1500),
        r("err", "SpecificError"),
        r("err-body", "SpecificError", show_status_in_body=True),
        r("err-detail", "SpecificError", show_status_in_body=True, status_detail_type="grpcbin.EmptyMessage"),
        r("nomethod", "Nope"),
        r("hello", "SayHello", proto="gt-hello", service="hello.HelloService"),
        r("map", "DummyUnary", proto="gt-map"),
        r("noproto", "DummyUnary", proto="gt-none"),
    ]:
        routes.update(route)
    return routes


def transcode_cases():
    j = {"Content-Type": "application/json"}
    form = {"Content-Type": "application/x-www-form-urlencoded"}
    d = "/conf/g6t/dummy"
    out = [
        ("g6t query", "GET", d + "?f_string=a&f_int32=5&f_bool=true&f_float=1.5&f_enum=ENUM_1&f_strings=x&f_strings=y", {}),
        ("g6t query bare key", "GET", d + "?f_bool", {}),
        ("g6t query bad", "GET", d + "?f_string", {}),
        ("g6t query int32 text", "GET", d + "?f_int32=abc&f_int64=0x10", {}),
        ("g6t empty", "GET", d, {}),
        ("g6t json", "POST", d, j, '{"f_string":"a","f_int64":"9007199254740993","f_sub":{"f_string":"s"},"f_subs":[{"f_string":"t"},{}]}'),
        ("g6t json put", "PUT", d, j, '{"f_string":"put"}'),
        ("g6t json delete", "DELETE", d + "?f_string=q", j, '{"f_string":"del"}'),
        ("g6t json invalid", "PATCH", d + "?f_string=q", j, "not json"),
        ("g6t json false", "POST", d, j, "false"),
        ("g6t json string", "POST", d, j, '"str"'),
        ("g6t json array", "POST", d, j, "[1]"),
        ("g6t form", "POST", d, form, "f_string=a&f_int32=7&f_strings=x&f_strings=y"),
        ("g6t post any body", "POST", d + "?f_string=q", {"Content-Type": "text/plain"}, "f_string=a"),
        ("g6t escapes", "POST", d, j, '{"f_string":"a\\u0001b\\"/\\u007f\\n"}'),
        ("g6t grpc-web", "POST", d, {**j, "X-Grpc-Web": "1"}, '{"f_string":"w"}'),
        ("g6t opts", "GET", "/conf/g6t/opts?f_int64=4294967296&f_enum=ENUM_2&f_string=s", {}),
        ("g6t opts small", "GET", "/conf/g6t/opts?f_int64=-2147483648&f_int32=0", {}),
        ("g6t hex", "GET", "/conf/g6t/hex?f_int64=-9007199254740993", {}),
        ("g6t use defaults", "GET", "/conf/g6t/use?f_string=a&f_enum=ENUM_1", {}),
        ("g6t index", "GET", "/conf/g6t/index", {}),
        ("g6t headers", "GET", "/conf/g6t/headers", {"User-Agent": "bench"}),
        ("g6t status", "POST", "/conf/g6t/err", j, '{"code":5,"reason":"nope"}'),
        ("g6t status unauth", "GET", "/conf/g6t/err?code=16", {}),
        ("g6t status unknown code", "GET", "/conf/g6t/err?code=42", {}),
        ("g6t status ok", "GET", "/conf/g6t/err?code=0", {}),
        ("g6t status in body", "GET", "/conf/g6t/err-body?code=3&reason=bad", {}),
        ("g6t status detail type", "GET", "/conf/g6t/err-detail?code=3", {}),
        ("g6t no method", "GET", "/conf/g6t/nomethod", {}),
        ("g6t proto2 descriptor set", "POST", "/conf/g6t/hello", j, '{"greeting":"oi"}'),
        ("g6t proto2 required missing", "GET", "/conf/g6t/hello", {}),
        ("g6t no proto", "GET", "/conf/g6t/noproto?f_string=a", {}),
        # (both maps at once: APISIX adds one's entries to the other's, an
        # order-dependent leak fuseone-gw does not reproduce)
        ("g6t map", "POST", "/conf/g6t/map", j, '{"m":{"a":"x","b":"y"},"s":{"f_string":"z"}}'),
        ("g6t map of messages", "POST", "/conf/g6t/map", j, '{"ms":{"k":{"f_string":"v"}},"s":{"f_string":"z"}}'),
        ("g6t map empty", "POST", "/conf/g6t/map", j, '{"m":[],"ms":{}}'),
        ("g6t map bad value", "POST", "/conf/g6t/map", j, '{"m":{"a":5}}'),
        ("g6t map message raw", "POST", "/conf/g6t/map", j, '{"ms":{"a":{"f_string":5}}}'),
    ]
    # the coercions APISIX's Lua makes, field by field
    values = ['5', '5.5', '2147483648', '9007199254740993', '1e20', '"5"', '"0x10"', '" 7"', '"abc"', '""',
              '"ENUM_1"', 'true', 'false', 'null', '[]', '{}', '[1]', '["a"]', '"inf"', '"nan"', '"#5"', '"+-5"',
              '[false]', '[null]']
    fields = ["f_string", "f_int32", "f_int64", "f_bool", "f_float", "f_enum", "f_bytes", "f_strings",
              "f_int32s", "f_int64s", "f_bools", "f_floats", "f_enums", "f_subs", "f_sub"]
    for f in fields:
        for v in values:
            if f in ("f_sub", "f_subs") and not v.startswith(("[", "{")):
                continue
            out.append((f"g6t {f} {v}", "POST", d, j, f'{{"{f}": {v}}}'))
    # Left out: requests APISIX answers 500 (a message field given a number,
    # a string or null; a body of a number or null). Its Lua error leaves the
    # worker on the proto's protobuf state, and opentelemetry's exporter
    # then fails on that worker until APISIX restarts. Unit tests cover them.
    return out


def grpc_routes():
    """gRPC upstreams (bench `grpc`: grpcbin), told apart by authority."""
    up = lambda scheme="grpc", node="grpc:9000", **kw: {"scheme": scheme, "type": "roundrobin", "nodes": {node: 1}, **kw}
    r = lambda name, plugins=None, **upstream: {"uri": "/*", "hosts": [f"{name}.grpc.test"],
                                                "plugins": plugins or {}, "upstream": up(**upstream)}
    return {
        "g6-open": r("open"),
        "g6-auth": r("auth", {"key-auth": {}}),
        "g6-deny": r("deny", {"ip-restriction": {"blacklist": ["0.0.0.0/0"]}}),
        "g6-rewrite": r("rewrite", {"proxy-rewrite": {"headers": {"set": {"x-env": "bench"}, "remove": ["x-drop"]}}}),
        "g6-tls": r("tls", scheme="grpcs", node="grpc:9001", tls={"verify": False}),
        "g6-down": r("down", node="127.0.0.1:1"),
        "g6-retry": {"uri": "/*", "hosts": ["retry.grpc.test"], "upstream": {
            "scheme": "grpc", "type": "roundrobin", "nodes": {"127.0.0.1:1": 1, "grpc:9000": 1}}},
        "g6-node": r("node", pass_host="node"),
        "g6-rewrite-host": r("host", pass_host="rewrite", upstream_host="inner.grpc.test"),
    }


GRPC_CASES = [
    # (name, authority, grpcurl arguments after the address)
    ("list", "open", "list"),
    ("describe", "open", "describe hello.HelloService"),
    ("unary", "open", "-d '{\"greeting\":\"oi\"}' {addr} hello.HelloService/SayHello"),
    ("server stream", "open", "-d '{\"greeting\":\"oi\"}' {addr} hello.HelloService/LotsOfReplies"),
    ("client stream", "open", "-d '{\"greeting\":\"a\"}{\"greeting\":\"b\"}{\"greeting\":\"c\"}' {addr} hello.HelloService/LotsOfGreetings"),
    ("bidi stream", "open", "-d '{\"greeting\":\"a\"}{\"greeting\":\"b\"}' {addr} hello.HelloService/BidiHello"),
    ("status", "open", "-d '{\"code\":5,\"reason\":\"nope\"}' {addr} grpcbin.GRPCBin/SpecificError"),
    ("status unknown", "open", "-d '{\"code\":2,\"reason\":\"x\"}' {addr} grpcbin.GRPCBin/SpecificError"),
    ("metadata", "open", "-H 'x-forwarded-for: 1.2.3.4' -H 'x-custom: a' {addr} grpcbin.GRPCBin/HeadersUnary"),
    ("large message", "open", "-d @ {addr} grpcbin.GRPCBin/DummyUnary < /tmp/large.json | md5sum"),
    ("unknown method", "open", "{addr} hello.HelloService/Nope"),
    ("auth missing", "auth", "-d '{\"greeting\":\"oi\"}' {addr} hello.HelloService/SayHello"),
    ("auth wrong", "auth", "-H 'apikey: nope' -d '{\"greeting\":\"oi\"}' {addr} hello.HelloService/SayHello"),
    ("auth consumer", "auth", "-H 'apikey: conf-ann-key' {addr} grpcbin.GRPCBin/HeadersUnary"),
    ("denied", "deny", "-d '{\"greeting\":\"oi\"}' {addr} hello.HelloService/SayHello"),
    ("rewrite headers", "rewrite", "-H 'x-drop: 1' {addr} grpcbin.GRPCBin/HeadersUnary"),
    ("grpcs upstream", "tls", "-d '{\"greeting\":\"oi\"}' {addr} hello.HelloService/SayHello"),
    ("grpcs stream", "tls", "-d '{\"greeting\":\"oi\"}' {addr} hello.HelloService/LotsOfReplies"),
    ("retry", "retry", "-d '{\"greeting\":\"a\"}' {addr} hello.HelloService/SayHello"),
    ("retry again", "retry", "-d '{\"greeting\":\"b\"}' {addr} hello.HelloService/SayHello"),
    ("upstream down", "down", "-d '{\"greeting\":\"oi\"}' {addr} hello.HelloService/SayHello"),
    ("pass_host node", "node", "{addr} grpcbin.GRPCBin/HeadersUnary"),
    ("pass_host rewrite", "host", "{addr} grpcbin.GRPCBin/HeadersUnary"),
    ("tls listener", "open@tls", "-d '{\"greeting\":\"oi\"}' {addr} hello.HelloService/SayHello"),
    ("tls listener stream", "open@tls", "-d '{\"greeting\":\"a\"}{\"greeting\":\"b\"}' {addr} hello.HelloService/BidiHello"),
]


def grpc_answers(host):
    """Every GRPC_CASES call against one gateway (by its compose name), in
    one grpcurl container: name -> exit status and output."""
    lines = ['printf \'{"f_string": "%s"}\' "$(head -c 300000 /dev/zero | tr "\\0" x)" > /tmp/large.json']
    for name, authority, call in GRPC_CASES:
        target, tls = (f"{host}:9443", "-insecure -servername bench.test") if authority.endswith("@tls") else (f"{host}:9080", "-plaintext")
        authority = authority.split("@")[0] + ".grpc.test"
        call = call if "{addr}" in call else call.replace("list", "{addr} list").replace("describe", "{addr} describe", 1)
        cmd = f"grpcurl {tls} -max-time 10 -authority {authority} " + call.replace("{addr}", target)
        lines.append(f"echo '=== {name}'; {cmd} 2>&1; echo \"exit=$?\"")
    out = subprocess.run(["docker", "run", "--rm", "--network", "fogw-bench_default", "--entrypoint", "sh",
                          "fullstorydev/grpcurl:latest-alpine", "-c", "\n".join(lines)],
                         capture_output=True, text=True, timeout=300).stdout
    answers = {}
    for block in out.split("=== ")[1:]:
        name, _, rest = block.partition("\n")
        # plugin replies: JSON labeled text/plain by APISIX (see comparable)
        answers[name] = GRPC_CT.sub("<content-type>", rest.strip())
    return answers


def grpc_web_routes():
    """grpc-web over grpcbin: the route's wildcard is the gRPC path."""
    up = {"scheme": "grpc", "type": "roundrobin", "nodes": {"grpc:9000": 1}}
    def r(name, uri=None, upstream=up, **plugins):
        return {f"g6w-{name}": {"uri": uri or f"/conf/g6w/{name}/*", "upstream": upstream,
                                "plugins": {"grpc-web": {}, **plugins}}}
    routes = {}
    for route in [
        r("bin"),
        r("exact", uri="/conf/g6w/exact"),
        r("small", **{"grpc-web": {"max_req_body_size": 10, "cors_allow_headers": "a,b"}}),
        r("cors", cors={"allow_origins": "https://app.example", "allow_headers": "x-a"}),
        r("auth", **{"key-auth": {}}),
        r("down", upstream={"scheme": "grpc", "type": "roundrobin", "nodes": {"127.0.0.1:9": 1}}),
    ]:
        routes.update(route)
    return routes


def grpc_mirror_routes():
    """proxy-mirror on gRPC routes: copies go to grpcsink over HTTP/2."""
    up = {"scheme": "grpc", "type": "roundrobin", "nodes": {"grpc:9000": 1}}
    sink = {"proxy-mirror": {"host": "grpc://grpcsink:9500"}}
    return {
        "g6m-web": {"uri": "/conf/g6m/web/*", "upstream": up, "plugins": {"grpc-web": {}, **sink}},
        "g6m-path": {"uri": "/conf/g6m/path/*", "upstream": up,
                     "plugins": {"grpc-web": {}, "proxy-mirror": {"host": "grpc://grpcsink:9500", "path": "/ignored"}}},
        "g6m-transcode": {"uri": "/conf/g6m/transcode", "upstream": up, "plugins": {
            "grpc-transcode": {"proto_id": "gt-hello", "service": "hello.HelloService", "method": "SayHello"}, **sink}},
        "g6m-http-route": {"uri": "/conf/g6m/http", "plugins": sink,
                           "upstream": {"type": "roundrobin", "nodes": {"upstream:80": 1}}},
        "g6m-http-host": {"uri": "/conf/g6m/http-host/*", "upstream": up,
                          "plugins": {"grpc-web": {}, "proxy-mirror": {"host": "http://grpcsink:9501"}}},
    }


GRPC_MIRROR_CASES = [
    ("grpc-web", "POST", "/conf/g6m/web/hello.HelloService/SayHello?x=1",
     {"Content-Type": "application/grpc-web-text", "X-Grpc-Web": "1", "X-Custom": "a"}, None),
    ("path ignored", "POST", "/conf/g6m/path/hello.HelloService/SayHello",
     {"Content-Type": "application/grpc-web"}, None),
    ("transcode", "GET", "/conf/g6m/transcode?greeting=hi", {}, None),
    ("http route", "GET", "/conf/g6m/http", {}, None),
    ("http host", "POST", "/conf/g6m/http-host/hello.HelloService/SayHello",
     {"Content-Type": "application/grpc-web"}, None),
]


def grpc_mirror_copies(base, name, method, path, headers):
    http("DELETE", "http://127.0.0.1:19501/calls")
    body = None
    if method == "POST":
        frame = grpc_web_frame(b"\x0a\x02oi")
        body = base64.b64encode(frame) if "text" in headers.get("Content-Type", "") else frame
    status = grpc_web_answer(base, method, path, headers, body)[0]
    time.sleep(0.5)
    calls = json.loads(http("GET", "http://127.0.0.1:19501/calls")[2])
    # each gateway its own port; fuseone-gw's HTTP client adds Accept: */*
    # to copies without one (a documented difference)
    port = base.rsplit(":", 1)[1]
    return status, [sorted((k, v.replace(port, "PORT")) for k, v in c["headers"] if k not in ("user-agent", "accept"))
                    + [("body", c["body"])] for c in calls]


def grpc_mirror_crosscheck(args):
    """What grpcsink got from each gateway's copies."""
    results = []
    for name, method, path, headers, _ in GRPC_MIRROR_CASES:
        a, g = (grpc_mirror_copies(base, name, method, path, headers) for base in (args.apisix, args.gw))
        results.append((f"grpc mirror {name}", a == g, "" if a == g else f"\n       apisix:     {a}\n       fuseone-gw: {g}"))
    return results


def grpc_web_frame(message):
    return b"\0" + len(message).to_bytes(4, "big") + message


GRPC_WEB_HELLO = grpc_web_frame(b"\x0a\x02oi")
GRPC_WEB_CASES = [
    # name, method, path, headers, body
    ("hello", "POST", "/conf/g6w/bin/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web"}, GRPC_WEB_HELLO),
    ("hello +proto", "POST", "/conf/g6w/bin/hello.HelloService/SayHello?a=1", {"Content-Type": "application/grpc-web+proto"}, GRPC_WEB_HELLO),
    ("hello text", "POST", "/conf/g6w/bin/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web-text"}, base64.b64encode(GRPC_WEB_HELLO)),
    ("hello text+proto", "POST", "/conf/g6w/bin/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web-text+proto"}, base64.b64encode(GRPC_WEB_HELLO)),
    ("text unpadded", "POST", "/conf/g6w/bin/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web-text"}, base64.b64encode(grpc_web_frame(b"\x0a\x01o")).rstrip(b"=")),
    ("text invalid", "POST", "/conf/g6w/bin/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web-text"}, b"%%%%"),
    ("stream", "POST", "/conf/g6w/bin/grpcbin.GRPCBin/DummyServerStream", {"Content-Type": "application/grpc-web"}, grpc_web_frame(b"\x0a\x01x")),
    ("stream text", "POST", "/conf/g6w/bin/grpcbin.GRPCBin/DummyServerStream", {"Content-Type": "application/grpc-web-text"}, base64.b64encode(grpc_web_frame(b"\x0a\x01x"))),
    ("error status", "POST", "/conf/g6w/bin/grpcbin.GRPCBin/SpecificError", {"Content-Type": "application/grpc-web"}, grpc_web_frame(b"\x08\x03\x12\x03bad")),
    ("error text", "POST", "/conf/g6w/bin/grpcbin.GRPCBin/SpecificError", {"Content-Type": "application/grpc-web-text"}, base64.b64encode(grpc_web_frame(b"\x08\x05"))),
    ("unknown method", "POST", "/conf/g6w/bin/grpcbin.GRPCBin/Nope", {"Content-Type": "application/grpc-web"}, GRPC_WEB_HELLO),
    ("empty message", "POST", "/conf/g6w/bin/grpcbin.GRPCBin/Empty", {"Content-Type": "application/grpc-web"}, grpc_web_frame(b"")),
    ("no wildcard", "POST", "/conf/g6w/exact", {"Content-Type": "application/grpc-web"}, GRPC_WEB_HELLO),
    ("preflight", "OPTIONS", "/conf/g6w/bin/hello.HelloService/SayHello", {"Origin": "https://x.example", "Access-Control-Request-Method": "POST"}, None),
    ("preflight custom", "OPTIONS", "/conf/g6w/small/hello.HelloService/SayHello", {}, None),
    ("get", "GET", "/conf/g6w/bin/hello.HelloService/SayHello", {}, None),
    ("grpc content type", "POST", "/conf/g6w/bin/hello.HelloService/SayHello", {"Content-Type": "application/grpc"}, GRPC_WEB_HELLO),
    ("charset", "POST", "/conf/g6w/bin/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web; charset=utf-8"}, GRPC_WEB_HELLO),
    ("no content type", "POST", "/conf/g6w/bin/hello.HelloService/SayHello", {}, GRPC_WEB_HELLO),
    ("empty body", "POST", "/conf/g6w/bin/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web"}, b""),
    ("too large", "POST", "/conf/g6w/small/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web"}, GRPC_WEB_HELLO + b"\0\0"),
    ("fits", "POST", "/conf/g6w/small/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web"}, grpc_web_frame(b"\x0a\x01o")),
    ("cors origin", "POST", "/conf/g6w/cors/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web", "Origin": "https://app.example"}, GRPC_WEB_HELLO),
    ("cors other origin", "POST", "/conf/g6w/cors/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web", "Origin": "https://evil.example"}, GRPC_WEB_HELLO),
    ("cors preflight", "OPTIONS", "/conf/g6w/cors/hello.HelloService/SayHello", {"Origin": "https://app.example", "Access-Control-Request-Method": "POST"}, None),
    ("auth refused", "POST", "/conf/g6w/auth/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web"}, GRPC_WEB_HELLO),
    ("upstream down", "POST", "/conf/g6w/down/hello.HelloService/SayHello", {"Content-Type": "application/grpc-web-text"}, base64.b64encode(GRPC_WEB_HELLO)),
]
GRPC_WEB_HEADERS = ("content-type", "access-control-allow-origin", "access-control-allow-methods",
                    "access-control-allow-headers", "access-control-expose-headers", "access-control-max-age",
                    "grpc-status", "grpc-message")


def grpc_web_text_decoded(body):
    """gRPC-Web text: base64 pieces, each padded on its own (APISIX encodes
    each chunk nginx hands it, which differ from the gateway's)."""
    out = b""
    for piece in re.findall(rb"[A-Za-z0-9+/]*=*", body):
        if piece:
            out += base64.b64decode(piece + b"=" * (-len(piece) % 4))
    return out


def grpc_web_answer(base, method, path, headers, body):
    req = urllib.request.Request(base + path, method=method, headers=headers, data=body)
    try:
        r = OPENER.open(req, timeout=10)
    except urllib.error.HTTPError as e:
        r = e
    with r:
        got = {k.lower(): v for k, v in r.headers.items()}
        data = r.read()
    status = r.status if hasattr(r, "status") else r.code
    if got.get("content-type", "").startswith("application/grpc-web-text") and status == 200 or "down" in path:
        data = grpc_web_text_decoded(data)
    text = SIGNATURE.sub("<hr>SIGNATURE</body>", data.decode("latin-1"))
    return status, {h: got.get(h) for h in GRPC_WEB_HEADERS}, text


def grpc_web_crosscheck(args):
    """grpc-web through both gateways: unary calls and server streams, binary
    and text, statuses in trailers and in headers, CORS, refusals."""
    results = []
    for name, method, path, headers, body in GRPC_WEB_CASES:
        a, g = (grpc_web_answer(base, method, path, headers, body) for base in (args.apisix, args.gw))
        results.append((f"grpc-web {name}", a == g, "" if a == g else f"\n       apisix:     {a}\n       fuseone-gw: {g}"))
    return results


def container_ip(service):
    """The bench network address of a compose service: chash upstreams name
    nodes by address, as APISIX hashes the resolved one."""
    return subprocess.run(
        ["docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
         f"fogw-bench-{service}-1"], check=True, capture_output=True, text=True).stdout.strip()


STREAM_SYSLOG_FORMAT = {
    "status": "$status", "bytes_sent": "$bytes_sent", "bytes_received": "$bytes_received",
    "protocol": "$protocol", "upstream_addr": "$upstream_addr",
    "upstream_bytes_sent": "$upstream_bytes_sent",
    "upstream_bytes_received": "$upstream_bytes_received",
    "upstream_connect_time": "$upstream_connect_time", "session_time": "$session_time",
    "remote_addr": "$remote_addr", "remote_port": "$remote_port", "server_port": "$server_port",
    "host": "$host", "uri": "$uri", "msec": "$msec", "rid": "$route_id", "lit": "x",
    "nested": {"s": "$status"}}


def stream_syslog(fmt=STREAM_SYSLOG_FORMAT):
    """The syslog plugin of the stream routes: a datagram per connection."""
    return {"host": container_ip("logsink"), "port": 5514, "sock_type": "udp",
            "flush_limit": 1, "batch_max_size": 1, "log_format": fmt}


def stream_setup(base):
    """Stream routes on 9100-9117 (published as 191xx by APISIX, 291xx by
    fuseone-gw) over tcpecho; 9111-9113 are UDP."""
    def up(*nodes):
        return {"type": "roundrobin", "nodes": [
            {"host": h, "port": p, "weight": 1} for h, p in nodes]}
    echo = up(("tcpecho", 9000))
    # by reference: APISIX's stream proxy does not resolve the host names of
    # a service's inline upstream ("no host allowed"); fuseone-gw does
    admin(base, "upstreams/st-up", up(("tcpecho", 9001)))
    ip = container_ip("tcpecho")
    brokers = {"type": "chash", "hash_on": "vars", "key": "mqtt_client_id",
               "nodes": {f"{ip}:9000": 1, f"{ip}:9001": 1}}
    admin(base, "services/st-svc", {"upstream_id": "st-up",
                                    "plugins": {"ip-restriction": {"whitelist": ["0.0.0.0/0"]}}})
    for rid, route in {
        "st-basic": {"server_port": 9100, "upstream": echo},
        "st-banner": {"server_port": 9101, "upstream": up(("tcpecho", 9002))},
        "st-deny": {"server_port": 9102, "upstream": echo,
                    "plugins": {"ip-restriction": {"blacklist": ["0.0.0.0/0"]},
                                "syslog": stream_syslog()}},
        "st-allow": {"server_port": 9103, "upstream": echo,
                     "plugins": {"ip-restriction": {"whitelist": ["0.0.0.0/0"]}}},
        "st-limit": {"server_port": 9104, "upstream": echo,
                     "plugins": {"limit-conn": {"conn": 1, "burst": 0, "default_conn_delay": 0.1,
                                                "key": "remote_addr"}}},
        # a dead node first or second: connections still reach the live one
        "st-retry": {"server_port": 9105, "upstream": up(("127.0.0.1", 9), ("tcpecho", 9000))},
        "st-service": {"server_port": 9106, "service_id": "st-svc"},
        # nobody connects from there: no route takes the port's connections
        "st-remote": {"server_port": 9107, "remote_addr": "203.0.113.7", "upstream": echo},
        # TLS: terminated on 9108 (bench.test's certificate), passed through
        # to grpcbin's TLS port on 9109, both on 9110 as the route says
        "st-tls-sni": {"server_port": 9108, "sni": "bench.test", "upstream": echo},
        "st-tls-other": {"server_port": 9108, "upstream": up(("tcpecho", 9001))},
        "st-pass": {"server_port": 9109, "sni": "pass.test", "upstream": up(("grpc", 9001))},
        "st-pass-other": {"server_port": 9109, "upstream": echo},
        "st-mixed-pass": {"server_port": 9110, "snis": ["pass.test"], "tls_passthrough": True,
                          "upstream": up(("grpc", 9001))},
        "st-mixed-term": {"server_port": 9110, "sni": "*.test", "upstream": up(("tcpecho", 9001))},
        # UDP: datagrams to tcpecho's 9000/udp
        "st-udp": {"server_port": 9111, "upstream": {**echo, "scheme": "udp"}},
        "st-udp-deny": {"server_port": 9112, "upstream": {**echo, "scheme": "udp"},
                        "plugins": {"ip-restriction": {"blacklist": ["0.0.0.0/0"]}}},
        # no scheme: the listener's protocol
        "st-udp-plain": {"server_port": 9113, "upstream": echo},
        # mqtt-proxy: each client id to its echo port by consistent hashing
        "st-mqtt": {"server_port": 9114, "upstream": brokers,
                    "plugins": {"mqtt-proxy": {"protocol_level": 4}}},
        "st-mqtt5": {"server_port": 9115, "upstream": brokers,
                     "plugins": {"mqtt-proxy": {"protocol_level": 5}}},
        # traffic-split: a rule nobody matches, then half the connections
        # to st-up; each connection logged to syslog
        "st-split": {"server_port": 9116, "upstream": echo, "plugins": {
            "traffic-split": {"rules": [
                {"match": [{"vars": [["remote_addr", "==", "203.0.113.1"]]}],
                 "weighted_upstreams": [{"upstream": {"nodes": {f"{ip}:9002": 1}}}]},
                {"weighted_upstreams": [{"upstream_id": "st-up", "weight": 1}, {"weight": 1}]}]},
            "syslog": stream_syslog()}},
        "st-split-match": {"server_port": 9117, "upstream": echo, "plugins": {
            "traffic-split": {"rules": [
                {"match": [{"vars": [["server_port", "==", "9117"]]}],
                 "weighted_upstreams": [{"upstream": {"nodes": {f"{ip}:9001": 1}}}]}]}}},
    }.items():
        admin(base, f"stream_routes/{rid}", route)


class StreamConn:
    def __init__(self, port):
        import socket
        self.s = socket.create_connection(("127.0.0.1", port), timeout=3)
        self.f = self.s.makefile("rb")

    def line(self):
        try:
            got = self.f.readline()
        except (ConnectionError, TimeoutError, OSError) as e:
            return f"error {type(e).__name__}"
        return got.decode().rstrip("\n") if got else "closed"

    def call(self, msg):
        try:
            self.s.sendall(msg.encode() + b"\n")
        except (ConnectionError, OSError):
            return "closed"
        return self.line()

    def close(self):
        self.s.close()


def stream_case(port, name):
    """What a client sees of stream case `name` on `port` (9100 + n, as
    published)."""
    def call(msg):
        try:
            c = StreamConn(port)
        except OSError as e:
            return f"refused {type(e).__name__}"
        try:
            return c.call(msg)
        finally:
            c.close()
    if name == "banner":
        c = StreamConn(port)
        out = [c.line(), c.call("x"), c.call("y")]
        c.close()
        return out
    if name == "limit":
        first = StreamConn(port)
        out = [first.call("1"), call("2")]
        first.close()
        time.sleep(0.3)
        return out + [call("3")]
    if name.startswith("tls "):
        # "tls <sni> [line]": the certificate got, and the echo of the line
        import hashlib as h, socket, ssl
        _, sni, *line = name.split(" ")
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        ctx.check_hostname, ctx.verify_mode = False, ssl.CERT_NONE
        try:
            raw = socket.create_connection(("127.0.0.1", port), timeout=3)
            s = ctx.wrap_socket(raw, server_hostname=None if sni == "-" else sni)
        except (OSError, ssl.SSLError) as e:
            return f"handshake failed {type(e).__name__}"
        out = [h.sha256(s.getpeercert(binary_form=True)).hexdigest()[:12]]
        if line:
            s.sendall(line[0].encode() + b"\n")
            out.append(s.makefile("rb").readline().decode().rstrip("\n"))
        s.close()
        return out
    if name.startswith("udp"):
        return udp_case(port, name)
    if name.startswith("mqtt"):
        return mqtt_case(port, name)
    if name == "retry":
        return [call(str(i)) for i in range(4)]
    if name == "split":
        # the upstreams reached (APISIX's workers each keep their turn)
        return sorted({call("s").split(":")[0] for _ in range(12)})
    if name == "keepalive":
        c = StreamConn(port)
        out = [c.call(str(i)) for i in range(3)]
        c.close()
        return out
    return call(name)


def mqtt_connect(level, client_id, name="MQTT"):
    """A CONNECT packet; client ids short enough that no byte is a newline."""
    body = len(name).to_bytes(2, "big") + name.encode() + bytes([level, 2, 0, 60])
    if level == 5:
        body += b"\x00"
    body += len(client_id).to_bytes(2, "big") + client_id.encode()
    return bytes([0x10, len(body)]) + body


def mqtt_case(port, name):
    """The echo port each CONNECT reached ("closed" when refused)."""
    import socket

    def call(packet):
        try:
            s = socket.create_connection(("127.0.0.1", port), timeout=3)
            s.sendall(packet + b"\n")
            got = s.makefile("rb").readline()
            s.close()
        except OSError:
            return "closed"
        return got.split(b":", 1)[0].decode() if got else "closed"

    _, what, *rest = name.split(" ")
    level = int(rest[0]) if rest else 4
    if what == "spread":
        return [call(mqtt_connect(level, f"c{i}")) for i in range(16)]
    if what == "same":
        return [call(mqtt_connect(level, "dev-7")) for _ in range(4)]
    if what == "anonymous":
        return [call(mqtt_connect(level, "")) for _ in range(3)]
    if what == "name":
        return call(mqtt_connect(level, "c1", "MQIsdp"))
    if what == "http":
        return call(b"GET / HTTP/1.1\r\nHost: x\r\n\r\n")
    return call(mqtt_connect(level, what))


def udp_case(port, name):
    """What a client sees of UDP case `name`: the answers, the ports the
    upstream saw reduced to whether they are the same."""
    import socket

    def client():
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.connect(("127.0.0.1", port))
        s.settimeout(1)
        return s

    def recv(s):
        try:
            return s.recv(65536).decode()
        except TimeoutError:
            return "silent"
        except ConnectionRefusedError:
            return "refused"

    def call(s, msg):
        s.send(msg.encode())
        return recv(s)

    def body(a):
        tag, _, rest = a.partition(":")
        return f"{tag}:{rest.partition(':')[2]}" if rest else a

    def source(a):
        return a.split(":")[1] if a.count(":") >= 2 else None

    _, *msg = name.split(" ", 1)
    msg = msg[0] if msg else ""
    if msg == "session":
        a, b = client(), client()
        one, two, other = call(a, "1"), call(a, "2"), call(b, "3")
        return [body(one), body(two), body(other),
                source(one) == source(two), source(one) != source(other)]
    if msg == "twice":
        s = client()
        return [body(call(s, "2x")), body(recv(s))]
    return body(call(client(), msg))


STREAM_CASES = [
    ("basic", 0, "hello"),
    ("keepalive", 0, "keepalive"),
    ("server speaks first", 1, "banner"),
    ("ip-restriction blacklist", 2, "denied"),
    ("ip-restriction whitelist", 3, "allowed"),
    ("limit-conn", 4, "limit"),
    ("retry past a dead node", 5, "retry"),
    ("service upstream and plugins", 6, "svc"),
    ("no route for the client", 7, "nobody"),
    ("tls terminated by sni", 8, "tls bench.test hi"),
    ("tls unknown sni", 8, "tls nobody.test hi"),
    ("tls without sni", 8, "tls - hi"),
    ("tls port, plain client", 8, "plain"),
    ("tls passthrough", 9, "tls pass.test"),
    ("passthrough port, plain client", 9, "plain"),
    ("mixed port, passthrough route", 10, "tls pass.test"),
    ("mixed port, terminating route", 10, "tls bench.test hi"),
    ("mixed port, no route", 10, "tls zzz.example hi"),
    ("udp datagram", 11, "udp hello"),
    ("udp session per client", 11, "udp session"),
    ("udp many answers", 11, "udp twice"),
    ("udp ip-restriction", 12, "udp denied"),
    ("udp upstream without scheme", 13, "udp plain"),
    ("mqtt clients spread by id", 14, "mqtt spread"),
    ("mqtt a client keeps its broker", 14, "mqtt same"),
    ("mqtt empty client id", 14, "mqtt anonymous"),
    ("mqtt other level", 14, "mqtt spread 5"),
    ("mqtt other protocol name", 14, "mqtt name"),
    ("mqtt not mqtt", 14, "mqtt http"),
    ("mqtt 5 clients by id", 15, "mqtt spread 5"),
    ("traffic-split by weight", 16, "split"),
    ("traffic-split rule by vars", 17, "matched"),
]


def stream_crosscheck(args):
    """TCP connections and UDP datagrams through both gateways' stream
    proxies."""
    results = []
    for name, n, case in STREAM_CASES:
        a, g = stream_case(19100 + n, case), stream_case(29100 + n, case)
        results.append((f"stream {name}", a == g, "" if a == g else f"\n       apisix:     {a}\n       fuseone-gw: {g}"))
    return results


def syslog_records(offset, path):
    """(sender address, connection, text) of the syslog records past
    `offset`."""
    out = []
    with open(LOG_FILE) as f:
        f.seek(offset)
        for raw in f:
            rec = json.loads(raw)
            if rec["path"] == path:
                out.append((rec["headers"]["from"], rec["headers"].get("conn"), rec["body"]))
    return out


SYSLOG_LINE = re.compile(r"<(\d+)>1 (\S+) (\S+) (\S+) (\d+) (\S+) (\S+) (.*)$", re.S)
SYSLOG_TIME = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z")


def syslog_line(text):
    """An RFC 5424 line: its header (time checked, pid dropped) and entry."""
    m = SYSLOG_LINE.match(text.rstrip("\n"))
    if not m:
        return {"unparsed": text}, None
    pri, ts, host, app, _pid, msgid, sd, msg = m.groups()
    return ({"pri": pri, "time": bool(SYSLOG_TIME.fullmatch(ts)), "host": host, "app": app,
             "msgid": msgid, "sd": sd}, json.loads(msg))


def syslog_crosscheck(args):
    """syslog on HTTP routes (UDP and TCP, a custom format and the full
    entry, the buffer that waits for flush_limit) and on stream routes."""
    import os
    admin_url = getattr(args, "admin", "http://127.0.0.1:19180")
    up = {"nodes": {f"{container_ip('upstream')}:8081": 1}}
    sink = container_ip("logsink")
    senders = {container_ip("apisix"): "apisix", container_ip("fuseone-gw"): "gw"}
    conf = {"host": sink, "port": 5514, "flush_limit": 1, "batch_max_size": 1}
    for rid, plugin in {
        "sy-udp": {**conf, "sock_type": "udp", "log_format": {
            "probe": "$http_x_probe", "status": "$status", "uri": "$uri", "host": "$host",
            "rid": "$route_id", "missing": "$http_x_none", "lit": 1, "nested": {"m": "$request_method"}}},
        "sy-tcp": {**conf, "sock_type": "tcp"},
        # a new configuration each run: a new buffer (APISIX keeps one per
        # worker and configuration version)
        "sy-buf": {**conf, "flush_limit": 300, "log_format": {"p": "$http_x_probe", "run": RUN}},
    }.items():
        admin(admin_url, f"routes/{rid}", {"uri": f"/conf/sy/{rid}", "upstream": up,
                                           "plugins": {"syslog": plugin}})
    time.sleep(1.5)
    results = []

    def compare(name, a, g):
        results.append((name, a == g, "" if a == g else f"\n       apisix:     {a}\n       fuseone-gw: {g}"))

    def by_sender(records):
        out = {"apisix": [], "gw": []}
        for sender, conn, text in records:
            if sender in senders:
                # a datagram holds the lines buffered together
                for line in text.splitlines():
                    out[senders[sender]].append((conn, line))
        return out

    def probe_free(entry, gw):
        if isinstance(entry, dict):
            entry = {k: v for k, v in entry.items() if k not in ("probe", "p")}
            if isinstance(entry.get("request"), dict):
                entry["request"]["headers"].pop("x-probe", None)
        return entry

    # UDP, a custom format: a datagram per request
    offset = os.path.getsize(LOG_FILE)
    for gw, base in (("apisix", args.apisix), ("gw", args.gw)):
        for i in range(2):
            http("GET", base + "/conf/sy/sy-udp?a=1", {"Host": "Sy.Bench.Test:8080", "X-Probe": f"{gw} {i}"})
    time.sleep(2)
    got = by_sender(syslog_records(offset, "syslog-udp"))
    seen = {gw: [syslog_line(t) for _, t in lines] for gw, lines in got.items()}
    compare("syslog udp custom format", [(h, probe_free(e, "apisix")) for h, e in seen["apisix"]],
            [(h, probe_free(e, "gw")) for h, e in seen["gw"]])

    # TCP, the full entry, one connection kept for all
    offset = os.path.getsize(LOG_FILE)
    for gw, base in (("apisix", args.apisix), ("gw", args.gw)):
        for i in range(3):
            http("POST", base + f"/conf/sy/sy-tcp?n={i}", {"X-Probe": f"{gw} {i}"}, "body")
    time.sleep(2)
    got = by_sender(syslog_records(offset, "syslog-tcp"))
    summary = {}
    for gw, lines in got.items():
        parsed = [syslog_line(t) for _, t in lines]
        # APISIX's workers each keep a connection, and their lines interleave
        entries = [normalize_log(probe_free(e, gw)) for _, e in parsed]
        summary[gw] = {"lines": len(lines), "connections": min(len({c for c, _ in lines}), 1),
                       "headers": [h for h, _ in parsed],
                       "entries": sorted(entries, key=lambda e: json.dumps(e, sort_keys=True))}
    compare("syslog tcp full entries", summary["apisix"], summary["gw"])

    # the socket logger's buffer: two short lines wait (APISIX keeps a
    # buffer per worker, so when the third flushes is its worker's call)
    offset = os.path.getsize(LOG_FILE)
    counts = {"apisix": [], "gw": []}
    for step in range(2):
        for gw, base in (("apisix", args.apisix), ("gw", args.gw)):
            http("GET", base + "/conf/sy/sy-buf", {"X-Probe": f"{gw} {step}"})
        time.sleep(1.5)
        got = by_sender(syslog_records(offset, "syslog-tcp"))
        for gw in counts:
            counts[gw].append(len(got[gw]))
    compare("syslog buffered until flush_limit", counts["apisix"], counts["gw"])

    # stream routes: a connection proxied, one refused
    dynamic = {"session_time", "msec", "remote_port", "upstream_connect_time"}
    echo_ip = container_ip("tcpecho")

    def stream_entries(records):
        out = []
        for _, text in records:
            header, entry = syslog_line(text)
            if isinstance(entry, dict):
                entry = {k: ("dynamic" if k in dynamic else v) for k, v in entry.items()}
                if entry.get("upstream_addr") in (f"{echo_ip}:9000", f"{echo_ip}:9001"):
                    entry["upstream_addr"] = "echo"
            out.append((header, entry))
        return out

    for name, port in (("proxied", 16), ("refused", 2)):
        offset = os.path.getsize(LOG_FILE)
        for base in (19100, 29100):
            stream_case(base + port, "hello")
        time.sleep(1.5)
        got = by_sender(syslog_records(offset, "syslog-udp"))
        compare(f"syslog stream {name}", stream_entries(got["apisix"]), stream_entries(got["gw"]))
    return results


def chash_crosscheck(args):
    """Consistent hashing over the upstream's a, b and d nodes, by address:
    which node each key reaches through each gateway."""
    ip = container_ip("upstream")
    nodes = {f"{ip}:8081": 1, f"{ip}:8082": 1, f"{ip}:8084": 2}
    for rid, (hash_on, key) in {
        "ch-header": ("header", "x-user"),
        "ch-cookie": ("cookie", "sid"),
        "ch-arg": ("vars", "arg_u"),
        "ch-combo": ("vars_combinations", "$http_x_user-$arg_u"),
        "ch-uri": ("vars", "uri"),
    }.items():
        admin(getattr(args, "admin", "http://127.0.0.1:19180"), f"routes/{rid}", {"uri": f"/conf/ch/{rid}/*", "upstream": {
            "type": "chash", "hash_on": hash_on, "key": key, "nodes": nodes}})
    time.sleep(1.5)

    def node(base, path, headers=None):
        status, _, body = http("GET", base + path, headers or {})
        return body.strip() if status == 200 else status

    cases = {
        "chash header": lambda b: [node(b, "/conf/ch/ch-header/x", {"X-User": f"user-{i}"}) for i in range(24)],
        "chash cookie": lambda b: [node(b, "/conf/ch/ch-cookie/x", {"Cookie": f"a=1; sid=s{i}"}) for i in range(24)],
        "chash argument": lambda b: [node(b, f"/conf/ch/ch-arg/x?u={i}") for i in range(24)],
        "chash vars_combinations": lambda b: [node(b, f"/conf/ch/ch-combo/x?u={i}", {"X-User": "k"}) for i in range(24)],
        "chash uri": lambda b: [node(b, f"/conf/ch/ch-uri/p{i}") for i in range(24)],
        "chash no key: client address": lambda b: [node(b, "/conf/ch/ch-header/x") for _ in range(4)],
    }
    results = []
    for name, run in cases.items():
        a, g = run(args.apisix), run(args.gw)
        results.append((name, a == g, "" if a == g else f"\n       apisix:     {a}\n       fuseone-gw: {g}"))
    return results


def grpc_crosscheck(args):
    """gRPC through both gateways with grpcurl: reflection, every streaming
    kind, statuses, metadata, plugins, grpcs upstreams, the TLS listener;
    and a gRPC route called over HTTP/1.1."""
    a, g = grpc_answers("apisix"), grpc_answers("fuseone-gw")
    results = []
    for name, _, _ in GRPC_CASES:
        same = a.get(name) == g.get(name)
        results.append((f"grpc {name}", same and name in a,
                        "" if same else f"\n       apisix:     {a.get(name)!r}\n       fuseone-gw: {g.get(name)!r}"))
    frame = "\0\0\0\0\x04\n\x02oi"
    h1 = [comparable(http("POST", base + "/hello.HelloService/SayHello",
                          {"Host": "open.grpc.test", "Content-Type": "application/grpc"}, frame), True)
          for base in (args.apisix, args.gw)]
    results.append(("grpc over http/1.1", h1[0] == h1[1], "" if h1[0] == h1[1] else f"\n       apisix:     {h1[0]}\n       fuseone-gw: {h1[1]}"))
    return results


def graphql_cache_crosscheck(args):
    """The purge API, with each gateway's own key (it covers the
    configuration's version, so differs between them)."""
    field = f"p{RUN}"
    results = []
    for strategy, route in [("memory", "c5-gql-mem"), ("disk", "c5-gql-disk")]:
        path = "/conf/c5/" + ("gql-mem" if strategy == "memory" else "gql-disk") + "/q"
        seen = []
        for base in (args.apisix, args.gw):
            hdr = {"Content-Type": "application/graphql"}
            query = f"{{ {field} }}"
            _, headers, _ = http("POST", base + path, hdr, query)
            key = headers.get("apisix-cache-key", "")
            api = f"{base}/apisix/plugin/graphql-proxy-cache"
            trail = [headers.get("apisix-cache-status")]
            # APISIX's open_file_cache keeps serving a purged file to a
            # worker that served it before: on disk, purge one never served
            if strategy == "memory":
                trail.append(http("POST", base + path, hdr, query)[1].get("apisix-cache-status"))
            for url in [f"{api}/{strategy}/{route}/{key}", f"{api}/{strategy}/{route}/{key}",
                        f"{api}/other/{route}/{key}", f"{api}/{strategy}/nope/{key}",
                        f"{api}/{strategy}/{route}", f"{api}/{'disk' if strategy == 'memory' else 'memory'}/{route}/{key}"]:
                status, _, text = http("PURGE", url)
                trail.append((status, SIGNATURE.sub("<hr>SIGNATURE</body>", text)))
            trail.append(http("POST", base + path, hdr, query)[1].get("apisix-cache-status"))
            seen.append(trail)
        a, g = seen
        results.append((f"graphql purge {strategy}", a == g, "" if a == g else f"\n       apisix {a}\n       fuseone-gw {g}"))
    return results


def ai_normalized(resp):
    """JSON (and each SSE data line) with sorted keys: APISIX's cjson writes
    keys in hash order. cjson's parse errors are worded its own way."""
    status, headers, body = resp
    def norm(text):
        try:
            return json.dumps(json.loads(text), sort_keys=True)
        except ValueError:
            return text
    if body.startswith(("{", "[")):
        out = norm(body) + "\n" * body.endswith("\n")
    else:
        out = "\n".join("data: " + norm(l[6:]) if l.startswith("data: ") else l for l in body.split("\n"))
    # Lua lists a provider's protocols in its table's hash order
    out = SUPPORTED.sub(lambda m: "(supported: " + ", ".join(sorted(m.group(1).split(", "))) + ")", out)
    return status, headers, JSON_PARSE.sub("could not parse JSON request body: <error>", out)


# Default error pages end with the server's signature ("openresty" and
# "Powered by APISIX" vs "fuseone-gw"); everything before it must match.
JSON_ERROR = re.compile(r'^\{"(message|error_msg)":')
SIGNATURE = re.compile(r"<hr><center>.*?</center>.*?</body>", re.S)


LOG_FILE = __import__("os").path.join(__import__("os").path.dirname(__file__), ".logs", "sink.jsonl")
TOKEN = re.compile(r"=[A-Za-z0-9+/]+=*;")


def json_normalized(resp):
    """data-masking re-encodes JSON: key order is random on APISIX, and its
    cjson keeps 14 significant digits (fuseone-gw keeps numbers exact)."""
    status, headers, body = resp
    def norm(v):
        if isinstance(v, float) or (isinstance(v, int) and not isinstance(v, bool)):
            return float("%.14g" % v)
        if isinstance(v, list):
            return [norm(x) for x in v]
        if isinstance(v, dict):
            return {k: norm(x) for k, x in v.items()}
        return v
    try:
        return status, headers, json.dumps(norm(json.loads(body)), sort_keys=True)
    except ValueError:
        return resp


def tokens_masked(resp):
    """Keycloak's token answers: each token is new, compare the fields."""
    status, headers, body = resp
    try:
        answer = json.loads(body)
    except ValueError:
        return resp
    if isinstance(answer, dict):
        for k in ("access_token", "refresh_token", "id_token", "session_state"):
            if k in answer:
                answer[k] = "<token>"
    return status, headers, json.dumps(answer, sort_keys=True)


def userinfo_decoded(resp):
    """X-Userinfo is base64 JSON whose key order APISIX's Lua tables pick at
    random: compare it decoded."""
    status, headers, body = resp
    try:
        echoed = json.loads(body)
        if echoed.get("userinfo"):
            echoed["userinfo"] = json.loads(base64.b64decode(echoed["userinfo"]))
        return status, headers, json.dumps(echoed, sort_keys=True)
    except (ValueError, AttributeError):
        return resp


def comparable(resp, full=False):
    """`full` compares proxied 200 bodies too (for plugins that rewrite them)."""
    status, headers, body = resp
    if body.startswith("{") and status != 200:
        try:
            # Lua tables encode their keys in random order
            body = json.dumps(json.loads(body), sort_keys=True) + "\n" * body.endswith("\n")
        except ValueError:
            pass
    body = SIGNATURE.sub("<hr>SIGNATURE</body>", body) if status != 200 or full else ""
    compared = {h: headers.get(h) for h in COMPARED_HEADERS if headers.get(h) is not None}
    # Deliberate differences: APISIX's nginx appends "; charset=utf-8" to text
    # types (even the upstream's), and labels its JSON error bodies text/plain
    # where fuseone-gw says application/json. Compare the media type of
    # everything else.
    if "content-type" in compared:
        media = compared["content-type"].split(";")[0].strip()
        if JSON_ERROR.match(body) or (media in ("text/plain", "application/json")
                                      and body.startswith("{")):
            # plugin replies, rewritten or not: JSON labeled text/plain by APISIX
            del compared["content-type"]
        else:
            compared["content-type"] = compared["content-type"].split(";")[0].strip()
    if "set-cookie" in compared:
        # csrf: a random token and an expiry a second apart compare by shape
        compared["set-cookie"] = re.sub(r"\d", "9", TOKEN.sub("=TOKEN;", compared["set-cookie"]))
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
    for name, method, path, headers, *body in cases():
        body = body[0] if body else None
        if path.startswith("/conf/c5/") and "/expire" in path and " expired" in name:
            time.sleep(2.1)  # past max-age=1 (nginx counts whole seconds)
        if path.startswith("/conf/b9d/"):
            # each gateway its own cache keys; time for the last write
            time.sleep(0.3)
            a = http(method, args.apisix + path, {**headers, "X-Bench-Gw": "apisix"}, body)
            g = http(method, args.gw + path, {**headers, "X-Bench-Gw": "gw"}, body)
        else:
            a = http(method, args.apisix + path, headers, body)
            g = http(method, args.gw + path, headers, body)
        # bodies of proxied 200s come from the same upstream; compare errors
        full = path.startswith(("/conf/b3/", "/conf/b4/", "/conf/b5/", "/conf/b6/", "/conf/b7/", "/conf/b8/",
                                "/conf/w2/", "/conf/c5/"))
        if path.startswith("/conf/b6/kc-login"):
            a, g = tokens_masked(a), tokens_masked(g)
        if path.startswith(("/conf/w2/dm", "/conf/w2/ac")) and a[0] in (200, 201):
            a, g = json_normalized(a), json_normalized(g)
        if path.startswith("/conf/b9c/"):
            a, g = guard_normalized(a), guard_normalized(g)
        if path.startswith(("/conf/b9/", "/conf/b9c/", "/conf/b9d/")):
            full = True
            a, g = ai_normalized(a), ai_normalized(g)
        if path.startswith("/conf/g6t/"):
            # the transcoded answer is cjson's: keys in random order; grpcbin
            # echoes the listener's port
            full = True
            a, g = ((r[0], r[1], r[2].replace(port, "PORT")) for r, port in ((a, "19080"), (g, "29080")))
            a, g = json_normalized(a), json_normalized(g)
        if path.startswith("/conf/b5/") and a[0] == 200:
            a, g = userinfo_decoded(a), userinfo_decoded(g)
        if name.startswith("gql json invalid"):
            # cjson's parse errors are worded its own way
            a, g = ((r[0], r[1], GQL_JSON.sub("<error>", r[2])) for r in (a, g))
        fields_a, fields_g = comparable(a, full), comparable(g, full)
        if path == "/conf/w1/cors-regex":
            # Deliberate difference: with origins by regex APISIX sends no
            # Vary (it looks at allow_origins, "*" by default), though the
            # answer depends on the origin. fuseone-gw sends Vary: Origin.
            fields_a[2].pop("vary", None)
            if fields_g[2].pop("vary", None) != "Origin":
                fields_g[2]["vary"] = "<not Origin>"
        if fields_a == fields_g:
            print(f"  ok   {name:<28} {a[0]}")
        else:
            failures += 1
            print(f"  DIFF {name:<28}\n       apisix:     {fields_a}\n       fuseone-gw: {fields_g}")
    for issuer, checker, status, body in csrf_crosscheck(args):
        ok = status == 200
        failures += not ok
        print(f"  {'ok  ' if ok else 'DIFF'} csrf token {issuer} -> {checker}: {status} {body[:60]}")
    logs = log_crosscheck(args)
    for name, ok, detail in logs:
        failures += not ok
        print(f"  {'ok  ' if ok else 'DIFF'} log {name}{detail}")
    intro = normalization_crosscheck(args) + secrets_crosscheck(args) + kafka_crosscheck(args) + rocketmq_crosscheck(args) + introspection_crosscheck(args) + graphql_fuzz(args) + graphql_cache_crosscheck(args) + grpc_crosscheck(args) + grpc_web_crosscheck(args) + stream_crosscheck(args) + syslog_crosscheck(args) + chash_crosscheck(args) + grpc_mirror_crosscheck(args) + callout_crosscheck(args) + composition_crosscheck(args) + otel_crosscheck(args) + oidc_jwt_check(args) + health_crosscheck(args)
    for name, ok, detail in intro:
        failures += not ok
        print(f"  {'ok  ' if ok else 'DIFF'} {name}{detail}")
    total = len(cases()) + 2 + len(logs) + len(intro)
    print(f"\n{total - failures}/{total} identical")
    sys.exit(1 if failures else 0)


if __name__ == "__main__":
    main()
