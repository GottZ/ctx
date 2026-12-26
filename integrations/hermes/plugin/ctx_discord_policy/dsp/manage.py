"""Operator actions: change the plugin's state of a server, then bring Hermes' configuration to it.

One door for the CLI and ``/policy``. Every function takes the operator's identity (``by``) and does two things
in this order: the policy store records the wish (state, member role, profiles), then
:func:`dsp.managed.apply.apply` writes what Hermes needs and reports what is still pending (a restart, a check
that fails). Callers must have checked that ``by`` is an operator; nothing here grants authority.
:func:`preview` answers what such an action would write, on a copy of the store, and writes nothing.
"""

from __future__ import annotations

import contextlib
import copy
import json
import os
import threading
import time
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Callable, Iterable, Optional

from . import capabilities, config, hermes_api
from .managed import admission, checker, docpath, restricted
from .managed.apply import Refused, Report, apply, configuration_lock, environment, opening, release_profiles
from .managed.desired import Desired, Server, route_name
from .managed.liveness import gateway_start
from .managed.reconcile import own_routes
from .managed.restricted import ProfileCheck
from .second import front
from .second import profiles as second_profiles
from .store import ops
from .store.file import OK, PolicyStore, Snapshot, StoreError, _write_atomic
from .store.schema import GENERAL_PROFILE_KEY, PURGED_KEY, guild_defaults, validate_document

STORE_NAME = "policy.json"
BOT_FILE = "bot.json"
CONFIGURED = ("pending", "active", "paused")


def store_path(root: Optional[Path] = None) -> Path:
    return hermes_api.plugin_data_dir(root) / STORE_NAME


_STORES: dict[str, PolicyStore] = {}
_STORES_LOCK = threading.Lock()


def store(root: Optional[Path] = None) -> PolicyStore:
    """The policy store of ``root``: one object per resolved store path and process, so every reader (the hooks,
    the listener, the CLI, ``/policy``, the settings page) shares its snapshot cache, which follows the file
    (:meth:`PolicyStore.read`: parsed again whenever the file's signature changes)."""
    path = store_path(root)
    key = os.path.realpath(path)
    with _STORES_LOCK:
        found = _STORES.get(key)
        if found is None:
            found = _STORES[key] = PolicyStore(path)
        return found


# ── which bot ────────────────────────────────────────────────────────────────────────────────────────

def record_bot(application_id: str, root: Optional[Path] = None) -> None:
    """Called by the gateway when the default profile's Discord bot connects: the CLI then knows its id."""
    _write_atomic(hermes_api.plugin_data_dir(root) / BOT_FILE,
                  {"application_id": str(application_id), "seen_at": time.time()})


def known_bot(root: Optional[Path] = None) -> Optional[str]:
    path = hermes_api.plugin_data_dir(root) / BOT_FILE
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    value = str(data.get("application_id") or "") if isinstance(data, dict) else ""
    return value or None


def resolve_bot(snapshot: Snapshot, explicit: Optional[str], root: Optional[Path] = None) -> str:
    if explicit:
        return str(explicit)
    bots = sorted((snapshot.data.get("bots") or {}).keys())
    if len(bots) == 1:
        return bots[0]
    seen = known_bot(root)
    if seen:
        return seen
    if not bots:
        raise ValueError("no bot known yet: start the gateway once (it records the bot's id), or pass --bot")
    raise ValueError(f"several bots in the policy store ({', '.join(bots)}); pass --bot")


# ── what Hermes' configuration should hold ───────────────────────────────────────────────────────────

@dataclass(frozen=True)
class Plan:
    desired: Desired
    skipped: dict[str, str]          # server -> why it gets no routes (no member profile)


def plan_for(snapshot: Snapshot, bot_id: str, *, root: Optional[Path] = None,
             caps: Optional[capabilities.Capabilities] = None) -> Plan:
    bot = (snapshot.data.get("bots") or {}).get(str(bot_id)) or {}
    general = bot.get(GENERAL_PROFILE_KEY)
    operators = tuple(sorted(config.operators(root or hermes_api.default_root())))
    unlocked = config.member_profile_keys(root or hermes_api.default_root())
    servers, skipped, dormant = [], {}, []
    # Members of a profile that is switched on are routed to its front, and their turns run behind it (dsp.second).
    fronts = {name: second_profiles.front_name(name) for name in second_profiles.chosen(root or hermes_api.default_root())}
    general = fronts.get(general, general)
    for guild_id, guild in sorted((bot.get("guilds") or {}).items()):
        state = guild.get("state")
        profiles = guild.get("profiles") or {}
        members = profiles.get("members") or general
        members = fronts.get(members, members)
        role = (guild.get("admission") or {}).get("member_role")
        if state not in CONFIGURED or not members:
            if state in CONFIGURED:
                skipped[guild_id] = "no member profile chosen (and no general member profile)"
            if role:
                dormant.append(Server(guild_id=guild_id, state=str(state or "unbound"), member_profile=members or "",
                                      owner_profile=profiles.get("operators") or "default", member_roles=(role,)))
            continue
        conversation = guild.get("conversation") or {}
        servers.append(Server(
            guild_id=guild_id, state=state, member_profile=members,
            owner_profile=profiles.get("operators") or "default",
            member_roles=(role,) if role else (),
            conversation_channels=tuple(conversation.get("ambient_channels") or ()),
            excluded_channels=tuple(conversation.get("excluded_channels") or ()),
            wake_names=tuple((guild.get("identity") or {}).get("wake_names") or ())))
    if servers and not general:
        # The catch-all route needs a member profile; without one no route of the pattern is written.
        for server in servers:
            skipped[server.guild_id] = ("no general member profile for the catch-all route (hermes "
                                        "ctx-discord-policy general-profile <profile>)")
        dormant += [server for server in servers if server.member_roles]
        servers = []
    routed = {general, *(server.member_profile for server in servers)}
    return Plan(Desired(operators=operators, general_profile=general, servers=tuple(servers),
                        caps=caps or capabilities.probe(), dormant=tuple(dormant), unlocked=unlocked,
                        behind={name: profile for profile, name in fronts.items() if name in routed}), skipped)


