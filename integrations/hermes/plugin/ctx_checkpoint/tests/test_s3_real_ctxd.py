"""S3 run (a) of design 02 §7.1: ctx_checkpoint's access-group binding against a real ``ctxd`` with
per-request scope narrowing (C-1), required narrowing (C-2, migration 198), ``keyset-provision`` (C-3)
and ``get`` with ``ids`` (C-4). Everything the S2 clusters proved against ``fakes/ctx_server.py`` is
asked of the server itself here; Hermes' side is still the fake host surface (``fakes/access_host``),
the core PR's own surface is S3 run (b).

Skipped unless ``CTX_S3_URL`` and ``CTX_S3_ADMIN_KEY`` name a THROWAWAY ``ctxd`` on an empty database
(its bootstrap server-admin key): the module creates a tenant, scopes, keys, a backend row and blocks
there, and sets the tenant's write budget. Start one as ``go/web/e2e/live/docker-compose.e2e.yml``
does (a fresh ``timescale/timescaledb-ha:pg18`` with ``initdb.sql``, ``ctxd`` with
``CTX_BOOTSTRAP_ADMIN_KEY``); never point it at a real deployment. Embeddings and chat come from a
stub in this process (one ``_global`` Ollama backend row on 127.0.0.1); nothing leaves the host.

``CTX_S3_REPORT``: a file the module writes what it saw of the server to (raw answers without key
values, the differences from the fake), for the S3 report.
"""

from __future__ import annotations

import asyncio
import contextlib
import hashlib
import http.client
import io
import json
import math
import os
import re
import threading
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Iterator, Mapping
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import pytest
from fakes import access_host as ah

URL = os.environ.get("CTX_S3_URL", "").rstrip("/")
ADMIN = os.environ.get("CTX_S3_ADMIN_KEY", "")
REPORT = os.environ.get("CTX_S3_REPORT", "")
# ``before-c1``: the server is a release without per-request narrowing (v5.94.0); only the tests at
# the end of the module run, and they expect every group binding to fail closed (design 02 §3.7).
BEFORE_C1 = os.environ.get("CTX_S3_SERVER", "") == "before-c1"

pytestmark = pytest.mark.skipif(
    not (URL and ADMIN), reason="CTX_S3_URL/CTX_S3_ADMIN_KEY name no throwaway ctxd (S3 run a)"
)

_PKG = ah.load_plugin("ctx_checkpoint_s3_real")
acc = ah.plugin_module(_PKG, "memory.access")
nar = ah.plugin_module(_PKG, "memory.narrowing")
cli = ah.plugin_module(_PKG, "memory.access_cli")
bb = ah.plugin_module(_PKG, "memory.base_blocks")
cp = ah.plugin_module(_PKG, "memory.checkpoint")
st = ah.plugin_module(_PKG, "memory.status")
client_mod = ah.plugin_module(_PKG, "memory.client")
Provider = _PKG.CtxCheckpointMemoryProvider
CtxClient = client_mod.CtxClient
CtxApiError = client_mod.CtxApiError

SLUG = "s3t"
SERVER_A, SERVER_B = "111", "222"
TOOLSETS = "platform_toolsets:\n  discord: [web]\n"
WRITE_BUDGET = 40  # the tenant overlay of query.rate_limit_write this module sets
PROBE = "sthreeprobe"
SEEN: dict[str, Any] = {"deviations": []}


def _note(key: str, value: Any) -> None:
    SEEN[key] = value


def _deviation(what: str, real: Any, fake: str) -> None:
    SEEN["deviations"].append({"what": what, "real": real, "fake": fake})


# -- plain HTTP to ctxd --------------------------------------------------------------------------

_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def call(
    method: str, path: str, key: str, body: Any = None, headers: Mapping[str, str] | None = None, base: str = ""
) -> tuple[int, dict[str, Any], Any]:
    data = json.dumps(body).encode() if body is not None else None
    request = urllib.request.Request((base or URL) + path, data=data, method=method)  # noqa: S310 — CTX_S3_URL, http
    request.add_header("X-Context-Key", key)
    if data is not None:
        request.add_header("Content-Type", "application/json")
    for name, value in (headers or {}).items():
        request.add_header(name, value)
    try:
        with _OPENER.open(request, timeout=60) as answer:
            raw, status, head = answer.read(), answer.status, answer.headers
    except urllib.error.HTTPError as exc:
        raw, status, head = exc.read(), exc.code, exc.headers
    try:
        parsed = json.loads(raw or b"{}")
    except ValueError:
        parsed = {"_raw": raw.decode("utf-8", "replace")[:300]}
    return status, parsed if isinstance(parsed, dict) else {"_value": parsed}, head


def manage(key: str, body: Mapping[str, Any], headers: Mapping[str, str] | None = None) -> tuple[int, dict, Any]:
    return call("POST", "/api/manage", key, dict(body), headers)


def must(answer: tuple[int, dict, Any], what: str) -> dict[str, Any]:
    status, body, _head = answer
    assert status == 200 and body.get("success", True) is not False, f"{what}: HTTP {status} {body}"
    return body


def narrow(read: str, write: str = "") -> dict[str, str]:
    out = {nar.HEADER_READ_SCOPES: read}
    if write:
        out[nar.HEADER_WRITE_SCOPE] = write
    return out


# -- the embed/chat stub and a forwarding proxy ---------------------------------------------------


def _vector(text: str) -> list[float]:
    """A bag-of-words vector (1024 dims): texts that share words lie close, so the vector arm ranks."""
    vec = [0.0] * 1024
    for word in re.findall(r"[a-z0-9]+", text.lower()):
        vec[int(hashlib.md5(word.encode()).hexdigest(), 16) % 1024] += 1.0  # noqa: S324 — a bucket, not a secret
    norm = math.sqrt(sum(v * v for v in vec)) or 1.0
    if not any(vec):
        vec[0] = 1.0
    return [v / norm for v in vec]


class _Serve:
    """A ThreadingHTTPServer on 127.0.0.1 in a daemon thread."""

    handler: type[BaseHTTPRequestHandler]

    def __init__(self) -> None:
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), self.handler)
        self.server.owner = self  # type: ignore[attr-defined]
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    @property
    def url(self) -> str:
        return f"http://127.0.0.1:{self.server.server_address[1]}"

    def start(self):
        self.thread.start()
        return self

    def stop(self) -> None:
        self.server.shutdown()
        self.server.server_close()


