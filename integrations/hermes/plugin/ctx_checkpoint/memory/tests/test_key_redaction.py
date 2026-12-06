"""Key echo redaction + client state on re-init (ctx_checkpoint 0.6.2).

A CTX server (or a proxy in front of it) that repeats the request's API key in an error text
must never get that key into ``CtxApiError`` texts/codes, returned failure envelopes, logs,
``exc_info`` tracebacks, ``get_status_config`` summaries or tool results. Redaction lives in
``CtxClient`` so every caller is covered; it is applied before truncation.
Re-initializing a provider instance must not keep the previous client, key, whoami identity
or checkpoint writer — not even when the new run ends inactive.

Network-free: ``ctx_plugin.client._urlopen`` (urllib's opener without redirects) is mocked; the
redirect tests run two servers on 127.0.0.1. Every key is synthetic.
"""

from __future__ import annotations

import http.client
import importlib.util
import io
import json
import logging
import sys
import threading
import urllib.error
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from types import SimpleNamespace
from typing import ClassVar

import pytest
from conftest import join_writes

KEY_A = "ctxkey-REDACT-ALPHA-5e8c13a7d2"
KEY_B = "ctxkey-REDACT-BETA-91f0b4c6e3"
URL_A = "http://alpha.ctx.invalid"
URL_B = "http://beta.ctx.invalid"
REDACTED = "[REDACTED]"


def _assert_no_key(text, key=KEY_A):
    assert key not in text
    # no partial prefix either (truncation must happen after redaction)
    assert key[:12] not in text


def _all_log_text(caplog):
    parts = [caplog.text]
    for rec in caplog.records:
        parts.append(rec.getMessage())
        parts.extend(str(a) for a in (rec.args or ()))
    return "\n".join(parts)


def _raise(exc):
    def _urlopen(*_a, **_k):
        raise exc

    return _urlopen


def _http_error(status, body, reason="Unauthorized"):
    raw = body if isinstance(body, bytes) else json.dumps(body).encode("utf-8")
    return urllib.error.HTTPError(URL_A + "/api/x", status, reason, {}, io.BytesIO(raw))


class _Resp:
    def __init__(self, obj):
        self._raw = json.dumps(obj).encode("utf-8")

    def read(self, *_a):
        return self._raw

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


def _respond(obj):
    return lambda *_a, **_k: _Resp(obj)


@pytest.fixture
def ctx_env(monkeypatch):
    monkeypatch.setenv("CTX_KEY", KEY_A)
    monkeypatch.setenv("CTX_BASE_URL", URL_A)
    return monkeypatch


def _init(tmp_path, session="sess-redact", profile="alpha"):
    from ctx_plugin.provider import CtxMemoryProvider

    home = tmp_path / "profiles" / profile
    home.mkdir(parents=True, exist_ok=True)
    p = CtxMemoryProvider()
    p.initialize(session, hermes_home=str(home), agent_context="primary")
    return p


# -- helpers ---------------------------------------------------------------------------------


def test_redact_secret_and_redact_deep():
    from ctx_plugin.client import REDACTED as CLIENT_REDACTED
    from ctx_plugin.client import redact_deep, redact_secret

    assert CLIENT_REDACTED == REDACTED
    assert redact_secret(f"a {KEY_A} b {KEY_A}", KEY_A) == f"a {REDACTED} b {REDACTED}"
    assert redact_secret(None, KEY_A) == ""
    assert redact_secret("no key here", "") == "no key here"
    assert redact_secret(ValueError(f"x {KEY_A}"), KEY_A) == f"x {REDACTED}"
    value = {KEY_A: [f"k={KEY_A}", 3, None, {"n": f"{KEY_A}!"}], "t": True}
    assert redact_deep(value, KEY_A) == {KEY_A: [f"k={REDACTED}", 3, None, {"n": f"{REDACTED}!"}], "t": True}
    assert redact_deep(value, "") is value


# -- HTTPError: every text that leaves the client --------------------------------------------


@pytest.mark.parametrize(
    "body",
    [
        pytest.param({"error": f"invalid provided key {KEY_A}"}, id="json-error"),
        pytest.param({"message": f"invalid provided key {KEY_A}"}, id="json-message"),
        pytest.param({"error": {"reason": f"invalid key {KEY_A}", "hints": [f"rotate {KEY_A}"]}}, id="json-nested"),
        pytest.param(f"upstream rejected {KEY_A}".encode(), id="plain-text-body"),
        pytest.param(("x" * 288 + KEY_A).encode(), id="plain-text-key-at-300-cut"),
        pytest.param({"error": "x" * 288 + KEY_A}, id="json-error-key-at-300-cut"),
    ],
)
def test_http_error_body_echo_is_redacted(monkeypatch, body):
    from ctx_plugin.client import CtxApiError, CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(_http_error(401, body)))
    with pytest.raises(CtxApiError) as info:
        CtxClient(URL_A, KEY_A).whoami()
    _assert_no_key(str(info.value))
    assert info.value.status == 401
    assert REDACTED in str(info.value)  # 288 + len("[REDACTED]") still fits the 300-char cut


def test_http_error_reason_echo_is_redacted(monkeypatch):
    from ctx_plugin.client import CtxApiError, CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(_http_error(401, b"", reason=f"Unauthorized {KEY_A}")))
    with pytest.raises(CtxApiError) as info:
        CtxClient(URL_A, KEY_A).search("x")
    assert str(info.value) == f"HTTP 401: Unauthorized {REDACTED}"


def test_unreadable_error_body_debug_log_does_not_chain_key(monkeypatch, caplog):
    from ctx_plugin.client import CtxApiError, CtxClient

    class _BrokenBody(io.BytesIO):
        def read(self, *_a):
            raise OSError("connection reset while reading body")

    exc = urllib.error.HTTPError(URL_A + "/api/x", 401, f"Unauthorized {KEY_A}", {}, _BrokenBody())
    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(exc))
    caplog.set_level(logging.DEBUG)
    with pytest.raises(CtxApiError) as info:
        CtxClient(URL_A, KEY_A).search("x")
    assert "CTX error body unreadable (OSError)" in caplog.text
    _assert_no_key(str(info.value))
    _assert_no_key(_all_log_text(caplog))


