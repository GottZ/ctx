"""Self-test of the live tools (smoke.py, measure.py, checklist.json, test.sh
T25) against fakes of a running ctx — waves W02-15, W06-19 stage 2, W06-20.

Not collected by the in-process harness (``pytest conformance/oai`` collects
``test_*.py`` only); run explicitly, locally and in the nightly CI job
``gateway-sdk-smoke``:

    cd go && uv run --no-project --with openai==3.42.1 --with pytest==9.2.0 \\
        pytest -p no:cacheprovider -q conformance/oai/live/selftest_live.py

Every test names its gate. Nothing here talks to a real ctx or engine.
"""

import importlib.util
import json
import os
import pathlib
import re
import socket
import ssl
import struct
import subprocess
import sys
import threading
import time
import urllib.error
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

LIVE = pathlib.Path(__file__).resolve().parent
REPO = LIVE.parents[3]
SMOKE = LIVE / "smoke.py"
MEASURE = LIVE / "measure.py"
KEY = "ctxm_selftest"
ADMIN = "selftest-admin-key"


def _envelope(code, etype, message="m"):
    return {"error": {"message": message, "type": etype, "param": None, "code": code}}


class _Server(ThreadingHTTPServer):
    """The server of every fake. Its listen queue is socket.SOMAXCONN (128 or
    more, by the C library Python was built with), not socketserver's 5; ctxd's
    is net.core.somaxconn. measure.py retry-after opens 16 connections at
    once: a queue of 5 dropped some of them, their handshake came again a
    second later, and once more than 5 handshakes were open the kernel
    answered with SYN cookies. A cookie is good for the client's first segment
    only. When that one (urllib's request head) was dropped by the full queue
    and the second one (its body) was not, the kernel reset the connection,
    and the tool reported a ConnectionResetError no handler had caused
    (#937)."""

    request_queue_size = socket.SOMAXCONN


class Fake:
    """A fake ctx. mode: off | on | door-first | proxy-unset | house-errors |
    bad-chat | retry-ok | retry-bad | slow-prefill | cut | heap |
    no-ratelimit | reasoning | reasoning-stream | no-www-auth |
    rerank-ascending | create-no-key | proxy-ok | proxy-wrong | no-rerank |
    prefill-refused | retry-max | retry-proxy | retry-proxy-only |
    retry-json-house | retry-html-door | retry-reset | retry-closed |
    retry-short | moved.

    In mode moved every request first meets a redirect within the origin
    (302 to the same path under /moved on this server), and /moved/… answers
    as mode on (#432).

    In every retry-* mode each answer carries ``Server: openresty``: behind
    the reverse proxy ctx's own answers say so too (FOLGE-W, live probe
    2026-11-08: ``/api/status`` 200 and the door's 401 both), so the header
    never tells a proxy 429 from a ctx 429.

    In mode heap every stream takes ~0.6 s and the fake writes its own
    "container memory" to ``mem_file``: 100 MB + 20 MB per open stream, so
    the measured peak follows the flood instead of a timer (S2: the S1 test
    raced a writer thread against the tool's start). The modes heap-refused,
    heap-budget-only, heap-partial and heap-budget refuse streams (#478,
    HEAP_REFUSALS): every one with the consumer's 429, every one with the
    in-flight budget's 503 server_overloaded, every second one with the 429,
    every second one with the 503; the others run as in mode heap."""

    MEM_BASE, MEM_PER_STREAM = 100_000_000, 20_000_000

    def __init__(self, mode):
        self.mode = mode
        self.calls = []
        self.n = 0
        self.open_streams = 0
        self.mem_file = None
        self.foreign_load = []
        self.backends = []
        self.created = []
        self.xff = []
        self.lock = threading.Lock()
        fake = self

        class H(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *a):
                pass

            def version_string(self):
                return "openresty" if fake.mode.startswith("retry-") else super().version_string()

            def _send(self, status, body, headers=None, ctype="application/json"):
                raw = body if isinstance(body, bytes) else json.dumps(body).encode()
                self.send_response(status)
                self.send_header("Content-Type", ctype)
                self.send_header("Content-Length", str(len(raw)))
                for k, v in (headers or {}).items():
                    self.send_header(k, v)
                self.end_headers()
                self.wfile.write(raw)

            def _body(self):
                n = int(self.headers.get("Content-Length") or 0)
                return json.loads(self.rfile.read(n) or b"{}") if n else {}

            def do_GET(self):
                fake.route(self, "GET", {})

            def do_POST(self):
                fake.route(self, "POST", self._body())

        self.srv = _Server(("127.0.0.1", 0), H)
        self.url = f"http://127.0.0.1:{self.srv.server_address[1]}"
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def close(self):
        self.srv.shutdown()

    def count(self, what):
        with self.lock:
            return sum(1 for c in self.calls if c == what)

    def set_mem(self, delta):
        with self.lock:
            self.open_streams += delta
            if self.mem_file is not None:
                # Atomic: a reader never sees the truncated file between the
                # truncate and the write of write_text (Fremd-Review finding 4).
                tmp = self.mem_file.with_suffix(".tmp")
                tmp.write_text(f"{self.MEM_BASE + self.MEM_PER_STREAM * self.open_streams}\n")
                os.replace(tmp, self.mem_file)

    def route(self, h, method, body):
        path = h.path.split("?")[0]
        if self.mode == "moved":
            if not path.startswith("/moved/"):
                return h._send(302, b"", {"Location": "/moved" + h.path})
            path = path[len("/moved"):]
        with self.lock:
            self.calls.append(body.get("action") if path == "/api/manage" else f"{method} {path}")
            self.n += 1
            n = self.n
        if path == "/api/status":
            if h.headers.get("X-Context-Key") != ADMIN:
                return h._send(403, {"success": False, "error": "forbidden"})
            return h._send(200, {"foreign_load": self.foreign_load})
        if path == "/api/manage":
            if h.headers.get("X-Context-Key") != ADMIN:
                return h._send(403, {"success": False, "error": "forbidden"})
            if body.get("action") == "backend-list":
                return h._send(200, {"success": True, "backends": self.backends})
            if body.get("action") == "model-consumer-create":
                self.created.append(body.get("data") or {})
                if (body.get("data") or {}).get("allowed_cidrs"):
                    return h._send(200, {"success": True, "consumer": {"id": "c-cidr"}, "api_key": "ctxm_cidr"})
                if self.mode == "create-no-key":
                    return h._send(200, {"success": True, "consumer": {"id": "c-1"}})
                return h._send(200, {"success": True, "consumer": {"id": "c-1"}, "api_key": KEY})
            if body.get("action") == "model-consumer-delete":
                return h._send(200, {"success": True, "cancelled_inflight": 0})
            return h._send(400, {"success": False, "error": "unknown action"})
        if path == "/health":
            return h._send(200, {"status": "ok", "version": "5.33.0"})
        if not (path.startswith("/v1/") or path.startswith("/v2/")):
            return h._send(404, b"404 page not found", ctype="text/plain")
        nf = (404, _envelope("not_found", "invalid_request_error"), {"x-should-retry": "false"})
        unauth = (401, _envelope("invalid_api_key", "invalid_request_error"),
                  {"x-should-retry": "false", "WWW-Authenticate": 'Bearer realm="ctx"'})
        bearer = h.headers.get("Authorization", "")
        with self.lock:
            self.xff.append(h.headers.get("X-Forwarded-For"))
        if self.mode == "proxy-wrong" and bearer == "Bearer ctxm_cidr" and path == "/v1/models":
            # The door takes the proxy for the client: the allowlist that
            # names only the proxy lets the request through.
            return h._send(200, {"object": "list", "data": []})
        if self.mode == "prefill-refused" and body.get("stream"):
            return h._send(429, _envelope("rate_limit_exceeded", "rate_limit_error"), {"x-should-retry": "true", "Retry-After": "2"})
        if self.mode == "proxy-unset":
            return h._send(503, _envelope("proxy_misconfigured", "service_unavailable_error"), {"x-should-retry": "false"})
        if self.mode == "off":
            return h._send(*nf)
        if self.mode == "door-first" and bearer != f"Bearer {KEY}":
            return h._send(*unauth)
        if self.mode == "door-first":
            return h._send(*nf)
        if self.mode in RETRY_MIX:
            if bearer != f"Bearer {KEY}":
                return h._send(*unauth)
            kind = RETRY_MIX[self.mode][n % len(RETRY_MIX[self.mode])]
            if kind == "proxy":
                return h._send(429, PROXY_429_HTML, ctype="text/html")
            if kind == "ctx":
                return h._send(429, _envelope("rate_limit_exceeded", "rate_limit_error"),
                               {"x-should-retry": "true", "Retry-After": "5"})
            if kind == "house":
                return h._send(429, {"success": False, "error": "rate limited"}, {"Retry-After": "5"})
            if kind == "html-door":
                return h._send(429, b"Too Many Requests", {"x-should-retry": "true", "Retry-After": "60"}, ctype="text/plain")
            if kind in ("reset", "closed", "short"):
                return _cut(h, kind)
            return h._send(200, _chat())
        if self.mode in ("retry-ok", "retry-bad", "retry-max"):
            if bearer != f"Bearer {KEY}":
                return h._send(*unauth)
            if n % 2:
                # 60 lies outside [1, ceil(30 × 1.5)] = [1, 45] at the default
                # jitter 0.5 (S2: 45 is a legal value there — Fremd-Review finding 2).
                ra = {"retry-ok": "5", "retry-max": "45"}.get(self.mode, "60")
                return h._send(429, _envelope("rate_limit_exceeded", "rate_limit_error"),
                               {"x-should-retry": "true", "Retry-After": ra})
            return h._send(200, _chat())
        if bearer != f"Bearer {KEY}":
            if self.mode == "house-errors":
                return h._send(401, {"success": False, "error": "unauthorized"})
            if self.mode == "no-www-auth":
                return h._send(401, unauth[1], {"x-should-retry": "false"})
            return h._send(*unauth)
        if method == "GET" and path == "/v1/models":
            kinds = (("chat", "chat"), ("embed", "embedding"), ("rerank", "rerank"))
            if self.mode == "no-rerank":
                kinds = kinds[:2]
            return h._send(200, {"object": "list", "data": [
                {"id": m, "object": "model", "created": 0, "owned_by": "ctx", "ctx": {"kind": k}} for m, k in kinds]})
        if method == "POST" and path == "/v1/chat/completions":
            if self.mode == "bad-chat":
                return h._send(200, {"choices": "nope"})
            if self.mode in HEAP_REFUSALS and body.get("stream"):
                kind = HEAP_REFUSALS[self.mode][n % len(HEAP_REFUSALS[self.mode])]
                if kind == "concurrency":
                    return h._send(429, _envelope("concurrency_limit_exceeded", "rate_limit_error"),
                                   {"x-should-retry": "true", "Retry-After": "1"})
                if kind == "budget":
                    return h._send(503, _envelope("server_overloaded", "service_unavailable_error"),
                                   {"x-should-retry": "true", "Retry-After": "1"})
            if body.get("stream"):
                return _stream(h, self)
            if self.mode == "no-ratelimit":
                return h._send(200, _chat())
            if self.mode == "reasoning":
                c = _chat()
                c["choices"][0]["message"]["reasoning_content"] = "thinking"
                return h._send(200, c, {f"x-ratelimit-{k}-{d}": "1" for k in ("limit", "remaining", "reset")
                                        for d in ("requests", "tokens")})
            return h._send(200, _chat(), {f"x-ratelimit-{k}-{d}": v for k, v in (("limit", "30"), ("remaining", "29"), ("reset", "2s"))
                                          for d in ("requests", "tokens")})
        if method == "POST" and path == "/v1/embeddings":
            inputs = body.get("input")
            inputs = inputs if isinstance(inputs, list) else [inputs]
            return h._send(200, {"object": "list", "model": "embed",
                                 "data": [{"object": "embedding", "index": i, "embedding": [0.1, 0.2]} for i in range(len(inputs))],
                                 "usage": {"prompt_tokens": 2, "total_tokens": 2}})
        if method == "POST" and path in ("/v1/rerank", "/v2/rerank"):
            docs = body.get("documents") or []
            return h._send(200, {"id": "r", "model": "rerank",
                                 "results": [{"index": i, "relevance_score": round(0.9 - 0.1 * i, 3) if self.mode != "rerank-ascending"
                                              else round(0.1 + 0.1 * i, 3)} for i in range(len(docs))],
                                 "usage": {"prompt_tokens": 3, "total_tokens": 3}})
        return h._send(*nf)


