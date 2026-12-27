"""What the system text of a member's request keeps and loses of the bot's home channels (``dsp.turn.homes``), and which
answers are sent beside them. That Hermes writes them so is tests/contract/test_home_channels.py's to say."""

from __future__ import annotations

import enum
from types import SimpleNamespace

import pytest
from unit.test_hooks import MEMBER, configure, instance, turn, world  # noqa: F401
from unit.test_machines import SECTION, _came_back, _open, _request, _sent, members  # noqa: F401

from dsp.policy import hooks
from dsp.turn import homes

HERE = ('## Current Session Context\n\n**Source:** Discord ("group: g / #c")\n**Channel Topic:** "tea"\n**User:** "ann"\n\n'
        "**Platform notes:** You are running inside Discord.\n\nVoice-channel state, when relevant, appears in the message.")
CONNECTED = "**Connected Platforms:** local (files on this machine), discord: Connected ✓"
LISTS = ('**Home Channels (default destinations):**\n  - telegram: "Owners phone" (ID: "491700000001")\n'
         '  - discord: "den" (ID: "935550000000000077")\n\n**Delivery options for scheduled tasks:**\n'
         '- `"origin"` → Back to this chat ("g / #c")\n- `"telegram"` → Home channel ("Owners phone")\n'
         '- `"discord"` → Home channel ("den")\n\n*For explicit targeting, use `"platform:chat_id"` format.*')
TOLD = f"{HERE}\n{CONNECTED}, telegram: Connected ✓\n\n{LISTS}"
PHONE, DEN = homes.Home("telegram", "491700000001", "Owners phone"), homes.Home("discord", "935550000000000077", "den")


def _gateway(*rows):
    platforms = enum.Enum("Platform", {home.platform.upper(): home.platform for home in rows})
    return SimpleNamespace(config=SimpleNamespace(platforms={platforms(home.platform): SimpleNamespace(
        home_channel=SimpleNamespace(chat_id=home.chat_id, name=home.name)) for home in rows}))


def _without(text, here=()):
    changed = homes.without({"system": text}, frozenset(here))
    return changed.get("system", text)


@pytest.mark.parametrize("known", [[PHONE, DEN], [], None])
@pytest.mark.parametrize("before, after", [("", ""), ("You are kind.\n\n\nVery.\n\n", "\n\n- Answer in French.\n- Be brief.")])
def test_hermes_lists_go_and_where_the_member_writes_stays(monkeypatch, known, before, after):
    monkeypatch.setattr(homes, "_KNOWN", known)
    assert _without(before + TOLD + after) == before + HERE + after


@pytest.mark.parametrize("text", [
    f"{HERE}\n{CONNECTED}\n\n" + LISTS[LISTS.index("**Delivery"):].replace("telegram", "origin"), "You are kind.", "",
    "Write **Home Channels** in bold.\n\n\n\nThree empty lines."])
def test_where_the_lists_say_nothing_the_text_is_what_it_was(text):
    assert _without(text) == text


def test_no_empty_line_is_left_at_the_end():
    assert _without(f"You are kind.\n\n{LISTS}") == "You are kind." and _without(LISTS) == ""


def test_another_platform_alone_makes_the_lists_go():
    text = f"{HERE}\n{CONNECTED}, signal: Connected ✓\n\n" + LISTS[LISTS.index("**Delivery"):]
    assert _without(text) == HERE


@pytest.mark.parametrize("change", [
    lambda text: text.replace("**Home Channels (default destinations):**", "**Default places:**").replace("**Delivery", "**Where"),
    lambda text: text.replace("destinations):**\n", "destinations):**\n\n").replace("\n  - ", "\n\n  - "),
    lambda text: text.replace("**Connected Platforms:**", "Bots:").replace("**Home Channels", "### Home Channels")
    .replace("**Delivery", "### Delivery").replace("*For explicit targeting", "For targeting")])
def test_written_another_way_no_home_channel_is_named(monkeypatch, change):
    monkeypatch.setattr(homes, "_KNOWN", [PHONE, DEN])
    left = _without(change(TOLD))
    assert left.startswith(HERE) and not [name for home in (PHONE, DEN) for name in (home.chat_id, home.name) if name in left], left


def test_a_line_stays_that_only_sounds_like_one(monkeypatch):
    monkeypatch.setattr(homes, "_KNOWN", [homes.Home("discord", "77", "Home"), homes.Home("signal", "", ""), DEN])
    text = ("- On Discord you are at home, Home.\nThe 77 members of the den are on Discord.\n- A den.\n"
            "9355500000000000770 is another number, and so is 935550000000000077-1.")
    assert _without(text) == text


def test_the_channel_the_member_writes_in_may_be_the_home_channel(monkeypatch):
    monkeypatch.setattr(homes, "_KNOWN", [DEN])
    text = f'**Source:** Discord (group: {DEN.chat_id})'
    assert _without(text) == "" and _without(text, (DEN.chat_id, "")) == text


@pytest.mark.parametrize("gateway, known", [
    (_gateway(PHONE, DEN), [PHONE, DEN]), (_gateway(), []), (SimpleNamespace(), None),
    (SimpleNamespace(config=SimpleNamespace(platforms={"discord": SimpleNamespace(home=1)})), None),
    (SimpleNamespace(config=SimpleNamespace(platforms={"discord": SimpleNamespace(home_channel=None)})), [])])
def test_the_gateway_says_which_home_channels_there_are(monkeypatch, gateway, known):
    monkeypatch.setattr(homes, "_KNOWN", ["before"])
    homes.note(None)                                                     # Hermes did not say: what was known stays
    assert homes.known() == ["before"]
    homes.note(gateway)
    assert homes.known() == known


# ── the hooks ────────────────────────────────────────────────────────────────────────────────────────

def test_every_message_says_it_anew(world, members):  # noqa: F811
    import asyncio

    dispatch = hooks.make_pre_gateway_dispatch(members)
    for gateway, known in ((_gateway(PHONE), [PHONE]), (_gateway(), [])):
        asyncio.run(dispatch(event=SimpleNamespace(source=None), gateway=gateway))
        assert homes.known() == known


def test_a_members_request_and_answer_beside_home_channels(world, members, monkeypatch):  # noqa: F811
    changed = _request(members, TOLD)                                    # nobody said there is one: Hermes' text does
    assert changed["request"]["messages"][0]["content"] == HERE
    assert _sent(members, "a summary") == hooks.ANSWER_WITHHELD
    _came_back(members)
    assert _sent(members) == "hello"
    assert _sent(members, "of Hermes' own", turn_id="t2") == "of Hermes' own"
    for known in ([PHONE], None):
        monkeypatch.setattr(homes, "_KNOWN", known)
        assert _sent(members, "of Hermes' own", turn_id="t2") == hooks.ANSWER_WITHHELD


def test_machines_and_home_channels_go_from_one_request(world, members):  # noqa: F811
    _open(world.root)
    changed = _request(members, f"You are helpful.\n\n{SECTION}\n\n{TOLD}")
    assert changed["request"]["messages"][0]["content"] == f"You are helpful.\n\n{HERE}"


def test_the_own_channel_is_known_by_the_turn(world, members, monkeypatch):  # noqa: F811
    from dsp.turn import identity
    here = identity.current("discord")
    monkeypatch.setattr(homes, "_KNOWN", [homes.Home("discord", here.chat_id, "den")])
    assert here.chat_id and _request(members, f"in {here.chat_id}")["request"]["messages"][0]["content"] == f"in {here.chat_id}"
