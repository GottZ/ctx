"""What the second Hermes of a member profile runs with: its ``config.yaml`` and ``SOUL.md``, and the environment that
carries the keys. Made from the member profile ``P`` by the checker (:mod:`dsp.managed.examine`), in its process and within
its limits, so the gateway never reads ``P`` for it. That process has this file of the package and no other.

Of ``P``'s ``config.yaml`` only what says which model answers and how is taken over (:data:`TAKEN`), as Hermes lays the
administrator's managed settings over it: the second Hermes does not see ``/etc/hermes``. Everything else is the plugin's
own: one tool, brought by a plugin of one file (:mod:`.history`), no memory, and none of the jobs Hermes does beside the turns.

No key goes into a file. ``P``'s ``.env`` becomes environment, and a key written into ``config.yaml`` itself is taken out
and referred to by a name.
"""

from __future__ import annotations

import json
import re
from pathlib import Path
from typing import Any, Optional

from .. import hermes_api

# Which model answers, where it is, and how it is asked.
TAKEN = ("model", "providers", "custom_providers", "fallback", "fallback_model", "fallback_providers", "model_overrides",
         "credential_pool_strategies", "auxiliary", "agent", "compression", "context", "prompt_caching", "openrouter",
         "bedrock", "vertex", "nous", "network", "timezone")
HISTORY_PLUGIN = "ctx_discord_policy_history"            # the one plugin there; the relay adds its files (.history)
# What the plugin sets, over whatever was taken.
SET: dict[tuple[str, ...], Any] = {
    ("platform_toolsets", "api_server"): ["ctx_discord_policy", "no_mcp"],       # that plugin's toolset, no MCP server
    ("tools", "tool_search", "enabled"): "off",         # else the model has to look for that one tool before it can use it
    ("memory", "memory_enabled"): False,
    ("memory", "user_profile_enabled"): False,
    ("plugins", "enabled"): [HISTORY_PLUGIN],
    ("plugins", "auto_apply"): False,
    ("plugins", "stream_reasoning_deltas"): True,       # that plugin hears as well that the model thinks (.pictures)
    ("display", "credits_notices"): False,
    # Hermes' own work beside the turns: a title for each conversation (a model call), looking after skills nobody has,
    # and a board nobody sees. Its scheduler has no job in a home without any.
    ("auxiliary", "title_generation", "enabled"): False,
    ("curator", "enabled"): False,
    ("kanban", "dispatch_in_gateway"): False,
}
# Where the profile's model takes no pictures, Hermes has another one describe them, and unpacks those that one refuses as too
# large: on threads of its own, one for each processor. The plugin is asked about none of that (.pictures).
ONE_AT_A_TIME = {"HERMES_VISION_MAX_CONCURRENCY": "1"}
_SECRET = re.compile(r"(?i)(?:^|[_-])(?:api_?keys?|keys?|tokens?|secrets?|passwords?|credentials?|authorization|cookies?)$")
_HEADERS = re.compile(r"(?i)headers?$")
_IN_AN_ADDRESS = re.compile(r"(?i)://[^/\s@]*:[^/\s@]+@|[?&](?:api_?key|key|token|secret|password)=")
_NAME = "CTX_DISCORD_POLICY_KEY_"
_REFERENCE = re.compile(r"\$\{([^}]*)\}")
SOUL_BYTES = 1 << 20                                    # what Hermes reads of a home in one piece (hermes_api)


def make(home: Path) -> dict[str, Any]:
    """``{"files": …, "env": …}``, or ``{"why": …}`` where no second Hermes can be run for the profile at ``home``."""
    written = hermes_api.read_config_plain(home)
    if written is None:
        return {"why": "its config.yaml cannot be read"}
    managed = _managed(written)
    if managed is None:
        return {"why": "Hermes cannot say how it loads its config.yaml"}
    own, over = hermes_api.dotenv_values(home), hermes_api.managed_env_values()
    if own is None or over is None:
        return {"why": "its .env, or the administrator's, cannot be read"}
    env = {**own, **over}
    config = _keyless({name: managed[name] for name in TAKEN if name in managed}, env)
    for path, value in SET.items():
        at = config
        for part in path[:-1]:
            if not isinstance(at.get(part), dict):
                at[part] = {}
            at = at[part]
        at[path[-1]] = value
    files = {"config.yaml": json.dumps(config, indent=1, default=str) + "\n"}
    try:
        files["SOUL.md"] = hermes_api.read_small(home / "SOUL.md", limit=SOUL_BYTES).decode("utf-8", "replace")
    except FileNotFoundError:
        pass
    except (OSError, ValueError) as exc:
        return {"why": f"its SOUL.md cannot be read ({hermes_api.shown(exc)})"}
    env.update(ONE_AT_A_TIME)
    if _login(home):
        return {"why": "it uses a login (auth.json), which cannot be taken along yet: give it an API key in its .env"}
    return {"files": files, "env": env}


def _managed(written: dict[str, Any]) -> Optional[dict[str, Any]]:
    """``written`` with the administrator's settings over it. References to the environment stay what they are: Hermes
    would put the keys in their place, and this goes into a file."""
    aside = "\x02ctx-discord-policy-reference\x02"
    if not hermes_api.hermes_available():
        return written
    loaded = hermes_api.effective_config(_replaced(written, "${", aside))
    return None if loaded is None else _replaced(loaded, aside, "${")


def _replaced(value: Any, old: str, new: str) -> Any:
    if isinstance(value, dict):
        return {key: _replaced(item, old, new) for key, item in value.items()}
    if isinstance(value, (list, tuple)):
        return [_replaced(item, old, new) for item in value]
    return value.replace(old, new) if isinstance(value, str) else value


def _keyless(value: Any, env: dict[str, str], secret: bool = False) -> Any:
    """``value`` with each text under a name that says "key", among a request's headers, or with a password in an address
    moved into ``env``."""
    if isinstance(value, dict):
        return {key: _keyless(item, env, secret or bool(_SECRET.search(str(key)) or _HEADERS.search(str(key))))
                for key, item in value.items()}
    if isinstance(value, list):
        return [_keyless(item, env, secret) for item in value]
    if not isinstance(value, str) or not value.strip() or _REFERENCE.fullmatch(value) \
            or not (secret or _IN_AN_ADDRESS.search(value)):
        return value
    # Hermes puts keys in the place of references in the file, not of one inside a key
    value = _REFERENCE.sub(lambda name: env.get(name[1], name[0]), value)
    name = next((n for n, held in env.items() if n.startswith(_NAME) and held == value), None)
    if name is None:
        name = f"{_NAME}{sum(n.startswith(_NAME) for n in env) + 1}"
        env[name] = value
    return "${" + name + "}"


def _login(home: Path) -> bool:
    """Whether the profile has a login of its own. An ``auth.json`` without one (Hermes writes it for its own records)
    counts for nothing."""
    try:
        said = json.loads(hermes_api.read_small(home / "auth.json"))
    except FileNotFoundError:
        return False
    except (OSError, ValueError):
        return True
    return isinstance(said, dict) and any(said.get(name) for name in ("providers", "credential_pool", "active_provider"))
