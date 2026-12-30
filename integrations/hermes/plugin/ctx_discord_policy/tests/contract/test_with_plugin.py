"""The plugin loaded by Hermes' own plugin manager: what it registers, and its second line on real Hermes.

The home is the one ``test_without_plugin.build_world`` builds (the plugin's configuration written, members of
the server admitted through the @everyone role). Then the plugin is installed into the default profile and the
member profile and loaded by ``hermes_cli.plugins`` exactly as the gateway loads it, and Hermes calls its hooks:
``pre_gateway_dispatch`` on Hermes' own ingress (the handler Hermes installs on the bot's adapter, which asks the
plugins of the profile a message is routed to: :class:`_Ingress`), Hermes' ``pre_tool_call`` dispatch and
``invoke_hook("transform_llm_output")``.
"""

from __future__ import annotations

import asyncio
import random
import shutil
from pathlib import Path
from types import SimpleNamespace

import pytest
from fakes import text_cost
from fakes import checker_here
from fakes.hermes_homes import PLUGIN, gateway_says, install_plugin, link_plugin, load_in

from contract.test_without_plugin import GUILD, MEMBER, OP, _enable, build_world, event_for, message


def loaded_world(hermes, tmp_path, monkeypatch, *, extra_default: str = ""):
    w = build_world(hermes, tmp_path, monkeypatch, extra_default=extra_default)
    plugin_dir = install_plugin(w.root / "plugins" / PLUGIN)
    member_home = w.root / "profiles" / "members"
    shutil.rmtree(member_home / "plugins" / PLUGIN)        # build_world's copy; the member profile loads a link here
    link_plugin(member_home, plugin_dir)
    _enable(w.root, operators=(OP,))
    _enable(member_home)
    w.root_manager = load_in(w.root)
    w.member_manager = load_in(member_home)
    for manager in (w.root_manager, w.member_manager):
        checker_here.install_in(manager, monkeypatch)
    gateway_says(w.runner)
    w.member_home = member_home
    w.src_skills = hermes.src / "skills"
    return w


@pytest.fixture
def loaded(hermes, tmp_path, monkeypatch):
    return loaded_world(hermes, tmp_path, monkeypatch)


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
    # pre_gateway_dispatch as well: Hermes asks the member profile's plugins about a message routed there
    assert {"pre_llm_call", "pre_tool_call", "transform_llm_output", "pre_gateway_dispatch"} <= member_hooks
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


class _Ingress:
    """A Discord message through Hermes' own ingress: the handler Hermes installs on the bot's adapter
    (``GatewayRunner._primary_message_handler``; with profiles multiplexed ``_make_default_profile_message_handler``,
    which runs ``_handle_message`` in the runtime scope of the profile the message is routed to), or, while the
    message's session runs a turn, the adapter's own entry (``BasePlatformAdapter.handle_message``) with the runner's
    handlers installed as ``_wire_adapter_handlers`` installs them. Hermes' ingress gates run (``_hm_admit_event``:
    ``pre_gateway_dispatch`` through ``hermes_cli.lifecycle.ainvoke_hook``, then authorization); a message they admit
    goes on to Hermes' inbound step in the same scope (``_prepare_profile_scoped_inbound_message_text``: references
    expanded), as the turn's preparation does; the agent loop does not run.

    Recorded: the home and the plugin manager of each ``pre_gateway_dispatch`` call, the files and folders Hermes'
    reference expansion reads, the pages it fetches (the fetcher answers :data:`FETCHED_MARK`; nothing leaves the
    test), the replies sent through the adapter."""

    def __init__(self, loaded, monkeypatch):
        from agent import context_references as refs
        from hermes_cli import lifecycle, plugins
        from hermes_constants import get_hermes_home

        self.loaded = loaded
        self.calls: list = []
        self.reads: list = []
        self.fetches: list = []
        self.sent: list = []
        self.texts: list = []
        self.admitted: list = []
        self.prepare = True
        self.runner = runner = loaded.runner
        adapter = loaded.adapter
        invoke, admit = lifecycle.ainvoke_hook, runner._hm_admit_event
        read, listing = refs._read_file_reference, refs._build_folder_listing

        async def spy_invoke(hook_name, **kwargs):
            if hook_name == "pre_gateway_dispatch":
                self.calls.append((self.home(get_hermes_home()), self.manager(plugins.get_plugin_manager())))
            return await invoke(hook_name, **kwargs)

        async def spy_admit(event):
            admitted = await admit(event)
            self.admitted.append(None if admitted is None else admitted[0])
            if admitted is not None and self.prepare:
                self.texts.append(await self._prepare(admitted[0]))
            return None                                                   # the turn after the gates: not here

        def spy_read(ref, path, *args, **kwargs):
            self.reads.append(str(path))
            return read(ref, path, *args, **kwargs)

        def spy_listing(path, *args, **kwargs):
            self.reads.append(str(path))
            return listing(path, *args, **kwargs)

        async def fetch(url):
            self.fetches.append(url)
            return FETCHED_MARK

        async def send(chat_id, content, reply_to=None, metadata=None):
            self.sent.append((str(chat_id), content, reply_to))

        async def context_length(source, session_key):
            return 100000

        # plumbing (by hand): spies that record and call through, the turn stopped after Hermes' gates, the page
        # fetcher and the adapter's send (no network, no Discord connection), the model's context length the
        # runner asks its model metadata for, a session authority (every gateway start creates one,
        # gateway/run_runtime.py:initialize_gateway_runtime) and the runner's flag GatewayRunner.__init__ sets
        monkeypatch.setattr(lifecycle, "ainvoke_hook", spy_invoke)
        monkeypatch.setattr(runner, "_hm_admit_event", spy_admit)
        monkeypatch.setattr(refs, "_read_file_reference", spy_read)
        monkeypatch.setattr(refs, "_build_folder_listing", spy_listing)
        monkeypatch.setattr(refs, "_default_url_fetcher", fetch)
        monkeypatch.setattr(adapter, "send", send)
        monkeypatch.setattr(runner, "_inbound_model_context_length", context_length, raising=False)
        monkeypatch.setattr(runner, "session_authority", SimpleNamespace(stand_in=True), raising=False)
        if not hasattr(runner, "_draining"):
            monkeypatch.setattr(runner, "_draining", False, raising=False)
        adapter.set_message_handler(runner._primary_message_handler())
        adapter.set_busy_session_handler(runner._primary_busy_session_handler())

    def home(self, path) -> str:
        resolved = Path(str(path)).resolve()
        return {self.loaded.root.resolve(): "default", self.loaded.member_home.resolve(): "members"}.get(
            resolved, str(resolved))

    def manager(self, manager) -> str:
        return {id(self.loaded.root_manager): "default", id(self.loaded.member_manager): "members"}.get(
            id(manager), "another")

    async def _prepare(self, event) -> str:
        return str(await self.loaded.runner._prepare_profile_scoped_inbound_message_text(
            event=event, source=event.source, history=[]) or "")

    def deliver(self, event, *, busy: bool = False, prepare: bool = True):
        """``(the event Hermes admitted or None, the replies sent, the text of its turn or None)`` for ``event``;
        ``prepare=False`` stops after Hermes' gates."""
        from gateway.platforms.base import BasePlatformAdapter

        adapter = self.loaded.adapter
        self.prepare = prepare
        before_sent, before_admitted, before_texts = len(self.sent), len(self.admitted), len(self.texts)

        async def run():
            if busy:
                adapter._active_sessions[adapter._event_session_key(event)] = asyncio.Event()
                await BasePlatformAdapter.handle_message(adapter, event)
                for _ in range(100):
                    pending = [task for task in list(adapter._background_tasks) if not task.done()]
                    if not pending:
                        break
                    await asyncio.wait(pending, timeout=0.1)
            else:
                await adapter._message_handler(event)
            for _ in range(3):
                await asyncio.sleep(0)                                    # the reply the plugin schedules

        asyncio.run(run())
        admitted = self.admitted[before_admitted:]
        texts = self.texts[before_texts:]
        return (admitted[-1] if admitted else None), self.sent[before_sent:], (texts[-1] if texts else None)