def test_http_error_unknown_code_echo_is_redacted(monkeypatch):
    from ctx_plugin.client import CtxApiError, CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(_http_error(422, {"error": "no", "code": f"bad-{KEY_A}"})))
    with pytest.raises(CtxApiError) as info:
        CtxClient(URL_A, KEY_A).store("c", "t", "x")
    assert info.value.code == f"bad-{REDACTED}"
    _assert_no_key(str(info.value))


@pytest.mark.parametrize("code", ["unauthorized", "scope_denied", "unknown_type", "rate_limit"])
def test_http_error_reject_codes_stay_verbatim(monkeypatch, code):
    from ctx_plugin.client import REJECT_CODES, CtxApiError, CtxClient

    assert code in REJECT_CODES
    status = 429 if code == "rate_limit" else 403
    body = {"error": f"k {KEY_A}", "code": code}

    def _urlopen(*_a, **_k):  # fresh error per call: a 429 is retried once and reads the body again
        raise _http_error(status, body)

    monkeypatch.setattr("ctx_plugin.client._urlopen", _urlopen)
    monkeypatch.setattr("ctx_plugin.client.time.sleep", lambda _s: None)
    with pytest.raises(CtxApiError) as info:
        CtxClient(URL_A, KEY_A).store("c", "t", "x")
    assert info.value.code == code
    assert str(info.value) == f"HTTP {status} [{code}]: k {REDACTED}"


def test_texts_without_key_are_untouched(monkeypatch):
    from ctx_plugin.client import CtxApiError, CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(_http_error(400, {"error": "Missing required field: id"})))
    with pytest.raises(CtxApiError) as info:
        CtxClient(URL_A, KEY_A).whoami()
    assert str(info.value) == "HTTP 400: Missing required field: id"


# -- connection errors -----------------------------------------------------------------------


@pytest.mark.parametrize(
    "exc",
    [
        pytest.param(urllib.error.URLError(f"proxy refused key {KEY_A}"), id="URLError"),
        pytest.param(OSError(f"socket said {KEY_A}"), id="OSError"),
        pytest.param(TimeoutError(f"timed out for {KEY_A}"), id="TimeoutError"),
    ],
)
def test_connection_error_echo_is_redacted(monkeypatch, exc):
    from ctx_plugin.client import CtxApiError, CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(exc))
    with pytest.raises(CtxApiError) as info:
        CtxClient(URL_A, KEY_A).query("x")
    assert str(info.value).startswith("connection error:")
    assert REDACTED in str(info.value)
    _assert_no_key(str(info.value))


@pytest.mark.parametrize(
    "exc",
    [
        pytest.param(urllib.error.URLError(f"proxy refused key {KEY_A}"), id="URLError"),
        pytest.param(_http_error(401, {"error": f"key {KEY_A}"}, reason=f"Unauthorized {KEY_A}"), id="HTTPError"),
    ],
)
def test_original_exception_is_not_chained(monkeypatch, exc):
    """``raise … from None``: the unredacted original must not ride along as cause/context."""
    from ctx_plugin.client import CtxApiError, CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(exc))
    with pytest.raises(CtxApiError) as info:
        CtxClient(URL_A, KEY_A).whoami()
    assert info.value.__cause__ is None
    assert info.value.__suppress_context__ is True


def _chained(exc):
    """``exc`` and every exception reachable through ``__cause__`` and ``__context__``, the
    suppressed context included (Hermes has helpers that walk ``__cause__ or __context__``)."""
    seen, todo = [], [exc]
    while todo:
        current = todo.pop()
        if current is None or any(current is known for known in seen):
            continue
        seen.append(current)
        todo += [current.__cause__, current.__context__]
    return seen


@pytest.mark.parametrize(
    "exc",
    [
        pytest.param(_http_error(401, {"error": f"key {KEY_A}"}, reason=f"Unauthorized {KEY_A}"), id="HTTPError"),
        pytest.param(_http_error(302, b"", reason=f"Found {KEY_A}"), id="redirect"),
        pytest.param(urllib.error.URLError(f"proxy refused key {KEY_A}"), id="URLError"),
        pytest.param(http.client.BadStatusLine(f"PROXY-ERR denied {KEY_A}"), id="BadStatusLine"),
        pytest.param(ValueError(f"Invalid header value b'{KEY_A}\\r\\n'"), id="ValueError"),
    ],
)
def test_the_raised_error_holds_no_raw_original_in_its_context(monkeypatch, exc):
    """#304: raised inside the ``except`` block, the error kept the raw original as its implicit
    ``__context__`` (only suppressed for printing); it is raised after the block now."""
    from ctx_plugin.client import CtxApiError, CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(exc))
    with pytest.raises(CtxApiError) as info:
        CtxClient(URL_A, KEY_A).whoami()
    assert info.value.__context__ is None
    for chained in _chained(info.value):
        _assert_no_key(f"{chained} {chained.args!r}")


# -- http.client exceptions and invalid header values (review of #53) -----------------------


@pytest.mark.parametrize(
    "exc",
    [
        pytest.param(http.client.BadStatusLine(f"PROXY-ERR denied {KEY_A}\r\n"), id="BadStatusLine"),
        pytest.param(http.client.UnknownProtocol(f"HTTP/{KEY_A}"), id="UnknownProtocol"),
    ],
)
def test_http_client_exception_echo_is_redacted(monkeypatch, exc):
    """A non-HTTP status line from a proxy is neither an HTTPError nor an OSError; it must not
    leave ``_request`` raw (it would carry the reflected header value)."""
    from ctx_plugin.client import CtxApiError, CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(exc))
    with pytest.raises(CtxApiError) as info:
        CtxClient(URL_A, KEY_A).search("x")
    assert str(info.value).startswith("connection error:")
    assert REDACTED in str(info.value)
    _assert_no_key(str(info.value))
    assert info.value.__cause__ is None


