"""Members' turns in a second Hermes: the switch, the front, the mark a message carries, and the relay between Hermes' proxy
mode and the broker (``dsp.second``). Hermes and the broker are stood in for here; the whole way with a real gateway and a
real second Hermes is ``tests/second_hermes/test_members_turn.py``."""

from __future__ import annotations

import argparse
import ast
import asyncio
import errno
import importlib
import json
import os
import re
import shutil
import socket
import sys
import threading
import time
from pathlib import Path
from types import SimpleNamespace

import pytest
from fakes.managed_world import World, member_profile_config
from fakes.members_turns import FakeBroker, post

from dsp import cli, config, hermes_api, manage
from dsp.broker.confine import landlock_abi
from dsp.instance import Instance
from dsp.managed import withdraw
from dsp.policy import hooks
from dsp.second import front, history, home, mark, needs, profiles, relay
from dsp.store import ops

PLUGIN = Path(__file__).resolve().parents[2]
OP, ANN, BEN = "100000000000000001", "100000000000000002", "100000000000000003"
GUILD, BOT, CHAN = "200000000000000001", "300000000000000001", "400000000000000001"
KEY = "k" * 64


@pytest.fixture
def world(tmp_path, monkeypatch):
    w = World(root=tmp_path / "root", served=("default", "members", "members-front", "other"))
    w.root.mkdir()
    settle(w, "members")
    w.make_profile("members", member_profile_config())
    (w.root / "plugins").mkdir()
    (w.root / "plugins" / "ctx_discord_policy").symlink_to(w.home("members") / "plugins" / "ctx_discord_policy")
    w.install(monkeypatch, hermes_api)
    monkeypatch.setattr(config, "_reader", None)
    monkeypatch.setattr(hermes_api, "proxy_mode", lambda: True)
    hooks.checker.forget()
    hooks._DECLINED.clear()
    env: dict[str, str] = {}
    monkeypatch.setattr(hermes_api, "session_env", lambda name: env.get(name, ""))
    w.env_session = env
    w.facts = {}
    from dsp.turn import facts
    monkeypatch.setattr(facts, "read", lambda root, message_id, wait=0.0: w.facts.get(message_id))
    store = manage.store(w.root)
    ops.activate(store, BOT, GUILD, by="cli")
    ops.set_profiles(store, BOT, GUILD, members="members", by="cli")
    ops.set_general_profile(store, BOT, "members", by="cli")
    ops.set_guidance(store, BOT, GUILD, "Speak like a pirate.", by="cli")
    ops.finish(store, BOT, GUILD, by="cli")
    yield w
    relay.stop(w.root)


def settle(world, names, **settings):
    world.write("default", {"plugins": {"entries": {"ctx_discord_policy": {"settings": {
        "operators": [OP], **({} if names is None else {"member_second_hermes": names}), **settings}}}}})


def message(text="hello", user=ANN, id="m1", profile="members-front", **more):
    source = SimpleNamespace(platform="discord", profile=profile, user_id=user, scope_id=GUILD, chat_id=CHAN,
                             parent_chat_id=None, user_name="", **more)
    return SimpleNamespace(source=source, text=text, message_id=id, internal=False)


def dispatch(world, event, reachable=True, monkeypatch=None):
    """The answer of the hook of the copy the message is routed to, and what the member was told."""
    told = []

    async def send(chat, text, reply_to=None):
        told.append(text)

    async def ready(profile, root):
        return reachable

    if monkeypatch is not None:
        monkeypatch.setattr(relay, "ready", ready)
    profile = event.source.profile
    hook = hooks.make_pre_gateway_dispatch(Instance("ctx_discord_policy", profile, world.home(profile), world.root))

    async def run():
        result = await hook(event=event, gateway=SimpleNamespace(adapters={"discord": SimpleNamespace(send=send)}))
        await asyncio.sleep(0)
        return result
    return asyncio.run(run()), told


# ── the switch ───────────────────────────────────────────────────────────────────────────────────────

@pytest.mark.parametrize("written, names", [(None, ()), ("", ()), ("members", ("members",)), ("a, b ,a", ("a", "b")),
                                            (["a"], ("a",)), ("default", ()), ("../x, B/c", ())])
def test_which_profiles_are_switched_on(world, written, names):
    settle(world, written)
    assert profiles.chosen(world.root) == names


def test_a_setting_nobody_can_read_brings_no_turn_back_into_the_gateway(world):
    front.write("members", world.root)
    (world.root / "config.yaml").write_text("{broken: [", encoding="utf-8")
    assert profiles.chosen(world.root) == ("members",)
    settle(world, {"not": "a list"})
    assert profiles.chosen(world.root) == ("members",)


def test_a_front_holds_what_the_plugin_writes_for_the_running_hermes(world, monkeypatch):
    """A setting not every Hermes has is in the front's file where the running one has it, or cannot say, and only there."""
    for defaults, line in (({"session_search": {"allow_cross_profile": True}}, {"allow_cross_profile": False}), (None, {"allow_cross_profile": False}),
                           ({}, None), ({"session_search": {}}, None)):
        monkeypatch.setattr(hermes_api, "default_config", lambda defaults=defaults: defaults)
        front.write("members", world.root)
        written = json.loads((front.home("members", world.root) / "config.yaml").read_text(encoding="utf-8").split("\n", 1)[1])
        assert written.get("session_search") == line, defaults
        assert written.get("auth") == ({"inherit_default_logins": False} if defaults is None else None), defaults
        assert front.problems("members", world.root) == [], defaults


def test_switched_off_nothing_exists_and_nothing_starts(world, monkeypatch):
    settle(world, None)
    before = {t.ident for t in threading.enumerate()}
    monkeypatch.setattr(relay, "Relay", lambda root: pytest.fail("a relay was made"))
    assert relay.start(world.root) is None
    assert {t.ident for t in threading.enumerate()} == before
    plan = manage.plan_for(manage.store(world.root).read(), BOT, root=world.root)
    assert plan.desired.behind == {} and plan.desired.general_profile == "members"
    manage.reconcile(BOT, root=world.root)
    assert not profiles.path(world.root).exists() and not world.home("members-front").exists()
    result, _ = dispatch(world, message(profile="members"))
    assert result is None                                       # the member's text goes on as they wrote it


def test_switched_off_the_commands_need_nothing_of_the_broker_and_say_what_they_said(world, monkeypatch, capsys):
    """``status``, ``check-profile`` and a dry run of ``apply``: with the setting empty as without it, and with a broker
    nothing can be taken from."""
    for file in (PLUGIN / "dsp" / "broker").glob("*.py"):
        if file.stem != "__init__":
            monkeypatch.setitem(sys.modules, f"dsp.broker.{file.stem}", None)       # importing it raises ImportError
    world.served = ("default", "members", "other")
    parser = argparse.ArgumentParser()
    cli.setup(parser)
    said = []
    for written in (None, ""):
        settle(world, written)
        for command in (["status"], ["check-profile", "members"], ["apply", "--dry-run"]):
            code = cli.handler(parser.parse_args(command))
            out, err = capsys.readouterr()
            assert (code, err) == (0, "") and out, (command, out, err)
            assert "second Hermes" not in out and "-front" not in out, (command, out)
            said.append(out)
    assert said[:3] == said[3:]
    assert not profiles.path(world.root).exists() and not world.home("members-front").exists()


