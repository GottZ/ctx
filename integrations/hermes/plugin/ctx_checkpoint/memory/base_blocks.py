"""Base blocks: ctx blocks whose content joins an access group's prompt (design 02 §4.4).

The core fires the hook ``access_group_fields`` before a governed server's turn, in the serving
profile (its secrets are readable), once per session, group and digest of the group's fields and
prompt; it keeps answers (``None`` too) and asks again after a callback that raised or timed out.
The callback is an ``async def`` (the core awaits it on the gateway loop under
``plugins.hook_callback_timeout``); the blocking work runs on this module's own thread pool, in a
copy of the turn's context (its profile and secret scope), so a slow ctx server holds neither the loop
nor its default executor. Only whole answers: a transient failure or the end of the budget raises
``BaseBlocksUnavailable``, never a partial text. The callback takes every value from its arguments
and the serving profile's home, never from a provider instance (the active provider's hooks hang on
an instance that is never initialized).

Order of a call, each step before the next touches a secret or the network:

1. the group's ``ctx_checkpoint`` fields, their forms and, for a restricted group (``restricted``
   true, or not told), the rules of E1 (``access.parse_fields``) — pure, on the loop;
2. the profile's settings and the core's hook timeout, on the pool, within the shortest budget a
   profile can set; the call's budget is then ``base_timeout_s``, at most half the core's timeout;
3. the markers this group's session raises, raised and read back on disk (``access.markers_held``, the
   rule of the provider's ``initialize``; their lock waited for within the call's budget), before the
   render cache is asked: not on disk (a full disk, a busy lock, an unreadable ``ctx_state``) means no
   text and no request (``BaseBlocksUnavailable``); within ``MARKERS_HELD_S`` of a check that found
   them a call only reads them back, without their lock. Then the URL (a ``base_url`` field names an ``https``
   value), then the key, then the E7 inputs of the
   profile: the expectation the binding is judged by. The render cache key is that whole expectation
   (URL, key digest, fields, strictness, tenant, label, server, E7 inputs), so a cached text is only
   given to the expectation a proof passed for, and a hit costs no request;
4. on a miss, in the same pool task: the proof of the binding from raw ``whoami`` answers
   (``narrowing.whoami_raw``, ``narrowing.evaluate``: E2 to E5, E7), then one fetch per cache key
   (callers with the same key wait for it on the loop): ``get`` with the block ids through the read
   narrowing, E6 per block, then ``render``. A text lives ``base_cache_s``; a key's changed rights
   reach new sessions after that, those of a running session never (the core keeps its answer).
"""

from __future__ import annotations

import asyncio
import concurrent.futures
import contextvars
import hashlib
import itertools
import json
import logging
import threading
import time
from collections import OrderedDict
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass
from typing import Any

from . import access, narrowing
from . import checkpoint as _cp
from . import config as _config
from . import status as _status
from .client import REJECT_CODES, CtxApiError, CtxClient, redact_secret
from .config import env_secret, umbrella_section

logger = logging.getLogger(__name__)

# The heading the rendered text starts with (part of the deterministic form).
HEADING = "## Knowledge for this conversation (ctx)"
TRUNCATED_MARK = "…[truncated]"

# The core bounds an ``async def`` callback with ``plugins.hook_callback_timeout`` and, when it passes,
# skips the callback for 60 s in every session (hermes_cli/plugins_dispatch.py
# ``ainvoke_hook_callback``). The hook's own budget ends first: at most this share of the core's
# timeout, the rest is room for the loop to deliver the hook's own end before the core's.
CORE_TIMEOUT_SHARE = 0.5
# The core's reading of ``plugins.hook_callback_timeout`` (hermes_cli/plugins.py
# ``_resolve_hook_callback_timeout``): absent or not a number = 30 s, above 600 s = 600 s, 0 = no bound.
CORE_TIMEOUT_DEFAULT_S = 30.0
CORE_TIMEOUT_MAX_S = 600.0
# The settings are read before the call's budget is known; they get the shortest budget a profile
# can set (``base_timeout_s`` from 1 s).
SETTINGS_BUDGET_S = 1.0
# The pool size before any profile's ``base_workers`` was read (the settings stage runs on it); the pool
# then grows to the largest ``base_workers`` a serving profile set (default 32), so a profile that sets
# fewer gets fewer.
SETTINGS_WORKERS = 4
# A block's title and content (the bound keys already replaced over the whole text) pass the chain's
# redaction cut to ``max_chars`` plus this many characters, the longest named value its rules judge
# (``checkpoint.MAX_VALUE_CHARS``): a value that starts inside the text that is kept is judged whole.
REDACT_SLACK = _cp.MAX_VALUE_CHARS
# Entry codes of a multi-id get that are no answer about the block (try again later). Every other
# code of ctx's closed vocabulary, and the miss codes of the multi-id get (``not_found``, ``invalid_id``
# for a prefix under 8 characters, ``ambiguous_id`` for a prefix of several blocks; ctx
# go/internal/handler/get_ids.go), says the block cannot be had.
_TRANSIENT_ENTRY_CODES = frozenset({"rate_limit", "write_conflict", "internal", "timeout"})
_GONE_ENTRY_CODES = (frozenset(REJECT_CODES) | {"not_found", "invalid_id", "ambiguous_id"}) - _TRANSIENT_ENTRY_CODES
# How many distinct refusals are named in a WARNING per process (a misconfigured group is named once,
# not on every session).
_WARNED_MAX = 256