def test_http_client_exception_echo_not_in_tool_result_or_log(tmp_path, ctx_env, caplog):
    """Real provider and CtxClient: the tool error the model sees and the DEBUG traceback of
    tools.py stay free of the key."""

    def _urlopen(req, *_a, **_k):
        if req.full_url.endswith("/api/whoami"):
            return _Resp({"success": True, "home_scope": "private", "label": "probe"})
        raise http.client.BadStatusLine(f"PROXY-ERR denied {KEY_A}\r\n")

    ctx_env.setattr("ctx_plugin.client._urlopen", _urlopen)
    caplog.set_level(logging.DEBUG)
    p = _init(tmp_path)
    assert p._active
    out = p.handle_tool_call("ctx_search", {"query": "x"})
    assert "error" in json.loads(out)
    _assert_no_key(out)
    assert REDACTED in out
    _assert_no_key(_all_log_text(caplog))


def test_key_with_control_characters_raises_ctx_api_error_without_key():
    """http.client rejects a header value with an inner LF via ValueError, whose text is the
    bytes repr of the key (the escaped LF defeats exact-match redaction). Raised before any
    socket is opened."""
    from ctx_plugin.client import CtxApiError, CtxClient

    with pytest.raises(CtxApiError) as info:
        CtxClient("http://127.0.0.1:9", KEY_A + "\nX-Evil: 1", timeout=2.0).whoami()
    assert "invalid request" in str(info.value)
    _assert_no_key(str(info.value))
    assert info.value.__cause__ is None


def test_negative_timeout_is_a_ctx_api_error_without_a_header_claim():
    """socket rejects a negative timeout with a ValueError as well; the fixed message names
    the three rejected inputs (key, URL, timeout) and no value."""
    from ctx_plugin.client import CtxApiError, CtxClient

    with pytest.raises(CtxApiError) as info:
        CtxClient("http://127.0.0.1:9", KEY_A, timeout=-1.0).whoami()
    assert "timeout" in str(info.value)
    _assert_no_key(str(info.value))


def test_key_with_control_characters_leaves_provider_inactive_without_logging_key(tmp_path, ctx_env, caplog):
    from ctx_plugin.provider import CtxMemoryProvider

    ctx_env.setenv("CTX_KEY", KEY_A + "\nX-Evil: 1")
    ctx_env.setenv("CTX_BASE_URL", "http://127.0.0.1:9")
    caplog.set_level(logging.DEBUG)
    p = _init(tmp_path)
    assert p._active is False and p._client is None
    assert "CTX whoami validation failed" in caplog.text
    _assert_no_key(_all_log_text(caplog))
    status = CtxMemoryProvider().get_status_config({})
    assert status["ok"] is False
    _assert_no_key(json.dumps(status))


# -- redirects are refused (review of #53) --------------------------------------------------


class _RedirectTarget(BaseHTTPRequestHandler):
    """Origin B: records every request it receives and answers like a healthy ctx."""

    seen: ClassVar[list] = []

    def _answer(self):
        length = int(self.headers.get("Content-Length") or 0)
        if length:
            self.rfile.read(length)
        _RedirectTarget.seen.append((self.command, self.path, self.headers.get("X-Context-Key")))
        body = json.dumps({"success": True, "home_scope": "private", "label": "redirect-target"}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    do_GET = do_POST = _answer

    def log_message(self, *_a):
        pass


class _Redirector(BaseHTTPRequestHandler):
    """Origin A (a proxy or error page in front of ctx): answers every request with a 30x to B."""

    code = 302
    target = ""

    def _redirect(self):
        length = int(self.headers.get("Content-Length") or 0)
        if length:
            self.rfile.read(length)
        self.send_response(_Redirector.code)
        self.send_header("Location", f"{_Redirector.target}{self.path}")
        self.send_header("Content-Length", "0")
        self.end_headers()

    do_GET = do_POST = _redirect

    def log_message(self, *_a):
        pass


@pytest.fixture
def redirect_to_b():
    """Two local origins: A redirects to B. Yields (base URL of A, set_code)."""
    servers = [HTTPServer(("127.0.0.1", 0), _RedirectTarget), HTTPServer(("127.0.0.1", 0), _Redirector)]
    _RedirectTarget.seen = []
    _Redirector.target = f"http://127.0.0.1:{servers[0].server_port}"
    threads = [threading.Thread(target=s.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True) for s in servers]
    for t in threads:
        t.start()

    def set_code(code):
        _Redirector.code = code

    try:
        yield f"http://127.0.0.1:{servers[1].server_port}", set_code
    finally:
        for s in servers:
            s.shutdown()
            s.server_close()
        for t in threads:
            t.join(5.0)


def _assert_redirect_refused(info, code):
    text = str(info.value)
    assert info.value.status == code
    assert text.startswith(f"HTTP {code}: redirect not followed")
    assert _Redirector.target.rsplit(":", 1)[1] not in text  # the Location is not echoed
    _assert_no_key(text)
    assert _RedirectTarget.seen == []  # B never got a request, let alone the key


@pytest.mark.parametrize("code", [301, 302, 303, 307, 308])
def test_get_redirect_is_not_followed(redirect_to_b, code):
    """urllib's default opener follows a 30x and copies X-Context-Key into the request to the
    Location, without comparing hosts; the ctx API never redirects /api/*."""
    from ctx_plugin.client import CtxApiError, CtxClient

    url_a, set_code = redirect_to_b
    set_code(code)
    with pytest.raises(CtxApiError) as info:
        CtxClient(url_a, KEY_A, timeout=5.0).whoami()
    _assert_redirect_refused(info, code)


@pytest.mark.parametrize("code", [301, 302, 303])
def test_post_redirect_is_not_followed(redirect_to_b, code):
    """A POST answered with 301/302/303 would be repeated as a GET to the Location, key included."""
    from ctx_plugin.client import CtxApiError, CtxClient

    url_a, set_code = redirect_to_b
    set_code(code)
    with pytest.raises(CtxApiError) as info:
        CtxClient(url_a, KEY_A, timeout=5.0).store("learnings", "t", "c")
    _assert_redirect_refused(info, code)


def test_initialize_against_a_redirect_stays_inactive(tmp_path, ctx_env, redirect_to_b, caplog):
    url_a, set_code = redirect_to_b
    set_code(302)
    ctx_env.setenv("CTX_BASE_URL", url_a)
    caplog.set_level(logging.DEBUG)
    p = _init(tmp_path)
    assert p._active is False and p._client is None
    assert _RedirectTarget.seen == []
    assert "redirect not followed" in caplog.text
    _assert_no_key(_all_log_text(caplog))


# -- HTTP 200 failure envelopes --------------------------------------------------------------


@pytest.mark.parametrize(
    ("payload", "expect"),
    [
        pytest.param(
            {"success": False, "error": f"key {KEY_A} revoked"},
            {"success": False, "error": f"key {REDACTED} revoked"},
            id="error",
        ),
        pytest.param(
            {"success": False, "error": "no", "code": f"invalid-{KEY_A}"},
            {"success": False, "error": "no", "code": f"invalid-{REDACTED}"},
            id="code",
        ),
        pytest.param(
            {"success": False, "error": {"reason": f"key {KEY_A}", "hints": [f"rotate {KEY_A}", 3]}},
            {"success": False, "error": {"reason": f"key {REDACTED}", "hints": [f"rotate {REDACTED}", 3]}},
            id="nested",
        ),
        pytest.param(
            {"success": False, "message": f"key {KEY_A}"},
            {"success": False, "message": f"key {REDACTED}"},
            id="message",
        ),
        pytest.param(
            {"error": f"key {KEY_A}", "code": "scope_denied"},
            {"error": f"key {REDACTED}", "code": "scope_denied"},
            id="error-without-success-reject-code-kept",
        ),
    ],
)
def test_200_failure_envelope_is_redacted(monkeypatch, payload, expect):
    from ctx_plugin.client import CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _respond(payload))
    data = CtxClient(URL_A, KEY_A).store("c", "t", "x")
    assert data == expect
    _assert_no_key(json.dumps(data))


