"""DP-07 (red until the wave lands): one parse of the policy store per change of the file, per process.

Today ``manage.store()`` builds a new ``PolicyStore`` on every call and the snapshot cache lives on that instance,
so every reader (``configured_guilds``, ``server_state``, ``member_roles``, ``member_profiles``) parses and
validates the whole file again: at 1 000 servers 72 to 770 ms per read, at least two reads per non-operator
message, on the gateway's loop. Contract: ``manage.store(root)`` answers the same ``PolicyStore`` for the
same store path within a process, so its snapshot cache is shared by every reader; ``PolicyStore.read()`` keeps its
rules (re-parsed when the file's signature changes; a file younger than two seconds is not cached).
"""

from __future__ import annotations

import asyncio
import inspect
import os
import time

import pytest
from unit.test_hooks import GUILD, MEMBER, configure, event, instance, world  # noqa: F401  (fixture)

from dsp import manage
from dsp.policy import hooks
from dsp.store.file import PolicyStore

pytestmark = pytest.mark.red("DP-07")


def _age(world, seconds=10.0):
    """Make the store file older than the two-second racy-clean guard, so it may be cached."""
    path = manage.store_path(world.root)
    past = time.time() - seconds
    os.utime(path, (past, past))


def _count_loads(monkeypatch):
    calls = []
    original = PolicyStore._load

    def counted(self, signature):
        calls.append(signature)
        return original(self, signature)

    monkeypatch.setattr(PolicyStore, "_load", counted)
    return calls


def _dispatch(gate, ev):
    result = gate(event=ev)
    return asyncio.run(result) if inspect.isawaitable(result) else result     # DP-08 makes the hook a coroutine


def test_one_store_object_per_path_and_no_parse_per_hook_call_while_the_file_is_unchanged(world, monkeypatch):
    configure(world)
    _age(world)
    calls = _count_loads(monkeypatch)
    gate = hooks.make_pre_gateway_dispatch(instance(world))
    assert _dispatch(gate, event(MEMBER, "members", guild=GUILD)) is None
    before = len(calls)
    for _ in range(3):
        assert _dispatch(gate, event(MEMBER, "members", guild=GUILD)) is None
    assert len(calls) == before, f"{len(calls) - before} parses of an unchanged store in three hook calls"


def test_a_changed_store_is_read_again_and_a_fresh_file_is_not_cached(world):
    configure(world)
    _age(world)
    store = manage.store(world.root)
    assert store is manage.store(world.root)
    assert manage.server_state(GUILD, world.root) == "active"
    # negative: a write by another reader's object is seen at once (signature changed)
    from dsp.store import ops

    ops.set_state(store, "300000000000000001", GUILD, "paused", by="cli")
    assert manage.server_state(GUILD, world.root) == "paused"
    # negative: a file written within the last two seconds is parsed on every read, not cached (racy-clean guard)
    assert store.read() is not store.read()
