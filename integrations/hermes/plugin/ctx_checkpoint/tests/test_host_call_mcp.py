"""GottZ/ctx#299, point 3: a ctx call the checkpoint gives up on ends in Hermes as well.

The plugin bounds every checkpoint call by its remaining budget. Through the tool dispatch it can
only stop waiting: Hermes' MCP handler keeps running the call under the server entry's RPC lock
until the entry's own tool timeout (300 s by default), so the next compaction's first call — the
head search — waits behind it and fails as well, although the server would answer at once. With
the operator's grant (``plugins.entries.ctx_checkpoint.mcp_allowlist``) the bounded calls go
through Hermes' ``PluginContext.call_mcp(server, tool, args, timeout)``, which builds the handler
with the caller's timeout and cancels the call on Hermes' MCP loop when it runs out.

The first group runs that against Hermes' own code: the memory plugin loader's provider collector
hands ``register()`` its context, and every call runs through Hermes' ``_make_tool_handler``
(``_hermes_mcp_runtime`` names the module) on Hermes' MCP event loop under the entry's ``asyncio.Lock`` — the handler
the tool registry dispatches to, and the one ``call_mcp`` builds. Only the server session is a
stand-in: a tiny ctx whose ``call_tool`` can be told to never answer.
"""

from __future__ import annotations

import asyncio
import importlib.util
import json
import re
import sys
import threading
import time
import types
from pathlib import Path

import pytest

_PROVIDER_PATH = Path(__file__).resolve().parents[1] / "__init__.py"
_SPEC = importlib.util.spec_from_file_location(
    "ctx_checkpoint_host_call", _PROVIDER_PATH, submodule_search_locations=[str(_PROVIDER_PATH.parent)]
)
assert _SPEC is not None and _SPEC.loader is not None
_MODULE = importlib.util.module_from_spec(_SPEC)
sys.modules[_SPEC.name] = _MODULE
_SPEC.loader.exec_module(_MODULE)
CtxCheckpointMemoryProvider = _MODULE.CtxCheckpointMemoryProvider
CtxCheckpointError = _MODULE.CtxCheckpointError
mcp_tool_name = sys.modules[f"{_SPEC.name}.memory.mcp_client"].mcp_tool_name

_ANSWERS = json.loads(
    (Path(__file__).resolve().parents[1] / "memory" / "tests" / "mcp_answers.json").read_text(encoding="utf-8")
)
_STORE_ANSWERS = _ANSWERS["store"]
ENTRY_TOOL_TIMEOUT_S = 30.0  # the entry's own tool timeout (Hermes' default is 300 s)
TOOLS = ("search", "get", "store", "query")
# The arguments the tools declared in ctx releases, read from their tags; the last one is the newest.
RELEASES = json.loads(
    (Path(__file__).resolve().parents[1] / "memory" / "tests" / "mcp_arguments.json").read_text(encoding="utf-8")
)["releases"]
NEWEST = list(RELEASES)[-1]
BEFORE_FIELDS = "v5.70.0"
_ARGUMENT_TYPES = {
    "limit": {"type": "integer"},
    "metadata": {"type": "object"},
    "synthesize": {"type": "boolean"},
    "include_content": {"type": "boolean"},
    **{n: {"type": "array", "items": {"type": "string"}} for n in ("tags", "types", "types_exclude", "fields")},
}


SCOPE = "private"


def _hermes_refuses_undeclared() -> bool:
    """Whether the running Hermes checks a closed schema itself (since v0.23.2)."""
    return importlib.util.find_spec("tools.arg_validation") is not None


def _hermes_tool_schema(release: str, tool: str) -> dict:
    """A ctx tool as Hermes registers it, through Hermes' own conversion: ctx closes its schemas
    (``additionalProperties: false``), and since v0.23.2 Hermes refuses an argument they do not declare itself,
    before the call reaches ctx (``tools/arg_validation.py``). A fixture with an open schema does not show that."""
    try:
        from tools.mcp.schema import _convert_mcp_schema
    except ImportError:
        from tools.mcp_tool_schema import _convert_mcp_schema
    declared = {name: dict(_ARGUMENT_TYPES.get(name, {"type": "string"})) for name in RELEASES[release][tool]}
    schema = {"type": "object", "properties": declared, "additionalProperties": False}
    return _convert_mcp_schema(
        "ctx", types.SimpleNamespace(name=tool, description=f"ctx {tool}", inputSchema=schema, input_schema=schema)
    )


class TinyCtx:
    """ctx's search/get/store over a dict, answering like its MCP tools (the store texts are the ones
    go/internal/handler/mcp_checkpoint_answers_integration_test.go pins)."""

    def __init__(self) -> None:
        self.blocks: dict[tuple[str, str], dict] = {}
        self.release = NEWEST
        self.leaves_out_checkpoints = False  # search.leave_out_never_ranked: of a text search without types
        self.counter = 0
        self.calls: list[tuple[str, dict]] = []

    def answer(self, tool: str, args: dict) -> tuple[bool, str]:
        self.calls.append((tool, dict(args)))
        unknown = [name for name in args if name not in RELEASES[self.release][tool]]
        if unknown:  # the go-sdk's schema validation
            names = " ".join(f'"{name}"' for name in unknown)
            return True, f'validating "arguments": validating root: unexpected additional properties [{names}]'
        if tool == "store":
            key = (args["category"], args["title"])
            stored = self.blocks.get(key)
            incoming = {k: args.get(k) for k in ("content", "tags", "sensitivity", "type", "metadata")}
            if stored is not None and all(stored.get(k) == v for k, v in incoming.items()):
                return False, _STORE_ANSWERS["no_change"].format(title=args["title"], id=stored["id"], category=key[0])
            if stored is None:
                self.counter += 1
                stored = self.blocks[key] = {"id": f"019f7000-0000-7000-8000-{self.counter:012d}"}
            stored.update(incoming, title=args["title"], category=args["category"])
            return False, _STORE_ANSWERS["stored"].format(title=args["title"], id=stored["id"], category=key[0])
        if tool == "search":
            if self.release in ("v5.35.0", "v5.52.0") and "checkpoint" in (args.get("types") or []):
                return True, _ANSWERS["search"]["types_refused"]
            if self.leaves_out_checkpoints and args.get("query") and not args.get("types"):
                return False, "null"
            tags, words = set(args.get("tags") or []), args.get("query", "")
            root = args.get("root_session")
            if root and args.get("types") != ["checkpoint"]:
                return (
                    True,
                    'root_session searches the checkpoint blocks of one session: send it with types ["checkpoint"]',
                )
            own = [b for b in self.blocks.values() if (b.get("metadata") or {}).get("root_session_id") == root]
            of_root = {b["id"] for b in own} | {i for b in own for i in b["metadata"].get("source_block_ids") or ()}
            rows = [
                {"id": b["id"], "title": b["title"], "category": b["category"], "type": "checkpoint", "scope": SCOPE}
                for b in self.blocks.values()
                if args.get("title", b["title"]) == b["title"]
                and (words in b["title"] or words in b["content"])
                and (not root or b["id"] in of_root)
                and tags <= set(b.get("tags") or [])
            ]
            return False, json.dumps(rows[: int(args.get("limit") or 10)])
        if tool == "get":
            for b in self.blocks.values():
                if b["id"] == args["id"]:
                    keys = ("id", "title", "category", "content", "metadata", "scope")
                    keys = [k for k in keys if k == "id" or k in args.get("fields", keys)]
                    text = json.dumps({k: {**b, "scope": SCOPE}.get(k) for k in keys}, indent=2, ensure_ascii=False)
                    # as Go renders it (json.MarshalIndent)
                    for char in "<>&":
                        text = text.replace(char, f"\\u{ord(char):04x}")
                    return False, text
            return True, "block not found"
        if tool == "query" and args.get("synthesize") is False:
            return False, json.dumps({"confidence": "", "sources": []})
        return True, f"unknown tool {tool}"

    def heads(self) -> list[dict]:
        return [b for b in self.blocks.values() if b["title"].startswith("Compaction checkpoint head")]


