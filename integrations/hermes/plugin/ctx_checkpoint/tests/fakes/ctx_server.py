"""A local ctx server with the semantics of per-request narrowing (design 02 §3.5 C-1 to C-4) as the
ctx server builds them, stdlib only: one thread, ``127.0.0.1``, port 0.

Aligned with the Go server of axis 02 (branch ``feat/access-binding-server``, ``788319cd``); the place in
``go/internal/handler/`` each rule follows is named next to it (``go:<file>:<line>``). What the fake does
not model: OAuth bearer keys and the key's reduction to hex characters (keys here are any string), the
quota and busy answers of ``/api/query``, ``fields`` and the content window of ``get``, the actions the
plugin does not send (answered ``400 Unknown action``), unknown and escaped paths. Of the audit trail it
keeps the ``api_key`` rows with the request id (``X-Request-ID`` as ctx keeps it) and serves them on
``GET /api/audit``.

Keys carry tenant (slug), home, ``allowed_scopes``, tenant grants, ``write_scopes``,
``scope_narrowing``, label, role, admin and ``confirm_writes``. Narrowing headers follow C-1
(subset rule, write scope rules, closed route list, ``get``/``type-list`` only on ``/api/manage``),
C-2 (``required`` keys refuse every unnarrowed request but ``whoami``), C-3 (``keyset-provision``)
and C-4 (``get`` with ``ids``). Every request is counted per route and header set. Faults are
switches on the server object: echo missing or wrong, latency per route, 429 per route, a server
without C-1 (headers ignored, ``whoami`` without the new fields) and without C-4 (``ids`` ignored).

Answer forms: ``/api/query`` ``{"success", "answer", "sources"}``, ``/api/search`` ``{"success",
"results", "filters"}``, ``/api/store`` ``{"success", "block"}``, ``/api/manage`` ``get`` ``{"action": "get",
"success": true, "block": {...}, "graph_visible": ...}`` (a miss: 200 ``{"success": false, "error":
"Block not found"}``) and with ``ids`` ``{"action": "get", "success": true, "blocks": [block | {"id",
"code", "error"[, "matches"]}]}``. Refusals of ctx's write surfaces and of the narrowing carry a ``code``;
the actions of ``/api/manage`` keep their envelope without one (go:errcode.go:17-27).
"""

from __future__ import annotations

import hashlib
import json
import re
import secrets
import threading
import time
import urllib.parse
import uuid
from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

HEADER_READ = "X-Context-Read-Scopes"
HEADER_WRITE = "X-Context-Write-Scope"
HEADER_NARROWED = "X-Context-Narrowed"
# C-1: the closed list of routes a narrowed request may take (go:narrowing.go:158-163).
NARROWED_ROUTES = frozenset(
    {
        ("POST", "/api/query"),
        ("POST", "/api/search"),
        ("POST", "/api/store"),
        ("GET", "/api/whoami"),
        ("POST", "/api/manage"),
    }
)
NARROWED_ACTIONS = frozenset({"get", "type-list"})
# The actions of /api/manage the fake answers; ctx knows more, the plugin sends no other.
MANAGE_ACTIONS = frozenset({"get", "type-list", "keyset-provision", "api-key-list", "api-key-update"})
MAX_READ_SCOPES = 8
MAX_IDS = 16
MIN_ID_PREFIX = 8  # store.MinIDPrefixLen
MAX_MATCHES = 11
KEYSET_MAX = 64
TYPE_NAMES = ("knowledge", "checkpoint", "session-digest", "fact")
SCOPE_NAME = re.compile(r"^[a-z0-9](?:[a-z0-9-]{0,22}[a-z0-9])?$")  # go:tenant_manage.go:62
FULL_ID = re.compile(r"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")
KEYSET_FIELDS = frozenset({"scopes", "keys", "tenant_id"})
KEYSET_KEY_FIELDS = frozenset(
    {"label", "home_scope", "allowed_scopes", "write_scopes", "scope_narrowing", "replace_label"}
)
# What ctx 5.103.57 (migration 209) added to a key of the set; ``FakeCtx.without_replace_ids``: a ctx before it.
KEYSET_KEY_FIELDS_209 = frozenset({"replace_ids", "client_ref"})
KEYSET_CLIENT_REF_MAX = 64
NOW = "2026-12-06T00:00:00Z"
# The X-Request-ID ctx keeps from a client (go:middleware.go:186-212 isValidRequestID); any other is
# replaced by a random one. The id of a request is in the audit rows of what it wrote (migration 160).
REQUEST_ID = re.compile(r"^[0-9a-fA-F-]{1,64}$")
AUDIT_MAX_LIMIT = 200  # audit.max_limit's default (go:handler/audit.go)


def _uuid_of(*parts: str) -> str:
    return str(uuid.uuid5(uuid.NAMESPACE_URL, "ctx-fake:" + ":".join(parts)))


