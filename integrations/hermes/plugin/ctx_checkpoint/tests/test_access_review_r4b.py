"""The fourth review round of the group binding (GottZ/ctx#596), part b: each test builds the
interleaving or the input one finding names — a checkpoint whose instance is built again for another
profile or category before it is done, an older head recorded after a newer one, a marker file that
cannot be read while it is raised — and shows what the call selects, records or writes.

The interleavings are made with event barriers at the named points, never by guessing with sleeps."""

from __future__ import annotations

import json
import threading

import pytest
import test_access_pc_binding as pc
import test_access_review_r3 as r3
import test_entry_state as es
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-C")

WAIT_S = 20.0  # a barrier that is not reached within this fails the test (no hang)
clock = es.clock  # the shared virtual clock of the MCP entry tests (its chains never really sleep)
world = pc.world  # the P-C world: fake ctx, host with the core PR's surface, a profile home
_st = ah.plugin_module(pc._PKG, "memory.status")


def _run(target, name="race-t1"):
    box: dict = {}

    def body():
        try:
            box["result"] = target()
        except BaseException as exc:  # reported to the test
            box["error"] = exc

    thread = threading.Thread(target=body, name=name, daemon=True)
    thread.start()
    return thread, box


def _joined(thread, box):
    thread.join(WAIT_S)
    assert not thread.is_alive(), "the first thread did not finish"
    if "error" in box:
        raise box["error"]
    return box.get("result")


def _ready_writer_barrier(provider):
    """Stop thread ``race-t1``'s checkpoint right after its gate took the call's snapshot (in the
    writer's readiness check, before the call selects its server entry). Returns (arrived, go)."""
    arrived, go = threading.Event(), threading.Event()
    real = provider._ready_writer

    def ready_writer(*args, **kwargs):
        if threading.current_thread().name == "race-t1" and not arrived.is_set():
            arrived.set()
            assert go.wait(WAIT_S)
        return real(*args, **kwargs)

    provider._ready_writer = ready_writer
    return arrived, go


# -- an OAuth MCP checkpoint books on the entry of the profile it ran in (#4816707249) -------------


def _oauth_profiles(clock, hermes_home):
    """One OAuth MCP server entry ``ctx`` that profiles ``a`` and ``b`` both name (same name, same
    route): Hermes never adopts an OAuth connection across profiles, so each profile has its own entry
    state. A provider of profile ``a``."""
    entry = es.EntryDouble(clock)
    es._write_entry(hermes_home, "https://ctx.example/mcp", auth="oauth")
    home_a, home_b = hermes_home / "profiles" / "a", hermes_home / "profiles" / "b"
    home_b.mkdir(parents=True, exist_ok=True)
    provider = es._in_profile(entry.dispatch, "s-one", home_a, chunk_chars=1_000, max_parts=3)
    return provider, home_a, home_b


