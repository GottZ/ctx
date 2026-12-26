"""CTX REST client — stdlib urllib, no external dependencies.

Wire shapes verified live against the production instance (2026-08-03):

- ``POST /api/query``  body: ``{"query": ..., "synthesize": bool, "include_content": bool}``
  NOTE the field is ``query``, NOT ``text`` (the server 400s on ``text``).
- ``POST /api/store``  body: ``{"category", "title", "content", "sensitivity"?, "type"?, "tags"?}``
  (``tags`` list live-verified 2026-10-20; an upsert WITHOUT tags resets them to [])
- ``POST /api/search`` body: ``{"query", "category"?, "tags"?, "types"?, "types_exclude"?, "limit"?}``
  (compact, no LLM; ``tags`` = any-of overlap ``tags && $n``; ``types_exclude`` opt-in bind parameter,
  server v5.x); with ``title`` instead of ``query`` the blocks titled exactly so, echoed as
  ``filters.title`` (server v5.103.85 on; an older one ignores the field and lists the other filters);
  with ``root_session`` and ``types: ["checkpoint"]`` only the saved blocks of that conversation, echoed as
  ``filters.root_session`` (server v5.103.89 on; an older one ignores the field and searches every conversation)
- ``POST /api/query`` also takes ``types_exclude`` (GottZ/ctx ``handler/query.go`` ``queryRequest``)
- Read rows/sources carry ``type`` and ``"untrusted": true`` for foreign-text types
  (``checkpoint``, ``tool-evidence``, ``tool-overview``, ``insight`` — docs/api.md "Untrusted framing", V-11)
- Write rejections carry a machine-readable ``"code"`` next to ``"error"``
  (``handler/errcode.go``, Gap-C6-c) → ``CtxApiError.code``
- ``GET  /api/whoami`` — key/scope validation
- ``POST /api/manage`` body: ``{"action": "get", "data": {"id": ...}}`` — full block; with the multi-id
  get (ctx C-4) ``{"action": "get", "ids": [...]}`` → ``{"success", "blocks": [block | {"id", "code",
  "error"}]}`` in the order asked

Auth: ``X-Context-Key: <key>`` (alternative ``Authorization: Bearer``).

Narrowing (access groups, design 02 §3.5 C-1): a narrowed client sends ``X-Context-Read-Scopes``
(and ``X-Context-Write-Scope``) on every call and takes a successful answer only with the echo
``X-Context-Narrowed: <read,...>;<write>``; a client without a narrowing sends neither.
"""

from __future__ import annotations

import functools
import http.client
import io
import json
import logging
import socket
import time
import types
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Callable, Mapping, Sequence
from typing import Any

from .narrowing import HEADER_NARROWED, Narrowing, key_digest

logger = logging.getLogger(__name__)


# Closed rejection vocabulary of the CTX write surfaces (GottZ/ctx
# go/internal/handler/errcode.go, rejectClass table; docs/api.md "/api/blob/*") and of per-request
# scope narrowing (design 02 §3.5 C-1, C-2).
REJECT_CODES = (
    "unauthorized",
    "invalid_body",
    "missing_fields",
    "invalid_sensitivity",
    "invalid_encoding",
    "scope_denied",
    "scope_narrowing_invalid",
    "scope_narrowing_route",
    "scope_narrowing_required",
    "size_cap",
    "unknown_type",
    "reserved_type",
    "parent_required",
    "unknown_parent",
    "reserved_category",
    "reserved_metadata",
    "provenance_protected",
    "unknown_action",
    "constraint",
    "rate_limit",
    "write_conflict",
    "internal",
)
# Codes that are retried once (transient); everything else is permanent — repeating
# the identical write yields the identical verdict. write_conflict (409, GottZ/ctx#547): the
# write met concurrent changes of the rows it needed and wrote nothing — the same write sent
# again normally goes through.
RETRYABLE_CODES = frozenset({"rate_limit", "write_conflict"})
# Metadata keys the server owns (403 reserved_metadata) — rejected client-side.
RESERVED_METADATA_KEYS = ("provenance",)
# Replacement for an API key echoed back in any error text (server body, proxy, socket).
REDACTED = "[REDACTED]"
# Redirect statuses urllib's HTTPRedirectHandler would follow; CtxClient refuses all of them.
REDIRECT_CODES = (301, 302, 303, 307, 308)
# Why CtxClient sends nothing for a base URL with user info, a query or a fragment (#311).
BASE_URL_REFUSED = (
    "CTX base URL refused before any connection: it carries user info, a query or a fragment, which the "
    "ctx API does not take; set it to the server address alone (https://host[:port]) and the key in CTX_KEY"
)
# The code of a narrowed client's error once an answer came without the right X-Context-Narrowed echo
# (a proxy dropped the narrowing headers, or ctx does not narrow). The client is off from then on.
NARROWING_LOST = "narrowing_lost"
NARROWING_LOST_TEXT = (
    "ctx narrowing lost: a successful answer did not carry the X-Context-Narrowed echo of the narrowing "
    "this client sends; the client sends nothing more"
)
# The most ids one multi-id get carries (ctx C-4; base blocks are at most 16, design 02 §3.1).
MAX_GET_IDS = 16
# Refusals of a request's narrowing itself (design 02 §3.5 C-1, C-2): they hold for every id of a
# ``get_blocks`` call alike, so the call raises them instead of listing them per id.
NARROWING_REFUSALS = frozenset(
    {"scope_denied", "scope_narrowing_invalid", "scope_narrowing_route", "scope_narrowing_required"}
)


