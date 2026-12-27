"""The recall of a long turn: its beginning and its end are searched, not the whole message.

ctx refuses a query over 10 KB with HTTP 400 (``go/internal/handler/query.go``), and below that its embedding, its
full-text ranking and its model calls take longer with the text, while Hermes waits 8 s for ``prefetch()``.
"""

from __future__ import annotations

import json

import pytest

from ctx_plugin import checkpoint as _cp
from ctx_plugin import config as cfg
from ctx_plugin.client import CtxApiError
from ctx_plugin.config import INSIGHT_TYPE, SESSION_DIGEST_TYPE
from ctx_plugin.mcp_client import McpClient

CTX_MAX_QUERY_BYTES = 10 * 1024
LONG = "BEGIN Please check the reverse proxy. " + "A log line that says nothing. " * 700 + "Why is port 8443 mute? END"
KNOWLEDGE = {"id": "k1", "title": "Reverse proxy", "category": "infrastructure", "content": "Port 8443 is the proxy's."}


def _clipped(text: str) -> bool:
    return len(text) <= cfg.DEFAULT_PREFETCH_QUERY_CHARS and text.startswith("BEGIN") and text.endswith("END")


def _setting(tmp_path, value):
    (tmp_path / "ctx.json").write_text(json.dumps({"prefetch_query_chars": value}))
    return cfg.load_ctx_config(str(tmp_path))["prefetch_query_chars"]


# -- the recall ------------------------------------------------------------------


def test_a_turn_ctx_would_refuse_as_a_whole_is_recalled(make_provider):
    p, c = make_provider()
    c.query_result = {"success": True, "sources": [KNOWLEDGE]}
    answer = c.query

    def query(text, **kwargs):  # handler/query.go: len(req.Query) > 10*1024
        if len(text.encode("utf-8")) > CTX_MAX_QUERY_BYTES:
            c.reads.append(("query", text, kwargs))
            raise CtxApiError("Query exceeds 10KB limit", status=400)
        return answer(text, **kwargs)

    c.query = query
    assert len(LONG.encode("utf-8")) > CTX_MAX_QUERY_BYTES
    assert "Reverse proxy" in p.prefetch(LONG)
    assert [(kind, _clipped(text)) for kind, text, _ in c.reads] == [("query", True)]


def test_a_short_turn_is_sent_as_it_is(make_provider):
    p, c = make_provider()
    p.prefetch("What is the state of the backup?")
    assert [text for _, text, _ in c.reads] == ["What is the state of the backup?"]


def test_the_query_for_session_digests_takes_the_same_text(make_provider):
    p, c = make_provider()
    c.query_result = {"success": True, "sources": [KNOWLEDGE]}
    entry = _cp.entry_state(p._entry_key())
    assert entry.type_to_send(SESSION_DIGEST_TYPE) == _cp.TYPE_ASK
    entry.type_answered(SESSION_DIGEST_TYPE, True)
    typed: list[str] = []
    c.query_types = lambda text, types, **_: typed.append(text) or {"success": True, "sources": []}
    p.prefetch(LONG)
    assert typed == [c.reads[0][1]] and _clipped(typed[0])


def test_the_search_that_stands_in_for_a_failed_query_takes_the_same_text(make_provider):
    p, c = make_provider()
    c.query_raises = CtxApiError("connection error: timeout")
    p.prefetch(LONG)
    assert [(kind, _clipped(text)) for kind, text, _ in c.reads] == [("query", True), ("search", True)]


def test_the_search_for_insights_takes_the_same_text(make_provider):
    p, c = make_provider(config={"prefetch_mode": "search"})
    c.search_result = {"success": True, "results": [KNOWLEDGE], "filters": {"types_left_out": [INSIGHT_TYPE]}}
    p.prefetch(LONG)
    assert [(kind, _clipped(text), k.get("types")) for kind, text, k in c.reads] == [
        ("search", True, None),
        ("search", True, [INSIGHT_TYPE]),
    ]


def test_the_recall_over_mcp_takes_the_same_text(make_provider):
    calls: list[tuple[str, dict]] = []

    def dispatch(name, args, **_):
        calls.append((name.rsplit("__", 1)[-1], dict(args)))
        return json.dumps({"result": json.dumps({"confidence": "confident", "sources": [KNOWLEDGE]})})

    p, _ = make_provider()
    text, hits = p._recall(LONG, McpClient(dispatch), within_host_wait=True)
    assert hits == 1 and "Reverse proxy" in text
    assert [(tool, _clipped(args["question"])) for tool, args in calls] == [("query", True)]