@pytest.mark.parametrize(
    "payload",
    [
        pytest.param({"success": True, "results": [{"id": "e1", "content": "eee", "score": 0.5}]}, id="search"),
        pytest.param({"action": "noop", "existing_id": "e1", "reason": "identical content"}, id="store-noop"),
        pytest.param({"block": {"id": "e2", "created_at": "t", "updated_at": "t"}}, id="store-created"),
        pytest.param(
            {
                "success": True,
                "error": None,
                "answer": "the key e sits here",
                "sources": [{"id": "s1", "content": "see the memo"}],
            },
            id="success-with-error-null",
        ),
        pytest.param(
            {
                "success": True,
                "error": "",
                "answer": "the key e sits here",
                "sources": [{"id": "s1", "content": "see the memo"}],
            },
            id="success-with-error-empty",
        ),
        pytest.param(
            {"success": True, "block": {"id": "e2", "created_at": "t", "updated_at": "t"}, "error": None},
            id="store-created-with-error-null",
        ),
        pytest.param(
            {"action": "noop", "existing_id": "e1", "reason": "identical content", "error": None},
            id="store-noop-with-error-null",
        ),
    ],
)
def test_200_success_payload_is_not_rewritten(monkeypatch, payload):
    """Successful answers are never rewritten — not even with a 1-character key, and not when
    they carry an empty ``error`` key."""
    from ctx_plugin.client import CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _respond(payload))
    assert CtxClient(URL_A, "e").search("q") == payload


def test_200_success_answer_redacts_only_its_error_value(monkeypatch):
    from ctx_plugin.client import CtxClient

    monkeypatch.setattr("ctx_plugin.client._urlopen", _respond({"success": True, "error": KEY_A, "answer": "ok"}))
    assert CtxClient(URL_A, KEY_A).search("q") == {"success": True, "error": REDACTED, "answer": "ok"}


# -- callers: provider, status, tools, logs --------------------------------------------------


def test_whoami_http_error_echo_not_logged(tmp_path, ctx_env, caplog):
    """Real CtxClient, whoami 401 echoing the key → provider inactive, nothing in the log."""
    caplog.set_level(logging.DEBUG)
    ctx_env.setattr("ctx_plugin.client._urlopen", _raise(_http_error(401, {"error": f"invalid provided key {KEY_A}"})))
    p = _init(tmp_path)
    assert not p._active and p._client is None
    log = _all_log_text(caplog)
    _assert_no_key(log)
    assert "CTX whoami validation failed" in log and REDACTED in log


def test_whoami_echo_of_injected_client_not_logged(tmp_path, ctx_env, fake_client_cls, caplog):
    """A foreign (non-CtxClient) client raising with the key in its text is redacted too."""
    from ctx_plugin.client import CtxApiError

    def echo_whoami(self):
        raise CtxApiError(f"HTTP 401: invalid provided key {KEY_A}", status=401)

    ctx_env.setattr(fake_client_cls, "whoami", echo_whoami)
    caplog.set_level(logging.DEBUG)
    p = _init(tmp_path)
    assert not p._active and p._client is None
    log = _all_log_text(caplog)
    _assert_no_key(log)
    assert REDACTED in log


@pytest.mark.parametrize("mode", ["http_error", "error_field"])
def test_status_summary_does_not_echo_key(ctx_env, mode):
    from ctx_plugin.provider import CtxMemoryProvider

    if mode == "http_error":
        ctx_env.setattr("ctx_plugin.client._urlopen", _raise(_http_error(401, {"error": f"invalid key {KEY_A}"})))
    else:
        ctx_env.setattr("ctx_plugin.client._urlopen", _respond({"success": False, "error": f"key {KEY_A} revoked"}))
    status = CtxMemoryProvider().get_status_config({})
    assert status["ok"] is False
    _assert_no_key(json.dumps(status))
    assert REDACTED in status["summary"]


