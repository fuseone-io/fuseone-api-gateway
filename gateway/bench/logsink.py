# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""Log sink for conformance.py. Appends what the loggers send to a JSON-lines
file as {"path", "headers", "body"}:
- HTTP POSTs on port 80 (path is the request path; ?status= picks the answer;
  a GET answers as Elasticsearch 8 does to its version probe),
- TCP connections on 5140 (path "tcp"; body is what the connection sent),
- UDP datagrams on 5140 (path "udp"),
- syslog lines over TLS on 5141 (path "sls"; one record per line),
- syslog over TCP on 5514 (path "syslog-tcp"; one record per line as it
  arrives, headers "from" and "conn", the connection's number) and UDP on
  5514 (path "syslog-udp"; one record per datagram, header "from").

It is also the OpenID Connect provider of the openid-connect cases, under
/idp/: discovery, JWKS (kid k1 is tests/fixtures/jwt-rs256-test.pub) and a
token introspection endpoint whose answer depends on the token (see INTROSPECT);
introspection requests are recorded too."""
import base64, hashlib, hmac, http.server, json, re, socket, socketserver, ssl, struct, sys, threading, time, urllib.parse

LOCK = threading.Lock()


def record(path, headers, body):
    with LOCK, open(sys.argv[1], "a") as f:
        f.write(json.dumps({"path": path, "headers": headers, "body": body}) + "\n")


ISSUER = "https://idp.example"
DISCOVERY = {
    "issuer": ISSUER,
    "jwks_uri": "http://logsink/idp/jwks",
    "introspection_endpoint": "http://logsink/idp/introspect",
}
JWKS = {"keys": [
    {"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256", "e": "AQAB",
     "n": "vUXBDiPMFAQe6_9BwNJxGTK_jFlFxKuiXe5JPAO4UDN1uuGgyyY7lQEGhRLTnB7lCW1Bb0bJqQQpmANGknthr1XFeyBmRdHz5auPpXQ4t0C4i_JrAt_-JdGtHwlBbEylmxjGrc5OC-zuQ_SGANsq4-y5s63Oj1QMA2rlv8BUMeba6Bl6TD_6W6xpV0IVkJbsmjY73kPE4lXJ_8KDTERrogyDvfjxbqKyieYE300IsvEPGYg2x-IsylCX59hA770tPty4rxxJmRBRARS2a1gZMHKSYKT6EaD_2s8HY5hCxyGE3_n9jaZFjaWV0RGjYXrktU1X_4w1vAh3sLcqN6dSjQ"},
    {"kty": "RSA", "kid": "k2", "use": "sig", "alg": "RS256", "e": "AQAB",
     "n": "2hPUOX-yPs3IFggsdMpemFkb-yBN_YwKBzul8IuSOr10J-Klz1KrKJU04bjUlwciG1ygneWS7awcMEoL2G27DHvFZzzSLWxihwYsf8buGGMETGMDOwUIhA4QWMUwTO_P9KCotZncXZHSL11CnkeCwJSCfhZUJ8gnxhRw4XoReyS_3QuhfGgs83Dwr7pJamVjv4gFhbH1T8jGLeG_5Q3cHoH_yOyDdxPTLW-LxC63zL_SZqQ4I5n34GVpEzeu7omouM8cH3qko7SDcOFMh2Hr9oKNCktIJnUqary6Z3_AAnZo87a5ygIxjpghWil_xcHik4JnLEprpZB-rPlkSKcFgQ"},
]}


def introspect(token):
    """(status, body) answered for a token: its prefix picks the answer."""
    claims = {"active": True, "iss": ISSUER, "sub": "u1", "scope": "read write",
              "aud": "fuse-client", "client_id": "fuse-client", "email": "ann@example.com",
              "realm_access": {"roles": ["admin", "dev"]}, "n": 42, "flag": True,
              "empty": [], "exp": int(time.time()) + 3600}
    kind = token.split("-")[0]
    if kind == "boom":
        return 500, "boom"
    if kind == "notjson":
        return 200, "hello"
    if kind == "noactive":
        return 200, json.dumps({"sub": "u1"})
    if kind == "inactive":
        return 200, json.dumps({"active": False})
    if kind == "eviliss":
        claims["iss"] = "https://evil.example"
    if kind == "noscope":
        del claims["scope"]
    if kind == "noaud":
        del claims["aud"]
    if kind == "listaud":
        claims["aud"] = ["other", "fuse-client"]
    if kind == "noexp":
        del claims["exp"]
    return 200, json.dumps(claims)


def pb_fields(b):
    """A protobuf message's fields: [(number, wire type, value)]."""
    out, i = [], 0
    def varint():
        nonlocal i
        n = shift = 0
        while True:
            byte = b[i]
            i += 1
            n |= (byte & 0x7F) << shift
            shift += 7
            if byte < 0x80:
                return n
    while i < len(b):
        key = varint()
        num, wire = key >> 3, key & 7
        if wire == 0:
            v = varint()
        elif wire == 1:
            v, i = b[i:i + 8], i + 8
        elif wire == 2:
            n = varint()
            v, i = b[i:i + n], i + n
        elif wire == 5:
            v, i = b[i:i + 4], i + 4
        else:
            raise ValueError(f"wire type {wire}")
        out.append((num, wire, v))
    return out


def pb_attrs(kvs):
    """KeyValue messages as {key: value} (None: an empty AnyValue)."""
    out = {}
    for kv in kvs:
        f = pb_fields(kv)
        key = next((v.decode() for n, _, v in f if n == 1), "")
        value = None
        for n, _, any_ in ((n, w, v) for n, w, v in f if n == 2):
            for vn, _, vv in pb_fields(any_):
                value = {1: lambda x: x.decode(), 2: bool,
                         3: lambda x: x - (1 << 64) if x >= 1 << 63 else x,
                         4: lambda x: struct.unpack("<d", x)[0]}.get(vn, repr)(vv)
        out[key] = value
    return out


def otlp_traces(body):
    """An OTLP ExportTraceServiceRequest, decoded."""
    spans = []
    for n, _, rs in pb_fields(body):
        if n != 1:
            continue
        rsf = pb_fields(rs)
        resource = {}
        for rn, _, r in rsf:
            if rn == 1:
                resource = pb_attrs([v for k, _, v in pb_fields(r) if k == 1])
        for rn, _, ss in rsf:
            if rn != 2:
                continue
            ssf = pb_fields(ss)
            scope = [pb_fields(v) for k, _, v in ssf if k == 1]
            scope = {k: v.decode() for k, _, v in scope[0]} if scope else {}
            for k, _, sp in ssf:
                if k != 2:
                    continue
                f = pb_fields(sp)
                one = lambda num, conv=lambda x: x: next((conv(v) for n2, _, v in f if n2 == num), None)
                status = one(15, pb_fields)
                spans.append({
                    "resource": resource, "scope": scope,
                    "trace_id": (one(1) or b"").hex(), "span_id": (one(2) or b"").hex(),
                    "trace_state": (one(3) or b"").decode(), "parent_span_id": (one(4) or b"").hex(),
                    "name": (one(5) or b"").decode(), "kind": one(6),
                    "start": struct.unpack("<Q", one(7))[0] if one(7) else 0,
                    "end": struct.unpack("<Q", one(8))[0] if one(8) else 0,
                    "attributes": pb_attrs([v for n2, _, v in f if n2 == 9]),
                    "status": status and {{2: "message", 3: "code"}.get(n2, n2): (v.decode() if n2 == 2 else v)
                                          for n2, _, v in status},
                })
    return spans


def callout(path):
    """(status, content type, body) of the http-callout service at /callout/."""
    route = urllib.parse.urlparse(path).path
    if route.startswith("/callout/status/"):
        return int(route.rsplit("/", 1)[1]), "application/json", '{"error":"no"}'
    if route == "/callout/notjson":
        return 200, "text/plain", "hello"
    if route == "/callout/slow":
        time.sleep(2)
    if route == "/callout/empty":
        return 200, "application/json", ""
    if route == "/callout/false":
        return 200, "application/json", "false"
    if route == "/callout/raw":
        # cjson takes the raw TAB; the big number keeps 14 digits there
        return 200, "application/json", '{"t":"a\tb","big":12345678901234567,"url":"a/b"}'
    if route == "/callout/one":
        return 200, "application/json", '{"u":"a/b"}'
    return 200, "application/json", json.dumps({
        "user": {"id": "u1", "name": "Ann"}, "items": [{"id": 7}, {"id": 8}], "n": 5, "pi": 0.5,
        "flag": True, "off": False, "nil": None, "s": "text", "empty": [], "query": route})


# GCP Secret Manager's stand-in (secrets of the project "bench"): the token
# endpoint takes any service account assertion.
GCP_SECRETS = {"bench-key": "gcp-key-1", "bench-conf": '{"header":"from-gcp"}'}


def gcp_secret(path):
    m = re.match(r"^/gcp/v1/projects/bench/secrets/([^/]+)/versions/latest:access$", path)
    if not m or m.group(1) not in GCP_SECRETS:
        return 404, json.dumps({"error": {"code": 404, "status": "NOT_FOUND"}})
    data = base64.b64encode(GCP_SECRETS[m.group(1)].encode()).decode()
    return 200, json.dumps({"name": m.group(1), "payload": {"data": data}})


# AWS Secrets Manager's stand-in: GetSecretValue for requests signed (SigV4)
# with the access key AK and the secret key SK.
AWS_SECRETS = {"bench/basic": '{"password":"aws-pass"}', "bench-raw": "aws-raw-1"}


def sigv4_ok(method, path, headers, body):
    """Whether the request's SigV4 signature is SK's, over the headers it signed."""
    auth = headers.get("authorization", "")
    m = re.match(r"AWS4-HMAC-SHA256 Credential=AK/(\d{8})/([^/]+)/([^/]+)/aws4_request, "
                 r"SignedHeaders=([^,]+), Signature=([0-9a-f]+)$", auth)
    if not m:
        return False
    day, region, service, signed, signature = m.groups()
    names = signed.split(";")
    canonical = "\n".join([method, path, "", "".join(f"{n}:{headers.get(n, '').strip()}\n" for n in names),
                           signed, hashlib.sha256(body).hexdigest()])
    scope = f"{day}/{region}/{service}/aws4_request"
    to_sign = "\n".join(["AWS4-HMAC-SHA256", headers.get("x-amz-date", ""), scope,
                         hashlib.sha256(canonical.encode()).hexdigest()])
    key = b"AWS4SK"
    for part in (day, region, service, "aws4_request"):
        key = hmac.new(key, part.encode(), hashlib.sha256).digest()
    return hmac.compare_digest(hmac.new(key, to_sign.encode(), hashlib.sha256).hexdigest(), signature)


def aws_secret(headers, body):
    if not sigv4_ok("POST", "/", headers, body):
        return 400, json.dumps({"__type": "InvalidSignatureException", "message": "bad signature"})
    name = json.loads(body).get("SecretId")
    if name not in AWS_SECRETS:
        return 400, json.dumps({"__type": "ResourceNotFoundException", "message": "not found"})
    return 200, json.dumps({"Name": name, "SecretString": AWS_SECRETS[name], "VersionStages": ["AWSCURRENT"]})


class Http(http.server.BaseHTTPRequestHandler):
    def answer(self, status, body, ctype="application/json"):
        body = body.encode()
        self.send_response(status)
        self.send_header("content-type", ctype)
        self.send_header("content-length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def callout(self):
        """Any method on /callout/: recorded (method in the headers), answered."""
        body = self.rfile.read(int(self.headers.get("content-length", 0)))
        headers = {k.lower(): v for k, v in self.headers.items()}
        record(self.path, {**headers, ":method": self.command}, body.decode(errors="replace"))
        status, ctype, out = callout(self.path)
        if self.command == "HEAD":
            self.send_response(status)
            self.send_header("content-length", "0")
            self.end_headers()
            return
        self.answer(status, out, ctype)

    do_PUT = do_DELETE = do_PATCH = do_HEAD = callout

    def read_any_body(self):
        """The request body, sized or chunked."""
        if "chunked" not in self.headers.get("transfer-encoding", "").lower():
            return self.rfile.read(int(self.headers.get("content-length", 0)))
        out = b""
        while True:
            size = int(self.rfile.readline().split(b";")[0].strip(), 16)
            if size == 0:
                while self.rfile.readline() not in (b"\r\n", b"\n", b""):
                    pass
                return out
            out += self.rfile.read(size)
            self.rfile.readline()

    def do_POST(self):
        if self.path.startswith("/callout/"):
            return self.callout()
        if self.path.startswith("/conf/b8/"):
            # large bodies: what arrived, not recorded
            body = self.read_any_body()
            return self.answer(200, json.dumps({
                "length": len(body), "sha256": hashlib.sha256(body).hexdigest(),
                "framing": "chunked" if self.headers.get("transfer-encoding") else "length"}))
        if self.path == "/v1/traces":
            # opentelemetry's collector: spans decoded into the log
            body = self.rfile.read(int(self.headers.get("content-length", 0)))
            headers = {k.lower(): v for k, v in self.headers.items()}
            record(self.path, headers, json.dumps(otlp_traces(body)))
            return self.answer(200, "", "application/x-protobuf")
        body = self.rfile.read(int(self.headers.get("content-length", 0)))
        if self.headers.get("x-amz-target") == "secretsmanager.GetSecretValue":
            headers = {k.lower(): v for k, v in self.headers.items()}
            return self.answer(*aws_secret(headers, body), "application/x-amz-json-1.1")
        record(self.path, {k.lower(): v for k, v in self.headers.items()}, body.decode(errors="replace"))
        if self.path == "/es/_bulk":
            return self.answer(200, '{"errors":false}')
        if self.path.startswith("/conf/w2/dmp/echo"):
            return self.answer(200, body.decode(errors="replace"),
                               self.headers.get("content-type", "text/plain"))
        if self.path == "/gcp/token":
            form = urllib.parse.parse_qs(body.decode())
            ok = form.get("grant_type") == ["urn:ietf:params:oauth:grant-type:jwt-bearer"] and form.get("assertion")
            return self.answer(200 if ok else 400, json.dumps(
                {"access_token": "gcp-bench-token", "token_type": "Bearer", "expires_in": 3600}))
        if self.path.startswith("/idp/introspect"):
            form = urllib.parse.parse_qs(body.decode())
            return self.answer(*introspect(form.get("token", [""])[0]))
        query = urllib.parse.parse_qs(urllib.parse.urlparse(self.path).query)
        self.send_response(int(query.get("status", ["200"])[0]))
        self.send_header("content-length", "0")
        self.end_headers()

    def do_GET(self):
        if self.path.startswith("/callout/"):
            return self.callout()
        if self.path.startswith("/conf/w2/ot/"):
            # opentelemetry's upstream: the request headers, echoed
            return self.answer(200, json.dumps({k.lower(): v for k, v in self.headers.items()}))
        if self.path.startswith("/gcp/"):
            if self.headers.get("authorization") != "Bearer gcp-bench-token":
                return self.answer(401, "{}")
            return self.answer(*gcp_secret(self.path))
        if self.path == "/idp/.well-known/openid-configuration":
            return self.answer(200, json.dumps(DISCOVERY))
        if self.path == "/idp/jwks":
            return self.answer(200, json.dumps(JWKS))
        if self.path.startswith("/idp"):
            return self.answer(404, "not found", "text/plain")
        # Elasticsearch's version probe
        body = b'{"version":{"number":"8.11.0"}}'
        self.send_response(200)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


class Tcp(socketserver.BaseRequestHandler):
    def handle(self):
        data = b""
        while chunk := self.request.recv(65536):
            data += chunk
        record("tcp", {}, data.decode(errors="replace"))


class SyslogTls(socketserver.BaseRequestHandler):
    """sls-logger: syslog lines over TLS. APISIX keeps the connection
    open, so each line is recorded as it arrives."""
    def handle(self):
        ctx = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH)
        ctx.load_cert_chain("/certs/bench.crt", "/certs/bench.key")
        try:
            conn = ctx.wrap_socket(self.request, server_side=True)
        except (ssl.SSLError, OSError):
            return
        buf = b""
        while True:
            try:
                chunk = conn.recv(65536)
            except (ssl.SSLError, OSError):
                break
            if not chunk:
                break
            buf += chunk
            while b"\n" in buf:
                line, buf = buf.split(b"\n", 1)
                record("sls", {}, line.decode(errors="replace"))


CONNS = iter(range(1, 1 << 30))


class Syslog(socketserver.BaseRequestHandler):
    """The syslog plugin keeps its connection open: lines are recorded as
    they arrive."""
    def handle(self):
        with LOCK:
            conn = next(CONNS)
        peer = self.client_address[0]
        buf = b""
        while chunk := self.request.recv(65536):
            buf += chunk
            while b"\n" in buf:
                line, buf = buf.split(b"\n", 1)
                record("syslog-tcp", {"from": peer, "conn": conn}, line.decode(errors="replace"))


def syslog_udp():
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.bind(("0.0.0.0", 5514))
    while True:
        data, peer = sock.recvfrom(65535)
        record("syslog-udp", {"from": peer[0]}, data.decode(errors="replace"))


def udp():
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.bind(("0.0.0.0", 5140))
    while True:
        data, _ = sock.recvfrom(65535)
        record("udp", {}, data.decode(errors="replace"))


threading.Thread(target=udp, daemon=True).start()
threading.Thread(target=syslog_udp, daemon=True).start()
syslog = socketserver.ThreadingTCPServer(("0.0.0.0", 5514), Syslog)
threading.Thread(target=syslog.serve_forever, daemon=True).start()
tcp = socketserver.ThreadingTCPServer(("0.0.0.0", 5140), Tcp)
sls = socketserver.ThreadingTCPServer(("0.0.0.0", 5141), SyslogTls)
threading.Thread(target=sls.serve_forever, daemon=True).start()
threading.Thread(target=tcp.serve_forever, daemon=True).start()
http.server.ThreadingHTTPServer(("0.0.0.0", 80), Http).serve_forever()
