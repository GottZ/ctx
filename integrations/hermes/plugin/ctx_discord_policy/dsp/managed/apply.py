"""Write the wanted configuration, in an order that never admits a member before their route is in force.

Order of one :func:`apply`:

1. member profiles (the values the allowlist requires, ``allowed.REQUIRED_VALUES``, its skills disabled for
   Discord, every toolset Hermes could give a member's turn but the plugin's in ``agent.disabled_toolsets``,
   and the profile's empty working directory, created when the run prepares the profile, before the file
   that names it is written and before anything is decided): inert until a route points there. They are written
   before anything is decided (a write there only narrows), and each is then checked again as it is on disk, Hermes
   asked about the home anew: that check decides whether its servers are let in and a route leads there (#730);
2. the operators' profiles (``approvals.approvers: []``): only narrows who answers cards;
3. the default profile: routes, ``multiplex_profiles``, admin lists, ``approvals.approvers``,
   ``history_backfill``, excluded channels, and the admission entries (member roles, conversation channels) of
   the servers whose members route is in force (:mod:`.liveness`) and whose member profile passes
   :mod:`.restricted`, as does the general member profile (the catch-all route's target) and every profile the
   running gateway still routes their members to until it restarts (a former target of either route,
   :func:`.liveness.routed_profiles`). A server whose route is new waits for a gateway restart ("pending"); one
   whose former profile fails stays out while it fails (until the restart, or a later run that finds it passing).

A member or operators' profile that cannot be prepared (its file unreadable, a value the plugin cannot write
around, such as ``approvals: off``, a member profile's working directory that cannot be created, a member profile's
home that the check cannot look at, ``restricted.home_blocked``, or any error while it is read or checked) is not
written: the servers that use it are not let in and no new route leads there, while the run goes on, so the
default profile's file can always take members out; so does a member profile whose write fails or does not read
back. Where the run cannot go on (a new or changed route into a member profile that fails its check is refused; an
operators' profile's write fails or does not read back), the default profile is written with removals only before
the run ends with the error: the plugin's own
admission entries (:data:`ADMISSION_KEYS`) of every server the run does not let in go, nothing is added, no route
and no other key changes (:func:`take_out`).

Each file is read, changed in memory, written atomically by Hermes (``atomic_config_replace``) and read back;
a file that does not read back as written stops the run with an error. Nothing is written when Hermes is
package-managed. Removing a server takes its admission entries out in the same write that changes its routes,
so members lose access at once (the role gate is live), while the routes that only narrow stay in force until
the next restart. A server's routes stay while Hermes' allowlist may hold its member role by an entry the plugin
cannot take out, also when the ledger no longer knows them (:func:`_hold`).
"""

from __future__ import annotations

import contextlib
import copy
import hashlib
import sys
from dataclasses import dataclass, field, replace
from pathlib import Path
from typing import Any, Callable, Collection, Mapping, Optional

from .. import __version__, hermes_api
from ..plain import same
from ..store.file import _file_lock
from . import docpath
from . import ledger as ledger_mod
from . import admission, checker, workspace
from .desired import (Desired, FileWish, Server, default_wish, is_own_route, members_route_name, owner_wish, route_name,
                      routes, scheme_parts)
from .examine import MISSING_FILE, failed_check
from .liveness import GatewayStart, gateway_start, in_force, retired_targets, routed_profiles, still_routed
from .reconcile import Change, _lists, _record_path, own_routes, reconcile, verify
from .restricted import ProfileCheck, ruled_out
from ..second import front as second_front
from ..second import needs as second_needs

BACKFILL_ENV = "DISCORD_HISTORY_BACKFILL"
# Environment variables that win over config.yaml for the keys the plugin writes (``adapter.py:_gate_raw``,
# ``gateway/config.py`` multiplex override). Read from the default home's ``.env`` / scope and, when a
# gateway runs, from that process's environment.
ENV_KEYS = ("DISCORD_ALLOWED_ROLES", BACKFILL_ENV, "GATEWAY_MULTIPLEX_PROFILES", "DISCORD_ALLOWED_USERS",
            "DISCORD_ALLOW_ALL_USERS", "GATEWAY_ALLOW_ALL_USERS", "DISCORD_IGNORED_CHANNELS",
            "DISCORD_FREE_RESPONSE_CHANNELS", "DISCORD_ALLOW_BOTS")
_FALSE = ("0", "false", "no", "off")
# Keys a running gateway does not pick up for what is already running: the routes and admin lists, the member
# profile's values a member session's system prompt was built from, and what an agent reads once and keeps
# (``display.credits_notices``, ``agent/rate_limit_credits.py``). Executed on Hermes main, 0.23.5 and 0.23.2
# (tests/contract/test_member_profile.py, a member session across the upgrade): the gateway keeps a session's agent
# warm across the change, with its prompt (``agent/turn_context.py:1327-1331``); after a restart the session's next
# turn rebuilds it, as the working directory it names changed; ``hermes sessions refresh-prompts`` rebuilds a warm
# agent's prompt without the old context files but with the memory files the agent was built with.
RESTART_KEYS = ("profile_routes", "multiplex_profiles", "discord.group_allow_admin_from",
                "discord.allow_admin_from", "discord.history_backfill", "terminal.cwd", "memory.memory_enabled",
                "memory.user_profile_enabled", "display.credits_notices")


class Refused(RuntimeError):
    def __init__(self, problems: list[str]) -> None:
        super().__init__("; ".join(problems))
        self.problems = problems


@dataclass
class Report:
    changes: list[Change] = field(default_factory=list)
    problems: list[str] = field(default_factory=list)      # why something was not done
    notes: list[str] = field(default_factory=list)         # settings of Hermes worth knowing, not blocking
    admitted: list[str] = field(default_factory=list)      # servers whose members are let in after this run
    # servers whose admission Hermes' configuration may hold now: before a dry run (the ledger), after a run
    let_in: list[str] = field(default_factory=list)
    pending: dict[str, str] = field(default_factory=dict)  # server -> why its members are not let in yet
    # servers the plugin does not let in whose member role Hermes' Discord allowlist holds all the same (an entry
    # the plugin did not write, or DISCORD_ALLOWED_ROLES): server -> those roles. From the file, not the ledger.
    allowlisted: dict[str, list[str]] = field(default_factory=dict)
    written: list[str] = field(default_factory=list)       # profiles whose config.yaml was written
    # routes the run wanted and left out or as they were, since their profile could not be prepared: their names
    unwritten_routes: list[str] = field(default_factory=list)
    # the plugin version installed beside the running code when it differs from the running one (:func:`version_note`)
    installed_version: Optional[str] = None
    restart_needed: bool = False
    dry_run: bool = False
    checks: dict[str, ProfileCheck] = field(default_factory=dict)
    default_doc: Any = None      # a dry run: the default profile's config.yaml as the run would write it

    def lines(self) -> list[str]:
        return [c.line() for c in self.changes]


# The plugin's folder: ``plugin.yaml`` beside the code this process runs (``dsp/managed/apply.py`` is two folders down).
PLUGIN_ROOT = Path(__file__).parents[2]


def installed_version() -> Optional[str]:
    """The plugin version installed where the code this process runs was loaded from: ``version`` of the
    ``plugin.yaml`` beside it, as it is on disk now (a docs test pins it to ``__version__`` in every release; the path
    is the one the process imported, so a folder an update replaced or a link it points elsewhere is read anew). A
    process that loaded the plugin before an update runs the old code with the new one on disk; a new process (the
    CLI, the gateway after a restart) loads what this reads. None where it cannot be read."""
    try:
        data = hermes_api.yaml_mapping(hermes_api.read_small(PLUGIN_ROOT / "plugin.yaml"))
    except (OSError, ValueError):
        return None
    value = data.get("version") if data is not None else None
    return str(value).strip() or None if value is not None else None


def version_note(running: str, installed: str) -> str:
    """What an apply in a process that runs version ``running`` says while ``installed`` is on disk."""
    return (f"this process runs plugin version {running}, {installed} is installed: an apply here runs {running}'s "
            f"code. After the restart {installed} takes no member out when a profile loses the plugin until it has "
            "applied. Run `hermes ctx-discord-policy check-profile`, fix until it passes, then restart the gateway, "
            "then apply")


def _merge(wishes: list[FileWish]) -> dict[str, FileWish]:
    out: dict[str, FileWish] = {}
    for wish in wishes:
        have = out.setdefault(wish.profile, FileWish(wish.profile))
        for key, items in wish.lists.items():
            have.lists.setdefault(key, set()).update(items)
        have.scalars.update(wish.scalars)
        if wish.routes is not None:
            have.routes = wish.routes
    return out


