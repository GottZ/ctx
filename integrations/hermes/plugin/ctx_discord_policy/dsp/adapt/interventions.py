"""Security interventions A3–A7: bind the Discord adapter class and the gateway runner.

Order of events in a gateway process:
1. ``register()`` (every profile instance): hooks (A8), CLI, and the platform-handler factory below. If
   ``gateway.run`` is already imported, the runner wrappers (A7) are installed right away; ``register()``
   never imports it (plugin discovery can run inside that module's import).
2. The Discord adapter connects; after ``ready`` Hermes calls the factory in the scope of the profile that
   runs the bot: A3 binds ``type(adapter)`` (A5 admission, A6 handler), A7 is installed if still missing,
   the bot is bound to its owner home, the layers' bind steps run (``bootstrap.BIND_STEPS``: comfort
   interventions, profile and model per server, reaction wakeup, hydration probe, the interface), and the
   status file is written there.
Until step 2 has completed for an adapter, every message of that adapter keeps stock behaviour.

Every wrapper wraps the *current* attribute (MRO included), passes ``*args, **kwargs`` through, and is
marked so a reconnect or a second profile instance never wraps twice.
"""

from __future__ import annotations

import dataclasses
import logging
import sys
import time
from typing import Any

from .. import RUNTIME_API, config, hermes
from ..delivery import public
from ..delivery import reactions as delivery_reactions
from ..ingress import admission, classify, hydrate
from ..policy import authority, hooks
from ..policy.routes import AMBIENT, OPERATOR, snowflake
from ..runtime import RUNTIME
from .probes import probe_callable
from .status import SECURITY, Outcome, Result
from .strategies import run_intervention, wrap_attr

logger = logging.getLogger("ctx_discord_policy")


# ── A5 / A6: Discord adapter class ───────────────────────────────────────────────────────────────


def _reply_type(adapter: Any) -> Any:
    module = sys.modules.get(type(adapter).__module__)
    discord_module = getattr(module, "discord", None)
    if discord_module is None:
        try:
            import discord as discord_module  # noqa: PLC0415 - in-process Hermes ships discord.py
        except ImportError:
            return "reply"
    return discord_module.MessageType.reply


class WidenedAllowlist(set):
    """The allowlist A5 puts on the adapter for one admission call: Hermes' set plus one author.

    Hermes may change its list in place while this one is on the adapter: a pairing revoke (``gateway.pairing``)
    runs ``intersection_update`` on whatever set the adapter holds, from another thread. Every removal made
    through this set's methods and operators is made to Hermes' set too, so it survives when A5 puts Hermes'
    set back, also when it lands after that. Additions are never carried over: Hermes makes none in place, and
    one carried over could put the author into Hermes' list (a lost addition fails closed). Copies (also
    ``copy``, ``pickle``) and set operations return plain sets."""

    __slots__ = ("_base",)

    def __init__(self, base: set, author: str) -> None:
        set.__init__(self, base)
        set.add(self, author)
        self._base = base

    def __reduce__(self) -> Any:
        return (set, (list(self),))


def _carried(name: str) -> Any:
    method = getattr(set, name)

    def carried(self: WidenedAllowlist, *args: Any) -> Any:
        before = set(self)
        result = method(self, *args)
        self._base.difference_update(before - set(self))
        return result

    carried.__name__ = carried.__qualname__ = name
    return carried


for _name in ("add", "discard", "remove", "pop", "clear", "update", "difference_update", "intersection_update",
              "symmetric_difference_update", "__ior__", "__iand__", "__isub__", "__ixor__"):
    setattr(WidenedAllowlist, _name, _carried(_name))
del _name