class _StubHandler(BaseHTTPRequestHandler):
    def log_message(self, *args: Any) -> None:
        return None

    def _send(self, status: int, payload: Any) -> None:
        raw = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self) -> None:
        if self.path.startswith("/api/tags"):
            self._send(200, {"models": [{"name": "s3-embed", "model": "s3-embed"}]})
        elif self.path.startswith("/api/version"):
            self._send(200, {"version": "0.0.0-s3"})
        else:
            self._send(404, {"error": "not here"})

    def do_POST(self) -> None:
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
        self.server.owner.calls.append(self.path)  # type: ignore[attr-defined]
        if self.path.startswith("/api/embed"):
            items = body.get("input")
            texts = items if isinstance(items, list) else [items]
            self._send(200, {"model": body.get("model"), "embeddings": [_vector(str(t)) for t in texts]})
        elif self.path.startswith("/api/chat"):
            self._send(
                200,
                {
                    "model": body.get("model"),
                    "message": {"role": "assistant", "content": f"{PROBE} answer"},
                    "done": True,
                    "eval_count": 1,
                    "prompt_eval_count": 1,
                },
            )
        else:
            self._send(404, {"error": "not here"})


class EmbedStub(_Serve):
    handler = _StubHandler

    def __init__(self) -> None:
        super().__init__()
        self.calls: list[str] = []


class _ProxyHandler(BaseHTTPRequestHandler):
    def log_message(self, *args: Any) -> None:
        return None

    def _forward(self) -> None:
        owner: Proxy = self.server.owner  # type: ignore[attr-defined]
        length = int(self.headers.get("Content-Length") or 0)
        data = self.rfile.read(length) if length else None
        headers = {k: v for k, v in self.headers.items() if k.lower() not in ("host", "connection", "content-length")}
        if owner.strip_request_narrowing:
            headers = {
                k: v
                for k, v in headers.items()
                if not k.lower().startswith("x-context-") or k.lower() == "x-context-key"
            }
        action = ""
        if data:
            with contextlib.suppress(ValueError, AttributeError):
                parsed = json.loads(data)
                action = str(parsed.get("action") or "") + ("+ids" if "ids" in parsed else "")
        owner.seen.append((self.command, self.path, action, self.headers.get(nar.HEADER_READ_SCOPES, "")))
        target = urllib.parse.urlsplit(owner.target)
        conn = http.client.HTTPConnection(target.hostname, target.port, timeout=60)
        conn.request(self.command, self.path, body=data, headers=headers)
        answer = conn.getresponse()
        raw = answer.read()
        self.send_response(answer.status)
        for name, value in answer.getheaders():
            if name.lower() in ("connection", "transfer-encoding", "content-length"):
                continue
            if owner.strip_response_echo and name.lower() == nar.HEADER_NARROWED.lower():
                continue
            self.send_header(name, value)
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)
        conn.close()

    do_GET = do_POST = do_PUT = do_DELETE = _forward


class Proxy(_Serve):
    """Forwards to ctxd; records (method, path, action, read header); can lose the narrowing on the
    way (the request headers, or the answer's echo) the way a misconfigured proxy would."""

    handler = _ProxyHandler

    def __init__(self, *, strip_response_echo: bool = False, strip_request_narrowing: bool = False) -> None:
        super().__init__()
        self.target = URL
        self.strip_response_echo = strip_response_echo
        self.strip_request_narrowing = strip_request_narrowing
        self.seen: list[tuple[str, str, str, str]] = []


@contextlib.contextmanager
def proxy(**kwargs: Any) -> Iterator[Proxy]:
    server = Proxy(**kwargs).start()
    try:
        yield server
    finally:
        server.stop()


# -- the world: one tenant, three provisioned groups, blocks in every scope -----------------------


def _full(name: str) -> str:
    return f"{SLUG}:{name}"


def _provision(home: Path, server: str, profile: str, group: str, *extra: str) -> tuple[int, str]:
    out = io.StringIO()
    argv = ["provision", "--server", f"discord:{server}", "--profile", profile, "--group", group]
    with contextlib.redirect_stdout(out):
        rc = cli.run_access([*argv, "--admin-key-env", "CTX_S3_TENANT_ADMIN", *extra], hermes_home=str(home))
    return rc, out.getvalue()


def _env_value(home: Path, name: str) -> str:
    """The value of *name* in the home's ``.env``; empty when the line (or the file) is not there, so a
    provision that wrote nothing fails in the test that checks it, not in the fixture."""
    env = home / ".env"
    match = re.search(rf"^{re.escape(name)}=(.*)$", env.read_text(encoding="utf-8"), re.M) if env.exists() else None
    return match.group(1).strip() if match else ""


