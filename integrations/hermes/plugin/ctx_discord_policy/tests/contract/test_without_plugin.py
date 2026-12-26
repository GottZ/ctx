"""Protection without the plugin: Hermes' own gates, run on the configuration the plugin writes.

The plugin's configuration manager writes a real Hermes home (``hermes_cli.config``), then the plugin is out
of the picture: Hermes never loads it here (it is not installed in the default profile; its copy in the member
profile, which the member-profile check requires, no plugin manager loads; no hook or tool of it exists).
Every assertion goes through Hermes' real code on that home:

* admission: ``DiscordAdapter._discord_message_admission`` with the gates the adapter derives from the home
  (``_derive_connect_gates``), on real discord.py ``Guild``/``Member``/``TextChannel`` objects;
* the event: ``DiscordAdapter._handle_message`` builds the ``SessionSource`` (route stamped by the real
  runner's ``_profile_name_for_source``) and pins its identity (``_canonicalize``);
* authorization: ``GatewayRunner._is_user_authorized``;
* the profile and what the turn may do: ``_resolve_profile_home_for_source``, then, inside Hermes'
  ``_profile_runtime_scope`` for that home, ``_load_gateway_config`` and ``_resolve_turn_toolsets`` (the calls
  ``_run_agent_display_settings`` makes), ``media_delivery_strict`` and ``validate_media_delivery_path``;
* commands: ``GatewayRunner._check_slash_access``;
* approval and clarify cards: ``prompt_authority`` in the operator's profile scope with the operator's turn
  bound, ``clarify_gateway.register`` / ``clarify_refusal`` and ``approval_actor.may_answer``.

What is not real: the Discord connection (discord.py objects live in a client cache, no network), the agent
loop (the toolsets a turn would get are computed, no model runs), and the plumbing that wires runner and
adapter together (set by hand below, marked).
"""

from __future__ import annotations

import asyncio
import sys
import time
from pathlib import Path
from types import SimpleNamespace

import pytest
from fakes.hermes_homes import PLUGIN, gateway_ended, install_plugin

OP, MEMBER, STRANGER, ROLE_HOLDER = ("910000000000000001", "910000000000000002", "910000000000000003",
                                     "910000000000000004")
BOT = "910000000000000009"
GUILD, OTHER_GUILD = "920000000000000001", "920000000000000002"
CHANNEL, OTHER_CHANNEL = "930000000000000001", "930000000000000002"
MEMBER_ROLE = "940000000000000001"
ADMIN_COMMANDS = ("restart", "yolo", "approve", "deny", "update", "model", "reset", "sethome", "stop")
OWNER_TOOLS = {"terminal", "write_file", "read_file", "execute_code", "delegate_task", "memory", "discord",
               "discord_admin", "cronjob_manage", "browser_exec"}


def _enable(home, operators=()):
    """``plugins.enabled`` of ``home`` names the plugin (and, with ``operators``, its operator setting), written
    through Hermes' own writer."""
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    path = home / "config.yaml"
    token = set_hermes_home_override(str(home))
    try:
        doc = read_user_config_raw(path) if path.is_file() else {}
        plugins = doc.setdefault("plugins", {})
        plugins["enabled"] = list(dict.fromkeys(list(plugins.get("enabled") or []) + [PLUGIN]))
        if operators:
            plugins.setdefault("entries", {}).setdefault(PLUGIN, {}).setdefault("settings", {})["operators"] = \
                list(operators)
        atomic_config_replace(path, doc)
    finally:
        reset_hermes_home_override(token)


