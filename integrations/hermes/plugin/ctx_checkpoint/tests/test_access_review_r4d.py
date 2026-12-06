"""The fourth review round of the write limit a key reports (GottZ/ctx#596): every chain of a key plans
below the limit of the latest ``whoami`` answer any binding of the key got in this process — from the
moment a binding gets that answer (its connect, or any proof of a group: its read client's, its write
client's for a checkpoint, the memory mirror or a digest, its store client's), not only once that
binding runs a checkpoint itself — and an older answer a writer still holds neither lowers nor lifts
the plan of its next chain (``checkpoint.EntryState``).

Real ``CtxCheckpointMemoryProvider`` instances over REST against the fake ctx server (the P-C world);
the plan of a chain is read from its run (``ChainReceipt.run.window_writes``)."""

from __future__ import annotations

import time

import pytest
import test_access_pc_binding as pc
import test_access_review_r3 as r3
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-C")

world = pc.world  # the P-C world: fake ctx, host with the core PR's surface, a profile home
_cp = r3._cp
_nar = r3._nar

# The window of the default parts (80 + manifest and head) and the windows below the limits used here.
FULL = _cp.window_writes(_cp.DEFAULT_MAX_PARTS)
BELOW_40 = 40 - _cp.RATE_WINDOW_HEADROOM
BELOW_10 = 10 - _cp.RATE_WINDOW_HEADROOM


@pytest.fixture
def paced(monkeypatch):
    """The chains' pacing clock: a wait for the next rate window passes at once (the chains of one key
    share the entry's window), and no host wait bounds a checkpoint."""
    clock = [1000.0]

    def sleep(seconds):
        clock[0] += seconds

    monkeypatch.setattr(pc._PKG, "_monotonic", lambda: clock[0])
    monkeypatch.setattr(pc._PKG, "_sleep", sleep)
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    return clock


def _checkpoint(provider, tag) -> str:
    """A best-effort checkpoint, and the writes it left in the background (its facts) done."""
    receipt = r3._checkpoint(provider, tag)
    pc._settle(provider)
    return receipt


def _planned(provider) -> int:
    """The writes a window the provider's latest chain planned."""
    receipt = provider._last_chain_receipt
    assert receipt is not None and receipt.run is not None, "no chain was written"
    return receipt.run.window_writes


def _observed(provider):
    """The write limit the binding holds from its own ``whoami`` answer (its group's, else the profile
    connection's)."""
    return provider._group.rate_limit_write if provider._group is not None else provider._rate_limit_write


# -- a binding reports the limit it sees, not only when it checkpoints (#4816707274) ----------------


# The ways a binding of a key gets a ``whoami`` answer without a checkpoint of its own; a binding of a
# way in ``LATER`` is built while the old limit holds and gets the answer in a later proof.
WAYS = ["connect", "bind-write", "bind-read", "bind-store", "mirror", "digest", "store"]
LATER = ("mirror", "digest", "store")
STORE_FIELDS = {**pc.OPS_FIELDS, "store": pc.A_K}
# A key homed in PRIV that reads and writes ARCH: a group of it that reads ARCH and writes PRIV
# checkpoints; one that reads nothing and writes ARCH has a write client ctx refuses (E3: ARCH is not
# the key's home) and binds on its store client (store PRIV).
PRIV, ARCH, ARCH_KEY = "t:d111-priv", "t:d111-arch", "ctx_arch_r4d"