# ── the member-profile check ─────────────────────────────────────────────────────────────────────────

def _question(name: str, base: Path, *, prepared: bool = False, unlocked: Optional[tuple[str, ...]] = None,
              second: bool = False) -> Any:
    """What :mod:`dsp.managed.checker` is asked about profile ``name``, or the check itself where nothing of it need be
    read: it is no profile a member could be routed to, or the plugin's record of it cannot be read."""
    out = restricted.ruled_out(name, base)
    if out is not None:
        return out
    record = None
    if prepared:
        from .managed import ledger

        try:
            record = ledger.file_entry(ledger.load(hermes_api.plugin_data_dir(base)), name)
        except ledger.LedgerError as exc:
            return ProfileCheck(name, (f"the plugin's record of what it wrote ({ledger.FILENAME}) {exc.reason}: no profile "
                                       "can be prepared until it is restored",))
    return checker.question(name, base, config.member_profile_keys(base) if unlocked is None else unlocked, record=record,
                            second=second)


def check_member_profile(name: str, root: Optional[Path] = None, *, prepared: bool = False,
                         unlocked: Optional[tuple[str, ...]] = None) -> ProfileCheck:
    """The one door to the member-profile check (:mod:`dsp.managed.checker`: a process of its own, within the operator's
    limits) for every reader outside the configuration manager: the CLI, ``/policy`` and the settings page; the runtime
    hook asks the same by :func:`look_at_member_profile`. It takes the
    operator's ``member_profile_keys`` from the default profile's settings (``unlocked``: other entries), as
    :func:`plan_for` does for a run of the configuration manager, so no caller can check a profile without them.
    ``prepared``: as the profile would
    be once the plugin has prepared it (whether it can be chosen as a member profile at all). A check that ends in an
    error, or at a limit, fails for that profile (its first finding says why), so a reader that checks several profiles (the
    profiles that can be chosen, the settings page) goes on with the others."""
    base = Path(root) if root is not None else hermes_api.default_root()
    asked = _question(name, base, prepared=prepared, unlocked=unlocked)
    if isinstance(asked, ProfileCheck):
        return asked
    answer = checker.ask([asked])[0]
    return answer.prepared.check if prepared and answer.prepared is not None else answer.check


def look_at_member_profile(name: str, root: Optional[Path], since: float, landed: Any = None) -> Any:
    """:func:`check_member_profile` for a member's message, without waiting: a :class:`dsp.managed.checker.Answer`, or the
    flight whose end the caller waits for the way it can (``checker.look``)."""
    base = Path(root) if root is not None else hermes_api.default_root()
    asked = _question(name, base)
    if isinstance(asked, ProfileCheck):
        return checker.Answer(None, asked)
    return checker.look(asked, since, landed)


def second_homes(names: Iterable[str], root: Optional[Path] = None) -> list[dict[str, Any]]:
    """What the second Hermes of each member profile runs with (``dsp.second.home``: ``files`` and ``env``, keys among
    them), or ``why`` it gets none: the profile fails its check, for one. Waits for the checks."""
    base = Path(root) if root is not None else hermes_api.default_root()
    asked = [_question(name, base, second=True) for name in names]
    answers = iter(checker.ask([q for q in asked if not isinstance(q, ProfileCheck)]))
    out = []
    for question in asked:
        answer = checker.Answer(None, question) if isinstance(question, ProfileCheck) else next(answers)
        out.append(answer.second if answer.check.ok and answer.second else {
            "why": answer.check.problems[0] if not answer.check.ok else "the check did not say what it would run with"})
    return out


@dataclass(frozen=True)
class Eligibility:
    """Which profiles can be chosen for members: ``eligible`` pass the check once the plugin has prepared them
    (``ready``: those that pass it as they are); ``others`` as ``(name, first problem, number of problems)``."""
    eligible: tuple[str, ...] = ()
    others: tuple[tuple[str, str, int], ...] = ()
    ready: frozenset[str] = frozenset()


