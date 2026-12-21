"""Is a Hermes profile narrow enough to run members' turns? Fail closed: any doubt is a problem.

A member's turn runs in the routed profile's home with that profile's configuration
(``gateway/run_turn.py:_run_agent_display_settings``). What the plugin requires of such a profile:

* it is a named profile (never ``default``: unrouted traffic and the operators run there) and it exists;
* its ``config.yaml`` exists and parses. Hermes reads a missing or broken file of a routed profile as
  empty (``gateway/run.py:_load_gateway_config`` returns ``{}`` on any error) and then gives the turn the
  platform's default toolsets (``hermes_cli/tools_config.py:_get_platform_tools`` without a saved list:
  ``hermes-discord``) and the default media rules;
* every key path in it is on the allowlist (:mod:`.allowed`): the values the plugin writes are there
  (``platform_toolsets.discord: [ctx_discord_policy, no_mcp]``, ``gateway.strict: true``,
  ``gateway.trust_recent_files: false``, ``terminal.cwd`` on the profile's empty working directory,
  ``memory.memory_enabled: false``, ``memory.user_profile_enabled: false``), nothing locked is set (hooks,
  secret managers, a proxy to another Hermes, a platform bot of its own, a plugin host launcher, provider
  commands, a Codex app-server runtime, extra skill sources, ...), ``plugins.enabled`` holds no plugin but this
  one, Hermes' bundled platform adapters and the platform plugins Hermes installed by default
  (:func:`default_platform_plugins`), besides the other plugins Hermes installed by default while
  ``plugins.disabled`` names them (:func:`defaults_to_turn_off`; the plugin writes those entries), and every other
  key is one the allowlist knows to be harmless or
  the operator allowed (``unlocked``). A key nobody classified is a problem: a newer Hermes key stays closed
  until someone looks at it;
* the same holds for the configuration as Hermes loads it (:func:`effective_findings`): the administrator's managed
  overlay laid over every leaf and ``${VAR}`` references expanded (``hermes_cli/config_effective.py``). A finding
  there that the file as written does not have counts too, shown by path and reason, never by value; a ``${...}``
  reference itself is a finding outside a provider's ``api_key``/``base_url`` (:func:`allowed.env_ref_findings`);
* every name its ``.env`` sets is on the allowlist of names (:func:`allowed.env_finding`, built on Hermes' own
  classification of .env names): model providers' credentials and endpoints; never ``DISCORD_BOT_TOKEN`` or
  another platform adapter's credentials and settings (a bot of its own, with this profile's command rules,
  which have no admin list), ``GATEWAY_PROXY_URL``/``GATEWAY_PROXY_KEY`` (``gateway/run_turn.py:536-549``: the
  turn would run on another Hermes server), ``HERMES_ACCEPT_HOOKS``, ``HERMES_ENABLE_PROJECT_PLUGINS``, or a
  terminal backend other than local; any other name only where the operator allowed it (``env:<NAME>``); the
  same for the administrator's managed ``.env``, which Hermes lays over every profile's secret scope. A name the
  running Hermes takes as a platform adapter's setting or credential counts as one whatever its own list files it
  under (:func:`env_categories`);
* Hermes would install no plugin of a feature that left its core into the home (:func:`left_core_problems`): for a
  home it counts as using one, and whose config.yaml does not rule the install out, it installs and enables the
  feature's catalog plugin there by itself, at the next agent or gateway start;
* its home holds no ``gateway.json`` with settings: Hermes reads it as the base of the profile's gateway
  configuration and starts a platform it enables (``gateway/config_loader.py:26-38``,
  ``gateway/run_adapters.py:1145-1157,1383-1411``);
* its home holds no cron jobs (``cron/jobs.json``): the gateway's ticker runs the jobs of every served profile
  with that profile's configuration, without a member's message (``gateway/run.py:1641-1656``,
  ``cron/jobs.py:88-92``);
* its home holds no gateway hook handlers (``hooks/``, loaded per served home: ``gateway/hooks.py:129-152``),
  no skill bundles (``skill-bundles/``: ``/<bundle>`` loads skills into a member's turn) and no plugin folder but
  this plugin's and those of :func:`default_platform_plugins`, besides Hermes' install records and the folders of
  :func:`defaults_to_turn_off` that ``plugins.disabled`` names, as written and as Hermes loads it (``plugins/``:
  model-provider plugins load from there whatever ``plugins.enabled`` says, unless ``plugins.disabled`` names them,
  ``providers/__init__.py:_plugin_disabled``);
* the plugin itself is installed in its home and enabled there (:func:`second_line_problems`): Hermes asks the
  plugins of the profile a message is routed to, so without that copy nothing of the plugin checks members'
  messages and turns;
* its working directory (:mod:`.workspace`) exists, is a real folder and is empty but for its empty git
  repository: members' ``@file:``/``@folder:``/``@diff``/``@git:`` references and the system prompt's context
  files resolve there;
* every skill Hermes finds for it is in ``skills.disabled`` (a YAML list), as written and as Hermes loads it (the
  plugin writes the same names into ``skills.platform_disabled.discord`` as a second barrier): a member who types
  ``/<skill>`` loads it into the turn, and Hermes asks no admin right for that
  (``gateway/run_inbound.py:_hm_skill_slash_rewrite``). Only the global list stops Hermes' essential skill
  (``hermes-agent``), see :func:`_skill_problems`;
* its toolsets are an allowlist (``desired.ALLOWED_TOOLSETS``: the plugin's own). Hermes reads the Discord list
  as complete only while it names a toolset registered in the process, and turns toolsets on beside it by itself:
  ``x_search`` where xAI credentials are present (on the path it takes when the list names no registered toolset,
  ``_composite_toolsets``), every plugin toolset the profile has not declined, newly shipped ones, a platform's own
  (``hermes_cli/tools_config.py:_get_platform_tools``). So ``agent.disabled_toolsets``, which Hermes takes off last
  on every path and again in the turn (``gateway/run_turn.py:_resolve_turn_toolsets``,
  ``model_tools.py:_select_tool_names``), must name every toolset Hermes could give the turn but the plugin's
  (:func:`toolsets_to_disable`; a finding of the allowlist names what is missing, and apply adds it); and where
  Hermes can be asked (``hermes_api.effective_discord_toolsets``), what it resolves for Discord is nothing but the
  plugin's toolset, as this process sees it and as a process would in which the plugin's toolset is not registered
  (the plugin not loaded for the profile, or its tool not registered). Where Hermes is there and cannot answer,
  that is a problem too.
"""

from __future__ import annotations

import copy
import json
import logging
import os
import re
import threading
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Iterable, Optional

from .. import hermes_api
from . import allowed, workspace
from .desired import ALLOWED_TOOLSETS, MEMBER_TOOLSETS, NO_MCP, PLUGIN, TOOLSETS_OFF_KEY

logger = logging.getLogger("ctx_discord_policy")


@dataclass(frozen=True)
class ProfileCheck:
    name: str
    problems: tuple[str, ...] = field(default_factory=tuple)
    # the allowlist's findings among the problems, for a view that tells the operator which ones they may allow
    findings: tuple[allowed.Finding, ...] = field(default_factory=tuple, compare=False)

    @property
    def ok(self) -> bool:
        return not self.problems


def bundled_platform_plugins() -> frozenset[str]:
    """The entries of ``plugins.enabled`` that name a platform adapter Hermes ships (``platforms/<name>`` with a
    manifest, ``hermes_api.plugin_manifest``: ``plugin.yaml``, else ``plugin.yml``, in Hermes' bundled plugins folder
    where Hermes finds it, ``HERMES_BUNDLED_PLUGINS`` included: ``hermes_api.bundled_plugins_dir``), as Hermes names
    the plugin: its
    registry key ``platforms/<name>`` and its manifest's ``name`` (the folder's name without one), read from the
    manifest as Hermes parses it (``hermes_cli/plugins_manifest.py:parse_manifest_file``: the whole file, Hermes'
    YAML loader, ``data.get("name", <folder>)``), whatever spelling the YAML uses. Hermes compares the entries exactly
    (``plugin_identity.plugin_listed``). A manifest the plugin cannot read or parse as a mapping leaves the folder out:
    Hermes loads no plugin from it either."""
    plugins = hermes_api.bundled_plugins_dir()
    if plugins is None:
        return frozenset()
    names: set[str] = set()
    try:
        folders = sorted(p for p in (plugins / "platforms").iterdir() if p.is_dir())
    except OSError:
        folders = []
    for folder in folders:
        manifest = hermes_api.plugin_manifest(folder)
        if manifest is None:
            continue
        try:
            data = hermes_api.yaml_mapping(hermes_api.read_small(manifest))
        except (OSError, ValueError):     # left out: its name is no platform adapter a member profile may enable
            continue
        if data is None:
            continue
        names.add(f"platforms/{folder.name}")
        name = data.get("name", folder.name)
        if isinstance(name, str):
            names.add(name)
    return frozenset(n for n in names if n)