def _ingress(loaded, monkeypatch) -> _Ingress:
    if getattr(getattr(loaded, "ingress", None), "runner", None) is not loaded.runner:
        loaded.ingress = _Ingress(loaded, monkeypatch)
    return loaded.ingress


def test_hermes_runs_pre_gateway_dispatch_in_the_profile_a_message_is_routed_to(loaded, monkeypatch):
    """Where Hermes asks plugins about a Discord message: in the runtime scope of the profile its route leads to,
    with that profile's plugin manager (``hermes_cli/plugins.py:get_plugin_manager``, one per home). A member's
    message, also one sent while their session runs a turn (Hermes' session authority takes it through the same
    handler), is asked in the member profile; an operator's in the default profile. A command sent while a turn
    runs, a skill's among them, is not asked at all (``gateway/run_busy.py:_handle_active_session_busy_message``):
    it reaches Hermes' skill handling in the member profile's scope."""
    from hermes_constants import get_hermes_home

    _store_activate(loaded)
    ingress = _ingress(loaded, monkeypatch)
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 280, "hello"))
    operator = event_for(loaded, message(loaded, loaded.d.operator, loaded.d.channel, 281, "hello"))
    assert (member.source.profile, operator.source.profile) == ("members", "default")
    ingress.deliver(member)
    assert ingress.calls == [("members", "members")]
    ingress.deliver(operator)
    assert ingress.calls[1:] == [("default", "default")]
    follow_up = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 282, "and more"))
    ingress.deliver(follow_up, busy=True)
    assert ingress.calls[2:] == [("members", "members")]
    skills = []

    async def busy_skill(event, source, session_key, adapter=None):
        skills.append((event.get_command(), ingress.home(get_hermes_home())))
        return True, None

    # plumbing (by hand): Hermes' mid-turn skill handling, recorded and stopped there
    monkeypatch.setattr(loaded.runner, "_busy_skill_turn", busy_skill)
    command = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 283, "/hermes-agent help"))
    ingress.deliver(command, busy=True)
    assert ingress.calls[3:] == [] and skills == [("hermes-agent", "members")]


@pytest.mark.parametrize("kind", ["file", "folder", "url"])
def test_the_member_profiles_copy_drops_a_reference_before_hermes_reads_or_fetches_it(loaded, monkeypatch, kind):
    """A member's message routed to the member profile, on Hermes' own ingress: Hermes' inbound step alone reads
    the cached attachment, lists the folder or fetches the page (the control); through the gateway, the plugin's
    copy in the member profile drops the message first, nothing is read or fetched, and the member gets one short
    reply."""
    _store_activate(loaded)
    ingress = _ingress(loaded, monkeypatch)
    target = _cached_document(loaded)
    ref = {"file": f"@file:{target}", "folder": f"@folder:{target.parent}",
           "url": "@url:https://example.invalid/page"}[kind]
    control = _prepared(loaded, monkeypatch, event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel,
                                                                       284, f"look {ref}")))
    assert (ingress.fetches if kind == "url" else ingress.reads), (kind, control[:300])
    assert (FETCHED_MARK if kind == "url" else CACHE_MARK if kind == "file" else target.name) in control
    ingress.reads.clear(), ingress.fetches.clear()
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 285, f"look {ref}"))
    assert member.source.profile == "members"
    result, sent, text = ingress.deliver(member)
    assert ingress.reads == [] and ingress.fetches == [], (ingress.reads, ingress.fetches)
    assert result is None and text is None
    assert len(sent) == 1 and "not passed on" in sent[0][1] and sent[0][0] == str(member.source.chat_id)
    assert ingress.calls == [("members", "members")]