def test_the_name_of_a_front_fits_hermes():
    long = "a" * 64
    assert profiles.front_name("members") == "members-front"
    assert len(profiles.front_name(long)) <= 64 and profiles.front_name(long) != profiles.front_name("a" * 63)


def test_the_port_and_the_keys_are_made_once(world):
    first = profiles.ensure(world.root, ("members",))
    second = profiles.ensure(world.root, ("members", "other"))
    assert first.port == second.port and second.keys["members"] == first.keys["members"] != second.keys["other"]
    assert os.stat(profiles.path(world.root)).st_mode & 0o777 == 0o600
    profiles.path(world.root).write_text("{}", encoding="utf-8")
    with pytest.raises(profiles.RecordError):
        profiles.ensure(world.root, ("members",))               # not a new key over one that may still be there


# ── an apply ─────────────────────────────────────────────────────────────────────────────────────────

def test_without_its_record_an_apply_makes_another_one_and_the_front_fits_it(world):
    """The README's way to another port."""
    applied(world)
    before = profiles.load(world.root)
    profiles.path(world.root).unlink()
    applied(world)
    after = profiles.load(world.root)
    assert after.port and after.keys["members"] != before.keys["members"] and front.problems("members", world.root) == []


def applied(world):
    manage.reconcile(BOT, root=world.root)
    world.restart()
    return manage.reconcile(BOT, root=world.root)


def test_an_apply_routes_members_to_the_front_and_leaves_their_profile_alone(world):
    before = world.text("members")
    planned = manage.reconcile(BOT, root=world.root, dry_run=True)
    assert "members-front: writes config.yaml of the front members' messages pass through" in planned.lines()
    assert not world.home("members-front").exists()
    first = manage.reconcile(BOT, root=world.root)
    assert first.admitted == [] and first.restart_needed        # the route is new: after a restart
    world.restart()
    second = manage.reconcile(BOT, root=world.root)
    assert second.admitted == [], second.pending                # no member role is chosen in this world
    assert {r["profile"] for r in world.read("default")["profile_routes"] if not r.get("user_id")} == {"members-front"}
    assert world.text("members") == before and second.checks["members"].ok and second.checks["members-front"].ok
    assert front.problems("members", world.root) == [] and manage.serves_members("members-front", world.root)
    assert "members-front" not in dict((n, 1) for n, *_ in manage.eligible_profiles(world.root).others)


def test_switching_off_leads_members_back(world):
    applied(world)
    settle(world, "", **{})
    data = world.read("default")
    manage.reconcile(BOT, root=world.root)
    assert data and {r["profile"] for r in world.read("default")["profile_routes"] if not r.get("user_id")} == {"members"}


def test_the_front_holds_no_model_no_key_of_a_provider_and_no_login(world):
    world.write("members", dict(world.read("members"), model={"default": "m", "api_key": "sk-members"}))
    applied(world)
    folder = world.home("members-front")
    written = "".join(p.read_text(encoding="utf-8") for p in (folder / "config.yaml", folder / ".env"))
    record = profiles.load(world.root)
    # A model at an address where there is none: without one, Hermes takes the default profile's logins.
    assert "sk-members" not in written and world.read("members-front")["model"] == {
        "provider": "custom", "default": "none-in-this-profile", "api_key": "none-in-this-profile",
        "base_url": f"http://127.0.0.1:{record.port}/none-in-this-profile/v1"}
    assert world.read("members-front")["agent"]["image_input_mode"] == "native"
    assert world.read("members-front")["stt"]["enabled"] is False
    assert world.read("members-front")["gateway"]["proxy_url"] == f"http://127.0.0.1:{record.port}"
    assert f"GATEWAY_PROXY_URL=http://127.0.0.1:{record.port}\n" in (folder / ".env").read_text(encoding="utf-8")
    assert os.stat(folder).st_mode & 0o777 == 0o700


def _drop(name):
    return lambda folder: (folder / name).unlink()


@pytest.mark.parametrize("change", [
    _drop("config.yaml"), _drop(".env"), _drop("plugins/ctx_discord_policy"),
    lambda f: (f / "config.yaml").write_text("model: {default: m}\n"),
    lambda f: (f / ".env").write_text((f / ".env").read_text() + "OPENAI_API_KEY=x\n"),
    lambda f: (f / "auth.json").write_text("{}"),
    lambda f: ((f / "config.yaml").unlink(), os.mkfifo(f / "config.yaml")),
    lambda f: os.chmod(f, 0o755)])
def test_a_front_that_is_not_what_the_plugin_wrote_lets_nobody_through(world, monkeypatch, change):
    applied(world)
    assert dispatch(world, message(), monkeypatch=monkeypatch)[0]["action"] == "rewrite"
    change(world.home("members-front"))
    assert dispatch(world, message(), monkeypatch=monkeypatch)[0]["action"] == "skip"


def test_an_apply_and_the_gateway_make_a_changed_front_what_it_was_and_leave_a_foreign_profile_alone(world, monkeypatch):
    applied(world)
    folder = world.home("members-front")
    for again in (lambda: manage.reconcile(BOT, root=world.root), lambda: front.mend(world.root)):
        for spoil in (lambda: (folder / "config.yaml").write_text("model: {}\n"),                 # what a migration leaves
                      lambda: ((folder / "config.yaml").unlink(), (folder / ".env").unlink()),
                      lambda: shutil.rmtree(folder)):
            spoil()
            assert front.problems("members", world.root)
            again()
            assert front.problems("members", world.root) == []
    monkeypatch.setattr(relay, "Relay", lambda root: SimpleNamespace(thread=SimpleNamespace(start=lambda: None)))
    (folder / ".env").unlink()
    relay.start(world.root)                                     # when the bot connects
    assert front.problems("members", world.root) == []
    relay._RELAYS.clear()
    world.make_profile("mine-front", {"model": {"default": "m"}})
    world.make_profile("mine", member_profile_config())
    with pytest.raises(ValueError, match="did not make"):
        front.write("mine", world.root)
    assert world.read("mine-front") == {"model": {"default": "m"}}


def test_no_route_leads_to_a_front_that_could_not_be_written(world):
    world.make_profile("members-front", {"model": {"default": "somebody else's"}})
    with pytest.raises(manage.Refused, match="has not been set up"):
        manage.reconcile(BOT, root=world.root)
    assert not world.read("default").get("profile_routes")
    assert world.read("members-front") == {"model": {"default": "somebody else's"}}