@pytest.fixture(scope="module")
def world(tmp_path_factory):
    if BEFORE_C1:
        pytest.skip("the server has no per-request narrowing (CTX_S3_SERVER=before-c1)")
    stub = EmbedStub().start()
    try:
        must(
            manage(
                ADMIN,
                {
                    "action": "backend-create",
                    "data": {
                        "name": "s3-stub",
                        "base_url": stub.url,
                        "protocol": "ollama",
                        "roles": ["embed", "translate", "synthesis", "chat"],
                        "model_map": {"default": "s3-embed"},
                        "trust": "full-trust",
                        "confirm_trust_elevation": True,
                    },
                },
            ),
            "backend-create",
        )
        made = must(manage(ADMIN, {"action": "tenant-create", "data": {"slug": SLUG, "display_name": "S3"}}), "tenant")
        owner = str(made["owner_key"])
        tenant_id = str(must(call("GET", "/api/whoami", owner), "owner whoami")["tenant_id"])
        must(call("PUT", "/api/settings/query.rate_limit_write", owner, {"value": WRITE_BUDGET}), "write budget")

        base = tmp_path_factory.mktemp("s3-real")
        homes = {name: base / "profiles" / name for name in ("members", "mods", "members-b", "late")}
        for home in homes.values():
            home.mkdir(parents=True)
            (home / "config.yaml").write_text(TOOLSETS, encoding="utf-8")
        layout_a = cli.scope_layout(SERVER_A, ["members", "mods"])
        layout_b = cli.scope_layout(SERVER_B, ["members"])
        scopes = {
            "kA": _full(layout_a[cli.KNOWLEDGE]),
            "membersA": _full(layout_a["members"]),
            "modsA": _full(layout_a["mods"]),
            "kB": _full(layout_b[cli.KNOWLEDGE]),
            "membersB": _full(layout_b["members"]),
            "main": _full("main"),
        }
        runs: dict[str, tuple[int, str]] = {}
        with pytest.MonkeyPatch.context() as mp:
            ah.install(mp, v8=True, secrets={"CTX_BASE_URL": URL})
            mp.setenv("CTX_S3_TENANT_ADMIN", owner)
            mp.setenv("CTX_BASE_URL", URL)
            runs["members-1"] = _provision(homes["members"], SERVER_A, "members", "members", "--emit-yaml")
            first_key = _env_value(homes["members"], "CTX_KEY_111_MEMBERS")
            runs["members-2"] = _provision(homes["members"], SERVER_A, "members", "members", "--replace")
            runs["mods"] = _provision(
                homes["mods"], SERVER_A, "mods", "mods", "--read", layout_a["members"].split(":")[-1]
            )
            runs["members-b"] = _provision(homes["members-b"], SERVER_B, "members-b", "members")
        keys = {
            "owner": owner,
            "members-first": first_key,
            "members": _env_value(homes["members"], "CTX_KEY_111_MEMBERS"),
            "mods": _env_value(homes["mods"], "CTX_KEY_111_MODS"),
            "members-b": _env_value(homes["members-b"], "CTX_KEY_222_MEMBERS_B"),
        }
        # Plain writer keys (member, optional) homed in each scope: the blocks the groups must or
        # must not see are written through /api/store, the production write path.
        for name in ("kA", "membersA", "modsA", "kB"):
            body = must(
                manage(
                    owner,
                    {"action": "api-key-create", "data": {"label": f"s3-writer-{name}", "home_scope": scopes[name]}},
                ),
                f"writer key {name}",
            )
            keys[f"w-{name}"] = str(body["api_key"])
        # The write budget the owner set (its home scope s3t:main) as a group key sees it, then the
        # same setting written by a tenant-admin key homed in the group's scope.
        budget_seen = {
            "owner": call("GET", "/api/whoami", owner)[1].get("rate_limit_write"),
            "members after the owner's write": call("GET", "/api/whoami", keys["members"])[1].get("rate_limit_write"),
        }
        made = must(
            manage(
                owner,
                {"action": "api-key-create", "data": {"label": "s3-admin-membersA", "home_scope": scopes["membersA"]}},
            ),
            "admin key in the group scope",
        )
        must(
            manage(owner, {"action": "api-key-update", "data": {"id": made["id"], "tenant_role": "admin"}}),
            "promote to admin",
        )
        keys["admin-membersA"] = str(made["api_key"])
        must(
            call("PUT", "/api/settings/query.rate_limit_write", keys["admin-membersA"], {"value": WRITE_BUDGET}),
            "write budget of the group scope",
        )
        budget_seen["members after the group scope's write"] = call("GET", "/api/whoami", keys["members"])[1].get(
            "rate_limit_write"
        )
        _note("write_budget_seen", budget_seen)
        blocks: dict[str, str] = {}

        def store(name: str, key: str, title: str, content: str) -> None:
            body = must(
                call(
                    "POST",
                    "/api/store",
                    key,
                    {"category": "learnings", "title": title, "content": f"{content} {PROBE}"},
                ),
                f"store {name}",
            )
            blocks[name] = str(body["block"]["id"])

        store("kA1", keys["w-kA"], "House rules of server A", "Be kind to each other in server A.")
        store("kA2", keys["w-kA"], "FAQ of server A", "Ask in the help channel of server A.")
        store("modsA", keys["w-modsA"], "Moderator notes", "Only moderators read this note.")
        store("membersA", keys["w-membersA"], "Member chatter", "Something another member said.")
        store("kB", keys["w-kB"], "Server B plans", "Bravo plans of server B.")
        store("main", owner, "Owner notes", "The owner's own notes.")
        yield {
            "owner": owner,
            "tenant_id": tenant_id,
            "homes": homes,
            "scopes": scopes,
            "keys": keys,
            "blocks": blocks,
            "runs": runs,
            "stub": stub,
        }
    finally:
        stub.stop()


@pytest.fixture(scope="module", autouse=True)
def _report():
    """What the module saw of the server, into ``CTX_S3_REPORT`` once its last test ran."""
    yield
    if REPORT:
        Path(REPORT).write_text(json.dumps(SEEN, indent=2, sort_keys=True, default=str), encoding="utf-8")


@pytest.fixture
def host(world, monkeypatch):
    """The fake Hermes surface with the profile's secrets (as the .env holds them)."""
    nar.reset_proofs()
    bb.reset_state()
    monkeypatch.setenv("no_proxy", "127.0.0.1,localhost")
    monkeypatch.setenv("NO_PROXY", "127.0.0.1,localhost")
    keys = world["keys"]
    installed = ah.install(
        monkeypatch,
        v8=True,
        secrets={
            "CTX_BASE_URL": URL,
            "CTX_KEY_111_MEMBERS": keys["members"],
            "CTX_KEY_111_MODS": keys["mods"],
            "CTX_KEY_222_MEMBERS_B": keys["members-b"],
        },
    )
    yield installed
    nar.reset_proofs()
    bb.reset_state()


def _texts(home: Path) -> str:
    return "\n".join(p.read_text(encoding="utf-8", errors="replace") for p in home.rglob("*") if p.is_file())


# -- P-E against C-3 ------------------------------------------------------------------------------


