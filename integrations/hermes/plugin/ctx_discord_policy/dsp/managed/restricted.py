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
  one and Hermes' bundled platform adapters, and every other key is one the allowlist knows to be harmless or
  the operator allowed (``unlocked``). A key nobody classified is a problem: a newer Hermes key stays closed
  until someone looks at it;
* its ``.env`` sets no ``DISCORD_BOT_TOKEN`` (a bot of its own, with this profile's command rules, which have
  no admin list) and no ``GATEWAY_PROXY_URL`` (``gateway/run_turn.py:536-549``: the turn would run on another
  Hermes server);
* its home holds no gateway hook handlers (``hooks/``, loaded per served home: ``gateway/hooks.py:129-152``)
  and no plugin folder but this plugin's (``plugins/``: model-provider plugins load from there whatever
  ``plugins.enabled`` says, ``providers/__init__.py:588-612``);
* its working directory (:mod:`.workspace`) exists, is a real folder and is empty but for its empty git
  repository: members' ``@file:``/``@folder:``/``@diff``/``@git:`` references and the system prompt's context
  files resolve there;
* every skill Hermes finds for it is disabled for Discord (``skills.platform_disabled.discord`` or
  ``skills.disabled``, as YAML lists): a member who types ``/<skill>`` loads it into the turn, and Hermes asks no
  admin right for that (``gateway/run_inbound.py:_hm_skill_slash_rewrite``). Hermes ignores the list for its
  essential skill (``hermes-agent``, ``agent/skill_utils.py:278,293``): that one stays loadable;
* where Hermes can be asked (``hermes_api.effective_discord_toolsets``), what it resolves for Discord is nothing
  but the plugin's toolset; where Hermes is there and cannot answer, that is a problem too.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Iterable, Optional

from .. import hermes_api
from . import allowed, workspace
from .desired import MEMBER_TOOLSET, PLUGIN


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
    """Names (and keys) of the platform adapters Hermes ships (``plugins/platforms/*/plugin.yaml``)."""
    root = hermes_api.project_root()
    if root is None:
        return frozenset()
    names: set[str] = set()
    for manifest in sorted((root / "plugins" / "platforms").glob("*/plugin.yaml")):
        try:
            text = manifest.read_text(encoding="utf-8")
        except OSError:
            continue
        names.add(f"platforms/{manifest.parent.name}")
        for line in text.splitlines():
            if line.startswith("name:"):
                names.add(line.split(":", 1)[1].strip().strip("\"'"))
                break
    return frozenset(n for n in names if n)


def context(home: Optional[Path], platform_plugins: Optional[Iterable[str]] = None) -> allowed.Context:
    """What the allowlist needs to know about this Hermes and the profile whose home is ``home``."""
    return allowed.Context(
        workspace=workspace.path(home) if home is not None else None,
        platform_plugins=frozenset(bundled_platform_plugins() if platform_plugins is None else platform_plugins),
        platforms=hermes_api.platform_names())


def check_config(name: str, config: Optional[dict[str, Any]], *, home: Optional[Path] = None,
                 platform_plugins: Optional[Iterable[str]] = None, unlocked: Iterable[str] = ()) -> ProfileCheck:
    """The configuration's part of the rules above for one profile (``config``: plain data, ``None`` = missing or
    unreadable; ``home``: the profile's home, for its working directory)."""
    if name == "default":
        return ProfileCheck(name, ("the default profile is where unrouted messages and the operators run; it "
                                   "cannot be a member profile",))
    if config is None:
        return ProfileCheck(name, ("its config.yaml is missing or cannot be read: Hermes would run members' turns "
                                   "with the platform's default tools",))
    found = tuple(allowed.findings(config, context=context(home, platform_plugins), unlocked=unlocked))
    return ProfileCheck(name, tuple(f.text for f in found), found)


def check(name: str, root: Optional[Path] = None, *, unlocked: Iterable[str] = (),
          prepared: bool = False) -> ProfileCheck:
    """The rules above for profile ``name`` as it is now; with ``prepared``, as it would be once the plugin has
    prepared it (its values written in a copy of the file, a missing working directory counted as created):
    whether it can be a member profile at all. Nothing is written either way."""
    if not hermes_api.valid_profile_name(name):
        return ProfileCheck(str(name), ("not a Hermes profile name",))
    if name != "default" and not hermes_api.profile_exists(name, root):
        return ProfileCheck(name, ("the profile does not exist (create it with `hermes profile create "
                                   f"{name}`)",))
    home = hermes_api.profile_home(name, root)
    config = hermes_api.read_config_plain(home)
    changed = False
    if prepared and name != "default":
        config, changed, why = _as_prepared(name, home)
        if why:
            return ProfileCheck(name, (why,))
    result = check_config(name, config, home=home, unlocked=unlocked)
    state = workspace.inspect(home)[0]
    extra = home_problems(name, home, pending=prepared and changed,
                          workspace_pending=prepared and state == workspace.MISSING, config=config)
    return ProfileCheck(name, result.problems + tuple(extra), result.findings)


