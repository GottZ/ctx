"""Take a server's members out of Hermes' Discord allowlist when its member profile loses the second line.

A member profile without its ``config.yaml`` (missing or unreadable) runs members' turns with the platform's
default tools, and without the plugin's copy there (not installed, or not in ``plugins.enabled``) nothing of the
plugin checks those turns (``README``: what holds only while the plugin is loaded). The default profile's copy
then takes the server's own entries out of the admission lists (its member role from ``discord.allowed_roles``, its
conversation channels from ``discord.free_response_channels`` and ``discord.shared_session_channels``, only what
the ledger says the plugin added), records the server under ``withdrawn`` in the ledger, tells the operators in one
direct message per check, and the next apply lets the members in again once the profile passes its check.

Narrow on purpose: only a lost second line withdraws (:func:`lost_second_line`); any other finding of the check
is the copy in the member profile's business. Nothing happens before an apply of the running plugin version has
completed (``ledger.armed``), while the setting ``withdraw_on_lost_second_line`` is off, under
``plugins.isolation: host`` (no platform handler: no listener, no timer), in a package-managed Hermes (nothing is
written there; the report says so), or for a server :func:`skip` names.

Who asks for a check: the bot profile's timer (:func:`start`, every :data:`INTERVAL` seconds, in its own thread,
started by the platform handler when the bot connects), and :func:`nudge` (the platform handler when the bot
connects, the listener on a non-operator's message in a configured server), which wakes that timer at most once per
interval. The member profiles' files are looked at without the configuration lock; only when one has lost the
second line is the lock taken and everything read again before the one write.
"""

from __future__ import annotations

import contextlib
import copy
import logging
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Optional

logger = logging.getLogger("ctx_discord_policy")

SETTING = "withdraw_on_lost_second_line"   # plugins.entries.ctx_discord_policy.settings; default DEFAULT
DEFAULT = True
INTERVAL = 30.0                            # seconds between two checks of the bot profile's timer
NOTICE_SERVERS = 20                        # servers named in one direct message (Discord cuts a message at 2000)
STOP_WAIT = 5.0                            # seconds :func:`stop` waits for a check in progress


@dataclass(frozen=True)
class Withdrawal:
    """One server taken out: its member profile, why (:func:`lost_second_line`), and the entries removed."""
    guild_id: str
    profile: str
    reason: str
    roles: tuple[str, ...] = ()
    channels: tuple[str, ...] = ()


@dataclass
class WithdrawReport:
    withdrawn: list[Withdrawal] = field(default_factory=list)
    skipped: dict[str, str] = field(default_factory=dict)    # server -> why it was left as it is
    armed: bool = False                                        # an apply of the running version has completed
    written: bool = False                                      # the default profile's config.yaml was written


def skip(guild_id: str, root: Optional[Path] = None) -> bool:
    """Whether the plugin leaves ``guild_id`` to the running gateway: True only for a server the **running**
    gateway governs itself (never decided from the ledger). For now: no server."""
    return False


def _base(root: Optional[Path]) -> Path:
    from .. import hermes_api

    return Path(root) if root is not None else hermes_api.default_root()


def lost_second_line(profile: str, root: Optional[Path] = None) -> Optional[str]:
    """Why member profile ``profile`` has lost the second line, or None: its ``config.yaml`` is missing or cannot be
    read, or ``restricted.second_line_problems`` names something (the plugin not installed in its home, or not in
    its ``plugins.enabled``). Any other finding of the member-profile check is None here."""
    from .. import hermes_api
    from . import restricted

    base = _base(root)
    if not hermes_api.valid_profile_name(profile):
        return f"{profile!r} is no profile name Hermes accepts"
    home = hermes_api.profile_home(profile, base)
    try:
        if not hermes_api.config_path(home).is_file():
            return "its config.yaml is missing"
        doc = hermes_api.read_config_raw(home)
    except (OSError, hermes_api.ConfigNotWritable) as exc:
        return f"its config.yaml cannot be read ({exc})"
    problems = restricted.second_line_problems(home, hermes_api.to_plain(doc))
    return "; ".join(problems) if problems else None


@dataclass(frozen=True)
class _Server:
    profiles: frozenset[str]          # the member profiles the policy store names for it
    roles: frozenset[str]             # its member role(s)
    channels: frozenset[str]          # its conversation channels


