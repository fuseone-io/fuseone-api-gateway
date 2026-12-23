# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""A gRPC server that records what it gets, for proxy-mirror's gRPC copies.

h2c on :9500 answers every call with an empty message and grpc-status 0 and
records its path, headers and body; HTTP/1.1 on :9501 serves the records
(GET /calls) and clears them (DELETE /calls).
"""
import json
import socket
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import h2.config
import h2.connection
import h2.events

CALLS = []
LOCK = threading.Lock()


def serve_h2(sock):
    conn = h2.connection.H2Connection(config=h2.config.H2Configuration(client_side=False))
    conn.initiate_connection()
    sock.sendall(conn.data_to_send())
    streams = {}
    with sock:
        while True:
            data = sock.recv(65535)
            if not data:
                return
            for event in conn.receive_data(data):
                if isinstance(event, h2.events.RequestReceived):
                    streams[event.stream_id] = {"headers": [(k.decode(), v.decode()) for k, v in event.headers], "body": b""}
                elif isinstance(event, h2.events.DataReceived):
                    streams[event.stream_id]["body"] += event.data
                    conn.acknowledge_received_data(event.flow_controlled_length, event.stream_id)
                elif isinstance(event, h2.events.StreamEnded):
                    call = streams.pop(event.stream_id)
                    with LOCK:
                        CALLS.append({"headers": call["headers"], "body": call["body"].hex()})
                    conn.send_headers(event.stream_id, [(":status", "200"), ("content-type", "application/grpc")])
                    conn.send_data(event.stream_id, b"\0\0\0\0\0")
                    conn.send_headers(event.stream_id, [("grpc-status", "0")], end_stream=True)
            sock.sendall(conn.data_to_send())


def h2_server():
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("0.0.0.0", 9500))
    srv.listen(64)
    while True:
        sock, _ = srv.accept()
        threading.Thread(target=serve_h2, args=(sock,), daemon=True).start()


class Calls(BaseHTTPRequestHandler):
    def do_GET(self):
        with LOCK:
            body = json.dumps(CALLS).encode()
        self.send_response(200)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_DELETE(self):
        with LOCK:
            CALLS.clear()
        self.send_response(204)
        self.end_headers()

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    threading.Thread(target=h2_server, daemon=True).start()
    ThreadingHTTPServer(("0.0.0.0", 9501), Calls).serve_forever()
