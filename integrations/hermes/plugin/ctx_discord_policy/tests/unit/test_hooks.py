"""The plugin's hooks: a second line next to Hermes' configuration (``dsp.policy.hooks``).

Session identity comes from Hermes' session variables (stubbed here); the store and the ledger are real files
in a temporary default home (``tests/fakes/managed_world.py``). The same hooks run on real Hermes in
``tests/contract/test_with_plugin.py``.
"""

from __future__ import annotations

import asyncio
import contextlib
import os
import sys
import types
from types import SimpleNamespace

import pytest
from fakes.managed_world import World, member_profile_config

from dsp import config, hermes_api, manage
from dsp.instance import Instance
from dsp.policy import hooks
from dsp.store import ops

OP, MEMBER = "100000000000000001", "100000000000000002"
GUILD, OTHER_GUILD, BOT = "200000000000000001", "200000000000000002", "300000000000000001"
CHAN, MSG = "400000000000000001", "500000000000000001"


@pytest.fixture
def world(tmp_path, monkeypatch):
    w = World(root=tmp_path / "root")
    w.root.mkdir()
    w.write("default", {"plugins": {"entries": {"ctx_discord_policy": {"settings": {"operators": [OP]}}}}})
    w.make_profile("members", member_profile_config())
    w.make_profile("owner", {"model": {"default": "m"}})
    w.install(monkeypatch, hermes_api)
    monkeypatch.setattr(config, "_reader", None)
    hooks.checker.forget()
    hooks._DECLINED.clear()
    env: dict[str, str] = {}
    monkeypatch.setattr(hermes_api, "session_env", lambda name: env.get(name, ""))
    w.env_session = env
    tools = types.ModuleType("dsp.tools")
    tools.HISTORY_TOOL = "policy_channel_history"
    tools.allowed = lambda name, args: name == "policy_channel_history"
    monkeypatch.setitem(sys.modules, "dsp.tools", tools)
    facts = types.ModuleType("dsp.turn.facts")
    facts.read = lambda root, message_id, wait=0.0: w.facts.get(message_id)
    monkeypatch.setitem(sys.modules, "dsp.turn.facts", facts)
    import dsp.turn as turn_pkg
    monkeypatch.setattr(turn_pkg, "facts", facts, raising=False)
    w.facts = {}
    return w


def configure(world, state="active"):
    store = manage.store(world.root)
    ops.activate(store, BOT, GUILD, by="cli")
    ops.set_profiles(store, BOT, GUILD, members="members", by="cli")
    ops.set_general_profile(store, BOT, "members", by="cli")
    if state == "active":
        ops.finish(store, BOT, GUILD, by="cli")


def instance(world, profile="default"):
    home = world.root if profile == "default" else world.root / "profiles" / profile
    return Instance(plugin_id="ctx_discord_policy", profile=profile, home=home, root=world.root)


def turn(world, actor, guild=GUILD, message=MSG, platform="discord"):
    world.env_session.clear()
    world.env_session.update({"HERMES_SESSION_PLATFORM": platform, "HERMES_SESSION_SCOPE_ID": guild,
                              "HERMES_SESSION_CHAT_ID": CHAN, "HERMES_SESSION_MESSAGE_ID": message,
                              "HERMES_SESSION_ACTOR_ID": actor})


def dispatcher(inst):
    """The plugin's ``pre_gateway_dispatch`` callback, called the way the gateway awaits it (an ``async def``)."""
    gate = hooks.make_pre_gateway_dispatch(inst)

    def call(**kwargs):
        return asyncio.run(gate(**kwargs))

    return call


def event(user, profile=None, platform="discord", guild=None):
    return SimpleNamespace(internal=False, source=SimpleNamespace(platform=SimpleNamespace(value=platform),
                                                                  user_id=user, profile=profile, scope_id=guild,
                                                                  guild_id=guild))


# ── pre_gateway_dispatch (the bot's profile) ─────────────────────────────────────────────────────────

def test_nothing_is_dropped_while_the_plugin_manages_nothing(world):
    gate = dispatcher(instance(world))
    assert gate(event=event(MEMBER, None)) is None


def test_a_member_routed_to_the_default_profile_is_dropped(world):
    configure(world)
    gate = dispatcher(instance(world))
    result = gate(event=event(MEMBER, None))
    assert result and result["action"] == "skip"
    assert gate(event=event(MEMBER, "owner"))["action"] == "skip"


def test_a_member_routed_to_a_checked_member_profile_passes(world):
    configure(world)
    gate = dispatcher(instance(world))
    assert gate(event=event(MEMBER, "members")) is None


def test_an_operator_passes_wherever_routed(world):
    configure(world)
    gate = dispatcher(instance(world))
    assert gate(event=event(OP, None)) is None and gate(event=event(OP, "owner")) is None


