"""A chain lives in the scope it is written to, and a session's prompt names no head of another one: a key
that was moved to another scope since the last checkpoint, over MCP (where no answer names the key's scope
before a block is stored) and over REST, and what an earlier version left behind (heads recorded without
their scope, a profile's chain that took over an access group's)."""

from __future__ import annotations

import time

import pytest
import test_access_pc_binding as pc
import test_access_review_r4a as r4a
import test_access_review_r4e as r4e
import test_follow_ups_600 as fu

pytestmark = pytest.mark.access_cluster("P-C")

world, _no_compaction_wait = pc.world, fu._no_compaction_wait
_st, _cp, V7, MAIN = fu._st, fu._cp, fu.V7, fu.MAIN
MOVED = "t:elsewhere"


# -- over MCP: the scope of the head against the one of the first stored part ----------------------------


@pytest.mark.parametrize("own", [False, True], ids=["first checkpoint", "own chain there"])
def test_over_mcp_a_chain_is_not_continued_from_the_scope_the_key_had_before(own):
    """The entry's new key writes to another scope and still reads the old one. The only head there is no access
    group's; its manifest and fact keys belong to the old scope all the same."""
    client = fu._McpStore(MOVED)
    client.head(MAIN, V7.format(1), fact_hashes=["f-main"])
    if own:
        client.head(MOVED, V7.format(2), fact_hashes=["f-own"])
    receipt = client.write()
    assert receipt.parent_manifest_id == (V7.format(2) if own else None)
    assert receipt.previous_fact_hashes == (["f-own"] if own else [])
    assert [b["scope"] for b in client.blocks.values() if b["title"].startswith("Compaction checkpoint head")] == [
        MAIN,
        MOVED,
    ]


@pytest.mark.parametrize(
    ("readable", "scope", "linked"),
    [
        (True, MAIN, True),  # the search missed the head (ranking, backfill): the chain stays linked
        (True, MOVED, False),  # the key was moved since, and reads the old scope
        ("block not found", MOVED, False),  # or does not read it
        ("connection error: timed out", MAIN, None),  # nobody knows: no head is published
    ],
)
def test_over_mcp_the_manifest_the_process_wrote_last_is_a_parent_in_its_own_scope_only(readable, scope, linked):
    client = fu._McpStore(MAIN)
    first = client.write()
    client.scope = scope
    client.search = lambda **kwargs: {"results": []}
    get = client.get_block

    def get_block(*, block_id, **kwargs):
        if readable is not True and block_id == first.manifest_id:
            raise pc._PKG.CtxApiError(f"mcp get: {readable}")
        return get(block_id=block_id, **kwargs)

    client.get_block = get_block
    writer = _cp.ChainWriter(client=client)
    messages = pc._messages(tag="later")
    args = {"root_session_id": "s-1", "session_id": "s-1", "cached_manifest_id": first.manifest_id}
    if linked is None:
        with pytest.raises(pc.CtxCheckpointError, match="parent read"):
            writer.write(messages, **args)
        assert client.blocks[first.head_id]["metadata"]["latest_manifest_id"] == first.manifest_id
        return
    receipt = writer.write(messages, **args)
    assert receipt.parent_manifest_id == (first.manifest_id if linked else None)
    assert receipt.lookup == ("cache" if linked else "none")


def test_the_repeat_of_a_checkpoint_keeps_a_parent_it_cannot_read():
    """Whether that parent lies in another scope is not known: the manifest is written in place, not anew."""
    client = fu._McpStore(MAIN)
    first = client.write()
    writer = _cp.ChainWriter(client=client)
    messages = pc._messages(tag="later")
    second = writer.write(messages, root_session_id="s-1", session_id="s-1")
    get = client.get_block

    def get_block(*, block_id, **kwargs):
        if block_id == first.manifest_id:
            raise pc._PKG.CtxApiError("connection error: timed out")
        return get(block_id=block_id, **kwargs)

    client.get_block = get_block
    again = writer.write(messages, root_session_id="s-1", session_id="s-1")
    assert again.manifest_id == second.manifest_id and again.parent_manifest_id == first.manifest_id


