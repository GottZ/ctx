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


# -- an older head recorded after a newer one does not replace it (#4816707253) --------------------
# ctx keeps one head block per root, category and scope (an upsert keeps its id), so two checkpoints of
# one root and binding normally publish the same head. Its id changes when the head block was archived
# in between (the next publish creates a new one), or when the profile's key, which the digest of the
# profile connection does not name, moved to another scope.


def test_an_older_checkpoint_recorded_late_does_not_replace_the_newer_head(world, monkeypatch):
    """Checkpoint A (one instance) has published head H1 and stops before it records it; the head
    block is archived; checkpoint B (another instance of the same session) publishes H2 and records it.
    A's late record must leave H2 as the head the next prompt names."""
    fake, _host, home = world
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    first, second = _profile_session(home), _profile_session(home)
    binding = first._pointer_binding()
    assert second._pointer_binding() == binding, "guard: one root, one binding"
    arrived, go = r3._outcome_barrier(first)
    t1, box = _run(lambda: first.on_pre_compress(pc._messages(tag="a"), require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    old = next(block for block in fake.blocks.values() if block["title"].startswith("Compaction checkpoint head"))
    old["archived"] = True  # an operator archived the head: the next publish creates a new head block
    new = second.on_pre_compress(pc._messages(tag="b"), require_checkpoint=True).split("`")[1]
    assert new != old["id"] and _st.known_head(str(home), "s-1", binding=binding) == new
    go.set()
    assert _joined(t1, box).split("`")[1] == old["id"]
    assert _st.known_head(str(home), "s-1", binding=binding) == new, _st.read_state(str(home)).get("heads")
    assert new in second.system_prompt_block() and old["id"] not in second.system_prompt_block()


def _outcome(head: str) -> dict:
    return {"at": "2026-12-07T00:00:00Z", "mode": "required", "context": "cli/?", "ok": True, "head_id": head}


def test_the_head_record_follows_publication_order_per_root_and_binding(tmp_path):
    """Under the status lock: a head published earlier than the one held for the same root and binding
    is not taken; a later one is; another root, another binding, or a held head without a publication
    time (written before) are replaced as before."""
    home = str(tmp_path)
    h1, h2, h3, h4 = (f"019f7000-0000-7000-8000-00000000000{n}" for n in range(1, 5))
    _st.record_checkpoint(home, _outcome(h2), root="r", head_id=h2, binding="b", published_at=2.0)
    _st.record_checkpoint(home, _outcome(h1), root="r", head_id=h1, binding="b", published_at=1.0)
    assert _st.known_head(home, "r", binding="b") == h2, "an older publication replaced the newer head"
    assert _st.read_state(home)["last_checkpoint"]["head_id"] == h1, "the outcome itself is still recorded"
    _st.record_checkpoint(home, _outcome(h3), root="r", head_id=h3, binding="b", published_at=3.0)
    assert _st.known_head(home, "r", binding="b") == h3
    _st.record_checkpoint(home, _outcome(h1), root="other", head_id=h1, binding="b", published_at=1.0)
    assert _st.known_head(home, "other", binding="b") == h1 and _st.known_head(home, "r", binding="b") == h3
    _st.record_checkpoint(home, _outcome(h4), root="r", head_id=h4, binding="c", published_at=0.5)
    assert _st.known_head(home, "r", binding="c") == h4, "another binding's head is replaced as before"
    _st.record_checkpoint(home, _outcome(h2), root="r", head_id=h2, binding="c")
    assert _st.known_head(home, "r", binding="c") == h2, "a head without a publication time is taken as before"


# -- a marker file that cannot be read is never written over from that read (#4816707270) ----------

_acc = ah.plugin_module(pc._PKG, "memory.access")
_bb = ah.plugin_module(pc._PKG, "memory.base_blocks")


def _unreadable_markers(monkeypatch) -> dict:
    """Every read of the marker file fails with an I/O error (EIO) while ``state["failing"]``; the
    directory stays writable, so a new file could still replace it. Root reads past file modes, so the
    failure is made at the file's ``open``."""
    import errno
    from pathlib import PosixPath

    state = {"failing": True, "reads": 0}

    class _FlakyPath(PosixPath):
        def open(self, mode="r", *args, **kwargs):
            if state["failing"] and self.name == "access-mode.json" and "r" in mode and "+" not in mode:
                state["reads"] += 1
                raise OSError(errno.EIO, "Input/output error")
            return super().open(mode, *args, **kwargs)

    monkeypatch.setattr(_acc, "_markers_path", lambda hermes_home: _FlakyPath(hermes_home) / _acc.MARKERS_FILE)
    return state


def test_a_group_build_that_cannot_read_the_markers_leaves_them_as_they_are(world, monkeypatch):
    """A profile that served only an unrestricted group (``governed_seen``). A build of that group meets a
    marker file it cannot read: it is not served (its marker cannot be confirmed), and the file keeps
    what it holds — no ``restricted_seen`` inferred from the error turns the profile's local sessions off
    once the file reads again."""
    _fake, _host, home = world
    r3._ops(home)
    held = _acc.read_markers(str(home))
    assert held == _acc.Markers(restricted_seen=False, governed_seen=True), "guard: only governed_seen"
    reads = _unreadable_markers(monkeypatch)
    during = r3._ops(home)
    assert reads["reads"] > 0 and during._decision.kind == "off", during._decision
    reads["failing"] = False
    assert _acc.read_markers(str(home)) == held, "a marker inferred from a read error was written"
    later = pc._provider(home, platform="cli", **ah.v5_kwargs())
    assert later._decision is not None and later._decision.kind == "profile", later._decision


def test_the_base_block_hook_does_not_write_markers_over_a_file_it_cannot_read(world, monkeypatch):
    import asyncio

    fake, _host, _home = world
    _bb.reset_state()
    hook_home = r3.ah_home()
    _acc.raise_markers(str(hook_home), governed_seen=True)
    held = _acc.read_markers(str(hook_home))
    block = fake.add_block(pc.A_K, "House rules", "Be kind.")
    fields = {"ctx_checkpoint": {**pc.OPS_FIELDS, "base_blocks": [block]}}
    kwargs = ah.hook_kwargs(fields=fields, restricted=False, scope_id="111", group="ops")
    reads = _unreadable_markers(monkeypatch)
    outcome = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    assert not outcome.answered and isinstance(outcome.error, _bb.BaseBlocksUnavailable), outcome
    reads["failing"] = False
    assert _acc.read_markers(str(hook_home)) == held, "the hook wrote a marker inferred from a read error"
    _bb.reset_state()


def test_reset_marker_refuses_a_marker_file_it_cannot_read(world, monkeypatch):
    """``access reset-marker --governed`` while the file cannot be read: the command fails (``OSError``,
    which ``access reset-marker`` reports as not written) and the file keeps ``restricted_seen`` false —
    it is not written with the other marker inferred from the error."""
    _fake, _host, home = world
    _acc.raise_markers(str(home), governed_seen=True)
    reads = _unreadable_markers(monkeypatch)
    with pytest.raises(OSError):
        _acc.reset_markers(str(home), governed=True)
    reads["failing"] = False
    assert _acc.read_markers(str(home)) == _acc.Markers(restricted_seen=False, governed_seen=True)