def test_a_member_profile_that_fails_its_check_is_closed(world):
    configure(world)
    (world.root / "profiles" / "members" / "config.yaml").unlink()          # the gap: Hermes' default tools
    gate = dispatcher(instance(world))
    assert gate(event=event(MEMBER, "members"))["action"] == "skip"


def test_a_profile_the_policy_does_not_name_is_closed(world):
    configure(world)
    world.make_profile("elsewhere", member_profile_config())
    gate = dispatcher(instance(world))
    assert gate(event=event(MEMBER, "elsewhere"))["action"] == "skip"


def test_other_platforms_and_internal_events_pass(world):
    configure(world)
    gate = dispatcher(instance(world))
    assert gate(event=event(MEMBER, None, platform="telegram")) is None
    internal = event(MEMBER, None)
    internal.internal = True
    assert gate(event=internal) is None


def passing(monkeypatch, commands):
    """The member profile passes its check, which found ``commands`` (a function: asked anew for each message)."""
    from dsp.managed.restricted import ProfileCheck
    monkeypatch.setattr(hooks, "member_profile", lambda name, root, since, landed=None: hooks.checker.Answer(
        None, ProfileCheck(name), commands=commands() if callable(commands) else commands))


def test_a_failing_check_drops_the_message(world, monkeypatch):
    configure(world)
    monkeypatch.setattr(hooks, "member_profile", lambda *args: 1 / 0)
    gate = dispatcher(instance(world))
    assert gate(event=event(MEMBER, "members"))["action"] == "skip"


def test_the_ledger_alone_keeps_the_gate_closed(world):
    """A store that lost its servers (damaged, deleted) does not open the gate while the plugin's routes stay."""
    from dsp.managed import ledger
    data = ledger.empty()
    data["routes"] = {"ctx_discord_policy:catch-all": {"written_at": 1.0}}
    ledger.save(hermes_api.plugin_data_dir(world.root), data)
    gate = dispatcher(instance(world))
    assert gate(event=event(MEMBER, None))["action"] == "skip"


@pytest.mark.parametrize("state", ["pending", "paused", "unbound", "purged"])
def test_a_member_of_a_server_the_policy_does_not_let_in_is_dropped_even_into_the_member_profile(world, state):
    """The second line behind a pause or deactivation whose configuration write failed: Hermes may still admit
    and route the member; the store's state decides."""
    configure(world)
    store = manage.store(world.root)
    ops.activate(store, BOT, OTHER_GUILD, by="cli")
    ops.finish(store, BOT, OTHER_GUILD, by="cli")                      # a second server stays active
    if state == "purged":
        ops.purge_checked(store, BOT, GUILD, by="cli")
    else:
        ops.set_state(store, BOT, GUILD, state, by="cli")
    gate = dispatcher(instance(world))
    dropped = gate(event=event(MEMBER, "members", guild=GUILD))
    assert dropped and dropped["action"] == "skip" and state in dropped["reason"]
    assert gate(event=event(OP, None, guild=GUILD)) is None                 # operators pass
    assert gate(event=event(MEMBER, "members", guild=OTHER_GUILD)) is None  # the active server is untouched


def test_a_server_the_policy_never_knew_and_direct_messages_are_left_to_the_routes(world):
    configure(world)
    gate = dispatcher(instance(world))
    assert gate(event=event(MEMBER, "members", guild="200000000000000099")) is None
    assert gate(event=event(MEMBER, "members")) is None


def test_an_unreadable_policy_store_drops_a_members_message_in_a_server(world):
    configure(world)
    from dsp.managed import ledger
    data = ledger.empty()
    data["routes"] = {"ctx_discord_policy:catch-all": {"written_at": 1.0}}
    ledger.save(hermes_api.plugin_data_dir(world.root), data)
    manage.store_path(world.root).write_text("{damaged", encoding="utf-8")
    gate = dispatcher(instance(world))
    assert gate(event=event(MEMBER, "members", guild=GUILD))["action"] == "skip"
    assert gate(event=event(OP, None, guild=GUILD)) is None


def test_a_deactivation_whose_write_failed_keeps_the_gate_closed(world):
    """No configured server and no route in the ledger, but Hermes' configuration may still let members in
    (the ledger's ``let_in``): the plugin still manages, and the server's members are dropped."""
    from dsp.managed import ledger
    configure(world)
    ops.set_state(manage.store(world.root), BOT, GUILD, "unbound", by="cli")
    data = ledger.empty()
    data["let_in"] = [GUILD]
    ledger.save(hermes_api.plugin_data_dir(world.root), data)
    assert hooks.managing(world.root)
    gate = dispatcher(instance(world))
    assert gate(event=event(MEMBER, "members", guild=GUILD))["action"] == "skip"


# ── pre_llm_call ─────────────────────────────────────────────────────────────────────────────────────

def test_a_members_turn_in_an_operators_profile_is_ended(world):
    configure(world)
    turn(world, MEMBER)
    result = hooks.make_pre_llm_call(instance(world))(platform="discord")
    assert result == {"action": "block", "message": hooks.TURN_REFUSED}