def eligible_profiles(root: Optional[Path] = None) -> Eligibility:
    """Every profile but ``default`` (never a member profile), in Hermes' order, as a member profile: the one rule
    every chooser offers by and every setter refuses by (:func:`require_member_profile`)."""
    base = Path(root) if root is not None else hermes_api.default_root()
    eligible, others, ready = [], [], set()
    names = [name for name in hermes_api.list_profiles(base) if name != "default"
             and not front.is_one(hermes_api.profile_home(name, base))]
    asked = [_question(name, base, prepared=True) for name in names]
    answers = iter(checker.ask([q for q in asked if not isinstance(q, ProfileCheck)]))
    for name, asked_of in zip(names, asked):
        answer = None if isinstance(asked_of, ProfileCheck) else next(answers)
        result = asked_of if answer is None else answer.prepared.check
        if not result.ok:
            others.append((name, result.problems[0], len(result.problems)))
            continue
        eligible.append(name)
        if answer.check.ok:
            ready.add(name)
    return Eligibility(tuple(eligible), tuple(others), frozenset(ready))


def require_member_profile(name: str, root: Optional[Path] = None) -> None:
    """Refuse (:class:`Refused`, before anything is written) a member profile that would not pass its check once
    prepared, naming the profiles that can be chosen."""
    result = check_member_profile(name, root, prepared=True)
    if result.ok:
        return
    more = len(result.problems) - 1
    choice = eligible_profiles(root).eligible
    raise Refused([f"profile {name!r} cannot be a member profile: {result.problems[0]}"
                   + (f" (and {more} more finding{'s' if more != 1 else ''}: hermes ctx-discord-policy check-profile "
                      f"{name})" if more > 0 else "")
                   + (f". Profiles that can be chosen: {', '.join(choice)}" if choice else
                      ". No profile can be chosen now: create one (hermes profile create <name>) or fix one")])


def routed_member_profiles(root: Optional[Path] = None) -> frozenset[str]:
    """The profiles the running gateway may route members to by the plugin's routes, whatever the policy store
    names now: the targets of its members' routes (catch-all and per server) that are in force (the ledger's
    write time against the gateway's start), and the former targets of such routes a run replaced or took out
    since the gateway started (``retired``). Hermes reads routes when the gateway starts, so a member profile
    changed in the store, in ``/policy`` or on the settings page keeps its members until the restart either way.
    Raises ``LedgerError`` when the ledger cannot be read."""
    from .managed import ledger as ledger_mod
    from .managed.liveness import gateway_start, routed_profiles

    base = root or hermes_api.default_root()
    led = ledger_mod.load(hermes_api.plugin_data_dir(base))
    if not led.get("routes") and not led.get("retired"):
        return frozenset()
    names = routed_profiles(led, gateway_start(base), follows_config=capabilities.probe().routes_follow_config)
    names.discard("default")
    return frozenset(names)


def serves_members(name: str, root: Optional[Path] = None) -> bool:
    """Whether profile ``name`` is a member profile now: named by the policy store, the front of one that is (its turns run
    in a second Hermes, ``dsp.second``), or still routed to by the
    running gateway (:func:`routed_member_profiles`). The runtime hook and the profile's own copy of the plugin
    ask this, so a choice made in the store reaches running members the same way from every place. Raises where neither
    names it and one of them cannot be read (a store that is damaged reads as an empty one: ``PolicyStore.read``)."""
    named = member_profiles(root)
    if name in named or second_profiles.behind(name, root) in named or name in routed_member_profiles(root):
        return True
    snapshot = store(root).read()
    if snapshot.state not in (OK, "missing"):
        raise StoreError(f"the policy store is {snapshot.state}")
    return False


def reconcile(bot_id: str, *, root: Optional[Path] = None, dry_run: bool = False, **kwargs: Any) -> Report:
    """Bring Hermes' configuration to what the store says, for ``bot_id``.

    A run that writes reads the store and the operators under the configuration lock and writes under the same
    hold: of two runs at once (the CLI and ``/policy``, or two operators), the one that writes last read the
    store last, so a run that read the store before a pause cannot let the paused server's members back in. Where a role
    goes, Hermes is asked who gets in then without the lock, and the run starts again (:func:`.managed.admission.unlocked`)."""
    def run() -> Report:
        with (configuration_lock(root) if not dry_run else contextlib.nullcontext()):
            snapshot = store(root).read()
            if not snapshot.writable and snapshot.state != "missing":
                raise Refused([f"the policy store is {snapshot.state} ({snapshot.error}); nothing is written until it "
                               "is repaired"])
            return _planned(snapshot, bot_id, root=root, dry_run=dry_run, lock_held=not dry_run, **kwargs)
    return run() if dry_run else admission.unlocked(run)


def _planned(snapshot: Snapshot, bot_id: str, *, root: Optional[Path], dry_run: bool, **kwargs: Any) -> Report:
    plan = plan_for(snapshot, bot_id, root=root)
    report = apply(plan.desired, root=root, dry_run=dry_run, **kwargs)
    for guild_id, why in plan.skipped.items():
        report.pending.setdefault(guild_id, why)
    return report