@dataclass
class FakeKey:
    """One API key of the fake (the secret is what ``X-Context-Key`` carries)."""

    secret: str
    tenant: str
    home: str
    allowed: tuple[str, ...] = ()
    grants: tuple[str, ...] = ()  # tenant grants: readable, never writable
    write_scopes: tuple[str, ...] = ()
    scope_narrowing: str = "optional"
    label: str = ""
    role: str = "member"
    admin: bool = False
    confirm_writes: bool = False
    active: bool = True
    created_at: str = NOW  # keyset-provision stamps the time it made the key
    request_id: str = ""  # the X-Request-ID of the request that made it (a random one when none is given)
    client_ref: str = ""  # the caller's own reference (keyset-provision, migration 209); "" none
    # The key's write limit per 60 s (ctx: query.rate_limit_write of the key's home scope,
    # go:whoami.go:86-90); None: the server's one limit (``FakeCtx.rate_limit_write``).
    rate_limit_write: int | None = None

    @property
    def id(self) -> str:
        return _uuid_of("key", self.secret)

    @property
    def read_scopes(self) -> list[str]:
        """Home, ``allowed_scopes``, then the tenant grants sorted, without doubles (go:auth/auth.go:134-144)."""
        out: list[str] = []
        for scope in (self.home, *self.allowed, *sorted(self.grants)):
            if scope not in out:
                out.append(scope)
        return out

    @property
    def writable(self) -> list[str]:
        """``writableBlockScopes`` (go:context_store.go:442-462): home, ``shared`` when it is an allowed
        scope, then the write scopes that are allowed or home."""
        out = [self.home]
        if "shared" in self.allowed:
            out.append("shared")
        readable = {self.home, *self.allowed}
        for scope in self.write_scopes:
            if scope in readable and scope not in out:
                out.append(scope)
        return out


@dataclass
class Seen:
    """One request as the fake saw it."""

    method: str
    path: str
    action: str
    key_digest: str
    read_header: str | None
    write_header: str | None
    status: int
    body: Mapping[str, Any] = field(default_factory=dict)


def digest(secret: str) -> str:
    return hashlib.sha256(secret.encode("utf-8")).hexdigest()[:16]


