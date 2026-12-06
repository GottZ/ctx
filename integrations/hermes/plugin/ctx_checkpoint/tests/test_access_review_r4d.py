"""The fourth review round of the write limit a key reports (GottZ/ctx#596): every chain of a key plans
below the limit of the latest ``whoami`` answer any binding of the key got in this process — from the
moment a binding gets that answer (its connect, its write client's proof for a checkpoint, the memory
mirror or a digest), not only once that binding runs a checkpoint itself — and an older answer a writer
still holds neither lowers nor lifts the plan of its next chain (``checkpoint.EntryState``).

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


def _binding(way, fake, host, home):
    """A builder of bindings of one key for ``way``: the profile's REST connection (``connect``), a
    group that reads nothing and is bound on its write client's proof (``bind``), a group whose write
    client is proven for the memory mirror or a session digest (``mirror``, ``digest``)."""
    if way == "connect":
        return lambda: pc._provider(home, platform="cli", **ah.v5_kwargs())
    if way == "bind":
        r3._solo(fake, host, home)  # the key and its variable
        return lambda: r3._ops(home, {"key": "CTX_KEY_111_SOLO"})
    return lambda: r3._ops(home)


def _without_a_checkpoint(way, provider):
    """What makes the binding read its key's limit for ``way`` without a checkpoint."""
    if way == "mirror":
        provider.on_memory_write("add", "memory", "a note the memory mirror stores")
    elif way == "digest":
        provider.on_session_end(pc._messages(12, tag="d"))
    pc._settle(provider)


@pytest.mark.parametrize("way", ["connect", "bind", "mirror", "digest"])
def test_a_lower_limit_a_binding_sees_holds_for_the_keys_other_writers_before_it_checkpoints(world, paced, way):
    """The first binding of a key checkpointed while the key's limit was 40. The limit went down to 10;
    a second binding of the key sees that answer and runs no checkpoint. The first binding's next chain
    must plan below 10, not with the 37 writes a window of its own older answer."""
    fake, host, home = world
    fake.rate_limit_write = 40
    build = _binding(way, fake, host, home)
    first = build()
    assert _checkpoint(first, "a"), "the first binding checkpoints"
    entry = _cp.entry_state(first._entry_key())
    assert _planned(first) == BELOW_40 and entry.capped(FULL) == BELOW_40
    fake.rate_limit_write = 10
    _nar.reset_proofs()  # the second binding asks ctx, not the proof store
    second = build()
    _without_a_checkpoint(way, second)
    assert _cp.entry_state(second._entry_key()) is entry, "guard: one key, one entry"
    assert second._last_chain_receipt is None, "guard: the second binding wrote no chain"
    assert _observed(second) == 10, "guard: the second binding has the answer with the lower limit"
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