def test_the_member_profiles_copy_drops_a_follow_up_while_a_turn_runs_before_hermes_reads_it(loaded, monkeypatch):
    """A member's second message while their session runs a turn takes the same handler (Hermes' session
    authority) and is dropped in the member profile before Hermes reads what it names; an ordinary follow-up is
    admitted and prepared."""
    _store_activate(loaded)
    ingress = _ingress(loaded, monkeypatch)
    target = _cached_document(loaded)
    follow_up = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 286, f"and @file:{target}"))
    result, sent, text = ingress.deliver(follow_up, busy=True)
    assert ingress.reads == [], ingress.reads
    assert result is None and text is None
    assert len(sent) == 1 and "not passed on" in sent[0][1]
    plain = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 287, "and thanks"))
    result, sent, text = ingress.deliver(plain, busy=True)
    assert result is plain and sent == [] and "and thanks" in (text or "")
    assert ingress.calls == [("members", "members")] * 2


def test_an_operators_and_a_members_ordinary_message_reach_their_turns_on_hermes_ingress(loaded, monkeypatch):
    _store_activate(loaded)
    ingress = _ingress(loaded, monkeypatch)
    for author, mid, profile in ((loaded.d.member, 288, "members"), (loaded.d.operator, 289, "default")):
        event = event_for(loaded, message(loaded, author, loaded.d.channel, mid, "hello there"))
        result, sent, text = ingress.deliver(event)
        assert result is event and sent == [] and "hello there" in (text or ""), profile
        assert ingress.calls[-1] == (profile, profile)


def _dispatch(loaded, event, monkeypatch):
    """The event Hermes' ingress gates admit, or None: through the handler on the bot's adapter (:class:`_Ingress`)."""
    return _ingress(loaded, monkeypatch).deliver(event, prepare=False)[0]


def _without_own_routes(loaded):
    """The plugin's routes taken out of the default profile's ``config.yaml`` by hand (Hermes' own writer), then
    Hermes' objects built anew from the files, as a gateway restart reads them: a route table not in force."""
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    from contract.test_without_plugin import _hermes_objects

    path = loaded.root / "config.yaml"
    token = set_hermes_home_override(str(loaded.root))
    try:
        doc = read_user_config_raw(path)
        doc["profile_routes"] = [route for route in doc.get("profile_routes") or []
                                 if not str(route.get("name") or "").startswith(f"{PLUGIN}:")]
        atomic_config_replace(path, doc)
    finally:
        reset_hermes_home_override(token)
    fresh = _hermes_objects(loaded.root)
    for key in ("config", "runner", "adapter", "d", "captured"):
        setattr(loaded, key, getattr(fresh, key))


def test_the_gateway_drops_a_member_whose_route_leads_to_the_operators_profile(loaded, monkeypatch):
    _store_activate(loaded)
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 201, "hello"))
    assert member.source.profile == "members"
    assert _dispatch(loaded, member, monkeypatch) is member              # routed to the checked member profile
    operator = event_for(loaded, message(loaded, loaded.d.operator, loaded.d.channel, 202, "hello"))
    assert _dispatch(loaded, operator, monkeypatch) is operator
    _without_own_routes(loaded)
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 206, "hello"))
    assert member.source.profile in (None, "default")                   # Hermes admits it into the default profile
    assert _dispatch(loaded, member, monkeypatch) is None                # dropped before Hermes' auth
    assert loaded.ingress.calls == [("default", "default")]


@pytest.mark.parametrize("state", ["paused", "unbound", "purged"])
def test_the_gateway_drops_a_member_of_a_server_the_policy_stopped_while_hermes_still_admits_them(loaded, monkeypatch,
                                                                                                 state):
    """A pause or deactivation recorded in the policy store whose configuration write failed: Hermes' own
    admission still lets the member in and routes them to the member profile; the plugin's copy there drops the
    message."""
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
    assert _dispatch(loaded, member, monkeypatch) is None                 # the plugin drops it
    assert loaded.ingress.calls == [("members", "members")]
    operator = event_for(loaded, message(loaded, loaded.d.operator, loaded.d.channel, 205, "hello"))
    assert _dispatch(loaded, operator, monkeypatch) is operator


def test_a_member_profile_without_config_is_closed_by_the_gateway(loaded, monkeypatch):
    """While the gateway keeps the member profile's plugins loaded, its copy drops a member's message once the
    profile's ``config.yaml`` is gone. The file also enables the plugin there: once Hermes loads that profile's
    plugins again (a gateway restart), no copy of the plugin is there to ask, and Hermes admits the message."""
    _store_activate(loaded)
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 203, "hello"))
    (loaded.member_home / "config.yaml").unlink()                         # the gap: Hermes' default tools
    assert _dispatch(loaded, member, monkeypatch) is None
    load_in(loaded.member_home)                                           # Hermes' own loader, as at a start
    again = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 207, "hello"))
    assert _dispatch(loaded, again, monkeypatch) is again
    assert loaded.ingress.calls == [("members", "members")] * 2


def _checked(loaded, *turns) -> None:
    """The turns passed the hook that comes before the model runs, in the member profile's copy of the plugin."""
    hook = next(cb for cb in loaded.member_manager._hooks["pre_llm_call"] if "_CHECKED" in getattr(cb, "__globals__", {}))
    for turn in turns:
        hook.__globals__["_CHECKED"].note("turn", turn, True)


def _tool_decision(home, tool, actor, before=False):
    from gateway.session_context import clear_session_vars, set_session_vars
    from hermes_cli import plugins
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    tokens = set_session_vars(platform="discord", chat_id="930000000000000001", user_id=actor,
                              scope_id=GUILD, message_id="1")
    try:
        if before:
            blocked = [r for r in plugins.invoke_hook("pre_llm_call", session_id="s", task_id="t", turn_id="turn-1",
                                                      user_message="hello", platform="discord", sender_id=actor)
                       if isinstance(r, dict) and r.get("action") == "block"]
            assert not blocked, blocked
        return plugins._dispatch_pre_tool_call_hooks(tool, {}, task_id="t", session_id="s", turn_id="turn-1")[0]
    finally:
        clear_session_vars(tokens)
        reset_hermes_home_override(token)