class BaseBlocksUnavailable(Exception):
    """A base block could not be fetched now (network, time, 429) or the budget ran out: the hook
    gives no partial text, the core keeps the group's prompt and asks again on a later turn."""


@dataclass(frozen=True)
class BaseBlock:
    """One fetched base block: its id, title, content and the ctx scope it lives in."""

    id: str
    title: str
    content: str
    scope: str


@dataclass(frozen=True)
class _Request:
    """What the hook was asked, its forms checked (steps 1 and 2 of the module text)."""

    platform: str
    scope_id: str
    group: str
    profile: str
    strict: bool
    fields: access.GroupFields
    restricted: bool | None = None  # the group's restriction as the core told it (None: not told)


@dataclass(frozen=True)
class _Expectation:
    """What a binding is judged by, read without network: the render cache key (the whole
    expectation), the URL and key, and the E7 inputs and label of a restricted group."""

    key: tuple[Any, ...]
    url: str
    api_key: str
    env_names: tuple[str, ...]
    toolsets: tuple[str, ...]
    label: str | None


@dataclass(frozen=True)
class _Plan:
    """A proven binding's fetch: the render cache key and what the fetch needs."""

    key: tuple[Any, ...]
    client: CtxClient
    ids: tuple[str, ...]
    read: tuple[str, ...]
    write: str
    max_chars: int
    redact: tuple[str, ...]
    cache_s: int
    cache_entries: int


# -- process state: the pool, the render cache and the fetches on their way ------------------------

_LOCK = threading.RLock()
_POOL: concurrent.futures.ThreadPoolExecutor | None = None
_POOL_SIZE = 0
# Render cache: full key -> (expiry on ``_now()``, text, the number of the fetch that read it); least
# recently used first.
_CACHE: OrderedDict[tuple[Any, ...], tuple[float, str, int]] = OrderedDict()
_CACHE_LIMIT = 0
# Fetches on their way: full key -> (future, the deadline of the call that started it, its number).
_INFLIGHT: dict[tuple[Any, ...], tuple[concurrent.futures.Future, float, int]] = {}
# Every fetch is numbered when it starts: a text is kept only while no fetch of its key that started
# later has kept its own or is on its way (a late fetch never replaces a newer text).
_FETCHES = itertools.count(1)
_WARNED: set[tuple[str, ...]] = set()
# The render cache's clock (a seam: the loop's own clock must stay the real one).
_now = time.monotonic
# The thread that records each group's base-block outcome for ``access status`` (display only, never on
# an answer's path), and how many outcomes may wait for it before more are dropped.
_REPORTS: concurrent.futures.ThreadPoolExecutor | None = None
_REPORTS_WAITING = 0
REPORTS_WAITING_MAX = 4096
# The state last handed to the reports thread per (platform, server, profile, group): a cache hit or a
# group without base blocks reports only when it differs (the hot paths stay one dict lookup).
_REPORTED: dict[tuple[str, str, str, str], str | None] = {}
REPORTED_MAX = 65_536
# A check that raised and found a home's markers on disk (``access.markers_held``) spares the next calls
# its lock and write this long, on the render cache's clock: they only read the markers back
# (``access.markers_on_disk``), so a lowering within it (``access reset-marker``, the file or
# ``ctx_state`` removed or unreadable) is seen by the next call, which then checks in full. The slots
# (home and the markers checked) are cleared whole when there are more than ``MARKERS_HELD_MAX``.
MARKERS_HELD_S = 5.0
MARKERS_HELD_MAX = 65_536
_MARKERS_HELD: dict[tuple[str, tuple[str, ...]], float] = {}


def _submit(workers: int, fn: Callable[..., Any], *args: Any) -> concurrent.futures.Future:
    """*fn* on the hook's own pool, in a copy of the caller's context (the turn's profile and secret
    scope are ContextVars). The pool grows to the largest ``base_workers`` a serving profile set;
    a replaced pool finishes what it holds."""
    global _POOL, _POOL_SIZE
    run = contextvars.copy_context().run
    with _LOCK:
        if _POOL is None or workers > _POOL_SIZE:
            old = _POOL
            _POOL_SIZE = max(int(workers), _POOL_SIZE, 1)
            _POOL = concurrent.futures.ThreadPoolExecutor(max_workers=_POOL_SIZE, thread_name_prefix="ctx-base-blocks")
            if old is not None:
                old.shutdown(wait=False)
        return _POOL.submit(run, fn, *args)


