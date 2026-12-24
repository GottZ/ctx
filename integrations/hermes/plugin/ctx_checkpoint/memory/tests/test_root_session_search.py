"""A passage of one conversation is searched inside it (``root_session``, GottZ/ctx#343), and on an older ctx among the
saved turns of every conversation.

ctx takes ``root_session`` since v5.103.89. An older one refuses the argument over MCP and ignores it over REST: there
it answers the passages of other conversations, without the echo ``filters.root_session``. Such an answer must say that
it was not narrowed, whichever way it came, and the agent's search must cost an older ctx no refusal it did not cost
before: Hermes pauses the MCP entry after three error answers in a row.
"""

from __future__ import annotations

import json
from types import SimpleNamespace

import pytest
from test_exact_title_search import (
    HEAD_ID,
    RELEASES,
    TITLE,
    TYPE_HIDDEN,
    _Answer,
    _by_ctx,
    _by_hermes,
    _lookup,
)
from test_exact_title_search import Ctx as TitleCtx

from ctx_plugin import cli, mcp_client, tools
from ctx_plugin import client as client_mod
from ctx_plugin.client import SESSION_NOTE, UNKNOWN_ROOT, CtxApiError, CtxClient, of_session
from ctx_plugin.mcp_client import McpClient

NEWEST = "v5.103.89"
OLDER = [release for release, tools_ in RELEASES.items() if "root_session" not in tools_["search"]]
CATEGORY = "compaction-checkpoints"
# As the head's metadata has it: not the token of the title (cut, characters replaced, a hash at the end).
ROOT = "api/Müller:20261224 120000 — the whole id is longer than the 48 characters of a title"
OTHER_ROOT = "20261224_130000_other"
WORDS = "staging proxy"
SCOPE = "t:main"
OWN, FOREIGN, KNOWLEDGE = (f"019f6000-0000-7000-8000-00000000000{n}" for n in (1, 2, 3))


class Ctx:
    """``search`` of one ctx release over a passage of ROOT, one of another conversation and a block of knowledge,
    behind the MCP tools (``dispatch``) or ``POST /api/search`` (``rest``)."""

    def __init__(self, release: str = NEWEST, *, by_hermes: bool = False) -> None:
        self.release, self.by_hermes = release, by_hermes
        self.leaves_out = False  # search.leave_out_never_ranked
        self.error: str | None = None  # the answer to every search with types
        self.answer: object = None  # instead of the rows
        self.echo: object = None  # instead of the echo of the field
        self.searches: list[dict] = []
        self.refused = 0

    @property
    def declared(self) -> list[str]:
        return RELEASES[self.release]["search"]

    def _rows(self, args: dict) -> list[dict]:
        rows = [(OWN, "checkpoint", ROOT), (FOREIGN, "checkpoint", OTHER_ROOT), (KNOWLEDGE, "knowledge", "")]
        if args.get("types") or self.leaves_out:
            rows = [r for r in rows if (r[1] in args["types"] if args.get("types") else r[1] != "checkpoint")]
        if "root_session" in args and "root_session" in self.declared:
            rows = [r for r in rows if r[2] == args["root_session"]]
        named = "types" in self.declared  # a server from before the type filter names none
        return [
            {"id": i, "title": "Compaction source part", "category": CATEGORY, "scope": SCOPE}
            | ({"type": t} if named else {})
            for i, t, _root in rows
        ]

    def dispatch(self, name: str, args: dict) -> str:
        assert name == "mcp__ctx__search", name
        self.searches.append(dict(args))
        unknown = [key for key in args if key not in self.declared]
        if unknown:
            self.refused += 1
            refuse = _by_hermes(self.declared) if self.by_hermes else _by_ctx
            return json.dumps({"error": refuse("search", unknown)})
        if self.release in ("v5.35.0", "v5.52.0") and "checkpoint" in (args.get("types") or []):
            self.refused += 1
            return json.dumps({"error": TYPE_HIDDEN})
        if self.error is not None and args.get("types"):
            return json.dumps({"error": self.error})
        return json.dumps({"result": json.dumps(self._rows(args))})

    def rest(self, request, *, timeout: float):
        body = json.loads(request.data)
        self.searches.append(body)
        rows = self._rows(body) if self.answer is None else self.answer
        filters = {"category": body.get("category"), "types": body.get("types")}
        if "root_session" in body and "root_session" in self.declared:
            filters["root_session"] = body["root_session"] if self.echo is None else self.echo
        return _Answer({"success": True, "count": 1, "filters": filters, "results": rows})


