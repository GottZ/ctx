"""What ``check-profile`` says beside its findings: what a member would be shown past the plugin, and whether the loaded plugin
holds answers back here (``dsp.policy.hooks.told``). Nothing here makes a profile fail."""

from __future__ import annotations

from pathlib import Path
from typing import Any, Mapping

from .. import hermes_api
from . import homes, machines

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


def _only_what_the_plugin_saw(found: Any, root: Path) -> str:
    """Whether an answer goes out only if the plugin had every request of its turn, and why: by the configuration as it is now.
    Names of platforms, no id and no name of a channel."""
    rule = "an answer goes out only if every request of its turn was in the plugin's hands"
    why = [] if found == [] else ["it cannot be read whether a machine is opened to the agent" if found is None else
                                  "a machine is opened to the agent"]
    try:
        with_home, others = homes.beside(hermes_api.gateway_config_of(root))
    except Exception:  # noqa: BLE001 -- another Hermes, or a configuration it cannot load
        why.append("it cannot be read which home channels and platforms the gateway has")
    else:
        why += [f"the gateway has a home channel ({', '.join(with_home)})"] * bool(with_home)
        why += [f"a platform beside Discord is connected ({', '.join(others)})"] * bool(others)
    return f"{rule}, since {' and '.join(why)}" if why else \
        f"that {rule} does not apply: by the files, not by the running gateway, no machine is opened to the agent, the gateway " \
        "has no home channel, and no platform beside Discord is connected"


def notes(name: str, root: Path) -> list[str]:
    said: list[str] = []
    found = machines.opened(root)
    if found != []:
        said.append(("whether machines are opened to the agent cannot be read (gateway-connections.json)" if found is None else
                     f"{len(found)} machine{'s are' if len(found) > 1 else ' is'} opened to the agent in Hermes")
                    + "; the loaded plugin keeps what Hermes says about them out of members' turns")
    said.append(_only_what_the_plugin_saw(found, root))
    config = hermes_api.read_config_plain(hermes_api.profile_home(name, root)) or {}
    if _shows_reasoning(config):
        said.append("display.show_reasoning is on: members see the model's thoughts above its answer as Hermes shows them, past "
                    "the plugin, also where it withholds the answer")
    if MIXTURE in [str(provider or "").strip().lower() for provider in (_part(_part(config, "model"), "provider"),
                                                                        *hermes_api.fallback_providers(config))]:
        said.append("a model of this profile is a mixture of agents, whose requests Hermes sends past plugins: its answers are "
                    "withheld while a machine is opened to the agent, the gateway has a home channel or a platform beside Discord "
                    "is connected")
    try:
        given = [key for key, value in hermes_api.env_values(root, PROMPTS).items() if value.strip()]
    except hermes_api.HermesUnavailable:
        given = []
    if given:
        said.append(f"{', '.join(given)} {'is' if len(given) == 1 else 'are'} set for the gateway: Hermes puts that text into "
                    "the turns of every profile, members' turns too")
    return said


__all__ = ["PROMPTS", "notes"]