async def _wait(future: concurrent.futures.Future, timeout: float) -> Any:
    """The result of a pool *future* within *timeout*, without tying the future to this waiter: a
    waiter that gives up (its budget, a cancellation) cancels nothing another waiter waits for."""
    loop = asyncio.get_running_loop()
    mine: asyncio.Future[Any] = loop.create_future()

    def settle(done: concurrent.futures.Future) -> None:
        def deliver() -> None:
            if mine.done():
                return
            error = done.exception()
            if error is not None:
                mine.set_exception(error)
            else:
                mine.set_result(done.result())

        try:
            loop.call_soon_threadsafe(deliver)
        except RuntimeError:  # the waiter's loop closed meanwhile: nobody waits any more
            pass

    future.add_done_callback(settle)
    if timeout <= 0:
        raise BaseBlocksUnavailable("the budget of the base-block hook ran out")
    try:
        return await asyncio.wait_for(mine, timeout)
    except TimeoutError:
        raise BaseBlocksUnavailable("the budget of the base-block hook ran out") from None


def _cached(key: tuple[Any, ...]) -> str | None:
    with _LOCK:
        entry = _CACHE.get(key)
        if entry is None:
            return None
        if entry[0] <= _now():
            del _CACHE[key]
            return None
        _CACHE.move_to_end(key)
        return entry[1]


def _remember(plan: _Plan, text: str, number: int) -> bool:
    """Keep *text*, read by fetch *number*, for ``base_cache_s``, unless a fetch of the same key that
    started later kept its text or is on its way (False: superseded, nothing kept); the cache holds the
    largest ``base_cache_entries`` a serving profile set, least recently used out first."""
    global _CACHE_LIMIT
    with _LOCK:
        newer = _INFLIGHT.get(plan.key)
        kept = _CACHE.get(plan.key)
        if (newer is not None and newer[2] > number) or (kept is not None and kept[2] > number):
            return False
        _CACHE_LIMIT = max(_CACHE_LIMIT, plan.cache_entries)
        _CACHE[plan.key] = (_now() + plan.cache_s, text, number)
        _CACHE.move_to_end(plan.key)
        while len(_CACHE) > _CACHE_LIMIT:
            _CACHE.popitem(last=False)
        return True


def reset_state() -> None:
    """Drop the render cache, the markers checks, the joined in-flight fetches and the thread pools
    (tests)."""
    global _POOL, _POOL_SIZE, _CACHE_LIMIT, _REPORTS
    with _LOCK:
        pool, _POOL, _POOL_SIZE = _POOL, None, 0
        reports, _REPORTS = _REPORTS, None
        _REPORTED.clear()
        _MARKERS_HELD.clear()
        _CACHE.clear()
        _CACHE_LIMIT = 0
        _INFLIGHT.clear()
        _WARNED.clear()
    if pool is not None:
        pool.shutdown(wait=False)
    if reports is not None:
        reports.shutdown(wait=False)


def _report(request: _Request, outcome: Mapping[str, Any] | None, *, changed_only: bool = False) -> None:
    """Record *outcome* (``status.record_base_blocks``; ``None``: the group has no base blocks) for the
    request's group on the reports thread, in a copy of the caller's context (the serving profile's
    home). *changed_only*: only when the state differs from the one reported last in this process.
    Never blocks, never raises; an outcome is dropped while :data:`REPORTS_WAITING_MAX` others wait."""
    global _REPORTS, _REPORTS_WAITING
    run = contextvars.copy_context().run
    slot = (request.platform, request.scope_id, request.profile, request.group)
    state = None if outcome is None else str(outcome.get("state"))
    with _LOCK:
        if changed_only and slot in _REPORTED and _REPORTED[slot] == state:
            return
        if _REPORTS_WAITING >= REPORTS_WAITING_MAX:
            return
        if len(_REPORTED) >= REPORTED_MAX:
            _REPORTED.clear()
        _REPORTED[slot] = state
        if _REPORTS is None:
            _REPORTS = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix="ctx-base-status")
        _REPORTS_WAITING += 1
        reports = _REPORTS
    try:
        reports.submit(run, _write_report, request, None if outcome is None else dict(outcome))
    except RuntimeError:  # shut down meanwhile
        with _LOCK:
            _REPORTS_WAITING -= 1


