"""Log sink for conformance.py. Appends what the loggers send to a JSON-lines
file as {"path", "headers", "body"}:
- HTTP POSTs on port 80 (path is the request path; ?status= picks the answer;
  a GET answers as Elasticsearch 8 does to its version probe),
- TCP connections on 5140 (path "tcp"; body is what the connection sent),
- UDP datagrams on 5140 (path "udp").

It is also the OpenID Connect provider of the openid-connect cases, under
/idp/: discovery, JWKS (kid k1 is tests/fixtures/jwt-rs256-test.pub) and a
token introspection endpoint whose answer depends on the token (see INTROSPECT);
introspection requests are recorded too."""
import http.server, json, socket, socketserver, sys, threading, time, urllib.parse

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

    def do_POST(self):
        if self.path.startswith("/callout/"):
            return self.callout()
        body = self.rfile.read(int(self.headers.get("content-length", 0)))
        record(self.path, {k.lower(): v for k, v in self.headers.items()}, body.decode(errors="replace"))
        if self.path.startswith("/conf/w2/dmp/echo"):
            return self.answer(200, body.decode(errors="replace"),
                               self.headers.get("content-type", "text/plain"))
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


def udp():
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.bind(("0.0.0.0", 5140))
    while True:
        data, _ = sock.recvfrom(65535)
        record("udp", {}, data.decode(errors="replace"))


threading.Thread(target=udp, daemon=True).start()
tcp = socketserver.ThreadingTCPServer(("0.0.0.0", 5140), Tcp)
threading.Thread(target=tcp.serve_forever, daemon=True).start()
http.server.ThreadingHTTPServer(("0.0.0.0", 80), Http).serve_forever()