class FakeCtx:
    """The fake server: keys, blocks per scope, counters and fault switches."""

    def __init__(self) -> None:
        self.keys: dict[str, FakeKey] = {}
        self.blocks: dict[str, dict[str, Any]] = {}
        self.scopes: set[str] = set()  # scopes created by keyset-provision or add_scope (C-3)
        self.seen: list[Seen] = []
        self.lock = threading.Lock()
        # Fault switches.
        self.echo_missing = False
        self.echo_wrong = False
        self.without_c1 = False
        self.without_c4 = False
        self.without_replace_ids = False  # a ctx before 5.103.57: it knows neither replace_ids nor client_ref
        self.leak_on_get = False  # get answers blocks outside the request's read set (E6 is the client's too)
        self.latency: dict[str, float] = {}  # route key ("/api/whoami", "manage:get", ...) -> seconds
        self.throttle: dict[str, int] = {}  # route key -> number of 429 answers still to give
        self.rate_limit_write = 100  # ctx's default (query.rate_limit_write)
        self.max_keys: int | None = 50  # a tenant's active keys (None: no limit)
        self.max_scopes: int | None = 1000  # a tenant's scopes (None: no limit)
        self.keeps_request_ids = True  # False: a proxy in front sets its own X-Request-ID on every request
        self.audit: list[dict[str, Any]] = []  # the api_key rows of context_settings_audit, oldest first
        # The request id of the request a server thread answers (tests wrap _answer with its seven
        # parameters, so the id does not travel as one).
        self._request = threading.local()
        self._server: ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None

    # -- set-up ------------------------------------------------------------------------------

    def add_key(self, **kwargs: Any) -> FakeKey:
        key = FakeKey(**kwargs)
        key.request_id = key.request_id or secrets.token_hex(8)
        self.keys[key.secret] = key
        self._audit_row(key, "create", key.request_id)
        return key

    def _audit_row(self, key: FakeKey, action: str, request_id: str) -> None:
        """The row the api_key trigger writes (migration 160 audit_api_keys_write): the key id, its home
        scope, the action, and in metadata the channel, the request id and the key's tenant."""
        self.audit.append(
            {
                "id": str(uuid.uuid4()),
                "entity_key": key.id,
                "scope": key.home,
                "action": action,
                "metadata": {"via": "api", "request_id": request_id, "tenant_id": key.tenant},
                "created_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
            }
        )

    def add_scope(self, scope: str) -> str:
        """A scope the tenant has (``<slug>:<name>``) without a key or a block in it."""
        self.scopes.add(scope)
        return scope

    def add_block(self, scope: str, title: str, content: str, *, block_id: str = "", **extra: Any) -> str:
        block_id = block_id or str(uuid.uuid7())  # as ctx makes them: later blocks, larger ids
        self.blocks[block_id] = {
            "id": block_id,
            "title": title,
            "content": content,
            "category": extra.pop("category", "reference"),
            "type": extra.pop("type", "knowledge"),
            "scope": scope,
            "tags": list(extra.pop("tags", [])),
            "metadata": dict(extra.pop("metadata", {})),
            "archived": bool(extra.pop("archived", False)),
            "created_at": NOW,
            "updated_at": NOW,
        }
        return block_id

    def tenant_scopes(self, tenant: str) -> set[str]:
        """The scopes a tenant has: created ones, those its keys and blocks name."""
        known = set(self.scopes)
        for key in self.keys.values():
            known.update((key.home, *key.allowed, *key.write_scopes))
        known.update(block["scope"] for block in self.blocks.values())
        return {scope for scope in known if scope.startswith(f"{tenant}:")}

    # -- counters ----------------------------------------------------------------------------

    def count(self, path: str | None = None, action: str | None = None, *, narrowed: bool | None = None) -> int:
        with self.lock:
            rows = list(self.seen)
        return sum(
            1
            for row in rows
            if (path is None or row.path == path)
            and (action is None or row.action == action)
            and (narrowed is None or (row.read_header is not None) == narrowed)
        )

    def requests(self, path: str | None = None) -> list[Seen]:
        with self.lock:
            return [row for row in self.seen if path is None or row.path == path]

    def reset_counters(self) -> None:
        with self.lock:
            self.seen.clear()

    # -- life cycle --------------------------------------------------------------------------

    @property
    def url(self) -> str:
        assert self._server is not None
        return f"http://127.0.0.1:{self._server.server_port}"

    def start(self) -> FakeCtx:
        fake = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args: Any) -> None:
                return None

            def do_GET(self) -> None:
                fake._handle(self, "GET")

            def do_POST(self) -> None:
                fake._handle(self, "POST")

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self._server.daemon_threads = True
        self._thread = threading.Thread(target=self._server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
        self._thread.start()
        return self

    def stop(self) -> None:
        if self._server is not None:
            self._server.shutdown()
            self._server.server_close()
            self._server = None

    # -- request handling --------------------------------------------------------------------

    def _handle(self, h: BaseHTTPRequestHandler, method: str) -> None:
        path, _mark, query = h.path.partition("?")
        length = int(h.headers.get("Content-Length") or 0)
        raw = h.rfile.read(length) if length else b""
        try:
            body = json.loads(raw.decode("utf-8")) if raw else {}
        except ValueError:
            body = {}
        if not isinstance(body, dict):
            body = {}
        if method == "GET" and query:  # a GET's parameters, seen as its body
            body = dict(urllib.parse.parse_qsl(query))
        action = _action(body) if path == "/api/manage" else ""
        secret = h.headers.get("X-Context-Key") or ""
        read_values = h.headers.get_all(HEADER_READ) or []
        write_values = h.headers.get_all(HEADER_WRITE) or []
        route = f"manage:{action}" if action else path
        asked = h.headers.get("X-Request-ID") or ""
        request_id = asked if REQUEST_ID.match(asked) and self.keeps_request_ids else secrets.token_hex(8)
        self._request.id = request_id
        try:
            status, payload, echo = self._answer(method, path, action, body, secret, read_values, write_values)
        finally:
            self._request.id = ""
        with self.lock:
            self.seen.append(
                Seen(
                    method=method,
                    path=path,
                    action=action,
                    key_digest=digest(secret),
                    read_header=",".join(read_values) if read_values else None,
                    write_header=",".join(write_values) if write_values else None,
                    status=status,
                    body=body,
                )
            )
        delay = self.latency.get(route, self.latency.get(path, 0.0))
        if delay:
            time.sleep(delay)
        data = json.dumps(payload).encode("utf-8")
        try:
            h.send_response(status)
            h.send_header("Content-Type", "application/json")
            h.send_header("Content-Length", str(len(data)))
            h.send_header("X-Request-ID", request_id)
            if status == 401:  # go:middleware.go:504-512
                h.send_header("WWW-Authenticate", 'Bearer scope="mcp"')
            if echo is not None and not self.echo_missing:
                h.send_header(HEADER_NARROWED, "x;y" if self.echo_wrong else echo)
            h.end_headers()
            h.wfile.write(data)
        except OSError:
            pass  # the client gave up (its deadline); nothing to answer

    def _answer(
        self,
        method: str,
        path: str,
        action: str,
        body: Mapping[str, Any],
        secret: str,
        read_values: list[str],
        write_values: list[str],
    ) -> tuple[int, dict[str, Any], str | None]:
        key = self.keys.get(secret)
        if key is None or not key.active:
            # go:middleware.go:683-697, :504-512: no success, no code, before the narrowing (no echo)
            return 401, {"error": "unauthorized"}, None
        narrowed: tuple[list[str], str] | None = None
        if not self.without_c1:
            refused, narrowed = self._narrow(method, path, key, read_values, write_values)
            if refused is not None:
                return refused[0], refused[1], None  # refusals of narrowAuth carry no echo
        # Auth sets the echo of an accepted narrowing before any handler runs: every answer of a
        # narrowed request carries it, a handler's refusal too (go:middleware.go:702-707).
        echo = f"{','.join(narrowed[0])};{narrowed[1]}" if narrowed else None
        route = f"manage:{action}" if action else path
        with self.lock:
            left = self.throttle.get(route, self.throttle.get(path, 0))
            if left > 0:
                self.throttle[route if route in self.throttle else path] = left - 1
                return 429, _rate_limited(path, self.write_limit(key)), echo
        read_set = narrowed[0] if narrowed else key.read_scopes
        if (method, path) == ("GET", "/api/whoami"):
            return 200, self._whoami(key, narrowed), echo
        if (method, path) == ("POST", "/api/query"):
            hits = self._visible(read_set, body.get("types_exclude"))
            return 200, {"success": True, "answer": "", "sources": hits}, echo
        if (method, path) == ("POST", "/api/search"):
            hits = self._visible(read_set, body.get("types_exclude"))
            filters: dict[str, Any] = {}
            if body.get("title"):  # go:context_search.go:308: an exact filter, echoed when it was given
                hits, filters = [h for h in hits if h["title"] == body["title"]], {"title": body["title"]}
            return 200, {"success": True, "results": hits, "filters": filters}, echo
        if (method, path) == ("POST", "/api/store"):
            return self._store(key, body, narrowed, echo)
        if (method, path) == ("POST", "/api/manage"):
            if narrowed is not None and action not in NARROWED_ACTIONS:  # go:manage_table.go:433-450
                return 403, _err("this route is not available to a narrowed request", "scope_narrowing_route"), echo
            if action not in MANAGE_ACTIONS:  # go:manage_table.go:452-459
                return 400, {"success": False, "error": "Unknown action"}, echo
            return self._manage(key, action, body, read_set, echo)
        if (method, path) == ("GET", "/api/audit"):
            status, payload = self._audit(key, body)
            return status, payload, echo
        return 200, {"success": True}, echo

    def _narrow(
        self, method: str, path: str, key: FakeKey, read_values: list[str], write_values: list[str]
    ) -> tuple[tuple[int, dict[str, Any]] | None, tuple[list[str], str] | None]:
        """``narrowAuth`` (go:narrowing.go:75-163) in its order: header forms, the key's read set, the
        write scope, the route; without a read header the required narrowing. Refusals with a code."""
        if not read_values:
            if write_values:
                return (400, _err("X-Context-Write-Scope needs X-Context-Read-Scopes", "scope_narrowing_invalid")), None
            if key.scope_narrowing == "required" and (method, path) != ("GET", "/api/whoami"):
                text = "this key answers narrowed requests only: name the scopes in X-Context-Read-Scopes"
                return (403, _err(text, "scope_narrowing_required")), None
            return None, None
        if len(read_values) != 1 or len(write_values) > 1:
            return (400, _err("each narrowing header may occur once", "scope_narrowing_invalid")), None
        parts = read_values[0].split(",")
        if len(parts) > MAX_READ_SCOPES:  # counted before trimming (go:narrowing.go:122-125)
            return (400, _err(f"{HEADER_READ} names more than 8 scopes", "scope_narrowing_invalid")), None
        read = [part.strip() for part in parts]
        if any(not scope for scope in read):
            return (400, _err(f"{HEADER_READ} has an empty element", "scope_narrowing_invalid")), None
        doubled = next((scope for i, scope in enumerate(read) if scope in read[:i]), None)
        if doubled is not None:
            return (400, _err(f"{HEADER_READ} names a scope twice: {doubled}", "scope_narrowing_invalid")), None
        write = write_values[0].strip() if write_values else ""
        if write_values and not write:
            return (400, _err(f"{HEADER_WRITE} is empty", "scope_narrowing_invalid")), None
        for scope in read:
            if scope not in key.read_scopes:
                return (403, _err(f"Cannot read the requested scope: {scope}", "scope_denied")), None
        if write and (write not in read or write not in key.writable):
            return (403, _err(f"Cannot write to requested scope: {write}", "scope_denied")), None
        if (method, path) not in NARROWED_ROUTES:
            return (403, _err("this route is not available to a narrowed request", "scope_narrowing_route")), None
        return None, (read, write)

    def write_limit(self, key: FakeKey) -> int:
        """The write limit ``key``'s answers report: its own, else the server's one limit."""
        return self.rate_limit_write if key.rate_limit_write is None else key.rate_limit_write

    def whoami_answer(self, secret: str, read: Iterable[str] | None = None, write: str = "") -> dict[str, Any]:
        """The ``whoami`` body this server gives *secret* (narrowed to *read*/*write* when given),
        without a request: raw answers for the pure rule checks."""
        return self._whoami(self.keys[secret], (list(read), write) if read is not None else None)

    def _whoami(self, key: FakeKey, narrowed: tuple[list[str], str] | None) -> dict[str, Any]:
        """The fields of go:whoami.go:21-95 (``csrf_token`` only for a cookie session)."""
        out: dict[str, Any] = {
            "success": True,
            "label": key.label,
            "home_scope": key.home,
            "read_scopes": list(key.read_scopes),
            "admin": key.admin,
            "tenant_id": _uuid_of("tenant", key.tenant),
            "role": key.role,
            "api_key_id": key.id,
            "principal_id": _uuid_of("principal", key.secret),
            "tenant_slug": key.tenant,
            "tenant_display_name": key.tenant,
            "capabilities": {
                "workflow": True,
                "model_api": {
                    "enabled": False,
                    "self_service": False,
                    "key_max_lifetime_s": 0,
                    "rotation_grace_s": 0,
                    "expiry_warn_s": 0,
                },
            },
        }
        if self.without_c1:
            return out
        out.update(
            {
                "write_scopes": [narrowed[1]] if narrowed and narrowed[1] else ([] if narrowed else key.writable),
                "confirm_writes": key.confirm_writes,
                # A pointer without omitempty: "narrowed": null is sent (go:whoami.go:85).
                "narrowed": {"read": list(narrowed[0]), "write": narrowed[1]} if narrowed else None,
                "rate_limit_write": self.write_limit(key),
                "scope_narrowing": key.scope_narrowing,
            }
        )
        if narrowed:  # narrowAuth: read set as named, member, no server admin (go:narrowing.go:106-111)
            out["read_scopes"] = list(narrowed[0])
            out["admin"] = False
            out["role"] = "member"
        return out

    def _visible(self, read_set: Iterable[str], types_exclude: Any) -> list[dict[str, Any]]:
        excluded = {str(t) for t in types_exclude} if isinstance(types_exclude, list) else set()
        scopes = set(read_set)
        return [
            _shown(block)
            for block in self.blocks.values()
            if block["scope"] in scopes and not block["archived"] and block["type"] not in excluded
        ]

    def _store(
        self, key: FakeKey, body: Mapping[str, Any], narrowed: tuple[list[str], str] | None, echo: str | None
    ) -> tuple[int, dict[str, Any], str | None]:
        """go:context_store.go:487-501: narrowed, the write scope (``scope`` in the body, if any, must be
        it); unnarrowed, ``scope`` or home, among the key's writable scopes."""
        asked = str(body.get("scope") or "")
        if narrowed is not None:
            if not narrowed[1]:
                text = "This narrowed request names no write scope (X-Context-Write-Scope)"
                return 403, _err(text, "scope_denied"), echo
            if asked and asked != narrowed[1]:
                return 403, _err(f"Cannot write to requested scope: {asked}", "scope_denied"), echo
            scope = narrowed[1]
        else:
            scope = asked or key.home
            if scope not in key.writable:
                return 403, _err(f"Cannot write to requested scope: {scope}", "scope_denied"), echo
        block_id = self.add_block(
            scope,
            str(body.get("title") or ""),
            str(body.get("content") or ""),
            category=str(body.get("category") or "reference"),
            type=str(body.get("type") or "knowledge"),
            tags=list(body.get("tags") or []),
            metadata=dict(body.get("metadata") or {}),
        )
        return 200, {"success": True, "block": _shown(self.blocks[block_id])}, echo

    def _manage(
        self, key: FakeKey, action: str, body: Mapping[str, Any], read_set: list[str], echo: str | None
    ) -> tuple[int, dict[str, Any], str | None]:
        if action == "type-list":
            return 200, {"success": True, "types": [{"name": name} for name in TYPE_NAMES]}, echo
        if action == "get":
            return self._get(body, read_set, echo)
        # keyset-provision: the tenant-admin tier, checked before the handler, without a code and with
        # the text of the server-admin tier (go:manage_table.go:254, :394-397; auth/role.go:52-81).
        if key.role not in ("owner", "admin") and not key.admin:
            return 403, {"success": False, "error": "admin key required"}, echo
        if action == "api-key-list":
            return 200, self._api_key_list(key, body), echo
        if action == "api-key-update":
            status, payload = self._api_key_update(key, body)
            return status, payload, echo
        status, payload = self._keyset_provision(key, body)
        return status, payload, echo

    def _request_id(self) -> str:
        """The request id of the request this thread answers (a random one for a call without one)."""
        return getattr(self._request, "id", "") or secrets.token_hex(8)

    def _audit(self, caller: FakeKey, query: Mapping[str, str]) -> tuple[int, dict[str, Any]]:
        """``GET /api/audit`` (go:handler/audit.go HandleAudit, behind RequireAdminOrTenantAdmin) for
        ``entity=api_key``: a ctx server admin reads every row, a tenant-admin the rows of its own tenant
        (another tenant's id reads as no rows), newest first, at most ``limit``. The actor fields are not
        modelled (the redaction drops ``actor_*``; ``request_id`` passes)."""
        if not (caller.admin or caller.role in ("owner", "admin")):
            return 403, {"success": False, "error": "admin key required"}
        entity = query.get("entity") or ""
        if not entity:
            return _plain(400, "entity is required")
        if entity != "api_key":  # the plugin reads key rows only
            return 200, {"success": True, "entity": entity, "rows": []}
        limit = query.get("limit") or str(AUDIT_MAX_LIMIT)
        if not limit.isdigit() or int(limit) < 1:
            return _plain(400, "limit must be a positive integer")
        wanted = query.get("id") or ""
        with self.lock:
            rows = [
                dict(row)
                for row in reversed(self.audit)
                if (not wanted or row["entity_key"] == wanted)
                and (caller.admin or row["metadata"].get("tenant_id") == caller.tenant)
            ]
        return 200, {"success": True, "entity": entity, "rows": rows[: min(int(limit), AUDIT_MAX_LIMIT)]}

    def _api_key_update(self, caller: FakeKey, body: Mapping[str, Any]) -> tuple[int, dict[str, Any]]:
        """``api-key-update`` with ``active`` only, the one field the plugin sends
        (go:context_manage.go handleApiKeyUpdate, store.UpdateApiKey): ``id`` required (400), something
        to change (400); the caller's tenant (a ctx server admin: any) — another tenant's key, no key or
        a malformed id answer 200 ``key not found``; a server-admin key only a server admin changes, an
        owner key only an owner (403). The answer carries the changed key."""
        data = body.get("data") if isinstance(body.get("data"), dict) else {}
        active = data.get("active")
        if active is not None and not isinstance(active, bool):  # the decode fails first
            return _plain(400, "Invalid data: expected {id, tenant_role?, active?}")
        key_id = str(data.get("id") or "")
        if not key_id:
            return _plain(400, "id is required")
        if active is None:
            text = "nothing to update (provide tenant_role, active, write_scopes and/or scope_narrowing)"
            return _plain(400, text)
        with self.lock:
            target = next((k for k in self.keys.values() if k.id == key_id), None)
            if target is None or not (caller.admin or target.tenant == caller.tenant):
                return 200, {"success": False, "error": "key not found"}
            if target.admin and not caller.admin:
                return _plain(403, "server-admin key may only be managed by a server-admin")
            if target.role == "owner" and not (caller.admin or caller.role == "owner"):
                return _plain(403, "owner key may only be managed by an owner or server-admin")
            if target.active != active:  # the trigger writes a row only for a change (revoke, reactivate)
                self._audit_row(target, "reactivate" if active else "revoke", self._request_id())
            target.active = active
        shown = {
            "id": target.id,
            "label": target.label,
            "home_scope": target.home,
            "allowed_scopes": list(target.allowed),
            "tenant_role": target.role,
            "write_scopes": list(target.write_scopes),
            "scope_narrowing": target.scope_narrowing,
            "active": target.active,
            "created_at": target.created_at,
            **self._shown_ref(target),
        }
        return 200, {"success": True, "key": shown}

    def _shown_ref(self, key: FakeKey) -> dict[str, str]:
        """``client_ref`` as ctx answers a key: only where it has one, and from migration 209 on."""
        return {"client_ref": key.client_ref} if key.client_ref and not self.without_replace_ids else {}

    def _api_key_list(self, caller: FakeKey, body: Mapping[str, Any]) -> dict[str, Any]:
        """``api-key-list`` (go:context_manage.go handleApiKeyList, store.ListApiKeys): the caller's
        tenant (a ctx server admin: every tenant), active keys unless ``data.active_only`` is false,
        newest first; no plaintext, no tenant field."""
        data = body.get("data") if isinstance(body.get("data"), dict) else {}
        active_only = data.get("active_only") is not False
        with self.lock:
            keys = list(self.keys.values())
        listed = [
            {
                "id": key.id,
                "label": key.label,
                "home_scope": key.home,
                "allowed_scopes": list(key.allowed),
                "tenant_role": key.role,
                "write_scopes": list(key.write_scopes),
                "scope_narrowing": key.scope_narrowing,
                "active": key.active,
                "created_at": key.created_at,
                **self._shown_ref(key),
            }
            for key in reversed(keys)
            if (caller.admin or key.tenant == caller.tenant) and (key.active or not active_only)
        ]
        return {"success": True, "keys": listed}

    # -- get (C-4: go:get_ids.go; the single get: go:context_manage.go:436-560) -------------------

    def _get(self, body: Mapping[str, Any], read_set: list[str], echo: str | None) -> tuple[int, dict[str, Any], str]:
        ids = body.get("ids")
        one = body.get("id")
        if ids is not None and not self.without_c4:  # ids: null counts as not sent
            if not isinstance(ids, list) or not all(isinstance(i, str) for i in ids):
                return 400, _err("ids must be a list of block ids", "invalid_body"), echo
            if one:
                text = "id and ids exclude each other: send one block id in id, or a list in ids"
                return 400, _err(text, "invalid_body"), echo
            if not 1 <= len(ids) <= MAX_IDS:
                return 400, _err(f"ids takes 1 to {MAX_IDS} block ids", "invalid_body"), echo
            if body.get("include_archived"):
                text = "include_archived reads one block by its full id: send it in id, not in ids"
                return 400, _err(text, "invalid_body"), echo
            return 200, {"action": "get", "success": True, "blocks": [self._entry(i, read_set) for i in ids]}, echo
        block_id = str(one or "")
        if not block_id:
            return 400, {"success": False, "error": "Missing required field: id"}, echo
        entry = self._entry(block_id, read_set)
        code = entry.get("code")
        if code == "invalid_id":
            return 400, {"success": False, "error": entry["error"]}, echo
        if code == "ambiguous_id":
            answer = {"action": "get", "success": False, "error": "Ambiguous id prefix", "matches": entry["matches"]}
            return 200, answer, echo
        if code:
            return 200, {"success": False, "error": "Block not found"}, echo
        return 200, {"action": "get", "success": True, "block": entry, "graph_visible": True}, echo

    def _entry(self, asked: str, read_set: list[str]) -> dict[str, Any]:
        """One id as ``store.ResolveBlockID`` resolves it: a full id exactly (lowercase), a prefix of at
        least 8 characters among the blocks the caller sees; a miss is an entry with a code."""

        def seen(block: Mapping[str, Any]) -> bool:
            return not block["archived"] and (block["scope"] in read_set or self.leak_on_get)

        if FULL_ID.match(asked):
            block = self.blocks.get(asked.lower())
            if block is not None and seen(block):
                return _shown(block)
            return {"id": asked, "code": "not_found", "error": "Block not found"}
        if asked in self.blocks and seen(self.blocks[asked]):
            return _shown(self.blocks[asked])  # a test id that is no UUID, asked whole
        if len(asked) < MIN_ID_PREFIX:
            error = f"store: id prefix must be at least {MIN_ID_PREFIX} characters (got {len(asked)})"
            return {"id": asked, "code": "invalid_id", "error": error}
        if any(ch not in "0123456789abcdef-" for ch in asked):  # go:store/block_id_text.go:66-73
            return {"id": asked, "code": "not_found", "error": "Block not found"}
        hits = [block for block_id, block in self.blocks.items() if block_id.startswith(asked)]
        hits = [block for block in hits if seen(block)]
        if len(hits) == 1:
            return _shown(hits[0])
        if hits:
            matches = [{k: b[k] for k in ("id", "title", "category", "tags", "scope")} for b in hits[:MAX_MATCHES]]
            return {"id": asked, "code": "ambiguous_id", "error": "Ambiguous id prefix", "matches": matches}
        return {"id": asked, "code": "not_found", "error": "Block not found"}

    # -- keyset-provision (C-3: go:keyset_provision.go, store/keyset.go) ---------------------------

    def _keyset_provision(self, admin: FakeKey, body: Mapping[str, Any]) -> tuple[int, dict[str, Any]]:
        """Checks in ctx's order, then one transaction (nothing is written unless all pass): the names
        and forms (400), the labels active keys carry and the ids of ``replace_ids`` (409), the tenant's
        scopes (403) and their quota (429), the keys a ``replace_label`` or ``replace_ids`` deactivates
        (409), the key quota (429), ``write_scopes`` within allowed or home (400). Every refusal without a
        code (go:errcode.go:17-27)."""
        if "id" in body:
            return _plain(400, "keyset-provision takes no id; a server-admin names the tenant in data.tenant_id")
        data = body.get("data")
        if data is None:
            return _plain(400, "Missing required field: data")
        if not isinstance(data, dict):
            return _plain(400, "Invalid data format: json: cannot unmarshal into keysetProvisionData")
        known = KEYSET_KEY_FIELDS if self.without_replace_ids else KEYSET_KEY_FIELDS | KEYSET_KEY_FIELDS_209
        named = [name for spec in data.get("keys") or [] if isinstance(spec, dict) for name in spec]
        # Go's decoder names the first one it meets, in the order they were sent
        unknown = [name for name in data if name not in KEYSET_FIELDS] or [name for name in named if name not in known]
        if unknown:
            return _plain(400, f'Invalid data format: json: unknown field "{unknown[0]}"')
        if data.get("tenant_id") and not admin.admin:
            return _plain(403, "tenant_id is server-admin only")
        names = data.get("scopes") or []
        specs = data.get("keys") or []
        if not isinstance(names, list) or not isinstance(specs, list) or not all(isinstance(s, dict) for s in specs):
            return _plain(400, "Invalid data format: json: cannot unmarshal into keysetProvisionData")
        if not names and not specs:
            return _plain(400, "data needs scopes or keys")
        if len(names) > KEYSET_MAX:
            return _plain(400, f"at most {KEYSET_MAX} scopes per call")
        if len(specs) > KEYSET_MAX:
            return _plain(400, f"at most {KEYSET_MAX} keys per call")
        tenant = admin.tenant
        labels: list[str] = []
        for i, spec in enumerate(specs):
            label = str(spec.get("label") or "")
            if not label:
                return _plain(400, f"keys[{i}]: label is required")
            if label in labels:
                return _plain(400, f'keys[{i}]: label "{label}" named twice')
            labels.append(label)
            ids = spec.get("replace_ids") or []
            if spec.get("replace_label") is True and ids:
                text = "name replace_label (every active key of the label) or replace_ids (these keys alone), not both"
                return _plain(400, f"keys[{i}]: {text}")
            for j, key_id in enumerate(ids):
                if not FULL_ID.match(str(key_id)):
                    return _plain(400, f"keys[{i}]: replace_ids[{j}] is not a key id")
            if len(str(spec.get("client_ref") or "")) > KEYSET_CLIENT_REF_MAX:
                return _plain(400, f"keys[{i}]: client_ref is longer than {KEYSET_CLIENT_REF_MAX} characters")
        wanted: list[str] = []
        for i, name in enumerate(names):
            if not isinstance(name, str) or not SCOPE_NAME.match(name):
                text = f"scopes[{i}]: name must be 1-24 chars of a-z, 0-9, '-' (no leading/trailing '-', no ':')"
                return _plain(400, text)
            if f"{tenant}:{name}" in wanted:
                return _plain(400, f'scopes[{i}]: scope "{name}" named twice')
            wanted.append(f"{tenant}:{name}")
        made: list[dict[str, Any]] = []
        for i, spec in enumerate(specs):
            resolved: dict[str, Any] = {"label": labels[i], "replace": spec.get("replace_label") is True}
            resolved["replace_ids"] = [str(key_id).lower() for key_id in spec.get("replace_ids") or []]
            resolved["client_ref"] = str(spec.get("client_ref") or "")
            for field_name in ("home_scope", "allowed_scopes", "write_scopes"):
                raw = spec.get(field_name)
                items = [raw] if field_name == "home_scope" else list(raw or [])
                full = []
                for item in items:
                    scope = _key_scope(tenant, item)
                    if scope is None:
                        text = (
                            f"keys[{i}]: scope \"{item}\" is neither a scope name (1-24 chars of a-z, 0-9, '-') "
                            "nor a full '<tenant>:<name>' scope"
                        )
                        return _plain(400, text)
                    full.append(scope)
                resolved[field_name] = full[0] if field_name == "home_scope" else full
            narrowing = spec.get("scope_narrowing") or "required"
            if narrowing not in ("optional", "required"):
                return _plain(400, "scope_narrowing must be optional or required")
            resolved["scope_narrowing"] = narrowing
            made.append(resolved)
        # -- the transaction, under the tenant's lock. First a label a key without replace_label would take
        # from an active key of the tenant that its replace_ids does not name (a deactivated key does not
        # count): 409 with the labels sorted bytewise, before the scopes and the quotas (go:store/keyset.go
        # keysetLabelsTakenTx). Then every id of replace_ids is a key of the tenant with the label
        # (keysetReplaceIDsTx); one that is inactive already is no obstacle.
        own = [k for k in self.keys.values() if k.tenant == tenant]
        taken = sorted(
            {
                spec["label"]
                for spec in made
                if not spec["replace"]
                and any(k.active and k.label == spec["label"] and k.id not in spec["replace_ids"] for k in own)
            }
        )
        if taken:
            quoted = ", ".join(json.dumps(label) for label in taken)
            text = f"an active key of the tenant already carries the label {quoted}; name replace_label to replace it"
            text += "" if self.without_replace_ids else ", or its id in replace_ids"
            return 409, {"success": False, "error": text, "labels": taken}
        for spec in made:
            of_label = {k.id for k in own if k.label == spec["label"]}
            unknown_id = next((key_id for key_id in spec["replace_ids"] if key_id not in of_label), None)
            if unknown_id is not None:
                text = f'replace_ids: {unknown_id} is not a key of this tenant with the label "{spec["label"]}"'
                return 409, {"success": False, "error": text, "labels": [spec["label"]]}
        have = self.tenant_scopes(tenant)
        named = list(wanted) + [
            scope for spec in made for scope in (spec["home_scope"], *spec["allowed_scopes"], *spec["write_scopes"])
        ]
        for scope in named:
            if not scope.startswith(f"{tenant}:") or (scope not in have and scope not in wanted):
                return _plain(403, f"not a scope of this tenant: {scope}")
        new = [scope for scope in wanted if scope not in have]
        if new and self.max_scopes is not None and len(have) + len(new) > self.max_scopes:
            return _quota("tenant scope quota exceeded", self.max_scopes, len(have), len(new))
        active = [k for k in self.keys.values() if k.tenant == tenant and k.active]
        replaced = [
            k
            for spec in made
            for k in active
            if (spec["replace"] and k.label == spec["label"]) or k.id in spec["replace_ids"]
        ]
        guarded = sorted(k.label for k in replaced if k.role != "member" or k.admin)
        if guarded:
            which = (
                "replace_label:"
                if self.without_replace_ids
                else "replace_label and replace_ids replace member keys only:"
            )
            text = f'{which} an active key labelled "{guarded[0]}" is not a member key; revoke it with api-key-delete'
            return 409, {"success": False, "error": text, "labels": [guarded[0]]}
        count = len([k for k in active if k not in replaced])
        if self.max_keys is not None and count + len(made) > self.max_keys:
            return _quota("tenant key quota exceeded", self.max_keys, count, len(made))
        for i, spec in enumerate(made):
            allowed = {spec["home_scope"], *spec["allowed_scopes"]}
            outside = next((scope for scope in spec["write_scopes"] if scope not in allowed), None)
            if outside is not None:
                return _plain(400, f"keys[{i}]: store: write_scope not in allowed_scopes ∪ home_scope: {outside}")
        # -- all checks passed: write
        scopes_out = [{"scope": scope, "created": scope not in have} for scope in wanted]
        self.scopes.update(wanted)
        request_id = self._request_id()  # the transaction's stamp (go:store/keyset.go stampAudit)
        for key in replaced:
            key.active = False
            self._audit_row(key, "revoke", request_id)
        out = []
        for spec in made:
            secret = secrets.token_hex(32)  # 32 random bytes as hex, no prefix (go:store/api_keys.go:159-165)
            key = self.add_key(
                secret=secret,
                tenant=tenant,
                home=spec["home_scope"],
                allowed=tuple(spec["allowed_scopes"]),
                write_scopes=tuple(spec["write_scopes"]),
                scope_narrowing=spec["scope_narrowing"],
                label=spec["label"],
                created_at=time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),  # the database's now()
                request_id=request_id,
                client_ref=spec["client_ref"],
            )
            out.append(
                {
                    "id": key.id,
                    "label": key.label,
                    "home_scope": key.home,
                    "allowed_scopes": list(key.allowed),
                    "write_scopes": list(key.write_scopes),
                    "scope_narrowing": key.scope_narrowing,
                    "api_key": secret,
                    **self._shown_ref(key),
                }
            )
        return 200, {"success": True, "scopes": scopes_out, "keys": out}