class HangingSession:
    """The MCP client session of the entry: ``call_tool`` answers through TinyCtx, except that the
    next ``hang`` calls never answer (a server that stopped responding; cancellable)."""

    def __init__(self, ctx: TinyCtx) -> None:
        self.ctx = ctx
        self.hang = 0
        self.hung = 0

    async def call_tool(self, name, arguments=None, **_kwargs):
        if self.hang:
            self.hang -= 1
            self.hung += 1
            await asyncio.Event().wait()
        is_error, text = self.ctx.answer(name, dict(arguments or {}))
        return types.SimpleNamespace(
            content=[types.SimpleNamespace(type="text", text=text)], isError=is_error, structuredContent=None, meta=None
        )


def _hermes_mcp_runtime() -> types.SimpleNamespace:
    """Where the running Hermes keeps its MCP client: the handler factory, the loop's start and stop, whether
    it runs, and the registries this suite fills (``servers``, ``trust_levels``, ``read_only_hints``) or empties
    (``breaker``: owner and attribute of each). Three layouts (GottZ/ctx#579): since Hermes 1.0.0 one typed
    store (``tools/mcp/models.py`` ``MCPRuntimeStore``) behind ``tools/mcp/{handlers,runtime}.py``; in 0.23.6
    module globals in ``tools/mcp/client.py`` beside ``tools/mcp/loop.py``; before that in
    ``tools/mcp_tool.py`` beside ``tools/mcp_tool_{handlers,loop}.py``. A Hermes with none of them fails the
    tests here: the plugin's bounded calls run through this very code."""
    try:
        from tools.mcp import handlers, runtime
        from tools.mcp.models import get_runtime_store
    except ImportError:
        pass
    else:
        store = get_runtime_store()
        return types.SimpleNamespace(
            make_handler=handlers._make_tool_handler,
            ensure_loop=runtime._ensure_mcp_loop,
            stop_loop=runtime._stop_mcp_loop,
            running=lambda: store.loop is not None and store.loop.is_running(),
            servers=store.servers,
            trust_levels=store.trust_levels,
            read_only_hints=store.tool_read_only_hints,
            breaker=[(store, name) for name in ("error_counts", "breaker_opened_at", "errors_all_application")],
        )
    try:
        from tools.mcp import client, handlers, loop
    except ImportError:
        from tools import mcp_tool as client
        from tools import mcp_tool_handlers as handlers
        from tools import mcp_tool_loop as loop
    names = ("_server_error_counts", "_server_breaker_opened_at", "_server_errors_all_application")
    return types.SimpleNamespace(
        make_handler=handlers._make_tool_handler,
        ensure_loop=loop._ensure_mcp_loop,
        stop_loop=loop._stop_mcp_loop,
        running=lambda: client._mcp_loop is not None and client._mcp_loop.is_running(),
        servers=client._servers,
        trust_levels=client._server_trust_levels,
        read_only_hints=client._tool_read_only_hints,
        breaker=[(client, name) for name in names],
    )


@pytest.fixture
def hermes_mcp(monkeypatch):
    """Hermes' MCP loop with one connected server entry ``ctx`` (the stand-in session), fresh breaker
    state, and the entry's tools in Hermes' tool registry with the handlers and the closed schemas Hermes
    registers. ``serve(release)``: the entry is a ctx of that release from then on. ``ctx.release`` alone is a ctx
    updated under a running Hermes, which keeps the schemas."""
    runtime = _hermes_mcp_runtime()
    for owner, name in runtime.breaker:
        monkeypatch.setattr(owner, name, {})
    loop_was_running = runtime.running()
    runtime.ensure_loop()
    ctx = TinyCtx()
    session = HangingSession(ctx)
    server = types.SimpleNamespace(session=session, _rpc_lock=asyncio.Lock())
    monkeypatch.setitem(runtime.servers, "ctx", server)
    from tools.registry import registry

    names = [mcp_tool_name("ctx", tool) for tool in TOOLS]

    def serve(release: str) -> None:
        ctx.release = release
        for name, tool in zip(names, TOOLS, strict=True):  # as Hermes registers an entry's tools
            handler = runtime.make_handler("ctx", tool, ENTRY_TOOL_TIMEOUT_S, native_images=True)
            schema = _hermes_tool_schema(release, tool)
            assert schema["name"] == name
            registry.deregister(name)
            registry.register(name=name, toolset="mcp-ctx", schema=schema, handler=handler)

    serve(NEWEST)
    # The first call of a process loads what Hermes' client needs (Hermes 1.0: 1.6 to 2.3 s on a busy host,
    # measured), more than the checkpoint's calls have here: spend that before the test.
    registry.dispatch(mcp_tool_name("ctx", "search"), {"query": "warm-up"})
    ctx.calls.clear()
    yield types.SimpleNamespace(server=server, session=session, ctx=ctx, runtime=runtime, serve=serve)
    for name in names:
        registry.deregister(name)
    if not loop_was_running:
        runtime.stop_loop()  # cancels a call still hanging


def _write_config(home: Path, *, granted: bool, memory: bool = False) -> None:
    config = {
        "mcp_servers": {"ctx": {"url": "https://ctx.example.test/mcp"}},
        "memory": {"provider": "ctx_checkpoint", "ctx_checkpoint": {"mcp_server": "ctx", "api_timeout": 1}},
    }
    if memory:
        config["memory"]["ctx_checkpoint"]["memory"] = True
    if granted:
        config["plugins"] = {"entries": {"ctx_checkpoint": {"mcp_allowlist": ["ctx"]}}}
    (home / "config.yaml").write_text(json.dumps(config), encoding="utf-8")