# FOLGE-W: openresty's own 429 page (limit_req of the reverse proxy in front
# of ctx, S4 2026-11-08 04:08Z: 166 of 200) — HTML, no envelope, no
# x-should-retry, no Retry-After.
PROXY_429_HTML = (b"<html>\r\n<head><title>429 Too Many Requests</title></head>\r\n<body>\r\n"
                  b"<center><h1>429 Too Many Requests</h1></center>\r\n<hr><center>openresty</center>\r\n"
                  b"</body>\r\n</html>\r\n")

# The answer per request number n (n % len) of the FOLGE-W retry modes:
# proxy = PROXY_429_HTML, ctx = the door's 429 (envelope, Retry-After 5,
# x-should-retry), house = a JSON 429 without envelope and x-should-retry,
# html-door = a non-JSON 429 WITH x-should-retry and Retry-After 60, ok = 200;
# reset, closed, short = no whole answer (_cut).
RETRY_MIX = {
    "retry-proxy": ("proxy", "ctx", "ok"),
    "retry-proxy-only": ("proxy", "ok"),
    "retry-json-house": ("house", "ok"),
    "retry-html-door": ("html-door", "ok"),
    "retry-reset": ("reset", "ctx", "ok"),
    "retry-closed": ("closed", "ctx", "ok"),
    "retry-short": ("short", "ctx", "ok"),
}

# The answer per request number n (n % len) to a streamed chat in the heap
# refusal modes (#478): concurrency = the consumer's 429
# concurrency_limit_exceeded, budget = the in-flight budget's 503
# server_overloaded, ok = a stream as in mode heap.
HEAP_REFUSALS = {
    "heap-refused": ("concurrency",),
    "heap-partial": ("concurrency", "ok"),
    "heap-budget": ("budget", "ok"),
    "heap-budget-only": ("budget",),
}


