# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""A stand-in LLM provider for the AI gateway conformance cases.

Speaks OpenAI chat completions (any path ending in /chat/completions, Azure's
deployments included), OpenAI embeddings and Anthropic messages, plain and
streamed (SSE). Every answer carries an `echo` of what the gateway sent:
path, query, the headers that matter and the body, so both gateways can be
compared on the request too.

The model chooses the behavior: `fail-400`, `fail-429`, `fail-500`,
`fail-503` answer those statuses, `slow` waits 3 s, `empty` answers 200
without a body; on OpenAI chat, `echo` answers the echo as the message text
(for converters, which keep only what they know) and `tools` answers tool
calls. Token counts are deterministic: prompt tokens are the words of the
messages, completion tokens are 5.

Also: Vertex AI's predict API (paths ending in `:predict`), Google's OAuth
token endpoint (`/token`, for service account assertions) and Bedrock's
Converse API (`/model/<id>/converse` and `/converse-stream`, the stream as
AWS event stream frames), whose requests must be signed (SigV4) with the
access key AK and the secret key SK.

For the guard plugins: `say:<text>` answers <text> (streamed word by word),
`rewrite` answers its user message with the digits masked (ai-request-
rewrite); Lakera Guard (`/v2/guard`, key `lk`: flags "attack", fails on
"lakera-down"), Amazon Comprehend's DetectToxicContent (`POST /` with
X-Amz-Target, SigV4: "toxic" is toxic, "insult" an insult) and Alibaba
Cloud's TextModerationPlus (`POST /` form, HMAC-SHA1 with the secret SEC:
"bad" is high risk, "meh" low).
"""
import base64
import binascii
import hashlib
import hmac
import http.server
import json
import re
import struct
import sys
import time
import urllib.parse

ECHOED_HEADERS = ("authorization", "api-key", "x-api-key", "anthropic-version",
                  "anthropic-beta", "content-type", "host", "x-custom", "user-agent",
                  "accept", "x-forwarded-for", "openai-organization")
CREATED = 1700000000


def sigv4_ok(method, path, headers, body):
    """Whether the request's SigV4 signature is SK's: the path is signed
    escaped twice, as AWS services other than S3 want."""
    auth = headers.get("authorization", "")
    m = re.match(r"AWS4-HMAC-SHA256 Credential=AK/(\d{8})/([^/]+)/([^/]+)/aws4_request, "
                 r"SignedHeaders=([^,]+), Signature=([0-9a-f]+)$", auth)
    if not m:
        return False
    day, region, service, signed, signature = m.groups()
    canonical_path = "/".join(urllib.parse.quote(seg, safe="-_.~") for seg in path.split("/"))
    names = signed.split(";")
    canonical = "\n".join([method, canonical_path, "",
                           "".join(f"{n}:{(headers.get(n) or '').strip()}\n" for n in names),
                           signed, hashlib.sha256(body).hexdigest()])
    scope = f"{day}/{region}/{service}/aws4_request"
    to_sign = "\n".join(["AWS4-HMAC-SHA256", headers.get("x-amz-date", ""), scope,
                         hashlib.sha256(canonical.encode()).hexdigest()])
    key = b"AWS4SK"
    for part in (day, region, service, "aws4_request"):
        key = hmac.new(key, part.encode(), hashlib.sha256).digest()
    return hmac.compare_digest(hmac.new(key, to_sign.encode(), hashlib.sha256).hexdigest(), signature)


def rfc3986(s):
    return urllib.parse.quote(s, safe="-_.~")


def aliyun_ok(params):
    """Whether an Alibaba Cloud RPC request is signed with the secret SEC."""
    pairs = sorted(f"{rfc3986(k)}={rfc3986(v)}" for k, v in params.items() if k != "Signature")
    to_sign = "POST&%2F&" + rfc3986("&".join(pairs))
    digest = hmac.new(b"SEC&", to_sign.encode(), hashlib.sha1).digest()
    return hmac.compare_digest(base64.b64encode(digest).decode(), params.get("Signature", ""))


def frame(event_type, payload):
    """An AWS event stream frame with string headers."""
    headers = b""
    for k, v in ((":event-type", event_type), (":content-type", "application/json"),
                 (":message-type", "event")):
        headers += bytes([len(k)]) + k.encode() + b"\x07" + struct.pack(">H", len(v)) + v.encode()
    # Sorted keys: the frames are binary, so the bench cannot normalise
    # the echoed body, whose key order is only the sender's hash order.
    data = json.dumps(payload, sort_keys=True).encode()
    total = 16 + len(headers) + len(data)
    prelude = struct.pack(">II", total, len(headers))
    head = prelude + struct.pack(">I", binascii.crc32(prelude))
    msg = head + headers + data
    return msg + struct.pack(">I", binascii.crc32(msg))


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
        if model in ("fail-400", "fail-429", "fail-500", "fail-503"):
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
        if path == "/token":
            return self.token(raw)
        if path == "/v2/guard":
            return self.lakera(req)
        if path == "/" and self.headers.get("x-amz-target"):
            return self.comprehend(raw, req)
        if path == "/" and "form-urlencoded" in self.headers.get("content-type", ""):
            return self.aliyun(raw)
        m = re.match(r"^/model/([^/]+)/(converse|converse-stream)$", path)
        if m:
            return self.bedrock(raw, req, urllib.parse.unquote(m.group(1)), m.group(2))
        if self.fail(model):
            return
        echo = self.echo(raw)
        if path.endswith(":predict"):
            return self.predict(req, path, echo)
        if path.endswith("/chat/completions"):
            return self.openai_chat(req, model, echo)
        if path.endswith("/docs/search"):
            # Azure AI Search: the vector and fields it got, as documents
            if self.headers.get("api-key") != "sk" or "/indexes/kb/" not in path:
                return self.send(404, "index not found")
            q = (req.get("vectorQueries") or [{}])[0]
            return self.send(200, json.dumps({"value": [
                {"@search.score": 0.9, "content": "Plan B covers dental.",
                 "query": {"kind": q.get("kind"), "vector": q.get("vector"), "fields": q.get("fields")}}]},
                sort_keys=True))
        if path.endswith("/embeddings") and "/openai/deployments/" in path:
            # Azure OpenAI embeddings (ai-rag): keyed by api-key
            if self.headers.get("api-key") != "ek":
                return self.send(401, json.dumps({"error": "bad key"}))
            return self.send(200, json.dumps({"data": [{"embedding": [0.5, 0.25], "index": 0}]}))
        if path.endswith("/embeddings") and model == "bag":
            # the semantic balancer's embeddings: how often each topic word
            # appears, so similarity follows the words
            if self.headers.get("authorization") != "Bearer emb":
                return self.send(401, json.dumps({"error": "bad key"}))
            texts = req.get("input")
            texts = [texts] if isinstance(texts, str) else texts
            return self.send(200, json.dumps({"object": "list", "data": [
                {"object": "embedding", "index": i,
                 "embedding": [t.count(w) + 0.01 for w in ("code", "poem", "weather")]}
                for i, t in enumerate(texts)]}))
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
        if self.path.split("?")[0] == "/health":
            ok = self.headers.get("authorization") == "Bearer hc" and "key=k%201" in self.path
            self.send(200 if ok else 500, json.dumps({"ok": ok}))
            return
        self.send(200, json.dumps({"passthrough": True, "echo": self.echo(b"")}))

    def lakera(self, req):
        if self.headers.get("authorization") != "Bearer lk":
            return self.send(401, json.dumps({"error": "bad key"}))
        text = " ".join(str(m.get("content", "")) for m in req.get("messages") or [] if isinstance(m, dict))
        if "lakera-down" in text:
            return self.send(500, json.dumps({"error": "down"}))
        flagged = "attack" in text.lower()
        return self.send(200, json.dumps({
            "flagged": flagged,
            "breakdown": [
                {"project_id": req.get("project_id"), "detector_type": "prompt_attack",
                 "detected": flagged, "result": "l1_confident" if flagged else "l5_unlikely"},
                {"detector_type": "pii/email", "detected": False},
            ],
            "metadata": {"request_uuid": "bench-uuid"}}))

    def comprehend(self, raw, req):
        headers = {k.lower(): v for k, v in self.headers.items()}
        if headers.get("x-amz-target") != "Comprehend_20171127.DetectToxicContent" \
                or not sigv4_ok("POST", "/", headers, raw):
            return self.send(400, json.dumps({"__type": "InvalidSignatureException",
                                              "message": "bad signature"}),
                             "application/x-amz-json-1.1")
        results = []
        for seg in req.get("TextSegments") or []:
            text = seg.get("Text", "")
            results.append({
                "Toxicity": 0.9 if "toxic" in text else 0.1,
                "Labels": [{"Name": "INSULT", "Score": 0.8 if "insult" in text else 0.05},
                           {"Name": "PROFANITY", "Score": 0.01}]})
        return self.send(200, json.dumps({"ResultList": results}), "application/x-amz-json-1.1")

    def aliyun(self, raw):
        params = {k: v[0] for k, v in urllib.parse.parse_qs(raw.decode(), keep_blank_values=True).items()}
        if not aliyun_ok(params) or params.get("Action") != "TextModerationPlus":
            return self.send(400, json.dumps({"Code": "SignatureDoesNotMatch"}),
                             extra=[("x-acs-request-id", "bench-req")])
        content = json.loads(params.get("ServiceParameters", "{}")).get("content", "")
        level = "high" if "bad" in content else "low" if "meh" in content else "none"
        return self.send(200, json.dumps({"Code": 200, "RequestId": "bench-req", "Data": {
            "RiskLevel": level, "Advice": [{"Answer": "bench advice for " + params.get("Service", "")}]}}))

    def token(self, raw):
        form = urllib.parse.parse_qs(raw.decode())
        assertion = form.get("assertion", [""])[0]
        if form.get("grant_type") != ["urn:ietf:params:oauth:grant-type:jwt-bearer"] \
                or assertion.count(".") != 2:
            return self.send(400, json.dumps({"error": "invalid_grant"}))
        return self.send(200, json.dumps({"access_token": "vertex-token", "expires_in": 3600,
                                          "token_type": "Bearer"}))

    def predict(self, req, path, echo):
        instances = req.get("instances") if isinstance(req.get("instances"), list) else []
        return self.send(200, json.dumps({"echo": echo, "predictions": [
            {"embeddings": {"values": [0.5, i + 0.25],
                            "statistics": {"token_count": len(str(x.get("content", "")).split())}}}
            for i, x in enumerate(instances)]}))

    def bedrock(self, raw, req, model, kind):
        headers = {k.lower(): v for k, v in self.headers.items()}
        signed = sigv4_ok("POST", urllib.parse.urlparse(self.path).path, headers, raw)
        echo = self.echo(raw)
        echo["headers"].pop("authorization", None)
        echo["signed"] = signed
        echo["model"] = model
        echo["security_token"] = headers.get("x-amz-security-token")
        if not signed:
            return self.send(403, json.dumps({"message": "The request signature we calculated "
                                              "does not match the signature you provided.", "echo": echo}))
        if model in ("fail-429", "fail-500"):
            return self.send(int(model[5:]), json.dumps({"message": "bench", "echo": echo}))
        prompt = words(req.get("messages"))
        usage = {"inputTokens": prompt, "outputTokens": 5, "totalTokens": prompt + 5}
        if kind == "converse":
            return self.send(200, json.dumps({
                "output": {"message": {"role": "assistant", "content": [{"text": "one two three four five"}]}},
                "stopReason": "end_turn", "usage": usage, "metrics": {"latencyMs": 1}, "echo": echo}))
        self.send_response(200)
        self.send_header("content-type", "application/vnd.amazon.eventstream")
        self.send_header("transfer-encoding", "chunked")
        self.end_headers()
        frames = [frame("messageStart", {"role": "assistant", "p": "x" * 3, "echo": echo})]
        for word in ("one ", "two ", "three ", "four ", "five"):
            frames.append(frame("contentBlockDelta", {"contentBlockIndex": 0, "delta": {"text": word}, "p": "ab"}))
        frames += [frame("contentBlockStop", {"contentBlockIndex": 0, "p": "abc"}),
                   frame("messageStop", {"stopReason": "end_turn", "p": "abcd"}),
                   frame("metadata", {"usage": usage, "metrics": {"latencyMs": 1}, "p": "abcde"})]
        data = b"".join(frames)
        # cut across frame boundaries, as a network would
        for i in range(0, len(data), 97):
            part = data[i:i + 97]
            self.wfile.write(b"%x\r\n%s\r\n" % (len(part), part))
            self.wfile.flush()
        self.end_stream()

    def openai_chat(self, req, model, echo):
        prompt = words(req.get("messages"))
        usage = {"prompt_tokens": prompt, "completion_tokens": 5, "total_tokens": prompt + 5}
        base = {"id": "chatcmpl-bench", "created": CREATED, "model": model}
        text = "one two three four five"
        if model == "echo":
            text = json.dumps(echo, sort_keys=True)
        if isinstance(model, str) and model.startswith("say:"):
            text = model[4:]
        if model == "rewrite":
            users = [m.get("content") for m in req.get("messages") or [] if m.get("role") == "user"]
            text = re.sub(r"[0-9]", "*", users[-1] if users else "")
        tool_calls = None
        if model == "tools":
            tool_calls = [{"id": "call_1", "type": "function", "function": {
                "name": (req.get("tools") or [{}])[0].get("function", {}).get("name", "f"),
                "arguments": "{\"city\":\"Rio\"}"}}]
        if not req.get("stream"):
            message = {"role": "assistant", "content": text}
            if tool_calls:
                message = {"role": "assistant", "content": None, "tool_calls": tool_calls}
            return self.send(200, json.dumps({
                **base, "object": "chat.completion", "echo": echo,
                "choices": [{"index": 0, "finish_reason": "tool_calls" if tool_calls else "stop",
                             "message": message}],
                "usage": usage}), extra=[("x-bench-upstream", "llm")])
        self.start_stream()
        chunk = {**base, "object": "chat.completion.chunk"}
        self.chunk("data: " + json.dumps({**chunk, "echo": echo, "choices": [
            {"index": 0, "delta": {"role": "assistant", "content": ""}, "finish_reason": None}]}) + "\n\n")
        if tool_calls:
            call = tool_calls[0]
            self.chunk("data: " + json.dumps({**chunk, "choices": [{"index": 0, "finish_reason": None,
                "delta": {"tool_calls": [{"index": 0, "id": call["id"], "type": "function",
                                          "function": {"name": call["function"]["name"], "arguments": ""}}]}}]}) + "\n\n")
            for part in ('{"city"', ':"Rio"}'):
                self.chunk("data: " + json.dumps({**chunk, "choices": [{"index": 0, "finish_reason": None,
                    "delta": {"tool_calls": [{"index": 0, "function": {"arguments": part}}]}}]}) + "\n\n")
        else:
            parts = [text] if model == "echo" else ["one ", "two ", "three ", "four ", "five"]
            if isinstance(model, str) and model.startswith("say:"):
                parts = [w + " " for w in text.split(" ")[:-1]] + text.split(" ")[-1:]
            for word in parts:
                self.chunk("data: " + json.dumps({**chunk, "choices": [
                    {"index": 0, "delta": {"content": word}, "finish_reason": None}]}) + "\n\n")
        self.chunk("data: " + json.dumps({**chunk, "choices": [
            {"index": 0, "delta": {}, "finish_reason": "tool_calls" if tool_calls else "stop"}]}) + "\n\n")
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
