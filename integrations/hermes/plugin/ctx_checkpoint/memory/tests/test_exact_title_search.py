"""The head of a chain is searched by its exact title (GottZ/ctx#343), and by its title as text on an older ctx.

ctx answers ``title`` from an index since v5.103.85. An older one refuses the argument over MCP (its own go-sdk or, in
front of it, Hermes' argument check), and ignores it over REST: that answer lists other blocks, without the echo
``filters.title``. Neither may be read as "this is the head" or as "there is no head": the first continues another
conversation's chain, the second writes a new head over the one that is there. The declared arguments of the older
releases are read from their tags (``mcp_arguments.json``).
"""

from __future__ import annotations

import json
from pathlib import Path

import pytest

from ctx_plugin import client as client_mod
from ctx_plugin import mcp_client
from ctx_plugin.checkpoint import ChainWriter, _ChainRun, head_title_for, window_writes
from ctx_plugin.client import CtxApiError, CtxClient
from ctx_plugin.mcp_client import McpClient

TESTS = Path(__file__).resolve().parent
RELEASES = json.loads((TESTS / "mcp_arguments.json").read_text(encoding="utf-8"))["releases"]
TYPE_HIDDEN = json.loads((TESTS / "mcp_answers.json").read_text(encoding="utf-8"))["search"]["types_refused"]
OLDER = [release for release, tools in RELEASES.items() if "title" not in tools["search"]]
NEWEST = "v5.103.85"
CATEGORY = "compaction-checkpoints"
ROOT = "20261224_120000_i343aa"
TITLE = head_title_for(ROOT)
HEAD_ID = "019f6000-0000-7000-8000-000000000001"
MANIFEST_ID = "019f6000-0000-7000-8000-000000000201"
OTHER_MANIFEST = "019f6000-0000-7000-8000-000000000299"


def _by_ctx(tool: str, names: list[str]) -> str:
    """The go-sdk's refusal (jsonschema-go v0.4.3 ``validate.go``: ``unexpected additional properties %q``)."""
    quoted = " ".join(f'"{name}"' for name in names)
    return f'validating "arguments": validating root: unexpected additional properties [{quoted}]'


def _by_hermes(declared: list[str]):
    """Hermes' refusal in front of ctx (``tools/arg_validation.py`` ``_closed_schema_refusal``, v0.23.2 on)."""

    def text(tool: str, names: list[str]) -> str:
        return (
            f"{', '.join(names)}: not a parameter of mcp__ctx__{tool}. The tool was NOT invoked. "
            f"Valid parameters: {', '.join(declared)}."
        )

    return text


class Ctx:
    """The ``search`` and ``get`` tools of one ctx release, with Hermes' or ctx's refusal of an argument they do not
    declare. ``drops_title``: something between Hermes and ctx takes any argument and drops ``title``."""

    def __init__(self, release: str = NEWEST, *, by_hermes: bool = True, head: bool = True, others: int = 12) -> None:
        self.release = release
        self.by_hermes = by_hermes
        self.drops_title = False
        self.error: str | None = None
        # Newest first, as ctx lists: heads of other conversations, a part, then the head.
        self.rows = [
            self._row(f"019f6000-0000-7000-8000-{n:012d}", f"{TITLE[:-2]}{n:02d}") for n in range(100, 100 + others)
        ]
        self.rows.append(self._row("019f6000-0000-7000-8000-0000000000aa", f"{TITLE} part 1", tags=[]))
        if head:
            self.rows.append(self._row(HEAD_ID, TITLE))
        self.searches: list[dict] = []

    @staticmethod
    def _row(block_id: str, title: str, tags=("checkpoint-head",)) -> dict:
        return {"id": block_id, "title": title, "category": CATEGORY, "type": "checkpoint", "tags": list(tags)}

    def dispatch(self, name: str, args: dict) -> str:
        tool = name.rsplit("__", 1)[-1]
        if tool == "get":
            manifest = MANIFEST_ID if args["id"] == HEAD_ID else OTHER_MANIFEST
            return json.dumps({"result": json.dumps({"id": args["id"], "metadata": {"latest_manifest_id": manifest}})})
        assert tool == "search", tool
        self.searches.append(dict(args))
        if self.error is not None:
            return json.dumps({"error": self.error})
        declared = RELEASES[self.release]["search"]
        if self.drops_title:
            args = {key: value for key, value in args.items() if key != "title"}
        unknown = [key for key in args if key not in declared]
        if unknown:
            refuse = _by_hermes(declared) if self.by_hermes else _by_ctx
            return json.dumps({"error": refuse(tool, unknown)})
        if self.release in ("v5.35.0", "v5.52.0") and "checkpoint" in (args.get("types") or []):
            return json.dumps({"error": TYPE_HIDDEN})
        rows = [r for r in self.rows if set(args.get("tags") or r["tags"]) <= set(r["tags"])]
        if args.get("title"):
            rows = [r for r in rows if r["title"] == args["title"]]
        if args.get("query"):  # ranked: the exact title first, then the titles that share its words
            rows = sorted(rows, key=lambda r: r["title"] != args["query"])
        return json.dumps({"result": json.dumps(rows[: args.get("limit") or 10])})