class _RefuseRedirect(urllib.request.HTTPRedirectHandler):
    """Never follow a redirect: the 30x surfaces as ``HTTPError``.

    urllib's default handler copies every request header — ``X-Context-Key`` included — into
    the request to the ``Location``, without comparing hosts (POST 301/302/303 become a GET).
    The ctx API never redirects ``/api/*``; a redirect means the base URL is not the ctx API.
    """

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


# The most bytes of one answer's body the client reads (#566); a server or a proxy that sends more
# ends the call as an error instead of growing the process. Measured against ctx's handlers: a
# retrieval query at its 20-source clamp at most 0.26 MB, type-list 8 KB; a block from one write at
# the 1 MiB request cap, HTML-escaped on the way out (six bytes per character), 6.3 MB in a get or a
# store answer; a search at the plugin's largest limit (10) with every row carrying such a block's
# tags 59.8 MB. Only a block whose metadata was merged from more than about ten such writes (each
# adds 6 MB to its answers) reads larger.
MAX_ANSWER_BYTES = 64 * 1024 * 1024
# The size of each read of a body.
READ_CHUNK_BYTES = 64 * 1024
# The least share of the time left that one address of a host gets for its connect when the host has
# several (the last one always gets all that is left): a connect over a slow route still fits in it.
CONNECT_SHARE_MIN_S = 0.1


class _AnswerTooLarge(http.client.HTTPException):
    """The body passed :data:`MAX_ANSWER_BYTES`; nothing more of it is read."""


def _time_left(deadline: float) -> float:
    """Seconds until ``deadline`` (``time.monotonic``); ``TimeoutError`` once it has passed — the
    error a socket raises at its timeout, so every caller reads both alike."""
    left = deadline - time.monotonic()
    if left <= 0:
        raise TimeoutError("timed out")
    return left


class _DeadlineReader(io.RawIOBase):
    """The raw stream under an answer's buffer: each read waits at most until the deadline. A socket
    timeout bounds one read; set to what is left before every read, it bounds them all together."""

    def __init__(self, sock: socket.socket, deadline: float) -> None:
        super().__init__()
        self._sock = sock
        self._raw = sock.makefile("rb", buffering=0)
        self._deadline = deadline

    def readable(self) -> bool:
        return True

    def readinto(self, buffer: Any) -> int | None:
        self._sock.settimeout(_time_left(self._deadline))
        return self._raw.readinto(buffer)

    def fileno(self) -> int:
        return self._raw.fileno()

    def close(self) -> None:
        try:
            self._raw.close()
        finally:
            super().close()


class _DeadlineResponse(http.client.HTTPResponse):
    """An answer read against the request's deadline — status line, headers and body — whose whole
    body (``read()``) is read in pieces of :data:`READ_CHUNK_BYTES`, at most :data:`MAX_ANSWER_BYTES`."""

    def __init__(self, sock: socket.socket, *args: Any, deadline: float, **kwargs: Any) -> None:
        # HTTPResponse takes nothing from the socket but its reading file.
        reads = types.SimpleNamespace(makefile=lambda *_: io.BufferedReader(_DeadlineReader(sock, deadline)))
        super().__init__(reads, *args, **kwargs)

    def read(self, amt: int | None = None) -> bytes:
        if amt is not None and amt >= 0:
            return super().read(amt)
        if self.length is not None and self.length > MAX_ANSWER_BYTES:
            raise _AnswerTooLarge(f"answer larger than {MAX_ANSWER_BYTES} bytes, the most the client reads")
        parts: list[bytes] = []
        size = 0
        while chunk := super().read(READ_CHUNK_BYTES):
            size += len(chunk)
            if size > MAX_ANSWER_BYTES:
                raise _AnswerTooLarge(f"answer larger than {MAX_ANSWER_BYTES} bytes, the most the client reads")
            parts.append(chunk)
        if self.length:
            # The connection ended before the announced length: a piece read stays silent about it
            # (http.client), the whole read raised — so does this one.
            raise http.client.IncompleteRead(b"".join(parts), self.length)
        return b"".join(parts)