def _archive_key(fake, host):
    fake.add_key(secret=ARCH_KEY, tenant="t", home=PRIV, allowed=(ARCH,), write_scopes=(ARCH,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_ARCH": ARCH_KEY})


def _bindings(way, fake, host, home):
    """Builders of the first and the second binding of one key for ``way``: the profile's REST
    connection (``connect``); a group that reads nothing and is bound on its write client's proof
    (``bind-write``), on its read client's proof (``bind-read``), or on its store client's proof after
    ctx refused its write client (``bind-store``, beside a group of the key that checkpoints); a group
    whose write client is proven for the memory mirror or a session digest (``mirror``, ``digest``) or
    whose store client for ``ctx_store`` (``store``)."""
    if way == "connect":
        build = lambda: pc._provider(home, platform="cli", **ah.v5_kwargs())  # noqa: E731
        return build, build
    if way == "bind-write":
        r3._solo(fake, host, home)  # the key and its variable
        build = lambda: r3._ops(home, {"key": "CTX_KEY_111_SOLO"})  # noqa: E731
        return build, build
    if way == "bind-store":
        _archive_key(fake, host)
        return (
            lambda: r3._ops(home, {"key": "CTX_KEY_111_ARCH", "read": [ARCH], "write": PRIV}),
            lambda: r3._ops(home, {"key": "CTX_KEY_111_ARCH", "write": ARCH, "store": PRIV}),
        )
    build = (lambda: r3._ops(home, STORE_FIELDS)) if way == "store" else (lambda: r3._ops(home))
    return build, build


def _without_a_checkpoint(way, provider):
    """What makes the binding ask its key's ``whoami`` for ``way`` after it was built, without a
    checkpoint."""
    if way == "mirror":
        provider.on_memory_write("add", "memory", "a note the memory mirror stores")
    elif way == "digest":
        provider.on_session_end(pc._messages(12, tag="d"))
    elif way == "store":
        answer = provider.handle_tool_call("ctx_store", {"category": "c", "title": "a stored note", "content": "x"})
        assert '"error"' not in answer, answer
    elif way == "bind-store":
        group = provider._group
        assert "store" in group.proven and "E3" in group.refused.get("write", ""), "guard: bound on the store client"
    pc._settle(provider)


@pytest.mark.parametrize("way", WAYS)
def test_a_lower_limit_a_binding_sees_holds_for_the_keys_other_writers_before_it_checkpoints(world, paced, way):
    """The first binding of a key checkpointed while the key's limit was 40. The limit went down to 10;
    a second binding of the key gets an answer that says so and runs no checkpoint. The first binding's
    next chain must plan below 10, not with the 37 writes a window of its own older answer."""
    fake, host, home = world
    fake.rate_limit_write = 40
    build_first, build_second = _bindings(way, fake, host, home)
    first = build_first()
    assert _checkpoint(first, "a"), "the first binding checkpoints"
    entry = _cp.entry_state(first._entry_key())
    assert _planned(first) == BELOW_40 and entry.capped(FULL) == BELOW_40
    second = build_second() if way in LATER else None  # bound while the limit is still 40
    fake.rate_limit_write = 10
    _nar.reset_proofs()  # the second binding asks ctx, not the proof store
    asked = fake.count("/api/whoami")
    if second is None:
        second = build_second()
    _without_a_checkpoint(way, second)
    assert _cp.entry_state(second._entry_key()) is entry, "guard: one key, one entry"
    assert second._last_chain_receipt is None, "guard: the second binding wrote no chain"
    assert fake.count("/api/whoami") > asked, "guard: the second binding asked ctx after the limit went down"
    assert entry.capped(FULL) == BELOW_10, "the limit the second binding saw did not reach the key's entry"
    assert _checkpoint(first, "b")
    assert _planned(first) == BELOW_10, "the first binding planned its next chain with the older limit"


def test_a_remembered_proof_answer_reported_at_the_proof_keeps_the_time_of_its_request(world, paced):
    """Guard of the report at the proof: the second binding's write client proof for the memory mirror
    takes the answer the proof store remembers from the first binding's (40); another writer of the key
    has seen 10 since. Reported at the proof, that older answer must not lift the entry's plan."""
    fake, _host, home = world
    fake.rate_limit_write = 40
    first = r3._ops(home)
    assert _checkpoint(first, "a")
    entry = _cp.entry_state(first._entry_key())
    assert entry.capped(FULL) == BELOW_40
    entry.report_write_limit(10, time.monotonic())  # another writer of the key saw 10 since
    second = r3._ops(home)
    _without_a_checkpoint("mirror", second)
    assert "write" in second._group.proven and _observed(second) == 40, "guard: the remembered answer"
    assert entry.capped(FULL) == BELOW_10, "the remembered answer of 40 counted as a new one"


# -- an older answer of a writer does not cap its next chain after the key's limit rose (#4816707294) --


@pytest.mark.parametrize(("risen", "expected"), [(0, FULL), (40, BELOW_40)])
def test_a_writer_plans_its_next_chain_below_the_newest_limit_of_its_key_also_when_it_rose(
    world, paced, risen, expected
):
    """Binding A of a key saw 10 and checkpointed; binding B of the key later saw 0 (ctx: unlimited) or
    40 and checkpointed. A still holds its own answer of 10, but its next chain plans the window of the
    newest answer of the key, not 7 writes a window."""
    fake, _host, home = world
    fake.rate_limit_write = 10
    first = r3._ops(home)
    assert _checkpoint(first, "a")
    assert _planned(first) == BELOW_10
    fake.rate_limit_write = risen
    _nar.reset_proofs()  # the second binding asks ctx, not the proof store
    second = r3._ops(home)
    assert _checkpoint(second, "b")
    assert _planned(second) == expected
    entry = _cp.entry_state(first._entry_key())
    assert entry.capped(FULL) == expected
    assert _checkpoint(first, "c")
    assert first._chain_writer.rate_limit_write == 10, "guard: A still holds its own older answer"
    assert _planned(first) == expected, "A's older answer capped its chain after the key's limit rose"


@pytest.mark.parametrize(("newest", "expected"), [(0, FULL), (1_000, FULL), (40, BELOW_40), (5, 5 - 3)])
def test_a_run_plans_below_the_entrys_newest_limit_whatever_an_older_answer_of_its_writer_said(newest, expected):
    entry = _cp.EntryState()
    entry.report_write_limit(newest, 2.0)
    writer = _cp.ChainWriter(client=None, entry=entry, rate_limit_write=10, rate_limit_seen_at=1.0)
    run = writer.new_run(started=0.0, deadline=20.0, budget_s=20.0, planned_writes=10)
    assert run.window_writes == expected, f"the writer's older 10 planned {run.window_writes} writes a window"


def test_the_writers_own_newest_answer_still_caps_its_run():
    """Guards: an answer of the writer newer than the entry's holds, and without a shared entry the
    writer's own answer is the plan."""
    entry = _cp.EntryState()
    entry.report_write_limit(0, 1.0)
    writer = _cp.ChainWriter(client=None, entry=entry, rate_limit_write=10, rate_limit_seen_at=2.0)
    assert writer.new_run(started=0.0, deadline=20.0, budget_s=20.0, planned_writes=10).window_writes == BELOW_10
    alone = _cp.ChainWriter(client=None, rate_limit_write=40, rate_limit_seen_at=1.0)
    assert alone.new_run(started=0.0, deadline=20.0, budget_s=20.0, planned_writes=10).window_writes == BELOW_40
    unbound = _cp.ChainWriter(client=None)
    assert unbound.new_run(started=0.0, deadline=20.0, budget_s=20.0, planned_writes=10).window_writes == FULL