def _truthy(value: Optional[str]) -> bool:
    return str(value or "").strip().lower() in ("1", "true", "yes", "on")


def environment(root: Path, start: GatewayStart, keys: tuple[str, ...] = ENV_KEYS,
                notes: Optional[list[str]] = None) -> dict[str, str]:
    """The ``keys`` (default :data:`ENV_KEYS`) the operator set for the default home (``hermes_api.env_values``) or in the
    environment of the running gateway. ``notes`` is told where that one cannot be read."""
    out = {key: value for key, value in hermes_api.env_values(root, keys).items() if value != ""}
    if start.pid:
        given = hermes_api.process_environ(start.pid, keys)
        if given is None and notes is not None:
            notes.append(f"the environment of the running gateway (process {start.pid}) cannot be read here, so nothing is said "
                         f"of what is set only there and wins over config.yaml ({', '.join(keys)}): run this as the "
                         "gateway's user, or in /policy")
        for key, value in (given or {}).items():
            if value != "":
                out.setdefault(key, value)
    return out


def env_problems(env: dict[str, str], caps: Any) -> tuple[list[str], list[str]]:
    """``(problems that keep members out, notes)`` for the environment overrides."""
    problems, notes = [], []
    if env.get("DISCORD_ALLOWED_ROLES"):
        problems.append("DISCORD_ALLOWED_ROLES is set in the environment and wins over config.yaml: the member "
                        "roles the plugin writes would be ignored")
    if _truthy(env.get(BACKFILL_ENV)) and not caps.route_history_backfill:
        problems.append(f"{BACKFILL_ENV} is on in the environment: members' turns would get the channel's recent "
                        "messages, also ones they cannot read")
    if str(env.get("GATEWAY_MULTIPLEX_PROFILES", "")).strip().lower() in _FALSE:
        problems.append("GATEWAY_MULTIPLEX_PROFILES is set to off in the environment and wins over the "
                        "multiplex_profiles: true the plugin writes: Hermes reads it like an unset key, so its boot "
                        "checks decide again whether the gateway multiplexes, and one that applies starts it "
                        "standalone, without the routes (remove the variable)")
    if "*" in str(env.get("DISCORD_ALLOWED_USERS", "")) or _truthy(env.get("DISCORD_ALLOW_ALL_USERS")) \
            or _truthy(env.get("GATEWAY_ALLOW_ALL_USERS")):
        notes.append("Hermes admits everyone on Discord (allow-all or '*'): all of them run in the member "
                     "profile through the catch-all route, in every server and in direct messages")
    for key in ("DISCORD_IGNORED_CHANNELS", "DISCORD_FREE_RESPONSE_CHANNELS"):
        if env.get(key):
            notes.append(f"{key} is set in the environment and wins over the channels the plugin writes")
    if env.get("DISCORD_ALLOW_BOTS") and env["DISCORD_ALLOW_BOTS"].strip().lower() not in ("", "none"):
        notes.append("other bots are admitted (DISCORD_ALLOW_BOTS); they run in the member profile")
    return problems, notes


ROLES_KEY = "discord.allowed_roles"


def allowlist_roles(doc: Any) -> set[str]:
    """Every entry of ``discord.allowed_roles`` in ``doc``, in each place Hermes reads it from."""
    out: set[str] = set()
    for path in docpath.discord_places(doc, ROLES_KEY[len(docpath.DISCORD_PREFIX):]):
        out |= set(docpath.read_list(docpath.get(doc, path)[1])[0])
    return out


def roles_let_in(doc: Any, without: Collection[str] = ()) -> set[str]:
    """The roles Hermes lets in by ``doc`` (the default profile's file) once the entries ``without`` are out of it: its lists
    as written, and as Hermes loads them (``hermes_api.as_loaded``)."""
    doc = hermes_api.to_plain(doc or {}, distinct=False)
    for path in docpath.discord_places(doc, ROLES_KEY[len(docpath.DISCORD_PREFIX):]):
        docpath.set_(doc, path, [r for r in docpath.read_list(docpath.get(doc, path)[1])[0] if r not in without])
    return allowlist_roles(doc) | allowlist_roles(hermes_api.as_loaded(doc))


def owned_roles(led: dict) -> set[str]:
    """The member roles the ledger says the plugin added to the default profile's allowlist."""
    return owned(led, ROLES_KEY)


def owned(led: dict, key: str) -> set[str]:
    """The entries of list ``key`` the ledger says the plugin added to the default profile's file."""
    record = (((led.get("files") or {}).get("default") or {}).get("lists") or {}).get(key) or {}
    return set(record.get("added") or ())


# The default profile's list keys whose entries the plugin writes only for a server whose members it lets in
# (``desired.default_wish``): taking such an entry out never lets anyone in.
FREE_KEY = "discord.free_response_channels"
SHARED_KEY = "discord.shared_session_channels"
ADMISSION_KEYS = (ROLES_KEY, FREE_KEY, SHARED_KEY, "discord.mention_patterns")


def take_out(doc: Any, entry: dict, remove: Mapping[str, Any]) -> list[Change]:
    """Take ``remove``'s entries out of the default profile's admission lists (:data:`ADMISSION_KEYS`) in ``doc``,
    only where the default profile's ledger ``entry`` says the plugin added them (changed in place, as
    ``reconcile`` changes it); nothing is added, no other key and no route changes. An entry the plugin owns that
    the file no longer holds is not written back."""
    records = entry.setdefault("lists", {})
    keys = [key for key in ADMISSION_KEYS if key in records and remove.get(key)]
    if not keys:
        return []
    part = {"lists": {key: records[key] for key in keys}}
    wish = FileWish("default")
    for key in keys:
        ours = set(records[key].get("added") or ())
        wish.lists[key] = (ours - set(remove[key])) & _held(doc, records[key], key)
    changes: list[Change] = []
    _lists(doc, part, wish, changes)
    for key in keys:
        if key in part["lists"]:
            records[key] = part["lists"][key]
        else:
            records.pop(key, None)
    return changes


def _held(doc: Any, record: dict, key: str) -> set[str]:
    """The entries of list ``key`` in ``doc`` where the plugin manages it (as ``reconcile`` finds the place)."""
    try:
        path = _record_path(record, doc, key)
    except docpath.Conflict:
        path = tuple(record.get("path") or ())     # set in two places by hand: where the plugin put it
    exists, raw = docpath.get(doc, path) if path else (False, None)
    return set(docpath.read_list(raw if exists else None)[0])


def _outside_roles(default_doc: Any, led: dict, env: dict[str, str]) -> dict[str, str]:
    """Roles in Hermes' Discord allowlist the plugin cannot take out -> where they are: entries of the file it did
    not write, what Hermes makes of the file beside them, and ``DISCORD_ALLOWED_ROLES``."""
    mine = owned_roles(led)
    out = {role: "discord.allowed_roles" for role in allowlist_roles(default_doc) - mine}
    for role in roles_let_in(default_doc, mine):
        out.setdefault(role, "discord.allowed_roles as Hermes loads it (a ${VAR}, or the administrator's configuration)")
    for role in docpath.read_list(env.get("DISCORD_ALLOWED_ROLES"))[0]:
        out.setdefault(role, "DISCORD_ALLOWED_ROLES in the environment")
    return out


def _foreign_route_problems(doc: Any, guild_id: str, checks: dict[str, ProfileCheck],
                            check: Callable[[str], ProfileCheck], operators: set[str]) -> list[str]:
    """Foreign Discord routes of the default bot that could take a member of ``guild_id`` somewhere other
    than a member profile: any route without ``user_id``, and a ``user_id`` route for anyone but an operator
    (that person, once admitted through the member role, would run in its target)."""
    exists, raw = docpath.get(doc, docpath.locate(doc, "profile_routes"))
    problems = []
    for entry in (raw if exists and isinstance(raw, list) else []):
        if is_own_route(entry) or not isinstance(entry, dict):
            continue
        if str(entry.get("platform") or "") != "discord" or entry.get("enabled", True) is False:
            continue
        if str(entry.get("bot_profile") or "").strip() not in ("", "default"):
            continue          # another bot's route (Hermes strips the name; empty and "default" are the default's)
        if entry.get("user_id") is not None and str(entry.get("user_id")) in operators:
            continue
        route_guild = entry.get("guild_id")
        if route_guild is not None and str(route_guild) != guild_id:
            continue
        target = str(entry.get("profile") or "")
        result = checks.get(target) or check(target)
        checks[target] = result
        if not result.ok:
            problems.append(f"route {entry.get('name') or '(unnamed)'} sends Discord messages to profile {target!r}, "
                            f"which is not a member profile ({'; '.join(result.problems)})")
    return problems