def _make_admission(original: Any) -> Any:
    def policy_admission(self: Any, message: Any, *args: Any, **kwargs: Any) -> Any:
        decision = admission.decide(self, message)
        if decision is None:
            return original(self, message, *args, **kwargs)
        if decision.excluded:
            return (False, False)  # "never respond in": nobody, not even through stock
        if not decision.addressed:
            return original(self, message, *args, **kwargs)  # stock alone decides; A6 still routes
        allowed = getattr(self, "_allowed_user_ids", None)
        if not isinstance(allowed, set):
            RUNTIME.status.record(Result("A5", SECURITY, Outcome.OFF,
                                         "adapter._allowed_user_ids is no longer a set", "runtime check"))
            return original(self, message, *args, **kwargs)
        widened = decision.author_id not in allowed
        # Only the adapter's attribute changes, for this synchronous call: holders of Hermes' own set (approval
        # views, the voice receiver) never see the author. Hermes may change its list meanwhile: by assigning a
        # new set (0.23.2+: config.yaml changed, re-read inside this call), or in place (a pairing revoke from
        # another thread; WidenedAllowlist carries the removal over to Hermes' set).
        ours = WidenedAllowlist(allowed, decision.author_id)
        self._allowed_user_ids = ours
        try:
            result = original(self, admission.admission_view(message), *args, **kwargs)
        finally:
            # A set Hermes assigned stays: it is built from the edited file, never held the author, and putting
            # ours or the old one back would undo the edit. Only our own set is taken back.
            if getattr(self, "_allowed_user_ids", None) is ours:
                self._allowed_user_ids = allowed
        if not (isinstance(result, tuple) and len(result) == 2 and all(isinstance(v, bool) for v in result)):
            RUNTIME.status.record(Result("A5", SECURITY, Outcome.OFF,
                                         f"admission returned {type(result).__name__}, not (bool, bool)",
                                         "runtime type check"))
            return (False, False)
        if widened:
            # Stock reports role authorization for every admitted human once roles are configured; for an
            # author we let in, it must never travel on (it would authorize an unrouted turn by roles).
            RUNTIME.widened.put(_widened_key(self, message), time.time())
            return (result[0], False)
        return result

    return policy_admission


def _widened_key(adapter: Any, message: Any) -> tuple[str, str, str]:
    """Per bot, message AND author: a reaction wakeup reuses the reacted-to message's id with the reactor as
    author, and two bots of one gateway may both admit one message."""
    binding = RUNTIME.bots.for_adapter(adapter)
    return (binding.bot_id if binding is not None else "", str(getattr(message, "id", "") or ""),
            str(getattr(getattr(message, "author", None), "id", "") or ""))


def _hydrates(route: Any, decision: Any) -> bool:
    """Which turns get hydration. Members' turns when addressed or ambient: hydration then applies the audience
    rule (only what everyone who sees the answer may read). Operator turns skip that rule (the operator's own
    decision), so they are hydrated only when the operator addresses the bot, never from ambient chatter or an
    unaddressed message that stock may answer in public. Unaddressed messages are not hydrated at all (no
    reads for messages the bot may ignore)."""
    if not decision.addressed:
        return False
    return not (route.is_operator and route.mode == AMBIENT)


async def _hydrated(adapter: Any, message: Any, route: Any, decision: Any) -> Any:
    """A6 hydration (K7): what the message points at, read with its author's rights (see :func:`_hydrates`).
    Never raises; ``None`` = nothing to add."""
    if not _hydrates(route, decision):
        return None
    try:
        result = await hydrate.hydrate(adapter, message, route, decision.guild_config)
    except Exception:  # hydrate() never raises; a broken seam must not cost the turn
        logger.warning("ctx_discord_policy: hydration failed; the turn runs without it", exc_info=True)
        return None
    return result if (result.text or result.attachments) else None