def _mcp(ctx: Ctx, *, schema: str | None = "its own") -> McpClient:
    """The client on *ctx*; ``schema``: the release whose schema Hermes registered the tool with (None: not known)."""
    release = ctx.release if schema == "its own" else schema
    return McpClient(ctx.dispatch, declared=lambda tool: release and frozenset(RELEASES[release][tool]))


def _rest(ctx: Ctx, monkeypatch) -> CtxClient:
    monkeypatch.setattr(client_mod, "_urlopen", ctx.rest)
    return CtxClient("http://ctx.invalid", "k")


def _client(transport: str, ctx: Ctx, monkeypatch):
    return _rest(ctx, monkeypatch) if transport == "rest" else _mcp(ctx)


def _passage(client, root: str = ROOT, **kwargs) -> tuple[list[str], bool]:
    """The ids of the passages found, and whether the answer says that they are of *root*."""
    data = client.search(WORDS, category=CATEGORY, types=["checkpoint"], root_session=root, **kwargs)
    return [row["id"] for row in data["results"]], of_session(data, root)


transports = pytest.mark.parametrize("transport", ["mcp", "rest"])


# -- the clients -------------------------------------------------------------------------------------


@transports
def test_the_passages_of_one_conversation_come_from_it_alone(transport, monkeypatch):
    ctx = Ctx()
    assert _passage(_client(transport, ctx, monkeypatch)) == ([OWN], True)
    assert ctx.searches == [{"query": WORDS, "category": CATEGORY, "types": ["checkpoint"], "root_session": ROOT}]


@transports
@pytest.mark.parametrize("release", OLDER)
def test_an_older_ctx_never_passes_for_one_that_kept_to_the_conversation(transport, release, monkeypatch):
    """Its answer holds the other conversation's passage beside the own one: both arrive, and nothing says that they
    are of the conversation asked for."""
    ctx = Ctx(release)
    client = _client(transport, ctx, monkeypatch)
    for _ in range(2):
        found, kept = _passage(client)
        assert not kept and {OWN, FOREIGN} <= set(found)


@pytest.mark.parametrize("release", OLDER)
def test_an_older_ctx_costs_no_refusal_more_than_before(release):
    """What the same search costs without the field, as before 0.21.5, search by search."""
    before, now = Ctx(release), Ctx(release)
    old, new = _mcp(before), _mcp(now)
    for n in range(4):
        old.search(WORDS, category=CATEGORY, types=["checkpoint"])
        _passage(new)
        assert now.searches == before.searches and now.refused == before.refused, n


@pytest.mark.parametrize("release", [NEWEST, *OLDER])
def test_a_tool_whose_schema_is_not_known_gets_the_search_of_before(release):
    """An open schema promises nothing: whatever is behind it can drop an argument it does not know, and answers from
    every conversation without a word. ctx closes its schemas."""
    ctx, before = Ctx(release), Ctx(release)
    client, old = _mcp(ctx, schema=None), _mcp(before, schema=None)
    for _ in range(3):
        found, kept = _passage(client)
        old.search(WORDS, category=CATEGORY, types=["checkpoint"])
        assert not kept and {OWN, FOREIGN} <= set(found)
    assert ctx.searches == before.searches and ctx.refused == before.refused


def test_a_schema_registered_again_after_a_ctx_update_is_used_at_once():
    ctx = Ctx("v5.103.85")
    registered = {"release": ctx.release}
    client = McpClient(ctx.dispatch, declared=lambda tool: frozenset(RELEASES[registered["release"]][tool]))
    assert _passage(client)[1] is False
    ctx.release = NEWEST  # updated, and Hermes keeps the schema
    assert _passage(client)[1] is False
    registered["release"] = NEWEST
    assert _passage(client) == ([OWN], True)
    assert ctx.refused == 0