def configuration_lock(root: Optional[Path] = None):
    """The plugin's configuration lock (threads and processes): held by every run that writes Hermes'
    configuration or the ledger, and by the settings writer. Not reentrant."""
    return _file_lock(hermes_api.plugin_data_dir(root) / ledger_mod.LOCKNAME)


@dataclass
class DefaultWrite:
    changes: list[Change] = field(default_factory=list)   # what ``edit`` changed in the file that was written
    written: bool = False                                  # False: ``edit`` changed nothing, nothing was written
    attempts: int = 0                                      # reads of the file (more than one: someone wrote between)


def write_default(root: Optional[Path], edit: Callable[[Any], list[Change]], *, attempts: int = 3) -> DefaultWrite:
    """The one writer of the default profile's ``config.yaml`` outside a full :func:`apply` (the withdrawal of
    ``dsp.managed.withdraw``, the removals a refused or failed run still writes; later the native migration's
    steps): read the file fresh, let ``edit`` change the document in place (it returns its changes; none = nothing
    to write), and compare the file's signature (a hash of its bytes) immediately before Hermes'
    ``atomic_config_replace`` with the one taken before the read; when someone else wrote it since (``hermes config
    set``, the dashboard, Hermes' own writers), read again and let ``edit`` decide anew, at most ``attempts`` reads,
    so their change is never written back over. ``edit`` is called once per read and must start from the document
    it is given each time. The caller holds :func:`configuration_lock` (other writers of the plugin wait on it;
    Hermes' writers do not, hence the comparison). The written file is read back.

    Raises :class:`Refused` when the file changed during each of the ``attempts`` reads (nothing written) or does
    not read back as written; ``hermes_api.ConfigNotWritable`` in a package-managed Hermes (nothing written). What
    is left open: a write by someone else between the last comparison and the replace itself."""
    base = Path(root) if root is not None else hermes_api.default_root()
    for attempt in range(1, max(1, attempts) + 1):
        before = _signature(base)
        doc = hermes_api.read_config_raw(base)
        changes = edit(doc)
        if not changes:
            return DefaultWrite(attempts=attempt)
        if _signature(base) != before:
            continue                     # written by someone else since the read: read again, decide anew
        hermes_api.write_config_raw(base, doc)
        if hermes_api.to_plain(hermes_api.read_config_raw(base), distinct=False) \
                != hermes_api.to_plain(doc, distinct=False):
            raise Refused(["default: config.yaml does not read back as written (changed by someone else at the "
                           "same moment?); run the action again"])
        return DefaultWrite(changes=list(changes), written=True, attempts=attempt)
    raise Refused([f"default: config.yaml changed while the plugin was writing it, {attempts} times in a row; "
                   "nothing written. Run the action again once the other writer is done"])


def _signature(home: Path) -> Optional[str]:
    """A hash of ``config.yaml`` of ``home`` as it is now, ``"missing"`` without one; None when it cannot be read."""
    try:
        return hashlib.sha256(hermes_api.read_small(hermes_api.config_path(home), limit=sys.maxsize)).hexdigest()
    except FileNotFoundError:
        return MISSING_FILE
    except OSError:
        return None


def _as_it_was(home: Path, before: Optional[str]) -> bool:
    """Whether ``config.yaml`` of ``home`` is the file it was (``before``: its :func:`_signature` before a write of
    Hermes' that raised). Such an error does not mean that nothing was written: where a rename cannot be used (another
    device, a file mounted by itself, a busy one) Hermes' writer copies the new content over the file in place, and what
    follows the copy can still raise (``utils/files.py:_copy_fallback``, the same on 0.23.2, 1.0.6 to 1.0.8 and main:
    the copy itself, which then leaves a part of it, and the removal of its temporary file). A file that cannot be read
    is not known to be the one it was."""
    return before is not None and _signature(home) == before


def apply(desired: Desired, *, dry_run: bool = False, **options: Any) -> Report:
    """:func:`_apply`, the run itself (its keywords are this function's); a refusal or a failed write that ends it after
    a profile's file was written names that profile. The member profiles are written before anything is decided (#730),
    so a refusal no longer means that nothing was written, whatever raises it (#738)."""
    if not dry_run and not options.get("lock_held"):
        return admission.unlocked(lambda: _told(desired, dry_run=dry_run, **options))
    return _told(desired, dry_run=dry_run, **options)


def _told(desired: Desired, *, dry_run: bool, **options: Any) -> Report:
    # a run that starts again once Hermes was asked tells what it had written before, too (the member profiles)
    report = Report(dry_run=dry_run, **({} if dry_run else admission.done_before() or {}))
    try:
        return _apply(desired, report, dry_run=dry_run, **options)
    except admission.Unasked as asked:
        # a member profile's working directory is there by now, also where its file needed no change
        asked.done = {"written": list(report.written), "changes": [c for c in report.changes if c.profile in report.written
                                                                   or c.key == "workspace"]}
        raise
    except Refused as exc:
        if report.written:
            exc.problems[-1:] = [exc.problems[-1] + _written_note(report.written)]
            exc.args = ("; ".join(exc.problems),)
        raise
    except ledger_mod.LedgerError as exc:
        if report.written:
            exc.add(_written_note(report.written))
        raise
    except (hermes_api.ConfigNotWritable, hermes_api.HermesUnavailable) as exc:
        if report.written:
            exc.args = (str(exc) + _written_note(report.written),)
        raise


def _written_note(profiles: list[str]) -> str:
    """What the end of a run adds that wrote ``profiles`` and then was refused or failed. The default profile is written
    last and lets members in, so what is left to do after it is the record of the run."""
    after = "what the plugin sets there only narrows" if "default" not in profiles else \
        "run it again once that is fixed, so that the plugin's record follows"
    return f" (written before that, and left so: the config.yaml of {_named(profiles)}; {after})"


def _named(profiles: list[str]) -> str:
    return f"profile{'' if len(profiles) == 1 else 's'} " + ", ".join(repr(p) for p in profiles)