# Hermes' install records in a profile's plugins folder (``hermes_cli/plugins_cmd_git.py``: every install writes
# one, ``hermes plugins install`` of this plugin included): files, which Hermes never loads as a plugin.
INSTALL_RECORD = ".install-metadata.json"
INSTALL_RECORDS = frozenset({INSTALL_RECORD, f"{INSTALL_RECORD}.lock"})
_PLUGIN_NAME = re.compile(r"[a-z0-9_-]{1,64}")      # a catalog name (``hermes_cli/plugin_catalog.py:_NAME_RE``)
# ``hooks`` is the spelling Hermes' manifest reader takes for ``provides_hooks`` where that is not there
# (``hermes_cli/plugins_manifest.py:parse_manifest_file``; the fremd review of 4.2.5): either counts.
_DECLARED = ("provides_tools", "provides_hooks", "hooks", "provides_middleware")
# The catalog tiers whose entries Hermes installs by default (``hermes_cli/plugin_catalog.py:DEFAULT_TIERS``).
DEFAULT_TIERS = frozenset({"official", "verified"})


def default_platform_plugins(home: Optional[Path]) -> dict[str, frozenset[str]]:
    """The platform plugins Hermes installed into ``home`` as catalog defaults, each with the ``.env`` names its
    manifest declares. From Hermes 0.24.0 every home gets QQ Bot and Weixin installed and enabled once
    (``hermes_cli/default_plugins.py``: ``hermes profile create``, ``hermes update``, the first start); each registers
    a platform and nothing else and stays idle without its credentials, which are locked like every platform
    adapter's (:func:`env_check`). One counts when (a) the profile's ``_default_plugins_installed`` names it,
    (b) Hermes' own shipped catalog makes it a platform default (:func:`catalog_platform_default`: the name comes
    from Hermes, not from the profile checked), (c) Hermes' install record in the profile's plugins folder ties the
    folder to that catalog entry and its repository (:func:`_installed_from`), (d) ``plugins/<name>/plugin.yaml`` is
    a file in a real folder, names the plugin and has ``kind: platform`` (how Hermes reads the kind,
    ``hermes_cli/plugins_manifest.py:_manifest_kind``), and (e) it declares no tools, hooks or middleware. A default
    only Hermes' live catalog knows does not count (closed: the folder stays a finding). Whether the code in the
    folder is the catalog's is not checked: whoever can write the profile's home can still place other code under
    such a name; the check only no longer takes the name from the profile. Hermes' resolver must still give a
    member's Discord turn nothing but the plugin's toolset (:func:`home_problems`)."""
    return _split_defaults(_installed_defaults(home))[0]


def _split_defaults(installed: dict[str, tuple[str, dict[str, Any]]]) -> tuple[dict[str, frozenset[str]],
                                                                                   frozenset[str]]:
    """``installed`` (:func:`_installed_defaults`) as (the quiet platform plugins with the ``.env`` names their
    manifests declare, (e) of :func:`default_platform_plugins`; the others, :func:`defaults_to_turn_off`)."""
    quiet: dict[str, frozenset[str]] = {}
    for name, (category, data) in installed.items():
        kind = data.get("kind")
        if category != "platform" or not isinstance(kind, str) or kind.strip().lower() != "platform" \
                or any(data.get(key) for key in _DECLARED):
            continue
        env = set()
        for key in ("requires_env", "optional_env"):
            for item in data.get(key) if isinstance(data.get(key), list) else ():
                value = item.get("name") if isinstance(item, dict) else item
                if isinstance(value, str) and value.strip():
                    env.add(value.strip())
        quiet[name] = frozenset(env)
    return quiet, frozenset(installed) - frozenset(quiet)


def defaults_to_turn_off(home: Optional[Path]) -> frozenset[str]:
    """The plugins Hermes' default installer put into ``home`` that are no quiet platform plugin
    (:func:`default_platform_plugins`): what the plugin turns off in a member profile it prepares, by naming them in
    its ``plugins.disabled`` (``desired.member_wish``). Since Hermes 1.0.0 every new home gets the Google model
    provider (``plugin-catalog/google.yaml``, ``default: ">=1.0.0"``, category models: its code runs whenever the
    profile is served) and Hermes Mobile (``plugin-catalog/hermes-mobile-app-connector.yaml``, ``default: true``, a
    platform plugin with tools for a paired phone and hooks in every turn) installed and enabled
    (``hermes_cli/default_plugins.py``). Hermes' disable wins over ``plugins.enabled`` in every loader
    (``hermes_cli/plugins_discovery.py:gate_manifest``, ``providers/__init__.py:_plugin_disabled``), so none of their
    code runs for members' turns; the folder stays, and Hermes' record of the install keeps its installer from
    enabling them again (``_default_plugins_installed``). One counts as :func:`default_platform_plugins` does, by
    (a) to (d), whatever its catalog category; a plugin placed by hand, or installed by anyone but Hermes' default
    installer, does not, and stays a finding the operator acts on."""
    return _split_defaults(_installed_defaults(home))[1]


def _installed_defaults(home: Optional[Path]) -> dict[str, tuple[str, dict[str, Any]]]:
    """name -> (Hermes' catalog category, the installed ``plugin.yaml`` as data) for every plugin Hermes' default
    installer put into ``home`` (:func:`default_platform_plugins`, (a) to (d))."""
    if home is None:
        return {}
    config = hermes_api.read_config_plain(home) or {}
    found: dict[str, tuple[str, dict[str, Any]]] = {}
    listed = sorted(_listed(config.get("_default_plugins_installed")))
    records = _install_records(home) if listed else {}
    for name in listed:
        folder = Path(home) / "plugins" / name
        manifest = folder / "plugin.yaml"
        try:
            if not _PLUGIN_NAME.fullmatch(name) or folder.is_symlink() or not folder.is_dir() \
                    or manifest.is_symlink() or not manifest.is_file():
                continue
        except OSError:
            continue          # cannot be looked at: not counted, so the plugins folder's rule names it
        entry = catalog_default(name)
        if entry is None or not _installed_from(records.get(name), name, entry[0]):
            continue
        data = hermes_api.read_yaml_cached(manifest, limit=hermes_api.SMALL_FILE_LIMIT) or {}
        if str(data.get("name") or "").strip() != name:
            continue
        found[name] = (entry[1], data)
    return found


def catalog_platform_default(name: str) -> Optional[str]:
    """The repository Hermes' shipped plugin catalog names for ``name`` when its entry marks ``name`` a platform
    default (:func:`catalog_default` with ``category: platform``), else None."""
    entry = catalog_default(name)
    return entry[0] if entry is not None and entry[1] == "platform" else None


def catalog_default(name: str) -> Optional[tuple[str, str]]:
    """``(repository, category)`` Hermes' shipped plugin catalog names for ``name`` when its entry marks ``name`` a
    default, else None. Read as a file (``<Hermes>/plugin-catalog/<name>.yaml``, what Hermes falls back to without
    its live catalog), its fields as Hermes' ``entry_from_mapping`` takes them: ``name`` exactly as written there, ``default``
    one Hermes reads as a default on some release (``hermes_api.catalog_default_written``: ``true`` or a version spec;
    whether this Hermes release installs it, and whether its core still ships a platform, is Hermes' to judge when it
    installs, ``hermes_cli/default_plugins.py:_filter_defaults``, and a home may hold what an earlier release installed:
    the check asks only whether Hermes' catalog makes the name a default at all), a tier Hermes installs by default
    (:data:`DEFAULT_TIERS`, ``str(tier or "community")``), and the category ``str(category or "desktop")``, both
    compared as written; an entry whose category is none of Hermes' (``hermes_api.CATALOG_CATEGORIES``) Hermes drops,
    so it is none either. None without Hermes or without its shipped catalog (a Hermes installed without
    ``plugin-catalog/``: no default counts then), for a name the catalog does not list so, and for an entry the plugin
    cannot read. ``name`` must be a catalog name (:data:`_PLUGIN_NAME`)."""
    root = hermes_api.project_root()
    if root is None or not _PLUGIN_NAME.fullmatch(name):
        return None
    data = hermes_api.read_yaml_cached(root / "plugin-catalog" / f"{name}.yaml", limit=hermes_api.SMALL_FILE_LIMIT)
    if not data or str(data.get("name") or "") != name or str(data.get("tier") or "community") not in DEFAULT_TIERS:
        return None
    if not hermes_api.catalog_default_written(data.get("default")):
        return None
    repo, category = data.get("repo"), str(data.get("category") or "desktop")
    if not (isinstance(repo, str) and repo.strip()) or category not in hermes_api.CATALOG_CATEGORIES:
        return None
    return repo.strip(), category


def _install_records(home: Path) -> dict[str, Any]:
    """Hermes' install records of ``home``'s plugins folder (:data:`INSTALL_RECORD`, one row per plugin folder,
    ``hermes_cli/plugins_cmd_git.py``); {} when there is none, it is a link, or it cannot be read."""
    path = Path(home) / "plugins" / INSTALL_RECORD
    try:
        if path.is_symlink():
            return {}
        data = json.loads(hermes_api.read_small(path).decode("utf-8-sig"))
    except (OSError, ValueError, RecursionError):   # also no regular file, larger than the plugin reads, too deep
        return {}
    return data if isinstance(data, dict) else {}