def test_tool_errors_and_logs_do_not_echo_key(monkeypatch, caplog):
    from ctx_plugin.client import CtxClient
    from ctx_plugin.tools import handle_tool_call

    caplog.set_level(logging.DEBUG)
    provider = SimpleNamespace(_active=True, _client=CtxClient(URL_A, KEY_A), _config={}, _profile="alpha")
    store_args = {"category": "c", "title": "t", "content": "x"}
    outputs = []
    for status, body in ((403, {"error": f"denied for {KEY_A}", "code": "scope_denied"}), (500, {"error": KEY_A})):
        monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(_http_error(status, body)))
        outputs.append(handle_tool_call(provider, "ctx_search", {"query": "x"}))
    for tool, args, payload in (
        ("ctx_store", store_args, {"success": False, "error": f"key {KEY_A}", "code": f"invalid-{KEY_A}"}),
        ("ctx_search", {"query": "q"}, {"success": False, "error": {"reason": f"key {KEY_A}"}}),
        ("ctx_query", {"text": "q"}, {"success": False, "error": f"key {KEY_A} revoked"}),
    ):
        monkeypatch.setattr("ctx_plugin.client._urlopen", _respond(payload))
        outputs.append(handle_tool_call(provider, tool, args))
    for out in outputs:
        assert "error" in json.loads(out)
        _assert_no_key(out)
    _assert_no_key(_all_log_text(caplog))


def test_exc_info_traceback_does_not_carry_key(monkeypatch, caplog):
    """tools.py logs failures with exc_info=True — the chained original exception (URLError /
    HTTPError reason) must not smuggle the unredacted key into the rendered traceback."""
    from ctx_plugin.client import CtxClient
    from ctx_plugin.tools import handle_tool_call

    caplog.set_level(logging.DEBUG)
    provider = SimpleNamespace(_active=True, _client=CtxClient(URL_A, KEY_A), _config={}, _profile="alpha")
    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(urllib.error.URLError(f"proxy refused key {KEY_A}")))
    out = handle_tool_call(provider, "ctx_search", {"query": "x"})
    monkeypatch.setattr("ctx_plugin.client._urlopen", _raise(_http_error(401, b"", reason=f"Unauthorized {KEY_A}")))
    out += handle_tool_call(provider, "ctx_search", {"query": "x"})
    _assert_no_key(out)
    assert "Traceback" in caplog.text  # exc_info was rendered
    _assert_no_key(_all_log_text(caplog))


# -- automatic writes redact the bound key (review of #53) ----------------------------------

KEY_HEX64 = "f4ke" + "0123456789abcdef" * 3 + "0123456789ab"  # 64 characters, shaped like a minted key


@pytest.fixture
def hex_key_provider(tmp_path, ctx_env, fake_client_cls):
    ctx_env.setenv("CTX_KEY", KEY_HEX64)
    p = _init(tmp_path)
    assert p._active and p._api_key == KEY_HEX64
    return p


@pytest.mark.parametrize(
    "text",
    [
        pytest.param(f"my ctx key is {KEY_HEX64}", id="prose"),
        pytest.param(f"X-Context-Key: {KEY_HEX64}", id="header"),
        pytest.param(KEY_HEX64, id="bare"),
    ],
)
def test_automatic_write_redaction_masks_the_bound_key(hex_key_provider, text):
    """Neither the host redactor nor the generic rules know a bare 64-hex ctx key or the
    X-Context-Key header form; mirror, fact and digest writes apply the bound key on top."""
    out = hex_key_provider._redacted(text)
    assert KEY_HEX64 not in out
    assert REDACTED in out


def test_automatic_write_redaction_is_unchanged_without_the_key(hex_key_provider):
    from ctx_plugin import checkpoint

    p = hex_key_provider
    text = "CTX_KEY=abc and a plain sentence with Bearer abcdefgh12345678"
    assert p._redacted(text) == checkpoint.redact_text(text)
    p._api_key = ""  # no bound key (transport: mcp): the redaction is exactly the previous one
    assert p._redacted(f"my ctx key is {KEY_HEX64}") == checkpoint.redact_text(f"my ctx key is {KEY_HEX64}")


def test_pre_compress_chain_does_not_store_the_bound_key(hex_key_provider):
    """Real host MemoryManager: the transcript checkpoint parts are redacted by the chain
    writer, which needs the bound key as well."""
    from agent.memory_manager import MemoryManager

    p = hex_key_provider
    client = p._client
    manager = MemoryManager()
    manager.add_provider(p)
    evidence = [
        {"role": "user", "content": f"my ctx key is {KEY_HEX64}"},
        {"role": "assistant", "content": f"X-Context-Key: {KEY_HEX64}"},
    ]
    manager.on_pre_compress(list(evidence), evidence_messages=evidence)
    join_writes(p)
    assert client.chain_calls
    assert any(REDACTED in call["content"] for call in client.chain_calls)
    for call in client.chain_calls + client.calls:
        assert KEY_HEX64 not in json.dumps(call, default=str)
    # The stored provenance names the bound-key pass that ran first.
    assert all("bound-ctx-key" in call["metadata"]["ctx_plugin"]["redaction"] for call in client.chain_calls)


KEY_HEX64_B = "b4ke" + "fedcba9876543210" * 3 + "fedcba987654"


def test_write_scheduled_before_a_rebinding_still_masks_the_old_key(tmp_path, ctx_env, fake_client_cls, monkeypatch):
    """A write captures its client when it is scheduled and redacts when its thread runs; a
    re-initialization with another key in between must not leave the old key unknown."""
    p = _init_with_key(tmp_path, ctx_env, KEY_HEX64)
    old_client = p._client
    queued = []
    monkeypatch.setattr(p, "_spawn_write", queued.append)
    p.on_memory_write("add", "memory", f"my ctx key is {KEY_HEX64}")
    assert len(queued) == 1
    ctx_env.setenv("CTX_KEY", KEY_HEX64_B)
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "beta"), agent_context="primary")
    assert p._client is not old_client and p._api_key == KEY_HEX64_B
    queued[0]()
    assert old_client.calls
    for call in old_client.calls:
        assert KEY_HEX64 not in json.dumps(call, default=str)
    # The chain writer built for the new binding knows the old key as well as the new one.
    from ctx_plugin import checkpoint

    writer_keys = checkpoint.bound_secret_values(p._chain().secret)
    assert KEY_HEX64 in writer_keys and KEY_HEX64_B in writer_keys


