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
completed (``ledger.armed``; the gateway's log says so once, :func:`_tell_idle`), while the setting
``withdraw_on_lost_second_line`` is off, under ``plugins.isolation: host`` (no platform handler: no listener, no
timer), in a package-managed Hermes (nothing is written there; the report says so), or for a server :func:`skip`
names.

Who asks for a check: the bot profile's timer (:func:`start`, every :data:`INTERVAL` seconds, in its own thread,
started by the platform handler when the bot connects), and :func:`nudge` (the platform handler when the bot
connects, the listener on a non-operator's message in a configured server), which wakes that timer at most once per
interval. The member profiles' files are looked at without the configuration lock; only when one has lost the
second line is the lock taken and everything read again before the one write. Hermes is asked who gets in then
without the lock (:func:`.admission.unlocked`).
"""

from __future__ import annotations

import contextlib
import copy
import logging
import os
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Optional

logger = logging.getLogger("ctx_discord_policy")

SETTING = "withdraw_on_lost_second_line"   # plugins.entries.ctx_discord_policy.settings; default DEFAULT
DEFAULT = True
INTERVAL = 30.0                            # seconds between two checks of the bot profile's timer
NOTICE_LIMIT = 1900                        # characters of one direct message (Discord cuts a message at 2000)
STOP_WAIT = 5.0                            # seconds :func:`stop` waits for a check in progress
GOVERNED = "the running gateway governs this server itself"   # why :func:`skip` leaves a server: no one is told
# What the operators are told when the check itself fails.
_FAILED = ("I cannot check whether a member profile still has what keeps its members' turns narrow, or cannot take its "
           "members out. Until this works again (`hermes ctx-discord-policy status` says so), the members of a server whose "
           "member profile loses its config.yaml or the plugin keep their access; you can take the server's member role out "
           "of discord.allowed_roles in config.yaml by hand. The reason: {why}")
# What brings members back, in the log, the message to the operators and ``status`` (#731, point 3): the check only takes
# out, so repairing the profile changes nothing by itself.
BACK_IN = ("Repairing the profile does not let them in again by itself: repair it, then apply (/policy → Apply "
           "configuration, or hermes ctx-discord-policy apply)")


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
    # servers are let in, and no apply of the running version has completed: nothing is checked until one has
    # (after an update of the plugin without an apply)
    idle: bool = False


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
        path = hermes_api.config_path(home)
        if not path.is_file():
            return "its config.yaml is missing"
        # Hermes' reader reads it whole and parses it with a loader written in C, every interval: what the check would
        # not hand it (too large, nested too deep, aliases expanding too far) counts as a file it cannot read
        unsafe = hermes_api.config_unreadable(home)
        if unsafe:
            return (f"its config.yaml is beyond what the check reads ({hermes_api.bound_text(unsafe[0][1])}): it counts "
                    "as one that cannot be read")
        doc = hermes_api.read_config_raw(home)
    except (OSError, hermes_api.ConfigNotWritable) as exc:
        return f"its config.yaml cannot be read ({exc})"
    try:
        problems = restricted.second_line_problems(home, hermes_api.to_plain(doc))
    except Exception as exc:  # noqa: BLE001 -- a check that cannot be completed counts as failed (as examine.failed_check)
        return f"the check of the plugin's copy there could not be completed ({type(exc).__name__}: {exc})"
    return "; ".join(problems) if problems else None


@dataclass(frozen=True)
class _Server:
    profiles: frozenset[str]          # the member profiles the policy store names for it
    roles: frozenset[str]             # its member role(s)
    channels: frozenset[str]          # its conversation channels


def _servers(base: Path) -> dict[str, _Server]:
    """Every configured server of the bot that last connected (of every bot while none did, as ``plan_for`` and
    ``manage.server_state`` read it): its member profile (its own, else the bot's general one), member role and
    conversation channels. Empty when the store cannot be read faithfully."""
    from .. import manage
    from ..store.file import MISSING, OK
    from ..second.profiles import chosen, front_name
    from ..store.schema import GENERAL_PROFILE_KEY

    snapshot = manage.store(base).read()
    if snapshot.state not in (OK, MISSING):
        return {}
    bots = snapshot.data.get("bots") or {}
    seen = manage.known_bot(base)
    switched = chosen(base)
    out: dict[str, _Server] = {}
    for bot_id, bot in bots.items():
        if seen and seen in bots and bot_id != seen:
            continue
        general = bot.get(GENERAL_PROFILE_KEY)
        for guild_id, guild in (bot.get("guilds") or {}).items():
            if guild.get("state") not in manage.CONFIGURED:
                continue
            profile = (guild.get("profiles") or {}).get("members") or general
            named = {str(profile), *([front_name(profile)] if profile in switched else [])} if profile else set()
            role = (guild.get("admission") or {}).get("member_role")
            channels = (guild.get("conversation") or {}).get("ambient_channels") or ()
            have = out.get(str(guild_id), _Server(frozenset(), frozenset(), frozenset()))
            out[str(guild_id)] = _Server(have.profiles | named,
                                         have.roles | ({str(role)} if role else set()),
                                         have.channels | {str(c) for c in channels})
    return out


def _lost(base: Path, led: dict, report: WithdrawReport) -> list[tuple[str, str, str, _Server]]:
    """``(server, member profile, why, store record)`` of every server whose members Hermes' configuration may let
    in (``ledger.let_in``) and one of whose member profiles has lost the second line: the one the policy store names
    and the ones the running gateway still routes its members to (its members' route, or the catch-all route where
    the running gateway has none of the server's own). Fills ``report.armed`` and ``report.skipped``."""
    from .. import __version__, capabilities
    from . import ledger
    from .desired import members_route_name, route_name
    from .liveness import gateway_start, routed_profiles

    report.armed = ledger.armed(led, __version__)
    guilds = sorted(ledger.let_in(led))
    report.idle = not report.armed and bool(guilds)
    if not report.armed or not guilds:
        return []
    servers = _servers(base)
    start = gateway_start(base)
    follows = capabilities.probe().routes_follow_config
    records = led.get("routes") or {}
    # The retired targets by route, once: asking routed_profiles over the whole ledger for each server would cost
    # servers x route records per check (about a second at 1 000 servers).
    retired: dict[Optional[str], list] = {}
    for record in led.get("retired") or ():
        if isinstance(record, dict):
            retired.setdefault(record.get("route") or None, []).append(record)
    seen: dict[str, Optional[str]] = {}
    out = []
    for guild_id in guilds:
        server = servers.get(guild_id, _Server(frozenset(), frozenset(), frozenset()))
        own = members_route_name(guild_id)
        names = {own}
        mine = {"routes": {own: records[own]} if own in records else {}, "retired": retired.get(own, [])}
        if start.unnamed or not routed_profiles(mine, start, routes=names, follows_config=follows):
            # The running gateway has no members' route of the server's own: none written, or one written since it
            # started (a server on the general member profile gets its members' route when it is let in, without a
            # restart): the catch-all route takes its members until then. Nor may it have, where it is not known when it
            # started.
            names.add(route_name("catch-all"))
        part = {"routes": {n: records[n] for n in names if n in records},
                "retired": [r for n in [*sorted(names), None] for r in retired.get(n, ())]}
        profiles = set(server.profiles) | routed_profiles(part, start, routes=names, follows_config=follows)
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
            report.skipped[guild_id] = GOVERNED
            continue
        out.append((guild_id, hits[0][0], hits[0][1], server))
    return out


def _enabled(base: Path) -> bool:
    from .. import config

    return bool(config.setting(base, SETTING))


def run(root: Optional[Path] = None, *, now: Optional[Callable[[], float]] = None) -> WithdrawReport:
    """One check: every server whose members Hermes' configuration lets in (``ledger.let_in``) and whose member
    profile :func:`lost_second_line`, unless :func:`skip` names it, is withdrawn in **one** write of the default
    profile (``apply.write_default``, from a fresh read), and recorded under ``ledger.WITHDRAWN``. The ledger is
    written before (the record, nothing else) and after the write (the server's entries and its admission out).
    Raises what reading the ledger or writing the file
    raises (``ledger.LedgerError``, ``apply.Refused``); the timer logs it and checks again.

    Left as it is, with the reason in ``report.skipped`` (the server stays in ``let_in``, so the next check tries
    again): a package-managed Hermes; a server whose member role the policy store does not name; a server whose
    members Hermes lets in after the write all the same (its allowlist still holds the role, by an entry the plugin did not
    write or ``DISCORD_ALLOWED_ROLES``; or everyone gets in); and every server of a check whose write would let everyone in,
    or where Hermes cannot be asked (:func:`.admission.ask`): then nothing is written."""
    from .. import hermes_api
    from . import admission, ledger

    base = _base(root)
    report = WithdrawReport()
    if not _enabled(base):
        return report
    data_dir = hermes_api.plugin_data_dir(base)
    if not _lost(base, ledger.load(data_dir), report):      # the usual answer, without the configuration lock
        return report
    return admission.unlocked(lambda: _run(base, now or hermes_api.now))


def _run(base: Path, now: Callable[[], float]) -> WithdrawReport:
    """:func:`run`, once a member profile seems to have lost the second line."""
    from .. import hermes_api
    from . import admission, ledger
    from . import apply as apply_mod

    data_dir = hermes_api.plugin_data_dir(base)
    with apply_mod.configuration_lock(base):
        report = WithdrawReport()
        if not _enabled(base):          # the settings page writes the setting under this lock: read it again
            return report
        led = ledger.load(data_dir)
        found = _lost(base, led, report)                     # again under the lock: an apply may have run since
        # What an apply wrote for the server (the ledger's record) besides what the store names now: they differ after
        # a change the store recorded and no apply wrote, and Hermes admits what was written.
        applied = ledger.admission(led)
        found = [(guild_id, profile, why, _Server(server.profiles,
                                                  server.roles | set(applied.get(guild_id, {}).get("roles", ())),
                                                  server.channels | set(applied.get(guild_id, {}).get("channels", ()))))
                 for guild_id, profile, why, server in found]
        system = hermes_api.managed_system() if found else None
        for guild_id, profile, why, server in found:
            if system:
                report.skipped[guild_id] = (f"member profile {profile!r}: {why}; but this Hermes is managed by "
                                            f"{system}, where the plugin writes no configuration: take the server's "
                                            "member role out of discord.allowed_roles through its configuration")
            elif not server.roles:
                report.skipped[guild_id] = (f"member profile {profile!r}: {why}; but the policy store names no "
                                            "member role for the server (is it readable?): take its role out of "
                                            "discord.allowed_roles by hand")
        found = [item for item in found if item[0] not in report.skipped]
        if not found:
            return report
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
            answer = admission.ask(base, doc)
            result.update(entry=entry, opens=answer.opens, then=answer)
            return [] if answer.opens else changes

        edit(hermes_api.read_config_raw(base))             # a question not asked yet ends the run here, with nothing written
        stamp = now()
        intent = ledger.clone(led)
        intent[ledger.WITHDRAWN] = {**ledger.withdrawn(led),
                                    **{guild_id: {"at": stamp, "reason": why, "profile": profile, "roles": [],
                                                  "channels": []} for guild_id, profile, why, _server in found}}
        ledger.save(data_dir, intent)
        done = apply_mod.write_default(base, edit)
        if result.get("opens"):
            for guild_id, profile, why, _server in found:
                report.skipped[guild_id] = (f"member profile {profile!r}: {why}; but its member role is not taken out: "
                                            f"{result['opens']}. {admission.REMEDY}")
            ledger.save(data_dir, led)
            return report
        removed: dict[str, set[str]] = {}
        for change in done.changes:
            if change.kind == "remove":
                removed.setdefault(change.key, set()).update(change.before or ())
        final = ledger.clone(intent)
        final.setdefault("files", {})["default"] = result.get("entry", base_entry)
        out = set()
        for guild_id, profile, why, server in found:
            then = result["then"]
            if then.everyone and not server.roles & then.roles:
                report.skipped[guild_id] = (f"member profile {profile!r}: {why}; its member role is out, but Hermes lets "
                                            f"everyone in all the same, by {then.everyone}: remove that")
                final[ledger.WITHDRAWN].pop(guild_id, None)
                continue
            if server.roles & then.roles:
                report.skipped[guild_id] = (f"member profile {profile!r}: {why}; but its member role stays in Hermes' "
                                            "allowlist by an entry the plugin did not write (discord.allowed_roles, also "
                                            "in the administrator's configuration, or DISCORD_ALLOWED_ROLES): take it out "
                                            "there by hand")
                final[ledger.WITHDRAWN].pop(guild_id, None)
                continue
            roles = tuple(sorted(server.roles & removed.get(apply_mod.ROLES_KEY, set())))
            channels = tuple(sorted(server.channels & (removed.get(apply_mod.FREE_KEY, set())
                                                       | removed.get(apply_mod.SHARED_KEY, set()))))
            final[ledger.WITHDRAWN][guild_id].update(roles=list(roles), channels=list(channels))
            report.withdrawn.append(Withdrawal(guild_id, profile, why, roles, channels))
            out.add(guild_id)
        if not final[ledger.WITHDRAWN]:
            final.pop(ledger.WITHDRAWN)
        records = {g: r for g, r in ledger.admission(final).items() if g not in out}
        if records:
            final[ledger.ADMISSION] = records
        else:
            final.pop(ledger.ADMISSION, None)
        final["let_in"] = sorted(ledger.let_in(led) - out)
        final["admitted"] = sorted(set(led.get("admitted") or ()) - out)
        ledger.prune(final)
        ledger.save(data_dir, final)
        report.written = done.written
    return report


def notice(report: WithdrawReport) -> Optional[str]:
    """The one direct message to the operators for ``report`` (every server withdrawn in this check, with its
    member profile and why, and what brings it back; then the servers it could not take out, except those the
    running gateway governs), or None when there is neither. The caller in the gateway process sends it when
    ``notify_operators`` is on. At most :data:`NOTICE_LIMIT` characters: what does not fit is counted."""
    stuck = {g: why for g, why in report.skipped.items() if why != GOVERNED}
    if not report.withdrawn and not stuck:
        return None
    count = len(report.withdrawn)
    head = []
    if count:
        head.append(f"I took the members of {count} server{'s' if count != 1 else ''} out of Hermes' Discord "
                    "allowlist: their member profile lost what keeps their turns narrow (its config.yaml gone, "
                    "unreadable or beyond what the check reads, or the plugin not installed and enabled there). "
                    f"{BACK_IN}.")
    if stuck:
        head.append(f"{len(stuck)} server{'s' if len(stuck) != 1 else ''} I could not take out: their members still "
                    "run in a member profile without the plugin's checks.")
    rows = [f"- server {w.guild_id}: taken out ({w.profile}: {w.reason})" for w in report.withdrawn]
    rows += [f"- server {g}: not taken out ({why})" for g, why in sorted(stuck.items())]
    text = "\n".join(head)
    for shown, row in enumerate(rows):
        rest = len(rows) - shown
        tail = f"\n- and {rest} more (hermes ctx-discord-policy status, and the gateway's log)"
        if len(text) + 1 + len(row) + (len(tail) if rest > 1 else 0) > NOTICE_LIMIT:
            return text + tail
        text += "\n" + row
    return text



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
_TOLD: set[tuple[str, str, str]] = set()     # (home, server, why) of a server left as it is, told already
_IDLE_TOLD: set[str] = set()                 # homes whose idle check (``WithdrawReport.idle``) was logged, until it acts
_FAILING: dict[str, tuple[type, str]] = {}   # home -> what its last check failed with, while none has got through since


def _stamp(base: Path, trouble: dict[str, Any]) -> None:
    """Record in the ledger that this process runs this version's timer (``ledger.RUNNING_CHECK``: the version, the
    process id and its start time), so ``status`` can tell whether the running gateway runs this version's check or
    an older one's until it restarts, and what kept the check from taking members out (``trouble``:
    ``ledger.check_trouble``). Written only when it differs, under the configuration lock (every writer of the ledger
    holds it), creating the ledger where no apply has written one yet."""
    from .. import __version__, hermes_api
    from . import apply as apply_mod
    from . import ledger

    pid = os.getpid()
    started = hermes_api.process_started_at(pid)
    data_dir = hermes_api.plugin_data_dir(base)

    def recorded(led: dict) -> bool:
        return ledger.running_check(led, __version__, pid, started) and ledger.check_trouble(led) == trouble

    if recorded(ledger.load(data_dir)):
        return
    with apply_mod.configuration_lock(base):
        led = ledger.load(data_dir)
        if recorded(led):
            return
        led[ledger.RUNNING_CHECK] = {"version": __version__, "pid": pid, "started_at": started, "at": time.time(),
                                     **trouble}
        ledger.save(data_dir, led)


def _check(base: Path) -> None:
    """One check of the timer; never raises (logged, and the next interval checks again)."""
    from .. import hermes_api
    from . import ledger, running

    report = None
    running.record(base)
    try:
        report = run(base)
        left = {g: why for g, why in report.skipped.items() if why != GOVERNED}
        trouble: dict[str, Any] = {"left": left} if left else {}
    except Exception as exc:  # noqa: BLE001 -- the timer goes on, and status and the operators are told
        trouble = {"failed": _tell_failed(base, exc)}
    recorded = False
    try:
        _stamp(base, trouble)
        recorded = True
    except Exception:
        if report is not None:           # else the failed check was told, for one the record that cannot be read
            logger.exception("ctx_discord_policy: recording which version's check runs in this gateway failed")
    with contextlib.suppress(OSError):
        ledger.checked(hermes_api.plugin_data_dir(base), recorded)
    if report is None:
        return
    with _GUARD:
        worked_again = _FAILING.pop(str(base), None) is not None
    if worked_again:
        logger.warning("ctx_discord_policy: the check whether a member profile lost the second line works again")
    _tell_idle(base, report)
    for item in report.withdrawn:
        logger.warning("ctx_discord_policy: took the members of server %s out of Hermes' Discord allowlist: member "
                       "profile %s: %s. %s", item.guild_id, item.profile, item.reason, BACK_IN)
    # A server left as it is is told once per reason and process (it is checked again every interval).
    with _GUARD:
        fresh = {g: why for g, why in report.skipped.items()
                 if why != GOVERNED and (str(base), g, why) not in _TOLD}
        _TOLD.update((str(base), g, why) for g, why in fresh.items())
    for guild_id, why in sorted(fresh.items()):
        logger.warning("ctx_discord_policy: server %s is not taken out of Hermes' Discord allowlist: %s", guild_id, why)
    text = notice(WithdrawReport(withdrawn=report.withdrawn, skipped=fresh))
    if text:
        tell_operators(base, text, "the withdrawal")


def _tell_failed(base: Path, exc: Exception) -> str:
    """Why a check failed, for ``status``. Until one gets through, the log has each kind of failure once, with its traceback,
    and the operators are told of the first (the timer checks every :data:`INTERVAL` seconds, and a text can differ each
    time: the name of a temporary file)."""
    from . import ledger

    why = f"{ledger.FILENAME} {exc.reason}" if isinstance(exc, ledger.LedgerError) else f"{type(exc).__name__}: {exc}"
    with _GUARD:
        before = _FAILING.get(str(base))
        if before is not None and before[0] is type(exc):
            return before[1]
        _FAILING[str(base)] = (type(exc), why)
    logger.error("ctx_discord_policy: the check whether a member profile lost the second line failed; until one gets "
                 "through, no member is taken out (the next runs within %.0f s)", INTERVAL, exc_info=exc)
    if before is None:
        tell_operators(base, _FAILED.format(why=why)[:NOTICE_LIMIT], "the failed check of the member profiles")
    return why


def tell_operators(base: Path, text: str, what: str) -> None:
    """A direct message to the operators, where they want them (``notify_operators``). ``what`` it is about, for the log."""
    from .. import config

    if not config.setting(base, "notify_operators"):
        return
    with _GUARD:
        send = _MESSENGERS.get(str(base))
    if send is None:
        logger.warning("ctx_discord_policy: the operators were not told about %s (no Discord client)", what)
        return
    try:
        send(text)
    except Exception:
        logger.warning("ctx_discord_policy: telling the operators about %s failed", what, exc_info=True)


def _tell_idle(base: Path, report: WithdrawReport) -> None:
    """Log once per process and home when the check stands still (``report.idle``: servers are let in and no apply
    of the running version has completed, as after an update of the plugin without an apply), and again only after it
    acted in between: the timer checks every :data:`INTERVAL` seconds, and a line per check would flood the log."""
    from .. import __version__

    key = str(base)
    with _GUARD:
        if not report.idle:
            _IDLE_TOLD.discard(key)
            return
        if key in _IDLE_TOLD:
            return
        _IDLE_TOLD.add(key)
    logger.warning("ctx_discord_policy: members are not taken out when their member profile loses the plugin: no "
                   "apply of version %s has completed. Apply once (`hermes ctx-discord-policy apply`, or Apply "
                   "configuration in /policy); after every update of the plugin, check each member profile "
                   "(`hermes ctx-discord-policy check-profile <profile>`) and fix what it finds until it passes again, "
                   "then restart the gateway, then apply (`hermes ctx-discord-policy status` shows the state)",
                   __version__)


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
        from . import running

        running.connected(_base(root))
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
    from . import running

    base = _base(root)
    running.connected(base)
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