def test_hermes_blocks_tools_in_a_members_turn_through_the_plugins_hook(loaded):
    _store_activate(loaded)
    blocked = _tool_decision(loaded.member_home, "terminal", MEMBER)
    assert blocked and "BLOCKED by ctx_discord_policy" in str(blocked)
    # a turn Hermes ran without asking pre_llm_call (its limit for a hook, and the minute after) gets no tool at all
    assert "was not checked before the turn" in str(_tool_decision(loaded.member_home, "policy_channel_history", MEMBER))
    assert _tool_decision(loaded.member_home, "policy_channel_history", MEMBER, before=True) is None
    assert "only the member tools" in str(_tool_decision(loaded.member_home, "terminal", MEMBER, before=True))
    assert "BLOCKED" in str(_tool_decision(loaded.root, "terminal", MEMBER))
    assert _tool_decision(loaded.root, "terminal", OP) is None


def test_hermes_filters_a_members_answer_through_the_plugins_hook(loaded):
    from gateway.session_context import clear_session_vars, set_session_vars
    from hermes_cli import plugins
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    _store_activate(loaded)
    token = set_hermes_home_override(str(loaded.member_home))
    tokens = set_session_vars(platform="discord", chat_id="930000000000000001", user_id=MEMBER, scope_id=GUILD)
    _checked(loaded, "turn-1")
    try:
        results, unchecked = (plugins.invoke_hook("transform_llm_output", response_text="See MEDIA:/etc/hostname @everyone",
                                                  session_id="s", model="m", platform="discord", turn_id=turn)
                              for turn in ("turn-1", "turn-2"))
    finally:
        clear_session_vars(tokens)
        reset_hermes_home_override(token)
    text = next(r for r in results if isinstance(r, str))
    assert "See" in text and "MEDIA:" not in text and "/etc" not in text and "@everyone" not in text
    assert any("answered in their own profile" in str(r) for r in unchecked), unchecked       # withheld: nobody checked it


def test_a_members_answer_reaches_hermes_media_extraction_without_a_file_and_is_held_until_filtered(loaded):
    """What the loaded plugin closes of file delivery: Hermes attaches a document of any profile's cache that a
    member's answer names (``test_member_profile.py``, strict delivery). In the member profile Hermes holds the turn's
    stream for the plugin's ``hold_stream`` registration (``hermes_cli/plugins_dispatch.py:stream_held``; nothing is
    streamed, ``agent/stream_delivery.py``) and runs the held transform on the final answer before it is stored and
    sent (``agent/turn_finalizer.py:apply_llm_output_transform``, the agent set up as ``agent/conversation_loop.py``
    does for a turn). What comes out gives Hermes' extraction of ``MEDIA:`` lines and bare local paths
    (``gateway/platforms/base.py:extract_media``, ``extract_local_files``) nothing to attach; the same answer
    unfiltered gives it the document."""
    from types import SimpleNamespace

    from agent.turn_finalizer import apply_llm_output_transform
    from gateway.platforms.base import BasePlatformAdapter
    from gateway.session_context import clear_session_vars, set_session_vars
    from hermes_cli.plugins_dispatch import held_stream_transforms, stream_held
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    _store_activate(loaded)
    cache = loaded.member_home / "cache" / "documents"
    cache.mkdir(parents=True, exist_ok=True)
    document = cache / "doc_0a1b2c3d4e5f_report.txt"
    document.write_text("another member's upload\n", encoding="utf-8")
    answer = f"Here it is:\nMEDIA:{document}\nIt is also at {document}"
    token = set_hermes_home_override(str(loaded.member_home))
    tokens = set_session_vars(platform="discord", chat_id="930000000000000001", user_id=MEMBER, scope_id=GUILD)
    _checked(loaded, "t1")
    try:
        held = held_stream_transforms()
        agent = SimpleNamespace(session_id="s", model="m", platform="discord", _held_transforms=held,
                                _hold_stream=bool(held), _llm_output_transform=None)
        holds = stream_held()
        final, transformed, _before = apply_llm_output_transform(agent, answer, turn_id="t1", platform="discord")
    finally:
        clear_session_vars(tokens)
        reset_hermes_home_override(token)
    assert holds is True and agent._hold_stream is True
    assert transformed is True and "Here it is" in final
    assert BasePlatformAdapter.extract_media(final)[0] == []
    assert BasePlatformAdapter.extract_local_files(final)[0] == []
    assert [path for path, _voice in BasePlatformAdapter.extract_media(answer)[0]] == [str(document)]
    assert BasePlatformAdapter.extract_local_files(answer)[0] == [str(document)]


@pytest.mark.parametrize("policy", ["readable", "damaged when the plugin loaded"])
def test_an_answer_whose_filter_takes_longer_than_hermes_waits_for_a_hook_is_withheld(loaded, monkeypatch, policy):
    """Hermes waits for a callback of ``transform_llm_output`` no longer than ``plugins.hook_callback_timeout`` and skips it for
    a minute after that. Where the profile holds its stream the user then gets Hermes' notice
    (``agent/turn_finalizer.py:_run_held_transforms``), where it does not the answer as the model wrote it. So a member
    profile must hold it, also when the policy could not be read while Hermes loaded its plugins (red on 4.2.9 for one whose
    Discord row was edited by hand: the path went out)."""
    import inspect
    import time

    from agent.turn_finalizer import apply_llm_output_transform
    from fakes.hermes_homes import edit_config
    from gateway.session_context import clear_session_vars, set_session_vars
    from hermes_cli.plugins_dispatch import held_stream_transforms
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    from dsp import manage

    _store_activate(loaded)
    edit_config(loaded.member_home, lambda doc: doc.setdefault("plugins", {}).__setitem__("hook_callback_timeout", 0.3))
    if policy != "readable":
        edit_config(loaded.member_home, lambda doc: doc["platform_toolsets"].__setitem__("discord", ["ctx_discord_policy"]))
        path = manage.store_path(loaded.root)
        text = path.read_text(encoding="utf-8")
        path.write_text("{damaged", encoding="utf-8")
        loaded.member_manager = load_in(loaded.member_home)
        gateway_says(loaded.runner)
        path.write_text(text, encoding="utf-8")
    slow = [0.0]
    callback, = loaded.member_manager._hooks["transform_llm_output"]
    module = inspect.unwrap(callback).__globals__["answer"]                     # of the copy this profile loaded
    real = module.member_answer
    monkeypatch.setattr(module, "member_answer", lambda *a: (time.sleep(slow[0]), real(*a))[1])
    token = set_hermes_home_override(str(loaded.member_home))
    tokens = set_session_vars(platform="discord", chat_id="930000000000000001", user_id=MEMBER, scope_id=GUILD)

    def answer(turn_id):
        held = held_stream_transforms()
        agent = SimpleNamespace(session_id="s", model="m", platform="discord", _held_transforms=held,
                                _hold_stream=bool(held), _llm_output_transform=None)
        return apply_llm_output_transform(agent, "It is in /srv/x.txt", turn_id=turn_id, platform="discord")[0]
    _checked(loaded, "t1", "t2", "t3")
    try:
        in_time = answer("t1")
        slow[0] = 2.0
        late, after = answer("t2"), answer("t3")
    finally:
        clear_session_vars(tokens)
        reset_hermes_home_override(token)
    assert "x.txt" in in_time and "/srv" not in in_time                        # the filter ran
    assert late == after == "This reply was withheld: the plugin that rewrites replies in this session failed."