def _asked(ctx: Ctx) -> list[str]:
    """Each search by what it asked with: ``title``, or ``text`` with and ``text-untyped`` without types."""
    forms = ["title" if "title" in args else "text" if "types" in args else "text-untyped" for args in ctx.searches]
    ctx.searches.clear()
    return forms


def _lookup(client, *, tagged: bool = True) -> str | None:
    writer = ChainWriter(client=client, category=CATEGORY)
    run = _ChainRun(deadline=writer.monotonic() + 30.0, budget_s=30.0, window_writes=window_writes(writer.max_parts))
    return writer.load_previous_head(TITLE, run, tagged=tagged)[0]


# -- MCP ---------------------------------------------------------------------------------------------


def test_the_head_is_searched_by_its_title_and_nothing_else():
    ctx = Ctx()
    assert _lookup(McpClient(ctx.dispatch)) == MANIFEST_ID
    assert ctx.searches == [
        {
            "title": TITLE,
            "category": CATEGORY,
            "tags": ["checkpoint-head"],
            "limit": 10,
            "types": ["checkpoint"],
        }
    ]


def test_the_first_checkpoint_of_a_root_never_ranks_the_title():
    """No head: ctx's answer by title is the whole answer. The text search it saves reads the vectors of every
    checkpoint (issue #343)."""
    ctx = Ctx(head=False)
    client = McpClient(ctx.dispatch)
    assert _lookup(client) is None and _lookup(client, tagged=False) is None
    assert _asked(ctx) == ["title", "title"]


@pytest.mark.parametrize("by_hermes", [True, False], ids=["refused by Hermes", "refused by ctx"])
@pytest.mark.parametrize("release", OLDER)
def test_every_older_release_is_searched_by_text_and_finds_the_head(release, by_hermes):
    ctx = Ctx(release, by_hermes=by_hermes)
    client = McpClient(ctx.dispatch)
    assert _lookup(client) == MANIFEST_ID
    untyped = release in ("v5.7.0", "v5.35.0", "v5.52.0")
    # Before v5.8.0 the one refusal names title and types: neither is sent again (0.21.5).
    typed = [] if release == "v5.7.0" else ["text"]
    assert _asked(ctx) == ["title", *typed, *(["text-untyped"] if untyped else [])]
    assert _lookup(client) == MANIFEST_ID
    assert _asked(ctx) == (["text-untyped"] if untyped else ["text"]), "the refusals are remembered"


@pytest.mark.parametrize("by_hermes", [True, False], ids=["refused by Hermes", "refused by ctx"])
def test_a_refusal_of_the_title_is_none_of_the_types(by_hermes):
    """Hermes names the declared arguments behind the refused one: ``title: not a parameter … Valid parameters: …,
    types, …``. A server that takes ``types`` keeps getting them."""
    ctx = Ctx("v5.103.84", by_hermes=by_hermes)
    client = McpClient(ctx.dispatch)
    client.search(TITLE, types=["checkpoint"], exact_title=True)
    client.search("plans", types=["checkpoint"])
    assert _asked(ctx) == ["title", "text", "text"] and not client._refused_types


