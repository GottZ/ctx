"""GottZ/ctx#343: a handover record finds the checkpoint head by its exact title, in the category of the heads.

ctx has the search field ``title`` since v5.103.85. An older server refuses the argument, in its own words or in those
of Hermes, which checks a closed schema itself in the tool dispatch (since v0.23.2; ``call_mcp`` does not today); the
record then searches the title as text as before. An answer that did not keep to the title is no answer: neither is one
of its rows the head, nor does it say that there is none. The arguments the older releases declare come from
ctx_checkpoint's fixture, read from the release tags."""

from __future__ import annotations

import importlib.util
import json
import sys
import types
from pathlib import Path

import pytest

from ctx_handover.engine import commands, ctxrecords, hostcompat, jobs

CHECKPOINT = Path(__file__).resolve().parents[4] / "ctx_checkpoint" / "memory"
RELEASES = json.loads((CHECKPOINT / "tests" / "mcp_arguments.json").read_text(encoding="utf-8"))["releases"]
TYPE_HIDDEN = json.loads((CHECKPOINT / "tests" / "mcp_answers.json").read_text(encoding="utf-8"))["search"][
    "types_refused"
]
OLDER = [release for release, tools in RELEASES.items() if "title" not in tools["search"]]
NEWEST = "v5.103.85"
ROOT = "20261224_120000_i343aa"
TITLE = f"Compaction checkpoint head {ROOT}"
HEAD_ID = "0199aaaa-bbbb-7ccc-8ddd-eeeeffff0343"
HEADS = "compaction-checkpoints"


class Ctx:
    """``call_mcp`` of one ctx release: a search with an argument it does not declare is refused, by ctx or
    (``by_hermes``) in Hermes' words. ``drops_title``: something in front of it takes any argument and drops it."""

    def __init__(self, release: str = NEWEST, *, by_hermes: bool = False, category: str = HEADS, head: bool = True):
        self.release, self.by_hermes, self.drops_title = release, by_hermes, False
        self.rows = [self._row(f"0199aaaa-bbbb-7ccc-8ddd-{n:012d}", f"{TITLE[:-2]}{n:02d}", HEADS) for n in range(12)]
        if head:
            self.rows.append(self._row(HEAD_ID, TITLE, category))
        self.searches: list[dict] = []
        self.stores: list[dict] = []

    @staticmethod
    def _row(block_id: str, title: str, category: str) -> dict:
        return {"id": block_id, "title": title, "category": category, "type": "checkpoint"}

    def call_mcp(self, server: str, tool: str, arguments: dict | None = None, timeout: float = 30) -> dict:
        args = dict(arguments or {})
        if tool == "store":
            self.stores.append(args)
            return {"ok": True, "result": "Stored: x (id: 01990000-0000-7000-8000-000000000001, category: handover)"}
        self.searches.append(dict(args))
        declared = RELEASES[self.release]["search"]
        if self.drops_title:
            args.pop("title", None)
        unknown = [name for name in args if name not in declared]
        if unknown and self.by_hermes:
            text = f"{', '.join(unknown)}: not a parameter of mcp__ctx__search. The tool was NOT invoked."
            return {"ok": False, "error": f"{text} Valid parameters: {', '.join(declared)}."}
        if unknown:
            names = " ".join(f'"{name}"' for name in unknown)
            text = f'validating "arguments": validating root: unexpected additional properties [{names}]'
            return {"ok": False, "error": text}
        if self.release in ("v5.35.0", "v5.52.0") and args.get("types"):
            return {"ok": False, "error": TYPE_HIDDEN}
        rows = [r for r in self.rows if args.get("category", r["category"]) == r["category"]]
        if "title" in args:
            rows = [r for r in rows if r["title"] == args["title"]]
        if "query" in args:  # ranked: the exact title first
            rows = sorted(rows, key=lambda r: r["title"] != args["query"])
        return {"ok": True, "result": json.dumps(rows[: args.get("limit") or 10])}


@pytest.fixture(autouse=True)
def _fresh_process_memory():
    ctxrecords._older_servers.clear()
    yield
    ctxrecords._older_servers.clear()


def _asked(ctx: Ctx) -> list[str]:
    forms = ["title" if "title" in args else "text" if "types" in args else "text-untyped" for args in ctx.searches]
    ctx.searches.clear()
    return forms


def _head(ctx: Ctx, **kwargs) -> str | None:
    return ctxrecords._checkpoint_head(ctx.call_mcp, "ctx", ROOT, 5.0, **kwargs)


def test_the_head_is_searched_by_title_in_the_heads_category():
    ctx = Ctx()
    assert _head(ctx) == HEAD_ID
    assert ctx.searches == [
        {"title": TITLE, "category": HEADS, "tags": ["checkpoint-head"], "limit": 5, "types": ["checkpoint"]}
    ]