def _as_prepared(name: str, home: Path) -> tuple[Optional[dict[str, Any]], bool, Optional[str]]:
    """``(plain config, whether preparing changes it, why it cannot be prepared)``, in memory only."""
    from .desired import member_wish
    from .reconcile import reconcile

    try:
        doc = hermes_api.read_config_raw(home)
        wish = member_wish(name, home, hermes_api.skill_names(home) or ())
        changes = reconcile(doc, {"lists": {}, "scalars": {}}, wish)
    except (hermes_api.ConfigNotWritable, ValueError) as exc:     # docpath.Conflict is a ValueError
        return None, False, f"config.yaml cannot be prepared: {exc}"
    return hermes_api.to_plain(doc), bool(changes), None


def home_problems(name: str, home: Path, *, pending: bool = False, workspace_pending: bool = False,
                  config: Optional[dict[str, Any]] = None) -> list[str]:
    """What the profile's home adds to its configuration: its ``.env``, its hook handlers and plugin folders,
    its working directory, its skills (against ``config``, plain data; not looked at without it), and Hermes'
    own toolset resolution. ``pending``: the file is about to be written (the resolver still reads the old one);
    ``workspace_pending``: a missing working directory is about to be created."""
    problems = []
    if hermes_api.dotenv_has_value(home, "DISCORD_BOT_TOKEN"):
        problems.append("its .env has a DISCORD_BOT_TOKEN: Hermes would run a bot of its own for it, with this "
                        "profile's command rules")
    if hermes_api.dotenv_has_value(home, "GATEWAY_PROXY_URL"):
        problems.append("its .env has a GATEWAY_PROXY_URL: Hermes would send members' turns with their history to "
                        "another Hermes server, where the profile's toolsets do not apply")
    problems += _folder_problems(home)
    state, why = workspace.inspect(home)
    if state == workspace.BAD:
        problems.append(f"its working directory is not the plugin's empty folder: {why}")
    elif state == workspace.MISSING and not workspace_pending:
        problems.append(f"its working directory {workspace.path(home)} does not exist (apply creates it): Hermes "
                        "would resolve members' @file: references and context files in the gateway's own folder")
    if config is not None:
        problems += _skill_problems(home, config)
    if name != "default" and hermes_api.config_path(home).is_file() and not pending:
        resolved = hermes_api.effective_discord_toolsets(home)
        if resolved is None:
            if hermes_api.hermes_available():
                problems.append("Hermes resolves no Discord toolsets for the profile (its resolver failed): what a "
                                "member's turn would get cannot be known")
        elif not resolved <= {MEMBER_TOOLSET}:
            problems.append("Hermes resolves these Discord toolsets for the profile: "
                            + ", ".join(sorted(resolved - {MEMBER_TOOLSET})))
    return problems


def _listed(value: Any) -> set[str]:
    """A YAML list of names; anything else names nothing (Hermes reads a plain string as one name)."""
    return {str(v).strip() for v in value if str(v).strip()} if isinstance(value, list) else set()


def _skill_problems(home: Path, config: dict[str, Any]) -> list[str]:
    skills = hermes_api.skill_names(home)
    if skills is None:
        return ["Hermes cannot list the profile's skills: whether a member could load one by typing /<skill> "
                "cannot be known"] if hermes_api.hermes_available() else []
    section = config.get("skills") if isinstance(config.get("skills"), dict) else {}
    per_platform = section.get("platform_disabled") if isinstance(section.get("platform_disabled"), dict) else {}
    off = _listed(section.get("disabled")) | _listed(per_platform.get("discord"))
    missing = sorted(skills - off)
    if not missing:
        return []
    shown = ", ".join(missing[:5]) + (f" and {len(missing) - 5} more" if len(missing) > 5 else "")
    return [f"skill {shown} {'is' if len(missing) == 1 else 'are'} not disabled for Discord "
            "(skills.platform_disabled.discord): a member could load it by typing /<skill>; apply adds it"]


def _folder_problems(home: Path) -> list[str]:
    problems = []
    hooks = Path(home) / "hooks"
    try:
        if hooks.is_symlink() or (hooks.exists() and (not hooks.is_dir() or any(hooks.iterdir()))):
            problems.append(f"{hooks} holds gateway hook handlers: Hermes loads them for the profile and runs them "
                            "in members' turns")
    except OSError as exc:
        problems.append(f"{hooks} cannot be read ({exc})")
    plugins = Path(home) / "plugins"
    try:
        if plugins.is_symlink() or (plugins.exists() and not plugins.is_dir()):
            problems.append(f"{plugins} is not a folder")
        elif plugins.is_dir():
            others = sorted(p.name for p in plugins.iterdir() if p.name != PLUGIN)
            if others:
                problems.append(f"{plugins} holds {', '.join(others[:5])}{', ...' if len(others) > 5 else ''}: "
                                "Hermes loads model-provider plugins from there whatever plugins.enabled says; a "
                                f"member profile's plugins folder may hold only {PLUGIN}")
    except OSError as exc:
        problems.append(f"{plugins} cannot be read ({exc})")
    return problems