def _apply(desired: Desired, report: Report, *, root: Optional[Path] = None, dry_run: bool = False,
           start: Optional[GatewayStart] = None, now: Optional[Callable[[], float]] = None,
           check: Optional[Callable[[str], ProfileCheck]] = None, lock_held: bool = False,
           hand_over: tuple[str, ...] = (), open_admission: bool = False) -> Report:
    """Bring Hermes' configuration to ``desired``, telling in ``report`` what the run did. ``check`` overrides the member-profile check of a profile
    that is not prepared in this run (tests); a prepared profile is checked as it will be written. Every check
    takes the operator's ``member_profile_keys`` from ``desired.unlocked``.
    ``lock_held``: the caller holds :func:`configuration_lock` (it read what ``desired`` comes from under it).
    ``hand_over``: single values of the default profile the plugin hands over to the operator instead of giving
    them back (``uninstall``): they stay in the file as they are, and the ledger no longer claims them.
    A run never leaves Hermes' Discord allowlist without users and roles while allow-all or allowed channels would
    then let everyone in (:func:`opening`): such a run is refused, and so is such a write of a failed run's
    removals. ``open_admission``: the caller accepts that (``uninstall --yes``, which names it among its findings)."""
    root = Path(root) if root is not None else hermes_api.default_root()
    now = now or hermes_api.now
    installed = installed_version()
    if installed is not None and installed != __version__:
        # An update after this process loaded the plugin (the gateway, before its restart): the run goes ahead, so an
        # operator's change takes effect now, and stamps the running version (whose check runs in this process until
        # the restart); after the restart the installed version's check waits for its own apply. Said first: /policy
        # shows the first notes of a report.
        report.installed_version = installed
        report.notes.append(version_note(__version__, installed))
    if not dry_run:
        system = hermes_api.managed_system()
        if system:
            raise Refused([f"this Hermes is managed by {system}: the plugin writes no configuration here. "
                           "Apply the entries `plan` shows through the package manager's configuration."])
    conflicts = sorted(set(desired.member_profiles()) & set(desired.owner_profiles()))
    if conflicts:
        raise Refused([f"profile {name!r} is chosen both for members and for operators" for name in conflicts])
    data_dir = hermes_api.plugin_data_dir(root)
    lock = configuration_lock(root) if not (dry_run or lock_held) else contextlib.nullcontext()
    with lock:
        led = ledger_mod.load(data_dir)
        report.let_in = sorted(ledger_mod.let_in(led))
        work = ledger_mod.clone(led)
        for key in hand_over:
            if ledger_mod.file_entry(work, "default")["scalars"].pop(key, None) is not None:
                report.notes.append(f"{key} stays in the default profile's config.yaml as it is: handed over to you, "
                                    "the plugin no longer manages it")

        start = start if start is not None else gateway_start(root)
        if start.unnamed:
            report.notes.append(f"what this run needs of the running gateway it does not know: {start.unnamed}")
        default_doc = hermes_api.read_config_raw(root)
        env = environment(root, start, notes=report.notes)
        outside = _outside_roles(default_doc, led, env)
        hold = _hold(desired, default_doc, outside, led)
        desired, unrouted = hold.desired, hold.unrouted

        # 1. member and operator profiles, prepared in memory; members' profiles checked as prepared, both by the one
        # function of dsp.managed.examine in the checker's process (one process for all of them). A profile
        # that cannot be prepared (unreadable, or a value the plugin cannot write around, or its check at a limit) is not
        # written; the servers that use it are not let in and no new route leads there, but the run goes on, so the default
        # profile's file can always take members out.
        checks: dict[str, ProfileCheck] = {}
        unprepared: dict[str, str] = {}      # profile -> why it could not be prepared
        member_names = set(desired.member_profiles())
        owner_wishes = _merge([owner_wish(p) for p in desired.owner_profiles() if p != "default"])

        def leave_as_is(profile: str, why: str, check: Optional[ProfileCheck] = None) -> None:
            unprepared[profile] = why
            report.problems.append(f"profile {profile!r}: {why}; nothing written there, the servers that use it are not "
                                   "let in and no new route leads there")
            if profile in member_names:
                checks[profile] = check or ProfileCheck(profile, (why,))

        given: dict[str, dict] = {}          # member profile -> the plugin's record of it, as the preparation starts from it
        questions = {}
        for profile in sorted(member_names) + sorted(owner_wishes):
            if not hermes_api.valid_profile_name(profile) or not hermes_api.profile_exists(profile, root):
                report.problems.append(f"profile {profile!r} does not exist; nothing written there")
                if profile in member_names:
                    checks[profile] = ProfileCheck(profile, ("the profile does not exist",))
            elif profile in member_names:
                given[profile] = copy.deepcopy(ledger_mod.file_entry(work, profile))
                questions[profile] = checker.question(profile, root, desired.unlocked, record=given[profile])
        settle: dict[str, dict] = {}         # member profile -> what a run that writes has the checker write
        written: dict[str, bool] = {}        # member profile -> whether its file changes
        for profile, answer in zip(questions, checker.ask(questions.values())):
            ready = answer.prepared
            if ready.why is not None:
                leave_as_is(profile, ready.why, ready.check)
                continue
            home = hermes_api.profile_home(profile, root)
            changes, entry = list(ready.changes), copy.deepcopy(ready.record)
            settle[profile] = {"file": ready.file, "record": ready.record, "write": bool(ready.changes),
                               "check": bool(ready.changes) or ready.workspace}
            if ready.workspace:
                # The working directory comes before the file that names it and before anything is decided: a run
                # that writes creates it now, claimed in the ledger first. One that cannot be created leaves the
                # profile unprepared like an unreadable file, and the run goes on, so the default profile's file can
                # still take members out (a pause, a removal). A dry run creates none and counts it as created.
                if dry_run:
                    _claim_workspace(entry, home)
                else:
                    why = _create_workspace(data_dir, led, work, profile, home)
                    if why:
                        settle.pop(profile)
                        leave_as_is(profile, why)
                        continue
                    owned = ledger_mod.file_entry(work, profile).get("workspace")
                    if owned:
                        entry["workspace"] = copy.deepcopy(owned)
                    else:
                        entry.pop("workspace", None)
                changes.append(Change(profile, "workspace", "mkdir", after=workspace.path(home)))
            work["files"][profile] = entry
            written[profile] = bool(ready.changes)
            checks[profile] = ready.check
            report.changes += changes
        planned: list[tuple[str, Any, FileWish, list[Change]]] = []
        for profile in sorted(owner_wishes):
            if not hermes_api.valid_profile_name(profile) or not hermes_api.profile_exists(profile, root):
                continue
            home = hermes_api.profile_home(profile, root)
            try:
                doc = hermes_api.read_config_raw(home)
                entry = copy.deepcopy(ledger_mod.file_entry(work, profile))
                wish = owner_wishes[profile]
                changes = reconcile(doc, entry, wish)
            except Exception as exc:  # noqa: BLE001 -- fail closed for the profile, not for the whole run
                # docpath.Conflict is a ValueError; anything else (a failure of Hermes' reader or resolver) is named
                leave_as_is(profile, f"config.yaml cannot be prepared: {hermes_api.shown(exc)}"
                          if isinstance(exc, (hermes_api.ConfigNotWritable, ValueError, OSError))
                          else f"config.yaml cannot be prepared ({type(exc).__name__}: {hermes_api.shown(exc)})")
                continue
            work["files"][profile] = entry
            if changes:
                planned.append((profile, doc, wish, changes))
                report.changes += changes
        report.checks = checks

        # 1b. the member profiles are written now, before anything is decided (#730): a write there only narrows. The
        # checker prepares each again, writes it only as the ledger claims it (the file and the record the first look
        # gave), reads it back, and checks the profile as it now is on disk; that check decides admission and routes (of a
        # profile nothing changes in, the first one: it is of the same file). A
        # member profile whose Discord row names a toolset of a feature that left Hermes' core (``spotify``) fails the
        # check while that row is on disk (Hermes would install the feature's plugin there at its next start), and the
        # plugin's own list replaces the row: the check of the written home lets the run admit (also a server let in
        # before, whose admission the default profile's write keeps only on this check). A member profile whose write
        # fails or does not read back fails its check, and the run goes on, so the default profile's file can always
        # take members out. A dry run writes nothing: its check is the one of the prepared file, whose Discord row is the
        # plugin's, as this step's check of the written file will see it; where Hermes still counts the
        # profile as using such a feature for another reason, only that check names it.
        on_disk = led                      # the ledger as it is on disk
        early = [profile for profile in settle if written[profile]] if not dry_run else []
        if early:
            # the ledger claims what these writes add before they are made (as the intent of step 4 does for the rest)
            early_work = ledger_mod.clone(led)
            for profile in early:
                early_work["files"][profile] = copy.deepcopy(work["files"][profile])
            on_disk = ledger_mod.intent(led, early_work)
            ledger_mod.save(data_dir, on_disk)
        failed: list[str] = []           # member profiles whose file this run did not replace
        settling = {} if dry_run else {profile: checker.question(
            profile, root, desired.unlocked, record=given[profile], settle=wanted)
            for profile, wanted in settle.items()}
        for profile, answer in zip(settling, checker.ask(settling.values())):
            # what a process that finds the file broken falls back to is Hermes' newest good copy of it, which Hermes 1.0.1
            # and newer no longer write by themselves (hermes_api.keep_good_copy): the checker keeps one of every member
            # profile this run prepared, written now or already as wished
            done = answer.settled or {}
            why = done.get("why") or (answer.check.problems[0] if answer.unfinished is not None else None)
            if why and written[profile]:
                # nothing was written where the checker says it did not get to it; the file tells about a write that raised,
                # or whose process was ended
                as_it_was = done.get("tried") is False or not done.get("replaced") and _as_it_was(
                    hermes_api.profile_home(profile, root), settle[profile]["file"])
                why = f"config.yaml was not written as planned ({why})" if as_it_was or answer.unfinished is None else \
                    f"config.yaml was written, but whether it is as planned is not known ({why})"
                unprepared[profile] = why
                report.problems.append(f"profile {profile!r}: {why}; the servers that use it are not let in and no "
                                       "new route leads there")
                checks[profile] = ProfileCheck(profile, (why,))
                if as_it_was:
                    # nothing was written there: the ledger claims nothing, and the report counts no change (one written
                    # but not read back as written, or left changed by a write that raised or was ended, keeps both)
                    failed.append(profile)
                    report.changes = [c for c in report.changes if c.profile != profile or c.key == "workspace"]
                continue
            if why or settle[profile]["check"]:           # else nothing changed since the check of step 1
                checks[profile] = ProfileCheck(profile, (why,)) if why else answer.check
            if done.get("replaced"):
                report.written.append(profile)
            if done.get("note"):
                report.notes.append(f"{profile}: {done['note']}; should its config.yaml break, Hermes may serve an older "
                                    "copy of it until the file is fixed")
        if failed:
            # a file that was not replaced keeps the plugin's record of it from before the run (its working directory as
            # this run left it): the ledger claims nothing this run did not write there; a file replaced that does not
            # read back keeps the claim, as after a failed write of step 5
            for profile in failed:
                recorded = (led.get("files") or {}).get(profile)
                for ledger in (work, early_work):
                    if recorded is None:
                        ledger["files"].pop(profile, None)
                    else:
                        ledger["files"][profile] = copy.deepcopy(recorded)
            on_disk = ledger_mod.intent(led, early_work)
            ledger_mod.save(data_dir, on_disk)

        # The fronts of the profiles whose turns run in a second Hermes: written now like their profiles, inert until a
        # route leads there, and one that cannot be written lets nobody in (``check_of`` finds it unlike what it should be).
        fronts_wanted = set()
        for name, profile in sorted(desired.behind.items()):
            wanted = second_front.unlike(profile, root)
            if wanted and dry_run:
                fronts_wanted.add(name)
            elif wanted:
                try:
                    second_front.write(profile, root)
                    report.written.append(name)
                except Exception as exc:  # noqa: BLE001 -- fail closed for the profile, not for the whole run
                    report.problems.append(f"profile {name!r}, the front of {profile!r}: {_problem_text(exc)}; the servers "
                                           "that use it are not let in")
                    continue
            report.changes += [Change(name, path, "front") for path in wanted]
            report.notes += [f"{profile}: {note}" for note in second_needs.notes(root)]

        def check_of(name: str) -> ProfileCheck:
            if name not in checks and name in desired.behind:
                behind = check_of(desired.behind[name])
                wrong = [] if name in fronts_wanted else second_front.problems(desired.behind[name], root)
                checks[name] = ProfileCheck(name, behind.problems + tuple(second_needs.stops(root)) + tuple(wrong))
            if name not in checks:
                try:
                    checks[name] = check(name) if check else ruled_out(name, root) or checker.ask(
                        [checker.question(name, root, desired.unlocked)])[0].check
                except Exception as exc:  # noqa: BLE001 -- fail closed for the profile, not for the whole run
                    checks[name] = failed_check(name, exc)
            return checks[name]

        # 2. admission: which servers' members may be let in now
        env_blocks, env_notes = env_problems(env, desired.caps)
        report.notes += env_notes
        for name in ("group_user_allowed_commands", "user_allowed_commands"):
            for path in docpath.discord_places(default_doc, name):
                listed = docpath.read_list(docpath.get(default_doc, path)[1])[0]
                if listed:
                    report.notes.append(f"discord {name} lets everyone Hermes admits run: {', '.join(listed)} "
                                        "(the plugin does not change it)")
        route_times = work.setdefault("routes", {})
        previously_admitted = set(work.get("admitted") or [])
        current_routes = {e.get("name"): e for e in own_routes(default_doc)}
        wanted_routes = {e["name"]: e for e in routes(desired)}
        admitted: set[str] = set()
        depends: dict[str, set[str]] = {}    # server -> the profiles its admission was decided on
        for server in desired.servers:
            if not server.wants_admission:
                if server.state == "pending":
                    report.pending[server.guild_id] = "waiting for an operator to finish the activation"
                continue
            why = []
            if not desired.operators:
                # Without an operator the admin lists would be empty, and an empty admin list turns Hermes'
                # command gating off (gateway/slash_access.py): nobody is let in then.
                why.append("no operator is configured (plugins.entries.ctx_discord_policy.settings.operators)")
            member_check = check_of(server.member_profile)
            if not member_check.ok:
                why.append(f"member profile {server.member_profile!r}: " + "; ".join(member_check.problems))
            general = desired.general_profile
            if general and general != server.member_profile:
                # Everyone the bot admits without a server route of their own runs there (the catch-all route).
                general_check = check_of(general)
                if not general_check.ok:
                    why.append(f"general member profile {general!r} (the catch-all route's target): "
                               + "; ".join(general_check.problems))
            # Hermes reads routes when the gateway starts: until it restarts, it routes the server's members (and
            # everyone the catch-all route takes) to the profiles those routes named then, whatever the store names
            # now. Each must pass, as the profiles named now must, on every run; one that fails keeps the server out
            # while it fails (until the restart, or a later run that finds it passing), also a server let in before,
            # whose route's start time then decides again, as for a new route.
            running = routed_profiles(led, start, routes={members_route_name(server.guild_id), route_name("catch-all")},
                                      follows_config=desired.caps.routes_follow_config, now=now)
            depends[server.guild_id] = {server.member_profile, server.owner_profile, *running} | ({general} - {None})
            for former in sorted(running - {server.member_profile, general}):
                former_check = check_of(former)
                if not former_check.ok:
                    why.append(f"the running gateway routes members to profile {former!r} until it restarts, and "
                               f"that profile fails its check ({'; '.join(former_check.problems)}); restart the "
                               "gateway, then finish")
            if server.owner_profile in unprepared:
                why.append(f"operators' profile {server.owner_profile!r}: {unprepared[server.owner_profile]}")
            why += env_blocks
            why += _foreign_route_problems(default_doc, server.guild_id, checks, check_of, set(desired.operators))
            if not server.member_roles:
                why.append("no member role chosen")
            for role in server.member_roles:
                if outside.get(role) == "discord.allowed_roles":
                    # Members would be let in by that entry, not by the plugin's: pausing could not take them out.
                    why.append(f"role {role} is already in discord.allowed_roles and was not written by the plugin: "
                               "its members are let in by that entry, and pausing could not take them out; remove "
                               "it there, then finish")
            if not why and server.guild_id not in previously_admitted:
                # The route that takes the server's members to their profile: its own, or the catch-all route
                # (desired.routes writes a server's own route only where it differs from the catch-all).
                name = members_route_name(server.guild_id)
                own = name in wanted_routes
                name = name if own else route_name("catch-all")
                record = route_times.get(name) or {}
                in_file = current_routes.get(name)
                if not (same(record.get("entry"), in_file) and same(in_file, wanted_routes.get(name))):
                    why.append(("the server's route" if own else "the catch-all route, which takes the server's "
                                "members to the general member profile,")
                               + " is new or changed and takes effect at the next gateway start; restart the "
                                 "gateway, then finish")
                else:
                    ok, reason = in_force(record.get("written_at"), start,
                                          follows_config=desired.caps.routes_follow_config, now=now)
                    if not ok:
                        why.append(reason)
            if not why and start.pid is not None:
                # Whenever a gateway runs, not only at first admission: one that does not multiplex (or does
                # not serve the member profile) ignores the routes. With no gateway running, an admission
                # given earlier stays; a new one needs a running gateway anyway (in_force).
                served, reason = start.serves(server.member_profile)
                if not served:
                    why.append(reason)
            if why:
                report.pending[server.guild_id] = "; ".join(why)
            else:
                admitted.add(server.guild_id)

        # 3. the default profile; no new or changed route into a profile that could not be prepared (the route
        # in the file stays as it is); refuse a new or changed route into a profile that is not narrow
        default = default_wish(desired, admitted)
        if unprepared and default.routes:
            kept = []
            for entry in default.routes:
                if desired.behind.get(entry["profile"], entry["profile"]) not in unprepared \
                        or same(current_routes.get(entry["name"]), entry):
                    kept.append(entry)
                    continue
                if entry["name"] in current_routes:
                    kept.append(dict(current_routes[entry["name"]]))
                report.problems.append(f"route {entry['name']} into profile {entry['profile']!r} is not written: "
                                       "that profile could not be prepared")
                report.unwritten_routes.append(entry["name"])
            default.routes = kept
        refusals = []
        for entry in default.routes or []:
            target = entry["profile"]
            if target == "default" or entry.get("user_id") or target in desired.owner_profiles():
                continue
            result = check_of(target)
            if not result.ok and not same(current_routes.get(entry["name"]), entry):
                refusals.append(f"route {entry['name']} would send members to profile {target!r}: "
                                + "; ".join(result.problems))
        if refusals:
            if not dry_run:
                # Taking members out always works: the removals of the default profile's admission entries are
                # written before the run is refused (nothing else is: no route; the member profiles written in step 1b
                # only narrow).
                try:
                    refusals += _removals_only(root, data_dir, on_disk, led, default, admitted)
                except Exception as exc:  # noqa: BLE001 -- the refusal and this failure both reach the operator
                    refusals.append(f"default: the removals could not be written either ({_problem_text(exc)})")
            raise Refused(refusals)
        try:
            changes = reconcile(default_doc, ledger_mod.file_entry(work, "default"), default)
        except docpath.Conflict as exc:
            raise Refused([f"default profile: {exc}; the default profile is not written"]) from exc
        opens = None if open_admission else opening(root, default_doc, changes)
        if opens:
            raise Refused([f"the member roles are not taken out: {opens}. The default profile is not written; with the plugin "
                           "loaded, the members of a server the policy does not let in are dropped meanwhile"])
        if changes:
            planned.append(("default", default_doc, default, changes))
            report.changes += changes
        if dry_run:
            report.default_doc = default_doc
        report.admitted = sorted(admitted)
        _name_allowlisted(report, desired, outside, admitted, unrouted)
        _name_orphans(report, hold, outside)
        report.restart_needed = any(c.key in RESTART_KEYS for c in report.changes
                                    if c.key != "profile_routes" or _routing_changed(current_routes, default))
        if dry_run:
            return report

        # 4. intent: the ledger first (a route changed now counts as never written until it reads back); a route
        # kept only because the ledger did not know it gets no record, so it stays held run after run
        changed_routes = [n for n in _changed_routes(route_times, current_routes, default)
                          if n not in hold.unrecorded]
        for name in changed_routes:
            route_times[name] = {"written_at": None, "entry": _entry_of(default, name)}
        wanted_names = {e["name"] for e in (default.routes or [])}
        for name in list(route_times):
            if name not in wanted_names:
                route_times.pop(name, None)
        if not wanted_names and current_routes:
            work["routes_removed_at"] = None
        work["admitted"] = sorted(admitted)
        # What this run writes for each server it lets in (``ledger.ADMISSION``): the withdrawal takes that out, also
        # after a later change the store records but no apply wrote.
        applied = {s.guild_id: {"roles": sorted(set(s.member_roles)), "channels": sorted(set(s.conversation_channels))}
                   for s in desired.servers if s.guild_id in admitted and s.wants_admission}
        if applied:
            work[ledger_mod.ADMISSION] = applied
        else:
            work.pop(ledger_mod.ADMISSION, None)
        if any(profile == "default" for profile, *_rest in planned):
            # Members' routes this write replaces or takes out: their former targets count as routed
            # (manage.serves_members) from now on, without a time while the route may still stand in the file (the
            # write fails, or the process ends before it is done), through a retry, until a run's write is done.
            work["retired"] = list(work.get("retired") or ()) + retired_targets(led, default.routes, None, changed_routes)
        ledger_mod.prune(work)
        intent = ledger_mod.intent(led, work)
        ledger_mod.save(data_dir, intent)

        # 5. write in order (operator profiles, default; the member profiles were written in step 1b), read each back
        replaced: set[str] = set()
        writing = ""
        before = None
        try:
            for profile, doc, wish, changes in planned:
                home = hermes_api.profile_home(profile, root)
                if not any(c.key != "workspace" for c in changes):
                    continue
                writing, before = profile, _signature(home)
                hermes_api.write_config_raw(home, doc)
                replaced.add(profile)
                problems = verify(hermes_api.read_config_raw(home), wish)
                if problems:
                    raise Refused([f"{profile}: config.yaml does not read back as written: {'; '.join(problems)}"])
                report.written.append(profile)
        except Exception as failure:
            if "default" not in replaced and (writing != "default" or _as_it_was(root, before)):
                # Admission lives in the default profile's file only, and that file is as it was: so is which servers'
                # members it lets in. Where the failed write left it changed (:func:`_as_it_was`), the intent stands: the
                # servers let in before and those this run was to let in, which the withdrawal's timer then watches.
                intent["let_in"] = sorted(ledger_mod.let_in(led))
                with contextlib.suppress(Exception):
                    ledger_mod.save(data_dir, intent)
            if writing in ("", "default"):
                raise
            # An operators' profile was not written as planned: the planned default file is not written
            # (it may let in members of servers that use that profile), its removals are, without the servers that
            # depend on that profile or on one the run did not get to: taking members out always works.
            unwritten = {writing} | {p for p, _doc, _wish, changes in planned if p != "default" and p not in replaced
                                     and any(c.key != "workspace" for c in changes)}
            kept = {g for g in admitted if not depends.get(g, set()) & unwritten}
            try:
                notes = _removals_only(root, data_dir, intent, led, default_wish(desired, kept), kept)
            except Exception as again:  # noqa: BLE001 -- both failures reach the operator
                notes = [f"default: the removals could not be written either ({_problem_text(again)})"]
            if not notes:
                raise
            if isinstance(failure, hermes_api.ConfigNotWritable):
                raise hermes_api.ConfigNotWritable("; ".join([str(failure)] + notes)) from failure
            raise Refused([f"profile {writing!r}: {_problem_text(failure)}"] + notes) from failure
        stamp = now()
        # The routes stand in the file as this run wants them: a former target without a time gets this write's (a
        # gateway started after it no longer has the route); those the running gateway may still have stay.
        former = [dict(r, until=stamp) if isinstance(r, dict) and r.get("until") is None else r
                  for r in work.pop("retired", None) or ()]
        retired = still_routed(former, start, follows_config=desired.caps.routes_follow_config, now=now)
        if retired:
            work["retired"] = retired          # members' routes the running gateway still has (manage.serves_members)
        for name in changed_routes:
            route_times[name] = {"written_at": stamp, "entry": _entry_of(default, name)}
        if "routes_removed_at" in work and work["routes_removed_at"] is None:
            work["routes_removed_at"] = stamp
        work["let_in"] = sorted(admitted)
        # A run of this version went through: the withdrawal of dsp.managed.withdraw may act from now on. A server
        # it withdrew that this run lets in again, or that is no longer configured, leaves its record. The running
        # version, also where another is installed (report.installed_version): its check runs here until the restart;
        # the installed version's code has not applied, so its check must not act on this run.
        work[ledger_mod.ARMED_AFTER] = {"version": __version__, "at": stamp}
        configured = {s.guild_id for s in desired.servers}
        withdrawn = {g: r for g, r in ledger_mod.withdrawn(work).items() if g in configured and g not in admitted}
        if withdrawn:
            work[ledger_mod.WITHDRAWN] = withdrawn
        else:
            work.pop(ledger_mod.WITHDRAWN, None)
        ledger_mod.save(data_dir, work)
        report.let_in = sorted(admitted)
    return report


