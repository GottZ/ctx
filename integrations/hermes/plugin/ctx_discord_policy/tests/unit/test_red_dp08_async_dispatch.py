"""DP-08 (red until the wave lands): ``pre_gateway_dispatch`` does not hold the gateway's event loop.

Hermes runs a synchronous ``pre_gateway_dispatch`` callback inline on the gateway's loop and awaits an
``async def`` one there (``hermes_cli/plugins_dispatch.py:ainvoke_hook``, the same since v0.23.2). Today the
plugin's callback is synchronous: the store read and the member-profile check (Hermes' resolver, the home, the
``.env``) stop every platform of the gateway while they run. Contract: ``hooks.make_pre_gateway_dispatch(instance)``
returns an ``async def`` callback with the same arguments and answers; the store read and the check run off the
loop (``asyncio.to_thread``); the short reply is still scheduled on the loop. The check itself runs in the
checker's process, and its result holds while nothing it looked at has changed (``dsp.managed.seen``).
"""

from __future__ import annotations

import asyncio
import inspect
import time

import pytest
from unit.test_hooks import GUILD, MEMBER, configure, event, instance, world  # noqa: F401  (fixture)

from fakes import checker_here
from dsp.managed import seen
from dsp.policy import hooks

SLOW = 0.5


async def _ticks_while(gate, ev):
    """How often a parallel task on the same loop ran while ``gate`` decided ``ev``, and the decision."""
    ticks = 0

    async def ticker():
        nonlocal ticks
        while True:
            ticks += 1
            await asyncio.sleep(0.01)

    task = asyncio.ensure_future(ticker())
    await asyncio.sleep(0)
    result = gate(event=ev)
    if inspect.isawaitable(result):
        result = await result
    task.cancel()
    return ticks, result


async def test_a_slow_member_profile_check_does_not_hold_the_loop(world, monkeypatch):
    configure(world)
    checker_here.slow_down(monkeypatch, hooks.checker, SLOW, [])
    gate = hooks.make_pre_gateway_dispatch(instance(world))
    ticks, result = await _ticks_while(gate, event(MEMBER, "members", guild=GUILD))
    assert ticks >= 10, f"the loop ran {ticks} times in {SLOW} s of checking"
    assert result is None                                    # negative: the decision is the same
    assert inspect.iscoroutinefunction(gate)                 # the contract: an async def callback


async def _decide(gate, ev):
    result = gate(event=ev)
    return await result if inspect.isawaitable(result) else result


async def test_a_changed_member_profile_is_checked_again_by_the_next_message(world, monkeypatch):
    """A check holds while nothing it looked at changed, and only then: a profile widened (or broken) right after a message
    passed lets no message through (up to 4.1.x: for ten seconds)."""
    configure(world)
    monkeypatch.setattr(seen, "TICK", 0.0)                   # the world was made just now
    calls = checker_here.Here.asked
    gate = hooks.make_pre_gateway_dispatch(instance(world))
    assert await _decide(gate, event(MEMBER, "members", guild=GUILD)) is None
    # negative: while the profile's inputs are unchanged, its check is not run again
    for _ in range(3):
        assert await _decide(gate, event(MEMBER, "members", guild=GUILD)) is None
    assert calls == ["members"], calls
    hooks_dir = world.root / "profiles" / "members" / "hooks" / "audit"
    hooks_dir.mkdir(parents=True)
    (hooks_dir / "HOOK.yaml").write_text("name: audit\n", encoding="utf-8")   # not config.yaml: a hook handler
    again = await _decide(gate, event(MEMBER, "members", guild=GUILD))
    assert again and again.get("action") == "skip", f"a changed member profile passed on its cached result: {again}"