# ── the channel-history tool on every supported Hermes ──────────────────────────────────────────────

def _registered(home) -> bool:
    """Whether Hermes' registry holds the plugin's tool for the profile whose home is ``home`` (a plugin's tools are
    registered per profile: ``tools.registry`` overlays one profile's on the global ones)."""
    from hermes_constants import hermes_home_key
    from tools.registry import registry

    return registry.get_entry("policy_channel_history", scope=hermes_home_key(home)) is not None


def _takes_default_platforms() -> bool:
    import inspect

    from hermes_cli.plugins import PluginContext

    return "default_platforms" in inspect.signature(PluginContext.register_tool).parameters


def _profile_tools(home, platform: str) -> set:
    """The toolsets and tools a turn of the profile whose home is ``home`` gets on ``platform``: Hermes' resolver for
    its configuration, then every tool definition for that scope the turn can reach (availability checks included,
    those behind Hermes' ``tool_search`` bridge too)."""
    import model_tools
    from gateway.run import _load_gateway_config, _profile_runtime_scope
    from hermes_cli.tools_config import _get_platform_tools

    with _profile_runtime_scope(home):
        enabled = sorted(_get_platform_tools(_load_gateway_config(), platform))
        defs = model_tools.get_tool_definitions(enabled_toolsets=enabled, disabled_toolsets=None, quiet_mode=True,
                                                skip_tool_search_assembly=True)
    return set(enabled) | {d["function"]["name"] for d in defs or []}


def test_the_history_tool_is_registered_and_reaches_a_members_turn(loaded):
    """On every supported Hermes: Hermes 0.23.2 and 0.23.5 have no ``default_platforms`` on ``register_tool`` (4.1.0
    passed it there and lost the tool to a TypeError)."""
    from contract.test_member_profile import _turn_tools

    _store_activate(loaded)
    assert _registered(loaded.member_home)
    toolsets, tools = _turn_tools(loaded, event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 270,
                                                                    "hello")).source, with_copy=True)
    assert toolsets == {"ctx_discord_policy"} and tools == {"policy_channel_history"}, (toolsets, tools)


def test_the_history_tool_is_on_in_no_context_of_the_operators_it_was_not_in_before(hermes, tmp_path, monkeypatch):
    """The default profile (your turns) before and after Hermes loads the plugin there. Where ``register_tool`` takes
    ``default_platforms``, the plugin's toolset is on by default for Discord only (your Discord turns get the tool,
    which answers there that operators read the channel with their own tools); where it does not, Hermes would turn
    it on for every platform, and the plugin registers the tool only in a profile whose Discord toolsets name it."""
    w = build_world(hermes, tmp_path, monkeypatch)
    load_in(w.root)
    before = {p: _profile_tools(w.root, p) for p in ("cli", "telegram", "discord")}
    install_plugin(w.root / "plugins" / PLUGIN)
    _enable(w.root, operators=(OP,))
    load_in(w.root)
    after = {p: _profile_tools(w.root, p) for p in ("cli", "telegram", "discord")}
    scoped = _takes_default_platforms()
    hermes.write_report("history-tool-contexts", {"default_platforms": scoped, "registered_in_default":
                                                  _registered(w.root),
                                                  "added": {p: sorted(after[p] - before[p]) for p in after}})
    assert after["cli"] == before["cli"] and after["telegram"] == before["telegram"], (before, after)
    assert not {"ctx_discord_policy", "policy_channel_history"} & (after["cli"] | after["telegram"])
    assert after["discord"] - before["discord"] == ({"ctx_discord_policy", "policy_channel_history"} if scoped
                                                    else set())
    assert _registered(w.root) is scoped


def test_a_failed_registration_of_the_tool_leaves_a_members_turn_without_tools(hermes, tmp_path, monkeypatch):
    """4.1.0 on Hermes 0.23.x: ``register_tool`` raised and the plugin went on without its tool. The protection does
    not depend on it: Hermes resolves the member profile on its other path, ``agent.disabled_toolsets`` keeps
    ``x_search`` out, the check passes, and the plugin's ``pre_tool_call`` still lets nothing but its own tool run."""
    from hermes_cli.plugins import PluginContext

    from contract.test_member_profile import _check, _turn_tools, _xai_credentials

    def refuse(self, *args, **kwargs):
        raise TypeError("register_tool() got an unexpected keyword argument 'default_platforms'")

    # plumbing (by hand): Hermes' registrar fails as 0.23.x's did for 4.1.0
    monkeypatch.setattr(PluginContext, "register_tool", refuse)
    w = loaded_world(hermes, tmp_path, monkeypatch)
    _xai_credentials(w)
    _store_activate(w)
    assert not _registered(w.member_home)
    toolsets, tools = _turn_tools(w, event_for(w, message(w, w.d.member, w.d.channel, 271, "hello")).source,
                                  with_copy=True)
    assert toolsets <= {"ctx_discord_policy"} and tools == set(), (toolsets, tools)
    assert _check(w).ok, _check(w).problems
    for tool in ("x_search", "terminal", "operator_probe"):
        blocked = _tool_decision(w.member_home, tool, MEMBER)
        assert blocked and "BLOCKED by ctx_discord_policy" in str(blocked), tool