def preview(bot_id: str, change: Optional[Callable[[dict[str, Any]], None]] = None, *,
            root: Optional[Path] = None, **kwargs: Any) -> Report:
    """What :func:`reconcile` would write if ``change`` were made to the store first: ``change`` edits a copy of
    the store's document (nothing is written, neither the store nor Hermes' configuration).

    Refuses (:class:`Refused` and the errors the real run raises before writing) exactly where an operator
    action with that change would refuse before touching anything, including the check a dry run of the
    configuration manager skips: a Hermes managed by a package manager, where the plugin writes nothing."""
    system = hermes_api.managed_system()
    if system:
        raise Refused([f"this Hermes is managed by {system}: the plugin writes no configuration here. Apply the "
                       "entries `hermes ctx-discord-policy plan` shows through the package manager's configuration."])
    snapshot = store(root).read()
    if not snapshot.writable:
        raise Refused([f"the policy store is {snapshot.state} ({snapshot.error}); nothing is written until it "
                       "is repaired"])
    data = copy.deepcopy(snapshot.data)
    if change is not None:
        change(data)
        data, _ = validate_document(data)
    return _planned(Snapshot(OK, data), bot_id, root=root, dry_run=True, **kwargs)


def activation(bot_id: str, guild_id: str, *, member_role: Optional[str] = None,
               members_profile: Optional[str] = None, operators_profile: Any = ops._KEEP
               ) -> Callable[[dict[str, Any]], None]:
    """What :func:`activate` records, as a change to a copy of the store's document (for :func:`preview`): the
    server pending (a paused one active), its member role and profiles, and the bot's general member profile
    when it has none yet."""

    def change(data: dict[str, Any]) -> None:
        bot = data.setdefault("bots", {}).setdefault(str(bot_id), {"guilds": {}})
        guild = bot.setdefault("guilds", {}).setdefault(str(guild_id), guild_defaults())
        if guild["state"] == "paused":
            guild["state"] = "active"
        elif guild["state"] != "active":
            guild["state"] = "pending"
        if member_role is not None:
            guild["admission"]["member_role"] = str(member_role)
        if members_profile is not None:
            guild["profiles"]["members"] = members_profile
        if operators_profile is not ops._KEEP:
            guild["profiles"]["operators"] = operators_profile
        if not bot.get(GENERAL_PROFILE_KEY) and members_profile:
            bot[GENERAL_PROFILE_KEY] = members_profile

    return change


# ── operator actions ─────────────────────────────────────────────────────────────────────────────────

def activate(bot_id: str, guild_id: str, *, by: str, member_role: Optional[str] = None,
             members_profile: Optional[str] = None, operators_profile: Any = ops._KEEP,
             root: Optional[Path] = None, expected_rev: Optional[int] = None, via: str = "cli") -> Report:
    """Phase A: record the server (pending), its member role and profiles, write routes and admin lists.
    Members are let in by :func:`finish` after the gateway has restarted. A member profile that cannot be chosen
    is refused before anything is written."""
    if members_profile is not None:
        require_member_profile(members_profile, root)
    s = store(root)
    with ops.origin(via):
        ops.activate(s, bot_id, guild_id, by=by, expected_rev=expected_rev)
        if member_role is not None:
            ops.set_member_role(s, bot_id, guild_id, member_role, by=by)
        if members_profile is not None or operators_profile is not ops._KEEP:
            ops.set_profiles(s, bot_id, guild_id, by=by,
                             members=members_profile if members_profile is not None else ops._KEEP,
                             operators=operators_profile)
        bot = (s.read().data.get("bots") or {}).get(str(bot_id)) or {}
        if not bot.get(GENERAL_PROFILE_KEY) and members_profile:
            ops.set_general_profile(s, bot_id, members_profile, by=by)
    return reconcile(bot_id, root=root)


def finish(bot_id: str, guild_id: str, *, by: str, root: Optional[Path] = None,
           expected_rev: Optional[int] = None, via: str = "cli") -> Report:
    """Phase B: let the server's members in, if their route is in force (else the report says why not)."""
    with ops.origin(via):
        ops.finish(store(root), bot_id, guild_id, by=by, expected_rev=expected_rev)
    return reconcile(bot_id, root=root)


def pause(bot_id: str, guild_id: str, *, by: str, root: Optional[Path] = None,
          expected_rev: Optional[int] = None, via: str = "cli") -> Report:
    """Members out at once (the role gate is live); routes stay."""
    with ops.origin(via):
        ops.set_state(store(root), bot_id, guild_id, "paused", by=by, expected_rev=expected_rev)
    return reconcile(bot_id, root=root)


def deactivate(bot_id: str, guild_id: str, *, by: str, purge: bool = False, root: Optional[Path] = None,
               expected_rev: Optional[int] = None, via: str = "cli") -> Report:
    """Members out, the server's routes and entries out (the last server takes the plugin's base with it). While
    Hermes' allowlist holds the server's member role by an entry the plugin did not write (or no longer owns, its
    ledger lost), the routes stay and the report names the role: it is taken out by hand, then applied."""
    s = store(root)
    with ops.origin(via):
        if purge:
            ops.purge_checked(s, bot_id, guild_id, by=by, expected_rev=expected_rev)
        else:
            ops.set_state(s, bot_id, guild_id, "unbound", by=by, expected_rev=expected_rev)
    return reconcile(bot_id, root=root)


