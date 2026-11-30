"""Who may do what in ``/policy``, evaluated afresh on every interaction.

Three roles:

* **operator** — the caller's user id is in ``settings.operators`` of the Hermes configuration of the
  default profile (:func:`dsp.config.is_operator`, read on every interaction). Nothing in Discord (roles,
  Administrator, server ownership) and nothing in the plugin's own state can make anyone an operator.
* **manager** — Discord says the caller has *Manage Server* (or *Administrator*) in this interaction, and
  the server's ``managers`` setting (operator-only) allows it: ``discord_admins`` (default), ``role``
  (Manage Server **and** one of the listed roles) or ``operators_only`` (nobody).
* **member** — everyone else: no access to the interface.

:data:`TABLE` is the one place that says which role may change which setting. Enforcement
(:func:`require`, :func:`check_write`) and display (:func:`may`, used by the panels to decide which
controls a caller sees) both read it; there is no second list.

A setting marked ``config`` changes Hermes' configuration (routes, the Discord allowlist, channel lists,
profiles). Such a setting is for operators only (checked when this module is imported) and is written only
through :mod:`dsp.manage`; the plain settings path (``Ctx.write``) refuses it.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Iterable, Optional

from .. import config
from ..store.schema import MANAGER_MODES

OPERATOR = "operator"
MANAGER = "manager"
MEMBER = "member"
ROLES = (OPERATOR, MANAGER, MEMBER)

_O = frozenset({OPERATOR})
_OM = frozenset({OPERATOR, MANAGER})
_M = frozenset({MANAGER})
_NOBODY: frozenset = frozenset()

CONFIG_NOTE = "It changes Hermes' configuration, which only an operator does."


@dataclass(frozen=True)
class Setting:
    key: str
    label: str
    roles: frozenset
    fields: tuple = ()      # schema leaf paths this setting writes (``state`` is governed by TRANSITIONS)
    note: str = ""          # why it is restricted, shown in refusals
    config: bool = False    # changes Hermes' configuration: operators only, through dsp.manage


TABLE: tuple = (
    # Opening /policy at all (members see nothing).
    Setting("panel.open", "the policy panel", _OM),
    # Lifecycle of the server's policy: each of these writes Hermes' configuration.
    Setting("guild.activate", "activating the policy in this server", _O, config=True, note=CONFIG_NOTE),
    Setting("guild.pause", "pausing or resuming the policy in this server", _O, config=True, note=CONFIG_NOTE),
    Setting("guild.unbind", "removing the policy from this server or deleting its settings", _O, config=True,
            note=CONFIG_NOTE),
    Setting("guild.request", "asking the operator to activate", _M),
    # Hermes' configuration of this server.
    Setting("channels", "the conversation and excluded channels", _O,
            ("conversation.ambient_channels", "conversation.excluded_channels"), config=True,
            note="They are written into Hermes' Discord configuration."),
    Setting("member_role", "the role whose members the bot answers here", _O, ("admission.member_role",),
            config=True, note="The role is written into Hermes' configuration (its Discord allowlist)."),
    Setting("profile", "the Hermes profiles of this server", _O,
            ("profiles.members", "profiles.operators", "profiles.set_by", "profiles.set_at"), config=True,
            note="A profile decides the tools, credentials and memory the turns here can reach."),
    Setting("general_profile", "the bot's general member profile", _O, config=True,
            note="Everyone the bot admits who is no operator and has no server route runs there."),
    Setting("config.apply", "writing Hermes' configuration", _O, config=True, note=CONFIG_NOTE),
    # Settings of the policy file only (server managers and operators).
    Setting("identity", "the bot's name, wake words and reply language", _OM,
            ("identity.bot_name", "identity.wake_names", "conversation.language")),
    Setting("guidance", "server guidance", _OM, ("prompts.guild", "prompts.history")),
    # Settings of the policy file only (operators).
    Setting("public_lanes", "what members' turns may read in this server", _O,
            ("lanes.channel_history.enabled", "lanes.channel_history.max_limit", "lanes.permalink_hydration"),
            note="These settings decide which messages of this server members' turns can read."),
    Setting("operator_lane", "how the bot treats the operator's own messages", _O,
            ("operator_lane.channel_hydration", "prompts.guild_in_operator_lane"),
            note="Server guidance and linked messages are other people's text in turns that can use every tool."),
    Setting("managers", "who may manage this server's policy, and the audit channel", _O,
            ("managers.mode", "managers.role_ids", "audit_channel")),
    Setting("templates", "the operator frame and prompt templates", _O, ("prompts.template_overrides",)),
    Setting("operators", "the operator list", _NOBODY,
            note="Operators are set only in the Hermes configuration on the host, never in Discord."),
    # Reading the status.
    Setting("status.full", "the full status", _O),
    Setting("status.summary", "the status summary", _OM),
)

SETTINGS: dict = {s.key: s for s in TABLE}
CONFIG_SETTINGS: frozenset = frozenset(s.key for s in TABLE if s.config)

# The invariant of 4.0: nothing that changes Hermes' configuration is open to anyone but an operator.
_WIDER = sorted(s.key for s in TABLE if s.config and not s.roles <= _O)
if _WIDER:  # pragma: no cover - a broken table must not load
    raise RuntimeError(f"settings that change Hermes' configuration must be operator-only: {', '.join(_WIDER)}")

# Every change of ``state`` maps to exactly one setting; anything not listed is refused.
TRANSITIONS: dict = {
    ("unbound", "pending"): "guild.activate",
    ("pending", "active"): "guild.activate",
    ("active", "paused"): "guild.pause",
    ("paused", "active"): "guild.pause",
    ("pending", "unbound"): "guild.unbind",
    ("active", "unbound"): "guild.unbind",
    ("paused", "unbound"): "guild.unbind",
}
PURGE = "guild.unbind"

# Written by the store or by the lifecycle operations only, never through a settings form.
BOOKKEEPING = ("state", "rev", "bound_by", "bound_at", "updated_by", "updated_at")


class Refused(Exception):
    """An action the caller may not take; ``str(exc)`` is the user-facing reason with the next step."""


@dataclass(frozen=True)
class Actor:
    user_id: str
    role: str
    manage_guild: bool = False
    why: str = ""                     # for members: why they are not a manager here
    role_ids: tuple = field(default=(), compare=False)

    @property
    def is_operator(self) -> bool:
        return self.role == OPERATOR


def _manager_rule(guild_config: Optional[dict]) -> tuple[str, tuple]:
    managers = (guild_config or {}).get("managers") or {}
    mode = managers.get("mode", "discord_admins")
    role_ids = tuple(str(r) for r in managers.get("role_ids") or ())
    return (mode if mode in MANAGER_MODES else "operators_only"), role_ids


def resolve(*, user_id: Any, manage_guild: bool, role_ids: Iterable[Any], owner_home: Any,
            guild_config: Optional[dict]) -> Actor:
    """The caller's role for one interaction. ``manage_guild`` and ``role_ids`` come from the interaction
    (set by Discord); the operator decision comes only from the Hermes configuration of ``owner_home``
    (the default profile's home), read again for this call."""
    uid = str(user_id or "").strip()
    roles = tuple(str(r) for r in role_ids or ())
    if uid and config.is_operator(owner_home, uid):
        return Actor(uid, OPERATOR, bool(manage_guild), role_ids=roles)
    if not manage_guild:
        return Actor(uid, MEMBER, False, "no_manage", roles)
    mode, allowed = _manager_rule(guild_config)
    if mode == "discord_admins":
        return Actor(uid, MANAGER, True, role_ids=roles)
    if mode == "role":
        if set(allowed) & set(roles):
            return Actor(uid, MANAGER, True, role_ids=roles)
        return Actor(uid, MEMBER, True, "role:" + ",".join(allowed), roles)
    return Actor(uid, MEMBER, True, "operators_only", roles)


def _interaction_role_ids(user: Any) -> list:
    roles = getattr(user, "roles", None) or []
    ids = [getattr(r, "id", None) for r in roles]
    ids = [i for i in ids if i is not None]
    if not ids:
        # Without the guild in the client cache ``Member.roles`` resolves to nothing; the raw ids Discord
        # sent with the interaction are on ``Member._roles`` (discord.py 2.x).
        ids = list(getattr(user, "_roles", None) or [])
    return ids


def from_interaction(interaction: Any, *, owner_home: Any, guild_config: Optional[dict]) -> Actor:
    perms = getattr(interaction, "permissions", None)
    manage = bool(getattr(perms, "manage_guild", False) or getattr(perms, "administrator", False))
    user = getattr(interaction, "user", None)
    return resolve(user_id=getattr(user, "id", None), manage_guild=manage, role_ids=_interaction_role_ids(user),
                   owner_home=owner_home, guild_config=guild_config)


def operator_list(owner_home: Any) -> tuple:
    """``(operators, readable)`` — see :func:`dsp.config.operator_list` (one read of the configuration)."""
    return config.operator_list(owner_home)


def may(actor: Actor, key: str) -> bool:
    setting = SETTINGS.get(key)
    return setting is not None and actor.role in setting.roles


def _member_reason(actor: Actor) -> str:
    if actor.why == "operators_only":
        return ("In this server only the bot's operator can change its settings. "
                "Next step: ask the operator.")
    if actor.why.startswith("role:"):
        roles = [r for r in actor.why[5:].split(",") if r]
        listed = ", ".join(f"<@&{r}>" for r in roles) or "a role the operator chose"
        return ("In this server the bot's settings can be changed by members with **Manage Server** and one "
                f"of these roles: {listed}. Next step: ask a server admin for one of them.")
    return ("Changing the bot's settings in this server needs the **Manage Server** permission. "
            "Next step: ask a server admin.")


def refusal(actor: Actor, key: str) -> str:
    """User-facing reason why ``actor`` may not use ``key``, with the next step."""
    setting = SETTINGS.get(key)
    if setting is None:
        return "This control is not known to this version of the plugin. Next step: run /policy again."
    if not setting.roles:
        return setting.note or f"Nobody can change {setting.label} in Discord."
    if actor.role == MEMBER:
        return _member_reason(actor)
    if key == "guild.activate":
        return ("Only the bot's operator can activate the policy in a server. "
                "Next step: use **Ask the operator to activate**.")
    if key == "guild.request" and actor.role == OPERATOR:
        return "You are an operator of this bot: activate the policy directly with **Activate…**."
    if setting.roles == _O:
        note = f" {setting.note}" if setting.note else ""
        return (f"Only the bot's operator can change {setting.label}.{note} "
                "Next step: ask the bot's operator.")
    return f"You can't use {setting.label} here. Next step: ask the bot's operator."


def require(actor: Actor, key: str) -> None:
    if not may(actor, key):
        raise Refused(refusal(actor, key))


def require_config(actor: Actor, key: str) -> None:
    """:func:`require` for a setting that changes Hermes' configuration (and only for such a setting)."""
    require(actor, key)
    if key not in CONFIG_SETTINGS or not actor.is_operator:
        raise Refused(f"Internal error: {key} is not a configuration action; nothing was changed.")


def check_write(actor: Actor, key: str, paths: Iterable[str]) -> None:
    """Refuse unless ``actor`` may change ``key`` and every written path belongs to that setting."""
    require(actor, key)
    allowed = set(SETTINGS[key].fields)
    stray = sorted(set(paths) - allowed)
    if stray:
        raise Refused(f"Internal error: {', '.join(stray)} is not part of {SETTINGS[key].label}; nothing was saved.")


def transition_setting(old: str, new: str) -> Optional[str]:
    return TRANSITIONS.get((old, new))


def visible(actor: Actor) -> list:
    """Settings whose controls ``actor`` sees (derived from :data:`TABLE`)."""
    return [s.key for s in TABLE if actor.role in s.roles]


def owners_of(path: str) -> list:
    """Settings that write ``path`` (exactly one for every non-bookkeeping schema field)."""
    return [s.key for s in TABLE if path in s.fields]


# --- SP --- settings page: the host role -------------------------------------------------------------------
#
# **host** — the Hermes settings page. Every credential that reaches its routes already opens the whole Hermes
# configuration (``PUT /api/config``), the operator list included, so the page acts with host authority: it
# may use every setting of :data:`TABLE` — the ``operators`` row too, which no Discord role may — and still
# writes only the schema paths of the setting it names (:func:`check_write`). The role is a rule over the
# table rather than a column in it, so settings appended later are covered without editing their rows.
#
# Discord never reaches it: :func:`resolve` / :func:`from_interaction` return only :data:`ROLES`, and the
# only place that builds a host actor is the settings page's request guard (``dsp/web/guard.py``).

HOST = "host"

_may_by_table = may
_visible_by_table = visible


def may(actor: Actor, key: str) -> bool:  # noqa: F811 - extends the table lookup above by the host role
    if actor.role == HOST:
        return key in SETTINGS
    return _may_by_table(actor, key)


def visible(actor: Actor) -> list:  # noqa: F811
    if actor.role == HOST:
        return [s.key for s in TABLE]
    return _visible_by_table(actor)