def _make_handle(original: Any) -> Any:
    async def policy_handle(self: Any, message: Any, *args: Any, **kwargs: Any) -> Any:
        message_id = str(getattr(message, "id", "") or "")
        widened_key = _widened_key(self, message)
        decision = admission.decide(self, message)
        if decision is not None and decision.excluded:
            return False
        if decision is not None and decision.reply_unverified \
                and not await classify.verify_reply_to_self(self, message):
            # Not a reply to the bot after all: unaddressed. Routed all the same (stock decides whether
            # the bot reacts, the lane still applies), unless only the widened allowlist let it in.
            decision.addressed = False
            if widened_key in RUNTIME.widened:
                decision = None
        if decision is not None and not message_id:
            if decision.lane != OPERATOR:
                return False            # nothing to key a member's route on: no turn, never an unrouted one
            decision = None
        if decision is None or not message_id:
            if message_id and widened_key in RUNTIME.widened:
                # Admitted only because the policy widened the allowlist: never hand it on unrouted.
                RUNTIME.widened.pop(widened_key)
                return False
            return await original(self, message, *args, **kwargs)
        RUNTIME.widened.pop(widened_key)
        route = decision.route(message_id)
        history = route.is_operator or (route.lanes.channel_history and hydrate.history_readable(
            self, message, route, decision.guild_config))
        if not route.is_operator and not history and route.lanes.channel_history:
            route.lanes = dataclasses.replace(route.lanes, channel_history=False)   # H1-H: frozen closed
        RUNTIME.message_routes.put(route.key, route)
        hydrated = await _hydrated(self, message, route, decision)
        self_user = getattr(getattr(self, "_client", None), "user", None)
        routed = admission.routed_message(
            message, route, self_user=self_user, message_type=_reply_type(self), addressed=decision.addressed,
            isolate_thread=decision.in_thread and not route.is_operator,
            content=hydrated.apply(getattr(message, "content", "") or "") if hydrated is not None else None,
            attachments=(hydrated.merged_attachments(getattr(message, "attachments", None) or ())
                         if hydrated is not None and hydrated.attachments else None))
        # Hermes' own history backfill (recent channel messages prepended to the turn) follows the members'
        # history lane: closed where the author or the channel's audience may not read the history (A13).
        token = RUNTIME.backfill_closed.set(not history)
        try:
            return await original(self, routed, *args, **kwargs)
        finally:
            RUNTIME.backfill_closed.reset(token)

    return policy_handle


def _in_guild(event: Any) -> bool:
    return bool(getattr(getattr(event, "source", None), "guild_id", None))


def _expect_no_reply_when_ambient(adapter: Any, event: Any) -> None:
    """Tell Hermes that a turn in ambient mode expects no reply (``MessageEvent.reply_expected = False``).

    In ambient mode the bot reads along and the prompt lets the model answer ``NO_REPLY``
    (``prompts.assemble.SILENCE_RULE``). Hermes keeps such an answer silent only for an event that says no
    reply is expected; its Discord adapter leaves the field unset, and Hermes then posts its notice ("The
    model returned only a silence marker for a message that needed a reply") into the channel instead. Only
    an unset field is written, only on a Hermes whose event has the field, and only for a route in ambient
    mode: an addressed message that ends in a bare marker keeps Hermes' notice."""
    if getattr(event, "reply_expected", True) is not None:
        return                                       # no such field on this Hermes, or already decided
    binding = RUNTIME.bots.for_adapter(adapter)
    if binding is None:
        return
    candidate = authority.candidate_for_event(event, bot_id=binding.bot_id)
    if candidate is not None and candidate.mode == AMBIENT:
        event.reply_expected = False


def _make_event_gate(original: Any) -> Any:
    async def policy_event(self: Any, event: Any, *args: Any, **kwargs: Any) -> Any:
        try:
            refusal = authority.event_refusal(self, event)
        except Exception:
            logger.exception("ctx_discord_policy: event check failed")
            refusal = "the policy check failed" if _in_guild(event) else None
        if refusal is not None:
            source = getattr(event, "source", None)
            logger.warning("ctx_discord_policy: dropped an event of message %s in channel %s before Hermes saw "
                           "it: %s", getattr(source, "message_id", None) or getattr(event, "message_id", None),
                           getattr(source, "chat_id", None), refusal)
            return None
        try:
            _expect_no_reply_when_ambient(self, event)
        except Exception:
            # Comfort only: without the mark Hermes answers a bare NO_REPLY with its notice, as before.
            logger.exception("ctx_discord_policy: could not mark an ambient turn as expecting no reply")
        return await original(self, event, *args, **kwargs)

    return policy_event