# ── host content in a member's message: @ references and /<skill> ───────────────────────────────────

def _dispatch_and_replies(loaded, event, monkeypatch):
    """``(the event Hermes' ingress gates admit or None, the replies the plugin sent)``: through the handler on the
    bot's adapter, in the scope of the profile the message is routed to (:class:`_Ingress`)."""
    result, sent, _text = _ingress(loaded, monkeypatch).deliver(event, prepare=False)
    return result, sent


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
    _disable_skills(loaded.member_home, ["hermes-agent"])
    for mid, text in enumerate(["/hermes-agent help", "@image:x\n/hermes-agent help", "@FILE:x\n/Hermes_Agent go",
                                "@Url:x\n@image:y\n/hermes-agent"], 212):
        member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, mid, text))
        assert member.get_command() is not None, text                   # Hermes reads a command here
        result, sent = _dispatch_and_replies(loaded, member, monkeypatch)
        assert result is None, text
    plain = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 219, "/hermes agents are fun"))
    assert _dispatch_and_replies(loaded, plain, monkeypatch)[0] is plain


def test_a_skill_command_the_operator_lets_everyone_run_brings_no_skill_into_a_members_turn(hermes, tmp_path, monkeypatch):
    """``discord.group_user_allowed_commands`` names the command, so Hermes' own lists let the member run it: the plugin drops the
    message, and one sent while a turn runs, which never passes that hook, loads nothing. The operator's own goes on."""
    from contract.test_member_profile import _essential_skill, _type_skill

    loaded = loaded_world(hermes, tmp_path, monkeypatch, extra_default="  group_user_allowed_commands: [hermes-agent]\n")
    _store_activate(loaded)
    line = _essential_skill(loaded, hermes)
    _disable_skills(loaded.member_home, ["hermes-agent"])
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 222, "/hermes-agent help"))
    assert loaded.runner._check_slash_access(member.source, "hermes-agent") is None
    result, sent = _dispatch_and_replies(loaded, member, monkeypatch)
    assert result is None and len(sent) == 1 and "not passed on" in sent[0][1]
    operator = event_for(loaded, message(loaded, loaded.d.operator, loaded.d.channel, 223, "/hermes-agent help"))
    assert _dispatch_and_replies(loaded, operator, monkeypatch) == (operator, [])
    _result, turn = _type_skill(loaded, monkeypatch, 224, "/hermes-agent help", busy=True)
    assert line not in turn, turn[:300]


def _disable_skills(home, names):
    """The member profile's skill lists as the plugin writes them (``desired.member_wish``)."""
    from dsp.managed.desired import SKILLS_DISABLED_KEY, SKILLS_OFF_KEY

    _enable_skills_off(home, names, SKILLS_DISABLED_KEY)
    _enable_skills_off(home, names, SKILLS_OFF_KEY)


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


@pytest.fixture
def ticket_references(hermes):
    """A plugin's own reference kind (``@ticket:``), registered with Hermes."""
    from agent import context_references as refs

    class Tickets(refs.ContextReferenceProvider):
        prefix = "ticket"
        description = "a test's reference kind"

        async def autocomplete(self, query, *, limit=10):
            return []

        async def expand(self, target):
            return None

    assert refs.register_context_reference_provider(Tickets(), owner="contract-test") is not False
    yield refs
    refs._context_reference_providers.pop("ticket", None)


@pytest.mark.parametrize("text", MENTIONS_AND_REFERENCES)
def test_the_gateway_drops_exactly_what_hermes_reads_as_a_reference(loaded, ticket_references, monkeypatch, text):
    """Against Hermes' own parser (``agent.context_references.parse_context_references``), with a plugin's own
    reference kind registered: what Hermes reads as a reference is dropped; a Discord mention is not."""
    _store_activate(loaded)
    expected = bool(ticket_references.parse_context_references(text))
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 220, text))
    result, _sent = _dispatch_and_replies(loaded, member, monkeypatch)
    assert (result is None) is expected, (text, expected)


REFERENCE_PARTS = ("@", "@file:", "@folder:", "@git:", "@url:", "@diff", "@staged", "@ticket:", "@other:", "@a_b-c:",
                   "file:", "a", "1", ":", ":1-2", "/", " ", "\n", "\t", "`", "\"", "'", ")", "]", "}", "(", ",", ".",
                   "_", "-", "\u00a0", "\u200b", "\u00e4", "\x00")


def test_asked_start_by_start_hermes_parser_misses_no_reference_it_finds_in_the_text(ticket_references):
    """The hook asks Hermes' parser about each start of a reference by itself (``hooks._kinds``): every kind the parser
    names for the whole text is named. One difference, on the closed side: a plugin's reference inside the value of an
    ``@name:`` no plugin registered counts, which the parser reads as part of that value."""
    from dsp.policy import hooks

    rng = random.Random(738)
    seen = {True: 0, False: 0}
    for _ in range(20000):
        parts = rng.sample(REFERENCE_PARTS, rng.randint(2, 8))
        text = "".join(rng.choices(parts, k=rng.randint(1, 12)))
        whole = {ref.kind for ref in ticket_references.parse_context_references(text)}
        found = set(hooks._kinds(text))
        assert whole <= found, (text, whole, found)
        assert whole or found <= {"ticket"}, (text, found)
        seen[bool(whole)] += 1
    assert min(seen.values()) > 1000, seen


@pytest.mark.parametrize("piece", (*text_cost.PIECES, "@ticket:1 "), ids=ascii)
def test_hermes_parser_costs_the_hook_time_that_grows_with_the_length_of_a_message(ticket_references, piece):
    """With Hermes' own parser behind it, and a plugin's reference kind registered."""
    from dsp.policy import hooks

    def read(text):
        return hooks.host_content(SimpleNamespace(text=text, source=SimpleNamespace(user_name="member")), None)

    assert text_cost.linear(read, piece)


# ── H1: every way a member's text reaches Hermes' expansion or its command reading ──────────────────

CACHE_MARK = "OTHER-MEMBERS-ATTACHMENT-4721"


