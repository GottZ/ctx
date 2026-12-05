"""DP-09 (red until the wave lands): facts only for a message that can become a turn.

Today the listener writes one facts file (two ``fsync``) for every message of a configured server, addressed or
not (``listener.handle``): the write load follows the channel traffic, not the turns. Contract: a message
that cannot become a turn (not addressed, not in a conversation channel, not in a thread; or in an excluded
channel) gets no facts file; a mention, a reply to the bot, a conversation channel and a thread get their facts as
today.
"""

from __future__ import annotations

import pytest
from unit.test_listener import CHANNEL, handle, policy, s, say  # noqa: F401  (fixture)

from dsp.turn import facts

pytestmark = pytest.mark.red("DP-09")


async def test_an_unaddressed_message_outside_a_conversation_channel_gets_no_facts(s):
    policy(s)
    plain = say(s, s.w.member, "just chatting")
    await handle(s, plain)
    assert facts.read(s.root, str(plain.id)) is None, "facts written for a message that cannot become a turn"
    # negative: a mention, a conversation channel and a thread still get their facts
    mention = say(s, s.w.member, f"<@{s.bot.user.id}> hello", mentions=[s.bot.user])
    assert (await handle(s, mention))["addressed"] is True
    assert facts.read(s.root, str(mention.id)) is not None
    in_thread = say(s, s.w.member, "in the thread", channel=s.thread)
    assert await handle(s, in_thread) is not None and facts.read(s.root, str(in_thread.id)) is not None
    policy(s, conversation__ambient_channels=[CHANNEL])
    talk = say(s, s.w.member, "talking")
    assert (await handle(s, talk))["ambient"] is True and facts.read(s.root, str(talk.id)) is not None


async def test_a_message_in_an_excluded_channel_gets_no_facts(s):
    policy(s, conversation__ambient_channels=[CHANNEL], conversation__excluded_channels=[CHANNEL])
    excluded = say(s, s.w.member, f"<@{s.bot.user.id}> hello", mentions=[s.bot.user])
    await handle(s, excluded)
    assert facts.read(s.root, str(excluded.id)) is None
