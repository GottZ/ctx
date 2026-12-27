"""A member's turn is not told about the bot's home channels, nor where else the operator is reached (``dsp.turn.homes``);
the operator's own turn is what it was.

Everything runs on real Hermes: its configuration of the platforms, what its gateway tells a turn about the session, its
agent, and a recording provider on loopback."""

from __future__ import annotations

import json

import pytest

from contract.test_machines_of_the_operator import CHANGES, _asked, _loaded, _open_a_machine, _named as _machines_named
from contract.test_member_profile import _fake_llm, _member_source
from contract.test_member_profile_reach import _home
from contract.test_with_plugin import _dispatch
from contract.test_without_plugin import _hermes_objects, event_for, message

PHONE = {"platform": "telegram", "chat_id": "491700000001", "name": "Owners phone"}
DEN = {"platform": "discord", "chat_id": "935550000000000077", "name": "owners den"}
NAMES = (PHONE["chat_id"], PHONE["name"], DEN["chat_id"], DEN["name"], "telegram")


def _world(hermes, tmp_path, monkeypatch, *, homes=True):
    """The loaded world with a connected bot, and with two home channels in the default profile's ``config.yaml``, as
    ``/sethome`` writes them."""
    from dsp import hermes_api

    w = _loaded(hermes, tmp_path, monkeypatch)
    document = hermes_api.read_config_raw(w.root)
    platforms = document.setdefault("platforms", {})
    platforms.setdefault("discord", {}).update(token="x.y.z")
    if homes:
        platforms["discord"]["home_channel"] = DEN
        platforms["telegram"] = {"enabled": True, "token": "123456:not-a-token", "home_channel": PHONE}
    (w.root / "config.yaml").write_text(json.dumps(document), encoding="utf-8")
    fresh = _hermes_objects(w.root)
    for key in ("config", "runner", "adapter", "d", "captured"):
        setattr(w, key, getattr(fresh, key))
    return w


def _context(w, author, mid: int) -> str:
    """What the gateway tells the turn of a message by ``author`` about its session, once the message came in."""
    from gateway.session import build_session_context, build_session_context_prompt

    event = event_for(w, message(w, author, w.d.channel, mid, "hello"))
    return build_session_context_prompt(build_session_context(event.source, w.runner.config, None))


def _told(bodies) -> list[str]:
    text = json.dumps(bodies, ensure_ascii=False)
    return [name for name in NAMES if name in text]


def _knows(w) -> list:
    """What the member profile's copy of the plugin learned about home channels from the last message."""
    import sys

    callback, = w.member_manager._hooks["pre_gateway_dispatch"]
    return sys.modules[callback.__module__].homes.known()


def test_red_hermes_tells_every_turn_about_the_home_channels(hermes, tmp_path, monkeypatch):
    """What the plugin is there against, and the labels it goes by. Where this turns red Hermes has changed one of the two:
    look at ``gateway/session.py:build_session_context_prompt`` and at ``dsp.turn.homes``."""
    from dsp.turn import homes

    w = _world(hermes, tmp_path, monkeypatch)
    context = _context(w, w.d.member, 491)
    assert set(_told([context])) == set(NAMES)
    lines = context.split("\n")
    places = [[at for at, line in enumerate(lines) if line.startswith(label)] for label in
              (homes.CONNECTED, homes.HOMES, homes.DELIVERY, homes.TARGETS)]
    assert all(len(at) == 1 for at in places) and places == sorted(places) and places[-1] == [len(lines) - 1], context
    # What stands between them goes with them; what stands above says where the member writes.
    assert all(not line.strip() or homes.machines.LISTED.match(line) for at, line in enumerate(lines[places[0][0]:])
               if [at + places[0][0]] not in places), context