def _loaded_provider(hermes_mcp, home: Path, session: str = "session-lock"):
    """The provider as Hermes' memory plugin loader collects it (plugins/memory: register(ctx) with
    the provider collector), dispatching through Hermes' tool registry as in production."""
    from plugins.memory import _ProviderCollector

    collector = _ProviderCollector("ctx_checkpoint", register_skills=False)
    collector.collect(_MODULE.register)
    provider = collector.provider
    assert isinstance(provider, CtxCheckpointMemoryProvider)
    provider.initialize(session, platform="cli", hermes_home=str(home))
    return provider


def _turns(tag: str) -> list[dict]:
    return [{"role": "user", "content": f"{tag} " + "x" * 300}, {"role": "assistant", "content": f"{tag} done"}]


def _lock_freed(server, within_s: float = 3.0) -> bool:
    deadline = time.monotonic() + within_s
    while time.monotonic() < deadline:
        if not server._rpc_lock.locked():
            return True
        time.sleep(0.02)
    return False


def test_with_the_grant_an_abandoned_call_frees_the_entry_and_the_next_compaction_passes(
    hermes_mcp, _isolated_hermes_home
):
    _write_config(_isolated_hermes_home, granted=True)
    provider = _loaded_provider(hermes_mcp, _isolated_hermes_home)
    hermes_mcp.session.hang = 1  # the first call of the first compaction never gets an answer

    with pytest.raises(CtxCheckpointError, match="head search failed"):
        provider.on_pre_compress(_turns("first"), require_checkpoint=True)
    assert hermes_mcp.session.hung == 1
    # Hermes cancelled the call at the checkpoint's own timeout: the entry's lock is free again.
    assert _lock_freed(hermes_mcp.server)

    receipt = provider.on_pre_compress(_turns("second"), require_checkpoint=True)

    assert "ctx checkpoint head:" in receipt
    assert len(hermes_mcp.ctx.heads()) == 1


def test_without_the_grant_the_next_compaction_still_meets_the_held_lock(hermes_mcp, _isolated_hermes_home):
    """The behaviour the grant ends, unchanged without it: through the dispatch the abandoned call
    holds the entry until its own tool timeout, and the next compaction's head search waits behind it."""
    _write_config(_isolated_hermes_home, granted=False)
    provider = _loaded_provider(hermes_mcp, _isolated_hermes_home)
    hermes_mcp.session.hang = 1

    with pytest.raises(CtxCheckpointError, match=r"head search failed \[timeout\]"):
        provider.on_pre_compress(_turns("first"), require_checkpoint=True)
    assert hermes_mcp.server._rpc_lock.locked()
    with pytest.raises(CtxCheckpointError, match=r"head search failed \[timeout\]"):
        provider.on_pre_compress(_turns("second"), require_checkpoint=True)
    assert not hermes_mcp.ctx.heads()


def test_register_takes_call_mcp_from_the_plugin_context_behind_the_provider_collector():
    """Hermes hands a memory provider's register() its provider collector, which forwards only
    register_* calls; call_mcp comes from the PluginContext the collector holds for the plugin."""
    from hermes_cli.plugins import PluginContext
    from plugins.memory import _ProviderCollector

    collector = _ProviderCollector("ctx_checkpoint", register_skills=False)
    assert getattr(collector, "call_mcp", None) is None
    call, plugin_id = _MODULE._host_call_mcp(collector)
    assert isinstance(getattr(call, "__self__", None), PluginContext)
    assert call.__func__ is PluginContext.call_mcp
    assert plugin_id == "ctx_checkpoint"


def test_register_takes_call_mcp_only_from_a_real_plugin_context():
    """A PluginContext handed over directly counts; anything else does not: under
    plugins.isolation: host the plugin's context forwards call_mcp to a collector that has none."""
    from unittest.mock import MagicMock

    from hermes_cli.plugins import PluginContext, PluginManifest

    context = PluginContext(PluginManifest(name="ctx_checkpoint_dev", key="ctx_checkpoint_dev"), MagicMock())
    call, plugin_id = _MODULE._host_call_mcp(context)
    assert call.__func__ is PluginContext.call_mcp and plugin_id == "ctx_checkpoint_dev"

    def call_mcp(server, tool, arguments=None, timeout=30):
        return {"ok": True, "result": ""}

    forwarding = types.SimpleNamespace(call_mcp=call_mcp, plugin_id="ctx_checkpoint")  # the plugin host's proxy
    assert _MODULE._host_call_mcp(forwarding) == (None, "")
    assert _MODULE._host_call_mcp(types.SimpleNamespace()) == (None, "")

    def broken():
        raise RuntimeError("no plugin manager")

    assert _MODULE._host_call_mcp(types.SimpleNamespace(_plugin_context=broken)) == (None, "")


# -- without the grant, on a Hermes without call_mcp, and on a refused grant: as before ---------


class DispatchDouble:
    """ctx behind the tool dispatch, recording every call; ``block`` makes the next head search
    wait (real time) until the test releases it."""

    def __init__(self) -> None:
        self.ctx = TinyCtx()
        self.block_next_search = False
        self.release = threading.Event()
        self.returned = threading.Event()

    def dispatch(self, name: str, args: dict, **_kwargs) -> str:
        tool = name.rsplit("__", 1)[-1]
        if tool == "search" and self.block_next_search:
            self.block_next_search = False
            self.ctx.calls.append(("search(blocked)", dict(args)))
            self.release.wait(10)
            self.returned.set()
            return json.dumps({"error": "late"})
        is_error, text = self.ctx.answer(tool, args)
        return json.dumps({"error": text} if is_error else {"result": text})


@pytest.fixture
def registered(monkeypatch):
    """The tools Hermes registered for the entry (what its tools filter left): all of them unless
    a test narrows the set."""
    names = {mcp_tool_name("ctx", tool) for tool in TOOLS}
    monkeypatch.setattr(_MODULE, "_registered_tool", lambda name: name in names)
    return names


def _normalized(calls: list[tuple[str, dict]]) -> list[tuple[str, dict]]:
    out = []
    for tool, args in calls:
        args = json.loads(json.dumps(args))
        metadata = args.get("metadata")
        if isinstance(metadata, dict):
            metadata.pop("evidence_date", None)  # the wall clock of the write
        out.append((tool, args))
    return out