def test_a_refusal_raised_by_the_dispatch_falls_back_too():
    ctx = Ctx("v5.103.84")

    def dispatch(name, args):
        if "title" in args:
            raise RuntimeError(_by_ctx("search", ["title"]))
        return ctx.dispatch(name, args)

    assert _lookup(McpClient(dispatch)) == MANIFEST_ID


def test_a_miss_on_an_older_server_asks_by_title_again():
    """The server is updated while the client runs. Found heads keep to the text search; the first search that finds
    none lets the next one ask by title. A search keeps the memory it has just set, so on a server that stays old
    searches without a head cost the refused call every other time."""
    ctx = Ctx("v5.103.84", head=False)
    client = McpClient(ctx.dispatch)
    for _ in range(4):
        assert _lookup(client) is None
    assert _asked(ctx) == ["title", "text", "text", "title", "text", "text"]
    ctx.release = NEWEST
    assert _lookup(client) is None
    assert _lookup(client) is None
    assert _asked(ctx) == ["title", "title"]


@pytest.mark.parametrize("head", [True, False], ids=["with a head", "without"])
def test_an_answer_with_other_titles_is_no_answer_by_title(head):
    """Something in front of ctx dropped the argument: the answer lists the ten newest heads. None of them is the
    head, and that says nothing about whether there is one."""
    ctx = Ctx(head=head)
    ctx.drops_title = True
    assert _lookup(McpClient(ctx.dispatch)) == (MANIFEST_ID if head else None)
    assert _asked(ctx) == ["title", "text"]


def test_an_empty_answer_is_one_whoever_dropped_the_argument():
    """Nothing lies under the category, tag and type of a head: there is no head, and no second search."""
    ctx = Ctx(head=False, others=0)
    ctx.drops_title = True
    assert _lookup(McpClient(ctx.dispatch)) is None
    assert _asked(ctx) == ["title"]


@pytest.mark.parametrize(
    "error",
    [
        "Rate limit exceeded: max 60 reads per 60 seconds",
        "search failed: connection reset",
        'unknown block type "checkpoint"',
        "title: not a parameter anybody knows",
        "MCP server 'ctx' is unreachable",
    ],
)
def test_any_other_error_is_raised_and_nothing_remembered(error):
    ctx = Ctx()
    ctx.error = error
    client = McpClient(ctx.dispatch)
    with pytest.raises(CtxApiError):
        client.search(TITLE, types=["checkpoint"], exact_title=True)
    assert _asked(ctx) == ["title"]
    ctx.error = None
    assert _lookup(client) == MANIFEST_ID
    assert _asked(ctx) == ["title"]


def test_the_fallbacks_share_the_callers_timeout(monkeypatch):
    clock = type("Clock", (), {"now": 1000.0, "monotonic": lambda self: self.now})()
    monkeypatch.setattr(mcp_client, "time", clock)
    ctx = Ctx("v5.52.0")
    client = McpClient(ctx.dispatch)
    call, bounds = client._call, []

    def timed(tool, args, timeout=None):
        bounds.append(timeout)
        clock.now += 0.25
        return call(tool, args, None)

    client._call = timed
    client.search(TITLE, types=["checkpoint"], exact_title=True, timeout=1.0)
    assert bounds == pytest.approx([1.0, 0.75, 0.5])
    client._no_title_argument = False
    clock.now, bounds[:] = 1000.0, []
    with pytest.raises(CtxApiError, match="no time left"):
        client.search(TITLE, types=["checkpoint"], exact_title=True, timeout=0.25)
    assert bounds == [0.25]


def test_the_other_searches_send_no_title():
    ctx = Ctx()
    McpClient(ctx.dispatch).search("plans", category="c", limit=3)
    assert ctx.searches == [{"query": "plans", "category": "c", "limit": 3}]