class _DeadlineConnection:
    """An ``http.client`` connection whose whole exchange ends within the ``timeout`` it was made with
    (#566): every address of the connect and every read of the answer wait at most for what is left of
    it, and the request goes out within what was left when the connection stood (one send call is
    bounded by the socket's timeout as a whole). ``http.client`` hands the timeout to each socket
    operation on its own, so an answer sent a byte at a time held a call for as long as it kept coming."""

    def __init__(self, *args: Any, **kwargs: Any) -> None:
        super().__init__(*args, **kwargs)
        if self.timeout < 0:
            raise ValueError("Timeout value must be non-negative")  # what socket.settimeout says
        self._deadline = time.monotonic() + self.timeout
        self._create_connection = self._connect_by_deadline
        self.response_class = functools.partial(_DeadlineResponse, deadline=self._deadline)

    def _connect_by_deadline(self, address: tuple, _timeout: Any = None, source_address: Any = None) -> socket.socket:
        """``socket.create_connection`` within the deadline (the stdlib gives every address the whole
        timeout): each address gets an equal share of what is left among the ones not tried yet, at
        least :data:`CONNECT_SHARE_MIN_S` and never more than is left, so an address that never answers
        (an IPv6 address without a route) leaves time for the ones after it, and the last one gets all
        that is left. The host name lookup is not bounded."""
        host, port = address
        errors: list[OSError] = []
        infos = socket.getaddrinfo(host, port, 0, socket.SOCK_STREAM)
        for tried, (family, kind, proto, _name, peer) in enumerate(infos):
            left = _time_left(self._deadline)
            sock = socket.socket(family, kind, proto)
            try:
                sock.settimeout(min(left, max(CONNECT_SHARE_MIN_S, left / (len(infos) - tried))))
                if source_address:
                    sock.bind(source_address)
                sock.connect(peer)
                # What follows before the answer — a TLS handshake, the request — is bounded by the
                # socket's timeout as a whole.
                sock.settimeout(_time_left(self._deadline))
                return sock
            except OSError as exc:
                sock.close()
                errors.append(exc)
            except BaseException:
                sock.close()
                raise
        if errors:
            raise errors[0]
        raise OSError("getaddrinfo returns an empty list")


class _DeadlineHTTPConnection(_DeadlineConnection, http.client.HTTPConnection):
    pass


class _DeadlineHTTPHandler(urllib.request.HTTPHandler):
    def do_open(self, http_class: Any, req: urllib.request.Request, **http_conn_args: Any) -> Any:
        return super().do_open(_DeadlineHTTPConnection, req, **http_conn_args)


_HANDLERS: list[Any] = [_RefuseRedirect, _DeadlineHTTPHandler]
if hasattr(http.client, "HTTPSConnection"):  # Python built with ssl

    class _DeadlineHTTPSConnection(_DeadlineConnection, http.client.HTTPSConnection):
        pass

    class _DeadlineHTTPSHandler(urllib.request.HTTPSHandler):
        def do_open(self, http_class: Any, req: urllib.request.Request, **http_conn_args: Any) -> Any:
            return super().do_open(_DeadlineHTTPSConnection, req, **http_conn_args)

    _HANDLERS.append(_DeadlineHTTPSHandler)

# The default opener's handlers (proxies from the environment, error processing) with the redirect
# handler replaced and the HTTP(S) handlers bounded by the request's timeout as a whole.
_OPENER = urllib.request.build_opener(*_HANDLERS)


# The wait before the one retry of a 429 (per-key write rate limit) or a 409 write_conflict.
# Clock and sleep are seams.
RATE_RETRY_WAIT_S = 1.0
_monotonic = time.monotonic
_sleep = time.sleep


def _urlopen(req: urllib.request.Request, *, timeout: float) -> Any:
    """``urllib.request.urlopen`` without following redirects (see ``_RefuseRedirect``), the whole
    exchange within ``timeout`` seconds: the connect, the request, the answer's status line and
    headers, and its body through ``read()`` — at most :data:`MAX_ANSWER_BYTES` of it (#566)."""
    return _OPENER.open(req, timeout=timeout)


def _echo_matches(resp: Any, narrowing: Narrowing) -> bool:
    """Does an answer carry exactly one ``X-Context-Narrowed`` header, equal to the echo of
    *narrowing* (``<read,...>;<write>``)? The value received is never shown anywhere."""
    values = resp.headers.get_all(HEADER_NARROWED) or []
    return len(values) == 1 and values[0].strip() == narrowing.echo()


def redact_secret(text: Any, secret: str | None) -> str:
    """``text`` with every exact occurrence of ``secret`` replaced by ``[REDACTED]``.

    Apply BEFORE any truncation, otherwise a cut could leave a key prefix behind.
    """
    out = "" if text is None else str(text)
    if secret and out:
        out = out.replace(secret, REDACTED)
    return out


def redact_deep(value: Any, secret: str | None) -> Any:
    """Recursively redact ``secret`` in every string VALUE of a JSON-like structure.

    Dict keys and non-string scalars are returned unchanged; containers are rebuilt.
    """
    if not secret:
        return value
    if isinstance(value, str):
        return value.replace(secret, REDACTED)
    if isinstance(value, dict):
        return {k: redact_deep(v, secret) for k, v in value.items()}
    if isinstance(value, list):
        return [redact_deep(v, secret) for v in value]
    return value


class CtxApiError(Exception):
    """Raised for HTTP/connection errors. Callers degrade, never crash.

    ``status`` = HTTP status (None for connection errors), ``code`` = the server's
    machine-readable rejection code (``""`` when the answer carried none), ``from_ctx`` = an error
    answer whose body is ctx's refusal envelope (``success: false``), not one of something in between.
    """

    def __init__(self, message: str, *, status: int | None = None, code: str = "", from_ctx: bool = False):
        super().__init__(message)
        self.status = status
        self.code = code or ""
        self.from_ctx = from_ctx

    @property
    def permanent(self) -> bool:
        """True for a coded rejection that must not be retried."""
        return bool(self.code) and self.code not in RETRYABLE_CODES