def install_event_gate(cls: Any) -> Result:
    """A10: every event the adapter hands to Hermes' pipeline passes :func:`authority.event_refusal` first."""
    probe = probe_callable(cls, "handle_message", is_async=True, positional=["event"])
    where = f"{cls.__module__}.{cls.__qualname__}"
    if not probe:
        return Result("A10", SECURITY, Outcome.OFF, probe.reason, probe.evidence or where)
    wrap_attr(cls, "handle_message", _make_event_gate, "A10", RUNTIME_API)
    return Result("A10", SECURITY, Outcome.WRAPPED,
                  "events of members' routes are checked before Hermes' pipeline (commands, busy sessions)",
                  probe.evidence or where)


def _make_backfill(original: Any) -> Any:
    def policy_backfill(self: Any, *args: Any, **kwargs: Any) -> Any:
        if RUNTIME.backfill_closed.get():
            return False
        return original(self, *args, **kwargs)

    return policy_backfill


def install_backfill_gate(cls: Any) -> Result:
    """A13: Hermes' history backfill (``_discord_history_backfill``) is off while it builds the event of a member's
    message whose channel history the author or the channel's audience may not read. A Hermes without the
    backfill needs no gate; one whose backfill does not match keeps members closed (off)."""
    where = f"{cls.__module__}.{cls.__qualname__}"
    if getattr(cls, "_discord_history_backfill", None) is None:
        return Result("A13", SECURITY, Outcome.OK, "this Hermes has no Discord history backfill", where)
    probe = probe_callable(cls, "_discord_history_backfill", is_async=False, positional=[])
    if not probe:
        return Result("A13", SECURITY, Outcome.OFF, probe.reason, probe.evidence or where)
    wrap_attr(cls, "_discord_history_backfill", _make_backfill, "A13", RUNTIME_API)
    return Result("A13", SECURITY, Outcome.WRAPPED,
                  "Hermes' history backfill follows the members' history rule", probe.evidence or where)


def install_upload_guard(cls: Any) -> Result:
    """A11: every file sender of the adapter class refuses host files for public routes (dsp.delivery.public).
    A sender this Hermes does not have needs no guard; one that exists but does not match is a reason to keep
    members closed (off)."""
    guarded, absent = [], []
    for name, parameter in public.SENDERS:
        if getattr(cls, name, None) is None:
            absent.append(name)
            continue
        positional = ["chat_id", parameter]
        probe = probe_callable(cls, name, is_async=True, positional=positional)
        if not probe:
            return Result(public.INTERVENTION, SECURITY, Outcome.OFF, f"{name}: {probe.reason}", probe.evidence)
        wrap_attr(cls, name, public.make_guard(name, parameter), public.INTERVENTION, RUNTIME_API)
        guarded.append(name)
    if not guarded:
        return Result(public.INTERVENTION, SECURITY, Outcome.OK, "the adapter class has no file sender",
                      f"{cls.__module__}.{cls.__qualname__}")
    for name in public.EVENT_DELIVERY:
        # Hermes delivers a turn's extracted files here, after the runner returned: the event names the route.
        probe = probe_callable(cls, name, is_async=True, positional=["event"])
        if not probe:
            return Result(public.INTERVENTION, SECURITY, Outcome.OFF, f"{name}: {probe.reason}", probe.evidence)
        wrap_attr(cls, name, public.make_event_delivery, public.INTERVENTION, RUNTIME_API)
    reason = "uploads of members' turns limited to Hermes' trusted media roots: " + ", ".join(guarded)
    if absent:
        reason += f" ({', '.join(absent)} absent)"
    return Result(public.INTERVENTION, SECURITY, Outcome.WRAPPED, reason, f"{cls.__module__}.{cls.__qualname__}")