def set_profiles(bot_id: str, guild_id: str, *, by: str, members: Any = ops._KEEP, operators: Any = ops._KEEP,
                 root: Optional[Path] = None, expected_rev: Optional[int] = None, via: str = "cli") -> Report:
    choose_profiles(bot_id, guild_id, by=by, members=members, operators=operators, root=root,
                    expected_rev=expected_rev, via=via)
    return reconcile(bot_id, root=root)


def choose_profiles(bot_id: str, guild_id: str, *, by: str, members: Any = ops._KEEP, operators: Any = ops._KEEP,
                    root: Optional[Path] = None, expected_rev: Optional[int] = None, via: str = "cli") -> None:
    """Record a server's members' and operators' profiles in the policy store only (Hermes' configuration follows
    at the next operator action that applies it). A member profile that cannot be chosen is refused first."""
    if members is not ops._KEEP and members is not None:
        require_member_profile(members, root)
    with ops.origin(via):
        ops.set_profiles(store(root), bot_id, guild_id, members=members, operators=operators, by=by,
                         expected_rev=expected_rev)


def set_channels(bot_id: str, guild_id: str, *, by: str, conversation: Any = ops._KEEP, excluded: Any = ops._KEEP,
                 root: Optional[Path] = None, expected_rev: Optional[int] = None, via: str = "cli") -> Report:
    """The server's conversation channels (Hermes' free-response channels while its members are let in) and its
    excluded channels (Hermes' ignored channels); a list left out stays as it is."""
    changes: dict[str, Any] = {}
    if conversation is not ops._KEEP:
        changes["conversation.ambient_channels"] = list(conversation or ())
    if excluded is not ops._KEEP:
        changes["conversation.excluded_channels"] = list(excluded or ())
    if not changes:
        raise ValueError("set_channels: name the conversation or the excluded channels")
    with ops.origin(via):
        ops.update_fields(store(root), bot_id, guild_id, changes, by=by, expected_rev=expected_rev)
    return reconcile(bot_id, root=root)


def set_wake_names(bot_id: str, guild_id: str, names: Any, *, by: str, root: Optional[Path] = None,
                   expected_rev: Optional[int] = None, via: str = "cli") -> Report:
    """The words that wake the bot in this server: Hermes' ``discord.mention_patterns`` where Hermes has the key,
    so an operator's action like the channels."""
    with ops.origin(via):
        ops.update_fields(store(root), bot_id, guild_id, {"identity.wake_names": list(names or ())}, by=by,
                          expected_rev=expected_rev)
    return reconcile(bot_id, root=root)


def set_member_role(bot_id: str, guild_id: str, role_id: Optional[str], *, by: str,
                    root: Optional[Path] = None, expected_rev: Optional[int] = None, via: str = "cli") -> Report:
    with ops.origin(via):
        ops.set_member_role(store(root), bot_id, guild_id, role_id, by=by, expected_rev=expected_rev)
    return reconcile(bot_id, root=root)


def set_general_profile(bot_id: str, profile: Optional[str], *, by: str, root: Optional[Path] = None,
                        via: str = "cli") -> Report:
    choose_general_profile(bot_id, profile, by=by, root=root, via=via)
    return reconcile(bot_id, root=root)


def choose_general_profile(bot_id: str, profile: Optional[str], *, by: str, root: Optional[Path] = None,
                           via: str = "cli", expected: Any = ops._KEEP) -> None:
    """Record the bot's general member profile in the policy store only; ``expected``: the value the caller last
    read (a different one refuses with :class:`~dsp.store.file.ConflictError`). A profile that cannot be chosen is
    refused first."""
    if profile is not None:
        require_member_profile(profile, root)
    with ops.origin(via):
        ops.set_general_profile(store(root), bot_id, profile, by=by, expected=expected)


# What uninstall hands over instead of giving back: the bot-wide ``discord.history_backfill: false`` only narrows
# (members' turns get no channel history); it stays in config.yaml, and the plugin no longer manages it.
HANDED_OVER_ON_UNINSTALL = ("discord.history_backfill",)
# The environment through which Hermes lets someone into the bot without a member role (``adapter.py``:
# ``_discord_message_admission``; ``gateway/authz_mixin.py``).
_ADMISSION_ENV = ("DISCORD_ALLOWED_USERS", "GATEWAY_ALLOWED_USERS", "DISCORD_ALLOWED_ROLES", "DISCORD_ALLOW_ALL_USERS",
                  "GATEWAY_ALLOW_ALL_USERS", "DISCORD_ALLOW_BOTS", "DISCORD_ALLOWED_CHANNELS")
# Hermes' pairing approvals of the default profile (``gateway/pairing.py``: ``platforms/pairing``, formerly
# ``pairing``), read as files: ``gateway.pairing`` is not on the plugin API.
_PAIRING_APPROVED = (("platforms", "pairing", "discord-approved.json"), ("pairing", "discord-approved.json"))
_NO_PAIRING = ("ignore", "decline")
_ADMIN_LISTS = ("allow_admin_from", "group_allow_admin_from")