def _installed_from(row: Any, name: str, repo: str) -> bool:
    """Whether install record ``row`` ties a folder to catalog entry ``name`` and its repository ``repo``, installed at
    a reviewed pin of the catalog: its ``catalog`` block, as Hermes' installer writes it
    (``hermes_cli/plugins_cmd_install.py``: ``name``, ``repo``, ``tier``, ``pin``, ``sha``; ``pin`` is empty for an
    install off the catalog's pin with ``--ref``, which Hermes' default installer never makes). An older record
    without that block does not."""
    block = row.get("catalog") if isinstance(row, dict) else None
    return isinstance(block, dict) and str(block.get("name") or "").strip() == name \
        and isinstance(block.get("repo"), str) and block["repo"].strip() == repo \
        and isinstance(block.get("pin"), str) and bool(block["pin"].strip())


def context(home: Optional[Path], platform_plugins: Optional[Iterable[str]] = None, *,
            toolsets_off: Optional[frozenset[str]] = frozenset()) -> allowed.Context:
    """What the allowlist needs to know about this Hermes and the profile whose home is ``home``: the plugins that may
    be enabled are this one, Hermes' bundled platform adapters and the home's :func:`default_platform_plugins`,
    whose names count as platform names too (a block of its own for one is locked like any platform's);
    ``toolsets_off``: what ``agent.disabled_toolsets`` must name (:func:`toolsets_to_disable`; empty asks for
    nothing, for a view that collects only what the operator may allow). The other plugins Hermes' default installer
    put there (:func:`defaults_to_turn_off`) may stay in ``plugins.enabled`` while ``plugins.disabled`` names them;
    a speech provider counts only where this Hermes ships it as its own (``hermes_api.builtin_speech_providers``)."""
    quiet, off = _split_defaults(_installed_defaults(home))
    defaults = frozenset(quiet)
    stt, tts = hermes_api.builtin_speech_providers()
    return allowed.Context(
        workspace=workspace.path(home) if home is not None else None,
        platform_plugins=frozenset(bundled_platform_plugins() if platform_plugins is None else platform_plugins)
        | defaults,
        platforms=hermes_api.platform_names() | defaults,
        toolsets_off=toolsets_off,
        defaults_off=off,
        stt_providers=stt, tts_providers=tts)


def _resolver_view(config: Optional[dict[str, Any]]) -> dict[str, Any]:
    """``config`` (plain data) as the plugin prepares it for Hermes' resolver: its Discord list the plugin's, and
    without ``agent.disabled_toolsets``, so the resolver shows every toolset it would turn on beside the list."""
    view = copy.deepcopy(config) if isinstance(config, dict) else {}
    section = view.get("platform_toolsets") if isinstance(view.get("platform_toolsets"), dict) else {}
    view["platform_toolsets"] = {**section, "discord": list(MEMBER_TOOLSETS)}
    agent = view.get("agent")
    if isinstance(agent, dict):
        view["agent"] = {k: v for k, v in agent.items() if k != TOOLSETS_OFF_KEY.split(".", 1)[1]}
    return view


def toolsets_to_disable(home: Optional[Path], config: Optional[dict[str, Any]]) -> Optional[frozenset[str]]:
    """Every toolset Hermes could give a member's Discord turn in the profile whose home is ``home`` but the
    plugin's own (``desired.ALLOWED_TOOLSETS``): what ``member_wish`` writes into ``agent.disabled_toolsets`` and the
    check requires there. The toolsets Hermes knows (``hermes_api.toolset_names``: its toolset table and the plugin
    toolsets) and what its resolver turns on for ``config`` as the plugin prepares it (:func:`_resolver_view`, the
    administrator's managed overlay included), as this process sees it and as a process would in which the plugin's
    toolset is not registered. Computed anew on every apply and check: a toolset a newer Hermes or another plugin
    brings makes the check fail until the next apply adds it. ``frozenset()`` without Hermes (the plugin's unit
    tests); None where Hermes is there and cannot answer."""
    if home is None or not hermes_api.hermes_available():
        return frozenset()
    known = hermes_api.toolset_names()
    view = _resolver_view(config)
    seen = hermes_api.effective_discord_toolsets(home, view)
    unseen = hermes_api.effective_discord_toolsets(home, view, unregistered=ALLOWED_TOOLSETS)
    if known is None or seen is None or unseen is None:
        return None
    return frozenset(known | seen | unseen) - ALLOWED_TOOLSETS - {NO_MCP}


def toolsets_off_form_problem(config: Any) -> Optional[str]:
    """Why the plugin cannot write its entries into the profile's ``agent.disabled_toolsets``, or None: a value that
    is not a YAML list. Hermes reads a text as a single name, or as a list when it is a list literal (``hermes
    config set`` stores one that way); the plugin's list writer would join its entries into the text, which Hermes
    then reads as one name. An empty text counts too: the list writer keeps the text form for it, and the check
    would refuse what the apply wrote."""
    agent = config.get("agent") if isinstance(config, dict) else None
    value = agent.get(TOOLSETS_OFF_KEY.split(".", 1)[1]) if isinstance(agent, dict) else None
    if value is None or isinstance(value, list):
        return None
    return (f"{TOOLSETS_OFF_KEY} is not a YAML list (the plugin adds its entries to a YAML list only; `hermes config "
            "set` stores a list as text): write it as a list in config.yaml, then apply")


_COMPUTE = object()


def check_config(name: str, config: Optional[dict[str, Any]], *, home: Optional[Path] = None,
                 platform_plugins: Optional[Iterable[str]] = None, unlocked: Iterable[str] = (),
                 toolsets_off: Any = _COMPUTE) -> ProfileCheck:
    """The configuration's part of the rules above for one profile (``config``: plain data, ``None`` = missing or
    unreadable; ``home``: the profile's home, for its working directory and the toolsets it must turn off;
    ``toolsets_off``: those toolsets when the caller has them, :func:`toolsets_to_disable`)."""
    if name == "default":
        return ProfileCheck(name, ("the default profile is where unrouted messages and the operators run; it "
                                   "cannot be a member profile",))
    if config is None:
        return ProfileCheck(name, (_unread_config_text(home),))
    off = toolsets_to_disable(home, config) if toolsets_off is _COMPUTE else toolsets_off
    found = tuple(allowed.findings(config, context=context(home, platform_plugins, toolsets_off=off),
                                   unlocked=unlocked)) + _extra_body_findings(config)
    return ProfileCheck(name, tuple(f.text for f in found), found)


# What a model call carries beside the messages (``model.extra_body``, and the same under the auxiliary, fallback and
# delegation routes): Hermes adds it to every model call of a member's turn (measured on main for #738: 1 000 keys there
# took a turn 8 s more, 2 500 keys 13 s). A real profile sets a few provider options there; more values than this, in
# any ``extra_body`` of the file, are a finding.
EXTRA_BODY_VALUES = 64


def _extra_body_findings(config: Any) -> tuple[allowed.Finding, ...]:
    """A finding for each ``extra_body`` of ``config`` (plain data) holding more than :data:`EXTRA_BODY_VALUES` values
    (each mapping, list, key and item counted)."""
    found = []
    stack: list[tuple[str, Any]] = [("", config)]
    while stack:
        path, value = stack.pop()
        if isinstance(value, dict):
            for key, child in value.items():
                child_path = f"{path}.{key}" if path else str(key)
                if str(key) == "extra_body" and _count_values(child) > EXTRA_BODY_VALUES:
                    found.append(allowed.Finding(child_path, allowed.LOCKED, (
                        f"{child_path} holds more than {EXTRA_BODY_VALUES} values: Hermes adds it to every model call of "
                        "a member's turn and works through it each time, so it is bounded; keep it to the options "
                        "the provider needs")))
                else:
                    stack.append((child_path, child))
        elif isinstance(value, list):
            stack.extend((f"{path}[{i}]", child) for i, child in enumerate(value))
    return tuple(sorted(found))


def _count_values(value: Any) -> int:
    count, stack = 0, [value]
    while stack:
        item = stack.pop()
        count += 1
        if isinstance(item, dict):
            stack.extend(item.keys())
            stack.extend(item.values())
        elif isinstance(item, list):
            stack.extend(item)
    return count


def _unread_config_text(home: Optional[Path]) -> str:
    """The finding for a member profile whose ``config.yaml`` the check cannot take as plain data, with its cause
    (``hermes_api.config_read_problem``; the review of 4.2.5: two keys that read as one were named as a file missing or
    unreadable, which Hermes reads)."""
    why = hermes_api.config_read_problem(home) if home is not None else None
    if why is None or why[0] == "missing":
        return ("its config.yaml is missing or cannot be read: Hermes would run members' turns with the platform's "
                "default tools")
    if why[0] == "copy":
        return (f"its config.yaml holds what the check cannot compare ({why[1]}): Hermes reads the file, the check "
                "compares a plain copy of it whose keys are text, so it cannot say what members' turns would get; "
                "write each key of a mapping once, as text")
    return (f"its config.yaml cannot be read ({why[1]}): Hermes would run members' turns with the platform's default "
            "tools")


