"""What the settings page may edit, and what it only shows.

:data:`SECTIONS` are the page's editable sections: plain settings of the policy store that reach no Hermes
configuration (each section saves on its own, with the server's ``rev``). :data:`OPERATOR_FIELDS` are the store
fields an operator's action carries into Hermes' configuration (``dsp.manage.plan_for`` reads them: the state,
the member role, the profiles, the conversation and excluded channels, the wake names): no form, reset or import
writes them. Of those, :data:`READONLY` the page only shows; :data:`STORE_ONLY` (the profiles) it also lets an
operator choose, through its own route (``dsp.web.member_profiles``), which checks the profile like ``/policy``
does (``dsp.manage.require_member_profile``) and writes the policy store only: Hermes' configuration follows at
the next operator action that applies it. A unit test derives the operator fields from ``plan_for`` itself, so a
field that starts to reach the configuration cannot become a form field here.

Limits restate the schema for the browser's provisional checks; the server's ``validate_guild`` stays
authoritative (a unit test pins that the two agree).
"""

from __future__ import annotations

from dataclasses import dataclass
from typing import Any, Optional

from ..store import schema

# Written only by their own operations, never as a form field.
HIDDEN = frozenset({"prompts.history"})

WHERE = ("Set by an operator in Discord (/policy) or on the host (hermes ctx-discord-policy): it changes "
         "Hermes' configuration, which this page never writes.")

_MANAGER_LABELS = {"discord_admins": "Server admins (Manage Server)", "role": "Admins with one of these roles",
                   "operators_only": "Operators only"}


@dataclass(frozen=True)
class Section:
    key: str
    label: str
    fields: tuple[str, ...]
    note: str = ""


SECTIONS: tuple[Section, ...] = (
    Section("identity", "Identity", ("identity.bot_name", "conversation.language")),
    Section("guidance", "Guidance", ("prompts.guild", "prompts.history")),
    Section("public_lanes", "Members' lanes",
            ("lanes.channel_history.enabled", "lanes.channel_history.max_limit", "lanes.permalink_hydration"),
            note="What the plugin's own tools let members' turns read. Members' tools come from their "
                 "restricted Hermes profile."),
    Section("operator_lane", "Operator turns", ("operator_lane.channel_hydration", "prompts.guild_in_operator_lane"),
            note="Server guidance in operator turns could steer the operator's tools."),
    Section("managers", "Management", ("managers.mode", "managers.role_ids", "audit_channel"),
            note="Who may change these settings in Discord (/policy). Activating and admitting members stays "
                 "with the operators."),
    Section("templates", "Advanced: template overrides", ("prompts.template_overrides",)),
)
BY_KEY: dict[str, Section] = {s.key: s for s in SECTIONS}
WRITABLE: frozenset[str] = frozenset(p for s in SECTIONS for p in s.fields)

# Store fields that reach Hermes' configuration through an operator's action (dsp.manage.plan_for), in page order.
OPERATOR_FIELDS: tuple[dict[str, Any], ...] = (
    {"path": "state", "label": "State", "kind": "state",
     "help": "pending: routes written, members are let in once an operator finishes after a gateway restart; "
             "active: members are let in; paused: members are out, routes stay."},
    {"path": "admission.member_role", "label": "Member role", "kind": "role",
     "help": "Holders of this role are let in (the server's own id is its @everyone role)."},
    {"path": "profiles.members", "label": "Members' profile", "kind": "profile", "store_only": True,
     "help": "The restricted Hermes profile members' turns run in. Empty: the bot's general member profile."},
    {"path": "profiles.operators", "label": "Operators' profile", "kind": "profile", "store_only": True,
     "help": "Where the operators' turns in this server run. Empty: the default profile."},
    {"path": "conversation.ambient_channels", "label": "Conversation channels", "kind": "channel_list",
     "help": "Channels where the bot answers without being addressed."},
    {"path": "conversation.excluded_channels", "label": "Excluded channels", "kind": "channel_list",
     "help": "Channels the bot never answers in."},
    {"path": "identity.wake_names", "label": "Names that wake it", "kind": "text_list",
     "help": "Messages that start with one of these names address the bot (where Hermes supports it). "
             "Operators set them in /policy (Identity → Wake words…)."},
)
READONLY: tuple[dict[str, Any], ...] = tuple(r for r in OPERATOR_FIELDS if not r.get("store_only"))
# Chosen on the page through the profile route only (User decision 2026-12-01: profile choice with autocomplete on
# the settings page as well), never by a form, a reset or an import.
STORE_ONLY: tuple[dict[str, Any], ...] = tuple(r for r in OPERATOR_FIELDS if r.get("store_only"))
READONLY_PATHS: frozenset[str] = frozenset(r["path"] for r in OPERATOR_FIELDS) | frozenset(
    {"profiles.set_by", "profiles.set_at"})
