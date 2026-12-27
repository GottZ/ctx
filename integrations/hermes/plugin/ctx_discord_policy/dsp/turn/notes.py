"""What ``check-profile`` says beside its findings: what Hermes tells, or would show, a member of this machine and its
operator. Nothing here makes a profile fail."""

from __future__ import annotations

from pathlib import Path
from typing import Any, Mapping

from .. import hermes_api
from . import machines

# Texts Hermes takes from the environment of the gateway and puts into the prompt of every profile.
PROMPTS = ("HERMES_ENVIRONMENT_HINT", "HERMES_EPHEMERAL_SYSTEM_PROMPT", "HERMES_PREFILL_MESSAGES_FILE")
MIXTURE = "moa"


def _part(value: Any, key: str) -> Any:
    return value.get(key) if isinstance(value, Mapping) else None


def _shows_reasoning(config: Mapping[str, Any]) -> bool:
    """``display.show_reasoning`` for Discord, as ``gateway/display_config.py:resolve_display_setting`` reads it."""
    display = _part(config, "display")
    of_discord = _part(_part(_part(display, "platforms"), "discord"), "show_reasoning")
    value = _part(display, "show_reasoning") if of_discord is None else of_discord
    return value.strip().lower() in ("true", "yes", "1", "on") if isinstance(value, str) else bool(value)


def notes(name: str, root: Path) -> list[str]:
    said: list[str] = []
    found = machines.opened(root)
    if found != []:
        said.append(("whether machines are opened to the agent cannot be read (gateway-connections.json)" if found is None else
                     f"{len(found)} machine{'s are' if len(found) > 1 else ' is'} opened to the agent in Hermes")
                    + "; the loaded plugin keeps what Hermes says about them out of members' turns")
    config = hermes_api.read_config_plain(hermes_api.profile_home(name, root)) or {}
    if _shows_reasoning(config):
        said.append("display.show_reasoning is on: members see the model's thoughts above its answer as Hermes shows them, past "
                    "the plugin, also where it withholds the answer")
    if MIXTURE in [str(provider or "").strip().lower() for provider in (_part(_part(config, "model"), "provider"),
                                                                        *hermes_api.fallback_providers(config))]:
        said.append("a model of this profile is a mixture of agents, whose requests Hermes sends past plugins: its answers are "
                    "withheld while a machine is opened to the agent or the bot has a home channel")
    try:
        given = [key for key, value in hermes_api.env_values(root, PROMPTS).items() if value.strip()]
    except hermes_api.HermesUnavailable:
        given = []
    if given:
        said.append(f"{', '.join(given)} {'is' if len(given) == 1 else 'are'} set for the gateway: Hermes puts that text into "
                    "the turns of every profile, members' turns too")
    return said


__all__ = ["PROMPTS", "notes"]