def opening(root: Path, doc: Any, changes: list[Change]) -> Optional[str]:
    """Why the default profile's file must not become ``doc``, whose ``changes`` take a role out of the allowlist: Hermes
    would then let everyone in, or cannot be asked (:func:`.admission.ask`). None where it may, and where no role goes:
    nothing else the plugin writes there lets anyone in."""
    if not any(change.key == ROLES_KEY and change.kind != "add" for change in changes):
        return None
    return admission.ask(root, doc).opens


def _removals_only(root: Path, data_dir: Path, saved: dict, led: dict, wish: FileWish,
                   admitted: set[str]) -> list[str]:
    """Write the default profile with only the removals ``wish`` asks for in its admission lists
    (:func:`take_out` of every entry the plugin owns there that ``wish`` no longer names), from a fresh read
    (:func:`write_default`); then save the ledger ``saved`` (what is on disk now: ``led`` or the run's intent) with
    the default profile's record as ``led`` (the ledger before the run: that file is as it was) has it after the
    removals, and only the servers in ``admitted`` as let in. Returns what to tell the operator."""
    remove = {key: owned(led, key) - set(wish.lists.get(key) or ()) for key in ADMISSION_KEYS}
    base = ledger_mod.file_entry(ledger_mod.clone(led), "default")
    result: dict[str, dict] = {}

    def edit(doc: Any) -> list[Change]:
        entry = copy.deepcopy(base)
        changes = take_out(doc, entry, remove)
        opens = opening(root, doc, changes)
        result.update(entry=entry, opens=opens)
        return [] if opens else changes

    done = write_default(root, edit)
    if result.get("opens"):
        # Not written: the ledger stays as it is on disk (``saved``), so the servers stay let in and are checked again.
        return [f"default: the removals are not written: {result['opens']}"]
    final = ledger_mod.clone(saved)
    final.setdefault("files", {})["default"] = result.get("entry", base)
    final["let_in"] = sorted(ledger_mod.let_in(led) & admitted)
    final["admitted"] = sorted(set(led.get("admitted") or ()) & admitted)
    records = {g: r for g, r in ledger_mod.admission(final).items() if g in set(final["let_in"])}
    if records:
        final[ledger_mod.ADMISSION] = records
    else:
        final.pop(ledger_mod.ADMISSION, None)
    ledger_mod.prune(final)
    unsaved = []
    if final != saved:
        try:
            ledger_mod.save(data_dir, final)
        except ledger_mod.LedgerNotSaved as exc:            # the file is written by now: the record on disk claims more
            unsaved = [f"the plugin's record of it ({ledger_mod.FILENAME}) {exc.reason}"]
    if not done.written:
        return unsaved
    return ["default: written with removals only, so members of the servers this run does not let in are out of "
            "Hermes' allowlist all the same: " + "; ".join(c.line() for c in done.changes)] + unsaved