STORE_ONLY_PATHS: frozenset[str] = frozenset(r["path"] for r in STORE_ONLY)
# Bookkeeping the store owns: never a form field, never imported.
BOOKKEEPING = frozenset({"state", "rev", "bound_by", "bound_at", "updated_by", "updated_at"})

FIELDS: dict[str, dict[str, Any]] = {
    "identity.bot_name": {"label": "Name the bot uses here", "kind": "text", "max_length": 32,
                          "help": "Shown to the model as the bot's name in this server. Empty: the bot's "
                                  "Discord display name."},
    "conversation.language": {"label": "Reply language", "kind": "text", "max_length": 100,
                              "help": "For example \"English\" or \"the language of the message\"."},
    "prompts.guild": {"label": "Server guidance", "kind": "guidance", "max_length": schema.HARD_PROMPT_LIMIT,
                      "help": "Tone, topics and community norms of this server, in your own words. It cannot "
                              "grant tools or change who the operator is."},
    "prompts.guild_in_operator_lane": {"label": "Also apply in operator turns", "kind": "bool",
                                       "help": "Off: the server's guidance is left out when the operator talks to "
                                               "the bot, so it can never steer the operator's tools."},
    "lanes.channel_history.enabled": {"label": "Read the current channel's history", "kind": "bool",
                                      "help": "Members' turns may read recent messages of the channel they are "
                                              "in (only messages every reader of the turn may see)."},
    "lanes.channel_history.max_limit": {"label": "Messages at most", "kind": "int", "min": 1, "max": 100,
                                        "help": "Upper bound for one history read (1–100)."},
    "lanes.permalink_hydration": {"label": "Follow message links", "kind": "bool",
                                  "help": "Members' turns get linked messages of this server, the recent messages of "
                                          "up to two mentioned channels and an earlier media message pointed at "
                                          "(^), read with the author's rights and only where everyone who sees "
                                          "the answer may read it."},
    "operator_lane.channel_hydration": {"label": "Message links in operator turns", "kind": "bool",
                                        "help": "Operator turns get linked messages of this server, the recent "
                                                "messages of up to two mentioned channels and an earlier media "
                                                "message pointed at (^), read with the operator's rights. That is "
                                                "other people's text, in a turn that can use every tool."},
    "managers.mode": {"label": "Who may change settings in Discord", "kind": "choice",
                      "choices": [{"value": v, "label": _MANAGER_LABELS[v]} for v in schema.MANAGER_MODES],
                      "help": "Operators always may. This decides who else may use /policy in this server."},
    "managers.role_ids": {"label": "Roles", "kind": "role_list", "max_items": 25,
                          "help": "Used with \"Admins with one of these roles\"."},
    "audit_channel": {"label": "Audit channel", "kind": "channel",
                      "help": "Changes of this server's settings are announced here. Empty: none."},
    "prompts.template_overrides": {"label": "Template overrides", "kind": "templates", "max_items": 16,
                                   "max_length": 8000,
                                   "help": "Replace one of the built-in prompt templates for this server."},
}


def _default(path: str) -> Any:
    node: Any = schema.guild_defaults()
    for part in path.split("."):
        if not isinstance(node, dict) or part not in node:
            return None
        node = node[part]
    return node


def field(path: str) -> dict[str, Any]:
    entry = dict(FIELDS.get(path) or {"label": path, "kind": "readonly", "help": ""})
    entry["path"] = path
    entry["default"] = _default(path)
    return entry


def sections() -> list[dict[str, Any]]:
    return [{"key": s.key, "label": s.label, "note": s.note,
             "fields": [field(p) for p in s.fields if p not in HIDDEN]} for s in SECTIONS]


def readonly() -> list[dict[str, Any]]:
    return [dict(r) for r in READONLY]


def store_only() -> list[dict[str, Any]]:
    return [dict(r) for r in STORE_ONLY]


def section_of(path: str) -> Optional[str]:
    return next((s.key for s in SECTIONS if path in s.fields), None)


def get(guild: dict[str, Any], path: str) -> tuple[bool, Any]:
    node: Any = guild
    for part in path.split("."):
        if not isinstance(node, dict) or part not in node:
            return False, None
        node = node[part]
    return True, node


def put(guild: dict[str, Any], path: str, value: Any) -> None:
    *parents, leaf = path.split(".")
    node = guild
    for part in parents:
        node = node.setdefault(part, {})
    node[leaf] = value