def uninstall(bot_id: str, *, by: str, root: Optional[Path] = None, dry_run: bool = False,
              force: bool = False) -> Report:
    """Every server out (unbound), then the plugin's entries out of the default profile; the entries in
    member and operator profiles go once no route of the plugin can be in force (:func:`release`). A server whose
    member role Hermes' allowlist holds by an entry the plugin cannot take out keeps its routes (see
    :func:`deactivate`). The bot-wide ``discord.history_backfill: false`` is handed over, not given back.

    Refuses (:class:`Refused`, before the store or Hermes' configuration is written) what would leave the bot more
    open than before (:func:`uninstall_problems`): the catch-all route gone while Hermes lets someone in without a
    member role, or an admin list empty while Hermes lets in someone besides the operators. ``force`` (the CLI's
    ``--yes``) goes ahead, and the report names the consequence. A dry run shows what uninstall would write, with
    the same findings."""
    s = store(root)
    if dry_run:
        report = _unbound_plan(s, bot_id, root)
        report.problems += uninstall_problems(report, root)
        return report
    return admission.unlocked(lambda: _uninstall(s, bot_id, by, root, force))


def _uninstall(s: PolicyStore, bot_id: str, by: str, root: Optional[Path], force: bool) -> Report:
    with configuration_lock(root):
        found = uninstall_problems(_unbound_plan(s, bot_id, root), root)
        if found and not force:
            left = "nothing was written" if admission.done_before() is None else \
                "the servers are out of the plugin's policy by now, Hermes' configuration is as it was"
            raise Refused(found + [f"{left}; `hermes ctx-discord-policy uninstall --yes` uninstalls all the same"])
        snapshot = s.read()
        for guild_id, guild in sorted(((snapshot.data.get("bots") or {}).get(str(bot_id)) or {})
                                      .get("guilds", {}).items()):
            if guild.get("state") in CONFIGURED:
                with ops.origin("cli"):
                    ops.set_state(s, bot_id, guild_id, "unbound", by=by)
        report = _planned(_writable(s), bot_id, root=root, dry_run=False, lock_held=True,
                          hand_over=HANDED_OVER_ON_UNINSTALL, open_admission=force)
    report.problems += [f"uninstalled with --yes: {p}" for p in found]
    return report


def _writable(s: PolicyStore) -> Snapshot:
    snapshot = s.read()
    if not snapshot.writable:
        raise Refused([f"the policy store is {snapshot.state} ({snapshot.error}); nothing is written until it "
                       "is repaired"])
    return snapshot


def _unbound_plan(s: PolicyStore, bot_id: str, root: Optional[Path]) -> Report:
    """What uninstall writes: a dry run of the configuration manager with every server of ``bot_id`` unbound (on a
    copy of the store) and :data:`HANDED_OVER_ON_UNINSTALL` handed over."""
    data = copy.deepcopy(_writable(s).data)
    for guild in ((((data.get("bots") or {}).get(str(bot_id)) or {}).get("guilds")) or {}).values():
        if guild.get("state") in CONFIGURED:
            guild["state"] = "unbound"
    return _planned(Snapshot(OK, data), bot_id, root=root, dry_run=True, hand_over=HANDED_OVER_ON_UNINSTALL,
                    open_admission=True)


def uninstall_problems(plan: Report, root: Optional[Path] = None) -> list[str]:
    """What the uninstall ``plan`` (its dry run) would leave more open than it is now: the catch-all route goes
    while Hermes lets in someone without a member role (after the next gateway restart they would run in the
    default profile, with its tools), or an admin list Hermes reads becomes empty, which turns its command gating
    off, while Hermes lets in someone besides the operators (:func:`admitted_without_role`). Taking the member
    roles out where allow-all or allowed channels then let everyone in is one of these: no user or role allowlist is
    left, so the catch-all route goes too and ``admitted_without_role`` names everyone.
    ``gateway.require_profile_route`` does not count: no released Hermes reads it."""
    base = root or hermes_api.default_root()
    after = plan.default_doc
    if after is None:
        return []
    others = admitted_without_role(base, after)
    if not others:
        return []
    who = "; ".join(others)
    before = hermes_api.read_config_raw(base)
    out = []
    catch_all = route_name("catch-all")
    if catch_all in {e.get("name") for e in own_routes(before)} and \
            catch_all not in {e.get("name") for e in own_routes(after)}:
        out.append(f"uninstall takes the catch-all route out while Hermes lets in people without a member role "
                   f"({who}): after the next gateway restart they run in the default profile, with its tools")
    for name in _ADMIN_LISTS:
        if _discord_entries(before, name) and not _discord_entries(after, name):
            out.append(f"uninstall leaves the admin list discord.{name} empty, which turns Hermes' command gating "
                       f"off (everyone is an admin of the bot's commands), while Hermes lets in people besides the "
                       f"operators ({who})")
    opens = None if out else opening(base, after, plan.changes)       # what the apply would refuse once the servers are out
    if opens:
        out.append(f"uninstall takes the member roles out: {opens}")
    return out