def test_a_turn_without_a_sender_is_not_ended(world):
    configure(world)
    turn(world, "")
    result = hooks.make_pre_llm_call(instance(world))(platform="discord")
    assert result is None or "context" in result


def test_an_operator_turn_gets_the_operator_context(world):
    configure(world)
    turn(world, OP)
    result = hooks.make_pre_llm_call(instance(world))(platform="discord")
    assert "[Capability lane: operator]" in result["context"]


def test_a_member_turn_in_the_member_profile_gets_the_member_context_and_its_quotes(world):
    configure(world)
    world.facts[MSG] = {"ambient": False, "quotes_member": "[Quoted] > hello", "quotes_operator": "secret"}
    turn(world, MEMBER)
    result = hooks.make_pre_llm_call(instance(world, "members"))(platform="discord")
    assert "[Capability lane: member]" in result["context"] and "policy_channel_history" in result["context"]
    assert result["context"].endswith("[Quoted] > hello") and "secret" not in result["context"]


def test_an_unconfigured_server_gets_no_context(world):
    configure(world)
    turn(world, OP, guild=OTHER_GUILD)
    assert hooks.make_pre_llm_call(instance(world))(platform="discord") is None


# ── pre_tool_call ────────────────────────────────────────────────────────────────────────────────────

def test_a_member_profile_runs_only_the_plugins_tools(world):
    configure(world)
    turn(world, MEMBER)
    assert hooks.make_pre_llm_call(instance(world, "members"))(user_message="hi", turn_id="t1") is not None
    gate = hooks.make_pre_tool_call(instance(world, "members"))
    assert gate(tool_name="policy_channel_history", args={}, turn_id="t1") is None
    for tool in ("terminal", "read_file", "discord", "skill_manage", "memory"):
        assert gate(tool_name=tool, args={}, turn_id="t1")["message"] == hooks.BLOCK_MEMBER_TOOL


def test_an_operators_profile_runs_no_tool_for_a_member(world):
    configure(world)
    turn(world, MEMBER)
    gate = hooks.make_pre_tool_call(instance(world))
    assert gate(tool_name="terminal", args={})["action"] == "block"
    turn(world, OP)
    assert gate(tool_name="terminal", args={}) is None


def test_tool_calls_outside_discord_are_left_alone(world):
    configure(world)
    turn(world, MEMBER, platform="cli")
    assert hooks.make_pre_tool_call(instance(world))(tool_name="terminal", args={}) is None


def test_a_failing_tool_check_blocks(world, monkeypatch):
    configure(world)
    turn(world, MEMBER)
    monkeypatch.setattr(Instance, "is_member_profile", lambda self: 1 / 0)
    assert hooks.make_pre_tool_call(instance(world))(tool_name="terminal", args={})["action"] == "block"


BROKEN_POLICY = ["damaged", "empty", "a newer schema", "a folder", "a ledger that does not parse"]


def break_policy(world, how):
    path, ledger_path = manage.store_path(world.root), hermes_api.plugin_data_dir(world.root) / "managed.json"
    if how == "a folder":
        path.unlink()
        path.mkdir()
    elif how == "a ledger that does not parse":
        path.unlink()                                                           # the policy names no profile any more
        ledger_path.write_text("{damaged", encoding="utf-8")
    else:
        path.write_text({"damaged": "{damaged", "empty": "", "a newer schema": '{"schema": 99}'}[how], encoding="utf-8")


@pytest.mark.parametrize("how", BROKEN_POLICY)
@pytest.mark.parametrize("actor", [MEMBER, OP, ""], ids=["member", "operator", "nobody"])
def test_a_policy_that_cannot_be_read_is_one_traceback_in_the_log_for_each_call_of_a_hook(world, caplog, how, actor):
    """#738: the tool hook asked twice, each time with its traceback. The hook before the turn says two things, each once:
    that nobody knows what the profile is, and why it ended the turn. Red on 4.2.9: two for each tool call."""
    configure(world)
    break_policy(world, how)
    with contextlib.suppress(FileNotFoundError):
        os.utime(manage.store_path(world.root), (1_700_000_000, 1_700_000_000))   # not of this second: read once, then kept
    manage.store(world.root).read()                                               # says once that the file is damaged
    turn(world, actor)
    members = instance(world, "members")
    calls = {"pre_tool_call": lambda: hooks.make_pre_tool_call(members)(tool_name="terminal", args={}),
             "transform_llm_output": lambda: hooks.make_transform_llm_output(members)(response_text="x", platform="discord"),
             "pre_llm_call": lambda: hooks.make_pre_llm_call(members)(platform="discord", user_message="hello")}
    found = {}
    for name, call in calls.items():
        caplog.clear()
        call()
        found[name] = [record.getMessage() for record in caplog.records if record.exc_info]
    unread = "ctx_discord_policy: whether profile 'members' is a member profile cannot be read"
    ended = "ctx_discord_policy: checking a member's turn failed; the turn is ended"
    assert found["pre_tool_call"] == found["transform_llm_output"] == [unread], found
    assert found["pre_llm_call"] in ([unread], [unread, ended]), found