def _servers(base: Path) -> dict[str, _Server]:
    """Every server the policy store knows, of every bot, in any state: its member profile (its own, else the bot's
    general one), member role and conversation channels. Empty when the store cannot be read faithfully."""
    from .. import manage
    from ..store.file import MISSING, OK
    from ..store.schema import GENERAL_PROFILE_KEY

    snapshot = manage.store(base).read()
    if snapshot.state not in (OK, MISSING):
        return {}
    out: dict[str, _Server] = {}
    for bot in (snapshot.data.get("bots") or {}).values():
        general = bot.get(GENERAL_PROFILE_KEY)
        for guild_id, guild in (bot.get("guilds") or {}).items():
            profile = (guild.get("profiles") or {}).get("members") or general
            role = (guild.get("admission") or {}).get("member_role")
            channels = (guild.get("conversation") or {}).get("ambient_channels") or ()
            have = out.get(str(guild_id), _Server(frozenset(), frozenset(), frozenset()))
            out[str(guild_id)] = _Server(have.profiles | ({str(profile)} if profile else set()),
                                         have.roles | ({str(role)} if role else set()),
                                         have.channels | {str(c) for c in channels})
    return out


def _lost(base: Path, led: dict, report: WithdrawReport) -> list[tuple[str, str, str, _Server]]:
    """``(server, member profile, why, store record)`` of every server whose members Hermes' configuration may let
    in (``ledger.let_in``) and one of whose member profiles has lost the second line: the one the policy store names
    and the ones the running gateway still routes its members to (its members' route, or the catch-all route where
    the server has none of its own). Fills ``report.armed`` and ``report.skipped``."""
    from .. import __version__, capabilities
    from . import ledger
    from .desired import members_route_name, route_name
    from .liveness import gateway_start, routed_profiles

    report.armed = ledger.armed(led, __version__)
    guilds = sorted(ledger.let_in(led))
    if not report.armed or not guilds:
        return []
    servers = _servers(base)
    start = gateway_start(base)
    follows = capabilities.probe().routes_follow_config
    own = set(led.get("routes") or {})
    seen: dict[str, Optional[str]] = {}
    out = []
    for guild_id in guilds:
        server = servers.get(guild_id, _Server(frozenset(), frozenset(), frozenset()))
        names = {members_route_name(guild_id)}
        if members_route_name(guild_id) not in own:
            names.add(route_name("catch-all"))
        profiles = set(server.profiles) | routed_profiles(led, start, routes=names, follows_config=follows)
        profiles.discard("default")
        hits = []
        for profile in sorted(profiles):
            if profile not in seen:
                seen[profile] = lost_second_line(profile, base)
            if seen[profile]:
                hits.append((profile, seen[profile]))
        if not hits:
            continue
        if skip(guild_id, base):
            report.skipped[guild_id] = "the running gateway governs this server itself"
            continue
        out.append((guild_id, hits[0][0], hits[0][1], server))
    return out


def _enabled(base: Path) -> bool:
    from .. import config

    return bool(config.setting(base, SETTING))