def test_provision_creates_the_scopes_and_one_required_key_per_label(world):
    runs, keys, scopes, homes = world["runs"], world["keys"], world["scopes"], world["homes"]
    for name, (rc, out) in runs.items():
        assert rc == 0, f"provision {name}: rc {rc}\n{out}"
        assert world["owner"] not in out, "the tenant-admin key is never printed"
    assert "created" in runs["members-1"][1] and "there already" in runs["members-2"][1]
    assert "ctx_checkpoint" in runs["members-1"][1] and "members" in runs["members-1"][1]
    for home in homes.values():
        assert world["owner"] not in _texts(home), "the tenant-admin key is never written"
    assert "ungoverned: local" in (homes["members"] / "config.yaml").read_text(encoding="utf-8")

    status, who, _ = call("GET", "/api/whoami", keys["members"])
    assert status == 200, who
    _note("whoami_members_unnarrowed", {k: v for k, v in who.items() if k not in ("api_key_id", "principal_id")})
    assert who["scope_narrowing"] == "required" and who["role"] == "member" and who["admin"] is False
    assert who["label"] == "hermes:discord:111:members" and who["tenant_slug"] == SLUG
    assert who["home_scope"] == scopes["membersA"]
    assert who["read_scopes"] == [scopes["membersA"], scopes["kA"]]
    assert who["write_scopes"] == [scopes["membersA"]] and who["confirm_writes"] is False
    assert who["narrowed"] is None and who["rate_limit_write"] == WRITE_BUDGET

    status, body, _ = call("POST", "/api/search", keys["members"], {"query": PROBE})
    assert (status, body.get("code")) == (403, "scope_narrowing_required"), (status, body)

    status, body, _ = call("GET", "/api/whoami", keys["members-first"])
    assert status == 401, f"the key the second provision replaced still answers: {status} {body}"

    status, mods, _ = call("GET", "/api/whoami", keys["mods"])
    assert mods["read_scopes"] == [scopes["modsA"], scopes["kA"], scopes["membersA"]], mods
    assert call("GET", "/api/whoami", keys["members-b"])[1]["read_scopes"] == [scopes["membersB"], scopes["kB"]]


def test_the_write_budget_a_group_key_reports_is_its_home_scopes(world):
    """``query.rate_limit_write`` is overridden per home scope (``mutationScope`` and
    ``RequestTenantScope`` are the key's home scope), not per tenant: the owner's setting (home
    ``<slug>:main``) does not reach a group key homed in its own scope; a setting written in the group's
    scope does. ``whoami`` reports what the write path enforces for the key (the same snapshot)."""
    seen = SEEN["write_budget_seen"]
    assert seen["owner"] == WRITE_BUDGET, seen
    assert seen["members after the group scope's write"] == WRITE_BUDGET, seen
    if seen["members after the owner's write"] != WRITE_BUDGET:
        _deviation(
            "query.rate_limit_write set by the tenant's owner does not reach keys homed in other scopes of the "
            "tenant (a group key from keyset-provision reports the _global value)",
            seen,
            "design 02 §1.4 (CC-7) and §3.5 C-1: 'je Tenant überschreibbar', 'nach Tenant-Overlay'; "
            "tests/fakes/ctx_server.py reports one value per key",
        )


def test_provision_at_the_key_limit_writes_no_env_line(world, host, monkeypatch):
    tenant = world["tenant_id"]
    must(
        manage(ADMIN, {"action": "tenant-limit-set", "id": tenant, "data": {"max_scopes": 1000, "max_keys": 0}}),
        "limit",
    )
    try:
        raw = manage(
            world["owner"],
            {
                "action": "keyset-provision",
                "data": {
                    "scopes": ["dlate-k"],
                    "keys": [{"label": "s3-late", "home_scope": "dlate-k", "allowed_scopes": []}],
                },
            },
        )
        _note("keyset_provision_at_limit", {"status": raw[0], "body": raw[1]})
        if raw[0] == 429 and "code" not in raw[1]:
            _deviation(
                "keyset-provision past max_keys answers 429 without a code (limit, count, requested)",
                raw[1],
                "tests/fakes/ctx_server.py: 429 with code rate_limit, error max_keys",
            )
        monkeypatch.setenv("CTX_S3_TENANT_ADMIN", world["owner"])
        monkeypatch.setenv("CTX_BASE_URL", URL)
        rc, out = _provision(world["homes"]["late"], SERVER_A, "late", "late")
        assert rc != 0, out
        assert "nothing was created" in out, out
        env = world["homes"]["late"] / ".env"
        assert not env.exists() or "CTX_KEY_111_LATE" not in env.read_text(encoding="utf-8")
        assert world["owner"] not in out + _texts(world["homes"]["late"])
    finally:
        must(
            manage(ADMIN, {"action": "tenant-limit-set", "id": tenant, "data": {"max_scopes": 1000, "max_keys": 1000}}),
            "limit back",
        )


# -- P-A: the strict proof against the real whoami -------------------------------------------------


def _expect(world, **overrides: Any):
    scopes = world["scopes"]
    values = {
        "narrowing": nar.Narrowing(read=(scopes["kA"],)),
        "strict": True,
        "tenant": SLUG,
        "label": nar.expected_label("discord", SERVER_A, "members"),
        "env_names": ("CTX_KEY_111_MEMBERS",),
        "platform_toolsets": ("web",),
        "scope_id": SERVER_A,
        "write": scopes["membersA"],
    }
    values.update(overrides)
    return nar.Expect(**values)


def _raws(key: str, read: tuple[str, ...], base: str = URL) -> tuple[Mapping[str, Any], Mapping[str, Any]]:
    nar.reset_proofs()
    reader = CtxClient(base, key, timeout=10, narrowing=nar.Narrowing(read=read))
    return nar.whoami_raw(reader, narrowed=True, budget_s=10), nar.whoami_raw(reader, narrowed=False, budget_s=10)


def test_strict_proof_holds_for_the_provisioned_key(world, host):
    scopes = world["scopes"]
    narrowed, plain = _raws(world["keys"]["members"], (scopes["kA"],))
    _note("whoami_members_narrowed", {k: v for k, v in narrowed.items() if k not in ("api_key_id", "principal_id")})
    assert narrowed["narrowed"] == {"read": [scopes["kA"]], "write": ""}
    assert narrowed["read_scopes"] == [scopes["kA"]] and narrowed["write_scopes"] == []
    verdict = nar.evaluate(narrowed, plain, _expect(world))
    assert verdict.ok and verdict.failed == (), verdict