@pytest.mark.parametrize("by_hermes", [True, False], ids=["refused by Hermes", "refused by ctx"])
@pytest.mark.parametrize("release", list(RELEASES))
def test_the_other_fallbacks_know_both_refusals(release, by_hermes):
    """``types`` (v5.8.0), ``synthesize`` (v5.36.0) and ``fields`` (v5.71.0): the call is repeated without what the
    release does not declare, and the refusal is remembered."""
    calls: list[tuple[str, tuple[str, ...]]] = []

    def dispatch(name, args):
        tool = name.rsplit("__", 1)[-1]
        calls.append((tool, tuple(args)))
        declared = RELEASES[release][tool]
        unknown = [key for key in args if key not in declared]
        if unknown:
            return json.dumps({"error": (_by_hermes(declared) if by_hermes else _by_ctx)(tool, unknown)})
        answers = {"search": [], "get": {"id": HEAD_ID, "scope": "s", "content": "c"}, "query": {"sources": []}}
        return json.dumps({"result": json.dumps(answers[tool])})

    client = McpClient(dispatch)
    for _ in range(2):
        assert client.search("plans", types=["knowledge"])["results"] == []
    typed = "types" in RELEASES[release]["search"]
    assert [("types" in args) for _tool, args in calls] == ([True, True] if typed else [True, False, False, True])
    calls.clear()
    for _ in range(2):
        assert client.query("plans", synthesize=False)["sources"] == []
    recall = "synthesize" in RELEASES[release]["query"]
    assert [tool for tool, _args in calls] == (["query", "query"] if recall else ["query", "search", "search"])
    calls.clear()
    for _ in range(2):
        assert client.get_block(HEAD_ID, fields=["scope"])["block"]["scope"] == "s"
    fields = "fields" in RELEASES[release]["get"]
    assert [("fields" in args) for _tool, args in calls] == ([True, True] if fields else [True, False, False])


@pytest.mark.parametrize("by_hermes", [True, False], ids=["refused by Hermes", "refused by ctx"])
def test_a_refusal_of_another_argument_is_raised(by_hermes):
    """A fallback leaves out what it knows how to do without. ``types_exclude`` narrows an answer: without it the
    answer would hold what the caller asked to leave out."""
    declared = ["query", "question", "id", "types"]

    def dispatch(name, args):
        tool = name.rsplit("__", 1)[-1]
        unknown = [key for key in args if key not in (*declared, "synthesize", "include_content")]
        return json.dumps({"error": (_by_hermes(declared) if by_hermes else _by_ctx)(tool, unknown)})

    client = McpClient(dispatch)
    with pytest.raises(CtxApiError, match="types_exclude"):
        client.search("plans", types=["knowledge"], types_exclude=["checkpoint"])
    with pytest.raises(CtxApiError, match="types_exclude"):
        client.query("plans", types_exclude=["checkpoint"])
    assert not client._refused_types and client._query_retrieval_state == "unknown"


def test_only_a_refusal_before_the_call_counts():
    """Hermes says so of a built-in tool that ran as well: ``x: not a parameter of … and was probably ignored``."""
    text = "fields: not a parameter of mcp__ctx__get and was probably ignored. Valid parameters: id."
    client = McpClient(lambda name, args: json.dumps({"error": text}))
    with pytest.raises(CtxApiError, match="probably ignored"):
        client.get_block(HEAD_ID, fields=["scope"])
    assert not client._whole_blocks


def test_get_goes_on_without_the_keys_only_when_they_are_refused():
    client = McpClient(lambda name, args: json.dumps({"error": _by_ctx("get", ["id"])}))
    with pytest.raises(CtxApiError, match="unexpected additional"):
        client.get_block(HEAD_ID, fields=["scope"])
    assert not client._whole_blocks


@pytest.mark.parametrize(
    "answer",
    [
        *('{"message": "try later"}', '{"success": false}', '{"results": "none"}', '{"results": null}'),
        *('"busy"', "0", "false", '["busy"]', "", "busy"),
    ],
)
def test_an_answer_that_is_no_list_of_rows_is_no_word_on_the_head(answer):
    """ctx answers a list, or null without a row. Anything else comes from something in front of it, and was read as
    "no head"."""
    client = McpClient(lambda name, args: json.dumps({"result": answer}))
    with pytest.raises(CtxApiError, match=r"no list of rows|not JSON"):
        client.search(TITLE, types=["checkpoint"], exact_title=True)


@pytest.mark.parametrize("answer", ["null", "[]", '{"results": []}'])
def test_an_answer_without_a_row_says_that_there_is_no_head(answer):
    client = McpClient(lambda name, args: json.dumps({"result": answer}))
    assert client.search(TITLE, types=["checkpoint"], exact_title=True)["results"] == []