def response_code(data: Any) -> str:
    """Machine-readable code of a ``{"success": false, "code": ...}`` envelope, else ``""``."""
    if isinstance(data, dict):
        code = data.get("code")
        if isinstance(code, str):
            return code.strip()
    return ""


def is_failure_envelope(data: Any) -> bool:
    """Is a returned answer a failure envelope? ``success: false``, a non-empty ``error`` without
    ``success: true`` (a proxy in front of ctx may answer so; ctx does not), or no object at all.
    The client redacts such an answer as a failure (``CtxClient._request``) and the chain writer
    counts it as an error answer of the server entry (GottZ/ctx#289: one reading for both)."""
    if not isinstance(data, dict):
        return True
    success = data.get("success")
    return success is False or (success is not True and bool(data.get("error")))


def has_title(rows: Any, title: str) -> bool:
    """Whether one of a search answer's rows is titled exactly *title*."""
    return isinstance(rows, list) and any(isinstance(row, Mapping) and row.get("title") == title for row in rows)


def _echoes(data: Mapping[str, Any], field: str, value: str) -> bool:
    """Whether a search answer says it kept to *value* of a filter *field* (``filters.title``)."""
    filters = data.get("filters")
    return isinstance(filters, Mapping) and filters.get(field) == value


def refused_by_ctx(body: str) -> bool:
    """Whether an error answer's body is ctx's own: every refusal of ctx is a JSON object with
    ``success: false``; a proxy between the client and ctx answers in a form of its own."""
    try:
        parsed = json.loads(body)
    except ValueError:
        return False
    return isinstance(parsed, dict) and parsed.get("success") is False


def _parse_error_body(body: str) -> tuple:
    """(code, error-text) from an error response body; tolerant of non-JSON."""
    try:
        parsed = json.loads(body)
    except ValueError:
        return "", ""
    if not isinstance(parsed, dict):
        return "", ""
    err = parsed.get("error")
    return response_code(parsed), (str(err) if err is not None else "")


def store_action(resp: dict[str, Any]) -> str:
    """Classify a /api/store response as created/updated/noop (live-verified 2026-10-20).

    - identical content → ``{"action": "noop", "existing_id": ..., "reason": ...}``
      (tags are NOT updated on noop)
    - create/update → ``{"block": {..., "created_at", "updated_at"}}`` (no action
      field) — equal timestamps mean the block was just created.
    """
    if not isinstance(resp, dict):
        return "unknown"
    action = resp.get("action")
    if isinstance(action, str) and action:
        return action
    block = resp.get("block")
    if isinstance(block, dict):
        created, updated = block.get("created_at"), block.get("updated_at")
        if created and updated:
            return "created" if created == updated else "updated"
        return "stored"
    return "stored" if resp.get("success") else "unknown"


def _in_order(asked: Sequence[str], entries: Sequence[Any]) -> list[Mapping[str, Any]]:
    """The entries of a multi-id get, checked to answer *asked* one by one in order: one object per
    id whose ``id`` is the id asked or, for a block found by an id prefix, starts with it (ids
    compared without case). Anything else raises: a list that does not line up is never returned."""
    if len(entries) != len(asked):
        raise CtxApiError("get: the answer does not list one entry per id asked")
    out: list[Mapping[str, Any]] = []
    for wanted, entry in zip(asked, entries, strict=True):
        if not isinstance(entry, dict) or not str(entry.get("id") or "").lower().startswith(wanted.lower()):
            raise CtxApiError("get: an entry of the answer does not answer the id asked at its place")
        out.append(entry)
    return out


SESSION_TYPES = ("checkpoint",)
"""The types a search inside one conversation goes with: these and no other, or ctx refuses it."""
UNKNOWN_ROOT = "unknown"
"""The root session id a chain is saved under where Hermes names no session: it holds the turns of any conversation
without an id, so no search is narrowed to it."""
SESSION_NOTE = (
    "Not narrowed to that conversation: the rows can come from any saved conversation (the ctx server, or its tool as "
    "Hermes registered it, is older than root_session, or the conversation has no id of its own). A hit is from it "
    "only when one of its manifests lists the hit's id: checkpoint head → metadata.latest_manifest_id → "
    "metadata.source_block_ids, and the manifests before along metadata.parent_manifest_id. Without such a hit, read "
    "the listed parts before concluding it is not saved."
)
"""What an answer says whose rows are not known to be of the conversation the search named (:func:`of_session`)."""


def session_types(types: Sequence[str] | None) -> list[str]:
    """The types a search with ``root_session`` is sent with; raises for any other the caller names, in ctx's words."""
    if set(types or ()) - set(SESSION_TYPES):
        raise CtxApiError(
            'root_session searches the checkpoint blocks of one session: send it with types ["checkpoint"]',
            code="invalid_body",
        )
    return list(SESSION_TYPES)


def of_session(data: dict[str, Any], root_session: str) -> bool:
    """Whether every row of a search answer is of the conversation *root_session*: ctx says so by echoing the field
    (``filters.root_session``). A ctx before v5.103.89 ignores the field over REST and answers without the echo."""
    return bool(root_session) and _echoes(data, "root_session", root_session)


TYPES_NOTE = "Not searched: the block types in types_left_out. To search one of them, name it in types."
"""What an answer says next to the types it did not search (:func:`types_left_out`)."""