@pytest.mark.parametrize(
    ("rule", "override"),
    [
        ("E2", {"tenant": "s3x"}),
        ("E4", {"label": "hermes:discord:111:mods"}),
        ("E3", {"write": "write-scope-of-another-group"}),
        ("E5", {"narrowing": None}),
        ("E7", {"env_names": ("CTX_KEY_111_MEMBERS", "CTX_KEY_222_MEMBERS_B"), "platform_toolsets": ("web", "file")}),
    ],
)
def test_each_broken_expectation_fails_its_rule(world, host, rule, override):
    scopes = world["scopes"]
    if override.get("narrowing", 1) is None:
        override = {"narrowing": nar.Narrowing(read=(scopes["kA"], scopes["membersA"]))}
    if override.get("write") == "write-scope-of-another-group":
        override = {"write": scopes["kA"]}
    narrowed, plain = _raws(world["keys"]["members"], (scopes["kA"],))
    verdict = nar.evaluate(narrowed, plain, _expect(world, **override))
    assert not verdict.ok and rule in verdict.failed, verdict


def _member_key(world, label: str, **data: Any) -> str:
    scopes = world["scopes"]
    body = {"label": label, "home_scope": scopes["membersA"], "allowed_scopes": [scopes["kA"]], **data}
    return str(must(manage(world["owner"], {"action": "api-key-create", "data": body}), label)["api_key"])


def test_a_key_without_required_narrowing_fails_e2(world, host):
    key = _member_key(world, "hermes:discord:111:opt")
    narrowed, plain = _raws(key, (world["scopes"]["kA"],))
    assert plain["scope_narrowing"] == "optional"
    verdict = nar.evaluate(narrowed, plain, _expect(world, label="hermes:discord:111:opt"))
    assert verdict.failed == ("E2",), verdict


def test_a_key_reading_more_than_the_group_fails_e3(world, host):
    scopes = world["scopes"]
    key = _member_key(
        world, "hermes:discord:111:wide", allowed_scopes=[scopes["kA"], scopes["kB"]], scope_narrowing="required"
    )
    narrowed, plain = _raws(key, (scopes["kA"],))
    verdict = nar.evaluate(narrowed, plain, _expect(world, label="hermes:discord:111:wide"))
    assert verdict.failed == ("E3",), verdict


def test_an_owner_or_server_admin_key_fails_e2(world, host):
    narrowed, plain = _raws(world["owner"], (_full("main"),))
    assert narrowed["admin"] is False and narrowed["role"] == "member", "a narrowed request is never an admin request"
    verdict = nar.evaluate(narrowed, plain, _expect(world, narrowing=nar.Narrowing(read=(_full("main"),))))
    assert "E2" in verdict.failed, verdict
    narrowed, plain = _raws(ADMIN, ("private",))
    verdict = nar.evaluate(narrowed, plain, _expect(world, narrowing=nar.Narrowing(read=("private",))))
    assert "E2" in verdict.failed and plain["admin"] is True, verdict


def test_a_narrowing_outside_the_key_is_refused_by_the_server(world, host):
    scopes = world["scopes"]
    with pytest.raises(CtxApiError) as caught:
        _raws(world["keys"]["members"], (scopes["kA"], scopes["modsA"]))
    assert caught.value.status == 403 and caught.value.code == "scope_denied", caught.value


@pytest.mark.parametrize("way", ["answer loses the echo", "request loses the narrowing"])
def test_a_proxy_that_loses_the_narrowing_ends_the_client(world, host, way):
    scopes = world["scopes"]
    kwargs = {"strip_response_echo": True} if way.startswith("answer") else {"strip_request_narrowing": True}
    with proxy(**kwargs) as fwd:
        nar.reset_proofs()
        reader = CtxClient(fwd.url, world["keys"]["members"], timeout=10, narrowing=nar.Narrowing(read=(scopes["kA"],)))
        with pytest.raises(CtxApiError) as caught:
            nar.whoami_raw(reader, narrowed=True, budget_s=10)
        assert caught.value.code == "narrowing_lost", caught.value
        assert reader.narrowing_lost
        with pytest.raises(CtxApiError):
            reader.search(PROBE)
        assert len(fwd.seen) == 1, f"after a lost narrowing the client asks nothing: {fwd.seen}"


def test_access_check_against_the_real_server(world, host):
    scopes = world["scopes"]
    fields = ["key=CTX_KEY_111_MEMBERS", f"tenant={SLUG}", f"read={scopes['kA']}", f"write={scopes['membersA']}"]
    home = str(world["homes"]["members"])
    out = io.StringIO()
    with contextlib.redirect_stdout(out):
        rc = cli.run_access(
            ["check", "--server", "discord:111", "--group", "members", *(f"--field={f}" for f in fields)],
            hermes_home=home,
        )
    assert rc == 0, out.getvalue()
    # The key of this profile checked as if another profile served the group: the label differs (E4).
    bad = io.StringIO()
    with contextlib.redirect_stdout(bad):
        rc = cli.run_access(
            [
                "check",
                "--server",
                "discord:111",
                "--group",
                "members",
                "--profile",
                "mods",
                *(f"--field={f}" for f in fields),
            ],
            hermes_home=home,
        )
    assert rc == 1 and "E4" in bad.getvalue() and "hermes:discord:111:mods" in bad.getvalue(), bad.getvalue()
    # A tenant the read scopes do not belong to is refused before any request (E1, the field forms).
    other = io.StringIO()
    with contextlib.redirect_stdout(other):
        rc = cli.run_access(
            [
                "check",
                "--server",
                "discord:111",
                "--group",
                "members",
                *(f"--field={f}" for f in fields),
                "--field=tenant=s3x",
            ],
            hermes_home=home,
        )
    assert rc == 1 and "E1" in other.getvalue(), other.getvalue()


# -- the echo on the allowed routes, the refusal on the others (C-1 seen by the plugin's client) ----