def _write_report(request: _Request, outcome: dict[str, Any] | None) -> None:
    global _REPORTS_WAITING
    try:
        from hermes_constants import get_hermes_home

        home = str(get_hermes_home())
        _status.record_base_blocks(home, request.platform, request.scope_id, request.profile, request.group, outcome)
    except Exception:
        logger.debug("ctx_checkpoint: base-block outcome not recorded", exc_info=True)
    finally:
        with _LOCK:
            _REPORTS_WAITING -= 1


def _not_delivered(request: _Request, reason: str) -> None:
    _report(request, {"state": f"not delivered: {reason}"})


def _warn(key: tuple[str, ...], text: str, *args: Any) -> None:
    with _LOCK:
        if key in _WARNED:
            return
        if len(_WARNED) < _WARNED_MAX:
            _WARNED.add(key)
    logger.warning(text, *args)


# -- steps 1 and 2: forms, settings, budget ----------------------------------------------------------


def _request_of(
    platform: Any, scope_id: Any, group: Any, restricted: Any, profile: Any, fields: Any
) -> _Request | None:
    """Steps 1 and 2, pure: ``None`` without this plugin's fields, with ``enabled: false``, without
    base blocks or a key, or when a form (for a restricted group also E1) is broken."""
    own = fields.get(access.NAMESPACE) if isinstance(fields, Mapping) else None
    if not isinstance(own, Mapping) or own.get("enabled") is False or not own.get("base_blocks"):
        # No base blocks for this group (any more): an entry an earlier outcome left is removed.
        plain = _Request(str(platform or ""), str(scope_id or ""), str(group or ""), str(profile or ""), True, None)
        _report(plain, None, changed_only=True)
        return None
    context = access.AccessContext(
        platform=str(platform or ""),
        scope_id=str(scope_id or ""),
        group=str(group or ""),
        profile=str(profile) if profile else None,
        restricted=restricted if isinstance(restricted, bool) else None,
    )
    # The hook knows no profile-wide restriction: a group whose restriction is not told is restricted
    # (``restricted_profile=None``; the markers cannot change that answer, so no file is read here: the
    # markers' check is step 3, on the pool).
    strict = access.is_strict(context, restricted_profile=None, markers=access.Markers())
    parsed = access.parse_fields(own, scope_id=context.scope_id, strict=strict)
    shown = _Request(context.platform, context.scope_id, context.group, str(profile or ""), strict, None)
    if isinstance(parsed, access.FieldError):
        _not_delivered(shown, f"field {parsed.field}: {parsed.reason}")
        _warn(
            ("fields", context.platform, context.scope_id, context.group, parsed.field),
            "ctx_checkpoint: base blocks of access group %s (%s:%s) off: field %s: %s",
            context.group,
            context.platform,
            context.scope_id,
            parsed.field,
            parsed.reason,
        )
        return None
    if not parsed.enabled or not parsed.base_blocks:
        _report(shown, None, changed_only=True)
        return None
    if not parsed.key:
        _not_delivered(shown, "the group names no key (field key)")
        return None
    return _Request(
        context.platform, context.scope_id, context.group, str(profile or ""), strict, parsed, context.restricted
    )


def _core_hook_timeout() -> float:
    """``plugins.hook_callback_timeout`` of the serving profile as the core reads it; ``0`` means the
    core bounds no callback."""
    try:
        from hermes_cli.config import load_config_readonly

        plugins = (load_config_readonly() or {}).get("plugins")
        value = plugins.get("hook_callback_timeout") if isinstance(plugins, Mapping) else None
    except Exception:
        value = None
    if value is None:
        return CORE_TIMEOUT_DEFAULT_S
    try:
        timeout = float(value)
    except (TypeError, ValueError):
        return CORE_TIMEOUT_DEFAULT_S
    if timeout != timeout or timeout < 0:
        return CORE_TIMEOUT_DEFAULT_S
    return min(timeout, CORE_TIMEOUT_MAX_S)


def _settings() -> tuple[str, Mapping[str, Any], float]:
    """The serving profile's home, its settings and the core's hook timeout (on the pool)."""
    from hermes_constants import get_hermes_home

    home = str(get_hermes_home())
    return home, access.load_settings(home), _core_hook_timeout()


def _budget_s(settings: Mapping[str, Any], core_timeout: float) -> float:
    """The call's whole budget: ``base_timeout_s``, at most ``CORE_TIMEOUT_SHARE`` of the core's
    hook timeout when the core bounds callbacks."""
    own = float(settings["base_timeout_s"])
    return min(own, core_timeout * CORE_TIMEOUT_SHARE) if core_timeout > 0 else own


# -- step 3: URL, key, proof ------------------------------------------------------------------------------


