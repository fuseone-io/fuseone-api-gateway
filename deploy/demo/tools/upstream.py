# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""The API behind the demo's sample APIs (orders, customers, payments).

Deterministic on purpose: APISIX and the fuseone-gw mirror each send their
copy of a request here, and their answers are compared, so the upstream must
not be the reason they differ. /fail returns 500, to exercise error paths.
"""
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

CUSTOMER = {"id": 1042, "name": "Ana Souza", "email": "ana.souza@example.com",
            "cpf": "123.456.789-00", "phone": "+55 11 99999-0000", "tier": "gold"}
ORDERS = {"data": [{"id": 9001, "total": 149.9, "status": "paid"},
                   {"id": 9002, "total": 89.5, "status": "shipped"},
                   {"id": 9003, "total": 420.0, "status": "pending"}]}
PAYMENT = {"id": "pay_7f3a", "amount": 149.9, "currency": "BRL", "status": "authorized"}


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    # Headers and body leave in two writes: without this, Nagle and delayed
    # ACK add ~40 ms to some responses, on both gateways alike.
    disable_nagle_algorithm = True

    def _answer(self):
        length = int(self.headers.get("Content-Length") or 0)
        if length:
            self.rfile.read(min(length, 1 << 20))
        path = self.path.split("?")[0]
        status, body = 200, None
        if path.rstrip("/").endswith("/fail"):
            status, body = 500, {"error": "upstream failure"}
        elif path.strip("/").isdigit():
            body = CUSTOMER
        elif path.startswith("/pay") or self.command != "GET":
            body = PAYMENT
        else:
            body = ORDERS
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    do_GET = do_POST = do_PUT = do_DELETE = _answer

    def log_message(self, *args):
        pass


ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