def test_over_mcp_a_ctx_whose_answers_name_no_scope_is_read_as_before():
    """No scope to compare: the head is taken, with one search and without reading a part."""
    client = fu._McpStore(MAIN)
    client.head(MAIN, V7.format(1), fact_hashes=["f1"])
    asked = []

    def bare(call):
        def answer(**kwargs):
            asked.append(kwargs.get("block_id") or kwargs.get("text"))
            out = call(**kwargs)
            rows = out.get("results", [out])
            rows = [{key: value for key, value in row.items() if key != "scope"} for row in rows]
            return {"results": rows} if "results" in out else rows[0]

        return answer

    client.search, client.get_block = bare(client.search), bare(client.get_block)
    receipt = client.write()
    assert (receipt.parent_manifest_id, receipt.previous_fact_hashes) == (V7.format(1), ["f1"])
    assert asked == [_cp.head_title_for("s-1"), receipt.head_id]


# -- over REST: a head an older version recorded without its scope ---------------------------------------


def _moved(world):
    """The profile's key is replaced by one of another scope that still reads the old one."""
    fake, host, _home = world
    fake.add_key(secret="ctx_profile_moved", tenant="t", home=MOVED, allowed=(MAIN,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY": "ctx_profile_moved"})


def _as_recorded_by_0_21_0(home, provider, head, at=None):
    fu._older_version_records(str(home), "s-1", head, at or time.time(), prompt=head)
    path = _st.status_path(str(home))
    path.write_text(
        path.read_text(encoding="utf-8").replace('"binding": "b"', f'"binding": "{provider._pointer_binding()}"')
    )


def _gets(fake):
    return [r.body.get("id") for r in fake.requests("/api/manage") if r.action == "get"]


@pytest.mark.parametrize("moved", [False, True], ids=["same scope", "moved key"])
def test_a_head_recorded_without_its_scope_is_named_where_ctx_says_it_lies(world, moved):
    """Updating from 0.21.0 keeps the pointer of a session, unless the profile's key was moved to another scope.
    ctx is asked once per record."""
    fake, _host, home = world
    earlier = fu._profile_session(home)
    head = fu._checkpoint(earlier)
    _st.heads_path(str(home)).unlink()
    _as_recorded_by_0_21_0(home, earlier, head)
    if moved:
        _moved(world)
    fake.reset_counters()
    assert (head in fu._profile_session(home).system_prompt_block()) is not moved
    assert (head in fu._profile_session(home).system_prompt_block()) is not moved
    assert _gets(fake) == [head]
    if moved:
        later = fu._profile_session(home)
        assert fu._checkpoint(later, "moved") in later.system_prompt_block()


def test_a_session_resumed_in_a_running_agent_keeps_the_head_of_an_older_record(world):
    """``/resume`` switches the root without a new ``initialize``; Hermes then builds the prompt anew."""
    import sqlite3

    _fake, _host, home = world
    earlier = fu._profile_session(home)
    head = fu._checkpoint(earlier)
    _st.heads_path(str(home)).unlink()
    _as_recorded_by_0_21_0(home, earlier, head)
    with sqlite3.connect(home / "state.db") as db:
        db.execute("CREATE TABLE sessions (id, source, parent_session_id, end_reason, model_config)")
        db.executemany("INSERT INTO sessions VALUES (?, 'cli', NULL, NULL, '{}')", [("s-1",), ("s-new",)])
    db.close()
    provider = fu._profile_session(home, session="s-new")
    provider.on_session_switch("s-1", parent_session_id="s-new", reset=False, reason="resume")
    assert provider._checkpoint_root() == "s-1" and head in provider.system_prompt_block()


def test_a_head_of_an_older_record_that_ctx_does_not_show_is_not_named(world):
    """The new key does not read the old scope: ctx answers no block, and the prompt names none."""
    fake, host, home = world
    earlier = fu._profile_session(home)
    head = fu._checkpoint(earlier)
    _st.heads_path(str(home)).unlink()
    _as_recorded_by_0_21_0(home, earlier, head)
    fake.add_key(secret="ctx_profile_apart", tenant="t", home=MOVED)
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY": "ctx_profile_apart"})
    provider = fu._profile_session(home)
    assert provider._active and head not in provider.system_prompt_block()


def test_a_group_s_head_of_an_older_record_is_named_without_a_read(world):
    """The binding of a group's record names its key, platform, server and group: it is that group's own."""
    fake, _host, home = world
    fields = {**pc.OPS_FIELDS, "read": [pc.A_K, pc.A_OPS]}
    ops = r4a._ops(home, fields=fields)
    head = fu._checkpoint(ops)
    _st.heads_path(str(home)).unlink()
    _as_recorded_by_0_21_0(home, ops, head)
    fake.reset_counters()
    assert head in r4a._ops(home, fields=fields).system_prompt_block() and not _gets(fake)


def test_the_scope_is_added_to_the_record_it_was_read_for_only(tmp_path):
    """Another head is recorded between the read and the write."""
    home, head, later = str(tmp_path), V7.format(1), V7.format(2)
    fu._older_version_records(home, "r", head, 1.0)
    assert _st.unplaced_head(home, "r", binding="b") == head
    fu._older_version_records(home, "r", later, 2.0)
    _st.place_head(home, "r", head, MAIN, binding="b")
    assert _st.unplaced_head(home, "r", binding="b") == later
    _st.place_head(home, "r", later, MAIN, binding="b")
    assert _st.known_head(home, "r", binding="b", scope=MAIN, placed=True) == later
    assert _st.known_head(home, "r", binding="b", scope=MOVED, placed=True) == ""


def test_a_later_record_of_an_older_version_does_not_hide_a_head_whose_scope_is_known(world):
    """A gateway that still runs 0.21.0 with the key of before records its head after this session did its own."""
    _fake, _host, home = world
    before = fu._profile_session(home)
    old_head = fu._checkpoint(before)
    _moved(world)
    provider = fu._profile_session(home)
    head = fu._checkpoint(provider, "moved")
    _as_recorded_by_0_21_0(home, provider, old_head, time.time() + 5)
    assert head in fu._profile_session(home).system_prompt_block()
    assert old_head not in fu._profile_session(home).system_prompt_block()
    _as_recorded_by_0_21_0(home, provider, head, time.time() + 9)  # the same block, written again by 0.21.0
    assert head in fu._profile_session(home).system_prompt_block()


# -- what 0.21.0 left in a chain -------------------------------------------------------------------------


def _checkpoint_as_0_21_0(monkeypatch, provider, *facts):
    """A checkpoint of a version that took the first head ctx listed under the root's title, whatever its scope."""
    real = _cp.ChainWriter.new_run

    def new_run(self, **kwargs):
        run = real(self, **kwargs)
        run.scope = ""  # as if no answer named a scope
        return run

    with monkeypatch.context() as older:
        older.setattr(_cp.ChainWriter, "new_run", new_run)
        older.setattr(_cp, "PLUGIN_VERSION", "0.21.0")
        r4e._checkpoint(provider, *facts)
    return provider._last_chain_receipt


def _inherited(world, monkeypatch):
    """The profile's chain of session s-1 hangs on group ops' chain, with its fact keys (0.21.0)."""
    _fake, _host, home = world
    ops = r4a._ops(home)
    r4e._checkpoint(ops, r4e.A_FACT)
    receipt = _checkpoint_as_0_21_0(monkeypatch, fu._profile_session(home), r4e.B_FACT)
    assert receipt.parent_manifest_id == ops._last_chain_receipt.manifest_id, "guard: linked across scopes"
    return receipt


def _one_block_per_title_and_scope(fake):
    """As ctx: a store under a title the scope has replaces that block."""
    add = fake.add_block

    def upsert(scope, title, content, **more):
        for block in fake.blocks.values():
            if (block["scope"], block["title"]) == (scope, title):
                block.update(content=content, metadata=more.get("metadata") or {}, tags=more.get("tags") or [])
                return block["id"]
        return add(scope, title, content, **more)

    fake.add_block = upsert


def _keys(fact):
    return set(r4e._cfg.fact_keys(fact))


def test_the_repeat_of_a_checkpoint_drops_a_parent_and_fact_keys_of_another_scope(world, monkeypatch):
    """The same transcript again: the manifest is written anew, without the group's manifest as parent."""
    fake, _host, home = world
    inherited = _inherited(world, monkeypatch)
    provider = fu._profile_session(home)
    r4e._checkpoint(provider, r4e.B_FACT)
    receipt = provider._last_chain_receipt
    assert receipt.checkpoint_id == inherited.checkpoint_id and receipt.parent_manifest_id is None
    named = set(fake.blocks[receipt.head_id]["metadata"]["fact_hashes"])
    assert _keys(r4e.B_FACT) <= named and not _keys(r4e.A_FACT) & named


def test_the_next_checkpoint_stores_a_fact_only_the_group_had_stored(world, monkeypatch):
    """The chain goes on from the profile's own manifest; a fact it skipped because the group's head named it is
    stored in the profile's scope when it comes up again. A head this version wrote is not cleaned again."""
    fake, _host, home = world
    _one_block_per_title_and_scope(fake)
    inherited = _inherited(world, monkeypatch)
    provider = fu._profile_session(home)
    r4e._checkpoint(provider, r4e.A_FACT)
    receipt = provider._last_chain_receipt
    assert receipt.parent_manifest_id == inherited.manifest_id
    assert r4e._facts_in(fake, MAIN, r4e.A_FACT), "the fact is not in the profile's scope"
    fake.reset_counters()
    r4e._checkpoint(provider, "The harbour office of the north island closes at noon on Fridays.")
    assert fu._head_blocks(fake, pc.A_OPS)[0]["id"] not in _gets(fake)


def test_the_other_scope_s_head_that_cannot_be_read_leaves_no_foreign_key_for_good(world, monkeypatch):
    """The one read of the group's head fails. The head written then names this version and is not cleaned again,
    so it takes over no key at all."""
    fake, _host, home = world
    _one_block_per_title_and_scope(fake)
    _inherited(world, monkeypatch)
    foreign = fu._head_blocks(fake, pc.A_OPS)[0]["id"]
    provider = fu._profile_session(home)
    get, failed = provider._client.get_block, []

    def get_block(block_id, **kwargs):
        if block_id == foreign:
            failed.append(block_id)
            raise pc._PKG.CtxApiError("connection error: timed out")
        return get(block_id, **kwargs)

    monkeypatch.setattr(provider._client, "get_block", get_block)
    r4e._checkpoint(provider, "The harbour office of the north island closes at noon on Fridays.")
    named = set(fake.blocks[provider._last_chain_receipt.head_id]["metadata"]["fact_hashes"])
    assert failed == [foreign] and not _keys(r4e.A_FACT) & named
    r4e._checkpoint(provider, r4e.A_FACT)
    assert failed == [foreign] and r4e._facts_in(fake, MAIN, r4e.A_FACT)


@pytest.mark.parametrize(
    ("version", "own"),
    [("0.21.1", False), ("0.21.2", True), ("0.22.0", True), ("1.0", True), ("", False), ("0.21.x", False)],
)
def test_the_version_a_block_names_decides_whether_its_fact_keys_are_its_own(version, own):
    block = {"success": True, "block": {"id": "x", "metadata": {"ctx_plugin": {"version": version}}}}
    assert (_cp._written_by(block) >= _cp.OWN_FACT_KEYS_SINCE) is own