def _secret(name: str) -> str:
    """A variable of the serving profile's ``.env`` (``""`` when it is not set). A read that fails
    (no secret scope bound for this turn) says nothing about the variable: ``BaseBlocksUnavailable``,
    so the core asks again instead of keeping a ``None`` for the session."""
    try:
        return env_secret(name)
    except Exception:
        raise BaseBlocksUnavailable("the serving profile's secrets cannot be read in this scope") from None


def _profile_base_url(home: str) -> str:
    """The profile's ctx URL when a group names none: the one resolution the group binding takes too
    (``config.profile_base_url``), from the serving profile's config.yaml as Hermes reads it now. A
    secret that cannot be read in this scope says nothing about the URL: ``BaseBlocksUnavailable``."""
    try:
        from hermes_cli.config import load_config_readonly

        config = load_config_readonly() or {}
    except Exception:
        config = {}
    config = config if isinstance(config, Mapping) else {}
    try:
        return _config.profile_base_url(home, umbrella_section(dict(config)), config.get("mcp_servers"))
    except Exception:
        raise BaseBlocksUnavailable("the serving profile's secrets cannot be read in this scope") from None


def _refused(error: CtxApiError) -> bool:
    """A failure that says this binding gets no text (a key or narrowing the server refuses, a lost
    narrowing), as against one to try again later (network, time, 429, 5xx: a 5xx is the server's
    failure whatever code it carries, ctx answers one with ``internal``)."""
    if error.status is not None and error.status >= 500:
        return False
    if error.code == "narrowing_lost" or error.status in (401, 403):
        return True
    return bool(error.code) and error.permanent


def _scope_list(value: Any) -> tuple[str, ...] | None:
    if not isinstance(value, list) or not all(isinstance(item, str) and item for item in value):
        return None
    return tuple(value)


def _left(deadline: float) -> float:
    left = deadline - time.monotonic()
    if left <= 0:
        raise BaseBlocksUnavailable("the budget of the base-block hook ran out")
    return left


def _markers_held(request: _Request, home: str, deadline: float) -> bool:
    """Step 3's markers on the pool: whether the markers this group's session raises are on disk in the
    serving profile's home (``access.markers_held`` with ``access.seen_markers``, as the provider's
    ``initialize`` decides it), raised now when they are not, their lock waited for at most until
    ``deadline``. Within :data:`MARKERS_HELD_S` of a check that found them, a call only reads them back
    (``access.markers_on_disk``); one that no longer finds them checks in full.

    The hook knows the group's restriction, not the profile's: ``restricted_seen`` only for a group the
    core told is restricted (``initialize`` gets that as a bool; a restriction not told never raises the
    marker that turns off every session without a group), ``governed_seen`` for every group. A session
    of an unrestricted group in a profile that also serves a restricted one needs ``restricted_seen`` in
    ``initialize``, not here."""
    known = request.restricted is True
    context = access.AccessContext(
        platform=request.platform,
        scope_id=request.scope_id,
        group=request.group,
        profile=request.profile or None,
        restricted=request.restricted,
    )
    needed = access.seen_markers({}, access.Decision("group", "base blocks", context=context, strict=known))
    slot = (home, tuple(sorted(name for name, wanted in needed.items() if wanted)))
    with _LOCK:
        reused = _MARKERS_HELD.get(slot, 0.0) > _now()
    if reused and access.markers_on_disk(home, needed):
        return True  # raised within the reuse and still on disk now: no lock, no write
    if not access.markers_held(home, needed, wait_s=_left(deadline)):
        return False
    with _LOCK:
        if len(_MARKERS_HELD) >= MARKERS_HELD_MAX:
            _MARKERS_HELD.clear()
        _MARKERS_HELD[slot] = _now() + MARKERS_HELD_S
    return True