def _run_scenario(home: Path, *, granted: bool, call_mcp=None) -> dict:
    _write_config(home, granted=granted)
    double = DispatchDouble()
    provider = CtxCheckpointMemoryProvider(dispatch=double.dispatch, call_mcp=call_mcp)
    provider.initialize("session-same", platform="cli", hermes_home=str(home))
    receipt = provider.on_pre_compress(_turns("first"), require_checkpoint=True)
    double.block_next_search = True
    with pytest.raises(CtxCheckpointError) as failure:
        provider.on_pre_compress(_turns("second"), require_checkpoint=True)
    double.release.set()
    assert double.returned.wait(10)
    return {"receipt": receipt, "error": str(failure.value), "calls": _normalized(double.ctx.calls)}


def test_without_the_grant_or_without_call_mcp_or_on_a_refused_grant_the_calls_are_the_same(
    _isolated_hermes_home, registered
):
    asked: list[tuple] = []

    def recorder(server, tool, arguments=None, timeout=30):
        asked.append((server, tool))
        raise AssertionError("call_mcp without the grant")

    def refusing(server, tool, arguments=None, timeout=30):
        asked.append(("refused", server, tool))
        raise PermissionError("Plugin 'ctx_checkpoint' is not allowed to call MCP server 'ctx'")

    before = _run_scenario(_isolated_hermes_home, granted=False)  # a Hermes without call_mcp
    no_grant = _run_scenario(_isolated_hermes_home, granted=False, call_mcp=recorder)
    assert asked == []
    refused = _run_scenario(_isolated_hermes_home, granted=True, call_mcp=refusing)
    # Refused once per checkpoint (before any transport work); every later call of that checkpoint
    # goes through the dispatch (#289: the next checkpoint asks again).
    assert asked == [("refused", "ctx", "search"), ("refused", "ctx", "search")]

    assert "abandoned" in before["error"] and "[timeout]" in before["error"]
    for other in (no_grant, refused):
        assert other == before


def test_a_grant_hermes_refused_is_used_again_by_the_next_checkpoint(_isolated_hermes_home, registered):
    """A5 (#289): Hermes refused the grant during one checkpoint (its own read of config.yaml did not
    list the entry, e.g. the operator was changing it). The client kept that refusal until the
    provider connected again, so a grant restored meanwhile went unused; it holds for the checkpoint
    that received it now, and the next checkpoint goes through call_mcp again."""
    _write_config(_isolated_hermes_home, granted=True)
    double = DispatchDouble()
    hermes_grants = {"ctx": False}
    asked: list[str] = []

    def call_mcp(server, tool, arguments=None, timeout=30):
        asked.append(tool)
        if not hermes_grants[server]:
            raise PermissionError(f"Plugin 'ctx_checkpoint' is not allowed to call MCP server {server!r}")
        return _envelope(double.dispatch(mcp_tool_name(server, tool), dict(arguments or {})))

    dispatched: list[str] = []

    def dispatch(name, args, **kwargs):
        dispatched.append(name.rsplit("__", 1)[-1])
        return double.dispatch(name, args, **kwargs)

    provider = CtxCheckpointMemoryProvider(dispatch=dispatch, call_mcp=call_mcp)
    provider.initialize("session-regrant", platform="cli", hermes_home=str(_isolated_hermes_home))
    assert "ctx checkpoint head:" in provider.on_pre_compress(_turns("first"), require_checkpoint=True)
    assert asked == ["search"] and "store" in dispatched  # refused once, the rest through the dispatch

    hermes_grants["ctx"] = True
    asked.clear()
    dispatched.clear()
    assert "ctx checkpoint head:" in provider.on_pre_compress(_turns("second"), require_checkpoint=True)

    assert dispatched == []
    assert asked and "store" in asked


# -- with the grant: the bounded calls through call_mcp ----------------------------------------


def _envelope(raw: str) -> dict:
    from hermes_cli.plugins import PluginContext

    return PluginContext._mcp_envelope(raw)


def _cut_by_call_mcp(text: str) -> bool:
    """Whether the running Hermes cuts this answer of a tool on its way through ``call_mcp``: before 1.1.0
    every one over 64 KB, since then only a text that is no JSON. An uncut one arrives as it was sent."""
    envelope = _envelope(json.dumps({"result": text}, ensure_ascii=False))
    assert envelope.get("truncated") or envelope == {"ok": True, "result": text}
    return bool(envelope.get("truncated"))


def test_with_the_grant_the_checkpoint_calls_go_through_call_mcp_with_their_own_timeout(
    _isolated_hermes_home, registered
):
    _write_config(_isolated_hermes_home, granted=True)
    double = DispatchDouble()
    through_host: list[tuple[str, str, float]] = []

    def call_mcp(server, tool, arguments=None, timeout=30):
        through_host.append((server, tool, timeout))
        return _envelope(double.dispatch(mcp_tool_name(server, tool), dict(arguments or {})))

    dispatched: list[str] = []

    def dispatch(name, args, **kwargs):
        dispatched.append(name)
        return double.dispatch(name, args, **kwargs)

    provider = CtxCheckpointMemoryProvider(dispatch=dispatch, call_mcp=call_mcp)
    provider.initialize("session-granted", platform="cli", hermes_home=str(_isolated_hermes_home))
    receipt = provider.on_pre_compress(_turns("first"), require_checkpoint=True)

    assert "ctx checkpoint head:" in receipt
    assert dispatched == []
    assert [tool for _server, tool, _t in through_host] == [tool for tool, _args in double.ctx.calls]
    assert {server for server, _tool, _t in through_host} == {"ctx"}
    # Each call carries the checkpoint's own bound (api_timeout 1 s here), clamped as Hermes clamps it.
    assert all(t == 1.0 for _server, _tool, t in through_host), through_host


@pytest.mark.parametrize(
    "envelope",
    [
        # hermes_cli/plugins_context.py _mcp_envelope before 1.1.0: the raw answer, cut before it is parsed
        lambda text: {"ok": True, "result": json.dumps({"result": text})[:65_536] + "… [truncated]", "truncated": True},
        # since 1.1.0: a text that is no JSON, cut at Hermes' tool-result limit
        lambda text: {"ok": True, "result": text[:99_900] + "…[+2,000 chars]", "truncated": True},
        # the running Hermes
        lambda text: _envelope(json.dumps({"result": text})),
    ],
    ids=["hermes before 1.1.0", "hermes since 1.1.0", "this hermes"],
)
def test_with_the_grant_an_answer_hermes_cut_fails_the_call(_isolated_hermes_home, registered, envelope):
    _write_config(_isolated_hermes_home, granted=True)
    provider = CtxCheckpointMemoryProvider(
        dispatch=DispatchDouble().dispatch, call_mcp=lambda *_args, **_kwargs: envelope("x" * 200_000)
    )
    provider.initialize("session-cut", platform="cli", hermes_home=str(_isolated_hermes_home))
    with pytest.raises(CtxCheckpointError, match="head search failed: mcp search: Hermes cut the answer"):
        provider.on_pre_compress(_turns("first"), require_checkpoint=True)