def test_a_title_the_registered_tool_does_not_declare_is_not_sent():
    """The other arguments go out whatever the schema says: Hermes keeps it while ctx is updated under it."""
    ctx = Ctx()
    client = McpClient(ctx.dispatch, declared=lambda tool: frozenset(RELEASES["v5.7.0"][tool]))
    assert _lookup(client) == MANIFEST_ID
    assert _asked(ctx) == ["text"]
    client = McpClient(ctx.dispatch, declared=lambda tool: None)
    assert _lookup(client) == MANIFEST_ID
    assert _asked(ctx) == ["title"]


# -- REST --------------------------------------------------------------------------------------------


class Rest:
    """``POST /api/search`` and ``get`` of a ctx with (``echoes``) or without the field ``title``: one without it
    ignores the field and lists the blocks under the other filters, newest first."""

    def __init__(self, *, echoes: bool, head: bool = True, rows: list[dict] | None = None) -> None:
        self.ctx = Ctx(head=head)
        if rows is not None:
            self.ctx.rows = rows
        self.echoes = echoes
        self.wrong_echo = False
        self.bodies: list[dict] = []
        self.timeouts: list[float] = []

    def __call__(self, request, *, timeout: float):
        body = json.loads(request.data)
        if body.get("action") == "get":
            block = json.loads(json.loads(self.ctx.dispatch("mcp__ctx__get", {"id": body["id"]}))["result"])
            return _Answer({"success": True, "block": block})
        self.bodies.append(body)
        self.timeouts.append(timeout)
        self.ctx.drops_title = not self.echoes
        rows = json.loads(json.loads(self.ctx.dispatch("mcp__ctx__search", body))["result"])
        filters = {"category": body.get("category"), "tags": body.get("tags")}
        if self.echoes and body.get("title"):
            filters["title"] = "another title" if self.wrong_echo else body["title"]
        return _Answer({"success": True, "count": len(rows), "filters": filters, "results": rows, "next_after": None})


class _Answer:
    status = 200

    def __init__(self, body: dict) -> None:
        self.headers: dict[str, str] = {}
        self._body = json.dumps(body).encode()

    def __enter__(self):
        return self

    def __exit__(self, *exc) -> bool:
        return False

    def read(self) -> bytes:
        return self._body


@pytest.fixture
def rest(monkeypatch):
    def serve(**kwargs) -> tuple[Rest, CtxClient]:
        server = Rest(**kwargs)
        monkeypatch.setattr(client_mod, "_urlopen", server)
        return server, CtxClient("http://ctx.invalid", "k")

    return serve


def _sent(server: Rest) -> list[str]:
    forms = ["title" if "title" in body else "text" for body in server.bodies]
    server.bodies.clear()
    return forms


def test_rest_searches_the_head_by_its_title(rest):
    server, client = rest(echoes=True)
    assert _lookup(client) == MANIFEST_ID
    assert server.bodies == [
        {
            "title": TITLE,
            "category": CATEGORY,
            "tags": ["checkpoint-head"],
            "types": ["checkpoint"],
            "limit": 10,
        }
    ]


def test_rest_takes_an_echoed_answer_without_rows_as_no_head(rest):
    server, client = rest(echoes=True, head=False)
    assert _lookup(client) is None and _lookup(client, tagged=False) is None
    assert _sent(server) == ["title", "title"]


@pytest.mark.parametrize("head", [True, False], ids=["with a head", "without"])
def test_rest_never_takes_an_answer_without_the_echo(rest, head):
    """An older ctx lists the ten newest heads. The head is the thirteenth: read as an answer, the listing said that
    there is none."""
    server, client = rest(echoes=False, head=head)
    assert _lookup(client) == (MANIFEST_ID if head else None)
    assert _sent(server) == ["title", "text"]


def test_rest_never_takes_a_row_without_the_echo_whatever_its_title(rest):
    """The listing of an older ctx can hold the head by chance. Without the echo it is still a listing."""
    server, client = rest(echoes=False, rows=[Ctx._row(HEAD_ID, TITLE)])
    data = client.search(TITLE, category=CATEGORY, types=["checkpoint"], limit=10, exact_title=True)
    assert [row["id"] for row in data["results"]] == [HEAD_ID] and "title" not in data["filters"]
    assert _sent(server) == ["title", "text"]