def _written(context: str, how: str) -> str:
    if how == "under_other_names":
        for label in ("**Connected Platforms:**", "**Home Channels", "**Delivery options"):
            assert label in context
        return context.replace("**Connected Platforms:**", "**Bots:**").replace("**Home Channels", "**Places")\
            .replace("**Delivery options", "**Targets").replace("telegram: Connected ✓", "another: Connected ✓")
    return context.replace("\n  - ", "\n\n  - ").replace("\n- ", "\n\n- ") if how == "with_empty_lines" else context


@pytest.mark.parametrize("how", ["as_hermes_writes_it", "with_empty_lines", "under_other_names"])
def test_a_members_turn_is_told_of_no_home_channel_and_where_it_is(hermes, tmp_path, monkeypatch, how):
    w = _world(hermes, tmp_path, monkeypatch)
    assert _dispatch(w, event_for(w, message(w, w.d.member, w.d.channel, 493, "hello")), monkeypatch) is not None
    assert {(home.platform, home.chat_id, home.name) for home in _knows(w)} == {
        (home["platform"], home["chat_id"], home["name"]) for home in (PHONE, DEN)}
    context = _written(_context(w, w.d.member, 494), how)
    _open_a_machine(w.root)
    with _fake_llm(hermes, monkeypatch).FakeLLMServer() as srv:
        said, prompt, bodies = _asked(w, _home(w), srv, text="where can you deliver to?", context=context)
    assert said == "ok" and bodies and not _told(bodies) and not _machines_named(bodies), (said, _told(bodies))
    sent = bodies[0]["messages"][0]["content"]
    sent = sent if isinstance(sent, str) else "".join(part.get("text", "") for part in sent)
    source = _member_source(w, 495)
    here = context[:context.index("**Bots:**" if how == "under_other_names" else "**Connected Platforms:**")].rstrip("\n")
    assert here in sent and source.user_name in here and "#" in here, sent
    assert how == "under_other_names" or sent.endswith(here), sent


@pytest.mark.parametrize("change", CHANGES)
def test_beside_a_home_channel_nothing_goes_out_past_the_plugin(hermes, tmp_path, monkeypatch, change):
    """(That the answer goes out where there is none: the same changes in test_machines_of_the_operator.py.)"""
    w = _world(hermes, tmp_path, monkeypatch)
    _dispatch(w, event_for(w, message(w, w.d.member, w.d.channel, 496, "hello")), monkeypatch)
    context = _context(w, w.d.member, 497)
    CHANGES[change](monkeypatch)
    fake = _fake_llm(hermes, monkeypatch)

    def answer(request):
        return fake.Text(f"I know {_told([request['body'] if 'body' in request else request])}.")
    with fake.FakeLLMServer(answer, aux=answer) as srv:
        said, _prompt, bodies = _asked(w, _home(w), srv, context=context)
    from dsp.policy import hooks
    assert said == hooks.ANSWER_WITHHELD, said


def test_a_member_turn_without_home_channels_and_the_operators_own_are_what_they_were(hermes, tmp_path, monkeypatch):
    w = _world(hermes, tmp_path, monkeypatch, homes=False)
    _dispatch(w, event_for(w, message(w, w.d.member, w.d.channel, 498, "hello")), monkeypatch)
    assert _knows(w) == []
    context = _context(w, w.d.member, 499)
    assert "discord: Connected ✓" in context
    with _fake_llm(hermes, monkeypatch).FakeLLMServer() as srv:
        said, prompt, bodies = _asked(w, _home(w), srv, context=context)
    assert said == "ok" and bodies[0]["messages"][0]["content"] == f"{prompt}\n\n{context}"


def test_the_operators_own_turn_is_told_of_them(hermes, tmp_path, monkeypatch):
    w = _world(hermes, tmp_path, monkeypatch)
    context = _context(w, w.d.operator, 500)
    with _fake_llm(hermes, monkeypatch).FakeLLMServer() as srv:
        said, prompt, bodies = _asked(w, w.root, srv, member=False, context=context)
    assert said == "ok" and bodies[0]["messages"][0]["content"] == f"{prompt}\n\n{context}" and set(_told(bodies)) == set(NAMES)