@pytest.mark.parametrize("tool", ["search", "get"])
@pytest.mark.parametrize("granted", [True, False], ids=["call_mcp", "dispatch"])
def test_an_answer_hermes_mcp_client_cut_in_the_middle_is_not_read_as_a_whole_one(
    hermes_mcp, _isolated_hermes_home, granted, tool
):
    """Hermes' MCP client cuts a text over its own bound (2,000,000 characters) in the middle and names that in
    the text alone. A cut search answer was read as one without a match, so the next process started a new chain
    and wrote its head over the old; a cut head fails the checkpoint as before."""
    _write_config(_isolated_hermes_home, granted=granted)
    _loaded_provider(hermes_mcp, _isolated_hermes_home).on_pre_compress(_turns("first"), require_checkpoint=True)
    before = hermes_mcp.ctx.heads()[0]["metadata"]["latest_manifest_id"]
    answer, padded = hermes_mcp.ctx.answer, []

    def pad(name, args):
        is_error, text = answer(name, args)
        if name != tool or is_error or "fields" in args or text == "[]":
            return is_error, text
        data = json.loads(text)
        (data[0] if name == "search" else data)["pad"] = ["p" * 100] * 25_000
        padded.append(name)
        return False, json.dumps(data, indent=2)

    hermes_mcp.ctx.answer = pad
    second = _loaded_provider(hermes_mcp, _isolated_hermes_home)  # the next process: no chain in memory
    with pytest.raises(CtxCheckpointError, match=f"head {'search' if tool == 'search' else 'read'} (failed|rejected)"):
        second.on_pre_compress(_turns("second"), require_checkpoint=True)
    assert padded and [h["metadata"]["latest_manifest_id"] for h in hermes_mcp.ctx.heads()] == [before]


def test_with_the_grant_a_tool_the_entry_filters_out_still_goes_through_the_dispatch(_isolated_hermes_home, registered):
    """call_mcp reaches every tool of a granted server; the entry's tools filter decides what Hermes
    registers. A tool it left out goes through the dispatch, as without the grant ("Unknown tool")."""
    registered.discard(mcp_tool_name("ctx", "store"))
    _write_config(_isolated_hermes_home, granted=True)
    double = DispatchDouble()
    through_host: list[str] = []

    def call_mcp(server, tool, arguments=None, timeout=30):
        through_host.append(tool)
        return _envelope(double.dispatch(mcp_tool_name(server, tool), dict(arguments or {})))

    dispatched: list[str] = []

    def dispatch(name, args, **kwargs):
        dispatched.append(name.rsplit("__", 1)[-1])
        return double.dispatch(name, args, **kwargs)

    provider = CtxCheckpointMemoryProvider(dispatch=dispatch, call_mcp=call_mcp)
    provider.initialize("session-filtered", platform="cli", hermes_home=str(_isolated_hermes_home))
    provider.on_pre_compress(_turns("first"), require_checkpoint=True)

    assert "store" not in through_host and set(through_host) == {"search"}
    assert dispatched and set(dispatched) == {"store"}


@pytest.mark.parametrize("release", list(RELEASES))
@pytest.mark.parametrize("granted", [True, False], ids=["call_mcp", "dispatch"])
@pytest.mark.parametrize("readable", [True, False], ids=["schema read", "refusal read"])
def test_every_ctx_release_continues_the_chain(
    hermes_mcp, _isolated_hermes_home, monkeypatch, granted, release, readable
):
    """The checkpoints of a root on every kind of ctx, through Hermes' own argument check (the dispatch) and through
    ``call_mcp``, which has none: one head, each manifest names the one before it, also from the next process, and a
    recall gets an answer. An older ctx takes no ``title`` (5.103.85), no ``fields`` (5.71.0), no ``synthesize``
    (5.36.0) and no ``types`` (5.8.0); before 0.21.4 the plugin knew only ctx's own refusal, so without the grant the
    second checkpoint failed on ctx before 5.71.0 and the first one before 5.8.0. The plugin leaves out a ``title`` the
    registered schema does not declare; where it cannot read that (``refusal read``), it reads the refusal."""
    if not readable:
        monkeypatch.setattr(_MODULE, "_declared_arguments", lambda name: None)
    hermes_mcp.serve(release)
    _write_config(_isolated_hermes_home, granted=granted)
    provider = _loaded_provider(hermes_mcp, _isolated_hermes_home)
    receipts, messages = [], []
    for turn in ("first", "second", "third"):
        messages = [*messages, *_turns(turn)]
        if turn == "third":  # another process: nothing of the chain in memory
            provider = _loaded_provider(hermes_mcp, _isolated_hermes_home)
        provider.on_pre_compress(messages, require_checkpoint=True)
        receipts.append(provider._last_chain_receipt)
    assert [r.parent_manifest_id for r in receipts] == [None, receipts[0].manifest_id, receipts[1].manifest_id]
    assert len(hermes_mcp.ctx.heads()) == 1 and len({r.head_id for r in receipts}) == 1
    if "types_exclude" in RELEASES[release]["search"]:
        recalled = provider._client.query("plans", synthesize=False, types_exclude=["checkpoint"])
        assert recalled["success"] is True and recalled["sources"] is not None
    if release == NEWEST:
        searches = [args for tool, args in hermes_mcp.ctx.calls if tool == "search"]
        assert searches and all("title" in args and "query" not in args for args in searches)


@pytest.mark.parametrize("release", list(RELEASES))
@pytest.mark.parametrize("granted", [True, False], ids=["call_mcp", "dispatch"])
def test_an_older_ctx_costs_no_strike_of_hermes_breaker(hermes_mcp, _isolated_hermes_home, granted, release):
    """Hermes pauses an entry for a minute after three error answers in a row, whoever got them. The agent got two;
    the first checkpoint still passes: a ``title`` the registered schema does not declare is not sent. The ``types``
    ctx refuses before 5.53.0 are one error answer, as before this version: there the agent got one."""
    from tools.registry import registry

    hermes_mcp.serve(release)
    _write_config(_isolated_hermes_home, granted=granted)
    provider = _loaded_provider(hermes_mcp, _isolated_hermes_home)
    for _ in range(1 if release in ("v5.7.0", "v5.35.0", "v5.52.0") else 2):
        answer = registry.dispatch(mcp_tool_name("ctx", "get"), {"id": "019f7000-0000-7000-8000-00000000dead"})
        assert "block not found" in answer
    provider.on_pre_compress(_turns("first"), require_checkpoint=True)
    assert len(hermes_mcp.ctx.heads()) == 1
    takes_title = "title" in RELEASES[release]["search"]
    assert all(("title" in args) == takes_title for tool, args in hermes_mcp.ctx.calls if tool == "search")