# Said of config.yaml where the preview judges the file the plugin is about to write: the plugin names every skill of the
# profile twice there (``skills.disabled`` and ``skills.platform_disabled.discord``), about two values a skill.
PREPARED_NOTE = (" (as the plugin would write it: it names each of the profile's skills twice there, to keep them off "
                 "for members, so a profile with many skills passes this bound only with fewer skills)")
PREPARED_GROWTH = frozenset({hermes_api.CONFIG_VALUES, hermes_api.TURN_VALUES, hermes_api.LOOK_VALUES,
                             hermes_api.TOO_MUCH})   # the findings the plugin's lists can bring about


def check(name: str, root: Optional[Path] = None, *, unlocked: Iterable[str] = (),
          prepared: bool = False) -> ProfileCheck:
    """The rules above for profile ``name`` as it is now; with ``prepared``, as it would be once the plugin has
    prepared it (its values written in a copy of the file, which Hermes' resolver is asked about too, a missing
    working directory counted as created): whether it can be a member profile at all. Nothing is written either
    way."""
    if not hermes_api.valid_profile_name(name):
        return ProfileCheck(str(name), ("not a Hermes profile name",))
    if name != "default" and not hermes_api.profile_exists(name, root):
        return ProfileCheck(name, ("the profile does not exist (create it with `hermes profile create "
                                   f"{name}`)",))
    home = hermes_api.profile_home(name, root)
    blocked = home_blocked(home) if name != "default" else []
    if blocked:
        return ProfileCheck(name, tuple(blocked))
    config = hermes_api.read_config_plain(home)
    changed = False
    if prepared and name != "default":
        config, changed, why = _as_prepared(name, home)
        if why:
            return ProfileCheck(name, (why,))
        if changed and config is not None:
            # the bounds of the look on the file as the apply will write it, which its check after the write applies
            blocked = [_blocked_text(path, what, "") + (PREPARED_NOTE if path == hermes_api.config_path(home)
                                                        and what in PREPARED_GROWTH else "")
                       for path, what in hermes_api.prepared_unreadable(home, config)]
            if blocked:
                return ProfileCheck(name, tuple(blocked))
    state = workspace.inspect(home)[0]
    return check_with_config(name, home, config, unlocked=unlocked, pending=prepared and changed,
                             workspace_pending=prepared and state == workspace.MISSING,
                             row_replaced=prepared and changed, looked=True)


def check_with_config(name: str, home: Path, config: Optional[dict[str, Any]], *, unlocked: Iterable[str] = (),
                      platform_plugins: Optional[Iterable[str]] = None, pending: bool = False,
                      workspace_pending: bool = False, row_replaced: bool = False,
                      looked: bool = False) -> ProfileCheck:
    """The rules above for profile ``name`` whose home is ``home``, with ``config`` (plain data, ``None`` = missing or
    unreadable) as its ``config.yaml``: the file as written, the same file as Hermes loads it, its ``.env`` and its
    home, each with the operator's ``unlocked`` entries. :func:`check` reads the file (or prepares it in memory);
    the configuration manager passes the file it is about to write (``pending``, ``workspace_pending``,
    ``row_replaced``: see :func:`home_problems`). One composition for both, so the two can never see a profile differently. A file of the
    home Hermes would open that is no regular file ends the check before Hermes is asked (:func:`home_blocked`);
    ``looked``: the caller has just looked and found nothing (the look is not repeated: it reads every YAML file of the
    home with two parsers)."""
    blocked = home_blocked(home) if name != "default" and not looked else []
    if blocked:
        return ProfileCheck(name, tuple(blocked))
    plugins = None if platform_plugins is None else frozenset(platform_plugins)
    off = toolsets_to_disable(home, config) if name != "default" and config is not None else frozenset()
    result = check_config(name, config, home=home, platform_plugins=plugins, unlocked=unlocked, toolsets_off=off)
    loaded = effective_findings(config, home, result.findings, unlocked=unlocked, platform_plugins=plugins,
                                toolsets_off=off) if name != "default" else ()
    env = env_check(home, unlocked=unlocked) if name != "default" else ()
    extra = home_problems(name, home, pending=pending, workspace_pending=workspace_pending, config=config,
                          row_replaced=row_replaced)
    return ProfileCheck(name, result.problems + tuple(f.text for f in loaded) + tuple(f.text for f in env)
                        + tuple(extra), result.findings + loaded + tuple(env))


def home_blocked(home: Path) -> list[str]:
    """A finding for each file of the member profile's home that the check would have Hermes open, or would open
    itself with a blocking read, and that is no regular file (``hermes_api.home_unreadable``: a FIFO, a device, a
    folder): Hermes opens these files without looking at what they are, and its reading would wait on a FIFO without
    a writer, the check with it, which runs before members' turns (the review bot's question on PR #714; executed on
    Hermes 1.0.5 for ``.env``, ``auth.json``, ``config.yaml``, ``gateway.json``, ``cron/jobs.json`` and a
    ``SKILL.md``). The same for what Hermes would walk, read or expand without a bound (the review bot on PR #714 at
    280af5c4, swept as a class): more entries under ``skills/``, ``plugins/`` and ``weixin/accounts/`` than the check
    looks at, folders too deep or a loop of links under ``skills/``, a file Hermes reads whole that is too large, a
    ``config.yaml`` that expands too far. The check then asks Hermes nothing about the profile: it fails."""
    return [_blocked_text(path, what, "") for path, what in hermes_api.home_unreadable(home)]


# The remedy for one of Hermes' good copies of config.yaml beyond a bound (the review of 4.2.5: the finding said to
# rewrite a file Hermes wrote): the copy goes, Hermes writes the next one from the file when it next loads it.
COPY_REMEDY = ("remove that copy (Hermes loads its newest good copy of config.yaml when the file breaks, and writes a "
               "new one the next time it loads the file)")


def _blocked_text(path: Path, what: str, reading: str) -> str:
    """The finding for what keeps the check from asking Hermes about the home (``hermes_api.home_unreadable``: a file
    Hermes would open that is no regular file or too large, a home beyond what the check walks, a config.yaml that
    expands too far; ``reading``: which reading of Hermes, "" for the whole check). The path as text any writer takes
    (``hermes_api.shown``: a file name that is no UTF-8). For one of Hermes' good copies of config.yaml, the remedy is to
    remove it (:data:`COPY_REMEDY`)."""
    text = _blocked_text_of(path, what, reading)
    if Path(path).name.startswith(hermes_api.CONFIG_COPY_PREFIX) and "; " in text:
        text = text.rsplit("; ", 1)[0] + "; " + COPY_REMEDY
    return text