def bind_adapter_class(cls: Any) -> bool:
    """A3 + A5 + A6 (+ A11) for one adapter class. Returns True when A5 and A6 are in place."""
    a5 = probe_callable(cls, "_discord_message_admission", is_async=False, positional=["message"],
                        keyword_only=["claim"])
    a6 = probe_callable(cls, "_handle_message", is_async=True, positional=["message", "role_authorized"],
                        keyword_only=["recovered"])
    where = f"{cls.__module__}.{cls.__qualname__}"
    RUNTIME.status.record(Result("A3", SECURITY, Outcome.OK, f"adapter class {where}", "platform handler factory"))
    run_intervention(RUNTIME.status, public.INTERVENTION, SECURITY, lambda: install_upload_guard(cls))
    run_intervention(RUNTIME.status, "A10", SECURITY, lambda: install_event_gate(cls))
    run_intervention(RUNTIME.status, "A13", SECURITY, lambda: install_backfill_gate(cls))
    if not a5:
        RUNTIME.status.record(Result("A5", SECURITY, Outcome.OFF, a5.reason, a5.evidence))
    if not a6:
        RUNTIME.status.record(Result("A6", SECURITY, Outcome.OFF, a6.reason, a6.evidence))
    if not (a5 and a6):
        return False
    wrap_attr(cls, "_discord_message_admission", _make_admission, "A5", RUNTIME_API)
    wrap_attr(cls, "_handle_message", _make_handle, "A6", RUNTIME_API)
    RUNTIME.status.record(Result("A5", SECURITY, Outcome.WRAPPED, a5.reason, a5.evidence))
    RUNTIME.status.record(Result("A6", SECURITY, Outcome.WRAPPED, a6.reason, a6.evidence))
    return True


# ── A7 / A4: gateway runner ──────────────────────────────────────────────────────────────────────


def _make_runner_handle(original: Any) -> Any:
    async def policy_runner_handle(self: Any, event: Any, *args: Any, **kwargs: Any) -> Any:
        candidate = authority.candidate_for_event(event, self)
        route = None
        if candidate is not None:
            route = authority.route_for_event(event, self)
            target = authority.event_target_key(self, event) if route is not None else None
            refusal = authority.refusal(self, event, route, target)
            if refusal is not None:
                # A message the policy admitted must never run without its lane: revoke the route (no later
                # authorization check can find it) and drop the event instead of handing it on unrouted.
                authority.revoke(candidate)
                delivery_reactions.mark_dropped(event)
                logger.warning("ctx_discord_policy: dropped message %s in channel %s: %s",
                               candidate.message_id, candidate.channel_id, refusal)
                return None
        else:
            # No route: Hermes' own rules would run it. In a server the policy knows that is for operators only
            # (a route evicted under load, a native slash command, a queued turn Hermes does not authorize
            # again): anyone else's event is dropped here.
            refusal = authority.unrouted_refusal(authority.bindings_for(self, getattr(event, "source", None)),
                                                 event)
            if refusal is not None:
                delivery_reactions.mark_dropped(event)
                source = getattr(event, "source", None)
                logger.warning("ctx_discord_policy: dropped an unrouted event in channel %s: %s",
                               getattr(source, "chat_id", None), refusal)
                return None
        # Always set (also to None): a drain task created inside another message's context must never
        # run this event under that message's route.
        token = RUNTIME.route.set(route)
        try:
            result = await original(self, event, *args, **kwargs)
        finally:
            RUNTIME.route.reset(token)
        if route is not None and not route.is_operator:
            # The answer Hermes extracts attachments from after this returns (normal send, durable queue):
            # a member's turn names no host file and pings nobody (H1-A, dsp.delivery.public).
            result = public.reply_result(result, route)
        return result

    return policy_runner_handle


def _make_runner_authorized(original: Any) -> Any:
    def policy_runner_authorized(self: Any, source: Any, *args: Any, **kwargs: Any) -> Any:
        if authority.authorizes(source, self):
            return True
        return original(self, source, *args, **kwargs)

    return policy_runner_authorized