@pytest.mark.parametrize("by_hermes", [True, False], ids=["refused by Hermes", "refused by ctx"])
@pytest.mark.parametrize("release", OLDER)
def test_a_ctx_set_back_under_the_registered_schema_is_read_by_its_refusal(release, by_hermes):
    ctx, before = Ctx(release, by_hermes=by_hermes), Ctx(release, by_hermes=by_hermes)
    client, old = _mcp(ctx, schema=NEWEST), _mcp(before)
    for _ in range(3):
        old.search(WORDS, category=CATEGORY, types=["checkpoint"])
        found, kept = _passage(client)
        assert not kept and {OWN, FOREIGN} <= set(found)
    asked = ["root_session" in args for args in ctx.searches]
    assert asked[0] and not any(asked[1:]), "the refusal is remembered"
    # Before v5.8.0 the refusal names the types too, and takes the place of the one for them.
    assert ctx.refused == before.refused + (0 if release == "v5.7.0" else 1)


@transports
@pytest.mark.parametrize("release", [NEWEST, "v5.103.85"])
def test_the_root_of_conversations_without_an_id_is_never_sent(transport, release, monkeypatch):
    """Every conversation Hermes gave no id is saved under it."""
    ctx = Ctx(release)
    found, kept = _passage(_client(transport, ctx, monkeypatch), UNKNOWN_ROOT)
    assert not kept and {OWN, FOREIGN} <= set(found)
    assert all("root_session" not in args for args in ctx.searches)


@transports
def test_other_types_than_the_saved_turns_are_refused_before_a_request(transport, monkeypatch):
    ctx = Ctx()
    client = _client(transport, ctx, monkeypatch)
    for types in (["knowledge"], ["checkpoint", "insight"]):
        with pytest.raises(CtxApiError, match=r'send it with types \["checkpoint"\]') as caught:
            client.search(WORDS, types=types, root_session=ROOT)
        assert caught.value.code == "invalid_body"
    assert ctx.searches == []
    client.search(WORDS, root_session=ROOT)
    assert ctx.searches == [{"query": WORDS, "types": ["checkpoint"], "root_session": ROOT}]


@pytest.mark.parametrize("echo", ["another root", "", 7, ["x"]])
def test_rest_takes_only_the_echo_of_its_own_conversation(echo, monkeypatch):
    ctx = Ctx()
    ctx.echo = echo
    assert _passage(_rest(ctx, monkeypatch))[1] is False


@pytest.mark.parametrize("answer", ["", {"rows": []}, [1], "no list"])
def test_rest_takes_an_answer_without_rows_as_no_word_on_the_passage(answer, monkeypatch):
    ctx = Ctx()
    ctx.answer = answer
    with pytest.raises(CtxApiError, match="lists no results"):
        _passage(_rest(ctx, monkeypatch))


@transports
def test_the_other_searches_do_not_name_a_conversation(transport, monkeypatch):
    ctx = Ctx()
    data = _client(transport, ctx, monkeypatch).search(WORDS, types=["checkpoint"])
    assert ctx.searches == [{"query": WORDS, "types": ["checkpoint"]}]
    assert not of_session(data, ROOT) and not of_session(data, "")


# -- a failure of the ask with the types is no "not there" (#854's review, L2 and L3) ------------------


def _updated_with_the_types_out() -> Ctx:
    """A server whose refusal of the type a client remembers, updated since to one that leaves saved turns out of a
    search without types."""
    ctx = Ctx("v5.52.0")
    ctx.client = _mcp(ctx, schema="v5.52.0")
    _passage(ctx.client)
    ctx.release, ctx.leaves_out = "v5.103.85", True
    return ctx


def test_a_passage_is_not_reported_missing_when_the_ask_with_the_types_fails():
    ctx = _updated_with_the_types_out()
    ctx.error = "read rate limit exceeded (60/min)"
    with pytest.raises(CtxApiError, match="rate limit"):
        _passage(ctx.client)
    ctx.error = None
    assert set(_passage(ctx.client)[0]) == {OWN, FOREIGN}


class UpdatedTitleCtx(TitleCtx):
    """The same for the head of a chain; ``fails`` answers the next searches with types."""

    fails: str | None = None
    leaves_out = False

    def dispatch(self, name: str, args: dict) -> str:
        if name.endswith("__search") and not args.get("title"):
            if args.get("types") and self.fails is not None:
                self.searches.append(dict(args))
                return json.dumps({"error": self.fails})
            if not args.get("types") and self.leaves_out:
                self.searches.append(dict(args))
                return json.dumps({"result": "[]"})
        return super().dispatch(name, args)