def _blocked_text_of(path: Path, what: str, reading: str) -> str:
    shown = hermes_api.shown(path)
    if what == hermes_api.UNLISTED:
        return (f"{shown} is {what}: Hermes opens a file in it by its name when it reads the profile's home{reading}, "
                "and a FIFO there would stall that reading, so the profile cannot be checked; let the gateway's user "
                "list the folder, or remove it")
    if what == hermes_api.TOO_MANY:
        return (f"{shown} holds more entries than the check looks at (more than {hermes_api.HOME_ENTRIES} with links "
                "followed, together with plugins/ and weixin/accounts/ of the home): Hermes' skill finder and the check "
                f"walk them without a bound of their own when they read the profile's home{reading}, so the profile "
                "cannot be checked; take out what a member profile does not need (its skills are disabled for members "
                "anyway)")
    if what == hermes_api.SWEPT_MANY:
        return (f"{shown} is where the folders of Hermes' own state the check sweeps (runtime/, state/, sessions/, "
                f"logs/, backups/config/, ...) pass {hermes_api.SWEPT_ENTRIES} entries together: the check looks at "
                f"each before members' messages, so the profile cannot be checked{reading}; remove old entries (the "
                "request dumps Hermes writes to sessions/ at every failed model call and keeps unless "
                "sessions.auto_prune is on, old session transcripts, rotated logs, old copies of config.yaml)")
    if what == hermes_api.TOO_DEEP:
        return (f"{shown} holds folders more than {hermes_api.HOME_DEPTH} deep (links followed): Hermes' skill finder "
                f"and the check walk them without a bound of their own when they read the profile's home{reading}, so "
                "the profile cannot be checked; take out what a member profile does not need (its skills are disabled "
                "for members anyway)")
    if what == hermes_api.LOOP:
        return (f"{shown} is a link to a folder it is in (a loop): Hermes walks skills with links followed, and a "
                f"release without a guard against loops walks it without end{reading}, so the profile cannot be "
                "checked; remove the link")
    if what == hermes_api.TOO_LARGE:
        return (f"{shown} is larger than {hermes_api.limit_named(path)} bytes: Hermes reads it whole when it reads the "
                f"profile's home{reading}, so the profile cannot be checked; make it smaller or remove it")
    if what == hermes_api.VIRTUAL:
        return (f"{shown} is {what}: what looks like a regular file there can be read without end or wait for a "
                f"writer, and Hermes reads it whole when it reads the profile's home{reading}, so the profile cannot be "
                "checked; make it a regular file or remove it")
    if what == hermes_api.TOO_MUCH:
        return (f"{shown} is where the files Hermes reads whole pass {hermes_api.HOME_READ_BYTES} bytes together, or "
                f"their YAML {hermes_api.HOME_YAML_BYTES} bytes, or the YAML Hermes loads in every member's turn "
                f"{hermes_api.HOME_TURN_BYTES} bytes: Hermes reads them when it reads the profile's home{reading}, so "
                "the profile cannot be checked; take out what a member profile does not need")
    if what == hermes_api.CONFIG_VALUES:
        return (f"{shown} holds more than {hermes_api.HOME_CONFIG_VALUES} values: Hermes loads a member profile's "
                f"config.yaml several times in every routed turn and copies it at each load{reading}, so the profile "
                "cannot be checked; take out what a member profile does not need")
    if what == hermes_api.LOOK_VALUES:
        return (f"{shown} is where the YAML the check reads in the profile's home (config.yaml, its good copies, the "
                f"plugins' manifests, the skills' frontmatter, the YAML of a member's turn) passes "
                f"{hermes_api.HOME_LOOK_VALUES} values together: the check reads it before members' messages, so the "
                "profile cannot be checked; take out what a member profile does not need")
    if what == hermes_api.TOO_NESTED:
        return (f"{shown} holds YAML nested more than {hermes_api.HOME_YAML_DEPTH} deep: Hermes' YAML loader, written "
                f"in C, ends the whole process on such a document on Python 3.11 to 3.13 when it reads the profile's "
                f"home{reading}, so the profile cannot be checked; write it flatter")
    if what == hermes_api.TOO_MANY_VALUES:
        return (f"{shown} holds more than {hermes_api.HOME_VALUES} values once its YAML aliases are expanded (or an "
                f"alias inside its own anchor): Hermes expands them each time it reads the file{reading}, so the "
                "profile cannot be checked; write it without such aliases")
    if what == hermes_api.TOO_COSTLY:
        return (f"{shown} holds a YAML number of more than {hermes_api.HOME_YAML_PARTS} parts separated by colons (such "
                f"as 1:00:00:...): YAML 1.1 reads it as one sexagesimal number, which Hermes' YAML loader computes in "
                f"time that grows with the square of its parts each time it reads the file{reading}, so the profile "
                "cannot be checked; write the value as a plain number")
    if what == hermes_api.COLLIDES:
        return (f"{shown} holds more than {hermes_api.HOME_KEY_COLLISIONS} keys that Hermes reads as numbers with one "
                f"hash, or that are lists or aliases: Python does not salt the hash of a number, and Hermes' YAML loader "
                f"builds such a mapping in time that grows with the square of its keys each time it reads the "
                f"file{reading}, so the profile cannot be checked; write the keys as text")
    if what == hermes_api.EXPANDS:
        return (f"{shown} grows to more than {hermes_api.HOME_TEXT} characters once its YAML aliases are written out, "
                f"or holds keys of more than {hermes_api.HOME_KEY_PATH} characters along one path: Hermes' readers build "
                f"text from it each time they read the file{reading}, so the profile cannot be checked; write it "
                "without such aliases and with shorter keys")
    if what == hermes_api.GROWS:
        return (f"{shown} holds values that can grow beyond {hermes_api.HOME_ENV_VALUE} characters each or "
                f"{hermes_api.HOME_ENV_TEXT} together once their ${{...}} references are filled in (a line may name the "
                f"lines before it), or, a config.yaml, more than {hermes_api.HOME_CONFIG_REFS} such references: Hermes "
                f"fills them in each time it reads the file{reading}, so the profile cannot be checked; write the "
                "values out")
    if what == hermes_api.ENV_NAMES:
        return (f"{shown} is where .env and .op.env set more than {hermes_api.HOME_ENV_NAMES} values together (an empty "
                f"one counts, a name set again counts again), or one of them holds more than {hermes_api.HOME_ENV_LINES} "
                f"lines: Hermes fills in each line from a copy of every name before it, in time that grows with the "
                f"lines times the names, each time it reads the file{reading}, so the profile cannot be checked; take "
                "out the lines a member profile does not need")
    if what == hermes_api.WIDE:
        return (f"{shown} holds a text of more than {hermes_api.HOME_FORMAT_TEXT} characters or "
                f"{hermes_api.HOME_FORMAT_FIELDS} format fields, or a field that asks for a width or precision above "
                f"{hermes_api.HOME_FORMAT_WIDTH} or for one from another field: Hermes fills in its language overlay "
                f"with str.format, fills such texts into each other and allocates what they ask for{reading}, so the "
                "profile cannot be checked; write the text shorter, with fewer fields and without such a width")
    if what == hermes_api.HELD:
        return (f"{shown} is {what} (a lock Hermes takes there without a time limit, or a lease that holds Hermes' "
                f"open): Hermes waits for it when it reads the profile's home{reading}, so the profile cannot be "
                "checked; end the process that holds it")
    if what == hermes_api.TURN_VALUES:
        return (f"{shown} is where the YAML Hermes loads in every member's turn (config.yaml, status phrases, locales, "
                f"skins and the other YAML at the top of the home) passes {hermes_api.HOME_TURN_VALUES} values "
                f"together: Hermes' YAML loader takes time for each of them in every routed turn{reading}, so the "
                "profile cannot be checked; take out what a member profile does not need")
    if what == hermes_api.TWO_WAYS:
        return (f"{shown} starts with more than one byte order mark: Hermes' readers drop one, two or none of them and "
                f"read the file two ways when they read the profile's home{reading}, so the profile cannot be checked; "
                "save it as UTF-8 with one byte order mark at most")
    return (f"{shown} is {what}, not a regular file: Hermes opens it when it reads the profile's home{reading}, and a "
            "FIFO there stalls that reading, so the profile cannot be checked; make it a regular file or remove it")


LOADED_NOTE = (" (in the configuration as Hermes loads it: the administrator's managed overlay or an expanded ${...} "
               "reference, not config.yaml as written)")


def effective_findings(config: Optional[dict[str, Any]], home: Optional[Path], raw: Iterable[allowed.Finding] = (),
                       unlocked: Iterable[str] = (), *, platform_plugins: Optional[Iterable[str]] = None,
                       toolsets_off: Optional[frozenset[str]] = frozenset()) -> tuple[allowed.Finding, ...]:
    """The allowlist's findings for ``config`` (plain data, as written) the way Hermes loads it for a routed turn
    (:func:`hermes_api.effective_config`) that the file as written (``raw``) does not have, by path; the reason only,
    never a value. ``unlocked``: the same operator's entries as for the file as written; ``toolsets_off``: what
    ``agent.disabled_toolsets`` must name (:func:`toolsets_to_disable`; an administrator's overlay can replace the
    list). Nothing without Hermes (the plugin's own unit tests); a finding where Hermes is there and cannot
    answer."""
    if config is None or not hermes_api.hermes_available():
        return ()
    loaded = hermes_api.effective_config(config)
    if loaded is None:
        return (allowed.Finding("", allowed.LOCKED, "Hermes cannot say how it loads the profile's config.yaml (its "
                                "managed overlay, its ${...} references): what a member's turn gets cannot be known"),)
    ctx = context(home, platform_plugins, toolsets_off=toolsets_off)
    seen = {f.path for f in raw}
    return tuple(allowed.Finding(f.path, f.kind, allowed.why(f.path, f.kind, platforms=ctx.platforms) + LOADED_NOTE)
                 for f in allowed.findings(loaded, context=ctx, unlocked=unlocked) if f.path not in seen)


def env_categories(home: Optional[Path] = None) -> tuple[dict[str, str], dict[str, str]]:
    """Hermes' classification of ``.env`` names (``hermes_api.env_classification``) with every name the running
    Hermes takes as a platform adapter's setting or credential filed under messaging, whatever its own list says
    (``hermes_api.platform_env_names``: ``RAFT_PROFILE`` is a ``setting`` there and switches Raft on, the platforms
    that left core list none), and those of the home's default platform plugins: locked, whatever is allowed. One
    reading for the check (:func:`env_check`) and the operator's list (``dsp.config.split_keys``)."""
    categories, terminal = hermes_api.env_classification()
    defaults = default_platform_plugins(home).values() if home is not None else ()
    categories = {**categories, **{name: allowed.ENV_MESSAGING for name in hermes_api.platform_env_names()},
                  **{name: allowed.ENV_MESSAGING for names in defaults for name in names}}
    return categories, terminal


