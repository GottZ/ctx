"""What a text search did not look at reaches the agent (GottZ/ctx#342).

With ``search.leave_out_never_ranked`` on, ctx leaves the types ``query`` never ranks out of a search that names no
type, and says so: over REST in ``filters.types_left_out``, over MCP in the text of the answer, which is then an object
instead of the array. ``ctx_search`` dropped both. The recall of ``prefetch_mode: search`` reads it as well: ``insight``
is one of those types, and it is searched by name then.
"""

from __future__ import annotations

import json
import time
from pathlib import Path
from types import SimpleNamespace

import pytest
from test_exact_title_search import _Answer

from ctx_plugin import client as client_mod
from ctx_plugin import provider as provider_mod
from ctx_plugin import tools
from ctx_plugin.client import CtxApiError, CtxClient
from ctx_plugin.mcp_client import McpClient

FIXTURE = json.loads((Path(__file__).parent / "mcp_answers.json").read_text(encoding="utf-8"))["search"]["left_out"]
LEFT_OUT = json.loads(FIXTURE["text"])["types_left_out"]
DEFAULT = ["checkpoint", "tool-evidence", "tool-overview"]
KNOWLEDGE = {"id": "019f6000-0000-7000-8000-000000000001", "title": "Proxy", "category": "c", "type": "knowledge"}
INSIGHT = {
    "id": "019f6000-0000-7000-8000-000000000002",
    "title": "What the proxy taught",
    "category": "session-insights",
    "type": "insight",
    "untrusted": True,
}
transports = pytest.mark.parametrize("transport", ["mcp", "rest"])


class Ctx:
    """``search`` of a ctx that holds a block of knowledge and an insight, over both transports."""

    def __init__(self, rows: list[dict], *, on: bool = True) -> None:
        self.rows, self.on = rows, on
        self.searches: list[dict] = []
        self.timeouts: list[float] = []  # of the requests over REST
        self.hangs = 0.0  # how long a search that names a type takes

    def _answer(self, args: dict) -> tuple[list[dict], list[str]]:
        self.searches.append(dict(args))
        named, excluded = args.get("types") or [], args.get("types_exclude") or []
        left_out = [t for t in LEFT_OUT if t not in excluded] if self.on and not named else []
        rows = [r for r in self.rows if r["type"] not in [*excluded, *left_out] and (not named or r["type"] in named)]
        if named:
            time.sleep(self.hangs)
        return rows, left_out

    def dispatch(self, name: str, args: dict) -> str:
        assert name == "mcp__ctx__search", name
        rows, left_out = self._answer(args)
        answer: object = rows
        if left_out:
            answer = {**json.loads(FIXTURE["text"]), "types_left_out": left_out, "results": rows}
        return json.dumps({"result": json.dumps(answer, indent=2)})

    def rest(self, request, *, timeout: float):
        self.timeouts.append(timeout)
        rows, left_out = self._answer(json.loads(request.data))
        filters = {"types_left_out": left_out} if left_out else {}
        return _Answer({"success": True, "count": len(rows), "filters": filters, "results": rows})


def _client(transport: str, ctx: Ctx, monkeypatch):
    if transport == "mcp":
        return McpClient(ctx.dispatch)
    monkeypatch.setattr(client_mod, "_urlopen", ctx.rest)
    return CtxClient("http://ctx.invalid", "k")


def _tool(client, **args) -> dict:
    provider = SimpleNamespace(
        _active=True,
        _client=client,
        _config={"prefetch_types_exclude": DEFAULT},
        _profile="default",
        _bound_secrets=lambda: (),
    )
    return json.loads(tools.handle_tool_call(provider, "ctx_search", {"query": "proxy", **args}))


# -- the agent's tool ----------------------------------------------------------------------------------


@transports
@pytest.mark.parametrize("rows", [[], [KNOWLEDGE]], ids=["no hit", "a hit"])
def test_the_search_tool_says_first_which_types_were_not_searched(transport, rows, monkeypatch):
    """The names of ctx and those of the configured default the tool sent: a list without ``checkpoint`` would read as
    if the saved turns had been searched."""
    out = _tool(_client(transport, Ctx(rows), monkeypatch))
    assert list(out)[:2] == ["types_left_out", "types_note"]
    assert out["types_left_out"] == sorted({*LEFT_OUT, *DEFAULT})
    assert "name it in types" in out["types_note"]
    assert [row["id"] for row in out["results"]] == [row["id"] for row in rows] and out["count"] == len(rows)


@transports
def test_the_search_tool_does_not_repeat_what_the_agent_excluded_itself(transport, monkeypatch):
    ctx = Ctx([KNOWLEDGE])
    out = _tool(_client(transport, ctx, monkeypatch), types_exclude=["checkpoint"])
    assert out["types_left_out"] == [t for t in LEFT_OUT if t != "checkpoint"]
    assert _tool(_client(transport, ctx, monkeypatch), types_exclude=[])["types_left_out"] == LEFT_OUT


@transports
@pytest.mark.parametrize(("on", "args"), [(False, {}), (True, {"types": ["insight"]})], ids=["off", "a named type"])
def test_the_search_tool_says_nothing_where_ctx_left_nothing_out(transport, on, args, monkeypatch):
    out = _tool(_client(transport, Ctx([INSIGHT], on=on), monkeypatch), **args)
    assert list(out) == ["count", "results", "untrusted_note"] and out["count"] == 1


