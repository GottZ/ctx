"""DP-08 (red until the wave lands) on real Hermes: the member profile's copy, loaded by Hermes' plugin manager,
asked through Hermes' own ``hermes_cli.lifecycle.ainvoke_hook`` the way the gateway asks it
(``gateway/run_inbound_hooks.py:_hm_pre_gateway_dispatch_hook``), does not hold the caller's loop while its
member-profile check runs. Hermes runs a synchronous callback inline and awaits an ``async def`` one
(``hermes_cli/plugins_dispatch.py:ainvoke_hook``).
"""

from __future__ import annotations

import asyncio
import time

import pytest

from contract.test_with_plugin import _store_activate, loaded  # noqa: F401  (fixture)
from contract.test_without_plugin import event_for, message

pytestmark = pytest.mark.red("DP-08")
SLOW = 0.5


def test_the_member_profiles_copy_decides_off_the_loop_on_hermes_dispatch(loaded, monkeypatch):
    from hermes_cli import lifecycle
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    _store_activate(loaded)
    callbacks = loaded.member_manager._hooks.get("pre_gateway_dispatch") or []
    ours = [cb for cb in callbacks if "ctx_discord_policy" in str(getattr(cb, "__module__", ""))
            or "member_profile_ok" in getattr(cb, "__globals__", {})]
    assert ours, callbacks
    namespace = ours[0].__globals__                       # the loaded copy's hooks module, as Hermes imported it
    original = namespace["manage"].check_member_profile

    seen = []

    def slow(name, root=None, **kw):
        seen.append(name)
        time.sleep(SLOW)
        return original(name, root, **kw)

    # plumbing (by hand): a check that takes SLOW seconds, in the copy Hermes loaded
    monkeypatch.setattr(namespace["manage"], "check_member_profile", slow)
    namespace["_CHECKS"].clear()
    event = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 290, "hello"))
    assert event.source.profile == "members"

    async def run():
        ticks = 0

        async def ticker():
            nonlocal ticks
            while True:
                ticks += 1
                await asyncio.sleep(0.01)

        task = asyncio.ensure_future(ticker())
        await asyncio.sleep(0)
        token = set_hermes_home_override(str(loaded.member_home))
        try:
            results = await lifecycle.ainvoke_hook("pre_gateway_dispatch", event=event, gateway=loaded.runner)
        finally:
            reset_hermes_home_override(token)
        task.cancel()
        return ticks, results

    ticks, results = asyncio.run(run())
    assert seen == ["members"], seen                      # the check Hermes' dispatch reached is the slow one
    assert ticks >= 10, f"Hermes' loop ran {ticks} times in {SLOW} s of the plugin's check"
    assert not any(isinstance(r, dict) and r.get("action") == "skip" for r in results), results   # negative