def env_check(home: Path, unlocked: Iterable[str] = ()) -> tuple[allowed.Finding, ...]:
    """The findings for the names the profile's ``.env`` and ``.op.env`` set (names only, never values), as each of
    Hermes' two readers of a file reads it: the secret scope's (``hermes_api.dotenv_values``) and the loader of a
    process's environment (``hermes_api.dotenv_loaded_values``), which are two parsers on Hermes 0.23.2."""
    categories, terminal = env_categories(home)
    context_ = allowed.EnvContext(categories, terminal)
    found: list[allowed.Finding] = []
    seen: set[str] = set()
    # ``.op.env``: the layer Hermes reads beside ``.env`` (it fills what ``.env`` leaves unset), its names alike
    for name in (".env", ".op.env"):
        values = hermes_api.dotenv_values(home, name)
        loaded = hermes_api.dotenv_loaded_values(home, name) if values is not None else None
        if values is None or loaded is None:
            return (allowed.Finding(allowed.ENV_PREFIX, allowed.LOCKED,
                                    f"its {name} cannot be read: what it sets for members' turns cannot be known"),)
        for reading in (values, loaded):
            for f in allowed.env_findings(reading, context=context_, unlocked=unlocked):
                if f.path not in seen:
                    seen.add(f.path)
                    found.append(f if name == ".env" else allowed.Finding(
                        f.path, f.kind, f.text.replace("its .env sets", "its .op.env sets", 1)))
    managed = hermes_api.managed_env_values()
    if managed is None:
        found.append(allowed.Finding(allowed.ENV_PREFIX, allowed.LOCKED, "the administrator's managed .env cannot be "
                                     "read: what it sets for members' turns cannot be known"))
    elif managed:
        own = {f.path for f in found}
        found += [allowed.Finding(f.path, f.kind, f.text.replace("its .env sets", "the administrator's managed .env "
                                                                 "sets", 1))
                  for f in allowed.env_findings(managed, context=context_, unlocked=unlocked) if f.path not in own]
    return tuple(sorted(found))


def _as_prepared(name: str, home: Path) -> tuple[Optional[dict[str, Any]], bool, Optional[str]]:
    """``(plain config, whether preparing changes it, why it cannot be prepared)``, in memory only."""
    from .desired import member_wish
    from .reconcile import reconcile

    try:
        doc = hermes_api.read_config_raw(home)
        plain = hermes_api.to_plain(doc)
        problem = toolsets_off_form_problem(plain)
        if problem:
            raise ValueError(problem)
        wish = member_wish(name, home, hermes_api.skill_names(home) or (), toolsets_to_disable(home, plain) or (),
                           defaults_to_turn_off(home))
        changes = reconcile(doc, {"lists": {}, "scalars": {}}, wish)
    except (hermes_api.ConfigNotWritable, ValueError) as exc:     # docpath.Conflict is a ValueError
        return None, False, f"config.yaml cannot be prepared: {exc}"
    return hermes_api.to_plain(doc), bool(changes), None


def home_problems(name: str, home: Path, *, pending: bool = False, workspace_pending: bool = False,
                  config: Optional[dict[str, Any]] = None, row_replaced: bool = False) -> list[str]:
    """What the profile's home adds to its configuration: its ``.env``, its hook handlers and plugin folders,
    its working directory, its skills (against ``config``, plain data; not looked at without it), the plugin's own
    copy (:func:`second_line_problems`, named profiles only), and Hermes' own toolset resolution. ``pending``:
    ``config`` is the file as it is about to be written, and Hermes' resolver is asked about it (in memory) instead
    of the file on disk, which still holds the old one: the configuration manager lets members in, and writes routes,
    only into a profile Hermes resolves narrowly as it will be written; ``workspace_pending``: a missing working
    directory is about to be created; ``row_replaced``: whether the profile can be chosen at all (``check(prepared=
    True)``), where its Discord row on disk is about to be replaced by the plugin's (:func:`left_core_problems`)."""
    problems = _folder_problems(home, config) + _cron_problems(home) + _gateway_json_problems(home)
    state, why = workspace.inspect(home)
    if state == workspace.BAD:
        problems.append(f"its working directory is not the plugin's empty folder: {why}")
    elif state == workspace.MISSING and not workspace_pending:
        problems.append(f"its working directory {workspace.path(home)} does not exist (apply creates it): Hermes "
                        "would resolve members' @file: references and context files in the gateway's own folder")
    if config is not None:
        problems += _skill_problems(home, config)
    if name != "default":
        problems += second_line_problems(home, config) + left_core_problems(
            home, row_replaced=row_replaced, prepared=config if row_replaced else None)
    written = pending and config is not None
    try:
        present = written or hermes_api.config_path(home).is_file()
    except OSError:
        present = True        # cannot be looked at: Hermes' resolver is asked, and its failure is a finding
    if name != "default" and present:
        problems += _resolver_problems(home, config if written else None)
    return problems


# What makes Hermes count a home as using a feature that left its core, by plugin (hermes_cli/left_core_migration:
# feature_use.py, platform_use.py, provider_use.py at main 6e1207a8890); a feature not named here is named by Hermes'
# own label.
LEFT_CORE_HINTS = {
    "camofox": "browser.cloud_provider: camofox, or CAMOFOX_URL in its .env without a browser provider",
    "spotify": "a Spotify login in its auth.json, or the spotify toolset in platform_toolsets or toolsets",
    "agent-importers": "its import-sync.json",
    "github-copilot": "a Copilot provider in one of its model routes (model, fallbacks, auxiliary, delegation, moa, "
                      "cron, auth.json's active provider, HERMES_INFERENCE_PROVIDER) or a route at githubcopilot.com",
    "google": "a Gemini or Google provider in one of its model routes, a route at Gemini's own API, or a Google key in "
              "its .env that Hermes picks by itself while model.provider names no provider: set model.provider to the "
              "main provider (not auto)",
    "singularity": "terminal.backend or TERMINAL_ENV singularity",
    "langfuse": "the plugin in plugins.enabled", "google-meet": "the plugin in plugins.enabled",
    "teams-pipeline": "the plugin in plugins.enabled",
}


def left_core_problems(home: Path, *, row_replaced: bool = False,
                       prepared: Optional[dict[str, Any]] = None) -> list[str]:
    """A feature that left Hermes' core whose catalog plugin Hermes would install into the member profile by itself
    (:func:`hermes_api.left_core_installs`): Hermes counts the profile as using it (its own reading of the home's
    config.yaml, .env, auth.json and files), and its records in the home's config.yaml do not rule the install out (the
    plugin installed there once before, by its left-core installer or its default installer, or a home that never ran
    the feature in core). Hermes then installs and enables the plugin in the home at the next agent start there and
    for every served profile at gateway start, before any check of the plugin runs, and a member's turn runs code,
    hooks and tools no operator moved there (and the profile fails its check from then on). The home as it is on disk:
    what the plugin writes into config.yaml never selects such a feature and never changes those records.

    A file of the home Hermes would open for that reading that is no regular file (a FIFO, a device:
    ``hermes_api.left_core_unreadable``) is a finding of its own, and Hermes is not asked
    (``hermes_api.LeftCoreBlocked``): its reading would wait on a FIFO without a writer, and the check runs before
    members' turns.

    A feature the profile's own ``platform_toolsets.discord`` names (:func:`_discord_row_left_core`) is one an apply
    takes out: it writes the plugin's list there before it decides anything, then asks Hermes again about the home as
    written, and only that check lets members in (#730). With ``row_replaced`` (the check of the file an apply is about
    to write, ``prepared``, else the file on disk with the plugin's own row: a dry run, ``plan``, the preview of
    ``/policy``, the choice of a member profile), Hermes is
    asked about the home as it will be written (``hermes_api.left_core_installs_as_written``), so such a feature is a
    finding exactly where the apply's check of the written file names it: where Hermes still counts the profile as
    using it for another reason (a login in ``auth.json``, another row), and not where the row was the only one (#738
    point 3; 4.2.5 dropped it for every reason). Where that cannot be asked, the finding stays. ``check-profile``
    judges the home as it is on disk and names it with the note that apply repairs the row."""
    try:
        found = hermes_api.left_core_installs(home)
    except hermes_api.LeftCoreBlocked as exc:
        return [_blocked_text(path, what, " for the features that left its core") for path, what in exc.unreadable]
    except hermes_api.LeftCoreUnknown as exc:
        _log_left_core_unknown(exc, home)
        cause = type(exc.cause).__name__
        if exc.api:
            return [f"Hermes cannot say whether it installs a plugin into the profile by itself: its left-core "
                    f"migration does not fit this version of the plugin ({cause}: a name the plugin reads is missing "
                    "or changed; update the plugin, the log has the details): what a member's turn would run cannot "
                    "be known"]
        return [f"Hermes cannot say whether it installs a plugin into the profile by itself: its left-core migration "
                f"failed reading the profile's home ({cause}; the log has the details): what a member's turn would "
                "run cannot be known"]
    in_row = _discord_row_left_core(home) if found else {}
    still: set[str] = set()                 # features Hermes counts in the home as the apply will write it
    if row_replaced and any(plugin in in_row for plugin, _label in found):
        try:
            if prepared is None:                # the file on disk with the plugin's own Discord row in place
                from .desired import MEMBER_TOOLSETS

                prepared = copy.deepcopy(hermes_api.read_config_plain(home) or {})
                toolsets = prepared.get("platform_toolsets")
                prepared["platform_toolsets"] = {**(toolsets if isinstance(toolsets, dict) else {}),
                                                 "discord": list(MEMBER_TOOLSETS)}
            written = {plugin for plugin, _label in hermes_api.left_core_installs_as_written(home, prepared)}
        except Exception:  # noqa: BLE001 -- not asked: the findings stay (fail closed), with the note on the row
            logger.warning("ctx_discord_policy: Hermes cannot be asked about %s as an apply writes it", home,
                           exc_info=True)
        else:
            still = {plugin for plugin in in_row if plugin in written}
            found = [(plugin, label) for plugin, label in found if plugin not in in_row or plugin in written]
    return [f"Hermes counts the profile as using {label}, which left its core, and its config.yaml does not rule out "
            f"the install: at the next agent or gateway start Hermes installs the '{plugin}' plugin into the profile by "
            f"itself (hermes_cli/left_core_migration), code and tools no operator moved there; take out what selects it"
            + (f" ({LEFT_CORE_HINTS[plugin]})" if plugin in LEFT_CORE_HINTS else "")
            + (f"; its config.yaml's platform_toolsets.discord names {', '.join(in_row[plugin])}, which apply replaces "
               "with the plugin's own list, and Hermes counts the profile as using it with that list too, for another "
               "reason" if plugin in still
               else f"; its config.yaml's platform_toolsets.discord names {', '.join(in_row[plugin])}: apply writes "
               "the plugin's own list there first and asks Hermes again before it lets members in" if plugin in in_row
               else "")
            for plugin, label in found]