def run(root: Optional[Path] = None, *, now: Optional[Callable[[], float]] = None,
        lock_held: bool = False) -> WithdrawReport:
    """One check: every server whose members Hermes' configuration lets in (``ledger.let_in``) and whose member
    profile :func:`lost_second_line`, unless :func:`skip` names it, is withdrawn in **one** write of the default
    profile (``apply.write_default``, from a fresh read), and recorded under ``ledger.WITHDRAWN``. The ledger is
    written before (the record, nothing else) and after the write (the server's entries and its admission out).
    ``lock_held``: the caller holds ``apply.configuration_lock``. Raises what reading the ledger or writing the file
    raises (``ledger.LedgerError``, ``apply.Refused``); the timer logs it and checks again."""
    from .. import hermes_api
    from . import apply as apply_mod
    from . import ledger

    base = _base(root)
    now = now or hermes_api.now
    report = WithdrawReport()
    if not _enabled(base):
        return report
    data_dir = hermes_api.plugin_data_dir(base)
    if not _lost(base, ledger.load(data_dir), report):      # the usual answer, without the configuration lock
        return report
    with (apply_mod.configuration_lock(base) if not lock_held else contextlib.nullcontext()):
        report = WithdrawReport()
        led = ledger.load(data_dir)
        found = _lost(base, led, report)                     # again under the lock: an apply may have run since
        if not found:
            return report
        system = hermes_api.managed_system()
        if system:
            for guild_id, profile, why, _server in found:
                report.skipped[guild_id] = (f"member profile {profile!r}: {why}; but this Hermes is managed by "
                                            f"{system}, where the plugin writes no configuration: take the server's "
                                            "member role out of discord.allowed_roles through its configuration")
            return report
        stamp = now()
        records = {guild_id: {"at": stamp, "reason": why, "profile": profile, "roles": [], "channels": []}
                   for guild_id, profile, why, _server in found}
        intent = ledger.clone(led)
        intent[ledger.WITHDRAWN] = {**ledger.withdrawn(led), **records}
        ledger.save(data_dir, intent)
        remove = {apply_mod.ROLES_KEY: set(), apply_mod.FREE_KEY: set(), apply_mod.SHARED_KEY: set()}
        for _guild_id, _profile, _why, server in found:
            remove[apply_mod.ROLES_KEY] |= server.roles
            remove[apply_mod.FREE_KEY] |= server.channels
            remove[apply_mod.SHARED_KEY] |= server.channels
        base_entry = ledger.file_entry(ledger.clone(led), "default")
        result: dict[str, Any] = {}

        def edit(doc: Any) -> list:
            entry = copy.deepcopy(base_entry)
            changes = apply_mod.take_out(doc, entry, remove)
            result["entry"] = entry
            return changes

        done = apply_mod.write_default(base, edit)
        removed: dict[str, set[str]] = {}
        for change in done.changes:
            if change.kind == "remove":
                removed.setdefault(change.key, set()).update(change.before or ())
        final = ledger.clone(intent)
        final.setdefault("files", {})["default"] = result.get("entry", base_entry)
        out = {g for g, *_rest in found}
        final["let_in"] = sorted(ledger.let_in(led) - out)
        final["admitted"] = sorted(set(led.get("admitted") or ()) - out)
        for guild_id, profile, why, server in found:
            roles = tuple(sorted(server.roles & removed.get(apply_mod.ROLES_KEY, set())))
            channels = tuple(sorted(server.channels & (removed.get(apply_mod.FREE_KEY, set())
                                                       | removed.get(apply_mod.SHARED_KEY, set()))))
            final[ledger.WITHDRAWN][guild_id].update(roles=list(roles), channels=list(channels))
            report.withdrawn.append(Withdrawal(guild_id, profile, why, roles, channels))
        ledger.prune(final)
        ledger.save(data_dir, final)
        report.written = done.written
    return report


def notice(report: WithdrawReport) -> Optional[str]:
    """The one direct message to the operators for ``report`` (every server withdrawn in this check, with its
    member profile and why, and what brings it back), or None when nothing was withdrawn. The caller in the
    gateway process sends it when ``notify_operators`` is on."""
    if not report.withdrawn:
        return None
    count = len(report.withdrawn)
    lines = [f"I took the members of {count} server{'s' if count != 1 else ''} out of Hermes' Discord allowlist: "
             "their member profile lost what keeps their turns narrow, so they would run unchecked."]
    for item in report.withdrawn[:NOTICE_SERVERS]:
        taken = ", ".join([f"member role {r}" for r in item.roles]
                          + ([f"{len(item.channels)} conversation channel{'s' if len(item.channels) != 1 else ''}"]
                             if item.channels else []))
        lines.append(f"- server {item.guild_id}: member profile {item.profile}: {item.reason}"
                     + (f" (taken out: {taken})" if taken else " (none of the plugin's entries was left to take out)"))
    if count > NOTICE_SERVERS:
        lines.append(f"- and {count - NOTICE_SERVERS} more (hermes ctx-discord-policy status names them)")
    lines.append("To let them in again: restore the member profile (its config.yaml; the plugin installed and enabled "
                 "there: hermes -p <profile> plugins install …, hermes -p <profile> plugins enable "
                 "ctx_discord_policy), then apply (/policy → Apply configuration, or hermes ctx-discord-policy apply). "
                 f"This check is the setting {SETTING}.")
    return "\n".join(lines)