def _problem_text(exc: BaseException) -> str:
    return "; ".join(exc.problems) if isinstance(exc, Refused) else str(exc)


@dataclass
class _Hold:
    desired: Desired
    unrouted: list[Server] = field(default_factory=list)   # dormant servers it could not keep routed
    orphans: list[str] = field(default_factory=list)       # servers kept routed for their orphaned routes
    orphans_lost: list[str] = field(default_factory=list)  # servers with orphaned routes it could not keep routed
    unrecorded: set[str] = field(default_factory=set)      # route names kept only as orphans: no ledger record
    base: bool = False             # the base held for an orphaned catch-all route alone (no server to keep it)
    base_lost: bool = False        # an orphaned catch-all route alone it could not keep (no member profile for it)


def _orphaned(default_doc: Any, led: dict) -> list[dict]:
    """The plugin's routes in the default profile's file, named as :func:`~.desired.routes` names them, that the
    ledger has no record of (it was lost or replaced): orphaned. A route of another scheme, such as plugin 3.x's,
    is never orphaned (``migrate`` replaces it)."""
    known = set(led.get("routes") or {})
    return [e for e in own_routes(default_doc) if scheme_parts(e.get("name")) and e.get("name") not in known]


def _orphaned_servers(orphaned: list[dict], routed: set[str]) -> list[Server]:
    """The servers of orphaned routes other than ``routed``: the guild from the route's name, the member profile
    from its members route, the operators' profile from its operator routes."""
    members: dict[str, str] = {}
    owners: dict[str, str] = {}
    for entry in orphaned:
        parts = scheme_parts(entry.get("name")) or ()
        if parts[:1] != ("server",) or parts[1] in routed:
            continue
        if parts[2] == "members":
            members[parts[1]] = str(entry.get("profile") or "")
        else:
            owners.setdefault(parts[1], str(entry.get("profile") or "default"))
    return [Server(guild_id=g, state="paused", member_profile=members.get(g, ""),
                   owner_profile=owners.get(g, "default")) for g in sorted(set(members) | set(owners))]