def _discord_row_left_core(home: Path) -> dict[str, list[str]]:
    """plugin -> the toolsets of the profile's ``platform_toolsets.discord`` as it is on disk that Hermes counts as use
    of that feature which left its core (``allowed.LEFT_CORE_TOOLSETS``, read as Hermes reads a saved list:
    ``allowed._toolset_names``). The check reads the home as it is on disk (:func:`left_core_problems`), where Hermes
    would install the plugin at its next start; apply replaces that list with the plugin's first and asks Hermes again
    about the written home before it lets members in (#730), and the finding says so."""
    config = hermes_api.read_config_plain(home) or {}
    section = config.get("platform_toolsets") if isinstance(config.get("platform_toolsets"), dict) else {}
    out: dict[str, list[str]] = {}
    for name in allowed._toolset_names(section.get("discord")) or ():
        if name in allowed.LEFT_CORE_TOOLSETS and name not in out.get(allowed.LEFT_CORE_TOOLSETS[name] or name, []):
            out.setdefault(allowed.LEFT_CORE_TOOLSETS[name] or name, []).append(name)
    return out


_LEFT_CORE_LOGGED: set[tuple[bool, str, str]] = set()   # (api, the cause's type, home)
_LEFT_CORE_LOCK = threading.Lock()


def _log_left_core_unknown(exc: hermes_api.LeftCoreUnknown, home: Path) -> None:
    """Log the failure behind a finding of :func:`left_core_problems` with its traceback, once per process, cause, type
    of exception and home (not by its message, which may change from call to call): the check runs for every member
    profile at least every few seconds, and the finding repeats it."""
    key = (exc.api, type(exc.cause).__name__, str(home))
    with _LEFT_CORE_LOCK:
        if key in _LEFT_CORE_LOGGED:
            return
        _LEFT_CORE_LOGGED.add(key)
    logger.error("ctx_discord_policy: %s: Hermes' left-core migration cannot say what it would install into a member "
                 "profile", "this plugin version does not fit it" if exc.api else "it failed reading the home",
                 exc_info=exc.cause)


# How the README installs the plugin into a profile; a finding names it with the profile's name.
INSTALL_SOURCE = f"GottZ/ctx/integrations/hermes/plugin/{PLUGIN}"
_NO_SECOND_LINE = ("nothing of the plugin checks members' messages and turns there (Hermes asks the plugins of the "
                   "profile a message is routed to)")


def second_line_problems(home: Path, config: Optional[dict[str, Any]]) -> list[str]:
    """Why the plugin's own copy would not run in the member profile whose home is ``home`` (``config``: its
    ``config.yaml`` as plain data, None = missing or unreadable). Hermes asks the plugins of the profile a message is
    routed to (``pre_gateway_dispatch``, ``pre_llm_call``, ``pre_tool_call``, the answer filter): without the copy
    there, nothing of the plugin checks members' turns. The copy runs when

    * ``plugins/ctx_discord_policy`` in ``home`` is a folder (a link to one counts, as a checkout linked there by hand
      leaves it) holding a ``plugin.yaml`` that names the plugin and an ``__init__.py``, as ``hermes plugins install``
      places it (Hermes reads that folder as this one plugin: ``hermes_cli/plugins_discovery.py:scan_directory``; a
      folder without a manifest it reads as a category of other plugins);
    * ``plugins.enabled`` names the plugin exactly (Hermes compares the entries as written) and ``plugins.disabled``
      does not (the disable wins: ``hermes_cli/plugins_discovery.py:gate_manifest``), in the file as written and,
      where Hermes can say it, as Hermes loads it (the administrator's managed overlay can replace either list; where
      Hermes cannot say how it loads the file, :func:`effective_findings` names that, not this rule).

    Whether the code in that folder is this plugin's, which version it is, and whether it imports are not checked:
    whoever can write the profile's home can change it (the same holds for every file of the home). One rule for the
    member-profile check (:func:`home_problems`) and for the withdrawal (``withdraw.lost_second_line``)."""
    profile = Path(home).name
    problems = []
    folder = Path(home) / "plugins" / PLUGIN
    why = _copy_problem(folder)
    if why:
        install = f"hermes -p {profile} plugins install {INSTALL_SOURCE} --enable"
        try:
            linked, present = folder.is_symlink(), folder.is_symlink() or folder.exists()
        except OSError:
            linked, present = False, True
        remedy = (f"point the link at a copy of the plugin, or remove it and install: {install}" if linked
                  else f"remove it, or install over it: {install} --force" if present else f"install it: {install}")
        problems.append(f"the plugin is not installed in its home ({folder} {why}): {_NO_SECOND_LINE}; {remedy}")
    # a file the check cannot read as plain data says nothing about its plugin lists: the finding for the file names
    # that (``check_config``); a missing file has no list, so the plugin is not enabled
    readable = config is not None or (hermes_api.config_read_problem(home) or ("missing",))[0] == "missing"
    why = _enable_problem(config, "") if readable else None
    if why:
        problems.append(f"{why}: {_NO_SECOND_LINE}; hermes -p {profile} plugins enable {PLUGIN}")
    elif config is not None and hermes_api.hermes_available():
        loaded = hermes_api.effective_config(config)
        why = _enable_problem(loaded, " as Hermes loads it") if loaded is not None else None
        if why:
            problems.append(f"{why}: {_NO_SECOND_LINE}; the administrator's managed overlay sets that list, which "
                            f"the profile's config.yaml cannot change: {PLUGIN} belongs in plugins.enabled there, not "
                            "in plugins.disabled")
    return problems


def _enable_problem(config: Any, where: str) -> Optional[str]:
    """Why Hermes would not load the plugin by ``config``'s plugin lists (``where``: which view), or None."""
    section = config.get("plugins") if isinstance(config, dict) else None
    section = section if isinstance(section, dict) else {}
    enabled = section.get("enabled")
    if not isinstance(enabled, list) or PLUGIN not in [entry for entry in enabled if isinstance(entry, str)]:
        return f"the plugin is not in its plugins.enabled{where}"
    if PLUGIN in _listed(section.get("disabled")):
        return f"its plugins.disabled names the plugin{where}, and Hermes' disable wins over plugins.enabled"
    return None


def _copy_problem(folder: Path) -> Optional[str]:
    """Why ``folder`` does not hold a copy of the plugin Hermes would load, or None."""
    manifest, entry = folder / "plugin.yaml", folder / "__init__.py"
    try:
        if not folder.exists():
            return "does not exist"
        if not folder.is_dir():
            return "is not a folder"
        if not manifest.is_file():
            return "holds no plugin.yaml"
        if not entry.is_file():
            return "holds no __init__.py"
    except OSError as exc:
        return f"cannot be read ({exc.__class__.__name__})"
    data = hermes_api.read_yaml_cached(manifest, limit=hermes_api.SMALL_FILE_LIMIT)
    if data is None:
        return "holds a plugin.yaml the plugin cannot read"
    if str(data.get("name") or "").strip() != PLUGIN:
        return f"holds a plugin.yaml that does not name {PLUGIN}"
    return None


UNREGISTERED_TEXT = ("where the plugin's toolset is not registered (the plugin not loaded for the profile, or its tool "
                     "not registered), Hermes resolves these Discord toolsets for the profile: ")


