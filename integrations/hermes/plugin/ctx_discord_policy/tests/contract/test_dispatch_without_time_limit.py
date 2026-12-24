"""What the plugin's ``async def`` ``pre_gateway_dispatch`` relies on in Hermes: the gateway awaits it without a time
limit. Hermes bounds a list of hooks by ``plugins.hook_callback_timeout`` and lets the message through when a bounded
callback runs out of time (``hermes_cli/plugins_dispatch.py:ainvoke_hook``, ``asyncio.wait_for``; the same since
v0.23.2); ``pre_gateway_dispatch`` is left out of that list on purpose ("policy gate — neither fail mode is
acceptable"). Should Hermes bound it, a decision to drop that takes longer than the limit would be lost and the
member's message would pass: this test turns red then, and the callback needs a limit of its own that drops.
"""

from __future__ import annotations

import asyncio
import time

from contract.test_with_plugin import _store_activate, loaded  # noqa: F401  (fixture)
from contract.test_without_plugin import event_for, message
from fakes import checker_here

SLOW = 0.5
LIMIT = 0.1          # Hermes' plugins.hook_callback_timeout for this test, well below SLOW


def test_hermes_waits_for_a_slow_decision_to_drop_however_short_its_hook_time_limit(loaded, monkeypatch):
    from hermes_cli import lifecycle, plugins
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    _store_activate(loaded)
    callbacks = loaded.member_manager._hooks.get("pre_gateway_dispatch") or []
    ours = [cb for cb in callbacks if "member_profile_ok" in getattr(cb, "__globals__", {})]
    assert ours, callbacks
    namespace = ours[0].__globals__                       # the loaded copy's hooks module, as Hermes imported it
    checker_here.slow_down(monkeypatch, namespace["checker"], SLOW, [])
    checker = namespace["checker"]
    slow = checker.start

    def failing(bound, root):
        process = slow(bound, root)
        ask = process.ask

        def answer(question):
            result = ask(question)
            result.check = type(result.check)(question.profile, ("a finding that takes a while",))
            return result

        process.ask = answer
        return process

    monkeypatch.setattr(checker, "start", failing)
    monkeypatch.setattr(plugins, "_resolve_hook_callback_timeout", lambda: LIMIT)
    event = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 291, "hello"))
    assert event.source.profile == "members"

    async def run():
        token = set_hermes_home_override(str(loaded.member_home))
        try:
            return await lifecycle.ainvoke_hook("pre_gateway_dispatch", event=event, gateway=loaded.runner)
        finally:
            reset_hermes_home_override(token)

    started = time.monotonic()
    results = asyncio.run(run())
    assert time.monotonic() - started >= SLOW                 # the decision took longer than Hermes' limit
    assert any(isinstance(r, dict) and r.get("action") == "skip" for r in results), results