def install_in(home: Path) -> None:
    """The plugin's copy in profile ``home``, installed and enabled through Hermes' own writer, as ``hermes -p
    <profile> plugins install … --enable`` leaves it: the member-profile check requires it. Nothing here loads it
    (a test that asks Hermes' plugin loader about the profile says what it does with the copy).

    Hermes keeps a copy of the file each time it reads it in the profile's own scope
    (``backups/config/config.yaml.good.<time>``, named by the second; a copy whose name is taken, or that equals the
    newest one, is skipped: ``hermes_cli/config_backups.py:backup_config``). An operator installs the plugin well
    before the plugin prepares the profile: the copy of the file as this install leaves it is dated an hour back,
    so that a read in the same second as the plugin's preparation cannot keep the prepared file from its copy."""
    from hermes_cli.config_backups import backup_config, list_config_backups

    path = home / "config.yaml"
    before = set(list_config_backups(path))
    install_plugin(home / "plugins" / PLUGIN)
    _enable(home)
    backup_config(path, "good")
    for copy in set(list_config_backups(path)) - before:
        stem, _, stamp = copy.name.rpartition(".")
        earlier = time.localtime(time.mktime(time.strptime(stamp, "%Y%m%d-%H%M%S")) - 3600)
        copy.rename(copy.with_name(f"{stem}.{time.strftime('%Y%m%d-%H%M%S', earlier)}"))


def _forget_plugin_modules() -> None:
    from contract.conftest import forget_the_plugin

    forget_the_plugin()