@pytest.mark.parametrize("how", BROKEN_POLICY)
def test_where_the_policy_cannot_be_read_no_profile_but_the_bots_streams(world, how):
    """Hermes asks once, when the profile's plugins load. A stream it does not hold has left before the filter ran, and a
    filter that fails then changes nothing. Red on 4.2.9: a profile whose Discord row was edited by hand, or whose
    ``config.yaml`` cannot be read either, was not held."""
    configure(world)
    row = world.make_profile("edited", member_profile_config(platform_toolsets={"discord": ["ctx_discord_policy"]}))
    broken = world.make_profile("broken", member_profile_config())
    (broken / "config.yaml").write_text("a: [", encoding="utf-8")
    assert row and hooks.holds_stream(instance(world, "edited")) is False          # the policy says: none for members
    break_policy(world, how)
    for profile in ("members", "edited", "broken", "owner"):
        assert hooks.holds_stream(instance(world, profile)) is True, profile
    assert hooks.holds_stream(instance(world)) is False                            # no member's turn runs there


@pytest.mark.parametrize("text", ["a: [", "\xff\xfe", "- a list", "\ufeff\ufeffa: 1"], ids=ascii)
def test_a_config_nobody_can_read_holds_the_stream_and_a_missing_one_does_not(world, text):
    """The same "cannot be read" as a "no", for the profile's own file (a profile the plugin prepared and no server names
    is told by its Discord row only). Red on 4.2.9."""
    configure(world)
    home = world.make_profile("other", {"model": {"default": "m"}})
    assert hooks.holds_stream(instance(world, "other")) is False
    (home / "config.yaml").write_bytes(text.encode("latin-1") if text.startswith("\xff") else text.encode("utf-8"))
    assert hooks.holds_stream(instance(world, "other")) is True
    (home / "config.yaml").write_text("# nothing yet\n", encoding="utf-8")
    assert hooks.holds_stream(instance(world, "other")) is False                   # read, and it says nothing
    (home / "config.yaml").unlink()
    assert hooks.holds_stream(instance(world, "other")) is False


@pytest.mark.parametrize("how", BROKEN_POLICY)
def test_where_the_policy_cannot_be_read_every_turn_but_an_operators_is_held_to_a_members_rules(world, how):
    """A turn Hermes let run past the time limit of ``pre_llm_call`` has no other check. Red before: a damaged store reads as
    an empty one, so no profile was a member profile, the answer went out as the model wrote it, and a turn without a
    sender got every tool. Not in the default profile, where no member's turn runs."""
    configure(world)
    break_policy(world, how)
    members, owner = instance(world, "members"), instance(world, "owner")
    assert members.is_member_profile() is None and instance(world).is_member_profile() is False
    says = {"response_text": "MEDIA:/srv/x.txt for @everyone", "platform": "discord"}
    for profile in (members, owner):                                            # nobody can say which of them is one
        for actor in (MEMBER, ""):
            turn(world, actor)
            for tool in ("terminal", "policy_channel_history"):
                assert hooks.make_pre_tool_call(profile)(tool_name=tool, args={})["action"] == "block"
            out = hooks.make_transform_llm_output(profile)(**says)
            assert out and "/srv" not in out and "@everyone" not in out
        turn(world, MEMBER)
        assert hooks.make_pre_llm_call(profile)(platform="discord", user_message="hello")["action"] == "block"
    for profile in (owner, instance(world)):                                    # an operator repairs it
        turn(world, OP)
        assert hooks.make_transform_llm_output(profile)(**says) is None
        assert hooks.make_pre_tool_call(profile)(tool_name="terminal", args={}) is None


# ── transform_llm_output ─────────────────────────────────────────────────────────────────────────────

def test_a_members_answer_loses_paths_directives_and_pings(world):
    configure(world)
    turn(world, MEMBER)
    out = hooks.make_transform_llm_output(instance(world, "members"))(
        response_text="MEDIA:/srv/x.txt for @everyone", platform="discord")
    assert out and "MEDIA:" not in out and "/srv" not in out and "@everyone" not in out


def test_an_operators_answer_is_left_alone(world):
    configure(world)
    turn(world, OP)
    assert hooks.make_transform_llm_output(instance(world))(response_text="MEDIA:/srv/x.txt",
                                                            platform="discord") is None


