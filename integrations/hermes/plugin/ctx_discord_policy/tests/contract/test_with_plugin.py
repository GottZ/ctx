"""The plugin loaded by Hermes' own plugin manager: what it registers, and its second line on real Hermes.

The home is the one ``test_without_plugin.build_world`` builds (the plugin's configuration written, members of
the server admitted through the @everyone role). Then the plugin is installed into the default profile and the
member profile and loaded by ``hermes_cli.plugins`` exactly as the gateway loads it, and Hermes calls its hooks:
``GatewayRunner._hm_pre_gateway_dispatch_hook`` (the gateway's own ingress call), Hermes' ``pre_tool_call``
dispatch and ``invoke_hook("transform_llm_output")``.
"""

from __future__ import annotations

import asyncio

import pytest
from fakes.hermes_homes import PLUGIN, install_plugin, link_plugin, load_in

from contract.test_without_plugin import GUILD, MEMBER, OP, build_world, event_for, message


def _enable(home, operators=()):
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


@pytest.fixture
def loaded(hermes, tmp_path, monkeypatch):
    w = build_world(hermes, tmp_path, monkeypatch)
    plugin_dir = install_plugin(w.root / "plugins" / PLUGIN)
    member_home = w.root / "profiles" / "members"
    link_plugin(member_home, plugin_dir)
    _enable(w.root, operators=(OP,))
    _enable(member_home)
    w.root_manager = load_in(w.root)
    w.member_manager = load_in(member_home)
    w.member_home = member_home
    w.src_skills = hermes.src / "skills"
    return w


def _loaded_plugin(manager):
    return next((p for p in manager.list_plugins() if p.get("name") == PLUGIN), None)


def test_hermes_loads_the_plugin_and_it_registers_only_public_parts(loaded):
    root = _loaded_plugin(loaded.root_manager)
    member = _loaded_plugin(loaded.member_manager)
    assert root is not None and member is not None
    assert not root.get("error") and not member.get("error"), (root, member)
    hooks = {name for name, callbacks in loaded.root_manager._hooks.items() if callbacks}
    assert {"pre_llm_call", "pre_tool_call", "transform_llm_output", "pre_gateway_dispatch"} <= hooks
    member_hooks = {name for name, callbacks in loaded.member_manager._hooks.items() if callbacks}
    assert {"pre_llm_call", "pre_tool_call", "transform_llm_output"} <= member_hooks
    assert "pre_gateway_dispatch" not in member_hooks
    assert "ctx-discord-policy" in loaded.root_manager._cli_commands
    assert loaded.root_manager.get_platform_handler_factories("discord")


def test_the_bot_profile_serves_the_four_read_only_rpc_methods_and_a_member_profile_none(loaded):
    """The settings page's live fallbacks: Hermes serves ``plugin.<id>.<name>`` for exactly the four read methods
    in the default profile (the manager's own table; Hermes has no public accessor for it)."""
    prefix = f"plugin.{PLUGIN}."

    def served(manager):
        return sorted(m[len(prefix):] for m in manager._plugin_rpc_methods if m.startswith(prefix))

    assert served(loaded.root_manager) == sorted(["directory.guilds", "directory.guild", "members.search",
                                                  "users.resolve"])
    assert served(loaded.member_manager) == []


def _store_activate(loaded):
    """The server as the operator activated it, in the plugin's store (its own write path)."""
    from dsp import manage
    from dsp.store import ops

    store = manage.store(loaded.root)
    ops.activate(store, "910000000000000009", GUILD, by="cli")
    ops.set_profiles(store, "910000000000000009", GUILD, members="members", by="cli")
    ops.set_member_role(store, "910000000000000009", GUILD, GUILD, by="cli")
    ops.set_general_profile(store, "910000000000000009", "members", by="cli")
    ops.finish(store, "910000000000000009", GUILD, by="cli")


def _dispatch(loaded, event):
    return asyncio.run(loaded.runner._hm_pre_gateway_dispatch_hook(event, event.source))