def test_the_front_names_the_version_of_its_configuration(world, monkeypatch):
    """Else every ``hermes update`` rewrites it."""
    monkeypatch.setattr(hermes_api, "config_version", lambda: 61)
    applied(world)
    assert world.read("members-front")["_config_version"] == 61


def test_a_hermes_without_the_proxy_mode_cannot_have_it_switched_on(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "proxy_mode", lambda: False)
    for dry_run in (True, False):
        with pytest.raises(manage.Refused, match="proxy mode"):
            manage.reconcile(BOT, root=world.root, dry_run=dry_run)
    assert not world.read("default").get("profile_routes")
    assert "not possible here" in "\n".join(needs.lines(world.root, None))


def test_a_front_that_lost_the_plugin_takes_its_servers_members_out(world):
    applied(world)
    assert withdraw._servers(world.root)[GUILD].profiles == {"members", "members-front"}
    settle(world, None)
    assert withdraw._servers(world.root)[GUILD].profiles == {"members"}


# ── the mark ─────────────────────────────────────────────────────────────────────────────────────────

def marked(text, user=ANN, id="m1", key=KEY, channel=CHAN):
    return mark.add(text, key, message=id, user=user, guild=GUILD, channel=channel)


def changed(text):
    """One digit of the signature is another."""
    return text[:-2] + ("1" if text[-2] == "0" else "0") + text[-1]


def test_marks_survive_what_hermes_does_to_a_text_and_leave_no_trace():
    joined = f"[Ann] {marked('hello')}\n{marked('and @this', user=BEN, id='m2')}"
    text, marks = mark.take(joined, KEY)
    assert text == "[Ann] hello\nand @this"
    assert [(m.user, m.message, m.guild, m.channel) for m in marks] == [(ANN, "m1", GUILD, CHAN), (BEN, "m2", GUILD, CHAN)]
    assert hooks.references([joined.replace("@this", "")]) == []


def test_a_long_text_costs_its_length():
    """What a member can send is one message and what Hermes quotes of the text files attached to it."""
    for text in (" " * 1_000_000, "\u27e6dsp." * 200_000, "\u27e6dsp.e30." * 100_000, "a" * 1_000_000):
        began = time.perf_counter()
        assert mark.take(marked(text), KEY)[0] == text
        assert time.perf_counter() - began < 2


@pytest.mark.parametrize("forge", [lambda t: marked(t, key="x" * 64), lambda t: t + " \u27e6dsp.e30." + "0" * 64 + "\u27e7",
                                   lambda t: changed(marked(t))])
def test_a_mark_nobody_signed_is_text(forge):
    text, marks = mark.take(forge("hi"), KEY)
    assert marks == [] and "dsp." in text


# ── the hooks ────────────────────────────────────────────────────────────────────────────────────────

def test_the_front_marks_a_message_with_its_sender_and_sends_none_where_the_relay_is_away(world, monkeypatch):
    applied(world)
    result, told = dispatch(world, message("hello"), monkeypatch=monkeypatch)
    text, marks = mark.take(result["text"], profiles.load(world.root).keys["members"])
    assert text == "hello" and told == []
    assert (marks[0].user, marks[0].message, marks[0].guild, marks[0].channel) == (ANN, "m1", GUILD, CHAN)
    result, told = dispatch(world, message("hello"), reachable=False, monkeypatch=monkeypatch)
    assert result["action"] == "skip" and told == [hooks.TURN_REFUSED]


@pytest.mark.parametrize("named, first, user, id", [
    ("", ANN, "", ""), ("", BEN, "", ""),                       # Hermes joined what two people sent, whoever was first
    ("", OP, "", ""), (BEN, None, BEN, "m1"), (None, ANN, ANN, "m1")])
def test_a_message_is_whose_hermes_says_it_is(world, monkeypatch, named, first, user, id):
    applied(world)
    event = message("mine\nmine too", user=first)
    event.user_id = named
    result, _ = dispatch(world, event, monkeypatch=monkeypatch)
    text, (its,) = mark.take(result["text"], profiles.load(world.root).keys["members"])
    assert (text, its.user, its.message, its.guild, its.channel) == ("mine\nmine too", user, id, GUILD, CHAN)


def test_the_front_asks_what_the_member_profile_asks(world, monkeypatch):
    applied(world)
    result, told = dispatch(world, message("look at @url:http://x"), monkeypatch=monkeypatch)
    assert result["action"] == "skip" and told == [hooks.HOST_CONTENT_REFUSED]
    assert dispatch(world, message("/new"), monkeypatch=monkeypatch)[0] is None            # a command keeps its words
    for word in ("/btw what", "/bg do", "/background do", "/anything"):                    # one that may ask a model
        assert dispatch(world, message(word), monkeypatch=monkeypatch)[0]["action"] == "skip"
    world.write("members", {"model": {"default": "m"}})                                   # fails its check now
    assert dispatch(world, message("hello"), monkeypatch=monkeypatch)[0]["action"] == "skip"


def test_attachments_come_off_the_message_and_the_mark_says_what_they_were(world, monkeypatch):
    """Hermes would have a model describe them in the gateway."""
    applied(world)
    event = message("look")
    event.media_urls, event.media_types, event.media_filenames = ["/c/a.png", "/c/b.ogg"], ["image/png", "audio/ogg"], ["a"]
    event.media_text_inlined, event.media_of_a_later_hermes = [False, False], [1, 2]
    result, _ = dispatch(world, event, monkeypatch=monkeypatch)
    text, marks = mark.take(result["text"], profiles.load(world.root).keys["members"])
    assert text == "look" and [(f.name, f.kind, f.place) for f in marks[0].files] == [("a", "image/png", ""), ("", "audio/ogg", "")]
    assert [there for name, there in vars(event).items() if name.startswith("media_")] == [[]] * 5
    settle(world, None)
    event = message("look", profile="members")
    event.media_urls = ["/c/a.png"]
    assert dispatch(world, event, monkeypatch=monkeypatch)[0] is None and event.media_urls == ["/c/a.png"]


def test_the_member_profile_itself_answers_nobody_while_it_is_switched_on(world, monkeypatch):
    applied(world)
    result, told = dispatch(world, message(profile="members"), monkeypatch=monkeypatch)
    assert result["action"] == "skip" and told == [hooks.TURN_REFUSED]


def test_after_switching_off_the_front_says_so_until_the_gateway_restarts(world, monkeypatch):
    applied(world)
    settle(world, None)
    result, told = dispatch(world, message(), monkeypatch=monkeypatch)
    assert result["action"] == "skip" and told == [hooks.TURN_REFUSED]