def test_registered_hook_names_match_the_manifest(world):
    import yaml
    from pathlib import Path

    manifest = yaml.safe_load((Path(__file__).resolve().parents[2] / "plugin.yaml").read_text(encoding="utf-8"))
    names = set(hooks.hook_names(instance(world, "members")))            # Hermes asks the routed profile's plugins
    assert names == set(manifest["provides_hooks"]) and manifest["provides_middleware"] == ["llm_request"]
    owner, default = (set(hooks.hook_names(instance(world, *profile))) for profile in (("owner",), ()))
    assert names - owner == {"on_stream_end"} and owner - default == {"pre_api_request", "post_api_request"}   # those turns are yours


def test_member_profiles_hold_the_stream_and_operators_profiles_keep_it(world):
    configure(world)
    assert hooks.holds_stream(instance(world, "members")) is True
    assert hooks.holds_stream(instance(world, "owner")) is False
    assert hooks.holds_stream(instance(world)) is False
    world.make_profile("prepared", member_profile_config())              # prepared, not yet named by the store
    assert hooks.holds_stream(instance(world, "prepared")) is True


@pytest.mark.parametrize("profile, held", [("members", True), ("owner", False), (None, False)])
def test_register_passes_hold_stream_for_the_answer_filter(world, profile, held):
    """And listens for the end of a stream there only."""
    configure(world)
    calls, asked = [], []

    class Ctx:
        def register_hook(self, name, callback, **kwargs):
            calls.append((name, kwargs))

        def register_middleware(self, kind, callback):
            asked.append(kind)

    copy = instance(world, *([profile] if profile else []))
    hooks.register(Ctx(), copy)
    assert ("transform_llm_output", {"hold_stream": held}) in calls and (("on_stream_end", {}) in calls) is held
    assert sorted(name for name, _ in calls) == sorted(hooks.hook_names(copy)) and asked == (["llm_request"] if profile else [])


# ── host content in a member's message (@ references, /<skill>) ─────────────────────────────────────

def _message(user, text, profile="members"):
    e = event(user, profile, guild=GUILD)
    e.text = text
    e.message_id = "600000000000000001"
    e.source.chat_id = CHAN
    return e


@pytest.mark.parametrize("text", ["see @url:https://example.invalid/x", "what changed? @diff",
                                  "read @file:notes.md", "@folder:. please", "history @git:3"])
def test_a_members_message_with_an_at_reference_is_dropped(world, text):
    configure(world)
    gate = dispatcher(instance(world))
    result = gate(event=_message(MEMBER, text))
    assert result and result["action"] == "skip" and "@ reference" in result["reason"], result


@pytest.mark.parametrize("text", ["mail me at someone@example.invalid", "hello there", "price is 5 @ 3",
                                  "a/@url:x is a path", "<@910000000000000002> hello", "@everyone look",
                                  "@here please", "hi @someone", "ping @someone: hello", "<@&940000000000000001> hi"])
def test_a_members_message_without_a_reference_passes(world, text):
    configure(world)
    gate = dispatcher(instance(world))
    assert gate(event=_message(MEMBER, text)) is None


def test_hermes_parser_decides_where_it_can_be_asked(world, monkeypatch):
    configure(world)
    gate = dispatcher(instance(world))
    monkeypatch.setattr(hermes_api, "reference_kinds", lambda text: ["url"] if "@url:" in text else [])
    assert gate(event=_message(MEMBER, "see @url:https://example.invalid"))["action"] == "skip"
    assert gate(event=_message(MEMBER, "plugin @ticket:42")) is None                 # Hermes would not expand it


def test_hermes_parser_is_asked_about_the_start_of_a_reference_first(monkeypatch):
    """The parser takes more than linear time for some texts: it gets each start of a reference by itself, and the
    whole text only where none of the starts is a reference."""
    asked = []

    def kinds(text):
        asked.append(text)
        return [kind for kind in ("file", "ticket") if f"@{kind}:" in text]

    monkeypatch.setattr(hermes_api, "reference_kinds", kinds)
    long = "see @file:" + "a" * 3000 + " and @x:@ticket:" + "b" * 3000
    assert hooks.references([long]) == ["file", "ticket"]
    assert asked == ["@file:a", "@x:@", "@ticket:b"]
    del asked[:]
    assert hooks.references(["mail @x:1 and @y:2"]) == []
    assert asked == ["@x:1", "@y:2", "mail @x:1 and @y:2"]


@pytest.mark.parametrize("fails_at", ["@x:1", "mail @x:1 now"])
def test_a_parser_that_fails_counts_what_looks_like_a_reference(monkeypatch, fails_at):
    """Closed, whichever of the two questions it fails at: the start of a reference, or the whole text."""
    monkeypatch.setattr(hermes_api, "reference_kinds", lambda text: None if text == fails_at else [])
    assert hooks.references(["mail @x:1 now"]) == ["@"]
    monkeypatch.setattr(hermes_api, "reference_kinds", lambda text: None)
    assert hooks.references(["5 @ 3", "a@b.example"]) == []


