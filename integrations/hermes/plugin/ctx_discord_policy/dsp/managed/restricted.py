"""Is a Hermes profile narrow enough to run members' turns? Fail closed: any doubt is a problem.

A member's turn runs in the routed profile's home with that profile's configuration
(``gateway/run_turn.py:_run_agent_display_settings``). What the plugin requires of such a profile:

* it is a named profile (never ``default``: unrouted traffic and the operators run there) and it exists;
* its ``config.yaml`` exists and parses. Hermes reads a missing or broken file of a routed profile as
  empty (``gateway/run.py:_load_gateway_config`` returns ``{}`` on any error) and then gives the turn the
  platform's default toolsets (``hermes_cli/tools_config.py:_get_platform_tools`` without a saved list:
  ``hermes-discord``) and the default media rules;
* ``platform_toolsets.discord`` is a saved list with nothing but the plugin's own toolset and ``no_mcp``
  (``no_mcp`` whenever the list is not empty: otherwise every MCP server of the profile joins the list,
  ``_merge_mcp_servers``). Hermes' ``discord``/``discord_admin`` tools are not in it;
* ``gateway.strict`` is ``true`` and ``gateway.trust_recent_files`` is ``false`` (file delivery,
  ``gateway/media_policy.py``);
* ``plugins.enabled`` holds no plugin but this one and Hermes' bundled platform adapters: another plugin's
  toolset would be on for Discord by default (``_enabled_plugin_toolsets``);
* no context engine other than Hermes' default (a non-default engine adds its own tools).
"""

from __future__ import annotations

from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Iterable, Optional

from .. import hermes_api
from .desired import MEMBER_TOOLSET, NO_MCP, PLUGIN


@dataclass(frozen=True)
class ProfileCheck:
    name: str
    problems: tuple[str, ...] = field(default_factory=tuple)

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


def _list(value: Any) -> Optional[list[str]]:
    if value is None:
        return None
    if isinstance(value, (list, tuple)):
        return [str(v).strip() for v in value]
    return None


def check_config(name: str, config: Optional[dict[str, Any]], *,
                 platform_plugins: Iterable[str] = ()) -> ProfileCheck:
    """The rules above for one profile's configuration (``None`` = missing or unreadable)."""
    problems: list[str] = []
    if name == "default":
        return ProfileCheck(name, ("the default profile is where unrouted messages and the operators run; it "
                                   "cannot be a member profile",))
    if config is None:
        return ProfileCheck(name, ("its config.yaml is missing or cannot be read: Hermes would run members' turns "
                                   "with the platform's default tools",))
    toolsets = (config.get("platform_toolsets") or {}) if isinstance(config.get("platform_toolsets"), dict) else {}
    saved = _list(toolsets.get("discord"))
    if saved is None:
        problems.append("platform_toolsets.discord is not a saved list: Hermes would give members' turns the "
                        "platform's default tools")
    else:
        extra = [t for t in saved if t not in (MEMBER_TOOLSET, NO_MCP)]
        if extra:
            problems.append(f"platform_toolsets.discord names {', '.join(extra)}; a member profile may only have "
                            f"[{MEMBER_TOOLSET}, {NO_MCP}]")
        if saved and NO_MCP not in saved:
            problems.append(f"platform_toolsets.discord lacks {NO_MCP}: every MCP server of the profile would join")
    gateway = config.get("gateway") if isinstance(config.get("gateway"), dict) else {}
    if gateway.get("strict") is not True:
        problems.append("gateway.strict is not true: answers could attach files from outside Hermes' trusted folders")
    if gateway.get("trust_recent_files") is not False:
        problems.append("gateway.trust_recent_files is not false: recently written files would count as trusted")
    plugins = config.get("plugins") if isinstance(config.get("plugins"), dict) else {}
    enabled = plugins.get("enabled")
    allowed = {PLUGIN} | set(platform_plugins)
    if enabled is not None:
        listed = _list(enabled)
        if listed is None:
            problems.append("plugins.enabled is not a list")
        else:
            others = [p for p in listed if p not in allowed]
            if others:
                problems.append(f"plugins.enabled has {', '.join(others)}: another plugin's tools would reach "
                                "members (disable it in this profile)")
    context = config.get("context") if isinstance(config.get("context"), dict) else {}
    engine = str(context.get("engine") or "compressor").strip().lower()
    if engine not in ("", "compressor"):
        problems.append(f"context.engine is {engine!r}: a context engine adds its own tools")
    return ProfileCheck(name, tuple(problems))


def check(name: str, root: Optional[Path] = None) -> ProfileCheck:
    if not hermes_api.valid_profile_name(name):
        return ProfileCheck(str(name), ("not a Hermes profile name",))
    if name != "default" and not hermes_api.profile_exists(name, root):
        return ProfileCheck(name, ("the profile does not exist (create it with `hermes profile create "
                                   f"{name}`)",))
    home = hermes_api.profile_home(name, root)
    return check_config(name, hermes_api.read_config_plain(home), platform_plugins=bundled_platform_plugins())