def admitted_without_role(root: Path, doc: Any) -> list[str]:
    """Who Hermes lets into the bot without a member role written by the plugin, operators aside (the setting, and
    the ids the plugin wrote into the admin lists as operators), by ``doc`` (the default profile's config.yaml, as Hermes
    loads it: ``hermes_api.as_loaded``) and the environment (the default home's and the running gateway's): users on its
    allowlist, everyone or the members of allowed channels (Hermes says so: :func:`.managed.admission.ask`), other bots,
    roles in its allowlist, pairing. Each reason as text; none: nobody but the
    operators and the plugin's member roles."""
    answer = admission.ask(root, doc)
    doc, env = hermes_api.as_loaded(doc), admission_env(root)
    operators = set(config.operators(root)) | _written_operators(root)
    out = []
    users = _discord_users(doc, env) + _env_list(env, "GATEWAY_ALLOWED_USERS")
    if "*" in users:
        out.append("everyone: '*' in the user allowlist")
    strangers = sorted(set(users) - operators - {"*"})
    if strangers:
        out.append(f"{len(strangers)} user{'s' if len(strangers) != 1 else ''} on the allowlist who "
                   f"{'are' if len(strangers) != 1 else 'is'} no operator")
    if answer.unknown is not None:
        out.append(f"perhaps everyone: Hermes cannot be asked ({answer.unknown})")
    elif answer.everyone == hermes_api.OPEN_CHANNELS:
        out.append("everyone in the allowed channels (allowed_channels, with no user or role allowlist)")
    elif answer.everyone and "*" not in users:
        out.append(f"everyone: {answer.everyone}")
    bots = [str(v) for v in _discord_values(doc, "allow_bots")] + [env.get("DISCORD_ALLOW_BOTS", "")]
    if any(b.strip().lower() not in ("", "none") for b in bots):
        out.append("other bots: allow_bots")
    roles = _discord_roles(doc, env)
    if roles:
        out.append(f"the holders of {len(roles)} role{'s' if len(roles) != 1 else ''} in the allowlist that the plugin "
                   "does not manage")
    pairing = _pairing(root, doc)
    if pairing:
        out.append(pairing)
    return out


def admission_env(root: Path) -> dict[str, str]:
    """The environment through which Hermes admits on Discord, for the default home and the running gateway."""
    return environment(root, gateway_start(root), _ADMISSION_ENV)


def opened_without_lists(doc: Any, env: dict[str, str]) -> Optional[str]:
    """Why everyone (or everyone in some channels) gets in by ``doc`` (the default profile's config.yaml) and ``env``
    (:func:`admission_env`), because neither a user nor a role is left on the lists; None when one is, or nothing would open.
    The plugin's own rule, for its unit tests: with Hermes there, Hermes is asked (:func:`dsp.managed.admission.ask`)."""
    doc = hermes_api.as_loaded(doc)
    if _discord_users(doc, env) or _discord_roles(doc, env):
        return None
    if _allow_all(doc, env):
        return hermes_api.OPEN_TO_ALL
    if _discord_entries(doc, "allowed_channels") or _env_list(env, "DISCORD_ALLOWED_CHANNELS"):
        return hermes_api.OPEN_CHANNELS
    return None


def _discord_users(doc: Any, env: dict[str, str]) -> list[str]:
    """Hermes' Discord user allowlist: ``allow_from`` (``allowed_users`` only where that is not set) in every place, and
    ``DISCORD_ALLOWED_USERS`` (``adapter_live_gates.py:_get_allowed_users``)."""
    key = "allow_from" if any(v is not None for v in _discord_values(doc, "allow_from")) else "allowed_users"
    return _discord_entries(doc, key) + _env_list(env, "DISCORD_ALLOWED_USERS")


def _discord_roles(doc: Any, env: dict[str, str]) -> set[str]:
    """The roles on Hermes' allowlist: ids only, it passes over anything else (``adapter_live_gates.py:_get_allowed_roles``)."""
    return {role for role in {*_discord_entries(doc, "allowed_roles"), *_env_list(env, "DISCORD_ALLOWED_ROLES")}
            if role.isdigit()}


def _allow_all(doc: Any, env: dict[str, str]) -> bool:
    """Whether Hermes admits everyone once no allowlist is set: ``allow_all_users`` for Discord, or at the root or
    under ``gateway:`` (``gateway/config_loader.py:bridge_core_env_settings`` bridges it to
    ``GATEWAY_ALLOW_ALL_USERS`` when the gateway starts), or the environment."""
    gateway = (doc or {}).get("gateway")
    root_value = (doc or {}).get("allow_all_users")
    if root_value is None and isinstance(gateway, dict):
        root_value = gateway.get("allow_all_users")
    return any(_on(v) for v in _discord_values(doc, "allow_all_users")) or _on(docpath.plain(root_value)) \
        or _on(env.get("DISCORD_ALLOW_ALL_USERS")) or _on(env.get("GATEWAY_ALLOW_ALL_USERS"))