@pytest.mark.parametrize("profile, platform, ended", [
    ("members-front", "discord", True), ("members-front", "cron", True), ("members-front", "", True),
    ("members", "discord", True), ("members", "cli", False), ("default", "discord", False)])
@pytest.mark.parametrize("actor", [ANN, OP, ""])
def test_no_turn_runs_in_the_gateway(world, profile, platform, ended, actor):
    applied(world)
    where = Instance("ctx_discord_policy", profile, world.home(profile), world.root)
    world.env_session.update({"HERMES_SESSION_PLATFORM": platform, "HERMES_SESSION_SCOPE_ID": GUILD,
                              "HERMES_SESSION_CHAT_ID": CHAN, "HERMES_SESSION_ACTOR_ID": actor or OP})
    if not actor:
        world.env_session.pop("HERMES_SESSION_ACTOR_ID")
    begun = hooks.make_pre_llm_call(where)(platform=platform, user_message="hi", turn_id="t")
    tool = hooks.make_pre_tool_call(where)(tool_name="policy_channel_history", args={}, turn_id="t")
    said = hooks.make_transform_llm_output(where)(response_text="an answer", platform=platform, turn_id="t")
    if ended:
        assert begun == {"action": "block", "message": hooks.TURN_REFUSED}
        assert tool["message"] == hooks.BLOCK_ELSEWHERE and said == hooks.TURN_REFUSED
    else:
        assert (tool or {}).get("message") != hooks.BLOCK_ELSEWHERE


@pytest.mark.parametrize("profile, platform, ended", [
    ("members-front", "discord", True), ("members-front", "cron", True), ("members", "discord", True),
    ("members", "cli", False), ("other", "discord", False), ("default", "discord", False)])
def test_no_turn_of_a_members_runs_in_the_gateway_where_nobody_can_read_whose_it_is(world, profile, platform, ended):
    """The default profile's ``config.yaml`` and the plugin's record of fronts, both broken. Hermes goes on with a turn whose
    ``pre_llm_call`` raises."""
    applied(world)
    where = Instance("ctx_discord_policy", profile, world.home(profile), world.root)
    (world.root / "config.yaml").write_text("a: [1\n b: {", encoding="utf-8")
    profiles.path(world.root).write_text("{broken", encoding="utf-8")
    world.env_session.update({"HERMES_SESSION_PLATFORM": platform, "HERMES_SESSION_SCOPE_ID": GUILD,
                              "HERMES_SESSION_CHAT_ID": CHAN, "HERMES_SESSION_ACTOR_ID": ANN})
    with pytest.raises(profiles.RecordError):
        profiles.chosen(world.root)
    begun = hooks.make_pre_llm_call(where)(platform=platform, user_message="hi", turn_id="t")
    if ended:
        assert begun == {"action": "block", "message": hooks.TURN_REFUSED}
        assert hooks.make_pre_tool_call(where)(tool_name="terminal", args={}, turn_id="t")["message"] == hooks.BLOCK_ELSEWHERE
    elif profile == "other":                            # on a server it ends all the same: nobody can say who is an operator
        world.env_session.pop("HERMES_SESSION_SCOPE_ID")
        assert hooks.make_pre_llm_call(where)(platform=platform, user_message="hi", turn_id="t") is None
    assert hooks.elsewhere(where, SimpleNamespace(is_discord=platform == "discord")) is ended


def test_a_front_that_was_switched_off_still_runs_nothing(world):
    applied(world)
    settle(world, None)
    where = Instance("ctx_discord_policy", "members-front", world.home("members-front"), world.root)
    world.env_session["HERMES_SESSION_PLATFORM"] = "discord"
    assert hooks.make_pre_llm_call(where)(platform="discord")["action"] == "block"


# ── what the second Hermes is made of ────────────────────────────────────────────────────────────────

def test_the_second_hermes_gets_the_model_and_no_key_in_a_file(world):
    folder = world.home("members")
    (folder / ".env").write_text("OPENROUTER_API_KEY=sk-env\n", encoding="utf-8")
    (folder / "SOUL.md").write_text("You are kind.\n", encoding="utf-8")
    written = dict(world.read("members"), model={"default": "m", "provider": "custom", "api_key": "sk-file",
                                                 "base_url": "http://h/v1", "max_tokens": 5},
                   custom_providers=[{"name": "x", "key_env": "NAME", "api_key": "${OPENROUTER_API_KEY}",
                                      "extra_headers": {"X-Any": "sk-header", "Authorization": "Bearer ${OPENROUTER_API_KEY}"}},
                                     {"name": "y", "base_url": "https://me:sk-address@h/v1"}],
                   discord={"allow_from": ["1"]}, mcp_servers={"x": {}})
    world.write("members", written)
    made = home.make(folder)
    ours = json.loads(made["files"]["config.yaml"])
    assert not any(s in json.dumps(made["files"]) for s in ("sk-env", "sk-file", "sk-header", "sk-address"))
    first, second = ours["custom_providers"]
    assert made["env"][first["extra_headers"]["Authorization"][2:-1]] == "Bearer sk-env"
    assert made["env"][second["base_url"][2:-1]] == "https://me:sk-address@h/v1" and ours["model"]["base_url"] == "http://h/v1"
    named = {ours["model"]["api_key"][2:-1], ours["custom_providers"][0]["extra_headers"]["X-Any"][2:-1]}
    assert {made["env"][name] for name in named} == {"sk-file", "sk-header"} and made["env"]["OPENROUTER_API_KEY"] == "sk-env"
    assert ours["model"]["max_tokens"] == 5 and ours["custom_providers"][0]["key_env"] == "NAME"
    assert ours["custom_providers"][0]["api_key"] == "${OPENROUTER_API_KEY}"
    assert "discord" not in ours and "mcp_servers" not in ours and ours["plugins"] == {
        "enabled": ["ctx_discord_policy_history"], "auto_apply": False, "stream_reasoning_deltas": True}
    assert ours["platform_toolsets"] == {"api_server": ["ctx_discord_policy", "no_mcp"]} and made["files"]["SOUL.md"] == "You are kind.\n"
    assert ours["auxiliary"]["title_generation"]["enabled"] is False and ours["curator"]["enabled"] is False
    assert ours["kanban"]["dispatch_in_gateway"] is False and ours["memory"]["memory_enabled"] is False