def test_rest_takes_only_the_echo_of_its_own_title(rest):
    server, client = rest(echoes=True)
    server.wrong_echo = True
    assert _lookup(client) == MANIFEST_ID
    assert _sent(server) == ["title", "text"]


def test_rest_asks_an_older_server_by_title_again_after_a_miss(rest):
    server, client = rest(echoes=False)
    for _ in range(3):
        assert _lookup(client) == MANIFEST_ID
    assert _sent(server) == ["title", "text", "text", "text"], "found heads: the refusal is remembered"
    server.ctx.rows.pop()
    for _ in range(3):
        assert _lookup(client) is None
    assert _sent(server) == ["text", "title", "text", "text"]
    server.echoes = True
    assert _lookup(client) is None
    assert _sent(server) == ["title"]


def test_rest_gives_both_requests_one_timeout(rest, monkeypatch):
    server, client = rest(echoes=False)
    clock = {"now": 100.0}
    monkeypatch.setattr(client_mod, "_monotonic", lambda: clock["now"])
    request = client._request

    def timed(*args, **kwargs):
        clock["now"] += 0.4
        return request(*args, **kwargs)

    monkeypatch.setattr(client, "_request", timed)
    client.search(TITLE, exact_title=True, timeout=1.0)
    assert server.timeouts == pytest.approx([1.0, 0.6])
    client._no_title_field = False
    with pytest.raises(CtxApiError, match="timed out"):
        client.search(TITLE, exact_title=True, timeout=0.4)


def test_rest_hands_a_failure_on_without_a_second_search(rest, monkeypatch):
    _server, client = rest(echoes=True)
    asked = []

    def failing(method, path, payload, timeout=None):
        asked.append(payload)
        return {"success": False, "error": "search failed"}

    monkeypatch.setattr(client, "_request", failing)
    assert client.search(TITLE, exact_title=True)["success"] is False
    assert len(asked) == 1 and not client._no_title_field


@pytest.mark.parametrize("remembered", [False, True], ids=["by title", "as text"])
@pytest.mark.parametrize(
    "answer",
    [
        {},
        {"message": "try later"},
        {"success": True, "results": "none"},
        {"success": True, "results": ["busy"]},
        {"success": True, "results": "busy", "filters": {"title": TITLE}},
        {"success": True, "filters": {"title": TITLE}},
    ],
)
def test_rest_takes_an_answer_without_rows_as_no_word_on_the_head(rest, monkeypatch, answer, remembered):
    """Also one that echoes the title."""
    _server, client = rest(echoes=True)
    client._no_title_field = remembered
    monkeypatch.setattr(client, "_request", lambda *_args, **_kwargs: dict(answer))
    with pytest.raises(CtxApiError, match="lists no results"):
        client.search(TITLE, exact_title=True)


def test_rest_takes_null_as_no_rows(rest, monkeypatch):
    _server, client = rest(echoes=False)
    monkeypatch.setattr(client, "_request", lambda *_args, **_kwargs: {"success": True, "results": None})
    assert client.search(TITLE, exact_title=True)["results"] is None


@pytest.mark.parametrize("transport", ["mcp", "rest"])
def test_a_chain_on_an_older_ctx_goes_on_from_its_own_head(rest, transport):
    """The two mistakes the fallback must not make, through the chain writer: a root whose head lies behind ten newer
    ones continues from it, and a root without a head takes none of the listed ones."""

    def client_of(head: bool):
        return (
            rest(echoes=False, head=head)[1] if transport == "rest" else McpClient(Ctx(OLDER[-1], head=head).dispatch)
        )

    assert _lookup(client_of(head=True)) == MANIFEST_ID
    client = client_of(head=False)
    writer = ChainWriter(client=client, category=CATEGORY)
    run = _ChainRun(deadline=writer.monotonic() + 30.0, budget_s=30.0, window_writes=window_writes(writer.max_parts))
    assert writer._previous(run, root=ROOT, digest="d", checkpoint_id="c", cached_manifest_id=None) == (
        None,
        [],
        "none",
    )