@pytest.mark.parametrize("error", ["upstream answered 503", "Rate limit exceeded: max 60 reads per 60 seconds"])
def test_a_head_is_not_reported_missing_when_the_ask_with_the_types_fails(error):
    """Before 0.21.5 the empty answer without types stood: "no head", and the checkpoint began a new chain over the
    head that is there."""
    ctx = UpdatedTitleCtx("v5.52.0", by_hermes=False)
    client = McpClient(ctx.dispatch)
    assert client.search(TITLE, exact_title=True, types=["checkpoint"])["results"][0]["id"] == HEAD_ID
    ctx.release, ctx.leaves_out, ctx.fails = "v5.103.85", True, error
    with pytest.raises(CtxApiError, match=error[:10]):
        client.search(TITLE, exact_title=True, types=["checkpoint"])
    ctx.fails = None
    assert _lookup(client) is not None


def test_the_ask_that_decides_whether_there_is_a_head_gets_all_the_time_left(monkeypatch):
    """At a timeout of a second it was not sent: half of what is left is under the minimum an extra ask needs."""
    ctx = UpdatedTitleCtx("v5.52.0", by_hermes=False)
    client = McpClient(ctx.dispatch)
    client.search(TITLE, exact_title=True, types=["checkpoint"])
    ctx.release, ctx.leaves_out = "v5.103.85", True
    clock, timeouts, cost = SimpleNamespace(now=1000.0), [], 0.3
    monkeypatch.setattr(mcp_client, "time", SimpleNamespace(monotonic=lambda: clock.now))
    call = client._call

    def timed(tool, args, timeout=None):
        timeouts.append(timeout)
        clock.now += cost
        return call(tool, args, None)

    client._call = timed
    found = client.search(TITLE, exact_title=True, types=["checkpoint"], timeout=1.0)
    assert found["results"][0]["id"] == HEAD_ID
    assert timeouts == [pytest.approx(1.0), pytest.approx(0.7)]


def test_a_slow_older_ctx_still_gets_its_first_checkpoint(monkeypatch):
    """With less left than the minimum the ask is not sent, as before: a failure there would come back at every
    checkpoint of a conversation without a head, on a server that refuses the type each time."""
    ctx = UpdatedTitleCtx("v5.52.0", by_hermes=False, head=False, others=0)
    client = McpClient(ctx.dispatch)
    asked = {"exact_title": True, "types": ["checkpoint"], "tags": ["checkpoint-head"]}
    client.search(TITLE, **asked)
    ctx.searches.clear()
    clock = SimpleNamespace(now=1000.0)
    monkeypatch.setattr(mcp_client, "time", SimpleNamespace(monotonic=lambda: clock.now))
    call = client._call

    def timed(tool, args, timeout=None):
        clock.now += 0.6
        if timeout < 0.6:
            raise CtxApiError("mcp search: no answer", code="timeout")
        return call(tool, args, None)

    client._call = timed
    assert client.search(TITLE, **asked, timeout=1.0)["results"] == []
    assert len(ctx.searches) == 1


@pytest.mark.parametrize("by_hermes", [True, False], ids=["refused by Hermes", "refused by ctx"])
@pytest.mark.parametrize("head", [True, False], ids=["with a head", "an empty store"])
def test_a_refusal_that_names_the_types_too_is_not_asked_for_again(head, by_hermes):
    """ctx before v5.8.0 names ``title`` and ``types`` in one refusal: one error answer for the first head search,
    not two or three."""
    ctx = TitleCtx("v5.7.0", by_hermes=by_hermes, head=head, others=12 if head else 0)
    McpClient(ctx.dispatch).search(TITLE, exact_title=True, types=["checkpoint"], tags=["checkpoint-head"])
    refused = [args for args in ctx.searches if set(args) - set(RELEASES["v5.7.0"]["search"])]
    assert len(refused) == 1 and len(ctx.searches) == 2


# -- the agent's tool and the operator's command -------------------------------------------------------