@pytest.mark.parametrize("names", [None, "insight", {"insight": 1}, [None, 7]])
def test_a_list_of_types_that_is_none_is_not_passed_on(names, monkeypatch):
    ctx, answer = Ctx([]), {"success": True, "filters": {"types_left_out": names}, "results": []}
    ctx.rest = lambda request, *, timeout: _Answer(answer)
    assert _tool(_client("rest", ctx, monkeypatch)) == {"count": 0, "results": []}


def test_the_object_reads_like_the_array():
    """The answer of ctx itself, byte for byte (the Go side compares it with the same fixture)."""
    data = McpClient(lambda name, args: json.dumps({"result": FIXTURE["text"]})).search("proxy")
    assert (data["results"], data["count"], data["filters"]) == ([], 0, {"types_left_out": LEFT_OUT})


# -- the recall of prefetch_mode: search ---------------------------------------------------------------


@pytest.fixture
def recall(make_provider, monkeypatch):
    def _recall(transport: str, ctx: Ctx, **config) -> str:
        provider, _fake = make_provider(config={"prefetch_mode": "search", **config})
        client = _client(transport, ctx, monkeypatch)
        return provider._recall("proxy", client, within_host_wait=True)[0]

    return _recall


@transports
def test_the_recall_searches_insights_by_name_where_ctx_left_them_out(transport, recall):
    ctx = Ctx([INSIGHT, KNOWLEDGE])
    text = recall(transport, ctx)
    assert text.index("[c] Proxy") < text.index("[session-insights] What the proxy taught")
    assert f"- {tools.UNTRUSTED_LABEL} [session-insights]" in text
    assert [s.get("types") for s in ctx.searches] == [None, ["insight"]]
    assert ctx.searches[1]["limit"] == 4 and "types_exclude" not in ctx.searches[1]


@transports
@pytest.mark.parametrize(
    ("on", "config"),
    [
        (False, {}),
        (True, {"max_prefetch_results": 1}),
        (True, {"prefetch_untrusted": "drop"}),
        (True, {"prefetch_types_exclude": ["insight"]}),
    ],
    ids=["ctx left nothing out", "no place left", "untrusted hits are dropped", "insights are excluded"],
)
def test_the_recall_sends_no_second_search_without_a_use_for_it(transport, on, config, recall):
    ctx = Ctx([KNOWLEDGE, INSIGHT], on=on)
    assert "Proxy" in recall(transport, ctx, **config) and len(ctx.searches) == 1


@transports
def test_a_failed_search_for_insights_keeps_the_recall(transport, recall, monkeypatch):
    ctx = Ctx([KNOWLEDGE, INSIGHT])
    answer = ctx._answer

    def fails(args: dict):
        found = answer(args)
        if args.get("types"):
            raise CtxApiError("connection error: timed out", code="timeout")
        return found

    monkeypatch.setattr(ctx, "_answer", fails)
    assert "[c] Proxy" in recall(transport, ctx) and len(ctx.searches) == 2


@transports
def test_only_over_mcp_a_slow_ctx_is_not_asked_twice(transport, recall, monkeypatch):
    """The transport owns the time of a recall over MCP: a second slow search would cost the whole recall."""
    ctx, start = Ctx([KNOWLEDGE, INSIGHT]), time.monotonic()
    late = provider_mod.SESSION_DIGEST_RECALL_FAST_MAIN_S + 0.1
    monkeypatch.setattr(provider_mod.CtxMemoryProvider, "_now", lambda self: start + (late if ctx.searches else 0))
    assert "[c] Proxy" in recall(transport, ctx) and len(ctx.searches) == (1 if transport == "mcp" else 2)


@pytest.mark.parametrize(("spent", "bound"), [(0.0, 2.0), (7.0, 0.5)], ids=["its own bound", "what the wait leaves"])
def test_over_rest_the_search_for_insights_ends_within_the_hosts_wait(spent, bound, recall, monkeypatch):
    ctx, start = Ctx([KNOWLEDGE, INSIGHT]), time.monotonic()
    monkeypatch.setattr(provider_mod.CtxMemoryProvider, "_now", lambda self: start + (spent if ctx.searches else 0))
    assert "[c] Proxy" in recall("rest", ctx) and len(ctx.timeouts) == 2
    assert bound - 0.2 < ctx.timeouts[1] <= bound


@pytest.mark.parametrize("digests", [3, 0], ids=["digests recalled", "digests off"])
def test_over_mcp_a_hanging_search_for_insights_keeps_the_recall_and_pauses(digests, make_provider, monkeypatch):
    """Given up on, it holds the entry (no grant for Hermes' ``call_mcp`` here): the next recall sends none, also where
    no digests are recalled, whose second query the pause was made for."""
    monkeypatch.setattr(provider_mod, "SESSION_DIGEST_RECALL_TIMEOUT_S", 0.2)
    provider, _fake = make_provider(config={"prefetch_mode": "search", "prefetch_session_digest_results": digests})
    ctx = Ctx([KNOWLEDGE, INSIGHT])
    ctx.hangs = 1.5
    provider._client = _client("mcp", ctx, monkeypatch)
    for searches in (2, 3):
        began = time.monotonic()
        assert "[c] Proxy" in provider.prefetch("proxy")
        assert time.monotonic() - began < 1.2 and len(ctx.searches) == searches