def test_a_root_without_a_head_costs_one_search_by_title():
    ctx = Ctx(head=False)
    assert _head(ctx) is None and _head(ctx) is None
    assert _asked(ctx) == ["title", "title"]


@pytest.mark.parametrize("by_hermes", [True, False], ids=["refused by Hermes", "refused by ctx"])
@pytest.mark.parametrize("release", OLDER)
def test_every_older_release_is_searched_by_text(release, by_hermes):
    ctx = Ctx(release, by_hermes=by_hermes)
    assert _head(ctx) == HEAD_ID
    before_types = "types" not in RELEASES[release]["search"]  # one refusal names both arguments
    hidden = release in ("v5.35.0", "v5.52.0")
    last = "text-untyped" if before_types or hidden else "text"
    assert _asked(ctx) == (["title", "text", "text-untyped"] if hidden else ["title", last])
    assert _head(ctx) == HEAD_ID
    assert _asked(ctx) == [last], "the refusal is remembered"


@pytest.mark.parametrize("head", [True, False], ids=["with a head", "without"])
def test_an_answer_that_did_not_keep_to_the_title_is_no_answer(head):
    ctx = Ctx(head=head)
    ctx.drops_title = True
    assert _head(ctx) == (HEAD_ID if head else None)
    assert _asked(ctx) == ["title", "text"]


def test_a_server_updated_meanwhile_is_asked_by_title_after_a_miss():
    ctx = Ctx("v5.103.84", head=False)
    assert _head(ctx) is None and _head(ctx) is None
    assert _asked(ctx) == ["title", "text", "text"]
    ctx.release = NEWEST
    assert _head(ctx) is None
    assert _asked(ctx) == ["title"]


@pytest.mark.parametrize("release", list(RELEASES))
def test_a_title_the_registered_tool_does_not_declare_is_not_sent(monkeypatch, release):
    """``call_mcp`` checks no arguments: each refusal is an error answer of the entry, and Hermes pauses it after three
    in a row, for the checkpoints of the profile as well. Read from the schema, the title costs none; the type costs
    one on a server before #342, as before."""
    monkeypatch.setattr(
        hostcompat, "mcp_tool_arguments", lambda server, tool: frozenset(RELEASES[release][tool]), raising=False
    )
    ctx = Ctx(release)
    assert _head(ctx) == HEAD_ID
    takes_no_type = release in ("v5.7.0", "v5.35.0", "v5.52.0")
    by_text = ["text", "text-untyped"] if takes_no_type else ["text"]
    assert _asked(ctx) == (by_text if release in OLDER else ["title"])


def test_a_schema_hermes_kept_from_before_an_update_hides_no_head(monkeypatch):
    """Hermes keeps the schema of its first connection while ctx is updated under it. The search still names the type,
    which the server takes by now: it may leave checkpoints out of a search that names none."""
    monkeypatch.setattr(
        hostcompat, "mcp_tool_arguments", lambda server, tool: frozenset(RELEASES["v5.7.0"][tool]), raising=False
    )
    ctx = Ctx()
    assert _head(ctx) == HEAD_ID
    assert _asked(ctx) == ["text"]


def test_the_registered_arguments_are_read_from_hermes_registry():
    pytest.importorskip("tools.registry")
    from tools.registry import registry

    parameters = {"type": "object", "properties": {"query": {"type": "string"}}, "additionalProperties": False}
    name = "mcp__ctx_prod__search"
    schema = {"name": name, "description": "ctx search", "parameters": parameters}
    registry.register(name=name, toolset="mcp-ctx-prod", schema=schema, handler=lambda args, **_: "{}")
    try:
        assert hostcompat.mcp_tool_arguments("ctx-prod", "search") == {"query"}
        assert hostcompat.mcp_tool_arguments("ctx-prod", "store") is None
        parameters["additionalProperties"] = True
        assert hostcompat.mcp_tool_arguments("ctx-prod", "search") is None, "an open schema promises nothing"
    finally:
        registry.deregister(name)


def test_a_block_of_that_title_in_another_category_is_not_the_head():
    """ctx_checkpoint looks for its head in its own category alone."""
    assert _head(Ctx(category="notes")) is None
    assert _head(Ctx(category="notes"), category="notes") == HEAD_ID


# -- the category of the heads -------------------------------------------------------------------------


def _config(**section) -> dict:
    return {
        "memory": {"provider": "ctx_checkpoint", "ctx_checkpoint": section},
        "plugins": {"entries": {"ctx_handover": {"mcp_allowlist": ["ctx"]}}},
    }