def install_runner() -> bool:
    """A7 (and the A4 resolver probe) on ``gateway.run.GatewayRunner``, only if that module is loaded."""
    module = sys.modules.get("gateway.run")
    runner = getattr(module, "GatewayRunner", None)
    if runner is None:
        return False
    handle = probe_callable(runner, "_handle_message", is_async=True, positional=["event"])
    authorized = probe_callable(runner, "_is_user_authorized", is_async=False, positional=["source"],
                                keyword_only=["allow_adapter_delegation"])
    resolver = probe_callable(runner, "_resolve_profile_home_for_source", is_async=False, positional=["source"])
    RUNTIME.status.record(Result("A4", SECURITY, Outcome.OK if resolver else Outcome.OFF, resolver.reason,
                                 resolver.evidence))
    if not (handle and authorized and resolver):
        reason = "; ".join(r.reason for r in (handle, authorized, resolver) if not r)
        RUNTIME.status.record(Result("A7", SECURITY, Outcome.OFF, reason, "GatewayRunner probes"))
        return False
    wrap_attr(runner, "_handle_message", _make_runner_handle, "A7", RUNTIME_API)
    wrap_attr(runner, "_is_user_authorized", _make_runner_authorized, "A7", RUNTIME_API)
    RUNTIME.status.record(Result("A7", SECURITY, Outcome.WRAPPED,
                                 f"{handle.reason}; {authorized.reason}", "GatewayRunner"))
    return True


# ── the official entry: platform-handler factory ─────────────────────────────────────────────────


def bot_id_of(native: Any, adapter: Any) -> str:
    for holder in (native, getattr(adapter, "_client", None)):
        if holder is None:
            continue
        for value in (getattr(holder, "application_id", None), getattr(getattr(holder, "user", None), "id", None)):
            ident = snowflake(value)
            if ident:
                return ident
    return ""


def note_allow_bots(adapter: Any, binding: Any) -> Result:
    """A12: Hermes' own ``allow_bots`` for this bot, and what the policy makes of it in the servers it knows
    (closed unless ``settings.bot_messages: member``). A check, never a degradation: the policy closes."""
    try:
        getter = getattr(adapter, "_get_allow_bots", None)
        mode = str(getter()) if callable(getter) else ""
    except Exception:
        mode = ""
    members = config.bot_messages_as_members(binding.owner_home)
    if mode == "none":
        reason = "Hermes lets no other bot wake this bot (allow_bots: none)"
    else:
        what = "are answered like members' messages, without tools (bot_messages: member)" if members \
            else "get no turn (bot_messages: closed)"
        known = f"Hermes' allow_bots is {mode}" if mode else "Hermes' allow_bots cannot be read"
        reason = (f"{known}: in servers where the policy is active or paused, messages of other bots and "
                  f"webhooks {what}")
    return Result("A12", SECURITY, Outcome.OK, reason, "adapter._get_allow_bots")


def discord_platform_handler(native: Any, adapter: Any) -> None:
    """Called by Hermes for a connected Discord adapter (after ``ready``), in its owner's profile scope."""
    from .. import bootstrap  # late: bootstrap imports this module

    bind_adapter_class(type(adapter))
    install_runner()  # idempotent per class; also covers a runner class that differs from register() time
    bot_id = bot_id_of(native, adapter)
    if not bot_id:
        RUNTIME.status.record(Result("A3", SECURITY, Outcome.OFF, "connected adapter has no application id",
                                     "platform handler factory"))
        return
    binding = RUNTIME.bots.bind(adapter, bot_id, hermes.current_home())
    logger.info("ctx_discord_policy: bot %s bound; state in %s", bot_id, binding.store.path)
    run_intervention(RUNTIME.status, "A12", SECURITY, lambda: note_allow_bots(adapter, binding))
    bootstrap.bind_bot(native, adapter, binding)  # the layers' bind steps, then the status file