def test_every_route_the_plugin_uses_carries_the_echo(world, host):
    scopes, blocks, key = world["scopes"], world["blocks"], world["keys"]["members"]
    reader = CtxClient(URL, key, timeout=30, narrowing=nar.Narrowing(read=(scopes["kA"],)))
    found = reader.search(PROBE, limit=20)
    ids = {str(row.get("id")) for row in found.get("results", [])}
    assert blocks["kA1"] in ids and not ids & {blocks[n] for n in ("modsA", "membersA", "kB", "main")}, found
    assert str(reader.get_block(blocks["kA1"]).get("block", {}).get("id")) == blocks["kA1"]
    missing = reader.get_block(blocks["modsA"])
    assert missing.get("success") is False, f"a block outside the narrowing is not found: {missing}"
    entries = reader.get_blocks(
        [blocks["kA1"], blocks["modsA"], blocks["membersA"], blocks["kB"], blocks["main"], "zz"]
    )
    _note("get_blocks_entries", entries[1:])
    assert entries[0].get("id") == blocks["kA1"] and entries[0].get("scope") == scopes["kA"]
    assert [e.get("code") for e in entries[1:5]] == ["not_found"] * 4, entries
    if entries[5].get("code") != "not_found":
        _deviation(
            "get with ids: an id that is no UUID or prefix answers its own entry code",
            entries[5],
            "tests/fakes/ctx_server.py: every miss is not_found",
        )
    answered = reader.query(f"house rules {PROBE}")
    assert not reader.narrowing_lost, answered
    writer = CtxClient(
        URL, key, timeout=30, narrowing=nar.Narrowing(read=(scopes["membersA"],), write=scopes["membersA"])
    )
    stored = writer.store(category="learnings", title="written narrowed", content=f"a narrowed write {PROBE}")
    assert stored.get("block", {}).get("scope") == scopes["membersA"], stored
    status, body, head = manage(key, {"action": "type-list"}, narrow(scopes["kA"]))
    assert status == 200 and head.get(nar.HEADER_NARROWED) == f"{scopes['kA']};", (status, body)


def test_routes_and_actions_outside_the_list_are_refused_narrowed(world, host):
    scopes, key = world["scopes"], world["keys"]["members"]
    seen = {}
    for method, path, body in (
        ("POST", "/api/recent", {}),
        ("POST", "/api/store/batch", {"items": []}),
        ("POST", "/mcp", {"jsonrpc": "2.0", "id": 1, "method": "tools/list"}),
    ):
        status, answer, head = call(method, path, key, body, narrow(scopes["kA"]))
        seen[path] = (status, answer.get("code"), head.get(nar.HEADER_NARROWED))
        assert (status, answer.get("code")) == (403, "scope_narrowing_route"), (path, status, answer)
    for action in ("purge", "update", "api-key-list"):
        status, answer, head = manage(key, {"action": action, "id": world["blocks"]["kA1"]}, narrow(scopes["kA"]))
        seen[action] = (status, answer.get("code"), head.get(nar.HEADER_NARROWED))
        assert status == 403, (action, status, answer)
    status, answer, head = call(
        "POST",
        "/api/store",
        key,
        {"category": "learnings", "title": "x", "content": "y", "scope": scopes["kA"]},
        narrow(scopes["kA"], scopes["kA"]),
    )
    seen["store into a read-only scope"] = (status, answer.get("code"), head.get(nar.HEADER_NARROWED))
    assert status == 403, (status, answer)
    _note("refusals_narrowed", seen)
    echoed = {what: echo for what, (_s, _c, echo) in seen.items() if echo}
    if echoed:
        _deviation(
            "refusals after an accepted narrowing carry the echo X-Context-Narrowed (non-2xx)",
            echoed,
            "S1 contract §5 ('answers outside 2xx carry no echo'); tests/fakes/ctx_server.py echoes a handler's "
            "refusal as the server does and leaves the route refusal without, as the server does",
        )


# -- P-C: the group binding reads only its read set and writes only its write scope ---------------


def _member_fields(world, **extra: Any) -> dict[str, Any]:
    scopes = world["scopes"]
    return {"key": "CTX_KEY_111_MEMBERS", "tenant": SLUG, "read": [scopes["kA"]], "write": scopes["membersA"], **extra}


def _settings(home: Path, text: str) -> None:
    (home / "config.yaml").write_text(
        TOOLSETS + "memory:\n  ctx_checkpoint:\n    ungoverned: local\n    prefetch_mode: search\n" + text,
        encoding="utf-8",
    )


def _member_provider(world, fields: Mapping[str, Any]):
    home = world["homes"]["members"]
    provider = Provider(config={"transport": "rest", "memory": True})
    provider.initialize(
        "s3-session",
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(
            scope_id=SERVER_A, group="members", group_restricted=True, fields=fields, restricted_profile=True
        ),
    )
    return provider


def _messages(n: int = 8, tag: str = "m") -> list[dict[str, str]]:
    return [
        {"role": "user" if i % 2 == 0 else "assistant", "content": f"{tag} turn {i:03d} " + f"{tag}word " * 200}
        for i in range(n)
    ]


def test_group_binding_reads_only_its_read_set(world, host):
    blocks, scopes = world["blocks"], world["scopes"]
    _settings(world["homes"]["members"], "    restricted_allow: [recall]\n")
    provider = _member_provider(world, _member_fields(world, recall=True))
    assert provider._active, provider._access_off
    text = provider.prefetch(f"house rules {PROBE}")
    assert "House rules of server A" in text, text  # recall in search mode lists titles
    for foreign in ("Moderator notes", "Member chatter", "Server B plans", "Owner notes"):
        assert foreign not in text, (foreign, text)
    got = provider.handle_tool_call("ctx_get", {"block_id": blocks["modsA"]})
    assert "Only moderators" not in got and ('"error"' in got or "not found" in got.lower()), got
    assert "Be kind to each other" in provider.handle_tool_call("ctx_get", {"block_id": blocks["kA1"]})
    searched = provider.handle_tool_call("ctx_search", {"query": PROBE})
    assert "House rules" in searched
    for foreign in ("Moderator notes", "Member chatter", "Server B plans", "Owner notes"):
        assert foreign not in searched, (foreign, searched)
    names = [s.get("name") for s in provider.get_tool_schemas()]
    assert "ctx_store" not in names
    entries = provider._group.read_client.get_blocks([blocks["kA1"], blocks["modsA"], blocks["membersA"], blocks["kB"]])
    assert [e.get("code") for e in entries] == [None, "not_found", "not_found", "not_found"], entries
    assert entries[0].get("scope") == scopes["kA"]
    rows = st.read_access(str(world["homes"]["members"]))
    bound = [r for r in rows if str(r.get("scope_id")) == SERVER_A or "111" in json.dumps(r)]
    assert bound and bound[-1].get("state") == "bound", rows
    assert world["keys"]["members"] not in _texts(world["homes"]["members"] / "ctx_state")