def _expectation(request: _Request, home: str) -> _Expectation | None:
    """Step 3 on the pool, without network: the URL (a named one must be ``https``), only then the
    key, then the E7 inputs of a restricted group. ``None``: this binding gets no text."""
    fields = request.fields
    if fields.base_url:
        url = _secret(fields.base_url)
        if not access.valid_base_url(url):
            _warn(
                ("base_url", request.platform, request.scope_id, request.group),
                "ctx_checkpoint: base blocks of access group %s (%s:%s) off: %s is no https URL",
                request.group,
                request.platform,
                request.scope_id,
                fields.base_url,
            )
            _not_delivered(request, f"field base_url: {fields.base_url} holds no https URL")
            return None
    else:
        url = _profile_base_url(home)
    if not url:
        _not_delivered(request, "no ctx server URL (field base_url or the profile's)")
        return None
    key = _secret(fields.key)
    if not key:
        _not_delivered(request, f"field key: {fields.key} is empty in the profile's .env")
        return None
    env_names: tuple[str, ...] = ()
    toolsets: tuple[str, ...] = ()
    if request.strict:
        inputs = access.e7_inputs(home, request.platform)
        if inputs is None:  # the profile's .env or toolset list cannot be judged: E7 fails
            _warn(
                ("e7", request.platform, request.scope_id, request.group),
                "ctx_checkpoint: base blocks of access group %s (%s:%s) off: E7 (no readable toolset list"
                " or .env in the profile)",
                request.group,
                request.platform,
                request.scope_id,
            )
            _not_delivered(request, "E7: the profile's .env or its toolset list for the platform is unreadable")
            return None
        env_names, toolsets = inputs
    label = narrowing.expected_label(request.platform, request.scope_id, request.profile) if request.strict else None
    e7 = hashlib.sha256(json.dumps([env_names, toolsets]).encode("utf-8")).hexdigest()[:32]
    cache_key = (
        url.strip().rstrip("/"),
        narrowing.key_digest(key),
        fields.read,
        fields.write,
        fields.base_blocks,
        fields.base_rev,
        fields.base_max_chars,
        request.strict,
        fields.tenant,
        label,
        request.scope_id,
        e7,
    )
    return _Expectation(cache_key, url, key, env_names, toolsets, label)


def _report_write_limit(base_url: str, key: str, raw: Mapping[str, Any]) -> None:
    """The write limit a ``whoami`` answer of the group's key names, reported to the key's entry
    (``checkpoint.EntryState``) as the provider's proofs do: the checkpoints of this process that write
    with the key plan below it, also when the hook saw a lower limit after they were bound."""
    entry = _cp.entry_state(_cp.rest_entry_key(base_url, hashlib.sha256(key.encode("utf-8")).hexdigest()))
    entry.report_write_limit(raw.get("rate_limit_write"), narrowing.answered_at(raw))


def _prove(request: _Request, expected: _Expectation, settings: Mapping[str, Any], deadline: float) -> _Plan | None:
    """Step 4's proof on the pool: raw ``whoami`` answers judged against the expectation. ``None``: this
    binding gets no text; ``BaseBlocksUnavailable``: try again later."""
    fields = request.fields
    url, key = expected.url, expected.api_key
    verify = float(settings["verify_timeout_s"])
    try:
        plain = CtxClient(url, key, timeout=verify)
        raw_unnarrowed = None
        read = fields.read
        if request.strict or not read:
            raw_unnarrowed = narrowing.whoami_raw(plain, narrowed=False, budget_s=min(verify, _left(deadline)))
        if not read:
            # An unrestricted group without ``read`` reads the key's read set without its write scope.
            home_scope = raw_unnarrowed.get("home_scope") if isinstance(raw_unnarrowed, Mapping) else None
            known = _scope_list(raw_unnarrowed.get("read_scopes") if isinstance(raw_unnarrowed, Mapping) else None)
            own_write = fields.write or (home_scope if isinstance(home_scope, str) else "")
            read = tuple(scope for scope in (known or ()) if scope != own_write)
            if not read or len(read) > access.READ_MAX:
                _warn(
                    ("read", request.platform, request.scope_id, request.group),
                    "ctx_checkpoint: base blocks of access group %s (%s:%s) off: the key reads %d scopes"
                    " besides its write scope; set 'read' (1 to %d)",
                    request.group,
                    request.platform,
                    request.scope_id,
                    len(read),
                    access.READ_MAX,
                )
                _not_delivered(request, f"the key reads {len(read)} scopes besides its write scope; set field read")
                return None
        client = CtxClient(url, key, timeout=verify, narrowing=narrowing.Narrowing(read=read))
        raw_narrowed = narrowing.whoami_raw(client, narrowed=True, budget_s=min(verify, _left(deadline)))
        _report_write_limit(client.base_url, key, raw_narrowed)
    except CtxApiError as exc:
        if _refused(exc):
            _warn(
                ("proof", request.platform, request.scope_id, request.group, exc.code or str(exc.status)),
                "ctx_checkpoint: base blocks of access group %s (%s:%s) off: ctx refused the binding (%s)",
                request.group,
                request.platform,
                request.scope_id,
                _cp.redact_error_text(exc, (key,)),
            )
            cause = ", ".join(part for part in (exc.code, f"HTTP {exc.status}" if exc.status else "") if part)
            _not_delivered(request, f"ctx refused the binding ({cause or 'no code'})")
            return None
        raise BaseBlocksUnavailable("the binding could not be proven now") from None
    except ValueError:  # a URL CtxClient does not take (no http(s), no host)
        _not_delivered(request, "the ctx server URL is no http(s) URL with a host")
        return None
    expect = narrowing.Expect(
        narrowing=narrowing.Narrowing(read=read),
        strict=request.strict,
        tenant=fields.tenant or None,
        label=expected.label,
        env_names=expected.env_names,
        platform_toolsets=expected.toolsets,
        scope_id=request.scope_id,
        write=fields.write or None,
    )
    verdict = narrowing.evaluate(raw_narrowed, raw_unnarrowed, expect)
    if not verdict.ok:
        _warn(
            ("rules", request.platform, request.scope_id, request.group, *verdict.failed),
            "ctx_checkpoint: base blocks of access group %s (%s:%s) off: %s",
            request.group,
            request.platform,
            request.scope_id,
            "; ".join(f"{rule}: {verdict.detail.get(rule, '')}" for rule in verdict.failed),
        )
        _not_delivered(
            request, "; ".join(f"{rule}: expected {verdict.detail.get(rule, '')}" for rule in verdict.failed)
        )
        return None
    home_scope = raw_narrowed.get("home_scope")
    write = fields.write or (home_scope if isinstance(home_scope, str) else "")
    return _Plan(
        key=expected.key,
        client=client,
        ids=fields.base_blocks,
        read=read,
        write=write,
        max_chars=fields.base_max_chars,
        redact=(key,),
        cache_s=int(settings["base_cache_s"]),
        cache_entries=int(settings["base_cache_entries"]),
    )