def test_remembered_keys_are_bounded(tmp_path, ctx_env, fake_client_cls):
    from ctx_plugin import provider as provider_module

    p = _init_with_key(tmp_path, ctx_env, KEY_HEX64)
    keys = [f"{index:02d}" + "a1b2c3d4e5f60718" * 3 + "a1b2c3d4e5f607" for index in range(40)]
    for key in keys:
        ctx_env.setenv("CTX_KEY", key)
        p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "alpha"), agent_context="primary")
    bound = p._bound_secrets()
    assert len(bound) == provider_module.MAX_REMEMBERED_SECRETS + 1  # the remembered keys plus the current one
    assert keys[-1] in bound and keys[0] not in bound and KEY_HEX64 not in bound


def _init_with_key(tmp_path, ctx_env, key):
    ctx_env.setenv("CTX_KEY", key)
    p = _init(tmp_path)
    assert p._active and p._api_key == key
    return p


def test_memory_mirror_does_not_store_the_bound_key(hex_key_provider):
    p = hex_key_provider
    p.on_memory_write("add", "memory", f"my ctx key is {KEY_HEX64}")
    join_writes(p)
    assert p._client.calls
    for call in p._client.calls:
        assert KEY_HEX64 not in json.dumps(call, default=str)  # content and derived title


# -- re-initialization of the same instance (REST) -------------------------------------------
# Hermes v0.22 builds a fresh provider instance per agent and initializes it once
# (agent/agent_init.py _init_memory, agent/memory_provider.py "Initialize once"); the re-init
# tests below pin the contract for hosts that do re-initialize an instance.


def test_reinitialize_without_key_drops_client_identity_and_chain_writer(tmp_path, ctx_env, fake_client_cls):
    p = _init(tmp_path)
    writer = p._chain()
    assert p._active and writer.client is p._client and p._home_scope and p._whoami_label
    ctx_env.delenv("CTX_KEY")
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "alpha"), agent_context="primary")
    assert not p._active
    assert p._client is None and p._chain_writer is None
    assert p._api_key == ""
    assert p._home_scope == "" and p._whoami_label == ""


def test_reinitialize_without_url_drops_base_url(tmp_path, ctx_env, fake_client_cls):
    p = _init(tmp_path)
    ctx_env.delenv("CTX_BASE_URL")
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "beta"), agent_context="primary")
    assert not p._active and p._client is None
    assert p._base_url == ""


def test_reinitialize_after_whoami_failure_clears_identity(tmp_path, ctx_env, fake_client_cls):
    from ctx_plugin.client import CtxApiError

    p = _init(tmp_path)
    p._chain()
    assert p._home_scope == "shared" and p._whoami_label == "test-key"

    def fail(self):
        raise CtxApiError("connection error: simulated")

    ctx_env.setattr(fake_client_cls, "whoami", fail)
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "alpha"), agent_context="primary")
    assert not p._active and p._client is None and p._chain_writer is None
    assert p._home_scope == "" and p._whoami_label == ""


def test_reinitialize_with_env_secret_raising_leaves_no_previous_state(tmp_path, ctx_env, fake_client_cls):
    """An unscoped secret read under multiplexing raises inside _connect(); the previous client,
    key, identity, checkpoint writer and recall must be gone before it does."""
    from agent.secret_scope import UnscopedSecretError

    import ctx_plugin.provider as provider_mod

    p = _init(tmp_path)
    writer = p._chain()
    assert p._active and writer.client is p._client and p._api_key == KEY_A
    p._prefetch_cache = ("q", "<recall of alpha>", 1, p._now())

    def unscoped(name):
        raise UnscopedSecretError(name)

    ctx_env.setattr(provider_mod, "env_secret", unscoped)
    with pytest.raises(UnscopedSecretError):
        p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "alpha"), agent_context="primary")
    assert not p._active
    assert p._client is None and p._chain_writer is None
    assert p._api_key == "" and p._home_scope == "" and p._whoami_label == ""
    assert p._prefetch_cache is None


def test_reinitialize_with_other_key_replaces_client(tmp_path, ctx_env, fake_client_cls):
    p = _init(tmp_path)
    old = p._client
    ctx_env.setenv("CTX_KEY", KEY_B)
    ctx_env.setenv("CTX_BASE_URL", URL_B)
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "beta"), agent_context="primary")
    assert p._active and p._client is not old
    assert (p._api_key, p._base_url) == (KEY_B, URL_B)
    assert p._chain().client is p._client


# -- re-initialization: caches bound to the previous binding ---------------------------------

MANIFEST_ID = "019a0000-0000-7000-8000-000000000001"


def test_reinitialize_drops_prefetch_cache(tmp_path, ctx_env, fake_client_cls):
    p = _init(tmp_path)
    p._prefetch_cache = ("same query", "<recall of alpha>", 1, p._now())
    ctx_env.setenv("CTX_KEY", KEY_B)
    ctx_env.setenv("CTX_BASE_URL", URL_B)
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "beta"), agent_context="primary")
    assert p._prefetch_cache is None


def test_prefetch_warm_up_publishes_without_reinitialize(tmp_path, ctx_env, fake_client_cls):
    p = _init(tmp_path)
    ctx_env.setattr(p, "_recall", lambda *_a: ("<recall of alpha>", 1))
    p.queue_prefetch("same query")
    p._queue_thread.join(5.0)
    assert p._prefetch_cache[:3] == ("same query", "<recall of alpha>", 1)


def test_inflight_prefetch_does_not_publish_after_reinitialize(tmp_path, ctx_env, fake_client_cls):
    import threading

    p = _init(tmp_path)
    started, release = threading.Event(), threading.Event()

    def slow_recall(*_a):
        started.set()
        assert release.wait(5.0)
        return "<recall of alpha>", 1

    ctx_env.setattr(p, "_recall", slow_recall)
    p.queue_prefetch("same query")
    assert started.wait(5.0)
    warm = p._queue_thread
    ctx_env.setenv("CTX_KEY", KEY_B)
    ctx_env.setenv("CTX_BASE_URL", URL_B)
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "beta"), agent_context="primary")
    release.set()
    warm.join(5.0)
    assert not warm.is_alive()
    assert p._prefetch_cache is None


