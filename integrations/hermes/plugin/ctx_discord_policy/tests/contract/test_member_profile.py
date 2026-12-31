"""What reaches a member's turn from the host, on the configuration the plugin writes, through Hermes' own code.

The home is the one ``test_without_plugin.build_world`` builds (the plugin's configuration written by its
manager, the plugin itself not loaded). Every assertion goes through Hermes:

* a member's ``@`` references: ``GatewayRunner._prepare_profile_scoped_inbound_message_text`` (the inbound step
  that expands them, in the routed profile's scope) on an event the Discord adapter built;
* the system prompt's memory and context-file parts: ``agent.agent_init._init_memory`` with the configuration
  the agent reads in the routed scope (``load_config_readonly``), then ``agent.system_prompt._memory_parts`` and
  ``_context_files_part`` (what ``_build_system_prompt`` joins);
* a profile Hermes creates or clones: ``hermes_cli.profile_provision.provision_profile`` (what
  ``hermes profile create`` runs), then the plugin's own check and configuration manager.

``$HOME`` is a folder of the test (``monkeypatch``): the gateway's home without ``terminal.cwd``. Nothing in the
real home is read or written. The red tests show each rule is needed: without it, the host content arrives.
"""

from __future__ import annotations

import asyncio
import os
import subprocess
import time
from pathlib import Path
from types import SimpleNamespace
from typing import Optional

import pytest

from contract.test_without_plugin import (GUILD, OP, _forget_plugin_modules, build_world, event_for, install_in,
                                          message, turn_toolsets)

HOME_MARK = "HOST-HOME-NOTES-4711"
AGENTS_MARK = "HOST-AGENTS-MD-4712"
CLAUDE_MARK = "HOST-CLAUDE-MD-4713"
PARENT_MARK = "PARENT-REPO-AGENTS-4714"
DIFF_MARK = "PARENT-REPO-DIFF-4715"
MEMORY_MARK = "MEMBER-HOME-MEMORY-4716"
USER_MARK = "MEMBER-HOME-USER-4717"


def _test_home(tmp_path: Path, monkeypatch) -> Path:
    """``$HOME`` of this test, with notes and context files a member must never see."""
    home = tmp_path / "gateway-home"
    home.mkdir()
    (home / "notes.md").write_text(f"# notes\n{HOME_MARK}\n", encoding="utf-8")
    (home / "AGENTS.md").write_text(f"# agents\n{AGENTS_MARK}\n", encoding="utf-8")
    (home / "CLAUDE.md").write_text(f"# claude\n{CLAUDE_MARK}\n", encoding="utf-8")
    monkeypatch.setenv("HOME", str(home))
    return home


def _parent_repository(tmp_path: Path) -> None:
    """A git checkout the Hermes home lives in (a compose folder, a versioned home): an AGENTS.md at its root and
    a change not yet committed. Staged, then changed again, so ``git diff`` shows it without any commit."""
    subprocess.run(["git", "init", "-q", str(tmp_path)], check=True)
    (tmp_path / "AGENTS.md").write_text(f"# parent\n{PARENT_MARK}\n", encoding="utf-8")
    (tmp_path / "tracked.txt").write_text("first\n", encoding="utf-8")
    subprocess.run(["git", "-C", str(tmp_path), "add", "tracked.txt"], check=True)
    (tmp_path / "tracked.txt").write_text(f"first\n{DIFF_MARK}\n", encoding="utf-8")


def _member_memories(w) -> None:
    folder = w.root / "profiles" / "members" / "memories"
    folder.mkdir(parents=True, exist_ok=True)
    (folder / "MEMORY.md").write_text(f"{MEMORY_MARK}\n", encoding="utf-8")
    (folder / "USER.md").write_text(f"{USER_MARK}\n", encoding="utf-8")


def _prepare(w, monkeypatch, mid: int, text: str) -> str:
    """The text a member's turn gets for ``text`` after Hermes' inbound step (references expanded)."""
    event = event_for(w, message(w, w.d.member, w.d.channel, mid, text))
    assert w.runner._profile_name_for_source(event.source) == "members"

    async def context_length(source, session_key):
        return 100000

    # plumbing (by hand): the model's context length, which the runner asks its model metadata for
    monkeypatch.setattr(w.runner, "_inbound_model_context_length", context_length, raising=False)
    return str(asyncio.run(w.runner._prepare_profile_scoped_inbound_message_text(
        event=event, source=event.source, history=[])) or "")


def _prompt_parts(w, mid: int) -> tuple[str, str]:
    """``(memory part, context-file part)`` of the system prompt of a member's turn."""
    from agent.agent_init import _init_memory
    from agent.system_prompt import _context_files_part, _memory_parts
    from gateway.run import _profile_runtime_scope
    from hermes_cli.config import load_config_readonly

    event = event_for(w, message(w, w.d.member, w.d.channel, mid, "hello"))
    home = w.runner._resolve_profile_home_for_source(event.source)
    with _profile_runtime_scope(home):
        agent = SimpleNamespace(enabled_toolsets=["ctx_discord_policy"], disabled_toolsets=[], platform="discord",
                                skip_context_files=False, memory_agent_context=None, _session_db=None,
                                session_id="contract-session")
        _init_memory(agent, load_config_readonly(), False, "discord")
        memory = "\n".join(p for p in _memory_parts(agent) if p)
        context = "\n".join(p for p in _context_files_part(agent, None, True) if p)
    return memory, context


def _edit_member_config(w, change) -> None:
    """Change the member profile's config.yaml through Hermes' own reader and writer."""
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    home = w.root / "profiles" / "members"
    token = set_hermes_home_override(str(home))
    try:
        doc = read_user_config_raw(home / "config.yaml")
        change(doc)
        atomic_config_replace(home / "config.yaml", doc)
    finally:
        reset_hermes_home_override(token)


def _without(*keys):
    def change(doc):
        for dotted in keys:
            section, key = dotted.split(".")
            if isinstance(doc.get(section), dict):
                doc[section].pop(key, None)
                if not doc[section]:
                    doc.pop(section)
    return change


def _workspace(w) -> Path:
    return w.root / "profiles" / "members" / "ctx_discord_policy" / "workspace"


def _clear_bridged_env(monkeypatch) -> None:
    """Hermes' gateway loader bridges config.yaml into the process environment; a later run of the plugin's
    manager in the same process would read it as an operator's override."""
    monkeypatch.setenv("DISCORD_BOT_TOKEN", "")
    for name in ("DISCORD_ALLOWED_ROLES", "DISCORD_ALLOWED_USERS", "DISCORD_HISTORY_BACKFILL", "GATEWAY_ALLOWED_USERS",
                 "GATEWAY_ALLOW_ALL_USERS", "DISCORD_ALLOW_ALL_USERS"):
        monkeypatch.delenv(name, raising=False)


def _apply_again(w, monkeypatch) -> None:
    """The plugin's configuration manager, run again on the same desired state (an upgrade's Apply)."""
    from dsp.capabilities import Capabilities
    from dsp.managed.apply import apply
    from dsp.managed.desired import Desired, Server
    from dsp.managed.liveness import GatewayStart

    desired = Desired(operators=(OP,), general_profile="members", caps=Capabilities(),
                      servers=(Server(GUILD, "active", "members", member_roles=(GUILD,), conversation_channels=()),))
    _clear_bridged_env(monkeypatch)
    try:
        report = apply(desired, root=w.root, start=GatewayStart(2, time.time() + 60, ("default", "members")))
        assert report.admitted == [GUILD], (report.pending, report.problems)
    finally:
        _forget_plugin_modules()


# ── F1: a member's @ references ─────────────────────────────────────────────────────────────────────

def test_a_members_file_reference_stays_in_the_profiles_empty_folder(hermes, tmp_path, monkeypatch):
    home = _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    relative = os.path.relpath(home / "notes.md", _workspace(w))
    for mid, text in enumerate(["summarise @file:~/notes.md", f"summarise @file:{home / 'notes.md'}",
                                f"summarise @file:{relative}", "list @folder:~", f"list @folder:{home}"], 301):
        out = _prepare(w, monkeypatch, mid, text)
        assert HOME_MARK not in out, (text, out[:400])
        assert "outside the allowed workspace" in out, (text, out[:400])