def test_the_gateway_drops_a_member_whose_route_leads_to_the_operators_profile(loaded, monkeypatch):
    _store_activate(loaded)
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 201, "hello"))
    assert member.source.profile == "members"
    assert _dispatch(loaded, member) is member                           # routed to the checked member profile
    operator = event_for(loaded, message(loaded, loaded.d.operator, loaded.d.channel, 202, "hello"))
    assert _dispatch(loaded, operator) is operator
    member.source.profile = None                                          # as without the routes in force
    assert _dispatch(loaded, member) is None                              # dropped before Hermes' auth


@pytest.mark.parametrize("state", ["paused", "unbound", "purged"])
def test_the_gateway_drops_a_member_of_a_server_the_policy_stopped_while_hermes_still_admits_them(loaded, state):
    """A pause or deactivation recorded in the policy store whose configuration write failed: Hermes' own
    admission still lets the member in and routes them to the member profile; the plugin drops the message."""
    from dsp import manage
    from dsp.store import ops

    _store_activate(loaded)
    store = manage.store(loaded.root)
    if state == "purged":
        ops.purge_checked(store, "910000000000000009", GUILD, by="cli")
    else:
        ops.set_state(store, "910000000000000009", GUILD, state, by="cli")
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 204, "hello"))
    assert member.source.profile == "members"                             # Hermes' configuration admits it
    assert _dispatch(loaded, member) is None                              # the plugin drops it
    operator = event_for(loaded, message(loaded, loaded.d.operator, loaded.d.channel, 205, "hello"))
    assert _dispatch(loaded, operator) is operator


def test_a_member_profile_without_config_is_closed_by_the_gateway(loaded):
    _store_activate(loaded)
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 203, "hello"))
    (loaded.member_home / "config.yaml").unlink()                         # the gap: Hermes' default tools
    assert _dispatch(loaded, member) is None


def _tool_decision(home, tool, actor):
    from gateway.session_context import clear_session_vars, set_session_vars
    from hermes_cli import plugins
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    tokens = set_session_vars(platform="discord", chat_id="930000000000000001", user_id=actor,
                              scope_id=GUILD, message_id="1")
    try:
        return plugins._dispatch_pre_tool_call_hooks(tool, {}, task_id="t", session_id="s")[0]
    finally:
        clear_session_vars(tokens)
        reset_hermes_home_override(token)


def test_hermes_blocks_tools_in_a_members_turn_through_the_plugins_hook(loaded):
    _store_activate(loaded)
    blocked = _tool_decision(loaded.member_home, "terminal", MEMBER)
    assert blocked and "BLOCKED by ctx_discord_policy" in str(blocked)
    assert _tool_decision(loaded.member_home, "policy_channel_history", MEMBER) is None
    assert "BLOCKED" in str(_tool_decision(loaded.root, "terminal", MEMBER))
    assert _tool_decision(loaded.root, "terminal", OP) is None


def test_hermes_filters_a_members_answer_through_the_plugins_hook(loaded):
    from gateway.session_context import clear_session_vars, set_session_vars
    from hermes_cli import plugins
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    _store_activate(loaded)
    token = set_hermes_home_override(str(loaded.member_home))
    tokens = set_session_vars(platform="discord", chat_id="930000000000000001", user_id=MEMBER, scope_id=GUILD)
    try:
        results = plugins.invoke_hook("transform_llm_output", response_text="MEDIA:/etc/hostname @everyone",
                                      session_id="s", model="m", platform="discord")
    finally:
        clear_session_vars(tokens)
        reset_hermes_home_override(token)
    text = next(r for r in results if isinstance(r, str))
    assert "MEDIA:" not in text and "/etc" not in text and "@everyone" not in text


# ── host content in a member's message: @ references and /<skill> ───────────────────────────────────

def _dispatch_and_replies(loaded, event, monkeypatch):
    """The gateway's own ingress call, then one turn of its loop for the reply the plugin schedules."""
    sent = []
    adapter = loaded.runner.adapters[loaded.Platform.DISCORD]

    async def send(chat_id, content, reply_to=None, metadata=None):
        sent.append((str(chat_id), content, reply_to))

    monkeypatch.setattr(adapter, "send", send)                           # plumbing: no Discord connection

    async def run():
        result = await loaded.runner._hm_pre_gateway_dispatch_hook(event, event.source)
        await asyncio.sleep(0)
        await asyncio.sleep(0)
        return result

    return asyncio.run(run()), sent