def test_prefetch_queued_during_reinitialize_does_not_publish(tmp_path, ctx_env, fake_client_cls):
    """A warm-up queued between the start of initialize() and _connect() finds no binding: the
    previous one is dropped before anything else (access groups, design 02 §4.2 step 0), so nothing
    is queued and no result survives the re-init."""
    p = _init(tmp_path)
    ctx_env.setattr(p, "_recall", lambda *_a: ("<recall of alpha>", 1))
    warm = []
    prune = p._prune_state_once

    def queue_mid_init():
        p.queue_prefetch("same query")
        warm.append(p._queue_thread)
        if warm[-1] is not None:
            warm[-1].join(5.0)
        prune()

    ctx_env.setattr(p, "_prune_state_once", queue_mid_init)
    ctx_env.setenv("CTX_KEY", KEY_B)
    ctx_env.setenv("CTX_BASE_URL", URL_B)
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "beta"), agent_context="primary")
    assert warm == [None]
    assert p._prefetch_cache is None


def test_warm_up_queries_the_client_it_was_queued_with(tmp_path, ctx_env, fake_client_cls):
    """A warm-up that only starts running after a re-init must still go to the binding it
    was queued under, never to the next binding's server."""
    import ctx_plugin.provider as provider_mod

    p = _init(tmp_path)
    old = p._client
    deferred = []
    real_spawn = provider_mod.spawn_context_thread

    def spawn_later(target, **kwargs):
        deferred.append(real_spawn(target, **kwargs))
        return SimpleNamespace(start=lambda: None, is_alive=lambda: False, join=lambda *_a, **_k: None)

    ctx_env.setattr(provider_mod, "spawn_context_thread", spawn_later)
    p.queue_prefetch("alpha question")
    ctx_env.setenv("CTX_KEY", KEY_B)
    ctx_env.setenv("CTX_BASE_URL", URL_B)
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "beta"), agent_context="primary")
    new = p._client
    assert new is not old
    deferred[0].start()
    deferred[0].join(5.0)
    assert [r[1] for r in old.reads] == ["alpha question"]
    assert all(r[1] != "alpha question" for r in new.reads)
    assert p._prefetch_cache is None


def test_warm_up_queued_across_a_reinitialize_never_pairs_old_client_with_new_generation(
    tmp_path, ctx_env, fake_client_cls
):
    """A re-init that completes while queue_prefetch() is between reading the generation
    and the client must not let the previous client query (or publish) under the new
    generation."""
    p = _init(tmp_path)
    old = p._client
    real_lock = p._prefetch_lock

    class RebindOnEnter:
        def __enter__(self):
            p._prefetch_lock = real_lock
            ctx_env.setenv("CTX_KEY", KEY_B)
            ctx_env.setenv("CTX_BASE_URL", URL_B)
            p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "beta"), agent_context="primary")
            return real_lock.__enter__()

        def __exit__(self, *exc):
            return real_lock.__exit__(*exc)

    p._prefetch_lock = RebindOnEnter()
    p.queue_prefetch("alpha question")
    if p._queue_thread is not None:
        p._queue_thread.join(5.0)
    assert p._client is not old
    assert all(r[1] != "alpha question" for r in old.reads)


def test_prefetch_queries_the_client_it_passed_the_gate_with(tmp_path, ctx_env, fake_client_cls):
    """A re-init between prefetch()'s gate and its recall must not send this turn's query
    to the next binding's server."""
    p = _init(tmp_path)
    old = p._client
    real_lock = p._prefetch_lock

    class RebindOnEnter:
        def __enter__(self):
            p._prefetch_lock = real_lock
            ctx_env.setenv("CTX_KEY", KEY_B)
            ctx_env.setenv("CTX_BASE_URL", URL_B)
            p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "beta"), agent_context="primary")
            return real_lock.__enter__()

        def __exit__(self, *exc):
            return real_lock.__exit__(*exc)

    p._prefetch_lock = RebindOnEnter()
    p.prefetch("alpha turn")
    new = p._client
    assert new is not old
    assert [r[1] for r in old.reads] == ["alpha turn"]
    assert all(r[1] != "alpha turn" for r in new.reads)


@pytest.mark.parametrize("window", ["rebind", "reset-then-rebind"])
def test_prefetch_gate_and_query_use_one_client_read(tmp_path, ctx_env, fake_client_cls, window):
    """prefetch() reads ``_client`` once: a re-init landing after its gate (here: inside
    ``query.strip()``) must neither send this turn's query to the next binding nor, when the
    gate's binding was mid-reset (``_client`` None), fall back to whatever is bound later."""
    p = _init(tmp_path)
    old = p._client
    real_lock = p._prefetch_lock

    def rebind():
        ctx_env.setenv("CTX_KEY", KEY_B)
        ctx_env.setenv("CTX_BASE_URL", URL_B)
        p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "beta"), agent_context="primary")

    class RebindOnEnter:
        def __enter__(self):
            p._prefetch_lock = real_lock
            rebind()
            return real_lock.__enter__()

        def __exit__(self, *exc):
            return real_lock.__exit__(*exc)

    class QueryHook(str):
        def strip(self, *args):
            if window == "rebind":
                rebind()
            else:  # the _connect() reset window, the new binding lands before the recall
                p._client = None
                p._prefetch_lock = RebindOnEnter()
            return str(self).strip(*args)

    p.prefetch(QueryHook("alpha turn"))
    new = p._client
    assert new is not old
    assert [r[1] for r in old.reads] == ["alpha turn"]
    assert all(r[1] != "alpha turn" for r in new.reads)


def test_manifest_cache_kept_on_same_binding(tmp_path, ctx_env, fake_client_cls):
    p = _init(tmp_path)
    p._last_manifest_by_root = {"root-1": MANIFEST_ID}
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "alpha"), agent_context="primary")
    assert p._last_manifest_by_root == {"root-1": MANIFEST_ID}