def test_group_capture_writes_only_its_write_scope_and_follows_the_write_budget(world, host, monkeypatch):
    scopes = world["scopes"]
    _settings(world["homes"]["members"], "    restricted_allow: [recall, capture]\n")
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    provider = _member_provider(world, _member_fields(world, capture=True))
    assert provider._active, provider._access_off
    writer = provider._group.write_client
    answers: list[Mapping[str, Any]] = []
    inner = writer.store

    def recording_store(*args: Any, **kwargs: Any) -> Any:
        answer = inner(*args, **kwargs)
        answers.append(answer)
        return answer

    monkeypatch.setattr(writer, "store", recording_store)
    receipt = provider.on_pre_compress(_messages(), require_checkpoint=True)
    assert receipt, "the chain was written"
    assert provider._rate_limit_write == WRITE_BUDGET, provider._rate_limit_write
    assert cp.window_writes(80, provider._rate_limit_write) == WRITE_BUDGET - 3
    assert provider._chain_writer is not None and provider._chain_writer.rate_limit_write == WRITE_BUDGET
    ids = [str((a.get("block") or {}).get("id") or a.get("existing_id") or "") for a in answers]
    assert answers and all(ids), answers
    reader = world["keys"]["w-membersA"]
    for block_id in ids:
        status, body, _ = manage(reader, {"action": "get", "id": block_id})
        block = body.get("block") or {}
        assert status == 200 and block.get("scope") == scopes["membersA"], (block_id, body)
        assert {"server:discord:111", "group:members"} <= set(block.get("tags") or []), block.get("tags")
    _note("chain", {"writes": len(answers), "receipt": str(receipt)[:200]})


def test_group_without_fields_in_a_restricted_profile_sends_nothing(world, host):
    with proxy() as fwd:
        host.secrets.set_base({"CTX_BASE_URL": fwd.url, "CTX_KEY_111_MEMBERS": world["keys"]["members"]})
        home = world["homes"]["members"]
        provider = Provider(config={"transport": "rest", "memory": True})
        provider.initialize(
            "s3-off",
            hermes_home=str(home),
            platform="discord",
            agent_context="primary",
            **ah.v5_kwargs(scope_id=SERVER_A, group="members", group_restricted=True, restricted_profile=True),
        )
        assert provider.prefetch(PROBE) == "" and provider.get_tool_schemas() == []
        assert fwd.seen == []


# -- P-D: the base-block hook over the real multi-id get --------------------------------------------


def test_base_blocks_come_in_one_get_and_skip_what_the_group_may_not_read(world, host, monkeypatch):
    blocks = world["blocks"]
    home = world["homes"]["members"]
    _settings(home, "")
    monkeypatch.setenv("HERMES_HOME", str(home))
    order = [blocks[n] for n in ("kA1", "modsA", "membersA", "kB", "kA2", "main")]
    with proxy() as fwd:
        host.secrets.set_base({"CTX_BASE_URL": fwd.url, "CTX_KEY_111_MEMBERS": world["keys"]["members"]})
        fields = {"ctx_checkpoint": _member_fields(world, base_blocks=order)}
        kwargs = ah.hook_kwargs(scope_id=SERVER_A, group="members", profile="members", fields=fields)
        outcome = asyncio.run(ah.ainvoke_hook_callback(bb.on_access_group_fields, **kwargs))
        assert outcome.answered, outcome.error
        text = (outcome.result or {}).get("prompt", "")
        assert text.startswith(bb.HEADING), outcome.result
        assert text.index("### House rules of server A") < text.index("### FAQ of server A")
        for foreign in ("Moderator notes", "Member chatter", "Server B plans", "Owner notes"):
            assert foreign not in text, (foreign, text)
        gets = [row for row in fwd.seen if row[2].startswith("get")]
        assert [row[2] for row in gets] == ["get+ids"], fwd.seen
        _note("hook_requests", list(fwd.seen))

        fwd.seen.clear()
        none = asyncio.run(
            ah.ainvoke_hook_callback(
                bb.on_access_group_fields,
                **ah.hook_kwargs(scope_id=SERVER_A, group="members", profile="members", fields={}),
            )
        )
        assert none.answered and none.result is None and fwd.seen == []


def test_a_base_block_of_the_write_scope_is_left_out_though_the_server_returns_it(world, host, monkeypatch):
    """E6 as the second line: an unrestricted group whose read set holds its own write scope gets that
    scope's block from the server (the narrowing allows it) and the hook still leaves it out."""
    blocks, scopes = world["blocks"], world["scopes"]
    home = world["homes"]["members"]
    _settings(home, "")
    monkeypatch.setenv("HERMES_HOME", str(home))
    reader = CtxClient(
        URL, world["keys"]["members"], timeout=30, narrowing=nar.Narrowing(read=(scopes["kA"], scopes["membersA"]))
    )
    served = reader.get_blocks([blocks["membersA"]])
    assert served[0].get("scope") == scopes["membersA"], "the server hands the write scope's block out"
    fields = {
        "ctx_checkpoint": _member_fields(
            world, read=[scopes["kA"], scopes["membersA"]], base_blocks=[blocks["kA1"], blocks["membersA"]]
        )
    }
    kwargs = ah.hook_kwargs(scope_id=SERVER_A, group="ops", restricted=False, profile="members", fields=fields)
    outcome = asyncio.run(ah.ainvoke_hook_callback(bb.on_access_group_fields, **kwargs))
    assert outcome.answered, outcome.error
    text = (outcome.result or {}).get("prompt", "")
    assert "House rules of server A" in text and "Member chatter" not in text, text


# -- the coupling of a tenant grant (design 02 §3.4): every restricted binding of the tenant off ----