@pytest.mark.parametrize("release", list(RELEASES)[:-1])
def test_a_schema_hermes_kept_from_before_an_update_costs_no_chain(hermes_mcp, _isolated_hermes_home, release):
    """ctx is updated under a running Hermes, which keeps the schemas of its first connection. Through ``call_mcp`` the
    calls reach ctx: the head is found, also by a server that leaves checkpoints out of a text search without types,
    and ``fields`` is asked for, so a part over 64 KB costs no checkpoint on a Hermes before 1.1.0 either."""
    hermes_mcp.serve(release)
    hermes_mcp.ctx.release, hermes_mcp.ctx.leaves_out_checkpoints = NEWEST, True
    _write_config(_isolated_hermes_home, granted=True)
    page = "".join(f'<li class="row"><a href="/p/{i}">Item {i}</a></li>\n' for i in range(3000))
    messages, receipts = [{"role": "user", "content": page}, {"role": "assistant", "content": "ok"}], []
    for turn in ("first", "second", "third"):
        provider = _loaded_provider(hermes_mcp, _isolated_hermes_home)  # nothing of the chain in memory
        messages = [*messages, *_turns(turn)]
        provider.on_pre_compress(messages, require_checkpoint=True)
        receipts.append(provider._last_chain_receipt)
    assert [r.parent_manifest_id for r in receipts] == [None, receipts[0].manifest_id, receipts[1].manifest_id]


PASSAGE = "periwinkle"
OWN_SESSION, OTHER_SESSION = "api/own:session-1", "20261224_150000_other"


def _search_named_by(text: str, *, tool: str) -> dict:
    """The arguments of the passage search as the text for the agent spells them."""
    call = text.split(f"Find a passage: `{tool}` ", 1)[1]
    args = {}
    while (match := re.match(r" ?([a-z_]+)=", call)) is not None:
        value, end = json.JSONDecoder().raw_decode(call[match.end() :])
        args[match.group(1)], call = value, call[match.end() + end :]
    return {**args, "query": PASSAGE}


def _saved_twice(hermes_mcp, home: Path, *, memory: bool = False):
    """The same word in the saved turns of two conversations; the provider of OWN_SESSION and the ids of its blocks."""
    _write_config(home, granted=True, memory=memory)
    providers = [_loaded_provider(hermes_mcp, home, session) for session in (OTHER_SESSION, OWN_SESSION)]
    for provider, tag in zip(providers, ("theirs", "mine"), strict=True):
        provider.on_pre_compress(_turns(f"{tag} {PASSAGE}"), require_checkpoint=True)
    receipt = providers[-1]._last_chain_receipt
    hermes_mcp.ctx.calls.clear()
    return providers[-1], {receipt.head_id, receipt.manifest_id, *receipt.part_ids}


def _error_answers(hermes_mcp, monkeypatch) -> list[str]:
    """What ctx answers with an error from now on: what Hermes counts (three in a row pause the entry)."""
    errors, answer = [], hermes_mcp.ctx.answer

    def counted(tool, args):
        is_error, text = answer(tool, args)
        if is_error:
            errors.append(text)
        return is_error, text

    monkeypatch.setattr(hermes_mcp.ctx, "answer", counted)
    return errors


# The refusals of ``types`` themselves (GottZ/ctx#342), as before 0.21.5.
REFUSE_THE_TYPE = ("v5.7.0", "v5.35.0", "v5.52.0")


@pytest.mark.parametrize("release", list(RELEASES))
def test_the_text_names_the_conversation_only_to_a_tool_that_takes_it(
    hermes_mcp, _isolated_hermes_home, monkeypatch, release
):
    """Memory features off: the agent calls ctx's own tool as the prompt spells it. On ctx from 5.103.89 on every hit
    is from its conversation (the rows name their scope, for the text's condition). An older ctx is not sent the
    argument and answers both conversations' turns, and the text says that a hit counts when a manifest lists it."""
    from tools.registry import registry

    hermes_mcp.serve(release)
    provider, own = _saved_twice(hermes_mcp, _isolated_hermes_home)
    block, errors = provider.system_prompt_block(), _error_answers(hermes_mcp, monkeypatch)
    tool = mcp_tool_name("ctx", "search")
    args = _search_named_by(block, tool=tool)
    takes_it = "root_session" in RELEASES[release]["search"]
    assert args.get("root_session") == (OWN_SESSION if takes_it else None)
    assert ("every hit in the head's scope is from this conversation" in block) == takes_it
    assert ("a hit is from this conversation when one of these manifests lists its id" in block) == (not takes_it)
    answer = json.loads(registry.dispatch(tool, args))
    if release in REFUSE_THE_TYPE:
        assert "(if it refuses the type: the same without types)" in block and "error" in answer
        del args["types"]
        answer = json.loads(registry.dispatch(tool, args))
    found = {row["id"] for row in json.loads(answer["result"])}
    assert found & own and (found <= own) == takes_it
    assert {row["scope"] for row in json.loads(answer["result"])} == {SCOPE}
    refused_by_ctx = release in REFUSE_THE_TYPE and not (release == "v5.7.0" and _hermes_refuses_undeclared())
    assert len(errors) == (1 if refused_by_ctx else 0)


@pytest.mark.parametrize("release", list(RELEASES))
def test_the_plugin_tool_searches_the_conversation_or_says_that_it_did_not(
    hermes_mcp, _isolated_hermes_home, monkeypatch, release
):
    """Memory features on: ``ctx_search`` as the prompt spells it. No older ctx is sent the field, so none answers one
    refusal more than for the types."""
    hermes_mcp.serve(release)
    provider, own = _saved_twice(hermes_mcp, _isolated_hermes_home, memory=True)
    args, errors = _search_named_by(provider.system_prompt_block(), tool="ctx_search"), []
    assert args["root_session"] == OWN_SESSION
    errors = _error_answers(hermes_mcp, monkeypatch)
    out = json.loads(provider.handle_tool_call("ctx_search", args))
    found = {row["id"] for row in out["results"]}
    takes_it = "root_session" in RELEASES[release]["search"]
    assert found & own and (found <= own) == takes_it and ("session_note" in out) == (not takes_it)
    sent = [args for tool, args in hermes_mcp.ctx.calls if tool == "search"]
    assert all(("root_session" in args) == takes_it for args in sent)
    assert not any("root_session" in error for error in errors) and len(errors) <= (release in REFUSE_THE_TYPE)


