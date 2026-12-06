"""A local ctx server with the target semantics of per-request narrowing (design 02 §3.5 C-1 to
C-4), stdlib only: one thread, ``127.0.0.1``, port 0.

Keys carry tenant (slug), home, ``allowed_scopes``, tenant grants, ``write_scopes``,
``scope_narrowing``, label, role, admin and ``confirm_writes``. Narrowing headers follow C-1
(subset rule, write scope rules, closed route list, ``get``/``type-list`` only on ``/api/manage``),
C-2 (``required`` keys refuse every unnarrowed request but ``whoami``), C-3 (``keyset-provision``)
and C-4 (``get`` with ``ids``). Every request is counted per route and header set. Faults are
switches on the server object: echo missing or wrong, latency per route, 429 per route, a server
without C-1 (headers ignored, ``whoami`` without the new fields) and without C-4 (``ids`` refused).

Answer forms follow what ``memory/client.py`` and ``memory/provider.py`` read today:
``/api/query`` ``{"success", "answer", "sources"}``, ``/api/search`` ``{"success", "results"}``,
``/api/store`` ``{"block": {...}}``, ``/api/manage`` ``get`` as ctx answers it today
(``{"action": "get", "success": true, "block": {...}}``; a miss is 200 with ``{"success": false,
"error": "Block not found"}``). The multi-id form (C-4) is the S1 contract, the same the Go test of
C-4 pins: ``{"success": true, "blocks": [block | {"id", "error", "code": "not_found"}]}``.
"""

from __future__ import annotations

import hashlib
import json
import threading
import time
import uuid
from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