# -- step 4: fetch, E6, render -------------------------------------------------------------------------------


def _fetch(plan: _Plan, deadline: float, request: _Request, number: int) -> str:
    """One fetch (*number*) of the plan's blocks through the read narrowing, E6 per block, the text
    rendered and kept in the render cache, its outcome recorded for the request's group; a fetch a later
    one superseded keeps and records nothing (its callers still get its text). A transient failure or
    an entry that is no answer raises: never a partial text."""
    try:
        entries = plan.client.get_blocks(plan.ids, timeout=_left(deadline))
    except CtxApiError as exc:
        raise BaseBlocksUnavailable(
            "the base blocks are refused" if _refused(exc) else "the base blocks could not be fetched now"
        ) from None
    blocks: list[BaseBlock] = []
    skipped: dict[str, str] = {}
    for asked, entry in zip(plan.ids, entries, strict=True):
        if "error" in entry:
            code = str(entry.get("code") or "")
            if code not in _GONE_ENTRY_CODES:
                raise BaseBlocksUnavailable(f"a base block could not be fetched now ({code or 'no code'})")
            skipped[asked] = code
            continue
        scope = entry.get("scope")
        # E6: a block of the group's read set, never of its write scope; a block without a scope of
        # the read set counts as outside it (the server's narrowing is not the only guard).
        if not isinstance(scope, str) or scope not in plan.read:
            skipped[asked] = "outside read"
            continue
        if scope == plan.write:
            skipped[asked] = "write scope (E6)"
            continue
        blocks.append(
            BaseBlock(
                id=str(entry.get("id") or asked),
                title=str(entry.get("title") or ""),
                content=str(entry.get("content") or ""),
                scope=scope,
            )
        )
    try:
        text = render(blocks, plan.max_chars, redact=plan.redact)
    except Exception:
        raise BaseBlocksUnavailable("the base blocks could not be redacted") from None
    if skipped:
        logger.info(
            "ctx_checkpoint: base blocks skipped: %s",
            ", ".join(f"{block_id} ({reason})" for block_id, reason in sorted(skipped.items())),
        )
    # A whole text that arrives after its waiter's budget is still kept: the next call is a hit.
    if not _remember(plan, text, number):
        return text
    if text:
        outcome = {"state": "delivered", "loaded": len(blocks), "skipped": skipped}
        _report(request, {**outcome, "cut": text.endswith(TRUNCATED_MARK)})
    else:
        _report(request, {"state": "not delivered: none of the base blocks could be had", "skipped": skipped})
    return text


def _done(key: tuple[Any, ...], future: concurrent.futures.Future) -> None:
    with _LOCK:
        entry = _INFLIGHT.get(key)
        if entry is not None and entry[0] is future:
            del _INFLIGHT[key]