def _hold(desired: Desired, default_doc: Any, outside: dict[str, str], led: dict) -> _Hold:
    """Keep the routes of a server the plugin would no longer route while Hermes' allowlist may hold its member
    role by an entry the plugin cannot take out: without its routes and the catch-all route, that role's holders
    would run in the default profile after the next restart. Such a server is kept as paused (its routes and the
    plugin's base, no admission):

    * a server the store knows (deactivated, or without a member profile) while the allowlist holds its member
      role by such an entry;
    * a server whose routes stand in the file without a record in the ledger (orphaned: the ledger was lost or
      replaced, with the store, so nobody knows the member role) while the allowlist (or
      ``DISCORD_ALLOWED_ROLES``) holds any entry the ledger does not own. Their routes get no ledger record, so
      they stay held until no such entry is left;
    * with no such server, the plugin's catch-all route standing in the file without a record in the ledger while
      the allowlist holds any entry the ledger does not own: a server on the general member profile whose members
      are not let in has no route of its own (``desired.routes``; one let in has its members' route, the trace the
      bullet above follows), so that route is the only trace of it. The plugin's base is held
      (``Desired.base_held``), unrecorded, until no such entry is left.

    A server it cannot route (no member profile and no general member profile, from the store or the catch-all
    route) is left out; the report says so."""
    held = [s for s in desired.dormant if any(r in outside for r in s.member_roles)]
    orphaned = _orphaned(default_doc, led) if outside else []
    lone = _orphaned_servers(orphaned, {s.guild_id for s in desired.servers + tuple(held)})
    catch_all = route_name("catch-all")
    base = not desired.servers and any(e.get("name") == catch_all for e in orphaned)
    if not held and not lone and not base:
        return _Hold(desired)
    general = desired.general_profile or next(
        (str(e.get("profile")) for e in own_routes(default_doc) if e.get("name") == catch_all
         and e.get("profile")), None)
    owners = set(desired.owner_profiles()) | {"default"}
    promoted, unrouted = [], []
    for server in held + lone:
        # a profile chosen for operators since is no member profile: then the general member profile
        member = next((p for p in (server.member_profile, general) if p and p not in owners), None)
        if not (member and general) or general in owners:
            unrouted.append(server)
            continue
        promoted.append(replace(server, state="paused", member_profile=member))
    members = {s.member_profile for s in list(desired.servers) + promoted} | {general}
    promoted = [replace(s, owner_profile="default") if s.owner_profile in members else s for s in promoted]
    routable = bool(general) and general not in owners
    lone_ids = {s.guild_id for s in lone}
    kept = replace(desired, general_profile=general, servers=desired.servers + tuple(promoted),
                   base_held=base and routable, held=frozenset(s.guild_id for s in promoted))
    without = replace(kept, servers=desired.servers + tuple(s for s in promoted if s.guild_id not in lone_ids),
                      base_held=False, held=frozenset(s.guild_id for s in promoted if s.guild_id not in lone_ids))
    unrecorded = ({str(e.get("name")) for e in orphaned} & {e["name"] for e in routes(kept)}) \
        - {e["name"] for e in routes(without)}
    return _Hold(kept, unrouted=[s for s in unrouted if s.guild_id not in lone_ids],
                 orphans=sorted(s.guild_id for s in promoted if s.guild_id in lone_ids),
                 orphans_lost=sorted(s.guild_id for s in unrouted if s.guild_id in lone_ids), unrecorded=unrecorded,
                 base=base and routable and not promoted, base_lost=base and not routable and not promoted)


def _name_orphans(report: Report, hold: _Hold, outside: dict[str, str]) -> None:
    """Say why orphaned routes stay (or why they could not)."""
    if not (hold.orphans or hold.orphans_lost or hold.base or hold.base_lost):
        return
    by_place: dict[str, list[str]] = {}
    for role, where in outside.items():
        by_place.setdefault(where, []).append(role)
    entries = "; ".join(f"{', '.join(sorted(roles))} in {where}" for where, roles in sorted(by_place.items()))
    places = " and ".join(sorted(by_place))

    def head(servers: list[str]) -> str:
        which = f"server {', '.join(servers)}" if servers else "the catch-all route"
        return (f"config.yaml holds routes of the plugin that its record (managed.json) does not know ({which}), "
                f"and Hermes' Discord allowlist holds entries the plugin did not write ({entries})")

    restore = "(or restore plugin-data/ctx_discord_policy from a backup), then apply"
    if hold.orphans:
        report.problems.append(f"{head(hold.orphans)}: the routes stay, with the catch-all route and "
                               "multiplex_profiles, while it holds any such entry, as each may be a member role whose "
                               "holders would run in the default profile without them. Take the member roles out of "
                               f"{places} by hand {restore}")
    if hold.base:
        report.problems.append(f"{head([])}: the catch-all route stays, with the operators' routes and "
                               "multiplex_profiles, while it holds any such entry, as each may be a member role whose "
                               "holders the catch-all route takes to a member profile and who would run in the "
                               f"default profile without it. Take the member roles out of {places} by hand {restore}")
    if hold.orphans_lost:
        report.problems.append(f"{head(hold.orphans_lost)}, and there is no catch-all route or general member "
                               "profile to keep those servers routed: the holders of a member role among them run "
                               f"in the default profile. Take the member roles out of {places} by hand now {restore}")
    if hold.base_lost:
        report.problems.append(f"{head([])}, and the catch-all route leads to a profile chosen for operators, so it "
                               "cannot be kept: the holders of a member role among them run in the default profile. "
                               f"Take the member roles out of {places} by hand now {restore}")