def test_a_reference_only_hermes_parser_sees_is_found(monkeypatch):
    """A form of reference the plugin's own pattern does not know (a newer Hermes): the parser reads the whole text."""
    monkeypatch.setattr(hermes_api, "reference_kinds", lambda text: ["page"] if "@<page 3>" in text else [])
    assert not hooks._REFERENCE_LIKE.search("see @<page 3>")
    assert hooks.references(["see @<page 3>"]) == ["page"]


def test_an_operator_may_use_references_and_skills(world, monkeypatch):
    configure(world)
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset({"deploy"}))
    gate = dispatcher(instance(world))
    assert gate(event=_message(OP, "see @url:https://example.invalid", profile=None)) is None
    assert gate(event=_message(OP, "/deploy now", profile=None)) is None


@pytest.mark.parametrize("text, dropped", [("/deploy now", True), ("/Deploy", True), ("  /deploy_it", False),
                                           ("/deploy-it x", False), ("/notes_app", True), ("/help", False),
                                           ("deploy /deploy", False), ("/", False)])
def test_a_members_skill_command_is_dropped(world, monkeypatch, text, dropped):
    configure(world)
    passing(monkeypatch, frozenset({"deploy", "notes-app"}))   # the profile disables them
    gate = dispatcher(instance(world))
    result = gate(event=_message(MEMBER, text))
    assert (result is not None and result["action"] == "skip") is dropped, result


def test_skills_that_cannot_be_listed_drop_a_command_where_hermes_is_there(world, monkeypatch):
    configure(world)
    passing(monkeypatch, None)
    gate = dispatcher(instance(world))
    assert gate(event=_message(MEMBER, "/anything")) is None
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    assert gate(event=_message(MEMBER, "/anything"))["action"] == "skip"


def test_a_dropped_message_gets_a_short_reply_through_the_gateway(world):
    import asyncio

    configure(world)
    sent = []

    class Adapter:
        async def send(self, chat_id, content, reply_to=None, metadata=None):
            sent.append((chat_id, content, reply_to))

    class Discord:                                   # hashable, as Hermes' Platform member is
        value = "discord"

    message_event = _message(MEMBER, "see @url:https://example.invalid")
    message_event.source.platform = Discord()
    gateway = SimpleNamespace(adapters={message_event.source.platform: Adapter()})
    gate = hooks.make_pre_gateway_dispatch(instance(world))

    async def run():
        result = await gate(event=message_event, gateway=gateway)
        await asyncio.gather(*list(hooks._REPLIES))
        return result

    assert asyncio.run(run())["action"] == "skip"
    assert sent == [(CHAN, hooks.HOST_CONTENT_REFUSED, "600000000000000001")]
    assert asyncio.run(gate(event=_message(MEMBER, "see @url:https://example.invalid"),
                            gateway=gateway))["action"] == "skip"


# ── every text Hermes joins to a member's message, and the command as Hermes reads it ────────────────

@pytest.mark.parametrize("field, value", [
    ("channel_context", "[Recent channel messages]\nsomeone: look at @url:https://example.invalid/backfill"),
    ("user_name", "@url:https://example.invalid/name"),
    ("user_name", "x\n@file:/srv/notes.txt"),                       # a control character Hermes blanks
    ("user_name", "x|@folder:/srv"),                                 # a bar (Hermes deletes it): closed anyway
    ("reply_to_text", "earlier: @diff"),
    ("media_filenames", ["report @file:/srv/notes.txt.pdf"]),
    ("media_urls", ["/srv/hermes/cache/documents/@url:https:x.txt"]),        # a cached name without a prefix
])
def test_a_reference_in_any_text_hermes_joins_to_the_message_drops_it(world, field, value):
    configure(world)
    gate = dispatcher(instance(world))
    e = _message(MEMBER, "hello there")
    if field == "user_name":
        e.source.user_name = value
    else:
        setattr(e, field, value)
    result = gate(event=e)
    assert result and result["action"] == "skip" and "@ reference" in result["reason"], result


CACHED = "/srv/hermes/profiles/members/cache/documents/doc_0a1b2c_report.txt"


def _named(name, text="hello there"):
    """A member's message in a thread (a session Hermes shares, so it labels the message ``[name] text``)."""
    e = _message(MEMBER, text)
    e.source.user_name, e.source.thread_id = name, "400000000000000099"
    return e


@pytest.mark.parametrize("name", [
    f"@[file:{CACHED}", f"@|file:{CACHED}", f"@]file:{CACHED}",     # Hermes deletes [ ] | from the name
    "@[url:https://example.invalid/probe",
    f"@file:{CACHED}",
    "Alex @folder:", "Alex @git:", "Alex @[folder:",                  # the label's closing ] gives the value
    "x" * 228 + " @folder: " + "y" * 20,                              # Hermes cuts the name to 237 characters + "..."
])
def test_a_display_name_hermes_labels_into_a_reference_drops_the_message(world, name):
    configure(world)
    gate = dispatcher(instance(world))
    result = gate(event=_named(name))
    assert result and result["action"] == "skip" and "@ reference" in result["reason"], (name, result)