def _answer(
    request: _Request, home: str, settings: Mapping[str, Any], deadline: float
) -> str | concurrent.futures.Future | None:
    """Steps 3 and 4 in one pool task, so a call that proved its binding fetches at once instead of
    queueing behind every other call's proof: ``None`` (no text for this binding), the text (cached
    or fetched now), or the future of the same key's fetch already on its way (the loop awaits it;
    a pool thread never waits for another). A fetch whose own deadline has passed is not joined:
    it can only end without a text, so this call fetches itself. Markers not on disk:
    ``BaseBlocksUnavailable`` before anything else."""
    if not _markers_held(request, home, deadline):
        raise BaseBlocksUnavailable(
            "the access-group markers could not be written to ctx_state (full disk, busy lock or unreadable ctx_state)"
        )
    expected = _expectation(request, home)
    if expected is None:
        return None
    hit = _cached(expected.key)
    if hit is not None:
        return hit
    plan = _prove(request, expected, settings, deadline)
    if plan is None:
        return None
    with _LOCK:
        hit = _cached(plan.key)
        if hit is not None:
            return hit
        entry = _INFLIGHT.get(plan.key)
        if entry is not None and entry[1] > time.monotonic():
            joined: concurrent.futures.Future | None = entry[0]
        else:
            joined = None
            own: concurrent.futures.Future = concurrent.futures.Future()
            number = next(_FETCHES)
            _INFLIGHT[plan.key] = (own, deadline, number)
    if joined is not None:
        return joined
    try:
        text = _fetch(plan, deadline, request, number)
    except BaseException as exc:
        own.set_exception(exc)
        raise
    else:
        own.set_result(text)
        return text
    finally:
        _done(plan.key, own)


async def on_access_group_fields(
    *,
    platform: str,
    scope_id: str,
    group: str,
    restricted: bool | None = None,
    profile: str,
    fields: Mapping[str, Mapping[str, Any]],
    session_key: str,
    user_id: str,
    **kwargs: Any,
) -> dict | None:
    """The hook callback: ``{"prompt": text}`` from the group's base blocks, or ``None``.
    ``restricted``: the group's (``None`` = unknown = restricted); ``fields``: every valid namespace
    of the group (this plugin reads ``fields["ctx_checkpoint"]``). The text depends on the group's
    fields and the blocks only, never on ``session_key`` or ``user_id``."""
    started = time.monotonic()
    request = _request_of(platform, scope_id, group, restricted, profile, fields)
    if request is None:
        return None
    try:
        home, settings, core_timeout = await _wait(_submit(SETTINGS_WORKERS, _settings), SETTINGS_BUDGET_S)
        workers = int(settings["base_workers"])
        deadline = started + _budget_s(settings, core_timeout)
        answer = await _wait(_submit(workers, _answer, request, home, settings, deadline), deadline - time.monotonic())
        if isinstance(answer, concurrent.futures.Future):
            answer = await _wait(answer, deadline - time.monotonic())
    except BaseBlocksUnavailable as exc:
        _report(request, {"state": f"unavailable: {exc}; the core asks again on a later turn"}, changed_only=True)
        raise
    if answer:  # a cache hit or another call's fetch of the same text: this group has it too
        _report(request, {"state": "delivered"}, changed_only=True)
    return {"prompt": answer} if answer else None


# -- rendering -------------------------------------------------------------------------------------------------


def _clean(text: str, limit: int, redact: Sequence[str]) -> str:
    """*text* as it may enter a prompt: every value of *redact* replaced over the whole text first
    (a cut can then leave no piece of one), cut to *limit* plus ``REDACT_SLACK``, a leading piece of
    a value at the cut masked, then the chain's redaction (host strict mode, the plugin's rules) over
    what is kept. A text the cut shortened ends with ``…[truncated]``, also when the redaction made
    it shorter than *limit*."""
    values = _cp.bound_secret_values(tuple(redact))
    for value in values:
        text = redact_secret(text, value)
    kept = text[: limit + REDACT_SLACK]
    for value in values:
        kept = _cp._mask_cut_secret(kept, value)
    cleaned = _cp.redact_text(kept, values)
    return cleaned + TRUNCATED_MARK if len(kept) < len(text) else cleaned


def render(blocks: Sequence[BaseBlock], max_chars: int, *, redact: Sequence[str] = ()) -> str:
    """The deterministic text of *blocks* (heading, then ``### <title>`` and content per block, in
    list order), every value of *redact* removed with the chain's redaction, filled up to
    *max_chars*: the block that overflows is cut with ``…[truncated]``, the rest dropped. No blocks:
    ``""``. The text depends on the blocks only (it enters the agent's signature)."""
    if not blocks:
        return ""
    text = HEADING
    for block in blocks:
        title = " ".join(_clean(block.title, max_chars, redact).split()) or block.id
        content = _clean(block.content, max_chars, redact).strip()
        piece = f"\n### {title}\n{content}" if content else f"\n### {title}"
        if len(text) + len(piece) <= max_chars:
            text += piece
            continue
        room = max_chars - len(text) - len(TRUNCATED_MARK)
        if room >= 0:
            text = text + piece[:room] + TRUNCATED_MARK
        else:  # the text so far fits, the mark does not: it takes the last characters
            text = text[: max_chars - len(TRUNCATED_MARK)] + TRUNCATED_MARK
        break
    return text


__all__ = [
    "HEADING",
    "TRUNCATED_MARK",
    "BaseBlock",
    "BaseBlocksUnavailable",
    "on_access_group_fields",
    "render",
    "reset_state",
]