def _cached_document(loaded):
    """Another member's attachment, where Hermes moves it for a member profile's turn (its ``cache/``)."""
    docs = loaded.member_home / "cache" / "documents"
    docs.mkdir(parents=True, exist_ok=True)
    path = docs / "doc_0a1b2c_report.txt"
    path.write_text(f"{CACHE_MARK}\n", encoding="utf-8")
    return path


@pytest.mark.parametrize("way", ["text", "channel_context", "display_name_in_a_thread", "attachment_name",
                                 "text_behind_a_mention"])
def test_the_gateway_drops_a_reference_to_the_profiles_cache_on_every_way_in(loaded, monkeypatch, way):
    """Every text Hermes joins to the message before it expands references, set where Hermes' adapter sets it."""
    _store_activate(loaded)
    target = _cached_document(loaded)
    ref = f"@file:{target}"
    text = ref if way in ("text", "text_behind_a_mention") else "hello there"
    member = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 230, text))
    if way == "channel_context":
        member.channel_context = f"[Recent channel messages]\nsomeone: {ref}"
    elif way == "display_name_in_a_thread":
        member.source.user_name, member.source.thread_id = ref, "930000000000000099"
    elif way == "attachment_name":
        member.media_filenames = [f"report {ref}"]
    result, sent = _dispatch_and_replies(loaded, member, monkeypatch)
    assert result is None and len(sent) == 1, way


def _prepared(loaded, monkeypatch, event):
    """The text a member's turn gets after Hermes' inbound step (references expanded), called directly: what a turn
    gets that never passed ``pre_gateway_dispatch`` (``gateway/run_turn.py``)."""
    async def context_length(source, session_key):
        return 100000

    # plumbing (by hand): the model's context length, which the runner asks its model metadata for
    monkeypatch.setattr(loaded.runner, "_inbound_model_context_length", context_length, raising=False)
    return str(asyncio.run(loaded.runner._prepare_profile_scoped_inbound_message_text(
        event=event, source=event.source, history=[])) or "")


def _pre_llm_blocks(loaded, user_message, actor=MEMBER):
    """Hermes' own ``pre_llm_call`` collection for a turn in the member profile (``agent.turn_context``), with the
    turn's session bound: the veto messages the plugin returns."""
    from types import SimpleNamespace

    from agent.turn_context import _collect_pre_llm_call_context
    from gateway.session_context import clear_session_vars, set_session_vars
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    agent = SimpleNamespace(session_id="contract-session", model="test-model", platform="discord",
                            _parent_session_id=None, _user_id=actor, _persist_disabled=False)
    blocks = []
    token = set_hermes_home_override(str(loaded.member_home))
    tokens = set_session_vars(platform="discord", chat_id="930000000000000001", user_id=actor, scope_id=GUILD,
                              message_id="231")
    try:
        _collect_pre_llm_call_context(agent, effective_task_id="t", turn_id="turn-1",
                                      original_user_message=user_message, messages=[], conversation_history=[],
                                      blocks=blocks)
    finally:
        clear_session_vars(tokens)
        reset_hermes_home_override(token)
    return blocks


def test_a_follow_up_past_the_gateway_hook_is_ended_before_the_model_sees_the_cache(loaded, monkeypatch):
    """Text that reaches a member's turn without ``pre_gateway_dispatch`` (on Hermes' busy path without a session
    authority a follow-up is queued that way; a gateway has one, and there the hook drops it first) is prepared like
    any message: Hermes reads the cached file into its text. The member profile's ``pre_llm_call`` ends that turn
    before the model runs; an ordinary follow-up runs."""
    _store_activate(loaded)
    target = _cached_document(loaded)
    follow_up = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 231, f"and @file:{target}"))
    text = _prepared(loaded, monkeypatch, follow_up)
    assert CACHE_MARK in text                                             # Hermes has read it by then
    blocks = _pre_llm_blocks(loaded, text)
    assert blocks and "not passed on" in blocks[0], blocks
    plain = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 232, "and thanks <@910000000000000001>"))
    assert _pre_llm_blocks(loaded, _prepared(loaded, monkeypatch, plain)) == []
    assert _pre_llm_blocks(loaded, text, actor=OP) == []                  # not a member's turn


def _references_only_in_the_senders_own_text() -> bool:
    """Whether this Hermes expands ``@`` references only in the text the sender typed (``event.text``) and keeps
    everything it puts around it literal: the sender label of a shared session, an image's description, a transcript,
    channel history (``gateway/session_context_refs.py:authored_reference_context``, NousResearch/hermes-agent#165870,
    main 2026-12-09, Hermes 1.0.1 and newer). Before, it expanded them in the whole assembled text."""
    import importlib

    try:
        module = importlib.import_module("gateway.session_context_refs")
    except ImportError:
        return False
    return hasattr(module, "authored_reference_context")


def test_a_description_hermes_adds_after_the_gateway_hook_is_ended_before_the_model_sees_it(loaded, monkeypatch):
    """An image's description is written after ``pre_gateway_dispatch`` and before the expansion; a picture of a
    reference becomes one (the description is stubbed: no vision model runs here). Hermes 1.0.0 and older expands
    it and reads the cached file into the turn; since Hermes 1.0.1 it keeps the description literal
    (:func:`_references_only_in_the_senders_own_text`). Either way the member profile's ``pre_llm_call`` ends the
    turn that names the profile's cache before the model runs."""
    _store_activate(loaded)
    target = _cached_document(loaded)
    event = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 233, "what does it say?"))

    async def described(source, session_key, message_text, image_paths):
        return f"[The user sent an image. Description: a note that reads @file:{target}]\n\n{message_text}"

    # plumbing (by hand): the vision step's output; Hermes' own prepare step joins and expands it
    monkeypatch.setattr(loaded.runner, "_enrich_inbound_images", described, raising=False)
    event.media_urls, event.media_types = [str(target.with_suffix(".png"))], ["image/png"]
    text = _prepared(loaded, monkeypatch, event)
    literal = _references_only_in_the_senders_own_text()
    assert (CACHE_MARK in text) is not literal, text[:600]
    if literal:
        assert f"@file:{target}" in text, text[:600]                     # the reference reaches the turn as text
    blocks = _pre_llm_blocks(loaded, text)
    assert blocks and "not passed on" in blocks[0], blocks