def types_left_out(data: Mapping[str, Any]) -> list[str]:
    """The types a search answer says ctx did not search on its own account (``filters.types_left_out``, GottZ/ctx#342):
    with ``search.leave_out_never_ranked`` on, those ``query`` never ranks, unless the search names types."""
    filters = data.get("filters")
    names = filters.get("types_left_out") if isinstance(filters, Mapping) else None
    return [name for name in names if isinstance(name, str)] if isinstance(names, list) else []


def store_block_id(resp: dict[str, Any]) -> str:
    if not isinstance(resp, dict):
        return ""
    block = resp.get("block")
    if isinstance(block, dict) and block.get("id"):
        return str(block["id"])
    return str(resp.get("id") or resp.get("existing_id") or "")


class CtxClient:
    """Minimal, dependency-free client for the CTX HTTP API."""

    def __init__(
        self,
        base_url: str,
        api_key: str,
        timeout: float = 10.0,
        synthesis_timeout: float = 90.0,
        narrowing: Narrowing | None = None,
        before_send: Callable[[], None] | None = None,
    ):
        """``before_send``: called before every HTTP request this client sends (each attempt, the retry
        after a 429 or a write_conflict included); whatever it raises ends the call before that request
        goes out. ``None`` (the default): no call."""
        parsed = urllib.parse.urlsplit(str(base_url or "").strip())
        if parsed.scheme not in ("http", "https") or not parsed.netloc:
            # urllib would happily open file:// or other schemes; the store is an http(s) API.
            raise ValueError("CTX base URL must be an http(s) URL with a host")
        # urllib takes user info for part of the host (a lookup of ``user:pass@host``, or the password
        # read as the port, which its error text then repeats) and puts every request path after a
        # query or fragment: such a base URL never reaches the API. Requests are refused before any
        # connection, with a text that names no part of the URL (#311). Any ``@`` after the scheme
        # counts: a ``/`` in the user info ends the host before it (``https://u:1234/pass@host``).
        self._url_refused = "@" in str(base_url).split("://", 1)[1] or bool(parsed.query or parsed.fragment)
        self._base = base_url.strip().rstrip("/")
        self._key = api_key
        self._timeout = timeout
        self._synthesis_timeout = synthesis_timeout
        # Per-request scope narrowing (access groups, design 02 §4.5): the same headers on every call,
        # fixed for the client's life, and the server's echo checked on every successful answer. Once
        # an answer lacks the right echo the client is off for good (``narrowing_lost``).
        self._narrowing = narrowing
        self._narrowing_lost = False
        self._before_send = before_send
        # The server registry's type names (``query_types``), read once per client.
        self._type_names: frozenset[str] | None = None
        # The server ignored ``title`` of a search (before v5.103.85): see :meth:`search`.
        self._no_title_field = False

    @property
    def base_url(self) -> str:
        """The base URL requests go to (no trailing slash)."""
        return self._base

    @property
    def key_digest(self) -> str:
        """The key as caches may name it (:func:`narrowing.key_digest`), never the key itself."""
        return key_digest(self._key)

    @property
    def narrowing(self) -> Narrowing | None:
        """The narrowing this client sends, ``None`` for an unnarrowed client."""
        return self._narrowing

    @property
    def narrowing_lost(self) -> bool:
        """True once an answer came without the right echo: the client sends nothing more."""
        return self._narrowing_lost

    def narrowing_lost_error(self) -> CtxApiError:
        """The error every call of a client that lost its narrowing raises, before any connection."""
        return CtxApiError(NARROWING_LOST_TEXT, code=NARROWING_LOST)

    # -- low-level -----------------------------------------------------------

    def _redact(self, text: Any) -> str:
        """Central key redaction for every text leaving this client as an error."""
        return redact_secret(text, self._key)

    def _http_failure(self, exc: urllib.error.HTTPError) -> CtxApiError:
        """The error an HTTP error answer is raised as: status, code and text redacted."""
        if exc.code in REDIRECT_CODES:
            # Not followed (``_RefuseRedirect``); the Location is not part of the message.
            return CtxApiError(
                f"HTTP {exc.code}: redirect not followed — the ctx API never redirects; check the base URL",
                status=exc.code,
            )
        body = ""
        try:
            body = exc.read(16384).decode("utf-8", "replace")
        except Exception as read_exc:
            # No exc_info: the traceback would chain the unredacted HTTPError.
            logger.debug("CTX error body unreadable (%s)", type(read_exc).__name__)
        code, err_text = _parse_error_body(body)
        # Redact the FULL texts first, truncate afterwards (no key prefix survives a cut).
        # Codes from the closed vocabulary stay verbatim (machine-readable contract).
        if code not in REJECT_CODES:
            code = self._redact(code)
        detail = self._redact(err_text) or self._redact(body)[:300] or self._redact(exc.reason)
        message = f"HTTP {exc.code}{f' [{code}]' if code else ''}: {detail[:300]}"
        return CtxApiError(message, status=exc.code, code=code, from_ctx=refused_by_ctx(body))

    def _request(
        self,
        method: str,
        path: str,
        payload: dict[str, Any] | None = None,
        timeout: float | None = None,
        *,
        unnarrowed: bool = False,
    ) -> dict[str, Any]:
        """One call. A narrowed client sends its narrowing headers (``unnarrowed``: not, for the
        unnarrowed ``whoami`` of a proof) and takes a successful answer only with the matching
        ``X-Context-Narrowed`` echo; an answer outside 2xx keeps its own error (ctx echoes a handler's
        refusal of an accepted narrowing too, the refusals of the narrowing itself not; neither is read)."""
        if self._url_refused:
            raise CtxApiError(BASE_URL_REFUSED)
        narrowing = None if unnarrowed else self._narrowing
        url = f"{self._base}{path}"
        headers = {
            "X-Context-Key": self._key,
            "Content-Type": "application/json",
            "Accept": "application/json",
        }
        if narrowing is not None:
            headers.update(narrowing.headers())
        data = json.dumps(payload).encode("utf-8") if payload is not None else None
        req = urllib.request.Request(url, data=data, headers=headers, method=method)  # noqa: S310 — http(s) only, see __init__
        t = timeout if timeout is not None else self._timeout
        # The timeout bounds the whole request — connect, request, the answer's head and body
        # (``_urlopen``, #566), the one 429 retry and the wait before it included — so a caller's
        # deadline (a checkpoint passes the time it leaves) holds for all of it.
        end = _monotonic() + t
        last_error: CtxApiError | None = None

        for attempt in (0, 1):  # one retry on 429 (per-key write rate limit) or 409 write_conflict
            failure: CtxApiError | None = None
            if self._narrowing_lost:  # before every attempt: another call of this client may have lost it
                raise self.narrowing_lost_error()
            if self._before_send is not None:
                self._before_send()  # before every attempt; what it raises leaves this request unsent
            try:
                with _urlopen(req, timeout=t) as resp:
                    if narrowing is not None and not _echo_matches(resp, narrowing):
                        # The server or a proxy on the way answered without the narrowing: whatever
                        # the body holds is discarded unread, and the client is off from now on.
                        self._narrowing_lost = True
                        raise CtxApiError(
                            f"{NARROWING_LOST_TEXT} ({method} {path})", status=resp.status, code=NARROWING_LOST
                        )
                    raw = resp.read().decode("utf-8", "replace")
                try:
                    parsed = json.loads(raw)
                except ValueError:
                    return {"success": False, "error": "invalid JSON response from CTX"}
                if not isinstance(parsed, dict):
                    return {"success": False, "error": "unexpected response shape from CTX"}
                # Failure envelopes (HTTP 200 + success:false, or a non-empty ``error``
                # without success:true) may echo the key in error texts/objects or codes:
                # redact every string VALUE there. Successful data (incl. store/noop answers
                # without a success field) is never rewritten — a short key would corrupt
                # payloads; an ``error`` value next to it is redacted on its own.
                # Closed-vocabulary codes never contain a key and stay verbatim.
                if is_failure_envelope(parsed):
                    code = parsed.get("code")
                    parsed = redact_deep(parsed, self._key)
                    if isinstance(code, str) and code in REJECT_CODES:
                        parsed["code"] = code
                elif "error" in parsed:
                    parsed["error"] = redact_deep(parsed["error"], self._key)
                return parsed
            except urllib.error.HTTPError as exc:
                failure = self._http_failure(exc)
                # Retry once only on a transient 429 (per-key write rate limit) or a
                # write_conflict (the write met concurrent writes and wrote nothing);
                # permanent rejection codes are never repeated.
                if (
                    (exc.code == 429 or failure.code == "write_conflict")
                    and not failure.permanent
                    and attempt == 0
                    and _monotonic() + RATE_RETRY_WAIT_S < end
                ):
                    _sleep(RATE_RETRY_WAIT_S)
                    t = end - _monotonic()
                    last_error = failure
                    continue
            except (urllib.error.URLError, TimeoutError, OSError, http.client.HTTPException) as exc:
                # ``http.client.HTTPException`` (e.g. ``BadStatusLine`` from a proxy's non-HTTP
                # status line, which can reflect a header value) is no OSError.
                failure = CtxApiError(f"connection error: {self._redact(exc)}")
            except ValueError:
                # http.client rejects a header value with control characters (inner CR/LF) via
                # ValueError carrying the bytes repr of the key, and non-latin-1 header or
                # non-ASCII URL text via UnicodeEncodeError (a ValueError); socket rejects a
                # negative timeout the same way. The repr escapes defeat exact-match
                # redaction, so the message is fixed and names no value.
                failure = CtxApiError(
                    "invalid request: key, URL or timeout rejected before any connection "
                    "(control or non-latin-1 characters in the key or URL, or a negative timeout)"
                )
            # Raised after the handlers, not in them: there the error would keep the original
            # HTTPError/URLError — its text and body unredacted — as its implicit ``__context__``,
            # which ``from None`` only hides from printing (#304); its content is in the message.
            if failure is not None:
                raise failure from None

        raise last_error or CtxApiError("request failed")

    # -- API -------------------------------------------------------------

    def whoami(self, timeout: float | None = None, *, unnarrowed: bool = False) -> dict[str, Any]:
        """``unnarrowed``: the same key without the narrowing headers (the unnarrowed half of a
        proof, ``narrowing.whoami_raw``; a key that requires narrowing answers ``whoami`` either way)."""
        return self._request("GET", "/api/whoami", timeout=timeout, unnarrowed=unnarrowed)

    def query(
        self,
        text: str,
        *,
        synthesize: bool = False,
        include_content: bool = True,
        types_exclude: list[str] | None = None,
        timeout: float | None = None,
    ) -> dict[str, Any]:
        """``timeout``: the call's bound (the recall passes what Hermes' wait for the prefetch leaves);
        default ``synthesis_timeout`` for a synthesis, else the client's timeout."""
        payload: dict[str, Any] = {"query": text, "synthesize": synthesize}
        if include_content:
            payload["include_content"] = True
        if types_exclude:
            payload["types_exclude"] = list(types_exclude)
        if timeout is None and synthesize:
            timeout = self._synthesis_timeout
        return self._request("POST", "/api/query", payload, timeout=timeout)

    def query_types(self, text: str, types: list[str], *, limit: int, timeout: float | None = None) -> dict[str, Any]:
        """Retrieval-only ``/api/query`` that sees only blocks of ``types`` (GottZ/ctx#289): the REST query
        takes no positive type filter, so the other type names of the server's registry (``type-list``,
        read once per client) go into ``types_exclude`` — what the MCP query tool does with its ``types``.
        A type the registry does not list answers no sources, without a query."""
        end = _monotonic() + timeout if timeout is not None else None
        if self._type_names is None:
            listing = self._request("POST", "/api/manage", {"action": "type-list"}, timeout=timeout)
            rows = listing.get("types") if isinstance(listing, dict) else None
            if not isinstance(rows, list):
                raise CtxApiError("type-list returned no types")
            self._type_names = frozenset(str(r.get("name")) for r in rows if isinstance(r, dict) and r.get("name"))
        if not set(types) <= self._type_names:
            return {"success": True, "answer": "", "sources": []}
        payload: dict[str, Any] = {
            "query": text,
            "synthesize": False,
            "include_content": True,
            "limit": int(limit),
            "types_exclude": sorted(self._type_names - set(types)),
        }
        left = None if end is None else end - _monotonic()
        if left is not None and left <= 0:
            raise CtxApiError("query: no time left after the type list", code="timeout")
        return self._request("POST", "/api/query", payload, timeout=left)

    def search(
        self,
        text: str,
        *,
        category: str | None = None,
        types_exclude: list[str] | None = None,
        tags: list[str] | None = None,
        types: list[str] | None = None,
        limit: int | None = None,
        timeout: float | None = None,
        exact_title: bool = False,
        root_session: str | None = None,
    ) -> dict[str, Any]:
        """``root_session``: only the saved blocks of the conversation with this root session id, as it stands in
        ``metadata.root_session_id`` (GottZ/ctx#343), with the types ctx wants there (:func:`session_types`).
        Only :func:`of_session` tells whether the answer kept to it: a ctx before v5.103.89 ignores the field and
        answers from every conversation, and :data:`UNKNOWN_ROOT` is not sent.

        ``exact_title``: *text* is a block's title, and only the blocks titled exactly so are wanted
        (GottZ/ctx#343). It goes out as ``title``, and the answer counts only with ctx's echo of it
        (``filters.title``). A ctx before v5.103.85 answers the listing of the other filters without that
        echo: the title is then searched as text, within the same *timeout*, and rows of other titles can
        come along. That a server lacks the field is kept until such a search finds no block of the title,
        so a server updated meanwhile gets the field again."""
        payload: dict[str, Any] = {}
        if category:
            payload["category"] = category
        if tags:
            payload["tags"] = list(tags)
        if root_session:
            types = session_types(types)
        if types:
            payload["types"] = list(types)
        if types_exclude:
            payload["types_exclude"] = list(types_exclude)
        if limit:
            payload["limit"] = int(limit)
        if root_session:
            if root_session != UNKNOWN_ROOT:
                payload["root_session"] = root_session
            return self._with_rows(self._request("POST", "/api/search", {"query": text, **payload}, timeout=timeout))
        if not exact_title:
            return self._request("POST", "/api/search", {"query": text, **payload}, timeout=timeout)
        end = _monotonic() + (timeout if timeout is not None else self._timeout)
        remembered = self._no_title_field
        if not remembered:
            data = self._with_rows(self._request("POST", "/api/search", {"title": text, **payload}, timeout=timeout))
            if is_failure_envelope(data) or _echoes(data, "title", text):
                return data
            self._no_title_field = True
            timeout = end - _monotonic()
            if timeout <= 0:
                raise CtxApiError("connection error: timed out")  # what the bound ends a call with
        data = self._with_rows(self._request("POST", "/api/search", {"query": text, **payload}, timeout=timeout))
        if remembered and not is_failure_envelope(data) and not has_title(data["results"], text):
            self._no_title_field = False
        return data

    @staticmethod
    def _with_rows(data: dict[str, Any]) -> dict[str, Any]:
        """A search answer that lists rows, or a failure envelope. ctx names ``results`` in every answer (null without
        a row). One without a list of rows there comes from something in front of ctx, and is no word on whether there
        is a block of the title that was asked for."""
        if not is_failure_envelope(data):
            rows = data.get("results", "")
            if not isinstance(rows, list | None) or not all(isinstance(row, dict) for row in rows or ()):
                raise CtxApiError("search: the answer lists no results")
        return data

    def store(
        self,
        category: str,
        title: str,
        content: str,
        sensitivity: str | None = None,
        tags: list[str] | None = None,
        *,
        type: str | None = None,
        parent_id: str | None = None,
        metadata: dict[str, Any] | None = None,
        timeout: float | None = None,
    ) -> dict[str, Any]:
        if metadata:
            for key in RESERVED_METADATA_KEYS:
                if key in metadata:
                    raise CtxApiError(
                        f"metadata key '{key}' is server-owned (rejected client-side)",
                        status=None,
                        code="reserved_metadata",
                    )
        payload: dict[str, Any] = {"category": category, "title": title, "content": content}
        if sensitivity:
            payload["sensitivity"] = sensitivity
        if tags is not None:
            payload["tags"] = list(tags)
        if type:
            payload["type"] = type
        if parent_id:
            payload["parent_id"] = parent_id
        if metadata:
            payload["metadata"] = dict(metadata)
        return self._request("POST", "/api/store", payload, timeout=timeout)

    def get_block(
        self, block_id: str, timeout: float | None = None, fields: Sequence[str] | None = None
    ) -> dict[str, Any]:
        """The block; with ``fields`` only these keys of it (and its id; a ctx before v5.71.0 answers it whole)."""
        # Live-verified v4.x contract (2026-08-13): /api/manage expects "id" at
        # top level; the nested data.id form is rejected with
        # "Missing required field: id". Fall back for older server versions — within the one bound
        # of the call (#566): the second form gets what the first left.
        end = _monotonic() + (timeout if timeout is not None else self._timeout)
        payload: dict[str, Any] = {"action": "get", "id": block_id}
        if fields:
            payload["fields"] = list(fields)
        try:
            return self._request("POST", "/api/manage", payload, timeout=timeout)
        except CtxApiError as exc:
            if "Missing required field: id" not in str(exc):
                raise
        left = end - _monotonic()
        if left <= 0:
            raise CtxApiError("connection error: timed out")  # what the bound ends a call with
        return self._request("POST", "/api/manage", {"action": "get", "data": {"id": block_id}}, timeout=left)

    def get_blocks(self, ids: Sequence[str], timeout: float | None = None) -> list[Mapping[str, Any]]:
        """The blocks *ids* (1 to 16), in order, with one ``get`` carrying ``ids`` (ctx with the
        multi-id get); against a server that answers that with 400, one ``get`` per id within the
        same bound. A block that cannot be had is an entry with ``error`` (and ``code``), never an
        exception for the whole call; a transient failure raises, and so does an answer that does
        not list one entry per id in the order asked — never a partial list. No ids: no request;
        more than 16: ``ValueError`` before any request."""
        asked = [str(block_id) for block_id in ids]
        if not asked:
            return []
        if len(asked) > MAX_GET_IDS or not all(block_id.strip() for block_id in asked):
            raise ValueError(f"get_blocks takes 1 to {MAX_GET_IDS} ids, none of them empty")
        end = _monotonic() + (timeout if timeout is not None else self._timeout)
        try:
            answer = self._request("POST", "/api/manage", {"action": "get", "ids": asked}, timeout=timeout)
        except CtxApiError as exc:
            if exc.status != 400 or exc.code in NARROWING_REFUSALS:
                raise
            # ctx without the multi-id get reads no ``id`` and refuses the call with 400.
            return _in_order(asked, [self._get_one_entry(block_id, end) for block_id in asked])
        listed = answer.get("blocks") if isinstance(answer, dict) else None
        if is_failure_envelope(answer) or not isinstance(listed, list):
            code = response_code(answer)
            if code not in REJECT_CODES:
                code = self._redact(code)  # an answer with success: true is not redacted by _request
            raise CtxApiError(f"get: the answer lists no blocks{f' [{code}]' if code else ''}", code=code)
        # An entry for a block ctx cannot give is a failure of its own: its texts are redacted like a
        # failure envelope's (the single-get fallback gets that from ``_request``); blocks stay as read.
        return [redact_deep(entry, self._key) if "error" in entry else entry for entry in _in_order(asked, listed)]

    def _get_one_entry(self, block_id: str, end: float) -> Mapping[str, Any]:
        """One id of :meth:`get_blocks` against ctx without the multi-id get, within the call's bound:
        the block, or an entry with ``id``, ``code`` and ``error`` for an id ctx cannot give (not
        found, out of reach, a malformed id: 200 without the block or 400)."""
        left = end - _monotonic()
        if left <= 0:
            raise CtxApiError("connection error: timed out")  # what the bound ends a call with
        try:
            answer = self._request("POST", "/api/manage", {"action": "get", "id": block_id}, timeout=left)
        except CtxApiError as exc:
            if exc.status != 400 or exc.code in NARROWING_REFUSALS:
                raise
            return {"id": block_id, "code": exc.code or "invalid_id", "error": str(exc)}
        block = answer.get("block") if isinstance(answer, dict) else None
        if not is_failure_envelope(answer) and isinstance(block, dict):
            return block
        if is_failure_envelope(answer) and isinstance(answer, dict):
            return {
                "id": block_id,
                "code": response_code(answer) or "not_found",
                "error": str(answer.get("error") or "block not found")[:300],
            }
        raise CtxApiError("get: the answer carries no block")
