"""The ctx MCP answers this plugin parses, from the fixture the ctx server's own test pins.

``mcp_answers.json`` (next to this file) holds the exact answer texts of the MCP ``store``
tool and the keys of the ``get``/``search`` answers. The ctx side drives its real handlers
with the fixture's write and compares their answers with the file
(``go/internal/handler/mcp_checkpoint_answers_integration_test.go``); this suite hands the
same answers to the plugin, wrapped the way Hermes wraps an MCP text result
(``{"result": "<text>"}``). So a changed answer on the server and a fixture edited to suit
the parser both turn one side red (GottZ/ctx#290).
"""

from __future__ import annotations

import json
from pathlib import Path

import pytest

from ctx_plugin.checkpoint import ChainWriter, _ChainRun, window_writes
from ctx_plugin.client import CtxApiError, store_action, store_block_id
from ctx_plugin.mcp_client import McpClient

FIXTURE = json.loads((Path(__file__).resolve().parent / "mcp_answers.json").read_text(encoding="utf-8"))
WRITE = FIXTURE["write"]
BLOCK_ID = FIXTURE["get"]["sample_id"]
SCOPE = "private"


def _render(template: str) -> str:
    return template.format(title=WRITE["title"], id=BLOCK_ID, category=WRITE["category"])


def _hermes_result(text: str) -> str:
    return json.dumps({"result": text}, ensure_ascii=False)


def _get_answer() -> str:
    """A get answer with exactly the fixture's keys (Go: ``json.MarshalIndent(block, "", "  ")``)."""
    values = {
        "id": BLOCK_ID,
        "title": WRITE["title"],
        "category": WRITE["category"],
        "content": WRITE["changed_content"],
        "metadata": WRITE["metadata"],
        "type": WRITE["type"],
        "scope": SCOPE,
    }
    assert set(values) == set(FIXTURE["get"]["keys"]), "the sample answer must carry exactly the pinned keys"
    return json.dumps(values, indent=2, ensure_ascii=False)


def _search_answer() -> str:
    row = {key: WRITE[key] for key in ("title", "category", "type")} | {"id": BLOCK_ID, "scope": SCOPE}
    assert set(row) == set(FIXTURE["search"]["row_keys"]), "the sample row must carry exactly the pinned keys"
    return json.dumps([row], indent=2, ensure_ascii=False)


def _client(answers: dict[str, str]) -> tuple[McpClient, list]:
    calls: list = []

    def dispatch(name, args):
        calls.append((name, args))
        return _hermes_result(answers[name.rsplit("__", 1)[-1]])

    return McpClient(dispatch), calls


def _store(client: McpClient) -> dict:
    return client.store(
        WRITE["category"],
        WRITE["title"],
        WRITE["content"],
        sensitivity=WRITE["sensitivity"],
        tags=WRITE["tags"],
        type=WRITE["type"],
        metadata=WRITE["metadata"],
        timeout=5.0,
    )


def test_the_fixture_title_carries_a_uuid_ahead_of_the_id_group():
    """The case the id group exists for: a UUID-shaped root session id in the title."""
    assert WRITE["metadata"]["root_session_id"] in WRITE["title"]
    assert WRITE["metadata"]["root_session_id"] != BLOCK_ID


def test_a_stored_answer_yields_the_block_id_of_the_id_group():
    client, calls = _client({"store": _render(FIXTURE["store"]["stored"])})
    data = _store(client)
    assert data["success"] is True
    assert store_block_id(data) == BLOCK_ID
    assert store_action(data) != "noop"
    assert calls[0][0] == "mcp__ctx__store" and calls[0][1]["type"] == WRITE["type"]


def test_a_no_change_answer_is_a_noop_on_the_existing_block():
    """The retry of a chain reuses the parts already stored by this answer (0.10.0)."""
    client, _calls = _client({"store": _render(FIXTURE["store"]["no_change"])})
    data = _store(client)
    assert data["success"] is True
    assert store_action(data) == "noop"
    assert store_block_id(data) == BLOCK_ID


