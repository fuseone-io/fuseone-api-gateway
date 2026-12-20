"""Log sink for conformance.py: appends every POST it gets to a JSON-lines file
as {"path", "headers", "body"}, and answers 200 (or the status in ?status=)."""
import http.server, json, sys, urllib.parse


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("content-length", 0)))
        with open(sys.argv[1], "a") as f:
            f.write(json.dumps({"path": self.path, "headers": {k.lower(): v for k, v in self.headers.items()},
                                "body": body.decode(errors="replace")}) + "\n")
        query = urllib.parse.parse_qs(urllib.parse.urlparse(self.path).query)
        self.send_response(int(query.get("status", ["200"])[0]))
        self.send_header("content-length", "0")
        self.end_headers()

    def log_message(self, *args):
        pass


http.server.ThreadingHTTPServer(("0.0.0.0", 80), Handler).serve_forever()