def test_the_administrators_settings_count_and_references_stay_references(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(hermes_api, "managed_env_values", dict)
    seen = []

    def effective(document):
        seen.append(json.dumps(document))
        return {**document, "model": {**document["model"], "default": "the administrator's"}}
    monkeypatch.setattr(hermes_api, "effective_config", effective)
    world.write("members", {"model": {"default": "m", "api_key": "${A_KEY}"}})
    ours = json.loads(home.make(world.home("members"))["files"]["config.yaml"])
    assert ours["model"] == {"default": "the administrator's", "api_key": "${A_KEY}"} and "${" not in seen[0]


def test_a_login_cannot_be_taken_along(world):
    (world.home("members") / "auth.json").write_text(json.dumps({"providers": {"nous": {"token": "t"}}}), encoding="utf-8")
    assert "auth.json" in home.make(world.home("members"))["why"]
    (world.home("members") / "auth.json").write_text(json.dumps({"version": 1, "providers": {}}), encoding="utf-8")
    assert "files" in home.make(world.home("members"))


def test_a_profile_that_fails_its_check_gives_nothing_out(world):
    assert "files" in manage.second_homes(["members"], world.root)[0]
    world.write("members", {"model": {"default": "m"}})
    assert set(manage.second_homes(["members", "none"], world.root)[0]) == {"why"}


# ── the relay ────────────────────────────────────────────────────────────────────────────────────────

@pytest.fixture
def running(world, monkeypatch):
    """The relay at its port, its broker stood in for."""
    applied(world)
    broker = FakeBroker()
    monkeypatch.setattr(relay.Hold, "keep", lambda self, asked=None: {"members": "member-key"} if broker.up else {})
    monkeypatch.setattr(relay.Hold, "close", lambda self: None)
    monkeypatch.setattr(relay.Hold, "broker", SimpleNamespace(port=broker.port), raising=False)
    monkeypatch.setattr(relay.Hold, "__init__", lambda self, root: None)
    here = relay.start(world.root)
    assert here.up(10)
    record = profiles.load(world.root)
    yield SimpleNamespace(world=world, broker=broker, key=record.keys["members"], url=profiles.url(record), relay=here)
    relay.stop(world.root)
    here.thread.join(10)
    broker.close()


def said(running, text, session="s1", key=None):
    return post(running.url, key or running.key, session, text)


def test_a_turn_goes_through_with_the_guidance_and_without_the_mark(running):
    running.world.facts["m1"] = {"quotes_member": "[Quoted: the plan]"}
    assert said(running, marked("hello", key=running.key)) == "heard: hello"
    asked = running.broker.asked[-1]
    assert asked["session"] == "s1" and asked["key"] == "member-key"
    assert "Speak like a pirate." in asked["system"] and "[Quoted: the plan]" in asked["system"]
    assert "what Hermes says about the chat" not in asked["system"]
    assert "Tools available: policy_channel_history: up to 100 recent messages of this channel" in asked["system"]


def test_two_quick_messages_of_one_session_are_each_their_own(running):
    running.world.facts.update(m1={"quotes_member": "[one]"}, m2={"quotes_member": "[two]"})
    assert said(running, marked("same", id="m1", key=running.key)) == said(running, marked("same", id="m2", key=running.key))
    assert "[one]" in running.broker.asked[0]["system"] and "[two]" not in running.broker.asked[0]["system"]
    assert "[two]" in running.broker.asked[1]["system"] and "[one]" not in running.broker.asked[1]["system"]


def test_two_members_in_one_thread_with_the_same_text(running):
    """Whose message it is decides who may be pinged and what is quoted, and a dropped message between them shifts nothing."""
    running.world.facts.update(a={"quotes_member": "[for Ann]"}, b={"quotes_member": "[for Ben]"})
    running.broker.answer = f"<@{ANN}> <@{BEN}>"
    dropped = marked("yes", user=OP, id="never sent", key=running.key)
    first = said(running, "[Ann] " + marked("yes", id="a", key=running.key))
    second = said(running, "[Ben] " + marked("yes", user=BEN, id="b", key=running.key))
    assert f"<@{ANN}>" in first and f"<@{BEN}>" not in first
    assert f"<@{BEN}>" in second and f"<@{ANN}>" not in second
    assert "[for Ben]" in running.broker.asked[1]["system"] and "[for Ann]" not in running.broker.asked[1]["system"]
    assert dropped and "never sent" not in json.dumps(running.broker.asked)


def test_messages_hermes_joined_name_nobody(running):
    running.world.facts.update(a={"quotes_member": "[for Ann]"}, b={"quotes_member": "[for Ben]"})
    running.broker.answer = f"<@{ANN}> <@{BEN}>"
    joined = f"[Ann] {marked('x', id='a', key=running.key)}\n[Ben] {marked('y', user=BEN, id='b', key=running.key)}"
    answer = said(running, joined)
    system = running.broker.asked[-1]["system"]
    assert "Speak like a pirate." in system and "[for" not in system and "<@" not in answer.replace("<@\u200b", "")


def test_one_input_of_several_people_names_nobody(running):
    running.world.facts.update({"": {"quotes_member": "[for nobody]"}})
    running.broker.answer = f"<@{ANN}> <@{BEN}>"
    answer = said(running, "[Ann] " + marked("mine\nmine too", user="", id="", key=running.key))
    system = running.broker.asked[-1]["system"]
    assert "Speak like a pirate." in system and "[for" not in system and "<@" not in answer.replace("<@\u200b", "")


def test_a_message_that_passed_the_front_twice_is_one(running):
    """Hermes asks the front again about a message it put back into its queue."""
    running.world.facts.update(m1={"quotes_member": "[for Ann]"})
    running.broker.answer = f"<@{ANN}>"
    assert f"<@{ANN}>" in said(running, marked(marked("hello", key=running.key), key=running.key))
    assert "[for Ann]" in running.broker.asked[-1]["system"] and "dsp." not in json.dumps(running.broker.asked)


@pytest.mark.parametrize("how", ["no mark", "a mark twice", "another profile's", "no session", "two channels"])
def test_a_turn_that_passed_no_front_gets_no_answer(running, how):
    text, session = "hello", "s1"
    if how == "a mark twice":
        text = marked("hello", key=running.key)
        assert said(running, text) == "heard: hello"
    elif how == "another profile's":
        text = marked("hello", key="x" * 64)
    elif how == "no session":
        text, session = marked("hello", key=running.key), ""
    elif how == "two channels":
        text = marked("a", key=running.key) + marked("b", key=running.key, id="m2", channel="9")
    before = len(running.broker.asked)
    assert said(running, text, session) == hooks.TURN_REFUSED and len(running.broker.asked) == before


@pytest.mark.parametrize("what", ["the server is paused", "the profile fails", "the front changed", "the broker is away",
                                  "the broker breaks off", "a reference came in", "switched off"])
def test_what_changed_since_the_message_came_in_counts(running, what):
    text = "hello"
    if what == "the server is paused":
        ops.set_state(manage.store(running.world.root), BOT, GUILD, "paused", by="cli")
    elif what == "the profile fails":
        running.world.write("members", {"model": {"default": "m"}})
    elif what == "the front changed":
        (running.world.home("members-front") / ".env").unlink()
    elif what == "the broker is away":
        running.broker.up = False
    elif what == "the broker breaks off":
        running.broker.breaks = True
    elif what == "a reference came in":
        text = "a voice said @url:http://x"
    else:
        settle(running.world, None)
    expected = hooks.HOST_CONTENT_REFUSED if what == "a reference came in" else hooks.TURN_REFUSED
    assert said(running, marked(text, key=running.key)) == expected


def test_a_wrong_key_reaches_nobody(running):
    assert said(running, marked("hello", key=running.key), key="wrong") == hooks.TURN_REFUSED
    assert running.broker.asked == []


def test_what_comes_with_a_wrong_key_is_not_read(running):
    with socket.create_connection(("127.0.0.1", running.relay.port), timeout=30) as sock:
        sock.sendall(b"POST /v1/chat/completions HTTP/1.1\r\nHost: h\r\nAuthorization: Bearer x\r\n"
                     b"Content-Length: 600000000\r\n\r\nabc")
        assert hooks.TURN_REFUSED.encode() in sock.recv(65536) + sock.recv(65536)


def test_only_our_relay_can_say_that_it_is_there(running):
    root = running.world.root
    assert asyncio.run(relay.ready("members", root)) is True
    running.broker.up = False
    assert asyncio.run(relay.ready("members", root)) is False
    running.broker.up = True
    assert asyncio.run(relay.ready("other", root)) is False
    relay.stop(root)
    running.relay.thread.join(10)
    assert asyncio.run(relay.ready("members", root)) is False
    impostor = FakeBroker(port=profiles.load(root).port, ready=True)
    try:
        assert asyncio.run(relay.ready("members", root)) is False
    finally:
        impostor.close()


def test_the_port_is_given_back_and_opened_once(running):
    assert relay.start(running.world.root) is running.relay
    relay.stop(running.world.root)
    running.relay.thread.join(10)
    with socket.socket() as sock:
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        sock.bind(("127.0.0.1", running.relay.port))


# ── loaded before a message comes ────────────────────────────────────────────────────────────────────

@pytest.fixture
def loads(world, monkeypatch):
    """Which homes' plugins were loaded, and whether the files were there and the relay listened by then."""
    done = []

    def load(folder):
        listening = any(here.thread.is_alive() for here in relay._RELAYS.values())
        done.append((folder.name, (folder / "config.yaml").exists() and (folder / ".env").exists(), listening))
        return True

    monkeypatch.setattr(hermes_api, "load_plugins", load)
    monkeypatch.setattr(relay.Hold, "keep", lambda self, asked=None: {})
    return done


def test_when_the_gateway_starts_the_fronts_plugins_are_loaded_before_the_relay(world, loads):
    applied(world)
    relay.start(world.root)
    assert loads == [("members-front", True, False)]


def test_a_front_that_is_gone_as_a_whole_is_not_loaded(world, loads):
    applied(world)
    shutil.rmtree(world.home("members-front"))
    front.load(world.root)
    assert loads == []


@pytest.mark.parametrize("why", ["cannot be written", "its marker is gone too"])
def test_a_front_that_is_open_is_told_to_the_operators_once(world, loads, monkeypatch, why):
    """No files, no plugin, and nothing the gateway can do: Hermes would run its members' turns by itself."""
    applied(world)
    told: list[str] = []
    withdraw.set_messenger(world.root, told.append)
    there = {"loaded": False}
    monkeypatch.setattr(hermes_api, "load_plugins", lambda folder: there["loaded"])
    folder = world.home("members-front")
    (folder / ".env").unlink()
    write = front.write

    def refused(profile, root):
        raise OSError("read-only")

    monkeypatch.setattr(front, "write", refused)
    front.mend(world.root)
    assert told == []                                   # one of the two still leads to the relay
    (folder / "config.yaml").unlink()
    if why != "cannot be written":
        (folder / front.MARKER).unlink()
        monkeypatch.setattr(front, "write", write)
    front.mend(world.root)
    front.mend(world.root)
    assert len(told) == 1 and "Stop the gateway" in told[0] and str(folder) in told[0] and "tools" in told[0]
    there["loaded"] = True
    front.mend(world.root)
    there["loaded"] = False
    front.mend(world.root)
    assert len(told) == 2                               # it was closed in between
    withdraw.set_messenger(world.root, None)


def test_when_the_bot_connects_the_front_is_whole_and_its_plugins_are_loaded_first(world, loads):
    applied(world)
    for name in ("config.yaml", ".env"):
        (world.home("members-front") / name).unlink()
    here = relay.start(world.root)
    assert set(loads) == {("members-front", True, False)}               # whole, and before the relay
    del loads[:]
    for name in ("config.yaml", ".env"):
        (world.home("members-front") / name).unlink()
    assert relay.start(world.root) is here and set(loads) == {("members-front", True, True)}       # it connects again


def test_a_front_that_was_written_again_is_loaded_again(world, loads):
    """Hermes may have looked for its plugins while the files were gone, and found none."""
    applied(world)
    front.mend(world.root)
    assert loads == []
    (world.home("members-front") / "config.yaml").unlink()
    front.mend(world.root)
    assert loads == [("members-front", True, False)]


def test_a_front_that_does_not_load_is_said_and_keeps_no_other_waiting(world, loads, monkeypatch, caplog):
    applied(world)
    world.make_profile("other", member_profile_config())
    settle(world, "members, other")
    front.write("other", world.root)
    load = hermes_api.load_plugins

    def broken(folder):
        load(folder)
        if folder.name == "members-front":
            raise RuntimeError("another plugin")
        return False

    monkeypatch.setattr(hermes_api, "load_plugins", broken)
    front.load(world.root)
    assert [name for name, *_ in loads] == ["members-front", "other-front"]
    assert "loading the plugins of" in caplog.text and "members of profile 'other' get no answers" in caplog.text


def test_switched_off_nobodys_plugins_are_loaded(world, loads):
    applied(world)
    settle(world, None)
    assert relay.start(world.root) is None and loads == []


# ── what the broker is told to serve ─────────────────────────────────────────────────────────────────

def test_the_broker_is_started_once_and_again_when_the_profile_changes(world, monkeypatch):
    from dsp.broker import launch
    from dsp.broker import second_hermes

    applied(world)
    done = []

    class Broker:
        def __init__(self, **what):
            self.port, self.up = 7, False
            done.append(("made", [m.name for m in what["members"]], what["settings"]))

        def start(self):
            if not self.up:
                done.append("start")
            self.up = True

        def running(self):
            return self.up

        def change(self, **what):
            done.append(("change", what["members"][0].files["config.yaml"].count("another")))

        def stop(self):
            self.up = False

        def close(self):
            done.append("close")

    monkeypatch.setattr(launch, "Broker", Broker)
    monkeypatch.setattr(second_hermes, "foreign_keys", lambda code: "")
    settle(world, "members", member_nice=7, member_check_seconds=60)
    hold = relay.Hold(world.root)
    keys = hold.keep()
    assert hold.keep("members") == keys and set(keys) == {"members"} and keys["members"] != profiles.load(world.root).keys["members"]
    assert done == [("made", ["members"], {"member_nice": 7}), "start"]
    world.write("members", dict(world.read("members"), model={"default": "another"}))
    assert hold.keep("members") == keys and done[2:] == [("change", 1), "start"]
    good = world.read("members")
    world.write("members", {"model": {"default": "m"}})         # fails its check: no answers, and nobody else's end
    assert hold.keep("members") == {} and hold.keep("other") == {} and len(done) == 4
    world.write("members", good)
    assert hold.keep("members") == keys and len(done) == 4
    hold.close()
    assert hold.keep("members") == {} and done[-1] == "close"
    monkeypatch.setattr(second_hermes, "foreign_keys", lambda code: "/code/of/it/.env")
    assert relay.Hold(world.root).keep() == {} and "/code/of/it/.env" in "\n".join(needs.lines(world.root, None))


def test_a_held_profile_is_told_to_the_operators_once(world, monkeypatch):
    applied(world)
    told: list[str] = []
    withdraw.set_messenger(world.root, told.append)
    states = [{"state": "up", "since": "1"}, held := {"state": "held", "since": "2", "why": "9 GB @everyone", "folder": "/f"},
              held, {"state": "up", "since": "3"}, dict(held, since="4")]
    here = relay.Relay(world.root)
    here.hold.broker = SimpleNamespace(status=lambda: {"members": {"members": states[0]}})
    counts = []
    for _ in range(len(states)):
        here._tell_held()
        counts.append(len(told))
        states.append(states.pop(0))
    assert counts == [0, 1, 1, 1, 2] and "held since 2" in told[0] and "@everyone" not in told[0]
    settle(world, "members", notify_operators=False)
    here._told.clear()
    states[0] = held
    here._tell_held()
    assert len(told) == 2
    withdraw.set_messenger(world.root, None)


def _taken_from_the_broker():
    """(file, module, name) of every import from ``dsp.broker`` in the plugin's code outside of it, those inside of
    functions too: one that is gone would be noticed by whoever calls the function, and by nobody before."""
    for file in sorted((PLUGIN / "dsp").rglob("*.py")):
        here = file.relative_to(PLUGIN).with_suffix("").parts
        if here[:2] == ("dsp", "broker"):
            continue
        for node in ast.walk(ast.parse(file.read_text(encoding="utf-8"))):
            if isinstance(node, ast.ImportFrom):
                above = here[:len(here) - node.level] if node.level else ()
                module = ".".join([*above, *(node.module or "").split(".")]).strip(".")
                for alias in node.names:
                    if f"{module}.{alias.name}".startswith("dsp.broker"):
                        yield file.name, module, alias.name
            elif isinstance(node, ast.Import):
                for alias in node.names:
                    if alias.name.startswith("dsp.broker"):
                        yield file.name, alias.name, ""


def test_what_the_plugin_takes_from_the_broker_is_there():
    taken = list(_taken_from_the_broker())
    assert {(file, name) for file, _, name in taken} >= {("needs.py", "processes_left"), ("relay.py", "Broker")}
    gone = [entry for entry in taken if entry[2] and not hasattr(importlib.import_module(entry[1]), entry[2])]
    assert gone == []


def test_the_broker_itself_takes_what_the_relay_gives_it(world, monkeypatch):
    """The real one, but for its process: that it can be made, changed, asked and closed with what :class:`relay.Hold`
    hands it."""
    from dsp.broker import launch

    applied(world)
    started = []
    monkeypatch.setattr(launch.Broker, "start", lambda self: started.append(self))
    settle(world, "members", member_disk_free_mb=200, member_new_folders=2)
    hold = relay.Hold(world.root)
    assert hold.keep() == {} and not hold.running()             # no process, so no key is given out
    orders = started[0]._orders
    assert orders["settings"] == {"member_disk_free_mb": 200, "member_new_folders": 2}
    assert orders["shut"] == [profiles.load(world.root).port]   # the relay's own
    assert [(m["name"], m["folder"], m["keep_out"]) for m in orders["members"]] == [
        ("members", str(profiles.member_folder(world.root, "members")), (str(world.root),))]
    assert set(orders["members"][0]["files"]) == {"config.yaml", *history.plugin_files()}
    settle(world, "members", member_disk_free_mb=300)
    hold.keep("members")
    assert started == [hold.broker] * 2 and hold.broker._orders["settings"] == {"member_disk_free_mb": 300}
    assert hold.broker._orders["shut"] == orders["shut"]
    record = json.loads(profiles.path(world.root).read_text(encoding="utf-8"))
    profiles.path(world.root).write_text(json.dumps(dict(record, port=record["port"] + 1)), encoding="utf-8")
    hold.keep("members")
    assert hold.broker._orders["shut"] == [record["port"] + 1]          # an apply made the record anew
    assert hold.broker.status() == {}
    hold.close()
    assert hold.broker is None


@pytest.mark.skipif(landlock_abi() < 4, reason="Landlock says nothing about ports before that, and the state says so")
@pytest.mark.parametrize("shut", [False, True])
def test_no_second_hermes_reaches_a_port_the_gateway_names(tmp_path, shut):
    """Asked from inside: a process the broker confined tries both. The relay counts no connections, and each takes the
    gateway a file: a second Hermes may have 2000 open."""
    from dsp.broker.launch import Broker
    from dsp.broker.second_hermes import Member

    tests = PLUGIN / "tests"
    with socket.create_server(("127.0.0.1", 0)) as here, socket.create_server(("127.0.0.1", 0)) as model:
        ports = [here.getsockname()[1], model.getsockname()[1]]
        broker = Broker(port=0, folder=tmp_path, settings={"member_start_seconds": 20, "member_end_seconds": 1}, members=[
            Member(name="a", folder=tmp_path / "a", key=KEY, path=str(tests / "fakes" / "second_hermes.py"),
                   code=(str(tests),))], shut=ports[:1] if shut else ())
        broker.start()
        try:
            post(f"http://127.0.0.1:{broker.port}", KEY, "s", f"DO {KNOCKS.replace('PORTS', json.dumps(ports))}")
            assert json.loads((tmp_path / "a" / "run" / "hermes" / "did").read_text()) == [errno.EACCES if shut else 0, 0]
        finally:
            broker.close(10)


KNOCKS = """
import json, socket

def knock(port):
    with socket.socket() as sock:
        return sock.connect_ex(("127.0.0.1", port))

print(json.dumps([knock(port) for port in PORTS]), flush=True)
"""


def test_the_manifest_lists_the_brokers_settings_as_it_reads_them():
    import yaml

    from dsp.broker.settings import LEAST, Settings

    schema = yaml.safe_load((PLUGIN / "plugin.yaml").read_text(encoding="utf-8"))["config_schema"]
    listed = {name: entry for name, entry in schema.items() if name in Settings.__dataclass_fields__}
    assert {name: entry["default"] for name, entry in listed.items()} == {
        name: getattr(Settings(), name) for name in listed}
    others = {name for name in schema if name.startswith("member_")} - set(listed)
    assert others == {"member_second_hermes", "member_check_seconds", "member_check_megabytes", "member_search",
                      "member_profile_keys"}                    # a name the broker does not know would do nothing
    assert set(listed) >= {"member_new_folders", "member_lives_before_new_folder", "member_disk_free_mb",
                           "member_disk_free_files", "member_processes", "member_folder_mb"}
    for name, entry in listed.items():
        told = re.search(r"[Aa]t least (\d+)\.", entry["description"])
        assert told is None or int(told[1]) == LEAST[name], name


# ── what the operator is told ────────────────────────────────────────────────────────────────────────

def test_status_names_what_is_held_and_too_little_room(world, monkeypatch):
    from dsp.broker import second_hermes

    applied(world)
    assert "no second Hermes in the running gateway" in "\n".join(needs.lines(world.root, world.pid))
    assert "no second Hermes (no running gateway is known)" in "\n".join(needs.lines(world.root, None))
    folder = profiles.broker_folder(world.root)
    folder.mkdir(parents=True)
    (folder / "broker.json").write_text(json.dumps({"pid": os.getpid(), "gateway_pid": world.pid, "members": {"members": {
        "state": "held", "why": "the folder has \n@everyone in it", "since": "2026-12-24", "folder": "/f/run", "starts": 3,
        "confined": True, "set_aside": [{"folder": "/f/set-aside/1", "since": "s", "why": "w"}]}}}), encoding="utf-8")
    lines = "\n".join(needs.lines(world.root, world.pid))
    assert "members: held since 2026-12-24: the folder has  @\u200beveryone in it" in lines
    assert "look at /f/run" in lines and "/f/set-aside/1" in lines
    assert "no second Hermes in" in "\n".join(needs.lines(world.root, world.pid + 1))     # what an earlier gateway left
    monkeypatch.setattr(second_hermes, "processes_left", lambda: 200.0)
    assert "member_processes" in "\n".join(needs.notes(world.root))
    settle(world, "Members, nobody")
    lines = "\n".join(needs.lines(world.root, world.pid))
    assert "no effect: 'Members'" in lines and "no effect: 'nobody'" in lines
    settle(world, None)
    assert needs.lines(world.root, world.pid) == []


def test_status_says_where_the_disk_cannot_be_told(world, monkeypatch):
    """As its keeper said it. Nothing is weighed or asked for that, and nothing is there without a second Hermes."""
    from dsp.broker import keeper, second_hermes

    applied(world)
    for name in ("weigh", "only_as_written"):
        monkeypatch.setattr(keeper, name, lambda *_: pytest.fail("status looks at no folder"))
    folder = profiles.broker_folder(world.root)
    folder.mkdir(parents=True)
    said = {}
    for limits in ({"not_told": "/f/run"}, {"first_out_of_memory": True}, None):
        (folder / "broker.json").write_text(json.dumps({"pid": os.getpid(), "gateway_pid": world.pid, "members": {"members": {
            "state": "up", "folder": "/f/run", "starts": 1, "confined": True, "limits": limits}}}), encoding="utf-8")
        said[str(limits)] = needs.lines(world.root, world.pid)
    told, *others = said.values()
    assert told[-1] == f"    {second_hermes.NOT_TOLD}" and others == [told[:-1]] * 2
    settle(world, None)
    assert needs.lines(world.root, world.pid) == []


def test_what_helps_is_told_whole(world):
    """It is the last sentence of a reason."""
    reason = ("its folder has grown too large: 5120 MB, and it may have 4096. No other one is begun beside it: that is not "
              "allowed. What helps: " + "make room in it, or raise member_folder_mb. " * 9 + "Then it goes on by itself.")
    applied(world)
    folder = profiles.broker_folder(world.root)
    folder.mkdir(parents=True)
    held = {"state": "held", "why": reason, "since": "2026-12-25", "folder": "/f/run"}
    (folder / "broker.json").write_text(json.dumps({"pid": os.getpid(), "gateway_pid": world.pid,
                                                    "members": {"members": held}}), encoding="utf-8")
    assert len(reason) > 500 and reason in "\n".join(needs.lines(world.root, world.pid))
    assert reason in needs.held_notice("members", held)


@pytest.mark.parametrize("why, kept", [("One is so. " * 400, "One is so. ... (there is more: see status)). It goes on"),
                                       ("x" * 4000, "(... (there is more: see status)). It goes on"),
                                       ("@everyone; " * 400, "@\u200beveryone; ... (there is more: see status)). It goes on")])
def test_a_reason_too_long_for_discord_ends_with_a_sentence(why, kept):
    notice = needs.held_notice("members", {"why": why, "since": "2026-12-25", "folder": "/f/run"})
    assert kept in notice and notice.endswith('"No conversation is removed".') and "/f/run" in notice
    assert len(notice) <= withdraw.NOTICE_LIMIT and (why[0] == "x" or len(notice) > withdraw.NOTICE_LIMIT - 60)


def test_the_note_about_the_disk_names_what_the_broker_reckons_with(world, monkeypatch):
    free = {"MB": 0}
    monkeypatch.setattr(needs.shutil, "disk_usage", lambda folder: SimpleNamespace(free=free["MB"] << 20))
    for written, least in (({}, 118), ({"member_disk_free_mb": 200}, 200)):
        settle(world, "members", **written)
        free["MB"] = 3 * least
        assert not any("MB are free" in note for note in needs.notes(world.root))
        free["MB"] -= 1
        note, = (note for note in needs.notes(world.root) if "MB are free" in note)
        assert f"needs {2 * least}, and {least} are kept" in note and "member_disk_free_mb" in note
    (profiles.member_folder(world.root, "members") / "run").mkdir(parents=True)
    assert not any("MB are free" in note for note in needs.notes(world.root))        # not its first start


def test_check_profile_says_whether_the_second_hermes_is_ready(world, capsys):
    parser = argparse.ArgumentParser()
    cli.setup(parser)

    def asked(name="members"):
        return cli.handler(parser.parse_args(["check-profile", name])), capsys.readouterr().out

    code, out = asked()
    assert code == 1 and "members: passes" in out and "not ready" in out and "has not been set up" in out
    applied(world)
    assert asked()[0] == 0 and ": ready" in asked("members-front")[1]
    (world.home("members") / "auth.json").write_text(json.dumps({"providers": {"nous": {"token": "t"}}}), encoding="utf-8")
    code, out = asked()
    assert code == 1 and "auth.json" in out
    settle(world, None)
    assert "second Hermes" not in asked()[1]