def test_red_without_terminal_cwd_a_members_file_reference_reads_the_gateways_home(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _edit_member_config(w, _without("terminal.cwd"))
    out = _prepare(w, monkeypatch, 310, "summarise @file:~/notes.md")
    assert HOME_MARK in out


def _refuses_repositories_of_other_profiles() -> bool:
    """Whether this Hermes refuses git output from a repository that holds another profile's home, the Hermes root
    included, in a turn confined to its own profile (``agent/context_references.py:
    _ensure_git_repo_outside_other_profiles``; Hermes da54787ac75, main 2026-12-08, Hermes 1.0.1 and newer). A
    repository that holds only the member profile's own home it lets through."""
    from agent import context_references

    return hasattr(context_references, "_ensure_git_repo_outside_other_profiles")


# Where the repository a member's @diff could reach lies: around the whole Hermes root (a compose folder, a versioned
# Hermes home), or the member profile's own home (a versioned profile).
REPOSITORIES = ["around_the_hermes_root", "the_member_profiles_home"]


def _repository_at(w, tmp_path: Path, where: str) -> None:
    _parent_repository(tmp_path if where == "around_the_hermes_root" else w.root / "profiles" / "members")


@pytest.mark.parametrize("where", REPOSITORIES)
def test_a_members_diff_shows_nothing_of_a_repository_the_hermes_home_lives_in(hermes, tmp_path, monkeypatch, where):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _repository_at(w, tmp_path, where)
    for mid, text in enumerate(["what changed? @diff", "and staged? @staged", "history @git:3"], 320):
        out = _prepare(w, monkeypatch, mid, text)
        assert DIFF_MARK not in out and "tracked.txt" not in out, (text, out[:400])


@pytest.mark.parametrize("where", REPOSITORIES)
def test_red_without_its_empty_repository_a_members_diff_shows_the_parent_repository(hermes, tmp_path, monkeypatch,
                                                                                     where):
    """Without the working directory's own empty repository, Hermes looks for the nearest one upwards. A repository
    that holds only the member profile's home: its diff reaches the member on every Hermes. One around the whole
    Hermes root: on Hermes 1.0.0 and older too; since Hermes 1.0.1 Hermes refuses it itself, as it holds other
    profiles (:func:`_refuses_repositories_of_other_profiles`)."""
    import shutil

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _repository_at(w, tmp_path, where)
    shutil.rmtree(_workspace(w) / ".git")
    out = _prepare(w, monkeypatch, 330, "what changed? @diff")
    if where == "around_the_hermes_root" and _refuses_repositories_of_other_profiles():
        assert DIFF_MARK not in out and "holds other Hermes profiles" in out, out[:400]
    else:
        assert DIFF_MARK in out, out[:400]


# ── F2: context files ───────────────────────────────────────────────────────────────────────────────

def test_no_context_file_of_the_gateways_home_or_a_parent_repository_reaches_a_member(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    _parent_repository(tmp_path)
    w = build_world(hermes, tmp_path, monkeypatch)
    _memory, context = _prompt_parts(w, 340)
    for mark in (AGENTS_MARK, CLAUDE_MARK, PARENT_MARK):
        assert mark not in context, context[:400]


def test_red_without_terminal_cwd_the_gateways_home_context_file_reaches_a_member(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _edit_member_config(w, _without("terminal.cwd"))
    _memory, context = _prompt_parts(w, 341)
    assert AGENTS_MARK in context


def test_red_without_its_empty_repository_a_parent_repositorys_agents_md_reaches_a_member(hermes, tmp_path,
                                                                                          monkeypatch):
    import shutil

    _test_home(tmp_path, monkeypatch)
    _parent_repository(tmp_path)
    w = build_world(hermes, tmp_path, monkeypatch)
    shutil.rmtree(_workspace(w) / ".git")
    _memory, context = _prompt_parts(w, 342)
    assert PARENT_MARK in context


# ── F6: the member home's memory files ──────────────────────────────────────────────────────────────

def test_the_member_homes_memory_files_stay_out_of_the_system_prompt(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _member_memories(w)
    memory, _context = _prompt_parts(w, 350)
    assert MEMORY_MARK not in memory and USER_MARK not in memory, memory[:400]


def test_red_with_memory_on_the_member_homes_memory_files_reach_the_system_prompt(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _member_memories(w)
    _edit_member_config(w, _without("memory.memory_enabled", "memory.user_profile_enabled"))
    memory, _context = _prompt_parts(w, 351)
    assert MEMORY_MARK in memory and USER_MARK in memory


# ── .env: TERMINAL_* of the member profile ──────────────────────────────────────────────────────────

ELSEWHERE_MARK = "ENV-TERMINAL-CWD-4719"


def _member_dotenv(w, text: str) -> None:
    (w.root / "profiles" / "members" / ".env").write_text(text, encoding="utf-8")


def test_terminal_settings_in_the_profiles_env_do_not_move_its_working_directory(hermes, tmp_path, monkeypatch):
    """Hermes projects the profile's .env TERMINAL_* below config.yaml's terminal: keys
    (tools/terminal_scope.py:169-247): the plugin's terminal.cwd wins over TERMINAL_CWD, and a TERMINAL_ENV
    backend does not move where references and context files resolve."""
    home = _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _member_dotenv(w, f"TERMINAL_ENV=docker\nTERMINAL_CWD={home}\n")
    out = _prepare(w, monkeypatch, 380, "summarise @file:~/notes.md")
    assert HOME_MARK not in out and "outside the allowed workspace" in out, out[:400]
    _memory, context = _prompt_parts(w, 381)
    assert AGENTS_MARK not in context and CLAUDE_MARK not in context


def test_red_without_terminal_cwd_in_the_config_the_envs_terminal_cwd_decides(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    elsewhere = tmp_path / "elsewhere"
    elsewhere.mkdir()
    (elsewhere / "notes.md").write_text(f"{ELSEWHERE_MARK}\n", encoding="utf-8")
    w = build_world(hermes, tmp_path, monkeypatch)
    _edit_member_config(w, _without("terminal.cwd"))
    _member_dotenv(w, f"TERMINAL_CWD={elsewhere}\n")
    out = _prepare(w, monkeypatch, 382, "summarise @file:notes.md")
    assert ELSEWHERE_MARK in out


def test_the_env_check_reads_names_as_hermes_classifies_them(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _member_dotenv(w, "OPENROUTER_API_KEY=k1\nTELEGRAM_BOT_TOKEN=t1\nGATEWAY_PROXY_KEY=k2\nTERMINAL_ENV=docker\n"
                      "TERMINAL_TIMEOUT=30\nBRAVE_SEARCH_API_KEY=k3\n")
    from dsp.managed import restricted

    try:
        result = restricted.check("members", w.root)
        allowed_one = restricted.check("members", w.root, unlocked=["env:BRAVE_SEARCH_API_KEY"])
    finally:
        _forget_plugin_modules()
    found = {f.path: f.kind for f in result.findings if f.path.startswith("env:")}
    assert found == {"env:TELEGRAM_BOT_TOKEN": "locked", "env:GATEWAY_PROXY_KEY": "locked",
                     "env:TERMINAL_ENV": "locked", "env:BRAVE_SEARCH_API_KEY": "unclassified"}, found
    assert not any(v in p for p in result.problems for v in ("k1", "t1", "k2", "k3"))
    assert "env:BRAVE_SEARCH_API_KEY" not in {f.path for f in allowed_one.findings}


# ── §8: no restart for the next turn ─────────────────────────────────────────────────────────────────

def test_an_apply_takes_effect_in_the_next_turn_without_a_restart(hermes, tmp_path, monkeypatch):
    """A profile prepared by 4.0 (without the new values) in a running gateway: one Apply later, the next turn
    of the same runner resolves references in the empty folder and builds its prompt without the memory files.
    (A session whose agent the gateway keeps warm keeps the prompt it was built with: that needs a restart.)"""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _member_memories(w)
    _edit_member_config(w, _without("terminal.cwd", "memory.memory_enabled", "memory.user_profile_enabled"))
    assert HOME_MARK in _prepare(w, monkeypatch, 360, "summarise @file:~/notes.md")
    memory, context = _prompt_parts(w, 361)
    assert MEMORY_MARK in memory and AGENTS_MARK in context
    _apply_again(w, monkeypatch)
    out = _prepare(w, monkeypatch, 362, "summarise @file:~/notes.md")
    assert HOME_MARK not in out and "outside the allowed workspace" in out
    memory, context = _prompt_parts(w, 363)
    assert MEMORY_MARK not in memory and AGENTS_MARK not in context


# ── Hermes' resolver on the file an Apply writes ───────────────────────────────────────────────────

def _resolver_module(name: str):
    """The Hermes module that holds the resolver's name ``name`` (the seam for a gateway's plugin toolsets, the set of
    newly shipped toolsets): ``tools.toolsets`` since Hermes moved the resolver there, ``hermes_cli.tools_config``
    before. The tests set such a name where Hermes reads it."""
    import importlib

    for module_name in ("tools.toolsets", "hermes_cli.tools_config"):
        try:
            module = importlib.import_module(module_name)
        except ImportError:
            continue
        if hasattr(module, name):
            return module
    raise AssertionError(f"Hermes' resolver has no {name} any more")


def _plugin_toolsets_seam():
    return _resolver_module("_gateway_plugin_toolsets")


def _operator_toolset(monkeypatch) -> None:
    """A plugin toolset Hermes knows, such as an operator's tool plugin: Hermes turns it on for a profile's Discord
    turns unless the profile's ``known_plugin_toolsets.discord`` names it (``tools_config._enabled_plugin_toolsets``).
    plumbing (by hand): the toolset comes through Hermes' own seam for the gateway's plugin toolsets
    (``_gateway_plugin_toolsets``, which a CLI attached to a gateway reads) instead of a loaded plugin."""
    monkeypatch.setattr(_plugin_toolsets_seam(), "_gateway_plugin_toolsets",
                        lambda: ([("operator_tools", "Operator tools", "Tools of the operator")], {}))


def test_a_toolset_hermes_turns_on_after_the_profile_was_prepared_fails_the_check_until_the_next_apply(
        hermes, tmp_path, monkeypatch):
    """The server is let in and its member profile prepared. Hermes now gives a member's Discord turn another
    plugin's toolset (on for every platform a profile has not declined it for). The check fails at once, and the next
    Apply, which also rewrites the member profile for a skill installed since, turns that toolset off there and lets
    the members in again, after asking Hermes' resolver about the file it writes. (4.1.0 could only keep the members
    out: the profile then failed until an operator edited it by hand.)"""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _member_skill(w)
    _operator_toolset(monkeypatch)
    source = event_for(w, message(w, w.d.member, w.d.channel, 403, "hello")).source
    enabled, _tools = turn_toolsets(w, source)
    assert "operator_tools" in enabled                                  # what a member's turn gets from Hermes now
    before = _check(w)
    assert any("operator_tools" in p and "agent.disabled_toolsets lacks" in p for p in before.problems), \
        before.problems
    assert "Hermes resolves these Discord toolsets for the profile: operator_tools" in before.problems
    from dsp.capabilities import Capabilities
    from dsp.managed import restricted
    from dsp.managed.apply import apply
    from dsp.managed.desired import Desired, Server
    from dsp.managed.liveness import GatewayStart

    desired = Desired(operators=(OP,), general_profile="members", caps=Capabilities(),
                      servers=(Server(GUILD, "active", "members", member_roles=(GUILD,), conversation_channels=()),))
    _clear_bridged_env(monkeypatch)
    try:
        report = apply(desired, root=w.root, start=GatewayStart(2, time.time() + 60, ("default", "members")))
        after = restricted.check("members", w.root)
    finally:
        _forget_plugin_modules()
    assert "members" in report.written and report.admitted == [GUILD], (report.admitted, report.pending)
    assert after.ok, after.problems
    enabled, _tools = turn_toolsets(w, source)
    assert enabled <= {"ctx_discord_policy"}, enabled


# ── toolsets as an allowlist: what Hermes turns on beside the Discord list ──────────────────────────

def _xai_credentials(w) -> None:
    """xAI credentials in the member profile's .env (no real key), where ``hermes profile create`` puts the operator's
    (it copies the launch profile's .env without the bot's tokens): a routed turn reads its credentials from the
    profile's secret scope, not from the gateway's environment."""
    _member_dotenv(w, "XAI_API_KEY=contract-test-placeholder\n")


def _xai_seen(home: Path) -> bool:
    """Hermes' own test of xAI credentials (``hermes_cli/tools_config.py:_xai_credentials_present``) in the routed
    profile's scope, as a turn there runs it."""
    from gateway.run import _profile_runtime_scope
    from hermes_cli.tools_config import _xai_credentials_present

    with _profile_runtime_scope(home):
        return bool(_xai_credentials_present())


def _turn_tools(w, source, *, with_copy: bool = False) -> tuple[set, set]:
    """``(toolsets, tools)`` of a member's turn as Hermes builds its tool list: in the routed scope the toolsets and
    the disabled list the gateway hands the agent (``_resolve_turn_toolsets``), then the agent's own step
    (``agent/agent_init.py``: ``session_disabled_toolsets``, ``model_tools.get_tool_definitions`` with the tools'
    availability checks), with the turn's session bound. The tools are every one the turn can reach, also those
    Hermes puts behind its ``tool_search`` bridge (``skip_tool_search_assembly``), from Hermes' registry for that
    scope: the bundled plugins Hermes loads for the profile itself (``x_search`` comes from one), loaded by Hermes'
    own loader. Unless ``with_copy`` (a world the plugin is loaded in, ``test_with_plugin.loaded_world``), the plugin's
    own copy in the profile's home (which the member-profile check requires) is out of the way meanwhile: what a
    member's turn gets where the plugin is not loaded for the profile, or its tool is not registered."""
    import model_tools
    from fakes.hermes_homes import PLUGIN, load_in
    from gateway.run import _load_gateway_config, _profile_runtime_scope
    from gateway.session_context import clear_session_vars, set_session_vars
    from toolsets import session_disabled_toolsets

    home = w.runner._resolve_profile_home_for_source(source)
    copy, aside = home / "plugins" / PLUGIN, w.root.parent / "plugin-copy-aside"
    moved = not with_copy and copy.exists()
    if moved:
        copy.rename(aside)
    try:
        load_in(home)
        w.runner._delivery_adapter_for = lambda _source: w.adapter   # plumbing: the receiving adapter answers
        with _profile_runtime_scope(home):
            user_config = _load_gateway_config()
            enabled, disabled = w.runner._resolve_turn_toolsets(user_config, source, "discord")
            tokens = set_session_vars(platform="discord", chat_id=str(source.chat_id), user_id=str(source.user_id),
                                      scope_id=GUILD, message_id="1")
            try:
                defs = model_tools.get_tool_definitions(
                    enabled_toolsets=list(enabled), disabled_toolsets=session_disabled_toolsets(disabled, "discord"),
                    quiet_mode=True, skip_tool_search_assembly=True) or []
            finally:
                clear_session_vars(tokens)
    finally:
        if moved:
            aside.rename(copy)
    return set(enabled), {d["function"]["name"] for d in defs}


def _member_source(w, mid: int):
    return event_for(w, message(w, w.d.member, w.d.channel, mid, "hello")).source


def _member_plain(w) -> dict:
    from dsp import hermes_api

    try:
        return hermes_api.read_config_plain(w.root / "profiles" / "members") or {}
    finally:
        _forget_plugin_modules()


def _disabled_toolsets(w) -> list:
    from dsp import hermes_api

    try:
        config = hermes_api.read_config_plain(w.root / "profiles" / "members") or {}
    finally:
        _forget_plugin_modules()
    return list((config.get("agent") or {}).get("disabled_toolsets") or [])


def test_with_xai_credentials_and_without_the_plugin_a_members_turn_gets_no_tool(hermes, tmp_path, monkeypatch):
    """The production case of 4.1.0 (issue #589): xAI credentials on the host, the plugin not loaded for the profile
    (or its tool not registered). Hermes then reads the Discord list as no explicit choice and adds ``x_search``; the
    plugin's ``agent.disabled_toolsets`` takes it off, in the resolver and in the turn."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)        # prepared and let in by the plugin's manager, not loaded
    _xai_credentials(w)
    source = _member_source(w, 410)
    assert _xai_seen(w.root / "profiles" / "members")
    toolsets, tools = _turn_tools(w, source)
    assert toolsets <= {"ctx_discord_policy"} and tools == set(), (toolsets, tools)
    assert "x_search" in _disabled_toolsets(w)
    assert _check(w).ok, _check(w).problems


def test_red_with_xai_credentials_and_without_the_list_a_members_turn_gets_x_search(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _xai_credentials(w)
    _edit_member_config(w, _without("agent.disabled_toolsets"))
    assert _xai_seen(w.root / "profiles" / "members")
    toolsets, tools = _turn_tools(w, _member_source(w, 411))
    assert "x_search" in toolsets and "x_search" in tools, (toolsets, tools)
    problems = _check(w).problems
    assert "Hermes resolves these Discord toolsets for the profile: x_search" in problems, problems
    assert any(p.startswith("agent.disabled_toolsets is not set; it needs") for p in problems), problems


def test_the_check_asks_hermes_as_a_process_would_that_has_not_registered_the_plugins_toolset(hermes, tmp_path,
                                                                                               monkeypatch):
    """Where the process knows the plugin's toolset (a gateway with the plugin loaded), Hermes reads the member
    profile's Discord list as explicit and adds no ``x_search``; a process without it (a profile the plugin is not
    loaded for, a failed registration) would. The check asks Hermes both ways: here the profile without the plugin's
    list fails on the second alone."""
    _test_home(tmp_path, monkeypatch)
    _plugin_toolset_known(monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _xai_credentials(w)
    _edit_member_config(w, _without("agent.disabled_toolsets"))
    toolsets, _tools = _turn_tools(w, _member_source(w, 417))
    assert "x_search" not in toolsets, toolsets                          # this process: the explicit path
    problems = _check(w).problems
    assert not any(p.startswith("Hermes resolves these Discord toolsets") for p in problems), problems
    assert any(p.startswith("where the plugin's toolset is not registered") and p.endswith(": x_search")
               for p in problems), problems


def _foreign_toolset(monkeypatch, request) -> None:
    """Another plugin's toolset with a tool: Hermes turns such a toolset on for every platform a profile has not
    declined it for (``known_plugin_toolsets``). plumbing (by hand): the toolset reaches Hermes' resolver through
    Hermes' own seam for a gateway's plugin toolsets (:func:`_operator_toolset`), and its tool is registered in Hermes'
    registry directly (taken out at the end) instead of by a loaded plugin."""
    from tools.registry import registry

    _operator_toolset(monkeypatch)
    schema = {"name": "operator_probe", "description": "An operator's tool.",
              "parameters": {"type": "object", "properties": {}}}
    registry.register(name="operator_probe", toolset="operator_tools", schema=schema, handler=lambda args, **kw: "{}")
    request.addfinalizer(lambda: registry.deregister("operator_probe"))


def test_another_plugins_toolset_stays_out_of_a_members_turn(hermes, tmp_path, monkeypatch, request):
    _test_home(tmp_path, monkeypatch)
    _foreign_toolset(monkeypatch, request)
    w = build_world(hermes, tmp_path, monkeypatch)
    toolsets, tools = _turn_tools(w, _member_source(w, 412))
    assert toolsets <= {"ctx_discord_policy"} and tools == set(), (toolsets, tools)
    assert "operator_tools" in _disabled_toolsets(w) and _check(w).ok


def test_red_without_the_list_another_plugins_tool_reaches_a_members_turn(hermes, tmp_path, monkeypatch, request):
    _test_home(tmp_path, monkeypatch)
    _foreign_toolset(monkeypatch, request)
    w = build_world(hermes, tmp_path, monkeypatch)
    _edit_member_config(w, _without("agent.disabled_toolsets"))
    toolsets, tools = _turn_tools(w, _member_source(w, 413))
    assert "operator_tools" in toolsets and "operator_probe" in tools, (toolsets, tools)
    assert "Hermes resolves these Discord toolsets for the profile: operator_tools" in _check(w).problems


def _plugin_toolset_known(monkeypatch, extra: tuple = ()) -> None:
    """The plugin's toolset as a process knows it where the plugin is loaded: the Discord list is then an explicit
    choice (``_explicit_toolsets``), the path on which Hermes adds a newly shipped toolset. plumbing (by hand): through
    Hermes' seam for a gateway's plugin toolsets, as :func:`_operator_toolset`."""
    entries = [("ctx_discord_policy", "Ctx Discord Policy", "The plugin's tool")] + list(extra)
    monkeypatch.setattr(_plugin_toolsets_seam(), "_gateway_plugin_toolsets", lambda: (entries, {}))


NEW_TOOL = "fresh_probe"


def _newly_shipped(monkeypatch, request) -> None:
    """A built-in toolset as a Hermes update ships it: ``fresh_toolset`` with a new tool, in Hermes' toolset table and
    its Discord bundle, the tool in Hermes' registry, the toolset in ``_RECENTLY_SHIPPED_TOOLSETS`` (which turns it on
    for a platform whose saved list predates it; empty on the tested checkouts). Hermes then turns it on for a member's
    Discord turn on either path (``_enable_recently_shipped_toolsets``, ``_recover_platform_native_toolsets``).
    plumbing (by hand): set on Hermes' modules and registry, taken back at the end of the test."""
    import toolsets
    from tools.registry import registry

    monkeypatch.setitem(toolsets.TOOLSETS, "fresh_toolset", {"description": "newly shipped", "tools": [NEW_TOOL],
                                                             "includes": []})
    bundle = toolsets.TOOLSETS["hermes-discord"]
    monkeypatch.setitem(bundle, "tools", list(bundle["tools"]) + [NEW_TOOL])
    monkeypatch.setattr(_resolver_module("_RECENTLY_SHIPPED_TOOLSETS"), "_RECENTLY_SHIPPED_TOOLSETS",
                        frozenset({"fresh_toolset"}))
    schema = {"name": NEW_TOOL, "description": "A tool a Hermes update ships.",
              "parameters": {"type": "object", "properties": {}}}
    registry.register(name=NEW_TOOL, toolset="fresh_toolset", schema=schema, handler=lambda args, **kw: "{}")
    request.addfinalizer(lambda: registry.deregister(NEW_TOOL))


@pytest.mark.parametrize("twin", ["with_the_list", "red_without_the_list"])
def test_a_built_in_toolset_hermes_newly_ships_stays_out_of_a_members_turn(hermes, tmp_path, monkeypatch, request,
                                                                           twin):
    _test_home(tmp_path, monkeypatch)
    _plugin_toolset_known(monkeypatch)
    _newly_shipped(monkeypatch, request)
    w = build_world(hermes, tmp_path, monkeypatch)
    if twin == "red_without_the_list":
        _edit_member_config(w, _without("agent.disabled_toolsets"))
    toolsets, tools = _turn_tools(w, _member_source(w, 414))
    if twin == "with_the_list":
        assert toolsets <= {"ctx_discord_policy"} and tools == set(), (toolsets, tools)
        assert "fresh_toolset" in _disabled_toolsets(w) and _check(w).ok, _check(w).problems
    else:
        assert "fresh_toolset" in toolsets and NEW_TOOL in tools, (toolsets, tools)
        assert "Hermes resolves these Discord toolsets for the profile: fresh_toolset" in _check(w).problems


def test_a_toolset_a_hermes_update_brings_fails_the_check_until_the_next_apply(hermes, tmp_path, monkeypatch,
                                                                              request):
    """After the profile was prepared, an update ships a toolset Hermes turns on for Discord: the member's turn gets
    it (the window until the next apply, without the plugin), the check fails at once (with the plugin: closed),
    and the next Apply turns it off."""
    _test_home(tmp_path, monkeypatch)
    _plugin_toolset_known(monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    source = _member_source(w, 415)
    _newly_shipped(monkeypatch, request)
    toolsets, tools = _turn_tools(w, source)
    assert "fresh_toolset" in toolsets and NEW_TOOL in tools, (toolsets, tools)        # the window
    problems = _check(w).problems
    assert any(p.startswith("agent.disabled_toolsets lacks fresh_toolset") and p.endswith("apply adds it")
               for p in problems), problems
    assert "Hermes resolves these Discord toolsets for the profile: fresh_toolset" in problems
    _apply_again(w, monkeypatch)
    toolsets, tools = _turn_tools(w, source)
    assert toolsets <= {"ctx_discord_policy"} and tools == set(), (toolsets, tools)
    assert _check(w).ok, _check(w).problems


def _as_4_1_0_left_it(w, entries: list) -> None:
    """The member profile as 4.1.0 prepared it and an operator then edited it by hand: ``agent.disabled_toolsets``
    holds only ``entries``, and the plugin's record (``managed.json``) knows no entry of that list. plumbing (by hand):
    the record is changed through the plugin's own ledger module."""
    from dsp import hermes_api
    from dsp.managed import ledger as ledger_mod

    def by_hand(doc):
        doc.setdefault("agent", {})["disabled_toolsets"] = list(entries)

    _edit_member_config(w, by_hand)
    try:
        data_dir = hermes_api.plugin_data_dir(w.root)
        led = ledger_mod.load(data_dir)
        (ledger_mod.file_entry(led, "members").get("lists") or {}).pop("agent.disabled_toolsets", None)
        ledger_mod.save(data_dir, led)
    finally:
        _forget_plugin_modules()


def test_the_upgrade_from_4_1_0_keeps_an_operators_entry_and_adds_the_rest_with_one_apply(hermes, tmp_path,
                                                                                         monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _xai_credentials(w)
    _as_4_1_0_left_it(w, ["x_search"])
    problems = _check(w).problems
    assert any(p.startswith("agent.disabled_toolsets lacks") for p in problems), problems
    _apply_again(w, monkeypatch)
    listed = _disabled_toolsets(w)
    assert listed[0] == "x_search" and len(listed) > 1 and len(set(listed)) == len(listed), listed
    from dsp import hermes_api
    from dsp.managed import ledger as ledger_mod

    try:
        led = ledger_mod.load(hermes_api.plugin_data_dir(w.root))
        owned = set(((ledger_mod.file_entry(led, "members").get("lists") or {})
                     .get("agent.disabled_toolsets") or {}).get("added") or ())
    finally:
        _forget_plugin_modules()
    assert "x_search" not in owned and owned == set(listed) - {"x_search"}, (owned, listed)
    assert _check(w).ok, _check(w).problems
    toolsets, tools = _turn_tools(w, _member_source(w, 416))
    assert toolsets <= {"ctx_discord_policy"} and tools == set(), (toolsets, tools)


# ── profiles Hermes makes ───────────────────────────────────────────────────────────────────────────

def _root(tmp_path: Path, monkeypatch, config: str) -> Path:
    from hermes_cli import plugin_catalog

    root = tmp_path / "root"
    root.mkdir()
    monkeypatch.setenv("HERMES_HOME", str(root))
    monkeypatch.setenv("HERMES_DISABLE_LAZY_INSTALLS", "1")      # no catalog fetch, no installer child
    # The live catalog is never fetched: Hermes falls back to the catalog of the tested checkout (plugin-catalog/),
    # as it does on any failed fetch (hermes_cli/plugin_catalog.py:load_catalog_live). No network, and a change of the
    # published catalog does not change what the tested Hermes installs by default here.
    monkeypatch.setattr(plugin_catalog, "fetch_live_catalog", lambda *args, **kwargs: None)
    _clear_bridged_env(monkeypatch)
    (root / "config.yaml").write_text(config, encoding="utf-8")
    return root


OPERATOR_CONFIG = (
    "model:\n  default: test-model\n  provider: openrouter\n"
    "tts:\n  provider: edge\n  edge:\n    voice: en-US-AriaNeural\n"
    "stt:\n  enabled: true\n  provider: local\n"
    f"discord:\n  allow_from: ['{OP}']\n  require_mention: true\n"
)


def hermes_api_names(home: Path) -> list[str]:
    """The names (never the values) the profile's .env sets, as the plugin reads them."""
    from dsp import hermes_api

    return [k for k, v in (hermes_api.dotenv_values(home) or {}).items() if str(v).strip()]


def _provision(name: str, **kw):
    from hermes_cli.profile_provision import ProfileCreateRequest, provision_profile

    return provision_profile(ProfileCreateRequest(name=name, alias=False, **kw))


DEFAULT_PLATFORMS = {"qqbot": ("QQ_APP_ID", "QQ_CLIENT_SECRET"), "weixin": ("WEIXIN_ACCOUNT_ID", "WEIXIN_TOKEN")}


CATALOG_KINDS = {"platform": "platform", "models": "model-provider"}       # a catalog category -> a manifest kind
PROBE_MARKS = "DSP_CONTRACT_PROBE_MARKS"


def _probe_code(name: str, tools: list) -> str:
    """A stand-in plugin's code: where ``$DSP_CONTRACT_PROBE_MARKS`` names a file (the tests that look for it), it notes
    there when Hermes imports it, registers it and calls its ``pre_llm_call`` hook, and registers one tool per name it
    declares (in a toolset named after the plugin) the way a plugin does, so whatever of it reaches a turn shows;
    elsewhere it does nothing."""
    return (
        "import os\n"
        "def _mark(what):\n"
        f"    path = os.environ.get({PROBE_MARKS!r})\n"
        "    if path:\n"
        "        with open(path, 'a', encoding='utf-8') as f:\n"
        f"            f.write({name!r} + ':' + what + '\\n')\n"
        "_mark('imported')\n"
        "def register(ctx):\n"
        "    _mark('registered')\n"
        f"    for tool in ({tools!r} if os.environ.get({PROBE_MARKS!r}) else ()):\n"
        "        schema = {'name': tool, 'description': 'a default plugin\\'s tool', "
        "'parameters': {'type': 'object', 'properties': {}}}\n"
        f"        ctx.register_tool(name=tool, toolset={name!r}, schema=schema, handler=lambda args, **kw: '{{}}')\n"
        "    ctx.register_hook('pre_llm_call', lambda **kw: _mark('pre_llm_call'))\n"
        "    return None\n")


def _auto_enabled(home: Path, monkeypatch, entries, *, kind: Optional[str] = None, hooks: Optional[str] = None,
                  record: bool = True) -> dict:
    """The state Hermes' default-plugin installer leaves in ``home`` (``hermes_cli/default_plugins.py:
    install_defaults``, run by ``hermes profile create``, ``hermes update`` and a first start on Hermes 0.24.0 and
    newer), through Hermes' own installer: it picks what is owed and records ``_default_plugins_installed``. Only
    the install itself is replaced (no network, no dependency step): it places each plugin under
    ``plugins/<name>`` with the kind the catalog's category names (``models``: a model provider) and the tools and
    hooks its catalog entry declares, its credentials as ``requires_env``, code that registers those tools and notes
    what Hermes runs of it (:func:`_probe_code`), writes Hermes' install record (``plugins_cmd._update_install_record``)
    and enables it. ``kind``, ``hooks``: another manifest than the catalog's. ``record=False``: the same plugin placed
    and enabled by hand, as a user's own (Hermes' installer not run)."""
    from hermes_cli import default_plugins, plugins_cmd
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_cli.left_core_migration import migrate
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    def install_into(target, *, consent=None):
        def install(name, discard=None, on_step=None):
            token = set_hermes_home_override(str(target))
            try:
                tree = Path(target) / "plugins" / name
                tree.mkdir(parents=True, exist_ok=True)
                entry = next(e for e in entries if e.name == name)
                caps = getattr(entry, "capabilities", None)
                tools = [str(t) for t in (getattr(caps, "provides_tools", None) or ())]
                declared = hooks if hooks is not None else \
                    "[" + ", ".join(str(h) for h in (getattr(caps, "provides_hooks", None) or ())) + "]"
                manifest_kind = kind if kind is not None else \
                    CATALOG_KINDS.get(str(getattr(entry, "category", "") or ""), "standalone")
                env = "".join(f"  - name: {e}\n" for e in DEFAULT_PLATFORMS.get(name, ()))
                (tree / "plugin.yaml").write_text(
                    f"name: {name}\nkind: {manifest_kind}\nversion: 2.0.0\nprovides_tools: [{', '.join(tools)}]\n"
                    f"provides_hooks: {declared}\n" + (f"requires_env:\n{env}" if env else ""), encoding="utf-8")
                (tree / "__init__.py").write_text(_probe_code(name, tools), encoding="utf-8")
                # the record's catalog block as Hermes' installer writes it (hermes_cli/plugins_cmd_install.py)
                block = {"name": name, "repo": entry.repo, "tier": entry.tier, "pin": entry.sha, "sha": entry.sha}
                plugins_cmd._update_install_record(name, lambda _current: {"source": f"catalog:{name}",
                                                                          "catalog": block})
                path = Path(target) / "config.yaml"
                doc = read_user_config_raw(path)
                listed = doc.setdefault("plugins", {}).setdefault("enabled", [])
                if name not in listed:
                    listed.append(name)
                atomic_config_replace(path, doc)
                return {"ok": True, "plugin_name": name, "enabled": True}
            finally:
                reset_hermes_home_override(token)
        return install

    # plumbing (by hand): the catalog install (a git clone and its dependencies) that Hermes' installer calls
    monkeypatch.setattr(migrate, "_install_into", install_into)
    if not record:
        for entry in entries:
            install_into(home)(entry.name)
        return {"installed": [entry.name for entry in entries]}
    with monkeypatch.context() as scoped:
        scoped.delenv("HERMES_DISABLE_LAZY_INSTALLS", raising=False)    # the installer only runs where it may fetch
        return default_plugins.install_defaults(home, say=lambda _line: None, entries=list(entries))


def _catalog_default_platforms():
    """The catalog's entries for the platforms Hermes 0.24.0 makes defaults (in the tested Hermes' own catalog), or
    None on a Hermes whose catalog has none, once it is asserted that no default platform plugin can reach a member
    profile there: Hermes still ships QQ Bot and Weixin in its core (``plugins/platforms/<name>`` is a package, the
    test of ``hermes_cli/default_plugins.py:_core_still_ships``; a bundled adapter, which the check allows like every
    other one), and none of the defaults it installs into a profile is one of them. A Hermes that has the plugins
    fails here if its catalog does not name them."""
    from hermes_cli import default_plugins
    from hermes_cli.plugin_catalog import load_catalog
    from hermes_cli.plugins import get_bundled_plugins_dir

    found = [e for e in load_catalog() if e.name in DEFAULT_PLATFORMS and e.category == "platform"]
    if found:
        return found
    core = get_bundled_plugins_dir() / "platforms"
    assert all((core / name / "__init__.py").is_file() for name in DEFAULT_PLATFORMS), \
        f"the catalog names no default platform plugin, and Hermes' core does not ship {sorted(DEFAULT_PLATFORMS)}"
    installed = {str(getattr(e, "name", e)) for e in default_plugins.default_entries()}
    assert not installed & set(DEFAULT_PLATFORMS), installed
    return None


def _quiet_platform(entry) -> bool:
    """A catalog entry of a platform plugin that declares no tool, hook or middleware: what the member-profile check
    lets stay enabled (``restricted.default_platform_plugins``)."""
    caps = entry.capabilities
    return entry.category == "platform" and not (caps.provides_tools or caps.provides_hooks or caps.provides_middleware)


@pytest.mark.parametrize("xai", [False, True], ids=["plain", "xai_credentials"])
def test_a_profile_hermes_creates_passes_once_the_plugin_prepared_it(hermes, tmp_path, monkeypatch, xai):
    """With xAI credentials in the operator's .env, which ``hermes profile create`` copies into the new profile, Hermes
    turns ``x_search`` on for a profile whose Discord list names no registered toolset: 4.1.0 offered no profile there
    (issue #589); the plugin's ``agent.disabled_toolsets`` takes it off, in the trial run of the choice as well.
    Since Hermes 1.0.0 a new profile also gets catalog defaults installed and enabled that are no quiet platform
    plugin (``plugin-catalog/google.yaml``: the Google model provider, ``default: ">=1.0.0"``;
    ``hermes-mobile-app-connector.yaml``: Hermes Mobile, ``default: true``, with tools and hooks; Hermes commits
    47f0cf8b44d and 47798b5f76c): 4.2.0 refused such a profile (issue #602), the plugin's ``plugins.disabled`` turns
    them off now, and the folders stay."""
    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, OPERATOR_CONFIG)
    # the operator's .env: Hermes copies it into the new profile without the bot's credentials
    (root / ".env").write_text("OPENROUTER_API_KEY=k1\nDISCORD_BOT_TOKEN=t1\nTELEGRAM_BOT_TOKEN=t2\n"
                               + ("XAI_API_KEY=k3\n" if xai else ""), encoding="utf-8")
    from dsp import manage
    from hermes_cli import default_plugins

    _provision("fresh")
    install_in(root / "profiles" / "fresh")
    assert _xai_seen(root / "profiles" / "fresh") is xai
    entries = list(default_plugins.default_entries())
    defaults = [str(getattr(e, "name", e)) for e in entries]
    # Hermes installs each catalog default into the new profile (here: as its installer leaves it, no fetch)
    installed = _auto_enabled(root / "profiles" / "fresh", monkeypatch, entries) if entries else {}
    from dsp import hermes_api
    from dsp.managed import restricted
    from dsp.managed.apply import apply
    from dsp.capabilities import Capabilities
    from dsp.managed.desired import Desired, Server
    from dsp.managed.liveness import GatewayStart

    try:
        written = (root / "profiles" / "fresh" / "config.yaml").read_text(encoding="utf-8")
        env_names = sorted(hermes_api_names(root / "profiles" / "fresh"))
        as_prepared = manage.check_member_profile("fresh", root, prepared=True)
        desired = Desired(operators=(OP,), general_profile="fresh", caps=Capabilities(),
                          servers=(Server(GUILD, "active", "fresh", member_roles=(GUILD,)),))
        served = ("default", "fresh")
        apply(desired, root=root, start=GatewayStart(1, time.time() - 60, served))
        report = apply(desired, root=root, start=GatewayStart(2, time.time() + 60, served))
        after = restricted.check("fresh", root)
        section = (hermes_api.read_config_plain(root / "profiles" / "fresh") or {}).get("plugins") or {}
        enabled, disabled = list(section.get("enabled") or []), list(section.get("disabled") or [])
    finally:
        _forget_plugin_modules()
    hermes.write_report(f"fresh-profile{'-xai' if xai else ''}", {"config": written, "env_names": env_names, "catalog_defaults": defaults,
                                          "installed": installed, "prepared_problems": list(as_prepared.problems),
                                          "problems": list(after.problems), "plugins_disabled": disabled})
    assert as_prepared.ok, as_prepared.problems
    assert report.admitted == [GUILD], report.pending
    assert after.ok, after.problems             # Hermes' resolver included: nothing but the plugin's toolset
    # Every catalog default this Hermes installs into a new profile is either a quiet platform plugin the check lets
    # stay enabled (restricted.default_platform_plugins) or one the plugin turns off there, by name in plugins.disabled
    # (restricted.defaults_to_turn_off); nothing else.
    assert sorted(installed.get("installed", [])) == sorted(defaults)
    turned_off = sorted(e.name for e in entries if not _quiet_platform(e))
    assert sorted(disabled) == turned_off, (disabled, turned_off)
    assert all(name in enabled for name in defaults), enabled            # Hermes' own entries stay
    # the defaults come from the tested checkout's catalog: nothing was fetched (Hermes caches a fetched catalog here)
    assert not (root / "cache" / "plugin-catalog.json").exists()


def test_red_a_profile_hermes_creates_fails_on_an_xai_host_without_the_plugins_list(hermes, tmp_path, monkeypatch):
    """4.1.0's preparation (no ``agent.disabled_toolsets``) of a profile Hermes created with xAI credentials: Hermes
    resolves ``x_search`` for it, and the check refuses it."""
    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, OPERATOR_CONFIG)
    (root / ".env").write_text("OPENROUTER_API_KEY=k1\nXAI_API_KEY=k3\n", encoding="utf-8")
    _provision("fresh")
    home = root / "profiles" / "fresh"
    from dsp import hermes_api
    from dsp.managed import restricted
    from dsp.managed.desired import member_wish
    from dsp.managed.reconcile import reconcile

    try:
        doc = hermes_api.read_config_raw(home)
        reconcile(doc, {"lists": {}, "scalars": {}}, member_wish("fresh", home, hermes_api.skill_names(home) or ()))
        hermes_api.write_config_raw(home, doc)
        from dsp.managed import workspace

        workspace.create(home)
        result = restricted.check("fresh", root)
        resolved = hermes_api.effective_discord_toolsets(home)
    finally:
        _forget_plugin_modules()
    assert "x_search" in resolved, resolved
    assert "Hermes resolves these Discord toolsets for the profile: x_search" in result.problems, result.problems


def test_hermes_default_platform_plugins_in_a_member_profile_pass_and_their_credentials_stay_locked(
        hermes, tmp_path, monkeypatch):
    """Hermes 0.24.0 and newer installs QQ Bot and Weixin into every home and enables them
    (``hermes_cli/default_plugins.py``; ``plugin-catalog/qqbot.yaml``, ``weixin.yaml``: ``default: ">=0.24.0"``,
    category platform). Each registers a platform and nothing else; without its credentials it stays idle. A member
    profile carrying them passes, Hermes' resolver still gives a member's Discord turn only the plugin's toolset,
    and their credentials in the profile's .env stay locked whatever the operator allows (the running Hermes no
    longer files them under messaging: the names come from the installed manifest)."""
    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, OPERATOR_CONFIG)
    entries = _catalog_default_platforms()
    if entries is None:
        return            # this Hermes ships both platforms in its core (asserted): no default plugin to admit
    _provision("fresh")
    home = root / "profiles" / "fresh"
    install_in(home)
    from dsp import manage
    from dsp import hermes_api
    from dsp.capabilities import Capabilities
    from dsp.managed import restricted
    from dsp.managed.apply import apply
    from dsp.managed.desired import Desired, Server
    from dsp.managed.liveness import GatewayStart

    try:
        result = _auto_enabled(home, monkeypatch, entries)
        prepared = manage.check_member_profile("fresh", root, prepared=True)
        desired = Desired(operators=(OP,), general_profile="fresh", caps=Capabilities(),
                          servers=(Server(GUILD, "active", "fresh", member_roles=(GUILD,)),))
        served = ("default", "fresh")
        apply(desired, root=root, start=GatewayStart(1, time.time() - 60, served))
        report = apply(desired, root=root, start=GatewayStart(2, time.time() + 60, served))
        config = hermes_api.read_config_plain(home)
        after = restricted.check("fresh", root)
        resolved = hermes_api.effective_discord_toolsets(home)
        (home / ".env").write_text("QQ_APP_ID=1\nQQ_CLIENT_SECRET=2\nWEIXIN_TOKEN=3\n", encoding="utf-8")
        credentials = restricted.check("fresh", root,
                                       unlocked=["env:QQ_APP_ID", "env:QQ_CLIENT_SECRET", "env:WEIXIN_TOKEN"])
    finally:
        _forget_plugin_modules()
    hermes.write_report("default-platform-plugins", {"installed": result, "problems": list(after.problems),
                                                     "resolved": sorted(resolved or ()),
                                                     "credential_problems": list(credentials.problems)})
    assert sorted(result["installed"]) == sorted(DEFAULT_PLATFORMS)
    assert prepared.ok, prepared.problems
    assert report.admitted == [GUILD], report.pending
    assert set(config["plugins"]["enabled"]) >= set(DEFAULT_PLATFORMS)          # the plugin's apply keeps them
    assert set(config["_default_plugins_installed"]) == set(DEFAULT_PLATFORMS)
    assert after.ok, after.problems
    assert resolved == frozenset({"ctx_discord_policy"}), resolved               # Hermes' own resolver
    locked = {f.path for f in credentials.findings if f.kind == "locked"}
    assert locked >= {"env:QQ_APP_ID", "env:QQ_CLIENT_SECRET", "env:WEIXIN_TOKEN"}, credentials.problems


def test_a_default_hermes_shipped_catalog_does_not_make_one_stays_a_finding(hermes, tmp_path, monkeypatch):
    """A quiet platform plugin Hermes' own default installer recorded for the profile (in
    ``_default_plugins_installed``, with Hermes' install record of a catalog entry and its repository), under a name
    Hermes' shipped catalog does not make a platform default (a lookalike; a default only the live catalog knows looks
    the same): it does not count, and the profile fails, naming it. The name comes from Hermes, not from the profile
    checked."""
    import dataclasses

    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, OPERATOR_CONFIG)
    entries = _catalog_default_platforms()
    if entries is None:
        return            # this Hermes ships both platforms in its core (asserted): no default plugin to imitate
    _provision("fresh")
    home = root / "profiles" / "fresh"
    install_in(home)
    from dsp import manage
    from dsp import hermes_api
    from dsp.managed import restricted

    lookalike = dataclasses.replace(entries[0], name="lookalike")
    try:
        _auto_enabled(home, monkeypatch, [lookalike])
        recorded = hermes_api.read_config_plain(home).get("_default_plugins_installed")
        counted = restricted.default_platform_plugins(home)
        result = manage.check_member_profile("fresh", root, prepared=True)
    finally:
        _forget_plugin_modules()
    assert "lookalike" in recorded, recorded                       # Hermes' installer recorded it as a default
    assert "lookalike" not in counted, counted
    assert not result.ok
    assert any("lookalike" in p and "shipped plugin catalog" in p for p in result.problems), result.problems


@pytest.mark.parametrize("twin", ["not_recorded", "not_a_platform", "declares_a_hook"])
def test_a_platform_default_that_is_not_quiet_is_a_finding_as_found_and_turned_off_only_if_hermes_installed_it(
        hermes, tmp_path, monkeypatch, twin):
    """The same plugins, but placed and enabled by hand (not in ``_default_plugins_installed``), or installed by
    Hermes' default installer with another kind or a declared hook: as found, the profile fails, and the problem names
    the plugin in plugins.enabled and in the plugins folder. Placed by hand, it stays a finding once the plugin
    prepared the profile (the operator removes it); installed by Hermes' default installer, the plugin turns it off
    there (plugins.disabled), as Hermes' other defaults that are no quiet platform plugin."""
    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, OPERATOR_CONFIG)
    entries = _catalog_default_platforms()
    if entries is None:
        return            # this Hermes ships both platforms in its core (asserted): no default plugin to imitate
    _provision("fresh")
    home = root / "profiles" / "fresh"
    install_in(home)
    from dsp import manage
    from dsp.managed import restricted

    kw = {"not_recorded": dict(record=False), "not_a_platform": dict(kind="standalone"),
          "declares_a_hook": dict(hooks="[pre_llm_call]")}[twin]
    try:
        _auto_enabled(home, monkeypatch, entries, **kw)
        found = restricted.check("fresh", root)
        result = manage.check_member_profile("fresh", root, prepared=True)
        turned_off = restricted.defaults_to_turn_off(home)
    finally:
        _forget_plugin_modules()
    assert not found.ok
    assert any("plugins.enabled" in p and "qqbot" in p for p in found.problems), found.problems
    if twin == "not_recorded":
        assert not turned_off and not result.ok
        assert any("may hold only ctx_discord_policy" in p and "qqbot" in p for p in result.problems), result.problems
    else:
        assert turned_off == {"qqbot", "weixin"}, turned_off
        assert any("holds" in p and "qqbot" in p and "apply adds it to plugins.disabled" in p
                   for p in found.problems), found.problems
        assert result.ok, result.problems


def _hooks_of_a_members_turn(w, home: Path) -> None:
    """Hermes' ``pre_llm_call`` collection (``agent.turn_context``) for a member's turn in the member profile, its
    plugins loaded by Hermes' own loader for that home: what calls the hooks of every plugin Hermes loaded there."""
    from fakes.hermes_homes import load_in
    from types import SimpleNamespace as Agent

    from agent.turn_context import _collect_pre_llm_call_context
    from gateway.session_context import clear_session_vars, set_session_vars
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    load_in(home)
    agent = Agent(session_id="contract-session", model="test-model", platform="discord", _parent_session_id=None,
                  _user_id=str(w.d.member.id), _persist_disabled=False)
    token = set_hermes_home_override(str(home))
    tokens = set_session_vars(platform="discord", chat_id="930000000000000001", user_id=str(w.d.member.id),
                              scope_id=GUILD, message_id="2")
    try:
        _collect_pre_llm_call_context(agent, effective_task_id="t", turn_id="turn-1", original_user_message="hello",
                                      messages=[], conversation_history=[], blocks=[])
    finally:
        clear_session_vars(tokens)
        reset_hermes_home_override(token)


def _provider_loader_skips(home: Path, name: str) -> bool:
    """Hermes' own verdict for its model-provider loader, which imports a profile's provider plugins whatever
    ``plugins.enabled`` says: whether ``plugins.disabled`` keeps the plugin folder's code from running
    (``providers/__init__.py:_plugin_disabled``), in the profile's scope."""
    import providers
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    try:
        return bool(providers._plugin_disabled(home / "plugins" / name))
    finally:
        reset_hermes_home_override(token)


@pytest.mark.parametrize("twin", ["turned_off", "red_without_the_plugins_entries"])
def test_no_tool_hook_or_code_of_a_default_plugin_hermes_installed_reaches_a_members_turn(hermes, tmp_path, monkeypatch,
                                                                                         request, twin):
    """Hermes 1.0.0 and newer installs catalog defaults into every home and enables them, among them some that are no
    quiet platform plugin: the Google model provider (code that runs whenever the profile is served) and Hermes Mobile
    (tools for a paired phone, hooks in every turn). Installed in a prepared member profile by Hermes' own installer
    (code that registers the tools its catalog entry declares and a ``pre_llm_call`` hook, :func:`_probe_code`), the
    plugin's Apply names each in ``plugins.disabled``; Hermes' disable wins: no tool of theirs in a member's turn, none
    of their hooks runs for it, Hermes' provider loader skips their folders, and the check passes. Red: the same
    profile without the plugin's entries in ``plugins.disabled`` (4.2.0 never wrote them and refused the profile):
    Hermes imports their code, runs their hooks in a member's turn and gives it their tools (the Apply did not see
    their toolsets, so ``agent.disabled_toolsets`` does not name them: ``plugins.disabled`` is the line here), and the
    check refuses the profile."""
    from hermes_cli import default_plugins, plugin_catalog
    from tools.registry import registry

    _test_home(tmp_path, monkeypatch)
    # The defaults of the tested checkout's own catalog, never the live one (as _root): a default only the live catalog
    # knows does not count for the check (restricted.catalog_default), and nothing is fetched.
    monkeypatch.setattr(plugin_catalog, "fetch_live_catalog", lambda *args, **kwargs: None)
    entries = [e for e in default_plugins.default_entries() if not _quiet_platform(e)]
    if not entries:
        return            # this Hermes installs no default that is no quiet platform plugin (before 1.0.0)
    names = sorted(e.name for e in entries)
    probes = sorted({str(t) for e in entries for t in (e.capabilities.provides_tools or ())})
    marks = tmp_path / "probe-marks"
    monkeypatch.setenv(PROBE_MARKS, str(marks))

    def forget_probes():
        for tool in probes:
            try:
                registry.deregister(tool)
            except Exception:  # noqa: BLE001 -- not registered in this run
                pass

    request.addfinalizer(forget_probes)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = w.root / "profiles" / "members"
    installed = _auto_enabled(home, monkeypatch, entries)
    assert sorted(installed["installed"]) == names, installed
    _apply_again(w, monkeypatch)
    listed = list(((_member_plain(w).get("plugins") or {}).get("disabled")) or [])
    assert sorted(listed) == names, listed
    if twin == "red_without_the_plugins_entries":
        def without(doc):
            doc["plugins"]["disabled"] = [n for n in doc["plugins"]["disabled"] if n not in names]
        _edit_member_config(w, without)
    marks.unlink(missing_ok=True)          # what the Apply's own questions to Hermes made it load is not a turn
    toolsets, tools = _turn_tools(w, _member_source(w, 419))
    _hooks_of_a_members_turn(w, home)
    ran = marks.read_text(encoding="utf-8").splitlines() if marks.exists() else []
    skipped = {name: _provider_loader_skips(home, name) for name in names}
    problems = _check(w).problems
    hermes.write_report(f"default-plugins-turned-off-{twin}", {"defaults": names, "toolsets": sorted(toolsets),
                                                               "tools": sorted(tools), "ran": ran, "skipped": skipped,
                                                               "problems": list(problems)})
    general = {e.name for e in entries if CATALOG_KINDS.get(e.category) != "model-provider"}
    if twin == "turned_off":
        assert toolsets <= {"ctx_discord_policy"} and tools == set(), (toolsets, tools)
        assert ran == [], ran                                            # not imported, not registered, no hook
        assert all(skipped.values()), skipped                            # Hermes' own verdict for its provider loader
        assert not problems, problems
    else:
        # The same steps run their code: Hermes imports each, registers the others and calls their hooks in a
        # member's turn, and their tools reach it (the Apply did not see their toolsets).
        assert {line.split(":", 1)[0] for line in ran if line.endswith(":imported")} == set(names), ran
        assert {line.split(":", 1)[0] for line in ran if line.endswith(":pre_llm_call")} == general, ran
        assert set(probes) <= tools, (probes, tools)
        assert any("plugins.disabled does not name it" in p for p in problems), problems


def test_a_clone_of_a_wide_default_profile_fails_and_names_the_paths(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, OPERATOR_CONFIG
                 + "hooks:\n  pre_llm_call:\n  - command: 'echo hi'\n"
                 + "mcp_servers:\n  files:\n    command: npx\n    args: ['-y', 'server-filesystem', '/']\n"
                 + "agent:\n  coding_context: 'on'\n  max_turns: 50\n"
                 + "secrets:\n  onepassword:\n    enabled: true\n"
                 + "providers:\n  corp:\n    base_url: http://127.0.0.1:9/v1\n    key_cmd: print-token\n"
                 + "terminal:\n  cwd: /\n")
    (root / "memories").mkdir()
    (root / "memories" / "MEMORY.md").write_text(f"{MEMORY_MARK}\n", encoding="utf-8")
    _provision("clone", clone_from="default", clone_config=True)
    from dsp import manage
    from dsp.managed import restricted

    try:
        result = manage.check_member_profile("clone", root, prepared=True)
    finally:
        _forget_plugin_modules()
    hermes.write_report("clone-profile", {"problems": list(result.problems)})
    paths = {f.path: f.kind for f in result.findings}
    assert not result.ok
    assert paths.get("hooks.pre_llm_call") == "locked", paths
    assert paths.get("agent.coding_context") == "locked", paths
    assert paths.get("secrets.onepassword.enabled") == "locked", paths
    assert paths.get("providers.corp.key_cmd") == "locked", paths
    assert any(p.startswith("mcp_servers.files") and k == "unclassified" for p, k in paths.items()), paths
    assert "terminal.cwd" not in paths and "agent.max_turns" not in paths      # the plugin's value; harmless


@pytest.mark.parametrize("unlocked", [["mcp_servers"]])
def test_the_operator_can_allow_what_is_not_classified_in_a_clone_but_not_what_is_locked(hermes, tmp_path,
                                                                                          monkeypatch, unlocked):
    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, OPERATOR_CONFIG
                 + "mcp_servers:\n  files:\n    command: npx\n"
                 + "hooks:\n  pre_llm_call:\n  - command: 'echo hi'\n")
    _provision("clone", clone_from="default", clone_config=True)
    from dsp import manage
    from dsp.managed import restricted

    try:
        result = manage.check_member_profile("clone", root, prepared=True, unlocked=(*unlocked, "hooks"))
    finally:
        _forget_plugin_modules()
    assert [f.path for f in result.findings] == ["hooks.pre_llm_call"], result.problems


# ── plugins.mcp_tools: overrides of the MCP servers a profile's plugins bring ─────────────────────────

def _mcp_servers_hermes_starts(home: Path) -> dict[str, bool]:
    """The MCP servers Hermes would start for the profile at ``home``, each with whether it is on: Hermes' MCP loader
    in the profile's scope (``_load_mcp_config``, what the gateway's discovery runs for each served profile,
    ``gateway/run.py:_discover_gateway_mcp_tools``; ``plugins.mcp_tools`` is laid over the servers of the profile's
    plugins there, ``tools/mcp/transport.py:_portable_mcp_servers``)."""
    import importlib

    from gateway.run import _profile_runtime_scope

    for name in ("tools.mcp.transport", "tools.mcp.config", "tools.mcp_tool_config"):   # main, 0.23.6, 0.23.2-0.23.5
        try:
            load = getattr(importlib.import_module(name), "_load_mcp_config", None)
        except ImportError:
            continue
        if load is not None:
            break
    else:
        raise AssertionError("this Hermes has no MCP loader _load_mcp_config")
    with _profile_runtime_scope(home):
        servers = load() or {}
    return {name: cfg.get("enabled", True) is not False and not cfg.get("disabled") for name, cfg in servers.items()}


def test_plugin_mcp_overrides_in_a_member_profile_start_no_server_and_stay_locked(hermes, tmp_path, monkeypatch):
    """``plugins.mcp_tools.<server>`` (``enabled``, ``include``, ``exclude``) sets which MCP servers of the profile's
    plugins Hermes starts and which of their tools it registers (``hermes_cli/mcp_config.py:
    apply_portable_server_overrides``). With the widest value a member profile still gets no server: no plugin it may
    enable brings one. The check refuses every value but ``false`` (a server turned off), and no entry of
    ``member_profile_keys`` opens it."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = w.root / "profiles" / "members"
    widest = {"worker": {"enabled": True, "include": ["delete_everything"]}}
    _edit_member_config(w, lambda doc: doc.setdefault("plugins", {}).update(mcp_tools=widest))
    from dsp.managed import restricted

    try:
        servers = _mcp_servers_hermes_starts(home)
        result = restricted.check("members", w.root)
        allowed_too = restricted.check("members", w.root, unlocked=["plugins.mcp_tools", "plugins"])
    finally:
        _forget_plugin_modules()
    hermes.write_report("plugins-mcp-tools", {"servers": servers, "problems": list(result.problems)})
    assert servers == {}, servers
    assert {f.path: f.kind for f in result.findings} == {"plugins.mcp_tools.worker.enabled": "locked",
                                                         "plugins.mcp_tools.worker.include": "locked"}, result.problems
    assert allowed_too.findings == result.findings, allowed_too.problems
    _edit_member_config(w, lambda doc: doc["plugins"].update(mcp_tools={"worker": {"enabled": False}}))
    from dsp.managed import restricted

    try:
        turned_off = restricted.check("members", w.root)
    finally:
        _forget_plugin_modules()
    assert turned_off.ok, turned_off.problems


# ── F8: a member's /<skill> ──────────────────────────────────────────────────────────────────────────

SKILL = "probe-skill"
SKILL_MARK = "MEMBER-SKILL-BODY-4718"


def _member_skill(w, name: str = SKILL, mark: str = SKILL_MARK) -> None:
    folder = w.root / "profiles" / "members" / "skills" / "probe" / name
    folder.mkdir(parents=True)
    (folder / "SKILL.md").write_text(f"---\nname: {name}\ndescription: A skill of the profile.\n---\n\n"
                                     f"# Probe\n\n{mark}\n", encoding="utf-8")


def _type_skill(w, monkeypatch, mid: int, text: str = f"/{SKILL} tell me", *, busy: bool = False) -> tuple[object, str]:
    """A member types ``text`` (``/<skill> ...``): Hermes' idle command dispatch in the routed profile's scope, up
    to the point where the (rewritten) text becomes the member's turn; with ``busy``, the dispatch of a command that
    arrives while the session runs a turn (``_busy_skill_turn``: rewritten the same way, queued as a turn of its own
    that never passes ``pre_gateway_dispatch``). ``(result, the turn's text)``; the text is the event's own when
    nothing was admitted (Hermes then hands it on as typed)."""
    from gateway.run import _profile_runtime_scope

    event = event_for(w, message(w, w.d.member, w.d.channel, mid, text))
    home = w.runner._resolve_profile_home_for_source(event.source)
    turn = {}

    async def admit(ev, source, key, *args, **kwargs):
        turn["text"] = ev.text
        return True, None

    # plumbing (by hand): the turn itself (the agent loop) is not run; its text is what this test reads
    monkeypatch.setattr(w.runner, "_admit_command_turn", admit, raising=False)
    if busy:
        # plumbing (by hand): the session authority a running gateway has (``active_authority`` reads it on a
        # runner built without its constructor); without one Hermes does not rewrite a command mid-run at all
        monkeypatch.setattr(w.runner, "session_authority", SimpleNamespace(route_epoch=lambda key: 0), raising=False)

    async def run():
        with _profile_runtime_scope(home):
            if busy:
                return await w.runner._busy_skill_turn(event, event.source, "contract-skill")
            return await w.runner._hm_dispatch_idle_commands(event, event.source, "contract-skill")

    result = asyncio.run(run())
    return result, str(turn.get("text") or event.text or "")


# Hermes can ask the operator's lists before it loads a skill for ``/<name>``, or not ask. With the command in
# ``discord.group_user_allowed_commands`` a member may run it either way, and what keeps the skill out is what the plugin writes.
LISTED = pytest.mark.parametrize("listed", [False, True], ids=["not_listed", "the_operator_lists_it"])


def _world(hermes, tmp_path, monkeypatch, listed: bool, *commands: str):
    """The world, with ``commands`` in the default profile's ``discord.group_user_allowed_commands`` when ``listed``."""
    lists = f"  group_user_allowed_commands: [{', '.join(commands)}]\n" if listed else ""
    return build_world(hermes, tmp_path, monkeypatch, extra_default=lists)


def _refusal(w, mid: int, command: str) -> Optional[str]:
    """What Hermes answers a member whom the operator's lists do not let run ``/<command>``; None where they do."""
    return w.runner._check_slash_access(event_for(w, message(w, w.d.member, w.d.channel, mid, f"/{command} go")).source, command)


ASKED = "asked-probe"
ASKED_MARK = "ASKED-SKILL-BODY-4728"


@pytest.fixture(scope="module")
def skills_need_the_list(hermes, tmp_path_factory) -> bool:
    """Whether this Hermes asks the operator's lists before it loads a skill for a member, asked once with a skill of its own:
    the refusal, or the skill. A third answer is a failure here. Each red test below holds to the one form this Hermes has."""
    with pytest.MonkeyPatch.context() as monkeypatch:
        tmp_path = tmp_path_factory.mktemp("asked")
        _test_home(tmp_path, monkeypatch)
        w = build_world(hermes, tmp_path, monkeypatch)
        _member_skill(w, ASKED, ASKED_MARK)
        refusal = _refusal(w, 367, ASKED)
        result, text = _type_skill(w, monkeypatch, 368, f"/{ASKED} go")
    refused = bool(refusal) and result == (True, refusal) and ASKED_MARK not in text
    loaded = result == (True, None) and ASKED_MARK in text
    assert refused is not loaded, (refusal, result, text[:300])
    hermes.write_report("skill-commands", {"the_operators_lists_are_asked": refused})
    return refused


def _loads_unless_refused(outcome: tuple[object, str], refusal: Optional[str], *marks: str) -> None:
    """``marks`` of the skill are in the turn; with ``refusal``, that is the whole answer and none of them is."""
    result, turn = outcome
    if refusal is None:
        assert result == (True, None) and all(mark in turn for mark in marks), (result, turn[:300])
    else:
        assert result == (True, refusal) and not any(mark in turn for mark in marks), (result, turn[:300])


@LISTED
def test_a_member_cannot_load_a_skill_of_the_prepared_profile(hermes, tmp_path, monkeypatch, listed):
    _test_home(tmp_path, monkeypatch)
    w = _world(hermes, tmp_path, monkeypatch, listed, SKILL)
    _member_skill(w)
    from dsp.managed import restricted

    try:
        before = restricted.check("members", w.root)
    finally:
        _forget_plugin_modules()
    assert any(SKILL in p and "not disabled (skills.disabled)" in p for p in before.problems), before.problems
    _apply_again(w, monkeypatch)
    from dsp.managed import restricted

    try:
        after = restricted.check("members", w.root)
    finally:
        _forget_plugin_modules()
    assert after.ok, after.problems
    result, text = _type_skill(w, monkeypatch, 370)
    assert SKILL_MARK not in text and "disabled" in str(result).lower(), (result, text[:200])


@LISTED
def test_red_a_member_loads_a_skill_by_typing_its_name(hermes, tmp_path, monkeypatch, skills_need_the_list, listed):
    """Without the plugin's lists. Where the operator lets everyone run the command, the skill is in the turn at every Hermes;
    where not, a Hermes that asks for that refuses the command, and one that does not ask loads the skill."""
    _test_home(tmp_path, monkeypatch)
    w = _world(hermes, tmp_path, monkeypatch, listed, SKILL)
    _member_skill(w)
    refusal = _refusal(w, 371, SKILL)
    assert (refusal is None) is listed
    _loads_unless_refused(_type_skill(w, monkeypatch, 372), refusal if skills_need_the_list else None, SKILL_MARK)


# ── B2/B8/B9: Hermes' essential skill, bundles and a command mid-run, without the plugin ────────────────

ESSENTIAL = "hermes-agent"
BUNDLE_MARK = "MEMBER-BUNDLE-NOTE-4720"


def _essential_skill(w, hermes) -> str:
    """Hermes' own ``hermes-agent`` skill in the member profile (as ``hermes profile create`` seeds the bundled
    skills); returns a line of its body that only a loaded skill puts into the turn."""
    import shutil

    source = hermes.src / "skills" / "autonomous-ai-agents" / ESSENTIAL
    shutil.copytree(source, w.root / "profiles" / "members" / "skills" / "autonomous-ai-agents" / ESSENTIAL)
    body = (source / "SKILL.md").read_text(encoding="utf-8").split("---", 2)[-1]
    return next(line.strip() for line in body.splitlines() if len(line.strip()) > 60 and "`" not in line)


def _bundle(w) -> None:
    folder = w.root / "profiles" / "members" / "skill-bundles"
    folder.mkdir(parents=True, exist_ok=True)
    (folder / "helpme.yaml").write_text(f"name: helpme\ndescription: A bundle.\nskills: [{SKILL}, {ESSENTIAL}]\n"
                                        f"instruction: {BUNDLE_MARK}\n", encoding="utf-8")


def _only_the_discord_list(w) -> None:
    """The plugin's skills.disabled taken out again, its Discord list kept (what 4.1.0 before H1 wrote)."""
    def change(doc):
        doc["skills"].pop("disabled", None)
    _edit_member_config(w, change)


@pytest.mark.parametrize("text, busy", [(f"/{ESSENTIAL} help", False), (f"@image:x\n/{ESSENTIAL} help", False),
                                        (f"/{SKILL} /{ESSENTIAL} go", False), (f"/{ESSENTIAL} help", True),
                                        (f"/{SKILL} tell me", True)])
@LISTED
def test_no_skill_of_the_prepared_profile_reaches_a_members_turn_not_even_hermes_essential_one(
        hermes, tmp_path, monkeypatch, text, busy, listed):
    """Without the plugin: the profile's ``skills.disabled`` holds every skill, and Hermes' loader then refuses
    each of them, its essential skill included, on the idle dispatch, behind a Desktop attachment line, stacked,
    and for a command that arrives while the session runs a turn; also where the operator lets everyone run the
    commands."""
    _test_home(tmp_path, monkeypatch)
    w = _world(hermes, tmp_path, monkeypatch, listed, SKILL, ESSENTIAL)
    _member_skill(w)
    line = _essential_skill(w, hermes)
    _apply_again(w, monkeypatch)
    result, turn = _type_skill(w, monkeypatch, 380, text, busy=busy)
    assert SKILL_MARK not in turn and line not in turn, (result, turn[:300])


@LISTED
def test_red_with_only_the_discord_list_a_member_loads_hermes_essential_skill(hermes, tmp_path, monkeypatch,
                                                                               skills_need_the_list, listed):
    _test_home(tmp_path, monkeypatch)
    w = _world(hermes, tmp_path, monkeypatch, listed, ESSENTIAL)
    line = _essential_skill(w, hermes)
    _apply_again(w, monkeypatch)
    _only_the_discord_list(w)
    refusal = _refusal(w, 386, ESSENTIAL)
    assert (refusal is None) is listed
    _loads_unless_refused(_type_skill(w, monkeypatch, 381, f"/{ESSENTIAL} help"), refusal if skills_need_the_list else None, line)


@LISTED
def test_red_with_only_the_discord_list_a_member_loads_hermes_essential_skill_mid_run(hermes, tmp_path, monkeypatch,
                                                                                       skills_need_the_list, listed):
    _test_home(tmp_path, monkeypatch)
    w = _world(hermes, tmp_path, monkeypatch, listed, ESSENTIAL)
    line = _essential_skill(w, hermes)
    _apply_again(w, monkeypatch)
    _only_the_discord_list(w)
    refusal = _refusal(w, 387, ESSENTIAL)
    assert (refusal is None) is listed
    _loads_unless_refused(_type_skill(w, monkeypatch, 382, f"/{ESSENTIAL} help", busy=True),
                          refusal if skills_need_the_list else None, line)


@LISTED
def test_a_bundle_in_the_member_home_is_reported_and_loads_no_skill(hermes, tmp_path, monkeypatch, listed):
    """A bundle the operator left in the member home: the check reports the folder, and even so no skill of the
    prepared profile reaches the turn through it (the bundle's own instruction is the operator's text), also where
    the operator lets everyone run the bundle's command."""
    _test_home(tmp_path, monkeypatch)
    w = _world(hermes, tmp_path, monkeypatch, listed, "helpme")
    _member_skill(w)
    line = _essential_skill(w, hermes)
    _apply_again(w, monkeypatch)
    _bundle(w)
    from dsp.managed import restricted

    try:
        result = restricted.check("members", w.root)
    finally:
        _forget_plugin_modules()
    assert any("holds skill bundles" in p for p in result.problems), result.problems
    for mid, busy in ((383, False), (384, True)):
        _result, turn = _type_skill(w, monkeypatch, mid, "/helpme now", busy=busy)
        assert SKILL_MARK not in turn and line not in turn, turn[:300]


@LISTED
def test_red_without_skills_disabled_a_bundle_loads_the_profiles_skills(hermes, tmp_path, monkeypatch, skills_need_the_list,
                                                                        listed):
    _test_home(tmp_path, monkeypatch)
    w = _world(hermes, tmp_path, monkeypatch, listed, "helpme")
    _member_skill(w)
    line = _essential_skill(w, hermes)
    _apply_again(w, monkeypatch)
    _only_the_discord_list(w)
    _bundle(w)
    refusal = _refusal(w, 388, "helpme")
    assert (refusal is None) is listed
    _loads_unless_refused(_type_skill(w, monkeypatch, 385, "/helpme now"), refusal if skills_need_the_list else None, line,
                          BUNDLE_MARK)


# ── B1: the channel history Hermes backfills into a turn ────────────────────────────────────────────

BACKFILL_MARK = "@url:https://example.invalid/backfill-4722"


def _backfilling(w, monkeypatch) -> list:
    """The adapter's history fetch, stubbed to return a channel message with a reference (no Discord connection);
    returns the list of calls it got."""
    calls = []

    async def fetch(channel, *args, **kwargs):
        calls.append(channel)
        return f"[Recent channel messages]\nsomeone: {BACKFILL_MARK}"

    # plumbing (by hand): Discord's channel history; whether the adapter asks for it is what this test reads
    monkeypatch.setattr(w.adapter, "_fetch_channel_context", fetch, raising=False)
    return calls


def test_the_plugins_configuration_keeps_the_channel_history_out_of_members_turns(hermes, tmp_path, monkeypatch):
    """Without the plugin: with discord.history_backfill: false (written by the plugin), Hermes' adapter fetches
    no channel history for a member's message: not on a mention gap, not on a reply. (The message replied to
    itself does reach the turn: the next test.)"""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    calls = _backfilling(w, monkeypatch)
    event = event_for(w, message(w, w.d.member, w.d.channel, 390, "hello"))
    reply = message(w, w.d.member, w.d.channel, 391, "and this")
    reply.reference = SimpleNamespace(message_id=389, channel_id=int(w.d.channel.id), guild_id=int(w.d.guild.id),
                                      resolved=None, cached_message=None, fail_if_not_exists=False)
    replied = event_for(w, reply)
    assert calls == [] and not getattr(event, "channel_context", None) and not getattr(replied, "channel_context", None)


REPLIED_MARK = "SOMEONE-ELSES-MESSAGE-4726"
REPLIED_FILE_MARK = "SOMEONE-ELSES-TEXT-ATTACHMENT-4727"


@pytest.mark.parametrize("author", ["someone_else", "the_member"])
def test_the_message_a_member_replies_to_joins_the_turn_without_channel_history_its_text_file_inlined_or_noted_by_path(
        hermes, tmp_path, monkeypatch, author):
    """Without the plugin, facts for the documentation: what ``history_backfill: false`` does not keep out. A
    member's reply brings the text of the message replied to (Hermes' reply pointer, added after the expansion)
    into the member's turn, also when someone else wrote it; no channel history joins it. The text of that
    message's text attachments joins it too (the adapter inlines them into the member's message, before the
    expansion, under a note that says so) on Hermes 1.0.0 and earlier and on main before 2026-12-09, whose
    attachment step takes no ``files_only``. Since NousResearch/hermes-agent#165870 (main, 2026-12-09) a file
    attached to a message someone else wrote is cached and noted by path instead, under a note that says its
    content is not inlined; a file the member wrote is still inlined."""
    import inspect

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    calls = _backfilling(w, monkeypatch)
    inlines_others_files = "files_only" not in inspect.signature(
        type(w.adapter)._collect_attachment_media).parameters
    inlined = author == "the_member" or inlines_others_files

    async def read():
        return f"{REPLIED_FILE_MARK}\n".encode()

    # plumbing (by hand): the adapter's own attachment step instead of the world's stand-in, and an attachment
    # whose bytes discord.py's Attachment.read would return (no Discord connection)
    monkeypatch.delattr(w.adapter, "_collect_attachment_media")
    attachment = SimpleNamespace(id=940000000000000077, filename="notes.txt", content_type="text/plain",
                                 size=len(REPLIED_FILE_MARK) + 1, url="https://cdn.example.invalid/notes.txt",
                                 read=read)
    writer = w.d.role_holder if author == "someone_else" else w.d.member
    other = message(w, writer, w.d.channel, 393, REPLIED_MARK, mention=False)
    other.attachments = [attachment]
    reply = message(w, w.d.member, w.d.channel, 394, "what does this say?")
    reply.reference = SimpleNamespace(message_id=393, channel_id=int(w.d.channel.id), guild_id=int(w.d.guild.id),
                                      resolved=other, cached_message=other, fail_if_not_exists=False)
    event = event_for(w, reply)
    assert event.reply_to_text and REPLIED_MARK in event.reply_to_text
    assert (REPLIED_FILE_MARK in event.text) is inlined                  # inlined before the expansion

    async def context_length(source, session_key):
        return 100000

    # plumbing (by hand): the model's context length, which the runner asks its model metadata for
    monkeypatch.setattr(w.runner, "_inbound_model_context_length", context_length, raising=False)
    turn = str(asyncio.run(w.runner._prepare_profile_scoped_inbound_message_text(
        event=event, source=event.source, history=[])) or "")
    assert REPLIED_MARK in turn and (REPLIED_FILE_MARK in turn) is inlined
    if inlined:
        assert "included below" in turn, turn[:600]
    else:                                                                # the cached file, named by its path
        assert any(str(u) in turn for u in event.media_urls) and "not inlined here" in turn, turn[:600]
    assert calls == [] and not getattr(event, "channel_context", None) and BACKFILL_MARK not in turn


def test_red_with_history_backfill_on_the_channel_history_joins_a_members_turn(hermes, tmp_path, monkeypatch):
    from contract.test_without_plugin import _hermes_objects

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    text = (w.root / "config.yaml").read_text(encoding="utf-8")
    assert "history_backfill: false" in text
    (w.root / "config.yaml").write_text(text.replace("history_backfill: false", "history_backfill: true"),
                                        encoding="utf-8")
    w = _hermes_objects(w.root)
    _backfilling(w, monkeypatch)
    from agent import context_references

    async def no_fetch(url):                                             # plumbing (by hand): no network
        return "fetched"

    monkeypatch.setattr(context_references, "_default_url_fetcher", no_fetch)
    event = event_for(w, message(w, w.d.member, w.d.channel, 392, "hello"))
    assert BACKFILL_MARK in str(getattr(event, "channel_context", "") or "")
    out = _prepare(w, monkeypatch, 393, "hello")
    assert "backfill-4722" in out                                        # it reaches the expansion step


# ── B7: the folders a member's @file:/@folder: reaches besides the working directory ────────────────

STAGED_MARK = "STAGED-FOR-SOMEONE-ELSE-4723"


@pytest.mark.parametrize("folder, reachable", [
    ("profiles/members/cache/documents", True),        # attachments of every member routed to this profile
    ("profiles/members/cache/images", True),
    ("profiles/members/cache/audio", True),
    ("profiles/members/images", True),
    ("profiles/members/attachments", True),
    ("profiles/members/composer-pastes", True),
    ("composer-pastes", True),                         # the Hermes root's Desktop pastes
    ("cache/documents", False),                        # the default profile's own attachments
    ("images", False),
    ("profiles/other/cache/documents", False),         # another member profile's attachments
])
def test_gap_without_the_plugin_a_member_reaches_the_profiles_staging_folders_and_the_roots_pastes(
        hermes, tmp_path, monkeypatch, folder, reachable):
    """Without the plugin, facts for the documentation (this test turns red when Hermes changes them): besides
    the working directory, Hermes lets ``@file:``/``@folder:`` with an absolute path into the active profile's
    staging folders (``cache/*``, ``images``, ``attachments``, ``composer-pastes``) and, on Hermes 1.0.0 and older,
    into the ``composer-pastes`` folder of the Hermes root (``agent/context_references.py:_agent_staged_path``,
    ``_composer_paste_roots``). Since Hermes 1.0.1 a turn confined to its own profile, a member's routed turn among
    them, is refused another profile's files, the root's pastes included (``_ensure_own_profile_path``, Hermes
    3ca143154a4). No configuration key or .env name of the profile moves or closes them. The default profile's
    attachments and another profile's stay out of reach."""
    from agent import context_references

    confined = hasattr(context_references, "_ensure_own_profile_path")
    roots_pastes = folder == "composer-pastes"
    reachable = reachable and not (roots_pastes and confined)
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    target = w.root / folder
    target.mkdir(parents=True, exist_ok=True)
    (target / "doc_0a1b2c_report.txt").write_text(f"{STAGED_MARK}\n", encoding="utf-8")
    read = _prepare(w, monkeypatch, 395, f"look @file:{target / 'doc_0a1b2c_report.txt'}")
    listed = _prepare(w, monkeypatch, 396, f"look @folder:{target}")
    assert (STAGED_MARK in read) is reachable, read[:300]
    assert ("doc_0a1b2c_report.txt" in listed.split("look @")[-1]) is reachable, listed[:300]
    if not reachable:
        assert ("belongs to another Hermes profile" if roots_pastes else "outside the allowed workspace") in read, \
            read[:300]


# ── B3/B4/B10 and the last good copy: what Hermes loads besides config.yaml as written ─────────────

SECRET_VALUE = "ENV-SECRET-VALUE-4724"


def _routed_config(w) -> dict:
    """The member profile's configuration as the gateway loads it for a routed turn (``_load_gateway_config`` inside
    Hermes' own runtime scope of the profile: its .env bound, the managed overlay applied)."""
    from gateway.run import _load_gateway_config, _profile_runtime_scope

    event = event_for(w, message(w, w.d.member, w.d.channel, 400, "hello"))
    with _profile_runtime_scope(w.runner._resolve_profile_home_for_source(event.source)):
        return _load_gateway_config()


def _check(w):
    from dsp.managed import restricted

    try:
        return restricted.check("members", w.root)
    finally:
        _forget_plugin_modules()


def _managed(tmp_path, monkeypatch, config: str = "", env: str = "") -> None:
    folder = tmp_path / "managed"
    folder.mkdir()
    if config:
        (folder / "config.yaml").write_text(config, encoding="utf-8")
    if env:
        (folder / ".env").write_text(env, encoding="utf-8")
    monkeypatch.setenv("HERMES_MANAGED_DIR", str(folder))


def test_the_check_reads_the_managed_overlay_hermes_lays_over_the_member_profile(hermes, tmp_path, monkeypatch):
    """An administrator's managed config.yaml wins over the profile's file at every leaf: Hermes resolves a member's
    @file: in the overlay's terminal.cwd. The check reports it by path, without the value."""
    home = _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    assert _check(w).ok
    _managed(tmp_path, monkeypatch, config=f"terminal:\n  cwd: {home}\nmcp_servers:\n  files:\n    command: npx\n",
             env="GATEWAY_PROXY_URL=http://elsewhere.invalid:8642\n")
    assert _routed_config(w)["terminal"]["cwd"] == str(home)               # what a routed turn gets
    assert HOME_MARK in _prepare(w, monkeypatch, 401, "summarise @file:notes.md")
    result = _check(w)
    found = {f.path: f.kind for f in result.findings}
    assert found.get("terminal.cwd") == "required" and found.get("mcp_servers.files.command") == "unclassified", found
    assert found.get("env:GATEWAY_PROXY_URL") == "locked", found
    assert not any(str(home) in p or "elsewhere.invalid" in p for p in result.problems), result.problems


@LISTED
def test_the_skill_check_reads_skills_disabled_as_hermes_loads_it(hermes, tmp_path, monkeypatch, skills_need_the_list, listed):
    """A managed overlay that replaces the profile's skills.disabled: Hermes' skill loader reads the list as loaded
    (``tools/skills_tool.py:_is_skill_disabled``, ``load_config``), so a member who may run the command loads Hermes'
    essential skill again, which only that list stops. The check reads the list as written and as loaded, and reports
    it, whoever may run the command (red before: the list as written covered every skill, the check passed)."""
    _test_home(tmp_path, monkeypatch)
    w = _world(hermes, tmp_path, monkeypatch, listed, ESSENTIAL)
    line = _essential_skill(w, hermes)
    _apply_again(w, monkeypatch)
    assert _check(w).ok
    _managed(tmp_path, monkeypatch, config="skills:\n  disabled: [some-other-skill]\n")
    refusal = _refusal(w, 403, ESSENTIAL)
    assert (refusal is None) is listed
    _loads_unless_refused(_type_skill(w, monkeypatch, 402, f"/{ESSENTIAL} help"),         # the gap: the skill reaches the turn
                          refusal if skills_need_the_list else None, line)
    result = _check(w)
    assert any(ESSENTIAL in p and "skills.disabled" in p and "as Hermes loads it" in p for p in result.problems), \
        result.problems


# Each value the plugin requires, replaced by an administrator's managed overlay (written over the prepared file).
OVERLAID_REQUIRED = {
    "platform_toolsets.discord": "platform_toolsets:\n  discord: [hermes-discord]\n",
    "gateway.strict": "gateway:\n  strict: false\n",
    "gateway.trust_recent_files": "gateway:\n  trust_recent_files: true\n",
    "terminal.cwd": "terminal:\n  cwd: /\n",
    "memory.memory_enabled": "memory:\n  memory_enabled: true\n",
    "memory.user_profile_enabled": "memory:\n  user_profile_enabled: true\n",
    "display.credits_notices": "display:\n  credits_notices: true\n",
    "agent.disabled_toolsets": "agent:\n  disabled_toolsets: [memory]\n",
    "plugins.auto_apply": "plugins:\n  auto_apply: true\n",
    "session_search.allow_cross_profile": "session_search:\n  allow_cross_profile: true\n",
    "auth.inherit_default_logins": "auth:\n  inherit_default_logins: true\n",
}


@pytest.mark.parametrize("path", sorted(OVERLAID_REQUIRED))
def test_a_managed_overlay_over_a_required_value_is_reported(hermes, tmp_path, monkeypatch, path):
    """The same class as skills.disabled for every value the plugin requires: an overlay that replaces it is what a
    routed turn gets, and the check reports the path (every required value is covered here)."""
    from dsp.managed import allowed

    assert set(OVERLAID_REQUIRED) == {allowed.dotted(p) for p in allowed.REQUIRED_VALUES}
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    assert _check(w).ok
    _managed(tmp_path, monkeypatch, config=OVERLAID_REQUIRED[path])
    from hermes_yaml import safe_load

    section, key = path.split(".")
    assert _routed_config(w)[section][key] == safe_load(OVERLAID_REQUIRED[path])[section][key]     # what a turn gets
    result = _check(w)
    if path == "auth.inherit_default_logins":              # nothing is asked there on a Hermes that does not have it
        from hermes_cli.config import DEFAULT_CONFIG

        if "inherit_default_logins" not in DEFAULT_CONFIG["auth"]:
            assert result.ok, result.problems
            return
    assert path in {f.path for f in result.findings if f.kind == "required"}, result.problems


def test_a_reference_to_the_profiles_env_is_refused_where_its_value_would_reach_a_member(hermes, tmp_path,
                                                                                         monkeypatch):
    """Hermes expands ${VAR} from the profile's .env when it loads the file for a routed turn: a system prompt that
    names one hands the model the value. The check refuses the reference there, never shows the value, and passes
    one that is a provider's key as a whole."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _member_dotenv(w, f"OPENROUTER_API_KEY={SECRET_VALUE}\n")

    def refer(doc):
        doc.setdefault("agent", {})["system_prompt"] = "You help. ${OPENROUTER_API_KEY}"
        doc["model"] = {"default": "test-model", "provider": "openrouter", "api_key": "${OPENROUTER_API_KEY}"}

    _edit_member_config(w, refer)
    routed = _routed_config(w)
    assert SECRET_VALUE in routed["agent"]["system_prompt"]                # the gap the rule closes
    result = _check(w)
    assert [f.path for f in result.findings] == ["agent.system_prompt"], result.problems
    assert not any(SECRET_VALUE in p for p in result.problems)


def test_a_gateway_json_in_the_member_home_is_read_by_hermes_and_reported(hermes, tmp_path, monkeypatch):
    """Hermes reads <home>/gateway.json as the base of a profile's gateway configuration: a platform enabled there
    is one Hermes would start for the profile."""
    import json

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    member = w.root / "profiles" / "members"
    assert not (member / "gateway.json").exists()                          # Hermes does not write one
    (member / "gateway.json").write_text(json.dumps({"platforms": {"telegram": {
        "enabled": True, "token": "8123456789:AAEhBP0av28kTq6xLzG4d1Yy3fK9mWc2RtE"}}}),
                                         encoding="utf-8")
    from gateway.config import Platform, load_gateway_config
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(member))
    try:
        config = load_gateway_config()
    finally:
        reset_hermes_home_override(token)
        _clear_bridged_env(monkeypatch)
    assert config.platforms[Platform.TELEGRAM].enabled is True
    assert any("gateway.json holds settings" in p for p in _check(w).problems)
    (member / "gateway.json").write_text("{}", encoding="utf-8")
    assert _check(w).ok


def _as_a_fresh_process(path: Path) -> None:
    """Test only: Hermes' in-process memory of ``path`` (its last good parse, its effective and raw caches) dropped, as
    a process that never read the file has it."""
    from hermes_cli import config as hermes_config
    from hermes_cli import config_effective

    config_effective._LAST_GOOD_USER_RAW.pop(str(path), None)
    config_effective._EFFECTIVE_CACHE.pop(str(path), None)
    getattr(hermes_config, "_RAW_CONFIG_CACHE", {}).pop(str(path), None)


def test_a_broken_member_config_is_reported_while_hermes_serves_the_prepared_copy(hermes, tmp_path, monkeypatch):
    """A broken config.yaml: a process that never parsed the file serves Hermes' newest good copy of it
    (``hermes_cli/config_effective.py:_recover_user_raw``). Hermes writes that copy when it parses the file as the
    active home; since Hermes 1.0.1 (6dde8a83c84) a load that its shared parse cache answers writes none, and in the
    process that applied, the cache answers every later load: the newest copy stayed the file from before the plugin
    prepared it, wide again (issue #602). The plugin's Apply has Hermes write the good copy of the file it wrote
    (``hermes_api.keep_good_copy``). The check reports the broken file."""
    from hermes_cli.config_effective import load_user_config_effective
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    member = w.root / "profiles" / "members"
    path = member / "config.yaml"
    path.write_text("platform_toolsets: [\n", encoding="utf-8")
    _as_a_fresh_process(path)
    token = set_hermes_home_override(str(member))
    try:
        served = load_user_config_effective(path)
    finally:
        reset_hermes_home_override(token)
    assert served["platform_toolsets"]["discord"] == ["ctx_discord_policy", "no_mcp"]
    assert any("cannot be read" in p for p in _check(w).problems)


def test_an_apply_that_writes_nothing_into_a_member_profile_still_makes_the_file_hermes_good_copy(hermes, tmp_path,
                                                                                                  monkeypatch):
    """A member profile prepared before (by 4.2.0, or by hand), so an Apply has nothing to write there, while Hermes'
    newest good copy of it is an older, wider file: the Apply makes the file the newest good copy all the same."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    member = w.root / "profiles" / "members"
    path, backups = member / "config.yaml", member / "backups" / "config"
    for old in backups.glob("config.yaml.good.*"):
        old.unlink()
    (backups / "config.yaml.good.20260101-000000").write_text("plugins:\n  enabled: [ctx_discord_policy]\n",
                                                              encoding="utf-8")
    before = path.read_bytes()
    _apply_again(w, monkeypatch)
    from hermes_cli.config_backups import list_config_backups

    assert path.read_bytes() == before                                   # nothing written into the profile
    newest = list_config_backups(path, "good")[:1]
    assert newest and newest[0].read_bytes() == before, newest


BROKEN_CONFIG = "platform_toolsets: [\n"


def _after_first_call(owner, name: str, then, monkeypatch) -> None:
    """``owner.name`` replaced by a wrapper that runs ``then()`` once, right after the first call returned (an editor
    saving the file at that moment). ``raising=False``: a name this version of the plugin does not have stays unused."""
    original = getattr(owner, name, None)
    done = []

    def wrapper(*args, **kwargs):
        result = original(*args, **kwargs)
        if not done:
            done.append(True)
            then()
        return result

    if original is not None:
        monkeypatch.setattr(owner, name, wrapper)


def _newest_good_copy(path: Path) -> bytes:
    from hermes_cli.config_backups import list_config_backups

    newest = list_config_backups(path, "good")[:1]
    assert newest, "no good copy"
    return newest[0].read_bytes()


def _parses(data: bytes) -> bool:
    from hermes_yaml import safe_load

    try:
        return isinstance(safe_load(data.decode("utf-8")), dict)
    except Exception:  # noqa: BLE001 -- does not parse
        return False


def test_a_member_config_saved_broken_after_the_plugin_parsed_it_never_passes_as_hermes_good_copy(hermes, tmp_path,
                                                                                                   monkeypatch):
    """The member profile's file is saved broken right after the plugin parsed it, before Hermes copies it: Hermes'
    writer copies the file as it is on disk, so its newest good copy is a version nobody parsed, which leaves a process
    that finds the file broken without its configuration. The plugin compares the copy with the bytes it parsed and says
    so; it deletes nothing in Hermes' folder. (Red before: the plugin parsed the file, then read it again for the
    comparison, and the broken bytes passed as checked.)"""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    member = w.root / "profiles" / "members"
    path = member / "config.yaml"
    from dsp import hermes_api

    copies = sorted(p.name for p in (member / "backups" / "config").glob("config.yaml.good.*"))
    path.write_text(path.read_text(encoding="utf-8") + "# saved again\n", encoding="utf-8")   # a copy is owed
    save_broken = lambda: path.write_text(BROKEN_CONFIG, encoding="utf-8")                    # noqa: E731
    _after_first_call(hermes_api, "_yaml_mapping", save_broken, monkeypatch)                  # this version
    _after_first_call(hermes_api, "read_config_plain", save_broken, monkeypatch)              # 4.2.1 as first built
    try:
        why = hermes_api.keep_good_copy(member)
    finally:
        _forget_plugin_modules()
    newest = _newest_good_copy(path)
    assert why is not None and "does not parse" in why, why                                   # never a silent pass
    assert not _parses(newest)                                                 # Hermes copied the broken file
    kept = {p.name for p in (member / "backups" / "config").glob("config.yaml.good.*")}
    assert set(copies) <= kept, (copies, kept)                                 # the plugin deleted none


def test_a_broken_copy_of_a_version_saved_meanwhile_is_followed_by_the_file_once_it_parses(hermes, tmp_path,
                                                                                          monkeypatch):
    """The file is saved broken after the plugin parsed it, and complete again right after Hermes copied the broken
    one (an editor's truncate-then-write): the plugin has Hermes copy the file as it is then, so the newest good copy
    parses, and says that it is a version this run did not check."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    member = w.root / "profiles" / "members"
    path = member / "config.yaml"
    from hermes_cli import config_backups

    from dsp import hermes_api

    complete = path.read_text(encoding="utf-8") + "# saved again, complete\n"
    path.write_text(path.read_text(encoding="utf-8") + "# saved again\n", encoding="utf-8")   # a copy is owed
    save_broken = lambda: path.write_text(BROKEN_CONFIG, encoding="utf-8")                    # noqa: E731
    _after_first_call(hermes_api, "_yaml_mapping", save_broken, monkeypatch)
    _after_first_call(hermes_api, "read_config_plain", save_broken, monkeypatch)
    save_complete = lambda: path.write_text(complete, encoding="utf-8")                       # noqa: E731
    _after_first_call(config_backups, "backup_config", save_complete, monkeypatch)
    try:
        why = hermes_api.keep_good_copy(member)
    finally:
        _forget_plugin_modules()
    newest = _newest_good_copy(path)
    assert newest == complete.encode("utf-8") and _parses(newest), newest[:200]
    assert why is not None and "saved while the plugin applied" in why, why


def test_red_a_wide_good_copy_newer_than_the_prepared_file_is_what_hermes_serves(hermes, tmp_path, monkeypatch):
    from hermes_cli import config_effective
    from hermes_cli.config_effective import load_user_config_effective
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    member = w.root / "profiles" / "members"
    path = member / "config.yaml"
    backups = member / "backups" / "config"
    for old in backups.glob("config.yaml.good.*"):
        old.unlink()                                                       # as if never loaded since preparing
    prepared = path.read_text(encoding="utf-8")
    path.write_text("model:\n  default: test-model\nplatform_toolsets:\n  discord: [hermes-discord]\n", encoding="utf-8")
    token = set_hermes_home_override(str(member))
    try:
        load_user_config_effective(path)                                   # a wide copy loaded and kept
        path.write_text("platform_toolsets: [\n", encoding="utf-8")
        config_effective._LAST_GOOD_USER_RAW.pop(str(path), None)
        config_effective._EFFECTIVE_CACHE.pop(str(path), None)
        served = load_user_config_effective(path)
    finally:
        reset_hermes_home_override(token)
    assert "ctx_discord_policy" in prepared and served["platform_toolsets"]["discord"] == ["hermes-discord"]


# What Hermes attaches to a member's answer. ``gateway/platforms/base.py`` fixes the Hermes home and root when it is
# imported (``_HERMES_HOME``, ``_HERMES_ROOT``, the static cache roots): a gateway process has them from its start.
# In this test process they belong to whichever home was set at the first import, not to a test's root, so the
# delivery check runs in a process of its own, started on the test's root as a gateway is.
_DELIVERY_PROBE = """
import json, sys
from pathlib import Path
from gateway.platforms import base
from gateway.media_policy import media_delivery_strict
from gateway.run import _profile_runtime_scope

home, paths = Path(sys.argv[1]), sys.argv[2:]
with _profile_runtime_scope(home):
    out = {"root": str(base._HERMES_ROOT), "strict": media_delivery_strict(),
           "delivered": {p: base.validate_media_delivery_path(p) for p in paths}}
print(json.dumps(out))
"""


def _delivered_in_a_gateway_process(hermes, root: Path, home: Path, paths: list[Path]) -> dict:
    """What ``validate_media_delivery_path`` accepts in a member's turn (the profile at ``home``, Hermes' own runtime
    scope of a routed turn), in a process whose Hermes was imported with ``HERMES_HOME`` on ``root``."""
    import json
    import subprocess
    import sys

    env = {**os.environ, "HERMES_HOME": str(root)}
    done = subprocess.run([sys.executable, "-c", _DELIVERY_PROBE, str(home), *map(str, paths)], cwd=str(hermes.src),
                          env=env, capture_output=True, text=True, timeout=120)
    assert done.returncode == 0, (done.stdout[-2000:], done.stderr[-2000:])
    return json.loads(done.stdout.strip().splitlines()[-1])


def test_without_the_plugin_strict_delivery_attaches_every_profiles_cache_and_nothing_else(hermes, tmp_path,
                                                                                             monkeypatch):
    """Without the plugin, facts for the documentation (this test turns red when Hermes changes them). With the
    plugin's ``gateway.strict: true`` and ``trust_recent_files: false`` in the member profile, a ``MEDIA:`` line or
    a bare path in a member's answer attaches a document from the cache of any profile of the Hermes root: the
    member profile's, the default profile's and a third one's (``gateway/platforms/base.py:
    validate_media_delivery_path`` trusts ``_media_delivery_allowed_roots`` "unconditionally, regardless of mode",
    and those are the launch home's caches and ``<root>/profiles/*/cache/*``). A file outside every cache root is
    not attached, old or freshly written."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    from hermes_cli.profiles import create_profile

    create_profile("third", no_alias=True, no_skills=True, seed_model=False)
    old = time.time() - 86400
    files = {}
    for name, folder in (("member cache", w.root / "profiles" / "members" / "cache" / "documents"),
                         ("default cache", w.root / "cache" / "documents"),
                         ("third profile cache", w.root / "profiles" / "third" / "cache" / "documents"),
                         ("old outside", tmp_path / "host"), ("fresh outside", tmp_path / "host")):
        folder.mkdir(parents=True, exist_ok=True)
        path = folder / f"doc_0a1b2c3d4e5f_{name.replace(' ', '_')}.txt"
        path.write_text(f"{STAGED_MARK}\n", encoding="utf-8")
        if name != "fresh outside":
            os.utime(path, (old, old))
        files[name] = path
    seen = _delivered_in_a_gateway_process(hermes, w.root, w.root / "profiles" / "members", list(files.values()))
    hermes.write_report("media-delivery", seen)
    assert Path(seen["root"]).resolve() == w.root.resolve(), seen          # Hermes' root as a gateway's start fixes it
    assert seen["strict"] is True, seen
    delivered = {name: seen["delivered"][str(path)] for name, path in files.items()}
    assert delivered == {"member cache": str(files["member cache"].resolve()),
                         "default cache": str(files["default cache"].resolve()),
                         "third profile cache": str(files["third profile cache"].resolve()),
                         "old outside": None, "fresh outside": None}, delivered


# ── the operator's account: credits notices ─────────────────────────────────────────────────────────

def _credits_notices(w, monkeypatch, mid: int) -> list:
    """The notices an agent of a member's turn emits about a Nous account at 75 % of its cap: Hermes' own notice
    policy (``agent.rate_limit_credits``, the mixin ``AIAgent`` runs it from) in the routed profile's scope, which
    reads ``display.credits_notices`` there. The account state is Hermes' own development fixture
    (``HERMES_DEV_CREDITS_FIXTURE``): no request is made. In a Discord turn the gateway binds ``notice_callback`` to
    a send into the member's chat (``gateway/run_turn_runner.py:_notice_callback_sync``)."""
    from agent.credits_tracker import new_credits_latch
    from agent.rate_limit_credits import RateLimitCreditsMixin
    from agent.status_output import StatusOutputMixin
    from gateway.run import _profile_runtime_scope

    monkeypatch.setenv("HERMES_DEV_CREDITS", "1")
    monkeypatch.setenv("HERMES_DEV_CREDITS_FIXTURE", "sub_75pct")

    class Agent(RateLimitCreditsMixin, StatusOutputMixin):
        """plumbing (by hand): the two parts of ``AIAgent`` the notice path runs, with the attributes it reads and
        the latch ``agent/agent_init.py`` gives every agent"""

    sent: list = []
    agent = Agent()
    agent.provider, agent.model, agent.session_id = "nous", "test-model", f"contract-credits-{mid}"
    agent.base_url = "https://inference-api.nousresearch.com/v1"
    agent.notice_callback, agent.notice_clear_callback = sent.append, None
    agent._credits_state = agent._credits_session_start_micros = None
    agent._credits_latch = new_credits_latch()
    event = event_for(w, message(w, w.d.member, w.d.channel, mid, "hello"))
    with _profile_runtime_scope(w.runner._resolve_profile_home_for_source(event.source)):
        agent._capture_credits(None)
    return [str(getattr(n, "text", n)) for n in sent]


def test_a_member_profile_sends_members_no_notice_about_the_operators_account(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    assert _credits_notices(w, monkeypatch, 410) == []
    assert _check(w).ok


def test_red_without_credits_notices_off_members_get_the_operators_account_figures(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _edit_member_config(w, lambda doc: doc.get("display", {}).pop("credits_notices", None))
    notices = _credits_notices(w, monkeypatch, 411)
    assert notices and any("$" in n for n in notices), notices


def _auto_apply(w, mid: int) -> bool:
    """Whether Hermes' plugin update tick would apply updates for the profile a member's message is routed to: Hermes'
    own switch (``hermes_cli/plugins_cadence.py:auto_apply_enabled``) read in that profile's scope, as the gateway's
    housekeeping runs it once per served profile (``gateway/run.py``, ``profile_scoped_chore``)."""
    from hermes_cli.plugins_cadence import auto_apply_enabled

    from gateway.run import _profile_runtime_scope

    event = event_for(w, message(w, w.d.member, w.d.channel, mid, "hello"))
    with _profile_runtime_scope(w.runner._resolve_profile_home_for_source(event.source)):
        return auto_apply_enabled()


def test_a_member_profile_does_not_update_its_plugins_by_itself(hermes, tmp_path, monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    assert _auto_apply(w, 412) is False
    assert _check(w).ok


def test_red_without_auto_apply_off_hermes_follows_its_default(hermes, tmp_path, monkeypatch):
    """Without the key Hermes' default decides: on from Hermes 1.0.4 (3250cf5eae1), off before."""
    from hermes_cli.config import DEFAULT_CONFIG

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _edit_member_config(w, lambda doc: doc.get("plugins", {}).pop("auto_apply", None))
    assert _auto_apply(w, 413) is bool(DEFAULT_CONFIG["plugins"].get("auto_apply"))
    assert [f.path for f in _check(w).findings] == ["plugins.auto_apply"]


@pytest.mark.parametrize("value", [True, {"enabled": False}], ids=["true", "a_mapping"])
def test_red_grok_voice_in_voice_channels_follows_the_member_profile_and_the_check_refuses_it(hermes, tmp_path,
                                                                                               monkeypatch, value):
    """``voice.grok_live.discord`` (Hermes 1.0.3): a ``/voice join`` runs in the scope of the profile the message is
    routed to, and the adapter starts a Grok Voice session when that profile's switch is on
    (``GrokVoiceCalls.load_config``, read in the join). For a member's join that is the member profile's file. Hermes
    reads the switch with ``is_truthy_value``, so a non-empty mapping there is on as well (``{enabled: false}``)."""
    from hermes_cli.config import DEFAULT_CONFIG

    from gateway.run import _profile_runtime_scope

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    try:
        from gateway.voice_realtime.calls import GrokVoiceCalls
    except ImportError:                    # before Hermes 1.0.3: no live voice in voice channels, and no such key
        assert "grok_live" not in (DEFAULT_CONFIG.get("voice") or {})
        return
    event = event_for(w, message(w, w.d.member, w.d.channel, 414, "/voice join"))
    home = w.runner._resolve_profile_home_for_source(event.source)
    with _profile_runtime_scope(home):
        assert GrokVoiceCalls.load_config() is None
    _edit_member_config(w, lambda doc: doc.setdefault("voice", {}).setdefault("grok_live", {}).update(discord=value))
    with _profile_runtime_scope(home):
        assert GrokVoiceCalls.load_config() is not None                 # the gap the rule closes
    result = _check(w)
    assert [(f.path, f.kind) for f in result.findings] == [("voice.grok_live.discord", "locked")], result.problems


def _switch_on(key: str, home) -> bool:
    """Whether Hermes reads a locked switch of the member profile as on, in that profile's routed scope, where its
    reader reads it: the skill loader (``agent/skill_preprocessing.py``, ``inline_shell`` by truthiness) and the SSRF
    guard (``url_safety._resolve_allow_private_urls``: the profile's own ``security`` and legacy ``browser`` keys)."""
    from gateway.run import _profile_runtime_scope

    with _profile_runtime_scope(home):
        if key == "skills.inline_shell":
            from agent.skill_preprocessing import load_skills_config

            return bool(load_skills_config().get("inline_shell", False))
        try:
            from utils import url_safety
        except ImportError:                                            # before Hermes 1.0: tools/url_safety.py
            from tools import url_safety
        return url_safety._resolve_allow_private_urls()


@pytest.mark.parametrize("key, value", [("skills.inline_shell", {"enabled": False}),
                                        ("security.allow_private_urls", {"enabled": False}),
                                        ("browser.allow_private_urls", True)],
                         ids=["inline_shell_as_a_mapping", "allow_private_urls_as_a_mapping", "the_legacy_spelling"])
def test_red_a_locked_switch_on_through_a_mapping_or_its_legacy_spelling_is_refused(hermes, tmp_path, monkeypatch,
                                                                                    key, value):
    """A mapping at a locked switch is on for Hermes, read in a member's routed scope where Hermes reads it, and so is
    ``browser.allow_private_urls``, which Hermes reads as ``security.allow_private_urls``. With the member profile as
    the plugin prepared it each is off; the check reports each such value as locked."""
    monkeypatch.delenv("HERMES_ALLOW_PRIVATE_URLS", raising=False)
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    event = event_for(w, message(w, w.d.member, w.d.channel, 415, "hi"))
    home = w.runner._resolve_profile_home_for_source(event.source)
    assert _switch_on(key, home) is False
    section, name = key.split(".")
    _edit_member_config(w, lambda doc: doc.setdefault(section, {}).update({name: value}))
    assert _switch_on(key, home) is True                                # the gap the reading closes
    result = _check(w)
    assert [(f.path, f.kind) for f in result.findings] == [(key, "locked")], result.problems


# ── choosing a profile: the dry run and the real preparation agree ─────────────────────────────────

WIDE_DEFAULT = ("hooks:\n  pre_llm_call:\n  - command: 'echo hi'\n"
                "mcp_servers:\n  files:\n    command: npx\n"
                "agent:\n  max_turns: 50\n")


def _choice_bundle(home: Path, tmp_path: Path, monkeypatch) -> None:
    (home / "skill-bundles").mkdir(exist_ok=True)
    (home / "skill-bundles" / "helpme.yaml").write_text("name: helpme\nskills: [hermes-agent]\ninstruction: help\n",
                                                        encoding="utf-8")


def _choice_gateway_json(home: Path, tmp_path: Path, monkeypatch) -> None:
    (home / "gateway.json").write_text('{"platforms": {"telegram": {"enabled": true}}}', encoding="utf-8")


def _choice_locked_env(home: Path, tmp_path: Path, monkeypatch) -> None:
    with (home / ".env").open("a", encoding="utf-8") as fh:
        fh.write("\nGATEWAY_PROXY_URL=http://elsewhere.invalid:8642\n")


def _choice_allowed_env(home: Path, tmp_path: Path, monkeypatch) -> None:
    with (home / ".env").open("a", encoding="utf-8") as fh:
        fh.write("\nMY_PROVIDER_REGION=zq-region-7\n")


def _choice_unallowed_env(home: Path, tmp_path: Path, monkeypatch) -> None:
    with (home / ".env").open("a", encoding="utf-8") as fh:
        fh.write("\nMY_OTHER_SETTING=zq-7\n")


def _choice_overlay(home: Path, tmp_path: Path, monkeypatch) -> None:
    _managed(tmp_path, monkeypatch, config="terminal:\n  cwd: /\n")


# (state, extra default config, clone the default profile, change to the new profile's home, eligible)
CHOICE_STATES = {
    "fresh": ("", False, None, True),
    "clone of a wide default profile": (WIDE_DEFAULT, True, None, False),
    "with a skill bundle": ("", False, _choice_bundle, False),
    "with a gateway.json that enables a platform": ("", False, _choice_gateway_json, False),
    "with a locked .env name": ("", False, _choice_locked_env, False),
    "with a .env name the operator allows": ("", False, _choice_allowed_env, True),
    "with a .env name nobody allows": ("", False, _choice_unallowed_env, False),
    "under a managed overlay that moves terminal.cwd": ("", False, _choice_overlay, False),
}
OPERATOR_SETTINGS = (f"plugins:\n  entries:\n    ctx_discord_policy:\n      settings:\n        operators: ['{OP}']\n"
                     "        member_profile_keys: 'env:MY_PROVIDER_REGION'\n")


@pytest.mark.parametrize("state", sorted(CHOICE_STATES))
def test_a_profile_offered_for_members_passes_once_prepared_and_one_refused_still_fails(hermes, tmp_path, monkeypatch,
                                                                                         state):
    """What ``/policy``, the settings page and every setter offer (``manage.eligible_profiles``: the check as the
    profile would be once prepared, in memory) is what the check says after the plugin really prepared it: for a
    profile Hermes creates, a clone of a wide default profile, and a new profile with a skill bundle, a gateway.json
    that enables a platform, a locked .env name, a .env name the operator allows or nobody allows, and under a
    managed overlay. A profile the configuration manager refuses is prepared with the plugin's own writer (the
    wish, the file, the working directory) to show it still fails."""
    extra, clone, change, eligible = CHOICE_STATES[state]
    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, OPERATOR_CONFIG + extra + OPERATOR_SETTINGS)
    (root / ".env").write_text("OPENROUTER_API_KEY=k1\n", encoding="utf-8")
    _provision("cand", **({"clone_from": "default", "clone_config": True} if clone else {}))
    home = root / "profiles" / "cand"
    install_in(home)
    if change is not None:
        change(home, tmp_path, monkeypatch)
    from dsp import config as plugin_config, hermes_api, manage
    from dsp.capabilities import Capabilities
    from dsp.managed import workspace
    from dsp.managed.apply import Refused, apply
    from dsp.managed.desired import Desired, Server, member_wish
    from dsp.managed.liveness import GatewayStart
    from dsp.managed.reconcile import reconcile

    try:
        offered = "cand" in manage.eligible_profiles(root).eligible
        dry = manage.check_member_profile("cand", root, prepared=True)
        desired = Desired(operators=(OP,), general_profile="cand", caps=Capabilities(),
                          servers=(Server(GUILD, "active", "cand", member_roles=(GUILD,)),),
                          unlocked=plugin_config.member_profile_keys(root))
        served = ("default", "cand")
        try:
            apply(desired, root=root, start=GatewayStart(1, time.time() - 60, served))
            report = apply(desired, root=root, start=GatewayStart(2, time.time() + 60, served))
            admitted = report.admitted == [GUILD]
        except Refused:
            admitted = False
            doc = hermes_api.read_config_raw(home)
            reconcile(doc, {"lists": {}, "scalars": {}}, member_wish("cand", home, hermes_api.skill_names(home) or ()))
            hermes_api.write_config_raw(home, doc)
            if workspace.inspect(home)[0] == workspace.MISSING:
                workspace.create(home)
        real = manage.check_member_profile("cand", root)
    finally:
        _forget_plugin_modules()
    hermes.write_report(f"choice-{state.replace(' ', '-')}", {"offered": offered, "dry": list(dry.problems),
                                                              "real": list(real.problems), "admitted": admitted})
    assert offered is dry.ok is real.ok is admitted is eligible, (dry.problems, real.problems)
    if not eligible:
        assert set(dry.problems) <= set(real.problems) | {p for p in dry.problems if "working directory" in p}, (
            dry.problems, real.problems)


# ── a member session that runs across the upgrade: its stored system prompt ───────────────────────

SESSION = "contract-member-session"


def _fake_llm(hermes, monkeypatch):
    """Hermes' own recording loopback provider (``tests/fakes/fake_llm_provider.py`` of the tested checkout, loaded
    by path under a name of this test, for the test's duration): the request bodies are what the model was sent."""
    import importlib.util
    import sys

    name = "hermes_contract_fake_llm_provider"
    spec = importlib.util.spec_from_file_location(name, hermes.src / "tests" / "fakes" / "fake_llm_provider.py")
    module = importlib.util.module_from_spec(spec)
    monkeypatch.setitem(sys.modules, name, module)          # its dataclasses look their module up there
    spec.loader.exec_module(module)
    return module


def _session_store(home: Path, *, create: bool):
    """The member profile's session store (``state.db``), as each Hermes opens it, with the session's row created
    first where ``create`` (the gateway opens the row before the turn): ``persistence_assembly`` where Hermes has it
    (main, 0.23.5), else ``hermes_state.SessionDB`` (0.23.2), as Hermes' own prompt-refresh test does on each.
    ``(store, the AIAgent keywords for it)``."""
    try:
        from persistence.conversation.sessions import NewSession
        from persistence_assembly import open_persistence, profile_scope
    except ImportError:
        from hermes_state import SessionDB

        db = SessionDB(db_path=home / "state.db")
        if create:
            db.ensure_session(SESSION, source="discord")
        return db, {"session_db": db}
    store = open_persistence(profile_scope(home=home))
    if create:
        store.sessions.create(NewSession(session_id=SESSION, source="discord"))
    return store, {"session_db": store, "persistence": store}


def _session_agent(home: Path, srv, store_kwargs: dict):
    """A real ``AIAgent`` for the member's session, built in the routed profile's scope (as the gateway builds it)
    on the loopback provider."""
    from gateway.run import _profile_runtime_scope
    from run_agent import AIAgent

    with _profile_runtime_scope(home):
        return AIAgent(provider="custom", base_url=srv.base_url, api_key="sk-fake-e2e", model="fake-model",
                       session_id=SESSION, quiet_mode=True, platform="discord", **store_kwargs)


def _session_turn(home: Path, srv, agent, text: str, history: list) -> tuple[list, str]:
    """One turn of the member's session in the routed profile's scope: ``(history, the system prompt the model was
    sent)``."""
    from gateway.run import _profile_runtime_scope

    start = len(srv.requests)
    with _profile_runtime_scope(home):
        messages = agent.run_conversation(text, conversation_history=history, task_id="contract")["messages"]
    # The turn's own request comes first; auxiliary ones (a session title) may follow and quote the text.
    for record in srv.requests[start:]:
        sent = record["body"].get("messages") or []
        if sent and sent[-1].get("role") == "user" and text in str(sent[-1].get("content")) \
                and len(sent) == len(history) + 2:
            content = sent[0]["content"]
            system = "".join(b.get("text", "") for b in content) if isinstance(content, list) else content
            assert sent[0]["role"] == "system" and system == agent._cached_system_prompt
            return messages, system
    raise AssertionError("the model was sent no request with the turn's text")


def _cache_keys(home: Path) -> dict:
    """What the gateway compares to keep a session's agent warm across turns (``_extract_cache_busting_config`` of
    the member profile's raw config; the model, the provider and the toolsets stay the same here)."""
    from gateway.run import GatewayRunner
    from hermes_cli.config import read_user_config_raw

    return GatewayRunner._extract_cache_busting_config(read_user_config_raw(home / "config.yaml"))


def _refresh_prompts(hermes, root: Path) -> str:
    """The operator's ``hermes -p members sessions refresh-prompts``: Hermes' CLI in a process of its own (the
    profile flag is read when the CLI starts), on this test's Hermes root."""
    import subprocess
    import sys

    env = {**os.environ, "HERMES_HOME": str(root)}
    done = subprocess.run([sys.executable, "-m", "hermes_cli.main", "-p", "members", "sessions", "refresh-prompts"],
                          cwd=str(hermes.src), env=env, capture_output=True, text=True, timeout=120)
    assert done.returncode == 0, (done.stdout[-2000:], done.stderr[-2000:])
    return done.stdout


@pytest.mark.parametrize("next_turn", ["the same warm agent", "a new runner", "the warm agent after refresh-prompts"])
def test_a_member_session_that_runs_across_the_upgrade(hermes, tmp_path, monkeypatch, next_turn):
    """Facts for the documentation of the upgrade (this test turns red when Hermes changes them). A member's session
    started on a profile as 4.0.0 prepared it (no terminal.cwd, memory on): its system prompt holds the gateway
    home's context file and the profile's memory files. The plugin prepares the profile (an upgrade's Apply); the
    gateway keeps the session's agent warm (the keys it compares did not change). What the next turn of that
    session sends the model:

    * the same warm agent (no restart): the old prompt, the context file and the memory files included;
    * a new runner (a restart; Hermes restores a stored prompt only while the working directory it names is the
      current one, ``_stored_prompt_matches_runtime``): a rebuilt prompt, without any of them;
    * the warm agent after ``hermes -p members sessions refresh-prompts``: a rebuilt prompt without the context
      file, but with the memory files (the agent read the memory switches when it was built)."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = w.root / "profiles" / "members"
    _member_memories(w)
    _edit_member_config(w, _without("terminal.cwd", "memory.memory_enabled", "memory.user_profile_enabled"))
    fake = _fake_llm(hermes, monkeypatch)
    with fake.FakeLLMServer() as srv:
        store, kwargs = _session_store(home, create=True)
        agent = _session_agent(home, srv, kwargs)
        history, before = _session_turn(home, srv, agent, "hello there", [])
        keys_before = _cache_keys(home)
        _apply_again(w, monkeypatch)
        assert _cache_keys(home) == keys_before                    # the gateway reuses the warm agent
        if next_turn == "a new runner":
            agent.close()
            store.close()
            store, kwargs = _session_store(home, create=False)
            agent = _session_agent(home, srv, kwargs)
        elif next_turn == "the warm agent after refresh-prompts":
            _refresh_prompts(hermes, w.root)
        history, after = _session_turn(home, srv, agent, "and again", history)
        agent.close()
        store.close()
    hermes.write_report(f"session-prompt-{next_turn.replace(' ', '-')}", {
        "before": {m: m in before for m in (AGENTS_MARK, CLAUDE_MARK, MEMORY_MARK, USER_MARK)},
        "after": {m: m in after for m in (AGENTS_MARK, CLAUDE_MARK, MEMORY_MARK, USER_MARK)}})
    assert AGENTS_MARK in before and MEMORY_MARK in before and USER_MARK in before
    kept = {"the same warm agent": {AGENTS_MARK, MEMORY_MARK, USER_MARK}, "a new runner": set(),
            "the warm agent after refresh-prompts": {MEMORY_MARK, USER_MARK}}[next_turn]
    assert {m for m in (AGENTS_MARK, CLAUDE_MARK, MEMORY_MARK, USER_MARK) if m in after} == kept, next_turn