def _action(body: Mapping[str, Any]) -> str:
    """The one action ctx decodes: JSON keys match ``action`` in any case, the last one wins
    (``{"action": "get", "ACTION": "purge"}`` is ``purge``; go:manage_table.go:433-450)."""
    found = ""
    for name, value in body.items():
        if name.lower() == "action":
            found = str(value or "")
    return found


def _key_scope(tenant: str, item: Any) -> str | None:
    """A key's scope as ctx reads it: with ``:`` a full name (the store judges its tenant), else a scope
    name of the caller's tenant (go:keyset_provision.go:185-198)."""
    if not isinstance(item, str):
        return None
    if ":" in item:
        return item
    return f"{tenant}:{item}" if SCOPE_NAME.match(item) else None


def _shown(block: Mapping[str, Any]) -> dict[str, Any]:
    return {k: v for k, v in block.items() if k != "archived"}


def _rate_limited(path: str, write_limit: int) -> dict[str, Any]:
    """A 429 as ctx's handlers give it: the write rate with ``code: rate_limit`` (go:stage_gates.go:
    92-139), the read rate without a code (go:ratelimit.go:42-47)."""
    if path == "/api/store":
        return _err(f"Rate limit exceeded: max {write_limit} writes per 60 seconds", "rate_limit")
    return {"success": False, "error": "Rate limit exceeded: max 600 reads per 60 seconds"}


def _quota(text: str, limit: int, count: int, requested: int) -> tuple[int, dict[str, Any]]:
    return 429, {"success": False, "error": text, "limit": limit, "count": count, "requested": requested}


def _plain(status: int, text: str) -> tuple[int, dict[str, Any]]:
    return status, {"success": False, "error": text}


def _err(text: str, code: str) -> dict[str, Any]:
    return {"success": False, "error": text, "code": code}


__all__ = ["HEADER_NARROWED", "HEADER_READ", "HEADER_WRITE", "FakeCtx", "FakeKey", "Seen", "digest"]