@pytest.mark.parametrize("memory", [False, True], ids=["ctx's tool", "the plugin's tool"])
def test_a_ctx_set_back_under_a_running_hermes_never_passes_for_one_that_kept_to_it(
    hermes_mcp, _isolated_hermes_home, memory
):
    """Hermes keeps the newer schema, so the argument goes out and ctx refuses it. The text says what a hit is worth
    then; the plugin's tool says it with the answer."""
    from tools.registry import registry

    provider, own = _saved_twice(hermes_mcp, _isolated_hermes_home, memory=memory)
    hermes_mcp.ctx.release = "v5.103.85"
    block = provider.system_prompt_block()
    if memory:
        out = json.loads(provider.handle_tool_call("ctx_search", _search_named_by(block, tool="ctx_search")))
        assert "session_note" in out and not {row["id"] for row in out["results"]} <= own
        return
    tool = mcp_tool_name("ctx", "search")
    assert "root_session" in json.loads(registry.dispatch(tool, _search_named_by(block, tool=tool)))["error"]
    assert "if it refuses root_session or the type: without it, only a hit whose id one of these manifests" in block


def test_a_schema_hermes_kept_from_before_the_update_is_not_named_the_argument(hermes_mcp, _isolated_hermes_home):
    """Hermes would refuse it (since v0.23.2): the text stays the older one until Hermes registers the tools again."""
    hermes_mcp.serve("v5.103.85")
    hermes_mcp.ctx.release = NEWEST
    provider, _own = _saved_twice(hermes_mcp, _isolated_hermes_home)
    assert "root_session" not in provider.system_prompt_block()
    hermes_mcp.serve(NEWEST)
    assert "root_session" in provider.system_prompt_block()


def test_only_a_closed_schema_says_what_a_tool_does_not_take(hermes_mcp):
    """An open schema, or one whose root sends the reader elsewhere, promises nothing: the call goes out."""
    from tools.registry import registry

    name = mcp_tool_name("ctx", "search")
    parameters = registry.get_entry(name).schema["parameters"]
    assert _MODULE._declared_arguments(name) == set(RELEASES[NEWEST]["search"])
    assert _MODULE._declared_arguments(mcp_tool_name("ctx", "no_such_tool")) is None
    for change in ({"additionalProperties": True}, {"additionalProperties": None}, {"anyOf": [{}]}):
        kept = dict(parameters)
        parameters.update(change)
        assert _MODULE._declared_arguments(name) is None, change
        parameters.clear()
        parameters.update(kept)


@pytest.mark.parametrize("release", [NEWEST, BEFORE_FIELDS], ids=["ctx", "a ctx before 5.71.0"])
@pytest.mark.parametrize("granted", [True, False], ids=["call_mcp", "dispatch"])
def test_a_part_longer_than_64_kb_costs_no_later_checkpoint(hermes_mcp, _isolated_hermes_home, granted, release):
    """From the second checkpoint of a root on the first part is asked for its scope. Pasted HTML is escaped
    by Go and once more by Hermes' envelope: the whole block is longer than what call_mcp hands over before Hermes
    1.1.0, its scope is not. An older ctx answers whole blocks only: the checkpoint fails where Hermes cuts the
    part, and passes where the part arrives whole (README)."""
    hermes_mcp.serve(release)
    takes_fields = release == NEWEST
    _write_config(_isolated_hermes_home, granted=granted)
    provider = _loaded_provider(hermes_mcp, _isolated_hermes_home)
    page = "".join(f'<li class="row"><a href="/p/{i}">Item {i}</a></li>\n' for i in range(3000))
    messages = [{"role": "user", "content": f"Look at this:\n{page}"}, {"role": "assistant", "content": "ok"}]
    provider.on_pre_compress(messages, require_checkpoint=True)
    first = provider._last_chain_receipt
    messages = [*messages, {"role": "user", "content": "and now?"}, {"role": "assistant", "content": "done"}]
    part = max(hermes_mcp.ctx.blocks.values(), key=lambda b: len(b["content"]))
    _, whole = hermes_mcp.ctx.answer("get", {"id": part["id"]})
    assert len(json.dumps({"result": whole}, ensure_ascii=False)) > 65_536
    if granted and not takes_fields and _cut_by_call_mcp(whole):
        with pytest.raises(CtxCheckpointError, match="Hermes cut the answer"):
            provider.on_pre_compress(messages, require_checkpoint=True)
        return
    provider.on_pre_compress(messages, require_checkpoint=True)
    second = provider._last_chain_receipt
    provider.on_pre_compress([*messages, {"role": "user", "content": "thanks"}], require_checkpoint=True)
    third = provider._last_chain_receipt
    assert (second.parent_manifest_id, third.parent_manifest_id) == (first.manifest_id, second.manifest_id)
    asked = [args for tool, args in hermes_mcp.ctx.calls if tool == "get" and "fields" in args]
    refused = 0 if _hermes_refuses_undeclared() and not granted else 1  # by Hermes the call does not reach ctx
    assert len(asked) == (2 if takes_fields else refused), "an older ctx refuses the argument once per connection"


def test_the_largest_head_and_manifest_reads_pass_call_mcp_whole():
    """A chain reads its head and the head's manifest whole; one that Hermes cuts on its way through
    call_mcp would fail every checkpoint of the root. The largest the writer makes: the part
    ceiling and the full fact-hash list, as ctx's get tool renders a block (indented JSON)."""
    cp = _MODULE._cp
    ids = [f"019f7000-0000-7000-8000-{i:012d}" for i in range(cp.MAX_PARTS_CEILING)]
    hashes = ["f" * 64] * cp.FACT_HASHES_META_MAX
    metadata = {
        "source_block_ids": ids,
        "parent_manifest_id": ids[0],
        cp.FACT_HASHES_KEY: hashes,
        "root_session_id": "r" * 70,
        "active_session_id": "a" * 70,
        "sha256": "0" * 64,
        "warnings": ["W1", "W3", "W5", "W9", "W18", "W19", "W21"],
        "ctx_plugin": {"writer": "ctx_checkpoint", "port_of": cp.UPSTREAM_REF, "redaction": list(cp.REDACTION_PASSES)},
    }
    content = "# Compaction checkpoint manifest\n\n" + "x" * 600 + "\n".join(f"- `{i}`" for i in ids)
    block = {"id": ids[0], "title": "Compaction source " + "t" * 120, "content": content, "metadata": metadata}
    text = json.dumps(block, indent=2)
    assert not _cut_by_call_mcp(text)
    # What call_mcp hands over on every Hermes before 1.1.0, whichever one runs here (requires_hermes: >=0.23.1).
    assert len(json.dumps({"result": text})) <= 65_536


# -- A6 (#289): an entry that needs an approval for its writes -----------------------------------