CATEGORY_CASES = [
    ({}, None, HEADS),
    ({"category": "chains"}, None, "chains"),
    ({"category": "  chains  "}, {"checkpoint_category": "from-ctx-json"}, "chains"),
    ({"checkpoint_category": "engine", "category": "plugin"}, None, "engine"),
    ({"checkpoint_category": None, "category": "plugin"}, None, "plugin"),
    ({}, {"checkpoint_category": "from-ctx-json"}, "from-ctx-json"),
    ({}, {"checkpoint_category": None}, HEADS),
    ({}, {"category": "not-its-key-there"}, HEADS),
    ({"category": ""}, {"checkpoint_category": "from-ctx-json"}, HEADS),
    ({"category": 7}, None, "7"),
    ({}, "{no json", HEADS),
    ({}, ["a list"], HEADS),
]


@pytest.mark.parametrize(("section", "ctx_json", "want"), CATEGORY_CASES)
def test_the_category_is_read_as_ctx_checkpoint_reads_it(tmp_path, section, ctx_json, want):
    """The same rule in both plugins: compared with ctx_checkpoint's own settings loader."""
    if ctx_json is not None:
        text = ctx_json if isinstance(ctx_json, str) else json.dumps(ctx_json)
        (tmp_path / "ctx.json").write_text(text, encoding="utf-8")
    config = _config(**section)
    assert ctxrecords.head_category(config, tmp_path) == want

    name = "ctxh_test_checkpoint_memory"
    if name not in sys.modules:
        spec = importlib.util.spec_from_file_location(
            name, CHECKPOINT / "__init__.py", submodule_search_locations=[str(CHECKPOINT)]
        )
        sys.modules[name] = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(sys.modules[name])
    theirs = importlib.import_module(f"{name}.config")
    overlay = theirs.overlay_from_umbrella(theirs.umbrella_section(config))
    assert theirs.load_ctx_config(str(tmp_path), overlay=overlay)["checkpoint_category"] == want


@pytest.mark.parametrize("config", [None, {}, {"memory": "ctx_checkpoint"}, {"memory": {"ctx_checkpoint": "x"}}])
def test_a_config_without_the_section_means_the_default(tmp_path, config):
    assert ctxrecords.head_category(config, tmp_path / "missing") == HEADS


def _outbox(tmp_path):
    from ctx_handover.tests.fakes.surfaces_fake import FakeOutboxLedger
    from ctx_handover.tests.unit.F.test_ctxrecords import _data

    ledger = FakeOutboxLedger(tmp_path / "outbox.sqlite3")
    ledger.now = lambda: 5.0
    ctxrecords.enqueue(ledger, "departure", _data(source_root=ROOT, source_session=ROOT), redact=lambda s: s)
    return ledger


@pytest.mark.parametrize("source", ["config.yaml", "ctx.json"])
@pytest.mark.parametrize("way", ["runtime", "command", "status"])
def test_a_flush_looks_in_the_category_ctx_checkpoint_is_set_to(tmp_path, monkeypatch, way, source):
    """Every caller of ``flush`` hands it the category the operator set for ctx_checkpoint, in ``config.yaml`` or in
    ``ctx.json`` of the Hermes home, not the records' own."""
    config = _config(category="chains") if source == "config.yaml" else _config()
    if source == "ctx.json":
        (tmp_path / "ctx.json").write_text(json.dumps({"checkpoint_category": "chains"}), encoding="utf-8")
    monkeypatch.setattr(hostcompat, "load_config", lambda: config)
    monkeypatch.setattr(hostcompat, "state_db_path", lambda: tmp_path / "state.db")
    ctx, ledger = Ctx(category="chains"), _outbox(tmp_path)
    if way == "runtime":
        assert jobs._flush(ctx)(ledger) == 1
    else:
        backend = commands.EngineBackend.__new__(commands.EngineBackend)
        monkeypatch.setattr(backend, "_ledger", lambda: ledger, raising=False)
        monkeypatch.setattr(backend, "settings", lambda: {"ctx_category": "handover"}, raising=False)
        monkeypatch.setattr(commands.time, "time", lambda: 5.0)
        in_background = types.SimpleNamespace(flush_in_background=lambda flush: flush(ledger))
        monkeypatch.setattr(backend, "_started", lambda: in_background, raising=False)
        answer = backend.flush_outbox(ctx.call_mcp, wait=way == "command")
        assert answer["stored"] == 1 if way == "command" else answer["flushing"] is True
    assert [args["category"] for args in ctx.searches] == ["chains"]
    assert [(args["category"], args["metadata"].get("checkpoint_head")) for args in ctx.stores] == [
        ("handover", HEAD_ID)
    ]