@pytest.mark.parametrize("name", ["[Mod] Alex", "A|B", "Alex [away]", "Bob | team", "[@] fan", "Alex @", "Alex @home",
                                  "mail me@example.invalid"])
def test_a_display_name_with_brackets_or_bars_and_no_reference_passes(world, name):
    configure(world)
    gate = dispatcher(instance(world))
    assert gate(event=_named(name)) is None


def test_the_display_name_is_read_as_hermes_own_function_makes_it_and_both_ways_besides(world, monkeypatch):
    """Hermes' ``tag_safe_display_name`` where it can be asked; the name with ``[``, ``]`` and ``|`` deleted and
    blanked besides, so a Hermes that treats them otherwise opens nothing."""
    configure(world)
    gate = dispatcher(instance(world))
    monkeypatch.setattr(hermes_api, "tag_safe_display_name", lambda name: "@url:https://example.invalid/hermes")
    assert gate(event=_named("Alex"))["action"] == "skip"
    for other in (lambda name: str(name), lambda name: str(name).replace("[", " ")):    # one that keeps or blanks them
        monkeypatch.setattr(hermes_api, "tag_safe_display_name", other)
        assert gate(event=_named(f"@[file:{CACHED}"))["action"] == "skip"
        assert gate(event=_named("[Mod] Alex")) is None


def test_the_texts_include_the_message_as_hermes_joins_it_in_a_shared_session(world):
    e = _named("Alex @[folder:", "hello")
    e.channel_context = "[Recent channel messages]\nsomeone: hi"
    texts = hooks.message_texts(e)
    assert "[Recent channel messages]\nsomeone: hi\n\n[New message]\n[Alex @folder:] hello" in texts
    assert "Alex @[folder:" in texts and "Alex @folder:" in texts


@pytest.mark.parametrize("text", ["@image:x\n/deploy now", "@FILE:x\n/deploy", "@Url:x\n@image:y\n/deploy"])
def test_a_skill_command_behind_attachment_lines_is_dropped(world, monkeypatch, text):
    """Hermes drops leading attachment lines in any letter case before it reads the command."""
    configure(world)
    passing(monkeypatch, frozenset({"deploy"}))
    gate = dispatcher(instance(world))
    assert gate(event=_message(MEMBER, text))["action"] == "skip"


def test_hermes_own_reading_of_the_command_decides_where_the_event_has_it(world, monkeypatch):
    configure(world)
    passing(monkeypatch, frozenset({"deploy"}))
    gate = dispatcher(instance(world))
    e = _message(MEMBER, "something Hermes reads differently")
    e.get_command = lambda: "deploy"
    assert gate(event=e)["action"] == "skip"
    e.get_command = lambda: None
    assert gate(event=_message(MEMBER, "plain")) is None and gate(event=e) is None


def test_a_bundle_command_of_the_member_profile_is_dropped(world, monkeypatch):
    configure(world)
    from dsp.managed import examine
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset())
    passing(monkeypatch, lambda: examine._commands("members", world.root))
    folder = world.root / "profiles" / "members" / "skill-bundles"
    folder.mkdir()
    (folder / "helpme.yaml").write_text("name: Help Me\nskills: [x]\n", encoding="utf-8")
    gate = dispatcher(instance(world))
    for text in ("/help-me now", "/helpme", "/help_me"):
        assert gate(event=_message(MEMBER, text))["action"] == "skip", text
    assert gate(event=_message(MEMBER, "/helping")) is None
    (folder / "broken.yaml").write_text("name: [\n", encoding="utf-8")
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    assert gate(event=_message(MEMBER, "/anything"))["action"] == "skip"      # unreadable: closed


@pytest.mark.parametrize("text", ["see https://example.invalid/a@b/c", "a/b and c/d", "1/2 of it",
                                  "mail someone@example.invalid", "<@910000000000000002> /not a command"])
def test_ordinary_text_with_slashes_urls_and_mentions_passes(world, monkeypatch, text):
    configure(world)
    passing(monkeypatch, frozenset({"deploy", "not"}))
    gate = dispatcher(instance(world))
    assert gate(event=_message(MEMBER, text)) is None


def test_the_refusal_names_no_reference_a_reply_would_quote():
    assert not hooks._REFERENCE_LIKE.search(hooks.HOST_CONTENT_REFUSED)