def _untrusted(monkeypatch, runtime, consent) -> list[str]:
    """The entry ``ctx`` as ``trust: untrusted``: Hermes asks the user in the call's handler, before the
    call's own timeout starts (``_trust_gate_check``) — up to 0.23.6 before every call of a tool that is
    not read-only (ctx marks search, get and query read-only, store not), since 1.0.0 before every call.
    ``consent(tool)`` stands in for the user's answer; returns the tools Hermes asked about."""
    try:  # since Hermes 0.23.6: approval/prompt.py
        from approval import prompt as approval_prompt
    except ImportError:
        from tools import approval_prompt

    monkeypatch.setitem(runtime.trust_levels, "ctx", "untrusted")
    monkeypatch.setitem(runtime.read_only_hints, "ctx", {"search": True, "get": True, "query": True})
    asked: list[str] = []

    def ask(message, description, **kwargs):
        asked.append(message.split("'")[1])  # "MCP tool '<tool>' on UNTRUSTED server ..."
        return consent(asked[-1])

    monkeypatch.setattr(approval_prompt, "request_elicitation_consent", ask)
    return asked


def test_with_the_grant_a_checkpoint_whose_writes_are_approved_in_time_completes(
    hermes_mcp, _isolated_hermes_home, monkeypatch
):
    """Today's success case on an entry that needs approval: each store is approved within the
    checkpoint's bound, and the checkpoint completes. Refusing the host path (or the checkpoint) for
    such an entry would lose it, so the plugin does not; the README says what a late approval does."""
    asked = _untrusted(monkeypatch, hermes_mcp.runtime, lambda tool: (time.sleep(0.2), "accept")[1])
    _write_config(_isolated_hermes_home, granted=True)
    provider = _loaded_provider(hermes_mcp, _isolated_hermes_home)

    receipt = provider.on_pre_compress(_turns("approved"), require_checkpoint=True)

    assert "ctx checkpoint head:" in receipt
    sent = [tool for tool, _args in hermes_mcp.ctx.calls]
    assert sent.count("store") == 3  # the part, the manifest and the head
    assert asked in (["store"] * 3, sent), "Hermes asks before the stores, or since 1.0.0 before every call"
    assert len(hermes_mcp.ctx.heads()) == 1


def test_with_the_grant_a_store_approved_after_the_checkpoint_gave_up_still_reaches_ctx(
    hermes_mcp, _isolated_hermes_home, monkeypatch
):
    """Hermes asks before the call's timeout starts, so the checkpoint's bound (its timeout plus one
    second) runs out while the question is open; the checkpoint fails (fail-closed). An approval
    given afterwards still sends that store — the grant cannot end a call that has not started —
    and ctx stores it: the write the checkpoint gave up on keeps its slot, and a retry meets it."""
    answer = threading.Event()
    asked = _untrusted(monkeypatch, hermes_mcp.runtime, lambda tool: (tool != "store" or answer.wait(30)) and "accept")
    _write_config(_isolated_hermes_home, granted=True)
    provider = _loaded_provider(hermes_mcp, _isolated_hermes_home)

    with pytest.raises(CtxCheckpointError, match=r"\[timeout\]"):
        provider.on_pre_compress(_turns("late"), require_checkpoint=True)
    assert asked[-1] == "store" and asked.count("store") == 1 and not hermes_mcp.server._rpc_lock.locked()
    stores = [args for tool, args in hermes_mcp.ctx.calls if tool == "store"]
    assert stores == []

    answer.set()
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline and not [t for t, _a in hermes_mcp.ctx.calls if t == "store"]:
        time.sleep(0.02)
    assert [t for t, _a in hermes_mcp.ctx.calls if t == "store"] == ["store"]


_RECALL_ROWS = [
    {
        "id": f"019f7100-0000-7000-8000-{i:012d}",
        "title": f"Knowledge {i}",
        "category": "reference",
        "score": 0.03,
        "content": "k",
    }
    for i in range(5)
]


def _recall_provider(hermes_mcp, home: Path, *, granted: bool):
    """A provider with memory features on whose entry took a typed write, against the lock double: the
    recall's query answers at once, its second query (``types``) never answers."""
    config = {
        "mcp_servers": {"ctx": {"url": "https://ctx.example.test/mcp"}},
        "memory": {"provider": "ctx_checkpoint", "ctx_checkpoint": {"mcp_server": "ctx", "memory": True}},
    }
    if granted:
        config["plugins"] = {"entries": {"ctx_checkpoint": {"mcp_allowlist": ["ctx"]}}}
    (home / "config.yaml").write_text(json.dumps(config), encoding="utf-8")
    provider = _loaded_provider(hermes_mcp, home)
    provider._mcp_granted = provider._read_mcp_grant()  # as before each checkpoint
    cp = sys.modules[f"{_SPEC.name}.memory.checkpoint"]
    entry = cp.entry_state(provider._entry_key())
    assert entry.type_to_send("session-digest") == cp.TYPE_ASK
    entry.type_answered("session-digest", True)
    answer = hermes_mcp.session.call_tool

    async def call_tool(name, arguments=None, **kwargs):
        if name == "query":
            if (arguments or {}).get("types"):
                hermes_mcp.session.hung += 1
                await asyncio.Event().wait()
            text = json.dumps({"confidence": "confident", "sources": _RECALL_ROWS})
            return types.SimpleNamespace(
                content=[types.SimpleNamespace(type="text", text=text)],
                isError=False,
                structuredContent=None,
                meta=None,
            )
        return await answer(name, arguments, **kwargs)

    hermes_mcp.session.call_tool = call_tool
    return provider, entry


@pytest.mark.parametrize("granted", [False, True], ids=["dispatch", "call_mcp"])
def test_an_abandoned_second_recall_query_holds_the_entry_only_without_the_grant(
    hermes_mcp, _isolated_hermes_home, monkeypatch, granted
):
    """Through Hermes' dispatch the abandoned second query keeps the entry's RPC lock (the next recall
    would wait behind it until the tool timeout), so the provider keeps that query off for the entry;
    through call_mcp Hermes cancels it at its timeout and the entry is free at once."""
    # Without the grant the second query follows only a first one of at most 1 s, which has a test of its own
    # (memory/tests/test_session_digest_recall.py): how fast this host is must not decide here.
    engine = sys.modules[f"{_SPEC.name}.memory.provider"]
    monkeypatch.setattr(engine, "SESSION_DIGEST_RECALL_FAST_MAIN_S", engine.HOST_PREFETCH_WAIT_S)
    provider, entry = _recall_provider(hermes_mcp, _isolated_hermes_home, granted=granted)
    context = provider.prefetch("when does the queue drain?")
    assert hermes_mcp.session.hung == 1
    assert context.count("[reference] Knowledge ") == 5  # the five are kept
    if granted:
        assert _lock_freed(hermes_mcp.server)
        assert not entry.recall_extra_paused()
    else:
        assert hermes_mcp.server._rpc_lock.locked()
        assert entry.recall_extra_paused()