@pytest.mark.parametrize("form", ["stored", "no_change"])
def test_the_chain_writer_counts_each_store_answer_once(form):
    client, _calls = _client({"store": _render(FIXTURE["store"][form])})
    writer = ChainWriter(client=client, category=WRITE["category"])
    run = _ChainRun(deadline=writer.monotonic() + 30.0, budget_s=30.0, window_writes=window_writes(writer.max_parts))
    block_id = writer._store(
        "head", run, title=WRITE["title"], content=WRITE["content"], metadata=WRITE["metadata"], tags=WRITE["tags"]
    )
    assert block_id == BLOCK_ID
    assert (run.writes, run.reused) == ((1, 0) if form == "stored" else (0, 1))


def test_the_head_lookup_reads_search_and_get_answers():
    """search finds the head by its title and names its scope, so the lookup waits for the scope of the run
    (0.21.2); in that scope get yields manifest, fact hashes and checkpoint id."""
    client, calls = _client({"search": _search_answer(), "get": _get_answer()})
    writer = ChainWriter(client=client, category=WRITE["category"])
    run = _ChainRun(deadline=writer.monotonic() + 30.0, budget_s=30.0, window_writes=window_writes(writer.max_parts))
    assert writer.load_previous_head(WRITE["title"], run) == (None, [], "") and run.scope_in_doubt
    calls.clear()
    run.scope = SCOPE
    manifest_id, fact_hashes, checkpoint_id = writer.load_previous_head(WRITE["title"], run)
    meta = WRITE["metadata"]
    assert (manifest_id, fact_hashes, checkpoint_id) == (
        meta["latest_manifest_id"],
        meta["fact_hashes"],
        meta["checkpoint_id"],
    )
    search_args = calls[0][1]
    assert calls[0][0] == "mcp__ctx__search"
    assert search_args["category"] == WRITE["category"]
    assert search_args["tags"] == FIXTURE["search"]["tags"]
    assert search_args["title"] == FIXTURE["search"]["query"] and "query" not in search_args
    assert search_args["types"] == FIXTURE["search"]["types"]
    assert calls[1] == ("mcp__ctx__get", {"id": BLOCK_ID})


@pytest.mark.parametrize("text", ["null", "[]", ""])
def test_a_search_answer_without_rows_is_no_match(text):
    client, _calls = _client({"search": text})
    assert client.search("head") == {"success": True, "results": [], "count": 0}


def test_a_search_answer_that_is_not_json_fails_the_search_without_echoing_it():
    """ctx answers every search as JSON: a text that does not parse was cut on the way (0.21.3)."""
    whole = _search_answer()
    cut = whole[: len(whole) // 2] + "\n\n... [MCP RESULT TRUNCATED] ...\n\n" + whole[-9:]
    client, _calls = _client({"search": cut})
    with pytest.raises(CtxApiError, match="the answer is not JSON") as raised:
        client.search("head")
    assert WRITE["title"] not in str(raised.value)


def test_the_head_lookup_falls_back_on_the_refusal_of_a_server_before_342():
    """A server before GottZ/ctx#342 takes no ``title`` and answers the types with the fixture's refusal: the
    lookup searches again without them and still finds the head; the next lookup does not send them again."""
    calls: list = []

    def dispatch(name, args):
        calls.append((name, args))
        tool = name.rsplit("__", 1)[-1]
        if tool == "search" and "title" in args:
            text = 'validating "arguments": validating root: unexpected additional properties ["title"]'
            return json.dumps({"error": text}, ensure_ascii=False)
        if tool == "search" and "types" in args:
            return json.dumps({"error": FIXTURE["search"]["types_refused"]}, ensure_ascii=False)
        return _hermes_result({"search": _search_answer(), "get": _get_answer()}[tool])

    client = McpClient(dispatch)
    writer = ChainWriter(client=client, category=WRITE["category"])
    run = _ChainRun(deadline=writer.monotonic() + 30.0, budget_s=30.0, window_writes=window_writes(writer.max_parts))
    run.scope = SCOPE
    assert writer.load_previous_head(WRITE["title"], run)[0] == WRITE["metadata"]["latest_manifest_id"]
    assert writer.load_previous_head(WRITE["title"], run)[0] == WRITE["metadata"]["latest_manifest_id"]
    searches = [args for name, args in calls if name == "mcp__ctx__search"]
    assert ["title" in args for args in searches] == [True, False, False, False]
    assert [args.get("types") for args in searches[1:]] == [FIXTURE["search"]["types"], None, None]