def _written_operators(root: Path) -> set[str]:
    """The operator ids the plugin's last apply wrote into the admin lists (the ledger's own record of them):
    operators then, also where the setting has changed since or is read differently."""
    from .managed import ledger as ledger_mod
    from .managed.apply import owned

    try:
        led = ledger_mod.load(hermes_api.plugin_data_dir(root))
    except ledger_mod.LedgerError:
        return set()
    return set().union(*(owned(led, f"discord.{name}") for name in _ADMIN_LISTS))


def _pairing(root: Path, doc: Any) -> Optional[str]:
    """Why Hermes may let someone in by pairing, or None: nobody is approved (Hermes' approvals file for Discord is
    missing or empty) and the configuration rules new pairings out (``unauthorized_dm_behavior`` ``ignore`` or
    ``decline``: for Discord where it is set for Discord, else globally). What cannot be read counts as possible."""
    approved = 0
    for parts in _PAIRING_APPROVED:
        path = Path(root).joinpath(*parts)
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
        except (FileNotFoundError, NotADirectoryError):
            continue
        except (OSError, ValueError):
            return f"pairing: Hermes' pairing approvals ({path}) cannot be read"
        approved += len(data) if isinstance(data, (dict, list)) else 1
    if approved:
        return f"{approved} user{'s' if approved != 1 else ''} approved by pairing"
    chosen = {str(v).strip().lower() for v in _discord_values(doc, "unauthorized_dm_behavior")}
    if not chosen:
        chosen = {str((doc or {}).get("unauthorized_dm_behavior") or "pair").strip().lower()}
    if chosen <= set(_NO_PAIRING):
        return None
    return ("pairing: whoever messages the bot directly can be approved with a code (unauthorized_dm_behavior: "
            "ignore rules it out)")


def _discord_entries(doc: Any, name: str) -> list[str]:
    """Every entry of Discord list key ``name`` in ``doc``, in each place Hermes reads it from."""
    out: list[str] = []
    for path in docpath.discord_places(doc, name):
        out += docpath.read_list(docpath.get(doc, path)[1])[0]
    return out


def _discord_values(doc: Any, name: str) -> list[Any]:
    return [docpath.plain(docpath.get(doc, path)[1]) for path in docpath.discord_places(doc, name)]


def _env_list(env: dict[str, str], key: str) -> list[str]:
    return docpath.read_list(env.get(key))[0]


def _on(value: Any) -> bool:
    return str(value or "").strip().lower() in ("1", "true", "yes", "on")


def release(*, root: Optional[Path] = None, dry_run: bool = False) -> Report:
    return release_profiles(root=root, dry_run=dry_run)


# ── reading ──────────────────────────────────────────────────────────────────────────────────────────

def configured_guilds(root: Optional[Path] = None) -> dict[str, dict[str, Any]]:
    """``{guild id: guild settings}`` of every configured server of every bot (hot path: hooks)."""
    snapshot = store(root).read()
    out: dict[str, dict[str, Any]] = {}
    for bot in (snapshot.data.get("bots") or {}).values():
        for guild_id, guild in (bot.get("guilds") or {}).items():
            if guild.get("state") in CONFIGURED:
                out[guild_id] = guild
    return out


def server_state(guild_id: str, root: Optional[Path] = None) -> Optional[str]:
    """The policy's state of a server the store knows (``pending``/``active``/``paused``/``unbound``, or
    ``purged`` when its settings were deleted), for the bot that last connected (else every bot: ``active`` only
    where all say so); None for a server the store has never known. A store that cannot be read faithfully
    raises (callers fail closed)."""
    snapshot = store(root).read()
    if snapshot.state not in (OK, "missing"):
        raise StoreError(f"the policy store is {snapshot.state}")
    bots = snapshot.data.get("bots") or {}
    seen = known_bot(root)
    states = []
    for bot_id, bot in bots.items():
        if seen and bot_id != seen and seen in bots:
            continue
        guild = (bot.get("guilds") or {}).get(str(guild_id))
        if guild is not None:
            states.append(str(guild.get("state")))
        elif str(guild_id) in (bot.get(PURGED_KEY) or {}):
            states.append("purged")
    if not states:
        return None
    return "active" if all(s == "active" for s in states) else next(s for s in states if s != "active")


def member_roles(root: Optional[Path] = None) -> frozenset[str]:
    """Every member role the store knows, of every server of every bot in any state (hot path: hooks)."""
    snapshot = store(root).read()
    if snapshot.state not in (OK, "missing"):
        raise StoreError(f"the policy store is {snapshot.state}")
    return frozenset(str(role) for bot in (snapshot.data.get("bots") or {}).values()
                     for guild in (bot.get("guilds") or {}).values()
                     for role in [(guild.get("admission") or {}).get("member_role")] if role)


def member_profiles(root: Optional[Path] = None) -> frozenset[str]:
    """Every profile the store names for members (general and per server)."""
    snapshot = store(root).read()
    names: set[str] = set()
    for bot in (snapshot.data.get("bots") or {}).values():
        if bot.get(GENERAL_PROFILE_KEY):
            names.add(bot[GENERAL_PROFILE_KEY])
        for guild in (bot.get("guilds") or {}).values():
            if guild.get("state") in CONFIGURED and (guild.get("profiles") or {}).get("members"):
                names.add(guild["profiles"]["members"])
    return frozenset(names)