def test_a_member_gets_at_most_one_short_reply_a_minute_in_a_chat(world, monkeypatch):
    import asyncio

    configure(world)
    sent = []

    class Adapter:
        async def send(self, chat_id, content, reply_to=None, metadata=None):
            sent.append(chat_id)

    class Discord:
        value = "discord"

    platform = Discord()
    gateway = SimpleNamespace(adapters={platform: Adapter()})
    gate = hooks.make_pre_gateway_dispatch(instance(world))
    clock = {"now": 1000.0}
    monkeypatch.setattr(hooks.time, "monotonic", lambda: clock["now"])

    def drop(chat):
        e = _message(MEMBER, "see @url:https://example.invalid")
        e.source.platform, e.source.chat_id = platform, chat

        async def run():
            result = await gate(event=e, gateway=gateway)
            await asyncio.gather(*list(hooks._REPLIES))
            return result
        assert asyncio.run(run())["action"] == "skip"

    for _ in range(5):
        drop(CHAN)
    assert sent == [CHAN]                                     # dropped five times, answered once
    drop("400000000000000002")
    assert sent == [CHAN, "400000000000000002"]               # another chat
    clock["now"] += hooks.DECLINE_WINDOW
    drop(CHAN)
    assert sent == [CHAN, "400000000000000002", CHAN]         # a minute later


# ── pre_llm_call in a member profile: what passed no dispatch hook, or came after it ─────────────────

EXPANDED = ("hello @file:/srv/hermes/profiles/members/cache/documents/doc_1_x.txt\n\n--- Attached Context ---\n\n"
            "secret")


@pytest.mark.parametrize("message", [
    EXPANDED,
    "[Recent channel messages]\nx: @url:https://example.invalid\n\n[New message]\nhi",
    "look\n\n--- Context Warnings ---\n- @file:x: path is outside the allowed workspace",
    [{"type": "text", "text": EXPANDED}, {"type": "image_url", "image_url": {"url": "data:"}}],
    "[The user sent an image. Description: a sign that reads @url:https://example.invalid/x]\n\nwhat is it?",
])
def test_a_members_turn_with_an_expansion_or_a_reference_is_ended_in_the_member_profile(world, message):
    configure(world)
    turn(world, MEMBER)
    result = hooks.make_pre_llm_call(instance(world, "members"))(platform="discord", user_message=message)
    assert result == {"action": "block", "message": hooks.HOST_CONTENT_REFUSED}


def test_a_members_ordinary_turn_in_the_member_profile_runs(world):
    configure(world)
    turn(world, MEMBER)
    result = hooks.make_pre_llm_call(instance(world, "members"))(platform="discord",
                                                                    user_message="hello <@910000000000000002>")
    assert result is None or result.get("action") != "block"


def test_a_members_turn_in_a_member_profile_that_fails_its_check_is_ended(world, monkeypatch):
    """A follow-up Hermes queued while the member's session ran never passed pre_gateway_dispatch."""
    configure(world)
    turn(world, MEMBER)
    monkeypatch.setattr(hooks, "member_profile_ok", lambda name, root: False)
    result = hooks.make_pre_llm_call(instance(world, "members"))(platform="discord", user_message="hello")
    assert result == {"action": "block", "message": hooks.TURN_REFUSED}


def test_a_failing_member_turn_check_ends_the_turn(world, monkeypatch):
    configure(world)
    turn(world, MEMBER)

    def boom(name, root):
        raise RuntimeError("store gone")

    monkeypatch.setattr(hooks, "member_profile_ok", boom)
    result = hooks.make_pre_llm_call(instance(world, "members"))(platform="discord", user_message="hello")
    assert result == {"action": "block", "message": hooks.TURN_REFUSED}


def test_a_prepared_profile_nothing_names_ends_a_stopped_servers_turn_and_fails_closed(world):
    """The policy deleted its last server, which takes the bot's general member profile with it: the profile the
    plugin prepared for members is named by nothing, yet a member of that server still ends there (DP-06). A
    server the policy never knew is left alone (the plugin manages nothing then); an unreadable store ends it."""
    configure(world)
    ops.purge_checked(manage.store(world.root), BOT, GUILD, by="cli")
    members = instance(world, "members")
    assert not members.is_member_profile() and hooks.holds_stream(members)
    turn(world, MEMBER)
    assert hooks.make_pre_llm_call(members)(platform="discord", user_message="hello") == {
        "action": "block", "message": hooks.TURN_REFUSED}
    turn(world, MEMBER, guild=OTHER_GUILD)
    assert hooks.make_pre_llm_call(members)(platform="discord", user_message="hello") is None
    manage.store_path(world.root).write_text("{damaged", encoding="utf-8")
    assert hooks.make_pre_llm_call(members)(platform="discord", user_message="hello") == {
        "action": "block", "message": hooks.TURN_REFUSED}
    turn(world, OP, guild=OTHER_GUILD)
    assert hooks.make_pre_llm_call(members)(platform="discord", user_message="hello") is None


def test_an_operator_or_a_turn_without_a_sender_is_not_ended_in_the_member_profile(world):
    configure(world)
    gate = hooks.make_pre_llm_call(instance(world, "members"))
    turn(world, OP)
    assert (gate(platform="discord", user_message=EXPANDED) or {}).get("action") != "block"
    turn(world, "")
    assert (gate(platform="discord", user_message=EXPANDED) or {}).get("action") != "block"