def _name_allowlisted(report: Report, desired: Desired, outside: dict[str, str], admitted: set[str],
                      unrouted: list[Server]) -> None:
    """Fill ``report.allowlisted`` and say, for a server the policy does not let in, that Hermes does."""
    held = {s.guild_id for s in desired.dormant}
    for server in list(desired.servers) + unrouted:
        if server.guild_id in admitted:
            continue
        hit = sorted(r for r in server.member_roles if r in outside)
        if not hit:
            continue
        report.allowlisted[server.guild_id] = hit
        where = "; ".join(f"{r} in {outside[r]}" for r in hit)
        if server in unrouted:
            report.problems.append(f"server {server.guild_id}: Hermes lets the holders of its member role in ({where}), "
                                   "an entry the plugin did not write and cannot take out, and there is no member "
                                   "profile to route them to: they run in the default profile. Remove it there by "
                                   "hand now")
        elif server.guild_id in held:
            report.problems.append(f"server {server.guild_id} is not active in the policy, but Hermes lets the holders "
                                   f"of its member role in ({where}): the plugin did not write that entry and cannot "
                                   "take it out, so the server's routes stay and they run in its member profile. "
                                   "Remove it there by hand, then apply again")
        elif server.state != "active":     # an active server's pending reason says it already
            report.problems.append(f"server {server.guild_id} is {server.state}, but Hermes lets the holders of its "
                                   f"member role in all the same ({where}): the plugin did not write that entry and "
                                   "cannot take it out. Remove it there by hand, then apply again")


def _to_create(home: Path) -> list[str]:
    """The folders :func:`workspace.create` makes for ``home`` now (outermost first)."""
    parent = Path(home) / workspace.DIRNAME
    return ([] if parent.exists() or parent.is_symlink() else [str(parent)]) + [str(parent / workspace.NAME)]


def _claim_workspace(entry: dict, home: Path) -> None:
    """Claim in a profile's ledger ``entry`` the folders :func:`workspace.create` is about to make for ``home``."""
    record = entry.setdefault("workspace", {"path": workspace.path(home), "created": []})
    record["created"] = sorted(set(record.get("created") or ()) | set(_to_create(home)))


def _create_workspace(data_dir: Path, led: dict, work: dict, profile: str, home: Path) -> Optional[str]:
    """Create the working directory of member profile ``profile`` now. Claimed first in the ledger on disk (a crash
    leaves a claim the next run or ``release`` checks, never a folder the plugin would not know as its own), then
    owned as what the ledger claimed before (``led``) and what this attempt made, also when it fails: a folder made by
    someone else in between is not claimed, so ``release`` never takes it away. ``led`` and ``work`` carry the
    ownership on. Returns why it cannot be created, or None."""
    prior = set((ledger_mod.file_entry(led, profile).get("workspace") or {}).get("created") or ())
    claim = ledger_mod.clone(led)
    _claim_workspace(ledger_mod.file_entry(claim, profile), home)
    _save_pruned(data_dir, claim)
    made: list[str] = []
    why = None
    try:
        workspace.create(home, made)
    except OSError as exc:
        why = f"its working directory cannot be created: {exc}"
    owned = sorted(prior | set(made))
    for ledger in (led, work):
        entry = ledger_mod.file_entry(ledger, profile)
        if owned:
            entry["workspace"] = {"path": workspace.path(home), "created": owned}
        else:
            entry.pop("workspace", None)
    _save_pruned(data_dir, led)
    return why


def _save_pruned(data_dir: Path, ledger: dict) -> None:
    saved = ledger_mod.clone(ledger)
    ledger_mod.prune(saved)
    ledger_mod.save(data_dir, saved)


def _routing_changed(current_routes: dict, default: FileWish) -> bool:
    """Whether the plugin's routes this run writes route anyone differently from those in the file: a members' route
    of a server on the general member profile only traces its member role (``desired.routes``) and routes as the
    catch-all route does, so adding or removing one needs no gateway restart."""
    def routing(entries: dict) -> dict:
        general = (entries.get(route_name("catch-all")) or {}).get("profile")

        def traces(name: Any, entry: dict) -> bool:
            parts = scheme_parts(name) or ()
            return parts[:1] == ("server",) and parts[2:] == ("members",) and entry.get("profile") == general
        return {name: entry for name, entry in entries.items() if not traces(name, entry)}

    return not same(routing(current_routes), routing({e["name"]: e for e in default.routes or []}))


def _entry_of(wish: FileWish, name: str) -> dict:
    return next(dict(e) for e in wish.routes or [] if e["name"] == name)


def _changed_routes(route_times: dict, current_routes: dict, default: FileWish) -> list[str]:
    """The plugin's routes this run writes anew: content differs from the file or from the ledger, or the
    ledger has no verified write time for it (counted as written now, so it waits for the next restart)."""
    out = []
    for entry in default.routes or []:
        record = route_times.get(entry["name"]) or {}
        if (not same(current_routes.get(entry["name"]), entry) or not same(record.get("entry"), entry)
                or record.get("written_at") is None):
            out.append(entry["name"])
    return out


def release_profiles(*, root: Optional[Path] = None, start: Optional[GatewayStart] = None,
                     now: Optional[Callable[[], float]] = None, dry_run: bool = False) -> Report:
    """Give back what the plugin wrote into member and operator profiles. Only once the plugin has no route
    in the configuration and the running gateway started after they were removed (none can be in force)."""
    root = Path(root) if root is not None else hermes_api.default_root()
    now = now or hermes_api.now
    report = Report(dry_run=dry_run)
    data_dir = hermes_api.plugin_data_dir(root)
    with (configuration_lock(root) if not dry_run else contextlib.nullcontext()):
        work = ledger_mod.load(data_dir)
        if own_routes(hermes_api.read_config_raw(root)):
            raise Refused(["the plugin still has routes in config.yaml; deactivate every server first (a "
                           "server's routes also stay while Hermes' allowlist holds its member role by an entry the "
                           "plugin did not write: `apply` names it; remove it by hand, then apply)"])
        removed = work.get("routes_removed_at")
        start = start if start is not None else gateway_start(root)
        if removed is not None or "routes_removed_at" in work:
            ok, reason = in_force(removed, start, now=now)
            if not ok and (start.unnamed or start.pid is not None):
                raise Refused([f"routes of the plugin may still be in force in the running gateway: {reason}"])
        for profile in sorted(p for p in work.get("files", {}) if p != "default"):
            home = hermes_api.profile_home(profile, root)
            if not hermes_api.profile_exists(profile, root):
                work["files"].pop(profile, None)
                continue
            recorded = copy.deepcopy(ledger_mod.file_entry(work, profile))
            entry = ledger_mod.file_entry(work, profile)
            writing, before = False, None
            try:
                doc = hermes_api.read_config_raw(home)
                changes = reconcile(doc, entry, FileWish(profile))
                if changes and not dry_run:
                    writing, before = True, _signature(home)
                    hermes_api.write_config_raw(home, doc)
                    report.written.append(profile)
            except (hermes_api.ConfigNotWritable, ValueError) as exc:      # docpath.Conflict is a ValueError
                # one profile that cannot be read or written keeps its record, for the next release; the others go on
                work["files"][profile] = recorded
                left = "the file was changed all the same, in full or in part" \
                    if writing and not _as_it_was(home, before) else "what the plugin wrote there stays"
                report.problems.append(f"profile {profile!r}: {hermes_api.shown(exc)}; {left}, run release again once that "
                                       "is fixed")
                continue
            report.changes += changes
            # the working directory goes after the file that names it
            record = entry.get("workspace")
            if record:
                report.changes.append(Change(profile, "workspace", "rmdir", before=record.get("path")))
                if not dry_run:
                    kept = workspace.remove(home, list(record.get("created") or ()))
                    if kept:
                        report.changes.append(Change(profile, "workspace", "drift", after=kept))
                    entry.pop("workspace", None)
        if not dry_run:
            ledger_mod.prune(work)
            try:
                ledger_mod.save(data_dir, work)
            except ledger_mod.LedgerNotSaved as exc:
                given = [f"given back before that: the config.yaml of {_named(report.written)}"] if report.written else []
                exc.add("; ".join(["", *given, "run release again once that is fixed", *report.problems]))
                raise
    return report
