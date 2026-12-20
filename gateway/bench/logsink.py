"""Log sink for conformance.py. Appends what the loggers send to a JSON-lines
file as {"path", "headers", "body"}:
- HTTP POSTs on port 80 (path is the request path; ?status= picks the answer;
  a GET answers as Elasticsearch 8 does to its version probe),
- TCP connections on 5140 (path "tcp"; body is what the connection sent),
- UDP datagrams on 5140 (path "udp")."""
import http.server, json, socket, socketserver, sys, threading, urllib.parse

LOCK = threading.Lock()


def record(path, headers, body):
    with LOCK, open(sys.argv[1], "a") as f:
        f.write(json.dumps({"path": path, "headers": headers, "body": body}) + "\n")


class Http(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("content-length", 0)))
        record(self.path, {k.lower(): v for k, v in self.headers.items()}, body.decode(errors="replace"))
        query = urllib.parse.parse_qs(urllib.parse.urlparse(self.path).query)
        self.send_response(int(query.get("status", ["200"])[0]))
        self.send_header("content-length", "0")
        self.end_headers()

    def do_GET(self):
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