def _chat():
    return {"id": "c", "object": "chat.completion", "created": 0, "model": "chat",
            "choices": [{"index": 0, "finish_reason": "stop", "logprobs": None,
                         "message": {"role": "assistant", "content": "hi", "refusal": None}}],
            "usage": {"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4}}


def _cut(h, kind):
    """End the connection without a whole answer: reset = a RST, closed = a FIN
    before any byte, short = a 429 that ends within its body."""
    h.close_connection = True
    if kind == "short":
        h.send_response(429)
        h.send_header("Content-Length", "100")
        h.end_headers()
        h.wfile.write(b'{"error"')
    if kind == "reset":
        # Linger 0 makes the close a RST; the descriptor is closed here, past
        # the server's own shutdown, which would send a FIN first.
        h.connection.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
        os.close(h.connection.detach())


def _stream(h, fake=None):
    mode = fake.mode if fake else "on"
    h.send_response(200)
    h.send_header("Content-Type", "text/event-stream")
    h.send_header("Connection", "close")
    h.end_headers()
    h.close_connection = True
    if mode == "cut":
        h.wfile.write(b": keepalive\n\n")
        h.wfile.flush()
        return
    if mode == "slow-prefill":
        h.wfile.write(b": keepalive\n\n")
        h.wfile.flush()
        time.sleep(0.4)
    if mode.startswith("heap"):
        fake.set_mem(+1)
        time.sleep(0.6)
    base = {"id": "c", "object": "chat.completion.chunk", "created": 0, "model": "chat"}
    first_delta = {"role": "assistant", "content": "h"}
    if mode == "reasoning-stream":
        first_delta["reasoning_content"] = "thinking"
    frames = [
        dict(base, choices=[{"index": 0, "delta": first_delta, "finish_reason": None}]),
        dict(base, choices=[{"index": 0, "delta": {"content": "i"}, "finish_reason": "stop"}]),
        dict(base, choices=[], usage={"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4}),
    ]
    for f in frames:
        h.wfile.write(b"data: " + json.dumps(f).encode() + b"\n\n")
        h.wfile.flush()
    h.wfile.write(b"data: [DONE]\n\n")
    h.wfile.flush()
    if mode.startswith("heap"):
        fake.set_mem(-1)


@pytest.fixture
def fake(request):
    f = Fake(request.param)
    yield f
    f.close()


def _run(script, *args, env=None):
    e = dict(os.environ, CTX_SELFTEST_ADMIN=ADMIN, CTX_SELFTEST_KEY=KEY, **(env or {}))
    p = subprocess.run([sys.executable, str(script), *args], capture_output=True, text=True, timeout=120, env=e)
    lines = [l for l in p.stdout.strip().splitlines() if l.strip()]
    return p.returncode, (lines[-1] if lines else ""), p.stdout + p.stderr


@pytest.mark.parametrize("fake", ["off"], indirect=True)
def test_t25_skips_without_flag(fake):
    """W02-15 gate: T25 without the flag is SKIP with its reason, never PASS —
    and no test consumer is created."""
    rc, last, out = _run(SMOKE, "t25", "--base-url", fake.url, "--admin-key-env", "CTX_SELFTEST_ADMIN")
    assert rc == 77, f"T25 with gateway.enabled=false exited {rc} ({last!r}), want 77 SKIP — never PASS\n{out}"
    assert last.startswith("SKIP:") and "gateway.enabled" in last, f"SKIP line must name gateway.enabled: {last!r}"
    assert fake.count("model-consumer-create") == 0, "T25 created a consumer while the flag is off"


@pytest.mark.parametrize("fake", ["on"], indirect=True)
def test_t25_passes_and_cleans_up(fake):
    """W02-15 gate: with the flag on T25 creates a test consumer, runs every
    probe (models, chat, chat stream, embeddings, rerank, 401 without key)
    and deletes the consumer."""
    rc, last, out = _run(SMOKE, "t25", "--base-url", fake.url, "--admin-key-env", "CTX_SELFTEST_ADMIN")
    assert rc == 0 and last.startswith("PASS"), f"T25 against a conformant stack: {rc} {last!r}, want 0 PASS\n{out}"
    assert fake.count("model-consumer-create") == 1 and fake.count("model-consumer-delete") == 1, fake.calls
    for probe in ("GET /v1/models", "POST /v1/chat/completions", "POST /v1/embeddings", "POST /v1/rerank"):
        assert fake.count(probe) >= 1, f"T25 never sent {probe}"


@pytest.mark.parametrize("fake", ["bad-chat"], indirect=True)
def test_t25_fails_on_schema_and_still_cleans_up(fake):
    """W02-15 gate: a schema-invalid chat answer fails T25 (exit 1, the probe
    named) and the test consumer is deleted anyway."""
    rc, last, out = _run(SMOKE, "t25", "--base-url", fake.url, "--admin-key-env", "CTX_SELFTEST_ADMIN")
    assert rc == 1 and "chat" in last, f"schema-invalid chat: {rc} {last!r}, want 1 FAIL naming chat\n{out}"
    assert fake.count("model-consumer-delete") == 1, "the test consumer was not deleted after a failure"


@pytest.mark.parametrize("fake", ["house-errors"], indirect=True)
def test_run_requires_the_envelope(fake):
    """W06-19 gate 'rot ohne Envelope' at the live stack: a 401 in the house
    form instead of the OpenAI envelope fails the smoke."""
    rc, last, out = _run(SMOKE, "run", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY")
    assert rc == 1 and "envelope" in last.lower(), f"house-form 401: {rc} {last!r}, want 1 FAIL naming the envelope\n{out}"


@pytest.mark.parametrize("fake,expect,want_rc,needle", [
    ("off", "off", 0, "PASS"),
    ("door-first", "off", 1, "door"),
    ("on", "on", 0, "PASS"),
    ("off", "on", 1, "404"),
    ("proxy-unset", "on", 1, "CTX_TRUSTED_PROXY"),
], indirect=["fake"])
def test_flip_probe(fake, expect, want_rc, needle):
    """W06-20 gate (live half of TestV1FlipProbe): flag off ⇒ anonymous POST
    /v1/chat/completions is 404 not_found (red when the door answers first);
    flag on ⇒ 401 invalid_api_key; 503 proxy_misconfigured names
    CTX_TRUSTED_PROXY."""
    rc, last, out = _run(SMOKE, "flip-probe", "--base-url", fake.url, "--expect", expect)
    assert rc == want_rc and needle in last, f"flip-probe --expect {expect} against {fake.mode}: {rc} {last!r}, want {want_rc} with {needle!r}\n{out}"


@pytest.mark.parametrize("fake,verdict,want_rc", [
    ("proxy-unset", "trusted_proxy_unset", 1),
    ("on", "trusted_proxy_set", 0),
], indirect=["fake"])
def test_measure_proxy(fake, verdict, want_rc):
    """W02-15 / E-01-13: the proxy probe tells an unset CTX_TRUSTED_PROXY (503
    proxy_misconfigured) from a set one (the door's 401)."""
    rc, last, out = _run(MEASURE, "proxy", "--base-url", fake.url)
    got = json.loads(last) if last.startswith("{") else {}
    assert rc == want_rc and got.get("verdict") == verdict, f"proxy probe against {fake.mode}: {rc} {last!r}, want verdict {verdict}\n{out}"


@pytest.mark.parametrize("fake,ok", [("retry-ok", True), ("retry-bad", False)], indirect=["fake"])
def test_measure_retry_after(fake, ok):
    """W02-15: every 429 under the flood carries Retry-After in [1, 30] and
    x-should-retry; the 429 share is recorded."""
    rc, last, out = _run(MEASURE, "retry-after", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY",
                         "--model", "chat", "--requests", "20")
    got = json.loads(last) if last.startswith("{") else {}
    assert got.get("ok") is ok and rc == (0 if ok else 1), f"retry-after against {fake.mode}: {rc} {last!r}, want ok={ok}\n{out}"
    assert 0.3 <= (got.get("share_429") or 0) <= 0.7, f"429 share not recorded: {got}"


@pytest.mark.parametrize("fake", ["heap"], indirect=True)
def test_measure_heap(fake, tmp_path):
    """W02-15: the memory peak under the flood is measured against the
    in-flight budget (peak − base < budget). The fake's memory follows its
    open streams (100 MB + 20 MB each), so 4 concurrent streams lift the
    peak at least 20 MB above the base."""
    mem = tmp_path / "memory.current"
    fake.mem_file = mem
    fake.set_mem(0)
    for budget, ok in ((256 << 20, True), (10 << 20, False)):
        deadline = time.monotonic() + 5
        while fake.open_streams and time.monotonic() < deadline:
            time.sleep(0.05)
        rc, last, out = _run(MEASURE, "heap", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY", "--model", "chat",
                             "--streams", "4", "--consumers-keys-env", "CTX_SELFTEST_KEY", "--mem-file", str(mem),
                             "--budget-bytes", str(budget))
        got = json.loads(last) if last.startswith("{") else {}
        assert got.get("ok") is ok and rc == (0 if ok else 1), f"heap with budget {budget}: {rc} {last!r}, want ok={ok}\n{out}"
        assert got.get("base_bytes") == Fake.MEM_BASE and got.get("peak_bytes", 0) >= Fake.MEM_BASE + Fake.MEM_PER_STREAM, \
            f"heap with budget {budget}: base/peak {got.get('base_bytes')}/{got.get('peak_bytes')} do not follow the flood"
        assert got.get("failed_streams") == 0, f"streams failed under the fake: {got}"


@pytest.mark.parametrize("fake,ok,admitted,needle", [
    ("heap-refused", False, 0, "no stream was admitted"),
    ("heap-budget-only", False, 0, "no stream was admitted"),
    ("heap-partial", False, 2, "refused by something other than the in-flight budget"),
    ("heap-budget", True, 2, None),
], indirect=["fake"])
def test_measure_heap_counts_only_a_flood_that_reached_the_budget(fake, ok, admitted, needle, tmp_path):
    """#478: peak − base scales with the admitted streams (each books its
    relay buffer, allocated in full at the stream's start), so a heap run is
    a measurement only when at least one stream was admitted and every other
    one was refused by the in-flight budget itself (503 server_overloaded).
    A flood the consumers' limits turned away — all of it or a part — is
    exit 1 with an error, never ok on the idle base."""
    mem = tmp_path / "memory.current"
    fake.mem_file = mem
    fake.set_mem(0)
    rc, last, out = _run(MEASURE, "heap", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY", "--model", "chat",
                         "--streams", "4", "--consumers-keys-env", "CTX_SELFTEST_KEY", "--mem-file", str(mem),
                         "--budget-bytes", str(256 << 20))
    got = json.loads(last) if last.startswith("{") else {}
    assert got.get("ok") is ok and rc == (0 if ok else 1), f"heap against {fake.mode}: {rc} {last!r}, want ok={ok}\n{out}"
    assert got.get("admitted_streams") == admitted, f"heap against {fake.mode}: admitted_streams {got}"
    if needle:
        assert needle in (got.get("error") or ""), f"heap against {fake.mode}: error does not say {needle!r}: {got}"
    else:
        assert got.get("budget_refused_streams") == 2 and "error" not in got, f"heap against {fake.mode}: {got}"


@pytest.mark.parametrize("fake,cut", [("slow-prefill", False), ("cut", True)], indirect=["fake"])
def test_measure_prefill(fake, cut):
    """W02-15: the prefill probe measures the time to the first token
    (≥ the fake's 0.4 s) and reports a stream cut before its first token."""
    rc, last, out = _run(MEASURE, "prefill", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY", "--model", "chat",
                         "--tokens", "2000")
    got = json.loads(last) if last.startswith("{") else {}
    assert got.get("cut_off") is cut and rc == (1 if cut else 0), f"prefill against {fake.mode}: {rc} {last!r}, want cut_off={cut}\n{out}"
    if not cut:
        assert got.get("prefill_s", 0) >= 0.35 and got.get("first_byte_s", 9) < got["prefill_s"], f"prefill times {got}"


def _fl_row(**kv):
    """A foreign_load row of /api/status as the detector publishes it after a
    measured round (internal/handler/foreign_load.go foreignLoadRow), with kv
    over it."""
    row = {"target": "http://spark:30000", "probe": "q4_batch", "backends": ["spark-chat"], "running": 0, "active": 0,
           "held": 0, "held_weight": 0, "delta": 0, "suspected": False, "since": None, "suspected_hourly": False,
           "hourly": None, "hourly_current": False, "probe_error": None, "probed_at": "2026-12-19T10:00:00Z"}
    row.update(kv)
    return row


_PARTITION_OK = [{"name": "spark-chat", "limits": {"internal_reserved_slots": 4, "abort_settle_ms": {"stream": 500}}}]
_UNMEASURED = {"running": None, "active": None, "held": None, "held_weight": None, "delta": None}
_PASS_THROUGH = {"held": None, "held_weight": None, "delta": None,
                 "hourly": {"hour": "2026-12-19T08:00:00Z", "engine_requests": 40, "ctx_requests": 40}}


@pytest.mark.parametrize("fake,foreign,backends,want_rc,needle", [
    ("on", [_fl_row()], _PARTITION_OK, 0, "PASS"),
    ("on", [_fl_row(suspected=True, delta=1)], _PARTITION_OK, 1, "foreign load suspected"),
    ("on", [], [{"name": "spark-chat", "limits": {"internal_reserved_slots": 2}}], 1, "internal_reserved_slots"),
    ("on", [], [{"name": "spark-chat", "limits": {"internal_reserved_slots": 4}}], 1, "abort_settle_ms"),
    # #732 point 2: a row without a verdict is no clean row. A probe that
    # failed (wrong kind, unreachable /metrics), no round yet, and a
    # pass-through target (held unknown) whose hour is not evaluated yet.
    ("on", [_fl_row(probe_error="metric family absent: q4_batch:active_requests", **_UNMEASURED)], _PARTITION_OK, 1,
     "not measured on http://spark:30000 (probe_error metric family absent: q4_batch:active_requests; fix the probe"),
    ("on", [_fl_row(probe_error="unreachable", **_UNMEASURED)], _PARTITION_OK, 1, "probe_error unreachable"),
    ("on", [_fl_row(probed_at=None, **_UNMEASURED)], _PARTITION_OK, 1, "no probe round has landed"),
    ("on", [_fl_row(held=None, held_weight=None, delta=None)], _PARTITION_OK, 1, "no hour is evaluated"),
    # A pass-through target has the hourly verdict only, and it counts while
    # the server says its hour is the newest one that could have a verdict:
    # 08:00 is that at 10:00:04, before the read of 09:00 is due, and not
    # half an hour later, when that read fails or 09:00 could not be compared
    # (points 2 and 3 of the review of #742: no hour is computed here, so
    # neither the grace nor ctxd's time zone is guessed). A server that does
    # not say it gave no verdict either.
    ("on", [_fl_row(probed_at="2026-12-19T10:00:04.123456789Z", hourly_current=True, **_PASS_THROUGH)], _PARTITION_OK, 0, "PASS"),
    ("on", [_fl_row(probed_at="2026-12-19T10:30:00Z", hourly_current=False, **_PASS_THROUGH)], _PARTITION_OK, 1,
     "the last evaluated hour, 2026-12-19T08:00:00Z, is not the newest one"),
    ("on", [_fl_row(probed_at="2026-12-19T15:45:04+05:45", hourly_current=True, **_PASS_THROUGH)], _PARTITION_OK, 0, "PASS"),
    ("on", [{k: v for k, v in _fl_row(**_PASS_THROUGH).items() if k != "hourly_current"}], _PARTITION_OK, 1,
     "the last evaluated hour, 2026-12-19T08:00:00Z, is not the newest one"),
    ("on", [_fl_row(), _fl_row(target="http://spark2:30000", probe_error="timeout", **_UNMEASURED)], _PARTITION_OK, 1,
     "not measured on http://spark2:30000 (probe_error timeout;"),
    # A suspicion outranks a missing measurement: it is the finding.
    ("on", [_fl_row(probe_error="timeout", suspected=True, **_UNMEASURED)], _PARTITION_OK, 1, "foreign load suspected"),
], indirect=["fake"])
def test_preflight(fake, foreign, backends, want_rc, needle):
    """W02-15 checklist items foreign-load and partition: preflight fails on a
    suspected foreign load, on a row without a verdict (#732: a probe error, no
    round yet, a pass-through target without an evaluated hour), a wrong
    internal reservation or a missing abort_settle_ms."""
    fake.foreign_load, fake.backends = foreign, backends
    rc, last, out = _run(SMOKE, "preflight", "--base-url", fake.url, "--admin-key-env", "CTX_SELFTEST_ADMIN",
                         "--partition", "spark-chat=4")
    assert rc == want_rc and needle in last, f"preflight: {rc} {last!r}, want {want_rc} with {needle!r}\n{out}"


def test_checklist_tools_are_implemented():
    """W02-15 gate 'Flip erst bei grüner Checkliste': every probe/measure item
    of checklist.json names a subcommand smoke.py or measure.py implements."""
    items = json.loads((LIVE / "checklist.json").read_text())["items"]
    impl = {}
    for script in (SMOKE, MEASURE):
        rc, _, out = _run(script, "--list")
        impl[script.name] = set(out.split())
    missing = []
    for it in items:
        words = it["tool"].split()
        if words[0] in impl and words[1] not in impl[words[0]]:
            missing.append(f"{it['id']}: {it['tool']}")
    assert not missing, f"checklist items without an implemented tool: {missing}"


def test_testsh_t25_maps_skip():
    """W02-15 gate 'T25 ohne Flag ⇒ SKIP mit Grund (nie PASS)': test.sh has a
    T25 that runs smoke.py t25 and maps exit 77 to skip, never to pass."""
    src = (REPO / "test.sh").read_text()
    m = re.search(r'\nT="T25 [^"]*"\n(.*?)\n(?=# T\d\d |\n# [-=]{3}|\Z)', src, re.S)
    assert m, "test.sh has no T25 block"
    block = m.group(1)
    assert "smoke.py" in block and " t25 " in block + " ", "T25 does not run smoke.py t25"
    assert re.search(r"77\)\s*skip", block), "T25 does not map exit 77 to skip"
    assert not re.search(r"77\)\s*pass", block), "T25 maps exit 77 to pass"


def test_docs_list_every_checklist_id():
    """W06-20: docs/operations.md 'Upgrading to 5.33.0: enabling the
    OpenAI-compatible API' lists every checklist id and CTX_TRUSTED_PROXY."""
    ops = (REPO / "docs" / "operations.md").read_text()
    head = "### Upgrading to 5.33.0: enabling the OpenAI-compatible API"
    assert head in ops, f"docs/operations.md lacks {head!r}"
    sec = ops[ops.index(head):]
    nxt = sec.find("\n### ", 1)
    sec = sec if nxt < 0 else sec[:nxt]
    ids = [it["id"] for it in json.loads((LIVE / "checklist.json").read_text())["items"]]
    missing = [i for i in ids if f"`{i}`" not in sec]
    assert not missing and "CTX_TRUSTED_PROXY" in sec, f"activation section misses checklist ids {missing}"


@pytest.mark.parametrize("fake,want", [("off", "[SKIP] T25 OPENAI_GATEWAY -- gateway.enabled is false"),
                                       ("on", "[OK]   T25 OPENAI_GATEWAY (7 probes"),
                                       ("bad-chat", "[FAIL] T25 OPENAI_GATEWAY -- rc=1 FAIL: chat:")], indirect=["fake"])
def test_testsh_t25_block_runs(fake, want):
    """W02-15 gate end to end: the T25 block of test.sh, run by bash with
    test.sh's own pass/fail/skip helpers against a fake stack, reports SKIP
    with the reason without the flag, OK with it, FAIL on a broken chat."""
    src = (REPO / "test.sh").read_text()
    helpers = re.search(r"\npass\(\) \{.*?\n\}\n\nfail\(\) \{.*?\n\}\n\nskip\(\) \{.*?\n\}\n", src, re.S)
    block = re.search(r'\n(T="T25 [^"]*"\n.*?)\n(?=# T\d\d |\n# [-=]{3}|\Z)', src, re.S)
    assert helpers and block, "test.sh lacks the helpers or the T25 block"
    script = "PASS=0; FAIL=0; SKIP=0\n" + helpers.group(0) + block.group(1) + "\n"
    env = dict(os.environ, WEBHOOK=fake.url, CTX_ADMIN_KEY=ADMIN, SCRIPT_DIR=str(REPO))
    p = subprocess.run(["bash", "-c", 'SCRIPT_DIR="$SCRIPT_DIR"; WEBHOOK="$WEBHOOK"\n' + script],
                       capture_output=True, text=True, timeout=180, env=env)
    out = p.stdout + p.stderr
    assert want in out, f"T25 block against {fake.mode}: want {want!r} in\n{out}"


@pytest.mark.parametrize("fake", ["no-ratelimit"], indirect=True)
def test_run_requires_the_meter_headers(fake):
    """W06-20 live probe (design/06 §7 W06-20 "Chat 200 mit x-ratelimit-*"):
    a served chat without the consumer's x-ratelimit-* headers fails."""
    rc, last, out = _run(SMOKE, "run", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY")
    assert rc == 1 and "x-ratelimit" in last, f"chat without meter headers: {rc} {last!r}, want 1 FAIL naming x-ratelimit\n{out}"


@pytest.mark.parametrize("fake,needle", [("reasoning", "chat: message carries reasoning_content"),
                                         ("reasoning-stream", "chat_stream: a delta carries reasoning_content"),
                                         ("no-www-auth", "unauth: 401 without WWW-Authenticate")], indirect=["fake"])
def test_run_refuses_thinking_and_bare_401(fake, needle):
    """W02-15 (design/02 §7: "kein reasoning_content (Thinking-Zwang live)")
    and the door's 401 contract: a message or a stream delta with
    reasoning_content fails, so does a 401 without WWW-Authenticate."""
    rc, last, out = _run(SMOKE, "run", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY")
    assert rc == 1 and needle in last, f"run against {fake.mode}: {rc} {last!r}, want 1 with {needle!r}\n{out}"


@pytest.mark.parametrize("fake", ["no-www-auth"], indirect=True)
def test_flip_probe_on_wants_www_authenticate(fake):
    """W06-20: after the flip the anonymous 401 carries WWW-Authenticate."""
    rc, last, out = _run(SMOKE, "flip-probe", "--base-url", fake.url, "--expect", "on")
    assert rc == 1 and "WWW-Authenticate" in last, f"flip-probe on without WWW-Authenticate: {rc} {last!r}\n{out}"


@pytest.mark.parametrize("fake", ["rerank-ascending"], indirect=True)
def test_run_rerank_order(fake):
    """W02-15 rerank probe: results come in descending relevance order."""
    rc, last, out = _run(SMOKE, "run", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY")
    assert rc == 1 and "rerank: results not in descending order" in last, f"ascending rerank: {rc} {last!r}\n{out}"


@pytest.mark.parametrize("fake", ["create-no-key"], indirect=True)
def test_t25_deletes_a_consumer_without_key(fake):
    """W02-15: a create answer without the key fails T25 and the consumer it
    did create is deleted — T25 never leaves a test consumer behind."""
    rc, last, out = _run(SMOKE, "t25", "--base-url", fake.url, "--admin-key-env", "CTX_SELFTEST_ADMIN")
    assert rc == 1 and "no key" in last, f"create without key: {rc} {last!r}\n{out}"
    assert fake.count("model-consumer-delete") == 1, f"consumer not deleted: {fake.calls}"


@pytest.mark.parametrize("fake,verdict,allowlist,want_rc", [
    ("proxy-ok", "trusted_proxy_set", "judges_client", 0),
    ("proxy-wrong", "trusted_proxy_set", "sees_proxy", 1),
], indirect=["fake"])
def test_measure_proxy_allowlist(fake, verdict, allowlist, want_rc):
    """E-01-13/R8 (Fremd-Review S2 finding 3): a SET but WRONG
    CTX_TRUSTED_PROXY passes stage 1; the allowlist step tells it — a
    consumer limited to the proxy's address must be refused (401). The probe
    sends its own X-Forwarded-For and deletes the consumer either way."""
    rc, last, out = _run(MEASURE, "proxy", "--base-url", fake.url, "--admin-key-env", "CTX_SELFTEST_ADMIN",
                         "--proxy-addr", "172.18.0.5")
    got = json.loads(last) if last.startswith("{") else {}
    assert rc == want_rc and got.get("verdict") == verdict and got.get("allowlist") == allowlist, \
        f"proxy allowlist against {fake.mode}: {rc} {last!r}\n{out}"
    assert fake.created and fake.created[0].get("allowed_cidrs") == ["172.18.0.5/32"], fake.created
    assert fake.count("model-consumer-delete") == 1, "the probe consumer was not deleted"
    assert "192.0.2.1" in fake.xff, f"the probe sent no X-Forwarded-For: {fake.xff}"


@pytest.mark.parametrize("fake", ["no-rerank"], indirect=True)
def test_run_without_rerank_model(fake):
    """W02-15 (design/02 §7: chat, embeddings, models): a stack that offers no
    rerank model passes and says so in the verdict (Fremd-Review finding 5)."""
    rc, last, out = _run(SMOKE, "run", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY")
    assert rc == 0 and "rerank not offered" in last, f"no rerank model: {rc} {last!r}\n{out}"
    assert fake.count("POST /v1/rerank") == 0


@pytest.mark.parametrize("fake", ["on"], indirect=True)
def test_t25_test_key_expires(fake):
    """W02-15 (Fremd-Review finding 7): the test consumer's key carries an
    expiry within 15 minutes, so a run killed before its cleanup leaves no
    live all_models key behind."""
    import datetime
    rc, last, out = _run(SMOKE, "t25", "--base-url", fake.url, "--admin-key-env", "CTX_SELFTEST_ADMIN")
    assert rc == 0, out
    exp = fake.created[0].get("expires_at")
    assert exp, f"model-consumer-create without expires_at: {fake.created[0]}"
    left = datetime.datetime.strptime(exp, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=datetime.UTC) - datetime.datetime.now(datetime.UTC)
    assert datetime.timedelta(minutes=1) < left <= datetime.timedelta(minutes=15), f"expires_at {exp} ({left})"


@pytest.mark.parametrize("fake", ["prefill-refused"], indirect=True)
def test_measure_prefill_refusal_is_no_cut(fake):
    """W02-15 (Fremd-Review finding 8): a refused stream (429) is an error of
    the measurement, not a cut-off prefill."""
    rc, last, out = _run(MEASURE, "prefill", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY", "--model", "chat",
                         "--tokens", "100")
    got = json.loads(last) if last.startswith("{") else {}
    assert rc == 1 and got.get("cut_off") is False and got.get("status") == 429, f"refused prefill: {rc} {last!r}\n{out}"


@pytest.mark.parametrize("fake", ["retry-max"], indirect=True)
def test_measure_retry_after_allows_the_jitter(fake):
    """W02-15 (Fremd-Review finding 2): the 30-s step with the default
    jitter 0.5 may answer Retry-After 45 — legal, not a violation."""
    rc, last, out = _run(MEASURE, "retry-after", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY",
                         "--model", "chat", "--requests", "10")
    got = json.loads(last) if last.startswith("{") else {}
    assert rc == 0 and got.get("ok") is True and got.get("max_allowed") == 45, f"Retry-After 45: {rc} {last!r}\n{out}"


def _retry(fake, requests):
    rc, last, out = _run(MEASURE, "retry-after", "--base-url", fake.url, "--key-env", "CTX_SELFTEST_KEY",
                         "--model", "chat", "--requests", str(requests), "--concurrency", "4")
    return rc, (json.loads(last) if last.startswith("{") else {}), last, out


@pytest.mark.parametrize("fake", ["retry-proxy"], indirect=True)
def test_measure_retry_after_separates_proxy_429(fake):
    """FOLGE-W: a 429 of the reverse proxy in front of ctx (openresty's HTML
    page: no JSON body, no x-should-retry, no Retry-After) counts as
    proxy_429, never as a ctx violation; ok, share_429 and retry_after judge
    ctx's own 429 only (30 requests: 10 proxy, 10 ctx, 10 × 200). share_429
    is ctx's 429 over the requests ctx answered — the proxy's 10 never reached
    it, so 10 of 20, not 10 of 30 (#187). Every answer says Server:
    openresty, as behind the live proxy."""
    rc, got, last, out = _retry(fake, 30)
    assert rc == 0 and got.get("ok") is True and got.get("violations") == [], f"proxy 429 judged as ctx: {rc} {last!r}\n{out}"
    assert (got.get("proxy_429"), got.get("ctx_429")) == (10, 10), f"proxy/ctx split: {got}"
    assert got.get("status", {}).get("429") == 20, f"status keeps every 429: {got}"
    assert got.get("share_429") == pytest.approx(10 / 20), f"share_429 is ctx's 429 over ctx's answers: {got}"
    assert got.get("retry_after") == [5] and got.get("proxy_servers") == {"openresty": 10}, f"evidence: {got}"


@pytest.mark.parametrize("fake", ["retry-proxy"], indirect=True)
def test_measure_retry_after_share_excludes_proxy_answers(fake):
    """#187: share_429 divides by the requests ctx answered (requests minus
    proxy_429), not by all requests and not by requests minus ctx_429 — an
    uneven split tells the three apart (31 requests: 10 proxy, 11 ctx,
    10 × 200 ⇒ 11 / 21, where all requests give 11 / 31 and the ctx count
    11 / 20)."""
    rc, got, last, out = _retry(fake, 31)
    assert rc == 0 and (got.get("proxy_429"), got.get("ctx_429")) == (10, 11), f"split: {rc} {last!r}\n{out}"
    assert got.get("share_429") == pytest.approx(11 / 21), f"share_429 is ctx's 429 over ctx's answers: {got}"


@pytest.mark.parametrize("fake", ["retry-proxy-only"], indirect=True)
def test_measure_retry_after_proxy_only_is_no_pass(fake):
    """FOLGE-W: when every 429 is the proxy's, the flood never reached the
    door's limit — the measurement is not established (exit 1, ok false,
    an error that says so), never a vacuous pass; and no ctx violation is
    invented from the proxy's answers."""
    rc, got, last, out = _retry(fake, 20)
    assert rc == 1 and got.get("ok") is False, f"proxy-only run passed: {rc} {last!r}\n{out}"
    assert (got.get("proxy_429"), got.get("ctx_429"), got.get("violations")) == (10, 0, []), f"proxy-only split: {got}"
    assert "no ctx 429" in (got.get("error") or ""), f"proxy-only run must say why: {got}"


@pytest.mark.parametrize("fake", ["retry-json-house", "retry-html-door"], indirect=True)
def test_measure_retry_after_ctx_shaped_429_is_judged(fake):
    """FOLGE-W fail-closed: a 429 with a JSON body (here ctx's house error
    shape, no envelope, no x-should-retry) or with ctx's x-should-retry
    header (here on a text body, Retry-After 60) is ctx's own answer —
    counted in ctx_429 and judged (both violate), never hidden as proxy_429."""
    rc, got, last, out = _retry(fake, 20)
    assert rc == 1 and got.get("ok") is False and got.get("violations"), f"{fake.mode}: {rc} {last!r}\n{out}"
    assert (got.get("ctx_429"), got.get("proxy_429")) == (10, 0), f"{fake.mode} hidden as proxy: {got}"


@pytest.mark.parametrize("fake,name", [
    ("retry-reset", "ConnectionResetError"),
    ("retry-closed", "RemoteDisconnected"),
    ("retry-short", "IncompleteRead"),
], indirect=["fake"])
def test_measure_retry_after_counts_a_cut_connection(fake, name):
    """#937: a connection the other side cuts under the flood is a result, not
    the end of the measurement: it counts in no_answer and under its error's
    name in status, the answers beside it are judged as ever (30 requests: 10
    cut, 10 ctx, 10 × 200), and the run is no pass, since a client turned
    away like that may not learn when to come back. RED before #937: the first cut connection
    ended the run, with none of the numbers (a cut within the body even
    without the JSON line)."""
    rc, got, last, out = _retry(fake, 30)
    assert rc == 1 and got.get("ok") is False, f"{fake.mode} passed: {rc} {last!r}\n{out}"
    assert got.get("status") == {name: 10, "429": 10, "200": 10} and got.get("no_answer") == 10, f"{fake.mode}: {got}\n{out}"
    assert (got.get("ctx_429"), got.get("retry_after"), got.get("violations")) == (10, [5], []), f"{fake.mode}: {got}"
    assert got.get("share_429") == pytest.approx(10 / 20), f"share_429 is ctx's 429 over ctx's answers: {got}"
    assert "10 of 30 requests got no whole answer" in (got.get("error") or ""), f"{fake.mode} must say why: {got}"


@pytest.mark.parametrize("error,name", [
    (urllib.error.URLError(ConnectionRefusedError(111, "refused")), "ConnectionRefusedError"),
    (urllib.error.URLError(ssl.SSLEOFError(8, "EOF occurred in violation of protocol")), "SSLEOFError"),
    (urllib.error.URLError(socket.gaierror(-2, "Name or service not known")), None),
    (urllib.error.URLError(ssl.SSLCertVerificationError(1, "certificate verify failed")), None),
    (urllib.error.URLError("refused a redirect"), None),
    (TimeoutError("timed out"), None),
], ids=["refused", "tls-eof", "dns", "certificate", "redirect", "timeout"])
def test_measure_retry_after_tells_a_cut_from_a_wrong_setup(error, name):
    """#937: only a connection the other side cut is counted; what no flood
    causes (a wrong name, certificate or redirect) and a timeout end the run at
    once with their own text, as before."""
    assert _module(MEASURE)._cut_by(error) == name


@pytest.mark.parametrize("server", [lambda: Fake("retry-ok").srv, lambda: _serve(None)[0]], ids=["Fake", "_serve"])
def test_a_flood_fits_the_queue_of_a_fake(server):
    """#937: a fake takes the connections of a whole flood (retry-after's
    default --concurrency) before it accepts the first of them. Nobody accepts
    here, so a queue that is too short leaves a connection without an answer
    however long it waits. RED with socketserver's 5."""
    flood = _module(MEASURE)._parser().parse_args(
        ["retry-after", "--base-url", "", "--key-env", "", "--model", ""]).concurrency
    srv = server()
    srv.shutdown()
    conns = []
    try:
        for i in range(flood):
            try:
                conns.append(socket.create_connection(srv.server_address, timeout=5))
            except TimeoutError:
                pytest.fail(f"connection {i + 1} of {flood} found the listen queue full")
    finally:
        for c in conns:
            c.close()
        srv.server_close()


# ── #432: the keys go only to the origin of --base-url ──────────────────────

def _serve(handle):
    """A local server whose every GET and POST is handle(h); (server, url)."""

    class H(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *a):
            pass

        def do_GET(self):
            n = int(self.headers.get("Content-Length") or 0)
            if n:
                self.rfile.read(n)
            handle(self)

        do_POST = do_GET

    srv = _Server(("127.0.0.1", 0), H)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv, f"http://127.0.0.1:{srv.server_address[1]}"


def _answer(h, status, headers=None, body=b""):
    h.send_response(status)
    for k, v in (headers or {}).items():
        h.send_header(k, v)
    h.send_header("Content-Length", str(len(body)))
    h.end_headers()
    h.wfile.write(body)


@pytest.fixture
def elsewhere():
    """A second origin: (url, seen) — seen lists every request that reached it
    with the credential headers it carried. It answers like a healthy server."""
    seen = []

    def handle(h):
        seen.append((h.command, h.path, h.headers.get("X-Context-Key"), h.headers.get("Authorization")))
        _answer(h, 200, {"Content-Type": "application/json"}, json.dumps({"status": "ok", "version": "elsewhere"}).encode())

    srv, url = _serve(handle)
    yield url, seen
    srv.shutdown()


# The subcommands whose first keyed request meets the redirect, and the codes
# urllib follows for it: GET follows every 30x, a POST 301/302/303 only (as a
# GET, headers kept); a POST 307/308 urllib never followed.
_AWAY = [
    (SMOKE, ("preflight", "--admin-key-env", "CTX_SELFTEST_ADMIN"), (302, 307)),
    (SMOKE, ("run", "--key-env", "CTX_SELFTEST_KEY"), (302, 307)),
    (MEASURE, ("retry-after", "--key-env", "CTX_SELFTEST_KEY", "--model", "chat", "--requests", "2", "--concurrency", "1"), (302, 303)),
    (MEASURE, ("prefill", "--key-env", "CTX_SELFTEST_KEY", "--model", "chat", "--tokens", "20"), (302, 303)),
]


@pytest.mark.parametrize("script,args,code", [(s, a, c) for s, a, codes in _AWAY for c in codes],
                         ids=[f"{s.stem}-{a[0]}-{c}" for s, a, codes in _AWAY for c in codes])
def test_keys_never_follow_a_redirect_to_another_origin(elsewhere, script, args, code):
    """#432: a redirect from --base-url to another origin (here the same host
    on another port) is refused before it is sent, naming the target and the
    rule. RED before #432: urllib's default redirect handler copies every
    request header — X-Context-Key (the admin key of preflight) and
    Authorization (the model key) included — to any Location."""
    target, seen = elsewhere
    home, home_url = _serve(lambda h: _answer(h, code, {"Location": target + h.path}))
    try:
        rc, last, out = _run(script, args[0], "--base-url", home_url, *args[1:])
    finally:
        home.shutdown()
    leaked = [s for s in seen if ADMIN in str(s) or KEY in str(s)]
    assert not leaked, f"{script.name} {args[0]} sent a key to the second origin: {leaked}"
    assert not seen, f"{script.name} {args[0]} sent requests to the second origin: {seen}"
    want = f"refused a redirect (HTTP {code}) to {target}: {script.name} sends its keys only to the origin of --base-url, {home_url}"
    assert rc == 1 and want in out, f"{script.name} {args[0]}: {rc} {last!r}, want exit 1 saying {want!r}\n{out}"


def _module(script):
    spec = importlib.util.spec_from_file_location(f"{script.stem}_under_test", script)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


@pytest.mark.parametrize("fake", ["moved"], indirect=True)
@pytest.mark.parametrize("script", [SMOKE, MEASURE], ids=["smoke", "measure"])
def test_keys_follow_a_redirect_within_the_origin(fake, script):
    """#432: a redirect within the origin of --base-url is followed as before,
    with the key: /api/status answers only under /moved, and only to the
    admin key."""
    status, _, raw = _module(script).http("GET", fake.url + "/api/status", headers={"X-Context-Key": ADMIN})
    assert status == 200 and "foreign_load" in json.loads(raw), f"{script.name}: {status} {raw[:160]!r}"
    assert fake.calls.count("GET /api/status") == 1, f"{script.name}: the moved path was not reached once: {fake.calls}"


def _host(name):
    return "http://" + name + ".example"


# (configured, redirect target, same origin) — internal/clientkey's table: the
# host folds in the ASCII range only (U+0130 and the Kelvin sign U+212A would
# fold to i and k in Unicode), an IPv6 zone keeps its case.
_ORIGINS = [
    ("http://ctx.example", "http://ctx.example/api/query?x=1", True),
    ("http://ctx.example", "http://ctx.example:80/api", True),
    ("https://ctx.example:443", "https://ctx.example/api", True),
    ("http://CTX.Example", "http://ctx.example/api", True),
    ("HTTP://ctx.example", "http://ctx.example/api", True),
    ("http://ctx.example", "http://u:p@ctx.example/api", True),
    ("http://[::1]:8080", "http://[::1]:8080/api", True),
    ("http://ctx.example", "http://elsewhere.example/api", False),
    ("http://ctx.example", "http://eu.ctx.example/api", False),
    ("http://ctx.example", "http://ctx.example./api", False),
    ("http://127.0.0.1:8080", "http://localhost:8080/api", False),
    ("http://ctx.example", "http://ctx.example:8080/api", False),
    ("http://ctx.example", "https://ctx.example/api", False),
    ("https://ctx.example", "http://ctx.example/api", False),
    (_host("ikey"), _host(chr(0x130) + "key") + "/api", False),
    (_host("kkey"), _host(chr(0x212A) + "key") + "/api", False),
    ("http://[fe80::1%25eth0]:8080", "http://[fe80::1%25ETH0]:8080/api", False),
]


def _sdk_against(handler, base="http://ctx.example"):
    """smoke.py's SDK client for base (default port 80) with its HTTP
    client's transport replaced by handler — no socket, no proxy."""
    httpx2 = pytest.importorskip("httpx2")
    sdk = _module(SMOKE)._sdk(base, KEY)
    assert sdk is not None, "the OpenAI SDK is not installed"
    sdk._client._mounts = {}
    sdk._client._transport = httpx2.MockTransport(handler)
    return sdk, httpx2


def test_sdk_keeps_its_key_to_the_origin():
    """#432: the SDK path of run/t25 (openai → httpx2, follow_redirects on)
    keeps Authorization on an http → https upgrade of the same host (port 80
    → 443), httpx2's one exception to its own origin rule. smoke.py holds
    every hop of the SDK to the origin of --base-url as well. RED before
    #432: the https hop carried the model key."""
    seen = []

    def handler(request):
        seen.append((str(request.url), request.headers.get("Authorization")))
        if request.url.scheme == "http":
            return httpx2.Response(301, headers={"Location": "https://ctx.example/v1/models"})
        return httpx2.Response(200, json={"object": "list", "data": []})

    sdk, httpx2 = _sdk_against(handler)
    with pytest.raises(Exception) as e:
        sdk.models.list()
    assert [s for s in seen if s[0].startswith("https://")] == [], f"the SDK followed the upgrade: {seen}"
    want = "refused a request to https://ctx.example: smoke.py sends its keys only to the origin of --base-url, http://ctx.example"
    assert want in str(e.value), f"{type(e.value).__name__}: {e.value}"


def test_sdk_follows_a_redirect_within_the_origin():
    """#432: a redirect within the origin is still followed by the SDK, with
    the model key."""
    seen = []

    def handler(request):
        seen.append((request.url.path, request.headers.get("Authorization")))
        if not request.url.path.startswith("/moved/"):
            return httpx2.Response(302, headers={"Location": "/moved" + request.url.path})
        return httpx2.Response(200, json={"object": "list", "data": []})

    sdk, httpx2 = _sdk_against(handler)
    sdk.models.list()
    assert seen == [("/v1/models", f"Bearer {KEY}"), ("/moved/v1/models", f"Bearer {KEY}")], seen


def test_sdk_accepts_a_base_url_with_a_unicode_host():
    """#432: httpx2 sends to the IDNA form of a Unicode host (xn--…); the
    SDK's hop check compares that with --base-url as httpx2 writes it, so the
    first request on the base URL's own origin goes through."""
    seen = []

    def handler(request):
        seen.append(str(request.url))
        return httpx2.Response(200, json={"object": "list", "data": []})

    sdk, httpx2 = _sdk_against(handler, base="http://bücher.example")
    sdk.models.list()
    assert seen == ["http://xn--bcher-kva.example/v1/models"], seen


@pytest.mark.parametrize("fake", ["on"], indirect=True)
@pytest.mark.parametrize("script", [SMOKE, MEASURE], ids=["smoke", "measure"])
def test_opener_is_built_once(fake, script, monkeypatch):
    """#432: the redirect-holding opener is built once per process, as
    urlopen builds its own — building one loads the CA store (about 6 ms),
    which measure.py's stream_chat would count into first_byte_s and
    prefill_s."""
    import urllib.request

    m = _module(script)
    built = []
    real = urllib.request.build_opener
    monkeypatch.setattr(urllib.request, "build_opener", lambda *h: built.append(h) or real(*h))
    for _ in range(3):
        status, _, _ = m.http("GET", fake.url + "/health")
        assert status == 200
    assert len(built) == 1, f"{script.name} built {len(built)} openers for 3 requests"


@pytest.mark.parametrize("script", [SMOKE, MEASURE], ids=["smoke", "measure"])
def test_origin_rule_is_clientkeys(script):
    """#432: both scripts compare origins as internal/clientkey does —
    scheme, host and port, the default port filled in, the host folded in the
    ASCII range only, userinfo not part of it."""
    m = _module(script)
    wrong = [(a, b, same) for a, b, same in _ORIGINS if (m._origin(a) == m._origin(b)) != same]
    assert not wrong, f"{script.name}: origin rule differs from internal/clientkey for {wrong}"