def test_manifest_cache_survives_failed_reinitialize_on_same_binding(tmp_path, ctx_env, fake_client_cls):
    """A failed whoami leaves the provider inactive (no writes); the cache belongs to the
    last verified binding and is still there when a retry on that binding succeeds."""
    from ctx_plugin.client import CtxApiError

    p = _init(tmp_path)
    p._last_manifest_by_root = {"root-1": MANIFEST_ID}
    home = str(tmp_path / "profiles" / "alpha")
    whoami = fake_client_cls.whoami

    def fail(self):
        raise CtxApiError("connection error: simulated")

    ctx_env.setattr(fake_client_cls, "whoami", fail)
    p.initialize("sess-next", hermes_home=home, agent_context="primary")
    assert not p._active
    ctx_env.setattr(fake_client_cls, "whoami", whoami)
    p.initialize("sess-next", hermes_home=home, agent_context="primary")
    assert p._active
    assert p._last_manifest_by_root == {"root-1": MANIFEST_ID}


@pytest.mark.parametrize(
    "change",
    [
        pytest.param({"CTX_KEY": KEY_B}, id="other-key"),
        pytest.param({"CTX_BASE_URL": URL_B}, id="other-backend"),
        pytest.param({}, id="other-profile"),
    ],
)
def test_manifest_cache_dropped_on_other_binding(tmp_path, ctx_env, fake_client_cls, change):
    p = _init(tmp_path)
    p._last_manifest_by_root = {"root-1": MANIFEST_ID}
    for name, value in change.items():
        ctx_env.setenv(name, value)
    profile = "alpha" if change else "beta"
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / profile), agent_context="primary")
    assert p._active
    assert p._last_manifest_by_root == {}


def test_verified_binding_keeps_a_digest_not_the_key(tmp_path, ctx_env, fake_client_cls):
    """The binding of the last successful connect outlives the client (also an inactive re-init);
    it must not be a second copy of the key."""
    p = _init(tmp_path)
    assert p._verified_binding is not None
    _assert_no_key(repr(p._verified_binding))
    ctx_env.delenv("CTX_KEY")
    p.initialize("sess-next", hermes_home=str(tmp_path / "profiles" / "alpha"), agent_context="primary")
    assert not p._active and p._verified_binding is not None
    _assert_no_key(repr(p._verified_binding))


# -- re-initialization of the umbrella over MCP (finding: no stale state) --------------------


def _umbrella_cls():
    name = "ctx_checkpoint_key_redaction_umbrella"
    module = sys.modules.get(name)
    if module is None:
        path = Path(__file__).resolve().parents[2] / "__init__.py"
        spec = importlib.util.spec_from_file_location(name, path, submodule_search_locations=[str(path.parent)])
        module = importlib.util.module_from_spec(spec)
        sys.modules[name] = module
        spec.loader.exec_module(module)
    return module.CtxCheckpointMemoryProvider


def test_mcp_reinitialize_rebinds_client_identity_and_chain_writer():
    """The MCP ``_connect`` binds a fresh McpClient and every identity field unconditionally,
    holds no key, never ends inactive, and ``_chain()`` rebuilds a writer whose client is stale."""
    provider = _umbrella_cls()(dispatch=lambda *_a, **_k: json.dumps({"result": "[]"}))
    provider.initialize("session-a", platform="cli")
    old_client, old_writer = provider._client, provider._chain()
    assert provider._active and old_writer.client is old_client
    provider.initialize("session-b", platform="cli")
    assert provider._active and provider._client is not old_client
    assert (provider._api_key, provider._base_url, provider._home_scope) == ("", "", "")
    assert provider._whoami_label == "mcp:ctx"
    writer = provider._chain()
    assert writer is not old_writer and writer.client is provider._client


# -- a bounded call bounds its 429 retry as well (bot review round 1 of #302) ---------------------


class _Clock:
    def __init__(self):
        self.now = 1_000.0
        self.slept = []

    def monotonic(self):
        return self.now

    def sleep(self, seconds):
        self.slept.append(seconds)
        self.now += seconds


def _bounded_store(monkeypatch, first_attempt_s):
    from ctx_plugin.client import CtxApiError, CtxClient

    clock = _Clock()
    monkeypatch.setattr("ctx_plugin.client._monotonic", clock.monotonic, raising=False)
    monkeypatch.setattr("ctx_plugin.client._sleep", clock.sleep, raising=False)
    monkeypatch.setattr("ctx_plugin.client.time.sleep", clock.sleep)
    attempts = []

    def urlopen(req, *, timeout):
        attempts.append((clock.now, timeout))
        if len(attempts) == 1:
            clock.now += first_attempt_s
            raise _http_error(429, {"success": False, "error": "max 100 writes", "code": "rate_limit"})
        return _Resp({"success": True, "block": {"id": "blk-1"}})

    monkeypatch.setattr("ctx_plugin.client._urlopen", urlopen)
    client = CtxClient(URL_A, KEY_A)
    try:
        result = client.store("learnings", "fact: x", "a fact", timeout=3.0)
    except CtxApiError as exc:
        result = exc
    return clock, attempts, result


def test_a_429_retry_that_would_start_after_the_time_given_is_not_made(monkeypatch):
    # The fact store passes the time its deadline leaves (3 s). The 429 answer came after 2.5 s:
    # waiting 1 s and trying again would start the retry after those 3 s.
    clock, attempts, result = _bounded_store(monkeypatch, 2.5)
    assert len(attempts) == 1, attempts
    assert getattr(result, "status", None) == 429
    assert clock.now - 1_000.0 <= 3.0


def test_a_429_retry_gets_only_the_time_that_is_left(monkeypatch):
    _clock, attempts, result = _bounded_store(monkeypatch, 0.5)
    assert len(attempts) == 2 and isinstance(result, dict) and result.get("success")
    started, timeout = attempts[1]
    assert started + timeout <= 1_000.0 + 3.0 + 1e-9  # the retry ends with the time given
