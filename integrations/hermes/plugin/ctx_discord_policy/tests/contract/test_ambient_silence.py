"""A turn in ambient mode may end in silence: the event Hermes gets says that no reply is expected.

Real: Hermes' Discord admission and handler (A5/A6) and the event Hermes builds from the message; the plugin's
event gate on the adapter's ``handle_message`` (A10) marks it. Where Hermes has the rule, its own
``gateway.response_filters.silence_allowed`` judges the marked event. Not covered here: a model's turn and the
delivery of its answer.
"""

from __future__ import annotations

import dataclasses

import pytest
from contract.policy_world import BOT, CHANNEL, GUILD, MEMBER, OPERATOR, World


@pytest.fixture
def gated(hermes, tmp_path, monkeypatch):
    """Events reach a recorder standing for Hermes' pipeline beneath the plugin's ``handle_message`` gate."""
    w = World(hermes, tmp_path, monkeypatch, capture=False)
    try:
        yield w
    finally:
        w.close()


def _has_field(event) -> bool:
    return "reply_expected" in {f.name for f in dataclasses.fields(event)}


def _ambient(w) -> None:
    w.mod("store.ops").update_fields(w.binding().store, BOT, GUILD,
                                     {"conversation.ambient_channels": [CHANNEL]}, by="test")


async def test_an_ambient_turn_expects_no_reply(gated):
    _ambient(gated)
    for author, mid in ((MEMBER, 8901), (OPERATOR, 8902)):
        out = await gated.deliver(gated.message(author, mid, "anyone seen the new build?", mention=None))
        event = out["event"]
        assert event is not None and event.raw_message._dsp_route.mode == "ambient"
        if not _has_field(event):
            pytest.skip("this Hermes has no MessageEvent.reply_expected")
        assert event.reply_expected is False, author


async def test_an_addressed_message_keeps_hermes_rule(gated):
    _ambient(gated)                                  # addressed in an ambient channel: direct, not ambient
    out = await gated.deliver(gated.message(MEMBER, 8903, "are you there?"))
    event = out["event"]
    assert event is not None and event.raw_message._dsp_route.mode == "direct"
    assert getattr(event, "reply_expected", None) is None


async def test_hermes_keeps_a_bare_marker_of_an_ambient_turn_silent(gated):
    filters = pytest.importorskip("gateway.response_filters")
    silence_allowed = getattr(filters, "silence_allowed", None)
    if silence_allowed is None:
        pytest.skip("this Hermes has no silence_allowed")
    _ambient(gated)
    ambient = (await gated.deliver(gated.message(MEMBER, 8904, "lunch?", mention=None)))["event"]
    direct = (await gated.deliver(gated.message(MEMBER, 8905, "lunch?")))["event"]
    if not _has_field(ambient):
        pytest.skip("this Hermes has no MessageEvent.reply_expected")
    assert silence_allowed(None, ambient.reply_expected) is True
    assert silence_allowed(None, direct.reply_expected) is False
