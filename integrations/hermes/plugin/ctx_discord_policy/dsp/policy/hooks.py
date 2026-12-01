"""The plugin's hooks. Protection does not depend on them; with the plugin loaded they add a second line.

Hermes' configuration keeps members apart (``dsp.managed``). The hooks add, through public hook names only:

* ``pre_gateway_dispatch`` (the bot's profile, before Hermes' own authorization): once the plugin manages the
  configuration, a non-operator's Discord message is dropped when it comes from a server the policy knows but
  does not let in (pending, paused, unbound, deleted), or when its route leads anywhere but a member profile
  that passes its check. That covers what the configuration alone cannot: a pause or deactivation whose
  configuration write failed, a route table not yet in force or changed by hand, multiplexing off, a member
  profile whose ``config.yaml`` went missing (Hermes would give that turn the platform's default tools). A
  failure inside the check, an unreadable policy store included, drops the message.
* ``pre_llm_call`` (every profile): the turn context of a configured server (``dsp.turn.context``); in an
  operators' profile, a non-operator's Discord turn in a configured server is ended before the model runs
  (a turn that reached that profile without passing the gateway, such as one Hermes resumes after a restart).
* ``pre_tool_call`` (every profile): in a member profile only the plugin's own tools run (``dsp.tools``); in
  an operators' profile no tool runs for a non-operator's Discord turn once the plugin manages the
  configuration. Any failure blocks (Hermes treats a raising ``pre_tool_call`` as a block as well).
* ``transform_llm_output`` (member profiles): a member's final answer loses attachment directives, host paths
  and pings (``dsp.turn.answer``); registered with ``hold_stream`` there, so nothing unfiltered streams to Discord.
"""

from __future__ import annotations

import logging
import time
from typing import Any, Optional

from .. import config, manage
from ..instance import Instance
from ..turn import answer, identity

logger = logging.getLogger("ctx_discord_policy")

BLOCK_MEMBER_TOOL = ("BLOCKED by ctx_discord_policy: this Discord turn runs in a member profile; only the "
                     "member tools of this server are available.")
BLOCK_NOT_OPERATOR = ("BLOCKED by ctx_discord_policy: this Discord turn was written by someone who is not an "
                      "operator, and it runs in an operators' profile.")
BLOCK_INTERNAL = "BLOCKED by ctx_discord_policy: the policy check failed internally, so the tool call is refused."
TURN_REFUSED = ("This server's members are answered in their own profile, and this message did not reach it. "
                "Please try again later.")
CHECK_TTL = 10.0          # seconds a member profile's check result is reused by pre_gateway_dispatch


# ── what the policy manages ──────────────────────────────────────────────────────────────────────────

def managing(root: Any) -> bool:
    """Whether the plugin manages Hermes' configuration: a configured server; routes or member roles the ledger
    says it wrote, or a server whose admission Hermes' configuration may still hold; or, read from the default
    profile's ``config.yaml`` itself (a lost ledger), routes of the plugin or a member role the store knows in
    Discord's allowlist. A policy store or ledger that cannot be read counts as managing: closed, not open."""
    try:
        if manage.configured_guilds(root):
            return True
    except Exception:
        logger.exception("ctx_discord_policy: reading the policy store failed")
    try:
        from .. import hermes_api
        from ..managed import ledger
        from ..managed.apply import allowlist_roles, owned_roles
        from ..managed.docpath import read_list
        from ..managed.reconcile import own_routes

        data = ledger.load(hermes_api.plugin_data_dir(root))
        if data.get("routes") or ledger.let_in(data) or owned_roles(data):
            return True
        document = hermes_api.read_yaml_cached(hermes_api.config_path(root)) or {}
        if own_routes(document):
            return True
        known = manage.member_roles(root)
        if not known:
            return False
        listed = allowlist_roles(document) | set(read_list(hermes_api.env_value(root, "DISCORD_ALLOWED_ROLES"))[0])
        return bool(listed & known)
    except Exception:
        logger.exception("ctx_discord_policy: reading the configuration ledger, the configuration or the policy "
                         "store failed; treating it as managed")
        return True


_CHECKS: dict[str, tuple[float, bool]] = {}


def member_profile_ok(name: str, root: Any) -> bool:
    """A member profile the policy names and whose check passes now (cached for a few seconds)."""
    from ..managed import restricted

    now = time.monotonic()
    cached = _CHECKS.get(name)
    if cached is not None and now - cached[0] < CHECK_TTL:
        return cached[1]
    ok = name in manage.member_profiles(root) and restricted.check(name, root).ok
    if not ok:
        logger.warning("ctx_discord_policy: member profile %r fails its check or is not named by the policy",
                       name)
    _CHECKS[name] = (now, ok)
    return ok


def _is_operator(root: Any, user_id: Any) -> bool:
    uid = str(user_id or "").strip()
    return bool(uid) and uid in config.operators(root)


# ── hooks ────────────────────────────────────────────────────────────────────────────────────────────

