"""A stand-in LLM provider for the AI gateway conformance cases.

Speaks OpenAI chat completions (any path ending in /chat/completions, Azure's
deployments included), OpenAI embeddings and Anthropic messages, plain and
streamed (SSE). Every answer carries an `echo` of what the gateway sent:
path, query, the headers that matter and the body, so both gateways can be
compared on the request too.

The model chooses the behavior: `fail-429`, `fail-500`, `fail-503` answer
those statuses, `slow` waits 3 s, `empty` answers 200 without a body. Token
counts are deterministic: prompt tokens are the words of the messages,
completion tokens are 5.
"""
import http.server
import json
import sys
import time
import urllib.parse

ECHOED_HEADERS = ("authorization", "api-key", "x-api-key", "anthropic-version",
                  "anthropic-beta", "content-type", "host", "x-custom", "user-agent",
                  "accept", "x-forwarded-for", "openai-organization")
CREATED = 1700000000


def words(messages):
    n = 0
    for m in messages or []:
        content = m.get("content") if isinstance(m, dict) else None
        if isinstance(content, str):
            n += len(content.split())
        elif isinstance(content, list):
            for part in content:
                if isinstance(part, dict) and isinstance(part.get("text"), str):
                    n += len(part["text"].split())
    return n


class Llm(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def send(self, status, body, ctype="application/json", extra=()):
        data = body.encode() if isinstance(body, str) else body
        self.send_response(status)
        self.send_header("content-type", ctype)
        self.send_header("content-length", str(len(data)))
        for k, v in extra:
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(data)

    def start_stream(self):
        self.send_response(200)
        self.send_header("content-type", "text/event-stream")
        self.send_header("cache-control", "no-cache")
        self.send_header("transfer-encoding", "chunked")
        self.end_headers()

    def chunk(self, text):
        data = text.encode()
        self.wfile.write(b"%x\r\n%s\r\n" % (len(data), data))
        self.wfile.flush()

    def end_stream(self):
        self.wfile.write(b"0\r\n\r\n")
        self.wfile.flush()

    def read_body(self):
        if "chunked" in self.headers.get("transfer-encoding", "").lower():
            out = b""
            while True:
                size = int(self.rfile.readline().split(b";")[0].strip(), 16)
                if size == 0:
                    self.rfile.readline()
                    return out
                out += self.rfile.read(size)
                self.rfile.readline()
        return self.rfile.read(int(self.headers.get("content-length", 0)))

    def echo(self, raw):
        url = urllib.parse.urlparse(self.path)
        try:
            body = json.loads(raw) if raw else None
        except ValueError:
            body = raw.decode(errors="replace")
        return {
            "method": self.command,
            "path": url.path,
            "query": urllib.parse.parse_qs(url.query),
            "headers": {h: self.headers.get(h) for h in ECHOED_HEADERS if self.headers.get(h) is not None},
            "body": body,
        }

    def fail(self, model):
        if model in ("fail-429", "fail-500", "fail-503"):
            status = int(model[5:])
            self.send(status, json.dumps({"error": {"message": f"bench {status}", "type": "bench"}}),
                      extra=[("x-bench-error", str(status))])
            return True
        if model == "empty":
            self.send(200, b"")
            return True
        if model == "slow":
            time.sleep(3)
        return False

    def do_POST(self):
        raw = self.read_body()
        try:
            req = json.loads(raw)
        except ValueError:
            req = {}
        if not isinstance(req, dict):
            req = {}
        model = req.get("model", "none")
        path = urllib.parse.urlparse(self.path).path
        if self.fail(model):
            return
        echo = self.echo(raw)
        if path.endswith("/chat/completions"):
            return self.openai_chat(req, model, echo)
        if path.endswith("/embeddings"):
            return self.send(200, json.dumps({
                "object": "list", "model": model, "echo": echo,
                "data": [{"object": "embedding", "index": 0, "embedding": [0.1, 0.2, 0.3]}],
                "usage": {"prompt_tokens": 3, "total_tokens": 3}}))
        if path.endswith("/messages"):
            return self.anthropic(req, model, echo)
        return self.send(200, json.dumps({"passthrough": True, "echo": echo}),
                         extra=[("x-bench-upstream", "llm")])

    do_PUT = do_PATCH = do_DELETE = do_POST

    def do_GET(self):
        self.send(200, json.dumps({"passthrough": True, "echo": self.echo(b"")}))

    def openai_chat(self, req, model, echo):
        prompt = words(req.get("messages"))
        usage = {"prompt_tokens": prompt, "completion_tokens": 5, "total_tokens": prompt + 5}
        base = {"id": "chatcmpl-bench", "created": CREATED, "model": model}
        if not req.get("stream"):
            return self.send(200, json.dumps({
                **base, "object": "chat.completion", "echo": echo,
                "choices": [{"index": 0, "finish_reason": "stop",
                             "message": {"role": "assistant", "content": "one two three four five"}}],
                "usage": usage}), extra=[("x-bench-upstream", "llm")])
        self.start_stream()
        chunk = {**base, "object": "chat.completion.chunk"}
        self.chunk("data: " + json.dumps({**chunk, "echo": echo, "choices": [
            {"index": 0, "delta": {"role": "assistant", "content": ""}, "finish_reason": None}]}) + "\n\n")
        for word in ("one ", "two ", "three ", "four ", "five"):
            self.chunk("data: " + json.dumps({**chunk, "choices": [
                {"index": 0, "delta": {"content": word}, "finish_reason": None}]}) + "\n\n")
        self.chunk("data: " + json.dumps({**chunk, "choices": [
            {"index": 0, "delta": {}, "finish_reason": "stop"}]}) + "\n\n")
        if (req.get("stream_options") or {}).get("include_usage"):
            self.chunk("data: " + json.dumps({**chunk, "choices": [], "usage": usage}) + "\n\n")
        self.chunk("data: [DONE]\n\n")
        self.end_stream()

    def anthropic(self, req, model, echo):
        prompt = words(req.get("messages"))
        if isinstance(req.get("system"), str):
            prompt += len(req["system"].split())
        if not req.get("stream"):
            return self.send(200, json.dumps({
                "id": "msg_bench", "type": "message", "role": "assistant", "model": model,
                "content": [{"type": "text", "text": "one two three four five"}],
                "stop_reason": "end_turn", "stop_sequence": None, "echo": echo,
                "usage": {"input_tokens": prompt, "output_tokens": 5}}))
        self.start_stream()

        def event(name, data):
            self.chunk(f"event: {name}\ndata: {json.dumps(data)}\n\n")
        event("message_start", {"type": "message_start", "message": {
            "id": "msg_bench", "type": "message", "role": "assistant", "model": model,
            "content": [], "stop_reason": None, "echo": echo,
            "usage": {"input_tokens": prompt, "output_tokens": 1}}})
        event("content_block_start", {"type": "content_block_start", "index": 0,
                                      "content_block": {"type": "text", "text": ""}})
        for word in ("one ", "two ", "three ", "four ", "five"):
            event("content_block_delta", {"type": "content_block_delta", "index": 0,
                                          "delta": {"type": "text_delta", "text": word}})
        event("content_block_stop", {"type": "content_block_stop", "index": 0})
        event("message_delta", {"type": "message_delta", "delta": {"stop_reason": "end_turn"},
                                "usage": {"output_tokens": 5}})
        event("message_stop", {"type": "message_stop"})
        self.end_stream()


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 80
    http.server.ThreadingHTTPServer(("0.0.0.0", port), Llm).serve_forever()