@pytest.mark.parametrize("text", ["what is on @url:https://example.invalid/page", "show @diff", "read @file:notes.md"])
def test_the_gateway_drops_a_members_message_with_a_reference_and_says_so(loaded, monkeypatch, text):
    _store_activate(loaded)
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 210, text))
    assert member.source.profile == "members"
    result, sent = _dispatch_and_replies(loaded, member, monkeypatch)
    assert result is None
    assert len(sent) == 1 and "not passed on" in sent[0][1] and sent[0][0] == str(member.source.chat_id)
    operator = event_for(loaded, message(loaded, loaded.d.operator, loaded.d.channel, 211, text))
    assert _dispatch_and_replies(loaded, operator, monkeypatch) == (operator, [])     # the operator's own profile


def test_the_gateway_drops_a_members_command_of_hermes_essential_skill(loaded, monkeypatch):
    """Hermes loads its essential skill (hermes-agent) for a member even when the profile disables it for Discord;
    with the plugin loaded, the member's message does not get that far."""
    import shutil

    _store_activate(loaded)
    target = loaded.member_home / "skills" / "autonomous-ai-agents" / "hermes-agent"
    shutil.copytree(loaded.src_skills / "autonomous-ai-agents" / "hermes-agent", target)
    from dsp.managed.desired import SKILLS_OFF_KEY

    _enable_skills_off(loaded.member_home, ["hermes-agent"], SKILLS_OFF_KEY)
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 212, "/hermes-agent help"))
    result, sent = _dispatch_and_replies(loaded, member, monkeypatch)
    assert result is None and len(sent) == 1
    plain = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 213, "/hermes agents are fun"))
    assert _dispatch_and_replies(loaded, plain, monkeypatch)[0] is plain


def _enable_skills_off(home, names, key):
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    path = home / "config.yaml"
    token = set_hermes_home_override(str(home))
    try:
        doc = read_user_config_raw(path)
        node = doc
        for part in key.split(".")[:-1]:
            node = node.setdefault(part, {})
        node[key.split(".")[-1]] = list(names)
        atomic_config_replace(path, doc)
    finally:
        reset_hermes_home_override(token)


@pytest.mark.parametrize("text", [
    "@file:a.txt", "x @folder:src y", "@diff", "@staged now", "@git:3", "@url:https://example.invalid",
    "@file:`with space.txt`", "(@url:https://example.invalid)", "mail a@b.example", "a/@file:x", "@unknown:thing",
    "plain text", "@ alone", "email@file:x",
])
def test_the_plugins_own_pattern_sees_at_least_what_hermes_parser_expands(text):
    """The pattern the hook falls back to when Hermes' parser cannot be asked flags every reference the parser
    finds (it may flag more: fail closed)."""
    from agent.context_references import parse_context_references

    from dsp.policy.hooks import _REFERENCE_LIKE

    if parse_context_references(text):
        assert _REFERENCE_LIKE.search(text), text


MENTIONS_AND_REFERENCES = [
    "<@910000000000000002> hello", "@everyone look", "@here please", "hi @someone", "ping @someone: hello",
    "mail someone@example.invalid", "@file:notes.md", "see @folder:.", "@diff", "and @staged", "@git:2",
    "@url:https://example.invalid", "(@url:https://example.invalid)", "@file:`a b.txt`", "@ticket:42",
]


@pytest.mark.parametrize("text", MENTIONS_AND_REFERENCES)
def test_the_gateway_drops_exactly_what_hermes_reads_as_a_reference(loaded, monkeypatch, text):
    """Against Hermes' own parser (``agent.context_references.parse_context_references``), with a plugin's own
    reference kind registered: what Hermes reads as a reference is dropped; a Discord mention is not."""
    from agent import context_references as refs

    class Tickets(refs.ContextReferenceProvider):
        prefix = "ticket"
        description = "a test's reference kind"

        async def autocomplete(self, query, *, limit=10):
            return []

        async def expand(self, target):
            return None

    _store_activate(loaded)
    registered = refs.register_context_reference_provider(Tickets(), owner="contract-test")
    try:
        expected = bool(refs.parse_context_references(text))
        member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 220, text))
        result, _sent = _dispatch_and_replies(loaded, member, monkeypatch)
    finally:
        refs._context_reference_providers.pop("ticket", None)
    assert registered is not False
    assert (result is None) is expected, (text, expected)