def make_pre_gateway_dispatch(instance: Instance):
    def on_pre_gateway_dispatch(event: Any = None, **_: Any) -> Optional[dict]:
        try:
            source = getattr(event, "source", None)
            if source is None or getattr(event, "internal", False):
                return None
            platform = getattr(getattr(source, "platform", None), "value", getattr(source, "platform", None))
            if str(platform or "").strip().lower() != "discord":
                return None
            if not managing(instance.root):
                return None
            if _is_operator(instance.root, getattr(source, "user_id", None)):
                return None
            guild_id = str(getattr(source, "scope_id", None) or getattr(source, "guild_id", None) or "")
            state = manage.server_state(guild_id, instance.root) if guild_id else None
            if state is not None and state != "active":
                # Members of a server the policy does not let in are dropped even while Hermes' configuration
                # still admits them (a pause or deactivation whose write failed, or not yet applied).
                return {"action": "skip",
                        "reason": f"ctx_discord_policy: a non-operator's Discord message in a server that is {state} "
                                  "in the policy"}
            profile = str(getattr(source, "profile", None) or "default")
            if profile != "default" and member_profile_ok(profile, instance.root):
                return None
            return {"action": "skip",
                    "reason": f"ctx_discord_policy: a non-operator's Discord message routed to profile {profile!r}, "
                              "which is not a member profile that passes its check"}
        except Exception:
            logger.exception("ctx_discord_policy: pre_gateway_dispatch failed; the message is dropped")
            return {"action": "skip", "reason": "ctx_discord_policy: the policy check failed"}

    return on_pre_gateway_dispatch


def make_pre_llm_call(instance: Instance):
    def on_pre_llm_call(*, platform: str = "", **_: Any) -> Optional[dict]:
        turn = identity.current(platform)
        if not turn.is_discord or not turn.guild_id:
            return None
        member = instance.is_member_profile()
        try:
            guild = manage.configured_guilds(instance.root).get(turn.guild_id)
        except Exception:
            logger.exception("ctx_discord_policy: reading the policy store failed")
            guild = None
        operator = _is_operator(instance.root, turn.actor_id)
        # Only a turn that names its sender: a scheduled or background turn has none and is not a member's.
        if not member and turn.actor_id and not operator and (guild is not None or managing(instance.root)):
            return {"action": "block", "message": TURN_REFUSED}
        if guild is None:
            return None
        try:
            from .. import tools
            from ..turn import context, facts

            found = facts.read(instance.root, turn.message_id, wait=2.0) if turn.message_id else None
            text = context.build(guild, lane="public" if member else "operator", facts=found,
                                 channel_id=turn.channel_id, root=instance.root, history_tool=tools.HISTORY_TOOL)
            return {"context": text}
        except Exception:
            logger.exception("ctx_discord_policy: building the turn context failed; the turn runs without it")
            return None

    return on_pre_llm_call


def make_pre_tool_call(instance: Instance):
    def on_pre_tool_call(*, tool_name: str = "", args: Any = None, **_: Any) -> Optional[dict]:
        try:
            turn = identity.current()
            if not turn.is_discord:
                return None
            if instance.is_member_profile():
                from .. import tools

                return None if tools.allowed(str(tool_name or ""), args) else {"action": "block",
                                                                              "message": BLOCK_MEMBER_TOOL}
            if turn.actor_id and not _is_operator(instance.root, turn.actor_id) and managing(instance.root):
                return {"action": "block", "message": BLOCK_NOT_OPERATOR}
            return None
        except Exception:
            logger.exception("ctx_discord_policy: pre_tool_call failed")
            return {"action": "block", "message": BLOCK_INTERNAL}

    return on_pre_tool_call


def make_transform_llm_output(instance: Instance):
    def on_transform_llm_output(*, response_text: str = "", platform: str = "", **_: Any) -> Optional[str]:
        try:
            turn = identity.current(platform)
            if not turn.is_discord or not instance.is_member_profile():
                return None
            clean = answer.member_answer(str(response_text or ""), turn.actor_id)
            return clean if clean and clean != response_text else None
        except Exception:
            logger.exception("ctx_discord_policy: transform_llm_output failed; the answer is replaced")
            return "(The answer could not be checked and was withheld.)"

    return on_transform_llm_output


def hook_names(instance: Instance) -> list[str]:
    names = ["pre_llm_call", "pre_tool_call", "transform_llm_output"]
    return names + (["pre_gateway_dispatch"] if instance.is_bot_profile else [])


def holds_stream(instance: Instance) -> bool:
    """Whether a member's answer must not stream: a profile the policy names for members, or one the plugin
    prepared for them (its Discord toolsets are the plugin's). Hermes then sends the answer once, after the
    filter (``hold_stream``); an operators' profile keeps its streaming."""
    if instance.is_bot_profile:
        return False
    if instance.is_member_profile():
        return True
    from .. import hermes_api
    from ..managed.desired import MEMBER_TOOLSETS

    config = hermes_api.read_yaml_cached(hermes_api.config_path(instance.home)) or {}
    toolsets = config.get("platform_toolsets") if isinstance(config.get("platform_toolsets"), dict) else {}
    return list(toolsets.get("discord") or ()) == list(MEMBER_TOOLSETS)


def register(ctx: Any, instance: Instance) -> None:
    ctx.register_hook("pre_llm_call", make_pre_llm_call(instance))
    ctx.register_hook("pre_tool_call", make_pre_tool_call(instance))
    ctx.register_hook("transform_llm_output", make_transform_llm_output(instance),
                      hold_stream=holds_stream(instance))
    if instance.is_bot_profile:
        ctx.register_hook("pre_gateway_dispatch", make_pre_gateway_dispatch(instance))
