"""The fourth review round of the group binding (GottZ/ctx#596), part b: each test builds the
interleaving or the input one finding names — a checkpoint whose instance is built again for another
profile or category before it is done, an older head recorded after a newer one, a marker file that
cannot be read while it is raised — and shows what the call selects, records or writes.

The interleavings are made with event barriers at the named points, never by guessing with sleeps."""

from __future__ import annotations

import threading

import pytest
import test_entry_state as es

pytestmark = pytest.mark.access_cluster("P-C")

WAIT_S = 20.0  # a barrier that is not reached within this fails the test (no hang)
clock = es.clock  # the shared virtual clock of the MCP entry tests (its chains never really sleep)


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