# ── the bot profile's timer ───────────────────────────────────────────────────────────────────────────

class _Timer:
    def __init__(self, base: Path, interval: float) -> None:
        self.base = base
        self.interval = interval
        self.stopped = threading.Event()
        self.woken = threading.Event()
        self.nudged_at = float("-inf")      # time.monotonic() of the last nudge that woke the timer
        self.thread = threading.Thread(target=self._loop, name="ctx_discord_policy-withdraw", daemon=True)

    def _loop(self) -> None:
        while not self.stopped.is_set():
            self.woken.wait(self.interval)
            if self.stopped.is_set():
                return
            self.woken.clear()
            _check(self.base)


_GUARD = threading.Lock()
_TIMERS: dict[str, _Timer] = {}
_MESSENGERS: dict[str, Callable[[str], None]] = {}


def _check(base: Path) -> None:
    """One check of the timer; never raises (logged, and the next interval checks again)."""
    try:
        report = run(base)
    except Exception:
        logger.exception("ctx_discord_policy: checking whether a member profile lost the second line failed; the "
                         "next check runs in %.0f s", INTERVAL)
        return
    for item in report.withdrawn:
        logger.warning("ctx_discord_policy: took the members of server %s out of Hermes' Discord allowlist: member "
                       "profile %s: %s", item.guild_id, item.profile, item.reason)
    text = notice(report)
    if not text:
        return
    from .. import config

    if not config.setting(base, "notify_operators"):
        return
    with _GUARD:
        send = _MESSENGERS.get(str(base))
    if send is None:
        logger.warning("ctx_discord_policy: the operators were not told about the withdrawal (no Discord client)")
        return
    try:
        send(text)
    except Exception:
        logger.warning("ctx_discord_policy: telling the operators about the withdrawal failed", exc_info=True)


def set_messenger(root: Optional[Path], messenger: Optional[Callable[[str], None]]) -> None:
    """How the timer of ``root`` sends :func:`notice` to the operators (the platform handler gives one that sends a
    direct message through the connected client; None: none)."""
    key = str(_base(root))
    with _GUARD:
        if messenger is None:
            _MESSENGERS.pop(key, None)
        else:
            _MESSENGERS[key] = messenger


def nudge(root: Optional[Path] = None, guild_id: Optional[str] = None) -> None:
    """Ask for a :func:`run` soon, off the event loop: wakes the timer of ``root`` (:func:`start`), at most once per
    :data:`INTERVAL` (a burst of messages asks once), nothing where no timer runs. ``guild_id``: the server the
    message came from (one check covers every server). Never raises, never blocks."""
    try:
        key = str(_base(root))
        with _GUARD:
            timer = _TIMERS.get(key)
            if timer is None or not timer.thread.is_alive():
                return
            moment = time.monotonic()
            if moment - timer.nudged_at < timer.interval:
                return
            timer.nudged_at = moment
        timer.woken.set()
    except Exception:
        logger.debug("ctx_discord_policy: asking for a check of the second line failed", exc_info=True)


def start(root: Optional[Path] = None, *, interval: Optional[float] = None) -> None:
    """Start the bot profile's timer: :func:`run` every ``interval`` seconds (default :data:`INTERVAL`), off the
    event loop, once per process and home (a second call keeps the running timer). The platform handler starts it
    when the bot connects."""
    base = _base(root)
    with _GUARD:
        timer = _TIMERS.get(str(base))
        if timer is not None and timer.thread.is_alive():
            return
        timer = _Timer(base, float(interval) if interval else INTERVAL)
        _TIMERS[str(base)] = timer
        timer.thread.start()


def stop(root: Optional[Path] = None) -> None:
    """Stop the timer :func:`start` started for ``root`` (tests; a plugin reload), waiting up to :data:`STOP_WAIT`
    seconds for a check in progress."""
    with _GUARD:
        timer = _TIMERS.pop(str(_base(root)), None)
    if timer is None:
        return
    timer.stopped.set()
    timer.woken.set()
    if timer.thread is not threading.current_thread():
        timer.thread.join(STOP_WAIT)


__all__ = ["DEFAULT", "INTERVAL", "SETTING", "Withdrawal", "WithdrawReport", "lost_second_line", "notice", "nudge",
           "run", "set_messenger", "skip", "start", "stop"]