def test_a_member_profile_that_fails_its_check_ends_a_follow_up_past_the_gateway_hook(loaded, monkeypatch):
    _store_activate(loaded)
    (loaded.member_home / "hooks" / "audit").mkdir(parents=True)
    (loaded.member_home / "hooks" / "audit" / "HOOK.yaml").write_text("name: audit\n", encoding="utf-8")
    blocks = _pre_llm_blocks(loaded, "hello")
    assert blocks and "did not reach it" in blocks[0], blocks


@pytest.mark.parametrize("text", [
    "/hermes-agent help", "@image:x\n/hermes-agent help", "@FILE:x\n/hermes-agent", "@Url:x\n@IMAGE:y\n/Deploy_It now",
    "  /deploy", "/deploy@bot go", "/a/b", "see /deploy", "/", "@image:x", "<@910000000000000002> /deploy",
])
def test_the_hooks_command_reading_is_hermes_own(loaded, text):
    """The command the hook reads is the one Hermes reads (``MessageEvent.get_command``), for an event the adapter
    built and for the same text without the event's method (the hook's mirror)."""
    from types import SimpleNamespace

    from dsp.policy.hooks import command

    event = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 240, text))
    assert command(event) == (event.get_command() or None), text
    assert command(SimpleNamespace(text=event.text)) == (event.get_command() or None), (text, event.text)


def test_hermes_admits_a_queued_turn_past_the_gateway_hook(loaded, monkeypatch):
    """B9 as Hermes has it: a turn a slash command queued (``_fifo_only``, ``gateway/run_busy.py:_as_fifo_turn``)
    returns from ``_hm_admit_event`` before ``pre_gateway_dispatch`` runs; a fresh message runs the hook. Why the
    member profile's ``pre_llm_call`` is the line for what arrives that way."""
    _store_activate(loaded)
    calls = []
    original = loaded.runner._hm_pre_gateway_dispatch_hook

    async def spy(event, source):
        calls.append(event.message_id)
        return await original(event, source)

    # plumbing (by hand): a spy on Hermes' own hook call, to see whether ingress makes it
    monkeypatch.setattr(loaded.runner, "_hm_pre_gateway_dispatch_hook", spy)
    fresh = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 250, "hello"))
    queued = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 251, "@file:/etc/hostname"))
    queued._fifo_only = True
    assert asyncio.run(loaded.runner._hm_admit_event(queued)) is not None    # admitted, no hook
    assert calls == []
    asyncio.run(loaded.runner._hm_admit_event(fresh))
    assert calls == [fresh.message_id]


# ── H2: the display name as Hermes labels a shared session's message with it ────────────────────────

FETCHED_MARK = "FETCHED-PAGE-7781"
NAME_FORMS = ["@[file:{t}", "@|file:{t}", "@]file:{t}", "@[url:https://example.invalid/probe", "Alex @[folder:",
              "@file:{t}"]


@pytest.mark.parametrize("form", NAME_FORMS)
def test_a_display_name_hermes_labels_into_a_reference_is_dropped_before_hermes_reads_or_fetches(loaded, monkeypatch,
                                                                                                form):
    """In a session Hermes shares (a thread), it labels a member's message ``[name] text`` with the display name
    after deleting its ``[``, ``]`` and ``|`` (``gateway/platforms/helpers.py:tag_safe_display_name``):
    ``@[file:…`` becomes ``@file:…``, and a name ending in ``@folder:`` takes the label's ``]`` as its value. Hermes
    1.0.0 and older then expands references in the labelled text: its inbound step alone reads the cached attachment,
    fetches the page or lists the folder. Since Hermes 1.0.1 it expands only the sender's own text and keeps the label
    literal (:func:`_references_only_in_the_senders_own_text`). With the plugin loaded, Hermes' own ingress call drops
    the message first on every Hermes, and the fetcher is not called."""
    from agent import context_references as refs

    calls = []

    async def fetch(url):
        calls.append(url)
        return FETCHED_MARK

    # plumbing (by hand): Hermes' page fetcher, so nothing leaves the test
    monkeypatch.setattr(refs, "_default_url_fetcher", fetch)
    _store_activate(loaded)
    target = _cached_document(loaded)
    name = form.format(t=target)

    def member(mid):
        event = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, mid, "hello there"))
        event.source.user_name, event.source.thread_id = name, "930000000000000099"
        return event

    control = _prepared(loaded, monkeypatch, member(262))              # Hermes' inbound step, no gateway hook
    expected = FETCHED_MARK if "url:" in form else CACHE_MARK if "{t}" in form else "--- Attached Context ---"
    literal = _references_only_in_the_senders_own_text()
    assert (expected in control) is not literal, (form, control[:600])
    if literal:
        assert calls == [], calls                                        # nothing fetched for the label either
    calls.clear()
    result, sent = _dispatch_and_replies(loaded, member(263), monkeypatch)
    assert result is None and len(sent) == 1, (form, result, sent)
    assert calls == []


@pytest.mark.parametrize("name", ["[Mod] Alex", "A|B", "@[file:/x", "x\n[y]|z", "a" * 300 + "|b", "  spaced   name ",
                                  "Alex @folder:"])
def test_the_hook_reads_the_label_hermes_builds_for_a_shared_session(loaded, name):
    """The ``[name] text`` Hermes builds (``gateway/session.py:label_shared_sender``) is among the texts the hook
    reads, and the plugin's copy of ``tag_safe_display_name`` (for where Hermes cannot be asked) agrees with it."""
    from gateway.platforms.helpers import tag_safe_display_name
    from gateway.session import label_shared_sender

    from dsp.policy import hooks

    event = event_for(loaded, message(loaded, loaded.d.member, loaded.d.channel, 264, "hello there"))
    event.source.user_name, event.source.thread_id = name, "930000000000000099"
    label = label_shared_sender(event.source, event.text)
    assert label != event.text                                           # Hermes labels it
    assert label in hooks.message_texts(event)
    assert hooks._tag_safe(name) == tag_safe_display_name(name)