def test_an_oauth_checkpoint_books_its_writes_on_the_entry_of_its_own_profile(clock, _isolated_hermes_home):
    """The checkpoint of profile ``a`` passes its gate and stops before it selects its server entry; the
    instance is built again for profile ``b``. The checkpoint still writes through ``a``'s client, so its
    writes, refusals and window are ``a``'s entry's, never ``b``'s."""
    provider, _home_a, home_b = _oauth_profiles(clock, _isolated_hermes_home)
    key_a = provider._entry_key()
    arrived, go = _ready_writer_barrier(provider)
    t1, box = _run(lambda: provider.on_pre_compress(es._transcript(3, "a"), require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    provider.initialize("s-two", platform="cli", hermes_home=str(home_b), warning_callback=lambda message: None)
    key_b = provider._entry_key()
    assert key_a != key_b, "guard: an OAuth entry is keyed by its profile"
    go.set()
    assert "ctx checkpoint head:" in _joined(t1, box)
    states = es._cp._ENTRY_STATES
    assert key_b not in states or not states[key_b].booked, "profile a's writes were booked on profile b's entry"
    assert key_a in states and states[key_a].booked, "profile a's entry holds no write of its checkpoint"


def test_a_checkpoint_records_the_session_kind_it_ran_for(clock, _isolated_hermes_home):
    """The outcome a checkpoint records names the platform and agent context of its own session, not
    those of the session the instance was built for meanwhile."""
    st = es._MODULE._st
    provider, home_a, home_b = _oauth_profiles(clock, _isolated_hermes_home)
    arrived, go = _ready_writer_barrier(provider)
    t1, box = _run(lambda: provider.on_pre_compress(es._transcript(3, "a"), require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    provider.initialize(
        "s-two",
        platform="discord",
        agent_context="primary",
        hermes_home=str(home_b),
        warning_callback=lambda message: None,
    )
    go.set()
    assert "ctx checkpoint head:" in _joined(t1, box)
    outcome = st.read_state(str(home_a)).get("last_checkpoint") or {}
    assert outcome.get("ok") is True, outcome
    assert outcome.get("context") == "cli/?", outcome


# -- a checkpoint's head belongs to the category it was written in (#4816707256) ------------------


def _category(home, name: str) -> None:
    """The profile's ``ctx.json`` names ``name`` as the checkpoint category (read by ``initialize``)."""
    (home / "ctx.json").write_text(json.dumps({"checkpoint_category": name}), encoding="utf-8")


def _profile_session(home):
    """A CLI session on the profile's own connection (REST, memory features on)."""
    return pc._provider(home, platform="cli", **ah.v5_kwargs())


def _rebuilt_for(provider, home, category: str) -> None:
    """The same session's instance built again after the profile's category changed."""
    _category(home, category)
    provider.initialize("s-1", hermes_home=str(home), platform="cli", agent_context="primary", **ah.v5_kwargs())
    assert provider._active and provider._checkpoint_category() == category


def _new_categories(fake, before) -> set:
    """The categories of the chain blocks (type ``checkpoint``) stored since ``before``."""
    return {
        block["category"]
        for block_id, block in fake.blocks.items()
        if block_id not in before and block["type"] == "checkpoint"
    }


def test_a_checkpoint_records_its_head_under_the_category_it_was_written_in(world, monkeypatch):
    """The checkpoint wrote its chain in ``archive-a`` and stops before it records its head; the instance
    is built again with ``archive-b``. The head is recorded for the binding with ``archive-a``, and the
    ``archive-b`` session's prompt never points into ``archive-b`` for it."""
    fake, _host, home = world
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    _category(home, "archive-a")
    provider = _profile_session(home)
    binding_a = provider._pointer_binding()
    before = set(fake.blocks)
    arrived, go = r3._outcome_barrier(provider)
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="o"), require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    _rebuilt_for(provider, home, "archive-b")
    assert provider._pointer_binding() != binding_a, "guard: the category is part of the binding"
    go.set()
    head = _joined(t1, box).split("`")[1]
    assert _new_categories(fake, before) == {"archive-a"}, "guard: the chain was written in archive-a"
    assert _st.known_head(str(home), "s-1", binding=binding_a) == head, _st.read_state(str(home)).get("heads")
    assert head not in provider.system_prompt_block(), "the archive-b session points to a head of archive-a"


def test_a_checkpoint_writes_and_names_the_category_of_the_session_it_ran_for(world, monkeypatch):
    """The checkpoint passes its gate and stops before it builds its chain writer; the instance is built
    again with ``archive-b``. The chain is written in ``archive-a``, its receipt names ``archive-a`` to
    search, and its head is recorded for that binding."""
    fake, _host, home = world
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    _category(home, "archive-a")
    provider = _profile_session(home)
    binding_a = provider._pointer_binding()
    before = set(fake.blocks)
    arrived, go = _ready_writer_barrier(provider)
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="o"), require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    _rebuilt_for(provider, home, "archive-b")
    go.set()
    receipt = _joined(t1, box)
    head = receipt.split("`")[1]
    assert _new_categories(fake, before) == {"archive-a"}, "the chain went into the category of the next session"
    assert 'category="archive-a"' in receipt and "archive-b" not in receipt, receipt
    assert _st.known_head(str(home), "s-1", binding=binding_a) == head, _st.read_state(str(home)).get("heads")