def test_an_incoming_tenant_grant_turns_every_restricted_binding_off(world, host):
    other = must(manage(ADMIN, {"action": "tenant-create", "data": {"slug": "s3g", "display_name": "S3 grant"}}), "s3g")
    grant = must(
        manage(
            ADMIN,
            {
                "action": "tenant-grant-create",
                "data": {"grantee_tenant": world["tenant_id"], "granted_scope": other["scope"]},
            },
        ),
        "grant",
    )
    grant_id = str(grant.get("id") or (grant.get("grant") or {}).get("id") or "")
    try:
        scopes = world["scopes"]
        narrowed, plain = _raws(world["keys"]["members"], (scopes["kA"],))
        assert other["scope"] in plain["read_scopes"], plain
        verdict = nar.evaluate(narrowed, plain, _expect(world))
        assert verdict.failed == ("E3",), verdict
        _settings(world["homes"]["members"], "    restricted_allow: [recall]\n")
        nar.reset_proofs()
        provider = _member_provider(world, _member_fields(world, recall=True))
        assert not provider._active and "E3" in str(provider._access_off), provider._access_off
    finally:
        if grant_id:
            must(manage(ADMIN, {"action": "tenant-grant-delete", "id": grant_id}), "grant delete")
        _note("tenant_grant_answer", grant)


# -- a server without C-1 (CTX_S3_SERVER=before-c1, v5.94.0): every group binding fails closed ------
# Design 02 §3.7 row "ctx-Server ohne C-1" and §7.1 "Landung": the plugin lands before the server; a
# group then never binds (no echo, E5), the hook gives no prompt, provision creates nothing.

old_server = pytest.mark.skipif(not BEFORE_C1, reason="CTX_S3_SERVER=before-c1 names a server without C-1")


@pytest.fixture(scope="module")
def old_world(tmp_path_factory):
    made = must(manage(ADMIN, {"action": "tenant-create", "data": {"slug": SLUG, "display_name": "S3 old"}}), "tenant")
    owner = str(made["owner_key"])
    must(manage(owner, {"action": "scope-create", "data": {"name": "d33-k"}}), "scope")
    key = must(
        manage(
            owner,
            {
                "action": "api-key-create",
                "data": {
                    "label": "hermes:discord:111:members",
                    "home_scope": _full("main"),
                    "allowed_scopes": [_full("d33-k")],
                },
            },
        ),
        "member key",
    )["api_key"]
    home = tmp_path_factory.mktemp("s3-old") / "profiles" / "members"
    home.mkdir(parents=True)
    (home / "config.yaml").write_text(
        TOOLSETS + "memory:\n  ctx_checkpoint:\n    ungoverned: local\n    restricted_allow: [recall]\n",
        encoding="utf-8",
    )
    return {"owner": owner, "key": str(key), "home": home}


@pytest.fixture
def old_host(old_world, monkeypatch):
    nar.reset_proofs()
    bb.reset_state()
    monkeypatch.setenv("no_proxy", "127.0.0.1,localhost")
    monkeypatch.setenv("NO_PROXY", "127.0.0.1,localhost")
    yield ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": URL, "CTX_KEY_111_MEMBERS": old_world["key"]})
    nar.reset_proofs()
    bb.reset_state()


def _old_fields(**extra: Any) -> dict[str, Any]:
    return {"key": "CTX_KEY_111_MEMBERS", "tenant": SLUG, "read": [_full("d33-k")], "write": _full("main"), **extra}


@old_server
def test_before_c1_a_group_never_binds_and_reads_nothing(old_world, old_host):
    with proxy() as fwd:
        old_host.secrets.set_base({"CTX_BASE_URL": fwd.url, "CTX_KEY_111_MEMBERS": old_world["key"]})
        provider = Provider(config={"transport": "rest", "memory": True})
        provider.initialize(
            "s3-old",
            hermes_home=str(old_world["home"]),
            platform="discord",
            agent_context="primary",
            **ah.v5_kwargs(scope_id=SERVER_A, group="members", group_restricted=True, fields=_old_fields(recall=True)),
        )
        assert not provider._active, "no binding without the server's echo"
        _note("before_c1_off_reason", str(provider._access_off))
        proofs = list(fwd.seen)
        assert proofs and all(path == "/api/whoami" for _m, path, _a, _r in proofs), proofs
        fwd.seen.clear()
        assert provider.prefetch(PROBE) == "" and provider.get_tool_schemas() == []
        assert '"error"' in provider.handle_tool_call("ctx_search", {"query": PROBE})
        assert fwd.seen == [], fwd.seen


@old_server
def test_before_c1_the_hook_gives_no_prompt(old_world, old_host, monkeypatch):
    monkeypatch.setenv("HERMES_HOME", str(old_world["home"]))
    fields = {"ctx_checkpoint": _old_fields(base_blocks=["01a249c1-fb49-7e58-aade-b73d08a5f322"])}
    with proxy() as fwd:
        old_host.secrets.set_base({"CTX_BASE_URL": fwd.url, "CTX_KEY_111_MEMBERS": old_world["key"]})
        kwargs = ah.hook_kwargs(scope_id=SERVER_A, group="members", profile="members", fields=fields)
        outcome = asyncio.run(ah.ainvoke_hook_callback(bb.on_access_group_fields, **kwargs))
        assert not (outcome.answered and outcome.result), outcome
        assert not [row for row in fwd.seen if row[1] != "/api/whoami"], fwd.seen
        _note(
            "before_c1_hook", {"answered": outcome.answered, "error": repr(outcome.error), "requests": list(fwd.seen)}
        )


@old_server
def test_before_c1_provision_creates_nothing(old_world, old_host, monkeypatch, tmp_path):
    home = tmp_path / "profiles" / "late"
    home.mkdir(parents=True)
    monkeypatch.setenv("CTX_S3_TENANT_ADMIN", old_world["owner"])
    monkeypatch.setenv("CTX_BASE_URL", URL)
    rc, out = _provision(home, SERVER_A, "late", "late")
    assert rc != 0 and "nothing was created" in out, out
    assert not (home / ".env").exists() or "CTX_KEY_111_LATE" not in (home / ".env").read_text(encoding="utf-8")
    _note("before_c1_provision", out)