def _resolver_problems(home: Path, config: Optional[dict[str, Any]]) -> list[str]:
    """Hermes' resolver for the profile (``config``: the file about to be written; None: the file on disk): nothing
    but ``desired.ALLOWED_TOOLSETS``, as this process sees it and as a process would in which the plugin's toolset
    is not registered (``hermes_api.effective_discord_toolsets(unregistered=...)``): there Hermes takes the path
    that adds ``x_search`` where xAI credentials are present."""
    shown: set[str] = set()
    problems = []
    for unregistered, text in ((frozenset(), "Hermes resolves these Discord toolsets for the profile: "),
                               (ALLOWED_TOOLSETS, UNREGISTERED_TEXT)):
        resolved = hermes_api.effective_discord_toolsets(home, config, unregistered=unregistered)
        if resolved is None:
            if hermes_api.hermes_available():
                problems.append("Hermes resolves no Discord toolsets for the profile (its resolver failed): what a "
                                "member's turn would get cannot be known")
            break
        extra = sorted(resolved - ALLOWED_TOOLSETS - shown)
        if extra:
            problems.append(text + ", ".join(extra))
            shown |= set(extra)
    return problems


def _listed(value: Any) -> set[str]:
    """A YAML list of names; anything else names nothing (Hermes reads a plain string as one name)."""
    return {str(v).strip() for v in value if str(v).strip()} if isinstance(value, list) else set()


def _skill_problems(home: Path, config: dict[str, Any]) -> list[str]:
    """Every skill Hermes finds for the profile must be in ``skills.disabled``, in the file as written and as Hermes
    loads it (:func:`hermes_api.effective_config`: an administrator's managed overlay replaces the list). The
    per-platform list is not enough: the slash dispatch takes Hermes' essential skill (``hermes-agent``) out of both
    lists (``agent/skill_utils.py:get_disabled_skill_names``, which reads the file as written), and the loader behind
    it (``tools/skills_tool.py:_is_skill_disabled``, asked by ``skill_view``) reads the per-platform list only for a
    platform it finds in the environment or the session, while it reads the global list always, as loaded
    (``load_config``). Where Hermes cannot say how it loads the file, :func:`effective_findings` reports that."""
    blocked = hermes_api.skill_roots_unreadable(home)
    if blocked:
        return [_blocked_text(path, what, " for its skills") for path, what in blocked]
    skills = hermes_api.skill_names(home)
    if skills is None:
        return ["Hermes cannot list the profile's skills: whether a member could load one by typing /<skill> "
                "cannot be known"] if hermes_api.hermes_available() else []
    missing = sorted(skills - _disabled_skills(config))
    problems = [_skill_text(missing, "(skills.disabled)", "apply adds it")] if missing else []
    loaded = hermes_api.effective_config(config) if hermes_api.hermes_available() else None
    if loaded is not None:
        also = sorted(skills - _disabled_skills(loaded) - set(missing))
        if also:
            problems.append(_skill_text(also, "in skills.disabled as Hermes loads it (the administrator's managed "
                                              "overlay replaces the list)", "apply cannot change the overlay"))
    return problems


def _disabled_skills(config: dict[str, Any]) -> set[str]:
    section = config.get("skills") if isinstance(config.get("skills"), dict) else {}
    return _listed(section.get("disabled"))


def _skill_text(missing: list[str], where: str, remedy: str) -> str:
    shown = ", ".join(hermes_api.shown(name) for name in missing[:5]) \
        + (f" and {len(missing) - 5} more" if len(missing) > 5 else "")
    return (f"skill {shown} {'is' if len(missing) == 1 else 'are'} not disabled {where}: a member could load it by "
            f"typing /<skill> or a bundle's /<name>; {remedy}")


def _gateway_json_problems(home: Path) -> list[str]:
    """``<home>/gateway.json``: Hermes' legacy base layer of the profile's gateway configuration (malformed reads as
    ``{}``); empty, or ``{}``, is harmless. ``hermes profile create`` does not write one."""
    path = Path(home) / "gateway.json"
    try:
        text = hermes_api.read_small(path).decode("utf-8-sig")
        data = json.loads(text) if text.strip() else {}
    except (OSError, ValueError, RecursionError) as exc:  # also a FIFO, too large, or nested too deep to parse
        if isinstance(exc, FileNotFoundError) and not os.path.islink(path):
            return []
        return [f"{path} cannot be read ({exc.__class__.__name__}): Hermes reads it as the base of the profile's gateway "
                "configuration"]
    if data in ({}, None):
        return []
    return [f"{path} holds settings: Hermes reads it as the base of the profile's gateway configuration and starts a "
            "platform it enables, a bot with this profile's rules (gateway/config_loader.py:26-38, "
            "gateway/run_adapters.py:1383-1411); a member profile's gateway.json may only be empty"]


def _cron_problems(home: Path) -> list[str]:
    jobs_file = Path(home) / "cron" / "jobs.json"
    try:
        data = json.loads(hermes_api.read_small(jobs_file).decode("utf-8"))
        jobs = data.get("jobs") if isinstance(data, dict) else data
    except (FileNotFoundError, NotADirectoryError):
        return []
    except (OSError, ValueError, RecursionError):   # also a FIFO, too large, or nested too deep to parse
        return [f"{jobs_file} cannot be read: whether the gateway runs cron jobs in this profile cannot be known"]
    if jobs:
        return [f"{jobs_file} holds cron jobs: the gateway runs them in this profile, with its configuration and "
                "without a member's message; move them to another profile"]
    return []


# Folders of the profile's home that must be missing or empty, with what Hermes does with their content.
EMPTY_FOLDERS = (
    ("hooks", "holds gateway hook handlers: Hermes loads them for the profile and runs them in members' turns "
              "(gateway/hooks.py:129-152)"),
    ("skill-bundles", "holds skill bundles: a member who types /<bundle> loads the bundle's skills and instruction "
                      "into the turn, ahead of the skill commands (agent/skill_bundles.py, "
                      "gateway/run_inbound.py:_hm_bundle_slash_rewrite)"),
)


def _turned_off(off: frozenset[str], config: Optional[dict[str, Any]]) -> frozenset[str]:
    """The plugins of ``off`` (:func:`defaults_to_turn_off`) that ``plugins.disabled`` names in ``config`` (plain
    data) as written and, where Hermes is there, as Hermes loads it (an administrator's managed overlay can replace
    the list): none of their code runs for the profile. Where Hermes cannot say how it loads the file, none
    (:func:`effective_findings` names that)."""
    if config is None:
        return frozenset()
    off = off & allowed.disabled_plugins(config)
    if off and hermes_api.hermes_available():
        loaded = hermes_api.effective_config(config)
        off &= allowed.disabled_plugins(loaded) if loaded is not None else frozenset()
    return off


def _folder_problems(home: Path, config: Optional[dict[str, Any]] = None) -> list[str]:
    problems = []
    for name, why in EMPTY_FOLDERS:
        folder = Path(home) / name
        try:
            if folder.is_symlink() or (folder.exists() and (not folder.is_dir() or any(folder.iterdir()))):
                problems.append(f"{folder} {why}")
        except OSError as exc:
            problems.append(f"{folder} cannot be read ({exc})")
    bundles = hermes_api.bundles_dir(home)
    if bundles != Path(home) / "skill-bundles":
        names = hermes_api.bundle_names(home)
        if names is None or names:
            problems.append(f"HERMES_BUNDLES_DIR of this process names {bundles}, which holds skill bundles: every "
                            "profile of this Hermes reads its bundles from there, and a member who types /<bundle> "
                            "loads one into the turn")
    plugins = Path(home) / "plugins"
    try:
        if plugins.is_symlink() or (plugins.exists() and not plugins.is_dir()):
            problems.append(f"{plugins} is not a folder")
        elif plugins.is_dir():
            quiet, off = _split_defaults(_installed_defaults(home))
            defaults = set(quiet) | _turned_off(off, config)
            others = sorted(p.name for p in plugins.iterdir() if p.name != PLUGIN and p.name not in defaults
                            and not (p.name in INSTALL_RECORDS and p.is_file() and not p.is_symlink()))
            pending = sorted(set(others) & off)
            others = [name for name in others if name not in pending]
            if pending:
                problems.append(f"{plugins} holds {', '.join(hermes_api.shown(p) for p in pending)}, which Hermes "
                                "installed by default, while "
                                "plugins.disabled does not name it (in config.yaml as written and as Hermes loads it): "
                                "Hermes loads model-provider plugins from there whatever plugins.enabled says, and "
                                "an enabled plugin's tools and hooks reach members' turns; apply adds it to "
                                "plugins.disabled")
            if others:
                problems.append(f"{plugins} holds {', '.join(hermes_api.shown(o) for o in others[:5])}"
                                f"{', ...' if len(others) > 5 else ''}: "
                                "Hermes loads model-provider plugins from there whatever plugins.enabled says; a "
                                f"member profile's plugins folder may hold only {PLUGIN}, Hermes' install records "
                                "and the plugins Hermes installed by default, quiet platform plugins and, turned off "
                                "in plugins.disabled, the others (Hermes' shipped plugin catalog makes them defaults, "
                                "and Hermes' install record names that entry and its repository; hermes -p <profile> "
                                "plugins remove <name> takes another one out)")
    except OSError as exc:
        problems.append(f"{plugins} cannot be read ({exc})")
    return problems
