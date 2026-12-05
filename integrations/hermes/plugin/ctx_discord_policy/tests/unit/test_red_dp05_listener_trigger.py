"""DP-05 (red until the wave lands), the listener's trigger: a non-operator's message in a configured server asks
for a check of the withdrawal (``withdraw.nudge``, called through the module), an operator's does not. In its own
file because the listener suite needs discord.py; the rest of DP-05 is ``test_red_dp05_withdraw.py``. The call goes
into ``listener.handle`` after the facts decision of DP-09 (which lands first in ``listener.py``), also for a
message that gets no facts.
"""

from __future__ import annotations

import pytest
from unit.test_listener import handle, policy, s, say  # noqa: F401  (fixture)

from dsp.managed import withdraw

pytestmark = pytest.mark.red("DP-05")


async def test_a_non_operators_message_asks_for_a_check_and_an_operators_does_not(s, monkeypatch):
    from fakes.discord_world import GUILD as SERVER

    asked = []
    monkeypatch.setattr(withdraw, "nudge", lambda root=None, guild_id=None: asked.append((str(root), guild_id)))
    policy(s)
    await handle(s, say(s, s.w.operator, f"<@{s.bot.user.id}> hello", mentions=[s.bot.user]))
    assert asked == []                                                     # negative: an operator's message
    await handle(s, say(s, s.w.member, f"<@{s.bot.user.id}> hello", mentions=[s.bot.user]))
    assert asked == [(str(s.root), SERVER)], asked
    await handle(s, say(s, s.w.member, "just chatting"))                   # unaddressed: no facts (DP-09), asked
    assert asked == [(str(s.root), SERVER)] * 2, asked