def test_a_warmed_up_recall_is_matched_by_the_whole_turn(make_provider):
    p, c = make_provider()
    c.query_result = {"success": True, "sources": [KNOWLEDGE]}
    p.queue_prefetch(LONG)
    p._queue_thread.join(timeout=5.0)
    assert "Reverse proxy" in p.prefetch(LONG)
    assert len(c.reads) == 1 and _clipped(c.reads[0][1]), "the same turn needs no second query"
    other = LONG[:6000] + "MIDDLE" + LONG[6000:]
    limit = cfg.DEFAULT_PREFETCH_QUERY_CHARS
    assert cfg.clip_query(other, limit) == cfg.clip_query(LONG, limit), "premise: only the middle differs"
    p.queue_prefetch(LONG)
    p._queue_thread.join(timeout=5.0)
    p.prefetch(other)
    assert len(c.reads) == 3, "another turn does not get the warmed-up answer"


def test_the_setting_reaches_the_recall(make_provider):
    p, c = make_provider(config={"prefetch_query_chars": 400})
    p.prefetch(LONG)
    assert len(c.reads[-1][1]) <= 400
    p, c = make_provider(profile="other", config={"prefetch_query_chars": 0})
    p.prefetch(LONG)
    assert c.reads[-1][1] == LONG


def test_the_tools_send_what_the_model_passes(make_provider):
    p, c = make_provider()
    p.handle_tool_call("ctx_query", {"text": LONG})
    p.handle_tool_call("ctx_search", {"query": LONG})
    assert [text for _, text, _ in c.reads] == [LONG, LONG]


# -- clip_query ------------------------------------------------------------------


def test_the_beginning_gets_most_of_the_room():
    out = cfg.clip_query(LONG, 1700)
    assert len(out) <= 1700 and out.startswith("BEGIN") and out.endswith("END")
    head, tail = out.split("\n…\n")
    assert len(head) > 2 * len(tail)


def test_a_text_of_the_limit_is_not_clipped():
    text = "word " * 199 + "words"
    assert len(text) == 1000
    assert cfg.clip_query(text, 1000) == text
    assert "…" in cfg.clip_query(text + "s", 1000)


@pytest.mark.parametrize("space", [" ", "\n"], ids=["spaces", "line breaks"])
def test_words_are_not_cut(space):
    words = [f"word{i:04d}" for i in range(2000)]
    for limit in range(1000, 1010):  # both cuts move through every place in a word
        assert set(cfg.clip_query(space.join(words), limit).replace("…", " ").split()) <= set(words)


def test_a_word_longer_than_the_room_is_cut_instead_of_dropped():
    """The only boundaries are far from the two cuts: giving up everything behind them would leave next to nothing."""
    out = cfg.clip_query("first " + "A" * 50_000 + " last", 1000)
    head, tail = out.split("\n…\n")
    assert head.startswith("first A") and tail.endswith("A last") and len(out) == 1000


@pytest.mark.parametrize("limit", [1, 2, 3, 4, 5, 200, 201, 999, 1700, 2500])
def test_a_text_without_white_space_keeps_the_limit(limit):
    out = cfg.clip_query("A" * 50_000, limit)
    assert len(out) == limit and out.startswith("A")


@pytest.mark.parametrize("char", ["a", "ä", "漢", "🧠"])
def test_every_limit_the_setting_takes_stays_below_ctx_limit(char, tmp_path):
    for limit in (cfg.DEFAULT_PREFETCH_QUERY_CHARS, _setting(tmp_path, 10**9)):
        assert len(cfg.clip_query(char * 50_000, limit).encode("utf-8")) <= CTX_MAX_QUERY_BYTES


# -- the setting -----------------------------------------------------------------


@pytest.mark.parametrize(
    ("value", "expected"),
    [(800, 800), ("900", 900), (0, 0), (-5, 0), (50, 200), (99_999, 2500), ("many", 1000), ([], 1000), (None, 1000)],
)
def test_the_setting_is_clamped(tmp_path, value, expected):
    assert _setting(tmp_path, value) == expected


def test_the_setting_in_the_config_yaml_section(tmp_path):
    overlay = cfg.overlay_from_umbrella({"memory": True, "prefetch_query_chars": 400})
    assert cfg.load_ctx_config(str(tmp_path), overlay=overlay)["prefetch_query_chars"] == 400


def test_the_default(tmp_path):
    assert cfg.load_ctx_config(str(tmp_path))["prefetch_query_chars"] == cfg.DEFAULT_PREFETCH_QUERY_CHARS == 1000