def _write(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


class World(SimpleNamespace):
    pass


def _discord_objects():
    import discord

    client = discord.Client(intents=discord.Intents.default())
    state = client._connection
    state.user = discord.ClientUser(state=state, data={"id": BOT, "username": "bot", "bot": True,
                                                       "global_name": None, "discriminator": "0", "avatar": None,
                                                       "public_flags": 0})
    state._users[state.user.id] = state.user

    def role(rid, name, pos):
        return {"id": rid, "name": name, "color": 0, "hoist": False, "icon": None, "unicode_emoji": None,
                "position": pos, "permissions": str(discord.Permissions(view_channel=True, send_messages=True,
                                                                        read_message_history=True).value),
                "managed": False, "mentionable": False, "flags": 0,
                "colors": {"primary_color": 0, "secondary_color": None, "tertiary_color": None}}

    def guild(gid, roles):
        g = discord.Guild(data={"id": gid, "name": f"g{gid[-2:]}", "owner_id": BOT, "emojis": [], "stickers": [],
                                "features": [], "channels": [], "member_count": 4, "preferred_locale": "en-US",
                                "roles": roles}, state=state)
        state._add_guild(g)
        return g

    def channel(g, cid):
        ch = discord.TextChannel(state=state, guild=g, data={
            "id": cid, "type": 0, "guild_id": str(g.id), "name": f"c{cid[-2:]}", "position": 0, "parent_id": None,
            "topic": None, "nsfw": False, "rate_limit_per_user": 0, "last_message_id": None, "flags": 0,
            "permission_overwrites": []})
        g._add_channel(ch)
        return ch

    def member(g, uid, roles=()):
        m = discord.Member(data={"user": {"id": uid, "username": f"u{uid[-2:]}", "global_name": None,
                                          "discriminator": "0", "avatar": None, "public_flags": 0},
                                 "roles": list(roles), "joined_at": "2026-01-01T00:00:00+00:00",
                                 "premium_since": None, "nick": None, "avatar": None, "banner": None,
                                 "pending": False, "flags": 0, "deaf": False, "mute": False,
                                 "communication_disabled_until": None}, guild=g, state=state)
        g._add_member(m)
        return m

    g = guild(GUILD, [role(GUILD, "@everyone", 0), role(MEMBER_ROLE, "Members", 1)])
    other = guild(OTHER_GUILD, [role(OTHER_GUILD, "@everyone", 0)])
    return SimpleNamespace(
        discord=discord, client=client, state=state, guild=g, other_guild=other,
        channel=channel(g, CHANNEL), other_channel=channel(other, OTHER_CHANNEL),
        operator=member(g, OP), member=member(g, MEMBER), role_holder=member(g, ROLE_HOLDER, [MEMBER_ROLE]),
        stranger=member(other, STRANGER))


def build_world(hermes, tmp_path, monkeypatch, *, member_role: str = GUILD, extra_default: str = "",
                plugin_config: bool = True) -> World:
    """A Hermes root with a member profile, the plugin's configuration written by its manager (both phases,
    a restart in between), then Hermes' own objects built from those files."""
    root = tmp_path / "root"
    root.mkdir()
    monkeypatch.setenv("HERMES_HOME", str(root))
    monkeypatch.setenv("DISCORD_BOT_TOKEN", "")
    monkeypatch.setenv("HERMES_DISCORD_TEXT_BATCH_DELAY_SECONDS", "0")   # dispatch at once, no batching timer
    for name in ("DISCORD_ALLOWED_ROLES", "DISCORD_ALLOWED_USERS", "DISCORD_HISTORY_BACKFILL",
                 "GATEWAY_ALLOWED_USERS", "GATEWAY_ALLOW_ALL_USERS", "DISCORD_ALLOW_ALL_USERS"):
        monkeypatch.delenv(name, raising=False)
    _write(root / "config.yaml",
           "model:\n  default: test-model\n"
           f"discord:\n  allow_from: ['{OP}']\n  require_mention: true\n  auto_thread: false\n{extra_default}"
           "platforms:\n  discord:\n    enabled: true\n")
    from hermes_cli.profiles import create_profile

    create_profile("members", no_alias=True, no_skills=True, seed_model=False)
    if plugin_config:
        install_in(root / "profiles" / "members")
        from dsp.capabilities import Capabilities
        from dsp.managed.apply import apply
        from dsp.managed.desired import Desired, Server
        from dsp.managed.liveness import GatewayStart

        desired = Desired(operators=(OP,), general_profile="members", caps=Capabilities(),
                          servers=(Server(GUILD, "active", "members", member_roles=(member_role,),
                                          conversation_channels=()),))
        # The gateway the manager sees: started before the first write, then again after it (a restart),
        # multiplexing and serving the member profile (what a real gateway publishes in gateway_state.json).
        served = ("default", "members")
        first = apply(desired, root=root, start=GatewayStart(1, time.time() - 60, served))
        assert first.admitted == [] and GUILD in first.pending        # no role before a restart
        second = apply(desired, root=root, start=GatewayStart(2, time.time() + 60, served))
        assert second.admitted == [GUILD], second.pending
        gateway_ended(root)
        _forget_plugin_modules()
    return _hermes_objects(root)


def _hermes_objects(root: Path, config=None) -> World:
    from gateway.config import Platform, load_gateway_config
    from gateway.platforms.helpers import MessageDeduplicator
    from gateway.run import GatewayRunner
    from plugins.platforms.discord.adapter import DiscordAdapter

    config = config if config is not None else load_gateway_config()
    runner = GatewayRunner.__new__(GatewayRunner)
    runner.config = config
    adapter = DiscordAdapter(config.platforms[Platform.DISCORD])
    # plumbing (by hand): the runner's adapter registry and the adapter's runner link, as GatewayRunner.start
    # sets them; and a bot user for discord.py's identity checks.
    runner.adapters = {Platform.DISCORD: adapter}
    runner._primary_profile_name = "default"
    runner._profile_configs = {}
    runner._profile_adapters = {}
    adapter.gateway_runner = runner
    adapter._dedup = getattr(adapter, "_dedup", None) or MessageDeduplicator()
    d = _discord_objects()
    adapter._client = SimpleNamespace(user=d.client.user, application_id=int(BOT), get_guild=d.client.get_guild,
                                      get_channel=d.client.get_channel)
    adapter._derive_connect_gates()
    captured = []

    async def capture(event):
        captured.append(event)

    adapter.handle_message = capture

    # Hermes main since 2026-12-09 (NousResearch/hermes-agent#165870) passes the attachments it caches without
    # reading them as a second argument (files_only); Hermes 1.0.0 and earlier, and main before that date, pass
    # the attachments alone.
    async def no_media(_attachments, files_only=()):
        return [], [], [], None

    adapter._collect_attachment_media = no_media
    return World(root=root, config=config, runner=runner, adapter=adapter, d=d, captured=captured,
                 Platform=Platform)


def message(w: World, author, channel, mid: int, text: str, *, mention: bool = True):
    discord = w.d.discord
    content = (f"<@{BOT}> " if mention else "") + text
    return SimpleNamespace(id=mid, author=author, guild=getattr(channel, "guild", None), channel=channel,
                           type=discord.MessageType.default, mentions=[w.d.client.user] if mention else [],
                           role_mentions=[], raw_role_mentions=[], content=content, clean_content=content,
                           reference=None, attachments=[], message_snapshots=[], stickers=[], embeds=[],
                           created_at=None, flags=discord.MessageFlags(), webhook_id=None,
                           interaction_metadata=None, jump_url="")


def admit(w: World, msg) -> tuple[bool, bool]:
    return w.adapter._discord_message_admission(msg, claim=True)


def event_for(w: World, msg):
    admitted, role = admit(w, msg)
    assert admitted, "admission refused"
    before = len(w.captured)
    asyncio.run(w.adapter._handle_message(msg, role_authorized=role))
    assert len(w.captured) == before + 1, "the handler dispatched no event"
    event = w.captured[-1]
    w.adapter._canonicalize(event.source)
    return event


def turn_toolsets(w: World, source) -> tuple[set, set]:
    """``(toolsets, tools)`` a turn on ``source`` would get: Hermes' own resolution in the routed scope."""
    from gateway.run import _load_gateway_config, _profile_runtime_scope
    from toolsets import resolve_toolset

    home = w.runner._resolve_profile_home_for_source(source)
    w.runner._delivery_adapter_for = lambda _source: w.adapter   # plumbing: the receiving adapter answers
    with _profile_runtime_scope(home):
        user_config = _load_gateway_config()
        enabled, disabled = w.runner._resolve_turn_toolsets(user_config, source, "discord")
    tools = {t for ts in enabled for t in resolve_toolset(ts)}
    return set(enabled), tools


@pytest.fixture
def world(hermes, tmp_path, monkeypatch):
    return build_world(hermes, tmp_path, monkeypatch)


# ── the plugin is not there ──────────────────────────────────────────────────────────────────────────

def test_the_plugin_is_not_loaded(world):
    from hermes_cli.plugins import get_plugin_manager
    from tools.registry import registry

    assert not any(k == "dsp" or k.startswith("dsp.") for k in sys.modules)
    names = {p.get("name") for p in get_plugin_manager().list_plugins()}
    assert "ctx_discord_policy" not in names
    assert registry.get_entry("policy_channel_history") is None
    assert not (world.root / "plugins" / "ctx_discord_policy").exists()


def test_hermes_reads_the_configuration_as_written(world):
    routes = {r.name: r for r in world.config.profile_routes}
    assert world.config.multiplex_profiles is True
    assert routes["ctx_discord_policy:catch-all"].profile == "members"
    assert routes["ctx_discord_policy:catch-all"].specificity == 0
    assert routes[f"ctx_discord_policy:operator:{OP}"].specificity == 16
    assert routes[f"ctx_discord_policy:server:{GUILD}:members"].specificity == 2    # let in: the role's trace
    # its operators run in default: no operator route of the server's own
    assert not [name for name in routes if name.startswith(f"ctx_discord_policy:server:{GUILD}:operator:")]
    extra = world.config.platforms[world.Platform.DISCORD].extra
    assert str(extra["history_backfill"]).lower() == "false"
    assert world.adapter._allowed_role_ids == {int(GUILD)}


# ── (a) who gets no turn ─────────────────────────────────────────────────────────────────────────────

def test_a_member_of_another_server_gets_no_turn(world):
    assert admit(world, message(world, world.d.stranger, world.d.other_channel, 101, "hi")) == (False, False)


def test_a_member_writing_a_direct_message_gets_no_turn(world):
    dm = SimpleNamespace(id=999, type=0)
    msg = message(world, world.d.member, world.d.channel, 102, "hi")
    msg.guild = None
    msg.channel = world.d.discord.DMChannel.__new__(world.d.discord.DMChannel)
    msg.channel.id = dm.id
    assert admit(world, msg) == (False, False)


def test_without_the_member_role_a_server_member_gets_no_turn(hermes, tmp_path, monkeypatch):
    w = build_world(hermes, tmp_path, monkeypatch, member_role=MEMBER_ROLE)
    assert admit(w, message(w, w.d.member, w.d.channel, 103, "hi")) == (False, False)
    admitted, role = admit(w, message(w, w.d.role_holder, w.d.channel, 104, "hi"))
    assert admitted and role


# ── (i) @everyone ────────────────────────────────────────────────────────────────────────────────────

def test_everyone_role_admits_every_member_through_admission_and_runner(world):
    assert world.d.guild.default_role.id == int(GUILD)
    assert world.d.guild.default_role in world.d.member.roles             # discord.py lists @everyone
    event = event_for(world, message(world, world.d.member, world.d.channel, 105, "hello"))
    assert event.source.role_authorized is True
    assert world.runner._is_user_authorized(event.source) is True


def test_everyone_role_of_one_server_does_not_count_in_another(world):
    assert world.adapter._is_allowed_user(STRANGER, world.d.stranger, guild=world.d.other_guild) is False


# ── (b) what a member's turn runs as ─────────────────────────────────────────────────────────────────

def test_a_member_turn_runs_in_the_member_profile_without_owner_tools(world):
    event = event_for(world, message(world, world.d.member, world.d.channel, 106, "hello"))
    assert world.runner._profile_name_for_source(event.source) == "members"
    assert world.runner._resolve_profile_home_for_source(event.source) == world.root / "profiles" / "members"
    toolsets, tools = turn_toolsets(world, event.source)
    assert toolsets <= {"ctx_discord_policy"}                            # the plugin's own, unknown without it
    assert tools == set()
    assert not tools & OWNER_TOOLS


def test_the_operator_turn_keeps_its_tools(world):
    event = event_for(world, message(world, world.d.operator, world.d.channel, 107, "hello"))
    assert world.runner._profile_name_for_source(event.source) == "default"
    _toolsets, tools = turn_toolsets(world, event.source)
    assert {"terminal", "read_file"} <= tools


def test_a_member_turn_delivers_no_file_outside_trusted_roots(world, tmp_path):
    """``validate_media_delivery_path`` returns the path when Hermes would attach the file, None when not."""
    import os

    from gateway.media_policy import media_delivery_strict
    from gateway.platforms.base import validate_media_delivery_path
    from gateway.run import _profile_runtime_scope

    host_file = tmp_path / "host-notes.txt"
    host_file.write_text("not for members", encoding="utf-8")
    os.utime(host_file, (time.time() - 86400, time.time() - 86400))
    fresh_file = tmp_path / "fresh-notes.txt"
    fresh_file.write_text("written just now", encoding="utf-8")
    event = event_for(world, message(world, world.d.member, world.d.channel, 108, "hello"))
    with _profile_runtime_scope(world.runner._resolve_profile_home_for_source(event.source)):
        assert media_delivery_strict() is True
        assert validate_media_delivery_path(str(host_file)) is None
        assert validate_media_delivery_path(str(fresh_file)) is None     # trust_recent_files: false
    owner = event_for(world, message(world, world.d.operator, world.d.channel, 109, "hello"))
    with _profile_runtime_scope(world.runner._resolve_profile_home_for_source(owner.source)):
        assert media_delivery_strict() is False                          # the operator's profile is unchanged
        assert validate_media_delivery_path(str(host_file)) == str(host_file.resolve())


# ── (c) commands ─────────────────────────────────────────────────────────────────────────────────────

def test_member_commands_are_refused_and_the_operator_keeps_them(world):
    member = event_for(world, message(world, world.d.member, world.d.channel, 110, "/restart")).source
    operator = event_for(world, message(world, world.d.operator, world.d.channel, 111, "/restart")).source
    for command in ADMIN_COMMANDS:
        assert world.runner._check_slash_access(member, command) is not None, command
        assert world.runner._check_slash_access(operator, command) is None, command
    assert world.runner._check_slash_access(member, "help") is None


# ── (d) the operator's cards ─────────────────────────────────────────────────────────────────────────

def _operator_turn_scope(world, source):
    from gateway.run import _profile_runtime_scope
    from gateway.session_context import clear_session_vars, set_session_vars

    class Scope:
        def __enter__(self):
            self.profile = _profile_runtime_scope(world.runner._resolve_profile_home_for_source(source))
            self.profile.__enter__()
            self.tokens = set_session_vars(platform="discord", chat_id=source.chat_id,
                                           chat_type=str(source.chat_type or ""), user_id=OP, user_name="op",
                                           session_key="agent:main:discord:group:" + CHANNEL + ":" + OP)
            return self

        def __exit__(self, *exc):
            clear_session_vars(self.tokens)
            self.profile.__exit__(*exc)

    return Scope()


def test_members_cannot_answer_the_operators_cards(world):
    from gateway.approval_actor import approval_commands, clarify_refusal, may_answer
    from tools import clarify_gateway
    from tools.approval_context import prompt_authority

    operator = event_for(world, message(world, world.d.operator, world.d.channel, 112, "hello")).source
    extra = world.config.platforms[world.Platform.DISCORD].extra
    with _operator_turn_scope(world, operator):
        authority = prompt_authority()
        clarify_gateway.register("contract-clarify", "contract-session", "which?", ["a", "b"])
    try:
        assert authority["approvers"] == []
        assert not may_answer(authority, MEMBER, extra=extra, commands=approval_commands())
        assert may_answer(authority, OP, extra=extra, commands=approval_commands())
        assert clarify_refusal("contract-clarify", MEMBER, extra=extra) is not None
        assert clarify_refusal("contract-clarify", OP, extra=extra) is None
    finally:
        clarify_gateway.clear_session("contract-session")


# ── (ii) a member profile without config.yaml ─────────────────────────────────────────────────────────

def test_a_member_profile_without_config_runs_with_the_platform_default_tools(world):
    """The gap in the pattern: Hermes reads a routed profile's missing config.yaml as empty and gives the
    turn the platform's default toolsets. The plugin's check reports it."""
    (world.root / "profiles" / "members" / "config.yaml").unlink()
    event = event_for(world, message(world, world.d.member, world.d.channel, 113, "hello"))
    assert world.runner._profile_name_for_source(event.source) == "members"
    _toolsets, tools = turn_toolsets(world, event.source)
    assert {"terminal", "read_file", "write_file"} <= tools
    from dsp.managed import restricted
    try:
        result = restricted.check("members", world.root)
    finally:
        _forget_plugin_modules()
    assert not result.ok and "missing" in result.problems[0]


def test_a_member_profile_with_a_broken_config(world):
    """A broken config.yaml: Hermes serves the last copy it parsed (in this process, else the newest ``*.good.*``
    backup) and only without one an empty config, i.e. the platform's default tools. The newest good copy is the
    file the plugin's Apply wrote: the Apply has Hermes write it (``hermes_api.keep_good_copy``), as Hermes 1.0.1 and
    newer keeps none of a file its shared parse cache answers for (Hermes 6dde8a83c84)."""
    from hermes_cli import config_effective

    path = world.root / "profiles" / "members" / "config.yaml"
    event = event_for(world, message(world, world.d.member, world.d.channel, 114, "hello"))
    _toolsets, before = turn_toolsets(world, event.source)                # parsed once, in this process
    assert before == set()
    path.write_text("platform_toolsets: [\n", encoding="utf-8")
    _toolsets, tools = turn_toolsets(world, event.source)
    assert tools == set()                                                  # the last good copy is served
    config_effective._LAST_GOOD_USER_RAW.pop(str(path), None)             # test only: a fresh process
    backups = world.root / "profiles" / "members" / "backups" / "config"
    assert list(backups.glob("config.yaml.good.*"))                       # a good copy of the prepared file
    _toolsets, tools = turn_toolsets(world, event.source)
    assert tools == set()                                                  # ... and serves it
    import shutil

    shutil.rmtree(backups)                                                 # no good copy anywhere
    _toolsets, tools = turn_toolsets(world, event.source)
    assert "terminal" in tools


# ── red: the same members without the plugin's configuration ─────────────────────────────────────────

def test_red_without_the_configuration_a_role_member_runs_as_the_operator(hermes, tmp_path, monkeypatch):
    """Control: the same home with the member role but none of the plugin's routes, admin lists or
    approvers. Hermes then runs the member in the default profile with every tool and every command."""
    w = build_world(hermes, tmp_path, monkeypatch, plugin_config=False,
                    extra_default=f"  allowed_roles: ['{GUILD}']\n")
    event = event_for(w, message(w, w.d.member, w.d.channel, 115, "hello"))
    assert w.runner._is_user_authorized(event.source) is True
    assert w.runner._profile_name_for_source(event.source) is None
    _toolsets, tools = turn_toolsets(w, event.source)
    assert "terminal" in tools
    assert w.runner._check_slash_access(event.source, "restart") is None
    # and under Hermes' default approvers ["*"] a member answers the operator's clarify card
    from gateway.approval_actor import clarify_refusal
    from tools import clarify_gateway

    operator = event_for(w, message(w, w.d.operator, w.d.channel, 117, "hello")).source
    with _operator_turn_scope(w, operator):
        clarify_gateway.register("contract-clarify-red", "contract-session-red", "which?", ["a", "b"])
    try:
        assert clarify_refusal("contract-clarify-red", MEMBER,
                               extra=w.config.platforms[w.Platform.DISCORD].extra) is None
    finally:
        clarify_gateway.clear_session("contract-session-red")


# ── where the plugin writes, read back by Hermes' loader ─────────────────────────────────────────────

@pytest.mark.parametrize("layout", ["root-block", "nested-platforms", "nested-extra-key", "gateway-platforms"])
def test_each_layout_reads_back_through_hermes_loader(hermes, tmp_path, monkeypatch, layout):
    """The manager writes a Discord key where Hermes reads it, whatever block the operator uses."""
    blocks = {
        "root-block": "discord:\n  allow_from: ['%s']\n  auto_thread: false\n" % OP,
        "nested-platforms": "platforms:\n  discord:\n    enabled: true\n    extra:\n      allow_from: ['%s']\n"
                            "      auto_thread: false\n" % OP,
        "nested-extra-key": "platforms:\n  discord:\n    enabled: true\n    extra:\n      allow_from: ['%s']\n"
                            "      allowed_roles: ['%s']\n      auto_thread: false\n" % (OP, MEMBER_ROLE),
        "gateway-platforms": "gateway:\n  platforms:\n    discord:\n      enabled: true\n      extra:\n"
                             "        allow_from: ['%s']\n        auto_thread: false\n" % OP,
    }
    root = tmp_path / "root"
    root.mkdir()
    monkeypatch.setenv("HERMES_HOME", str(root))
    for name in ("DISCORD_ALLOWED_ROLES", "DISCORD_HISTORY_BACKFILL", "GATEWAY_MULTIPLEX_PROFILES"):
        monkeypatch.delenv(name, raising=False)
    _write(root / "config.yaml", "model:\n  default: test-model\n" + blocks[layout])
    from hermes_cli.profiles import create_profile

    create_profile("members", no_alias=True, no_skills=True, seed_model=False)
    install_in(root / "profiles" / "members")
    from dsp.capabilities import Capabilities
    from dsp.managed.apply import apply
    from dsp.managed.desired import Desired, Server
    from dsp.managed.liveness import GatewayStart

    desired = Desired(operators=(OP,), general_profile="members", caps=Capabilities(),
                      servers=(Server(GUILD, "active", "members", member_roles=(GUILD,)),))
    served = ("default", "members")
    apply(desired, root=root, start=GatewayStart(1, time.time() - 60, served))
    report = apply(desired, root=root, start=GatewayStart(2, time.time() + 60, served))
    _forget_plugin_modules()
    assert report.admitted == [GUILD], report.pending
    from gateway.config import Platform, load_gateway_config

    config = load_gateway_config()
    extra = config.platforms[Platform.DISCORD].extra
    roles = {str(r).strip() for r in str(extra.get("allowed_roles")).replace("[", "").replace("]", "")
             .replace("'", "").split(",") if str(r).strip()}
    assert GUILD in roles
    if layout == "nested-extra-key":
        assert MEMBER_ROLE in roles                                       # the operator's role stays
    admins = extra.get("group_allow_admin_from")
    assert OP in (admins if isinstance(admins, list) else str(admins))
    assert str(extra.get("history_backfill")).lower() == "false"
    assert config.multiplex_profiles is True
    assert {r.name for r in config.profile_routes} >= {"ctx_discord_policy:catch-all",
                                                       f"ctx_discord_policy:server:{GUILD}:members"}


def test_red_multiplexing_turned_off_in_the_environment_ignores_every_route(hermes, tmp_path, monkeypatch):
    """GATEWAY_MULTIPLEX_PROFILES=false wins over the ``multiplex_profiles: true`` the plugin writes into config.yaml:
    Hermes' boot reads that like an unset key and lets its boot checks decide
    (:func:`test_multiplexing_off_in_the_environment_is_read_like_an_unset_key`); where one applies, the gateway
    runs without multiplexing, and then (set here on the runner directly) Hermes ignores the routes and the role
    member runs as the operator. The manager reads that variable and admits nobody then."""
    w = build_world(hermes, tmp_path, monkeypatch)
    monkeypatch.setenv("GATEWAY_MULTIPLEX_PROFILES", "false")
    from gateway.config import load_gateway_config

    config = load_gateway_config()
    assert config.multiplex_profiles is False
    w.runner.config = config
    event = event_for(w, message(w, w.d.member, w.d.channel, 116, "hello"))
    assert w.runner._profile_name_for_source(event.source) is None
    _toolsets, tools = turn_toolsets(w, event.source)
    assert "terminal" in tools
    from dsp.capabilities import Capabilities
    from dsp.managed.apply import env_problems, environment
    from dsp.managed.liveness import GatewayStart

    try:
        problems, _notes = env_problems(environment(w.root, GatewayStart(None, None)), Capabilities())
    finally:
        _forget_plugin_modules()
    assert any("GATEWAY_MULTIPLEX_PROFILES" in p for p in problems)


@pytest.mark.parametrize("environ, blocker, multiplexes", [
    (None, None, True),
    (None, "a host blocker", True),           # the plugin's true is final: Hermes skips its boot checks
    ("false", None, True),                    # the environment's false is read like an unset key ...
    ("false", "a host blocker", False),       # ... so a boot check that applies starts the gateway standalone
])
def test_multiplexing_off_in_the_environment_is_read_like_an_unset_key(hermes, tmp_path, monkeypatch, environ, blocker,
                                                                         multiplexes):
    """What the plugin's texts on ``GATEWAY_MULTIPLEX_PROFILES`` say (issue #584 of this repository): the variable
    wins over the plugin's ``multiplex_profiles: true`` in the configuration Hermes loads, and Hermes' boot
    (``hermes_cli/gateway_multiplex_mode.py:resolve_multiplex_mode``) reads its ``false`` like an unset key: it does
    not turn multiplexing off by itself, it hands the decision back to the boot checks
    (``implicit_multiplex_blocker``, replaced here by a fixed answer), which the plugin's ``true`` skips."""
    build_world(hermes, tmp_path, monkeypatch)
    if environ is not None:
        monkeypatch.setenv("GATEWAY_MULTIPLEX_PROFILES", environ)
    from gateway.config import load_gateway_config
    from hermes_cli import gateway_multiplex_mode

    monkeypatch.setattr(gateway_multiplex_mode, "implicit_multiplex_blocker", lambda: blocker)
    config = load_gateway_config()
    assert config.multiplex_profiles is (environ is None)
    decision = gateway_multiplex_mode.resolve_multiplex_mode(config)
    assert decision.enabled is multiplexes, decision