def _tool(client, args: dict) -> dict:
    provider = SimpleNamespace(
        _active=True,
        _client=client,
        _config={"prefetch_types_exclude": ["checkpoint"]},
        _profile="default",
        _bound_secrets=lambda: (),
    )
    return json.loads(tools.handle_tool_call(provider, "ctx_search", {"query": WORDS, "category": CATEGORY, **args}))


@transports
def test_the_search_tool_answers_a_conversation_without_a_note(transport, monkeypatch):
    ctx = Ctx()
    client = _client(transport, ctx, monkeypatch)
    for args in ({"types": ["checkpoint"]}, {}, {"types": "checkpoint,checkpoint"}):  # the field implies the type
        out = _tool(client, {"root_session": ROOT, **args})
        assert [row["id"] for row in out["results"]] == [OWN] and "session_note" not in out
        assert out["results"][0]["scope"] == SCOPE, "the text asks to compare it with the head's"
    assert "scope" not in _tool(client, {"types": ["checkpoint"]})["results"][0]
    ctx.searches = [{**args, "types": sorted(set(args["types"]))} for args in ctx.searches[:-1]]
    assert {json.dumps(args, sort_keys=True) for args in ctx.searches} == {
        json.dumps(
            {"query": WORDS, "category": CATEGORY, "types": ["checkpoint"], "root_session": ROOT}, sort_keys=True
        )
    }


@transports
@pytest.mark.parametrize("types", [["checkpoint"], ["checkpoint", "checkpoint"], None], ids=["named", "twice", "none"])
@pytest.mark.parametrize("release", OLDER)
def test_the_search_tool_says_first_that_an_older_ctx_searched_every_conversation(
    transport, release, types, monkeypatch
):
    out = _tool(_client(transport, Ctx(release), monkeypatch), {"types": types, "root_session": ROOT})
    assert next(iter(out)) == "session_note" and out["session_note"] == SESSION_NOTE
    assert "source_block_ids" in SESSION_NOTE and "read the listed parts" in SESSION_NOTE
    assert FOREIGN in [row["id"] for row in out["results"]]


@pytest.mark.parametrize("types", [["checkpoint"], ["checkpoint", "checkpoint"]], ids=["named", "twice"])
@pytest.mark.parametrize("root", [UNKNOWN_ROOT, ""])
def test_the_search_tool_says_so_as_well_for_a_conversation_without_an_id(root, types):
    ctx = Ctx()
    assert "session_note" in _tool(_mcp(ctx), {"types": types, "root_session": root})
    assert "root_session" not in ctx.searches[-1]


def test_the_search_tool_without_a_conversation_is_as_before():
    ctx = Ctx()
    for args in ({}, {"types": ["checkpoint"]}, {"root_session": ""}):
        assert "session_note" not in _tool(_mcp(ctx), args)
    assert "send it with types" in _tool(_mcp(ctx), {"types": ["knowledge"], "root_session": ROOT})["error"]


@pytest.mark.parametrize("release", [NEWEST, "v5.103.85"])
def test_the_search_command_names_the_conversation(release, monkeypatch, capsys):
    ctx = Ctx(release)
    monkeypatch.setattr(cli, "_client", lambda config: _rest(ctx, monkeypatch))
    args = SimpleNamespace(
        text=WORDS, category=CATEGORY, tag=None, type=None, all_types=False, root_session=ROOT, ctx_command="search"
    )
    assert cli.cmd_search(args, None, {"prefetch_types_exclude": ["checkpoint"]}) == 0
    out = capsys.readouterr().out
    assert out.startswith(f"Note: {SESSION_NOTE}") == (release != NEWEST)
    assert (FOREIGN in out) == (release != NEWEST) and f"(id: {OWN}, scope: {SCOPE})" in out
    assert ctx.searches == [{"query": WORDS, "category": CATEGORY, "types": ["checkpoint"], "root_session": ROOT}]


def test_the_search_command_takes_no_empty_id(monkeypatch, capsys):
    """An unset shell variable: the search went over every conversation without a word."""
    ctx = Ctx()
    monkeypatch.setattr(cli, "_client", lambda config: _rest(ctx, monkeypatch))
    args = SimpleNamespace(text=WORDS, category=None, tag=None, type=["checkpoint"], all_types=False, root_session="")
    assert cli.cmd_search(args, None, {}) == 1
    assert "--root-session needs" in capsys.readouterr().out and ctx.searches == []