HEADER_READ = "X-Context-Read-Scopes"
HEADER_WRITE = "X-Context-Write-Scope"
HEADER_NARROWED = "X-Context-Narrowed"
# C-1: the closed list of routes a narrowed request may take.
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
MAX_READ_SCOPES = 8
MAX_IDS = 16
TYPE_NAMES = ("knowledge", "checkpoint", "session-digest", "fact")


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

    @property
    def read_scopes(self) -> list[str]:
        out: list[str] = []
        for scope in (self.home, *self.allowed, *self.grants):
            if scope not in out:
                out.append(scope)
        return out

    @property
    def writable(self) -> list[str]:
        return [self.home, *[s for s in self.write_scopes if s != self.home]]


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
        self.scopes: set[str] = set()  # scopes keyset-provision created or found (C-3)
        self.seen: list[Seen] = []
        self.lock = threading.Lock()
        # Fault switches.
        self.echo_missing = False
        self.echo_wrong = False
        self.without_c1 = False
        self.without_c4 = False
        self.leak_on_get = False  # get answers blocks outside the request's read set (E6 is the client's too)
        self.latency: dict[str, float] = {}  # route key ("/api/whoami", "manage:get", ...) -> seconds
        self.throttle: dict[str, int] = {}  # route key -> number of 429 answers still to give
        self.rate_limit_write = 100  # ctx's default (query.rate_limit_write)
        self.max_keys = 50
        self._server: ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None

    # -- set-up ------------------------------------------------------------------------------

    def add_key(self, **kwargs: Any) -> FakeKey:
        key = FakeKey(**kwargs)
        self.keys[key.secret] = key
        return key

    def add_block(self, scope: str, title: str, content: str, *, block_id: str = "", **extra: Any) -> str:
        block_id = block_id or str(uuid.uuid4())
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
        }
        return block_id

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
        path = h.path.split("?", 1)[0]
        length = int(h.headers.get("Content-Length") or 0)
        raw = h.rfile.read(length) if length else b""
        try:
            body = json.loads(raw.decode("utf-8")) if raw else {}
        except ValueError:
            body = {}
        if not isinstance(body, dict):
            body = {}
        action = str(body.get("action") or "") if path == "/api/manage" else ""
        secret = h.headers.get("X-Context-Key") or ""
        read_values = h.headers.get_all(HEADER_READ) or []
        write_values = h.headers.get_all(HEADER_WRITE) or []
        route = f"manage:{action}" if action else path
        status, payload, echo = self._answer(method, path, action, body, secret, read_values, write_values)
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
            return 401, {"success": False, "error": "unauthorized", "code": "unauthorized"}, None
        route = f"manage:{action}" if action else path
        with self.lock:
            left = self.throttle.get(route, self.throttle.get(path, 0))
            if left > 0:
                self.throttle[route if route in self.throttle else path] = left - 1
                return 429, {"success": False, "error": "rate limited", "code": "rate_limit"}, None
        narrowed: tuple[list[str], str] | None = None
        if not self.without_c1 and (read_values or write_values):
            if not read_values:
                return 400, _err("write scope without read scopes", "scope_narrowing_invalid"), None
            if len(read_values) > 1 or len(write_values) > 1:
                return 400, _err("narrowing header repeated", "scope_narrowing_invalid"), None
            read = [s.strip() for s in read_values[0].split(",")]
            if not read_values[0].strip() or any(not s for s in read) or len(read) != len(set(read)):
                return 400, _err("empty or doubled narrowing", "scope_narrowing_invalid"), None
            if len(read) > MAX_READ_SCOPES:
                return 400, _err("too many read scopes", "scope_narrowing_invalid"), None
            write = write_values[0].strip() if write_values else ""
            if write_values and not write:
                return 400, _err("empty write scope", "scope_narrowing_invalid"), None
            if any(s not in key.read_scopes for s in read):
                return 403, _err("scope outside the key", "scope_denied"), None
            if write and (write not in key.writable or write not in read):
                return 403, _err("write scope outside the key", "scope_denied"), None
            if (method, path) not in NARROWED_ROUTES:
                return 403, _err("route not open to narrowing", "scope_narrowing_route"), None
            narrowed = (read, write)
        elif not self.without_c1 and key.scope_narrowing == "required" and (method, path) != ("GET", "/api/whoami"):
            return 403, _err("this key requires narrowing", "scope_narrowing_required"), None
        echo = f"{','.join(narrowed[0])};{narrowed[1]}" if narrowed else None
        read_set = narrowed[0] if narrowed else key.read_scopes
        if (method, path) == ("GET", "/api/whoami"):
            return 200, self._whoami(key, narrowed), echo
        if (method, path) == ("POST", "/api/query"):
            hits = self._visible(read_set, body.get("types_exclude"))
            return 200, {"success": True, "answer": "", "sources": hits}, echo
        if (method, path) == ("POST", "/api/search"):
            hits = self._visible(read_set, body.get("types_exclude"))
            return 200, {"success": True, "results": hits}, echo
        if (method, path) == ("POST", "/api/store"):
            if narrowed is not None:
                if not narrowed[1]:
                    return 403, _err("no write scope on a narrowed request", "scope_denied"), echo
                scope = narrowed[1]
            else:
                scope = key.home
            block_id = self.add_block(
                scope,
                str(body.get("title") or ""),
                str(body.get("content") or ""),
                category=str(body.get("category") or "reference"),
                type=str(body.get("type") or "knowledge"),
                tags=list(body.get("tags") or []),
                metadata=dict(body.get("metadata") or {}),
            )
            now = "2026-12-06T00:00:00Z"
            block = dict(self.blocks[block_id], created_at=now, updated_at=now)
            return 200, {"block": block}, echo
        if (method, path) == ("POST", "/api/manage"):
            if narrowed is not None and (action not in NARROWED_ACTIONS or _shadowed_action(body)):
                return 403, _err("action not open to narrowing", "scope_narrowing_route"), echo
            return self._manage(key, action, body, read_set, echo)
        if narrowed is not None:  # unreachable: other routes were refused above
            return 403, _err("route not open to narrowing", "scope_narrowing_route"), echo
        return 200, {"success": True}, echo

    def whoami_answer(self, secret: str, read: Iterable[str] | None = None, write: str = "") -> dict[str, Any]:
        """The ``whoami`` body this server gives *secret* (narrowed to *read*/*write* when given),
        without a request: raw answers for the pure rule checks."""
        return self._whoami(self.keys[secret], (list(read), write) if read is not None else None)

    def _whoami(self, key: FakeKey, narrowed: tuple[list[str], str] | None) -> dict[str, Any]:
        out: dict[str, Any] = {
            "success": True,
            "home_scope": key.home,
            "read_scopes": list(key.read_scopes),
            "tenant_slug": key.tenant,
            "label": key.label,
            "role": key.role,
            "admin": key.admin,
        }
        if self.without_c1:
            return out
        out.update(
            {
                "write_scopes": [narrowed[1]] if narrowed and narrowed[1] else ([] if narrowed else key.writable),
                "confirm_writes": key.confirm_writes,
                "narrowed": {"read": list(narrowed[0]), "write": narrowed[1]} if narrowed else None,
                "scope_narrowing": key.scope_narrowing,
                "rate_limit_write": self.rate_limit_write,
            }
        )
        if narrowed:
            out["read_scopes"] = list(narrowed[0])
            out["admin"] = False
            out["role"] = "member"
        return out

    def _visible(self, read_set: Iterable[str], types_exclude: Any) -> list[dict[str, Any]]:
        excluded = {str(t) for t in types_exclude} if isinstance(types_exclude, list) else set()
        scopes = set(read_set)
        return [
            {k: v for k, v in block.items() if k != "archived"}
            for block in self.blocks.values()
            if block["scope"] in scopes and not block["archived"] and block["type"] not in excluded
        ]

    def _manage(
        self, key: FakeKey, action: str, body: Mapping[str, Any], read_set: list[str], echo: str | None
    ) -> tuple[int, dict[str, Any], str | None]:
        if action == "type-list":
            return 200, {"success": True, "types": [{"name": name} for name in TYPE_NAMES]}, echo
        if action == "get":
            if "ids" in body:
                ids = body.get("ids")
                if self.without_c4:
                    return 400, _err("Missing required field: id", "missing_fields"), echo
                if not isinstance(ids, list) or not 1 <= len(ids) <= MAX_IDS:
                    return 400, _err("ids: 1 to 16", "invalid_body"), echo
                return 200, {"success": True, "blocks": [self._get_one(str(i), read_set) for i in ids]}, echo
            block_id = str(body.get("id") or "")
            if not block_id:
                return 400, _err("Missing required field: id", "missing_fields"), echo
            # The single get answers as ctx does today (go/internal/handler/context_manage.go handleGet):
            # 200 with {"action": "get", "success": true, "block": ...}; a miss is 200 with
            # {"success": false, "error": "Block not found"}.
            one = self._get_one(block_id, read_set)
            if "error" in one:
                return 200, {"success": False, "error": "Block not found"}, echo
            return 200, {"action": "get", "success": True, "block": one}, echo
        if action == "keyset-provision":
            return self._keyset_provision(key, body, echo)
        return 200, {"success": True}, echo

    def _get_one(self, block_id: str, read_set: list[str]) -> dict[str, Any]:
        block = self.blocks.get(block_id)
        if block is None or block["archived"] or (block["scope"] not in read_set and not self.leak_on_get):
            return {"id": block_id, "error": "block not found", "code": "not_found"}
        return {k: v for k, v in block.items() if k != "archived"}

    def _keyset_provision(
        self, admin: FakeKey, body: Mapping[str, Any], echo: str | None
    ) -> tuple[int, dict[str, Any], str | None]:
        # Wire form of the S1 contract, the same the Go test of C-3 pins
        # (go/cmd/ctxd/keyset_provision_c3_integration_test.go): tenant owner or admin (or a ctx server
        # admin); data.scopes = bare scope names, created when missing; the answer lists the scopes as
        # {"scope", "created"} and the keys as {"id", "label", "home_scope", "allowed_scopes",
        # "write_scopes", "scope_narrowing", "api_key"}, both in request order.
        if admin.role not in ("owner", "admin") and not admin.admin:
            return 403, _err("tenant admin required", "scope_denied"), echo
        data = body.get("data") if isinstance(body.get("data"), dict) else {}
        keys = data.get("keys") if isinstance(data.get("keys"), list) else []
        names = data.get("scopes") if isinstance(data.get("scopes"), list) else []
        if len(names) > 64:
            return 400, _err("at most 64 scopes", "invalid_body"), echo
        if len(keys) > 64:
            return 400, _err("at most 64 keys", "invalid_body"), echo
        active = [k for k in self.keys.values() if k.tenant == admin.tenant and k.active]
        replaced = {str(spec.get("label")) for spec in keys if isinstance(spec, dict) and spec.get("replace_label")}
        after = len([k for k in active if k.label not in replaced]) + len(keys)
        if after > self.max_keys:
            return (
                429,
                {
                    "success": False,
                    "error": "max_keys",
                    "code": "rate_limit",
                    "limit": self.max_keys,
                    "count": len(active),
                },
                echo,
            )
        scopes_out = []
        for name in names:
            full = f"{admin.tenant}:{name}"
            created = full not in self.scopes
            self.scopes.add(full)
            scopes_out.append({"scope": full, "created": created})
        out = []
        for spec in keys:
            label = str(spec.get("label") or "")
            if spec.get("replace_label"):
                for other in active:
                    if other.label == label:
                        other.active = False
            secret = "ctx_" + uuid.uuid4().hex
            scope = lambda name: name if ":" in name else f"{admin.tenant}:{name}"  # noqa: E731
            made = self.add_key(
                secret=secret,
                tenant=admin.tenant,
                home=scope(str(spec.get("home_scope") or "")),
                allowed=tuple(scope(str(s)) for s in spec.get("allowed_scopes") or ()),
                write_scopes=tuple(scope(str(s)) for s in spec.get("write_scopes") or ()),
                scope_narrowing=str(spec.get("scope_narrowing") or "optional"),
                label=label,
            )
            out.append(
                {
                    "id": str(uuid.uuid4()),
                    "label": label,
                    "home_scope": made.home,
                    "allowed_scopes": list(made.allowed),
                    "write_scopes": list(made.write_scopes),
                    "scope_narrowing": made.scope_narrowing,
                    "api_key": secret,
                }
            )
        return 200, {"success": True, "scopes": scopes_out, "keys": out}, echo


def _shadowed_action(body: Mapping[str, Any]) -> bool:
    """A second spelling of ``action`` (``{"action":"get","ACTION":"purge"}``) counts as another action."""
    return any(k.lower() == "action" and k != "action" for k in body)


def _err(text: str, code: str) -> dict[str, Any]:
    return {"success": False, "error": text, "code": code}


__all__ = ["HEADER_NARROWED", "HEADER_READ", "HEADER_WRITE", "FakeCtx", "FakeKey", "Seen", "digest"]
