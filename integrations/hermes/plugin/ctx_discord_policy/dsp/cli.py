"""``hermes ctx-discord-policy``: status, and every operator action on the host.

Whoever runs this on the host acts as an operator (the CLI has no Discord identity). Every action records the
wish in the policy store, then brings Hermes' configuration to it (``dsp.manage``); ``plan`` and ``--dry-run``
show the change without writing. After a write the CLI reads the configuration back through Hermes' own loader.
"""

from __future__ import annotations

import argparse
import copy
import dataclasses
import json
import sys
import time
from pathlib import Path
from typing import Any, Optional

from . import __version__, capabilities, config, hermes_api, manage
from .managed import apply as apply_mod
from .managed import effective, ledger
from .managed.liveness import gateway_start
from .second import front as second_front
from .second import needs as second_needs
from .second import profiles as second_profiles
from .store import migrate, ops
from .store.file import StoreError
from .store.schema import SchemaError, snowflake
from .turn import machines

EVERYONE = "everyone"


def _root() -> Path:
    return hermes_api.default_root()


def _bot(args: argparse.Namespace) -> str:
    return manage.resolve_bot(manage.store(_root()).read(), getattr(args, "bot", None), _root())


def _guild(value: str) -> str:
    guild = snowflake(value)
    if not guild:
        raise SchemaError(f"{value!r} is not a Discord server id")
    return guild


def _role(value: Optional[str], guild_id: str) -> Optional[str]:
    if value is None:
        return None
    if value.strip().lower() in (EVERYONE, "@everyone"):
        return guild_id                      # a server's @everyone role has the server's own id
    role = snowflake(value)
    if not role:
        raise SchemaError(f"{value!r} is not a Discord role id (or 'everyone')")
    return role


def _print_report(report: apply_mod.Report, *, verify: Optional[list[str]] = None) -> None:
    prefix = "would change" if report.dry_run else "changed"
    if report.changes:
        print(f"{prefix}:")
        for line in report.lines():
            print(f"  {line}")
    else:
        print("no change to Hermes' configuration")
    for guild_id in report.admitted:
        print(f"server {guild_id}: members are let in (member role in Discord's allowlist)")
    for guild_id, why in sorted(report.pending.items()):
        print(f"server {guild_id}: members are not let in: {why}")
    for note in report.notes:
        print(f"note: {note}")
    for problem in report.problems:
        print(f"problem: {problem}")
    if report.restart_needed and not report.dry_run:
        print("restart the gateway (`hermes gateway restart` for Hermes' gateway service) so it reads the new routes, "
              "admin lists and member-profile settings: until then a member session that is running keeps the system "
              "prompt it was built with, and `hermes sessions refresh-prompts` does not take the profile's memory "
              "files out of it; then run `hermes ctx-discord-policy finish <server id>` for a pending server")
    for line in verify or ():
        print(f"PROBLEM (Hermes reads it differently): {line}")


def _after_write(report: apply_mod.Report, bot_id: str) -> list[str]:
    """Read the default profile's configuration back through Hermes' loader (CLI process only)."""
    if report.dry_run or "default" not in report.written:
        return []
    plan = manage.plan_for(manage.store(_root()).read(), bot_id, root=_root())
    return effective.problems(plan.desired, set(report.admitted), _root())


def _run(action: Any, bot_id: str) -> int:
    try:
        report = action()
    except apply_mod.Refused as exc:
        for problem in exc.problems:
            print(f"refused: {problem}", file=sys.stderr)
        return 1
    except (hermes_api.ConfigNotWritable, hermes_api.HermesUnavailable, ledger.LedgerError, StoreError,
            SchemaError, ValueError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    verify = _after_write(report, bot_id)
    _print_report(report, verify=verify)
    return 2 if verify else 0


# ── status ───────────────────────────────────────────────────────────────────────────────────────────

def _status(args: argparse.Namespace) -> int:
    root = _root()
    snapshot = manage.store(root).read()
    print(f"ctx_discord_policy {__version__}; policy store: {manage.store_path(root)} [{snapshot.state}]")
    if snapshot.error:
        print(f"  {snapshot.error}")
    if snapshot.migrated_from is not None:
        print(f"  written by plugin 3.x (schema {snapshot.migrated_from}): run `hermes ctx-discord-policy migrate`")
    ops_list, readable = config.operator_list(root)
    print(f"operators: {len(ops_list)}" + ("" if readable else " (the configuration cannot be read)"))
    keys = config.member_profile_key_list(root)
    print("additional settings member profiles may carry (member_profile_keys): "
          + (", ".join(keys.entries) or "none") + ("" if keys.readable else " (the setting cannot be read)"))
    for entry, why in keys.ignored:
        print(f"  no effect: {entry}: {why}")
    caps = capabilities.probe()
    print("Hermes capabilities: " + ", ".join(f"{k}={'yes' if v else 'no'}" for k, v in caps.as_dict().items()))
    start = gateway_start(root)
    if start.unnamed:
        print(f"gateway: NOT KNOWN: {start.unnamed}")
    elif start.pid is None:
        print("gateway: not running")
    else:
        when = time.strftime("%Y-%m-%d %H:%M:%S UTC", time.gmtime(start.started_at)) if start.started_at else "?"
        served = ", ".join(start.served_profiles) if start.served_profiles is not None else "not published"
        print(f"gateway: pid {start.pid}, started {when}; serves: {served}"
              + (f"; standalone: {start.standalone_reason}" if start.standalone_reason else ""))
    for line in _withdrawal_lines(root):
        print(line)
    for line in second_needs.lines(root, start.pid):
        print(line)
    try:
        bot_id = _bot(args)
    except ValueError as exc:
        print(f"bot: {exc}")
        return 0
    bot = (snapshot.data.get("bots") or {}).get(bot_id) or {}
    print(f"bot {bot_id}; general member profile: {bot.get('general_profile') or '(none)'}")
    for guild_id, guild in sorted((bot.get("guilds") or {}).items()):
        profiles = guild.get("profiles") or {}
        role = (guild.get("admission") or {}).get("member_role")
        print(f"  server {guild_id}: {guild.get('state')}; member role: "
              f"{'@everyone' if role == guild_id else role or '(none)'}; members' profile: "
              f"{profiles.get('members') or '(general)'}; operators' profile: {profiles.get('operators') or 'default'}")
    try:
        report = manage.reconcile(bot_id, root=root, dry_run=True)
    except apply_mod.Refused as exc:
        for problem in exc.problems:
            print(f"refused: {problem}")
        return 1
    for name, result in sorted(report.checks.items()):
        print(f"member profile {name}: " + ("ok" if result.ok else "; ".join(result.problems)))
    _print_report(report)
    return 0


def _withdrawal_lines(root: Path) -> list[str]:
    """Whether the gateway takes members out by itself when their member profile loses the plugin's second line
    (``dsp.managed.withdraw``), and the servers it took out."""
    from .managed import withdraw

    says = "members out when their member profile loses the plugin: "
    keep = "until a check gets through, the members of such a server keep their access"
    unreadable = None
    try:
        led = ledger.load(hermes_api.plugin_data_dir(root))
    except ledger.LedgerError as exc:
        led, unreadable = {}, exc.reason
    # The check runs in the gateway: its timer records which version it is and in which process (it is the version
    # the gateway started with: Hermes wires the bot's platform handler once per connection, not on a plugin update).
    start = gateway_start(root)
    running = ledger.running_check(led, __version__, start.pid, start.started_at)
    trouble = ledger.check_trouble(led) if running else {}
    # what the record says of the last check is of an earlier one where that could not be recorded, or none ran
    outdated = running and not ledger.record_holds(hermes_api.plugin_data_dir(root), 4 * withdraw.INTERVAL)
    restart = "after the next gateway restart" if start.pid is not None else "once the gateway starts"
    if not config.setting(root, withdraw.SETTING):
        state = f"off ({withdraw.SETTING})"
    elif unreadable:
        state = f"NOT WORKING: the plugin's record {ledger.FILENAME} {unreadable}; {keep}"
    elif start.unnamed:
        state = f"NOT KNOWN: {start.unnamed}"
    elif outdated:
        before = f". The last one recorded failed ({trouble['failed']})" if "failed" in trouble else ""
        state = (f"NOT KNOWN: the gateway's last check could not be recorded in {ledger.FILENAME} (is the disk full, or the "
                 f"plugin's folder not the gateway's to write?), or none ran for {4 * withdraw.INTERVAL:.0f} s; {keep}. The "
                 f"gateway's log has the reason{before}")
    elif "failed" in trouble:
        state = (f"NOT WORKING: the gateway's last check failed ({trouble['failed']}); {keep}. It checks every "
                 f"{withdraw.INTERVAL:.0f} s, and its log has the details")
    elif ledger.armed(led, __version__) and running:
        state = (f"on (the gateway checks every {withdraw.INTERVAL:.0f} s and after members' messages; not under "
                 "plugins.isolation: host)")
    elif ledger.armed(led, __version__):
        state = f"on {restart}: the running gateway has not started this version's check"
    elif running:
        state = "on from the next apply of this version"
    else:
        state = f"on from the next apply of this version, {restart}"
    lines = [says + state]
    left = "not taken out at the last check recorded" if outdated else "NOT taken out, its members are still let in"
    lines += [f"  server {guild_id}: {left}: {why}"
              for guild_id, why in sorted(trouble.get("left", {}).items())]
    for guild_id, record in sorted(ledger.withdrawn(led).items()):
        if guild_id in ledger.let_in(led):
            continue                     # recorded before a write that did not happen (yet): not taken out
        at = record.get("at")
        when = time.strftime("%Y-%m-%d %H:%M:%S UTC", time.gmtime(at)) \
            if isinstance(at, (int, float)) and not isinstance(at, bool) else "?"
        lines.append(f"  server {guild_id}: taken out {when}: member profile {record.get('profile')}: "
                     f"{record.get('reason')}. {withdraw.BACK_IN}")
    return lines


def _profile_check(args: argparse.Namespace) -> int:
    root = _root()
    behind = second_profiles.behind(args.name, root)
    name = behind or args.name                     # a front is checked with the profile behind it
    result = manage.check_member_profile(name, root)
    print(f"{name}: " + ("passes" if result.ok else "fails"))
    for problem in result.problems:
        print(f"  {problem}")
    if (found := machines.opened(root)) != []:
        print("  note: " + ("whether machines are opened to the agent cannot be read (gateway-connections.json)" if found is None
                            else f"{len(found)} machine{'s are' if len(found) > 1 else ' is'} opened to the agent in Hermes")
              + "; the loaded plugin keeps what Hermes says about them out of members' turns")
    if not second_profiles.switched_on(name, root):
        return 0 if result.ok else 1
    found = second_needs.stops(root) + second_front.problems(name, root)
    if result.ok:
        made = manage.second_homes([name], root)[0]
        found += [made["why"]] if "why" in made else []
    print(f"{name} in a second Hermes ({second_profiles.SETTING}): " + ("ready" if not found else "not ready"))
    for problem in found:
        print(f"  {problem}")
    for note in second_needs.notes(root):
        print(f"  note: {note}")
    return 0 if result.ok and not found else 1


# ── migration from 3.x ───────────────────────────────────────────────────────────────────────────────

def _migrate(args: argparse.Namespace) -> int:
    root = _root()
    path = manage.store_path(root)
    try:
        raw = json.loads(path.read_text(encoding="utf-8")) if path.is_file() else None
    except (OSError, ValueError) as exc:
        print(f"error: {path} cannot be read: {exc}", file=sys.stderr)
        return 1
    if not raw or raw.get("schema") != 1:
        print("the policy store is not a 3.x store (schema 1); nothing to migrate")
        return _run(lambda: manage.reconcile(_bot(args), root=root, dry_run=args.dry_run), _bot(args))
    print("plugin 3.x settings, and what 4.0 does with them:")
    for line in migrate.v1_report(raw) or ["(nothing is dropped)"]:
        print(f"  {line}")
    legacy = [r for r in (hermes_api.read_config_plain(root, distinct=False) or {}).get("profile_routes") or []
              if isinstance(r, dict) and str(r.get("name") or "").startswith("ctx_discord_policy:")
              and len(str(r["name"]).split(":")) == 3]
    for route in legacy:
        print(f"  the 3.x route {route.get('name')} (to {route.get('profile')!r}) is replaced by 4.0's routes")
    if args.members_profile:
        try:
            manage.require_member_profile(args.members_profile, root)
        except apply_mod.Refused as exc:
            for problem in exc.problems:
                print(f"refused: {problem}", file=sys.stderr)
            return 1
    bot_id = _bot(args)
    if args.dry_run:
        print("the store would be written as schema 2 (a copy of the 3.x file is kept); then:")
        snapshot = manage.store(root).read()           # read() migrates in memory
        # the plan's edits go into a copy: the snapshot is the one every reader of this process shares
        snapshot = dataclasses.replace(snapshot, data=copy.deepcopy(snapshot.data))
        bot = (snapshot.data.get("bots") or {}).get(bot_id) or {}
        if args.members_profile:
            bot["general_profile"] = args.members_profile
        for guild_id, guild in (bot.get("guilds") or {}).items():
            if args.role:
                guild["admission"] = {"member_role": _role(args.role, guild_id)}
        plan = manage.plan_for(snapshot, bot_id, root=root)
        try:
            report = apply_mod.apply(plan.desired, root=root, dry_run=True)
        except apply_mod.Refused as exc:
            for problem in exc.problems:
                print(f"refused: {problem}")
            return 1
        for guild_id, why in plan.skipped.items():
            report.pending.setdefault(guild_id, why)
        _print_report(report)
        return 0
    store = manage.store(root)
    with ops.origin("cli"):
        store.update(lambda document: [], by="cli migrate")       # persists schema 2, keeps the 3.x copy
        guilds = sorted(((store.read().data.get("bots") or {}).get(bot_id) or {}).get("guilds", {}))
        # Chosen in the same step, so the reconcile below writes 4.0's routes instead of only removing 3.x's.
        if args.members_profile:
            ops.set_general_profile(store, bot_id, args.members_profile, by="cli migrate")
        for guild_id in guilds:
            if args.role:
                ops.set_member_role(store, bot_id, guild_id, _role(args.role, guild_id), by="cli migrate")
    return _run(lambda: manage.reconcile(bot_id, root=root), bot_id)


# ── actions ──────────────────────────────────────────────────────────────────────────────────────────

def _activate(args: argparse.Namespace) -> int:
    bot_id, guild_id = _bot(args), _guild(args.guild)
    settings = dict(member_role=_role(args.role, guild_id), members_profile=args.members_profile,
                    operators_profile=args.operators_profile if args.operators_profile is not None else ops._KEEP)
    if args.dry_run:
        # The activation on a copy of the store: the plan includes the server it would record.
        print("dry run: the server would be recorded as pending with these settings; Hermes' configuration then:")
        return _run(lambda: manage.preview(bot_id, manage.activation(bot_id, guild_id, **settings), root=_root()),
                    bot_id)
    return _run(lambda: manage.activate(bot_id, guild_id, by="cli", root=_root(), **settings), bot_id)


def _simple(name: str):
    def handler(args: argparse.Namespace) -> int:
        bot_id, guild_id = _bot(args), _guild(args.guild)
        fn = {"finish": manage.finish, "pause": manage.pause, "resume": manage.finish}[name]
        return _run(lambda: fn(bot_id, guild_id, by="cli", root=_root()), bot_id)
    return handler


def _deactivate(args: argparse.Namespace) -> int:
    bot_id, guild_id = _bot(args), _guild(args.guild)
    return _run(lambda: manage.deactivate(bot_id, guild_id, by="cli", purge=args.purge, root=_root()), bot_id)


def _profiles(args: argparse.Namespace) -> int:
    bot_id, guild_id = _bot(args), _guild(args.guild)
    members = ops._KEEP if args.members is None else (None if args.members == "general" else args.members)
    operators = ops._KEEP if args.operators is None else (None if args.operators == "default" else args.operators)
    return _run(lambda: manage.set_profiles(bot_id, guild_id, by="cli", members=members, operators=operators,
                                            root=_root()), bot_id)


def _role_cmd(args: argparse.Namespace) -> int:
    bot_id, guild_id = _bot(args), _guild(args.guild)
    return _run(lambda: manage.set_member_role(bot_id, guild_id, _role(args.role, guild_id), by="cli",
                                               root=_root()), bot_id)


def _general(args: argparse.Namespace) -> int:
    bot_id = _bot(args)
    return _run(lambda: manage.set_general_profile(bot_id, None if args.name == "none" else args.name, by="cli",
                                                   root=_root()), bot_id)


def _apply(args: argparse.Namespace) -> int:
    bot_id = _bot(args)
    return _run(lambda: manage.reconcile(bot_id, root=_root(), dry_run=args.dry_run), bot_id)


def _uninstall(args: argparse.Namespace) -> int:
    bot_id = _bot(args)
    code = _run(lambda: manage.uninstall(bot_id, by="cli", root=_root(), dry_run=args.dry_run,
                                         force=getattr(args, "yes", False)), bot_id)
    if code == 0 and not args.dry_run:
        print("restart the gateway; then `hermes ctx-discord-policy release` gives back what the plugin wrote into "
              "member and operator profiles")
    return code


def _release(args: argparse.Namespace) -> int:
    left: list[str] = []

    def release() -> apply_mod.Report:
        report = manage.release(root=_root(), dry_run=args.dry_run)
        left.extend(report.problems)
        return report
    return _run(release, "") or (1 if left else 0)       # a profile that was not given back is no success for a script


def _export(args: argparse.Namespace) -> int:
    snapshot = manage.store(_root()).read()
    print(json.dumps(ops.export(snapshot, getattr(args, "bot", None), args.guild), indent=2, sort_keys=True))
    return 0


def _import(args: argparse.Namespace) -> int:
    bot_id, guild_id = _bot(args), _guild(args.guild)
    payload = json.loads(Path(args.file).read_text(encoding="utf-8"))
    guild = payload
    if isinstance(payload, dict) and "bots" in payload:
        guild = next(iter(next(iter(payload["bots"].values()))["guilds"].values()))
    # Only settings: a server's state, member role and profiles change through the actions above.
    settings = {k: v for k, v in guild.items() if k not in ("state", "admission", "profiles")}
    current = manage.store(_root()).read().guild(bot_id, guild_id) or {}
    for key in ("state", "admission", "profiles"):
        if key in current:
            settings[key] = current[key]
    try:
        with ops.origin("cli"):
            ops.import_guild(manage.store(_root()), bot_id, guild_id, settings, by="cli",
                             prompt_cap=config.setting(_root(), "guild_prompt_max_chars"))
    except (SchemaError, StoreError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(f"server {guild_id}: settings imported (state, member role and profiles unchanged)")
    return 0


# ── wiring ───────────────────────────────────────────────────────────────────────────────────────────

def setup(parser: argparse.ArgumentParser) -> None:
    parser.add_argument("--bot", help="the bot's Discord application id (when the store knows several)")
    sub = parser.add_subparsers(dest="command")
    sub.add_parser("status", help="servers, member profiles, the gateway, what is pending").set_defaults(fn=_status)
    p = sub.add_parser("plan", help="what `apply` would change in Hermes' configuration")
    p.set_defaults(fn=_apply, dry_run=True)
    p = sub.add_parser("apply", help="bring Hermes' configuration to the policy store")
    p.add_argument("--dry-run", action="store_true")
    p.set_defaults(fn=_apply)
    p = sub.add_parser("activate", help="start activating a server (routes now, members after a restart)")
    p.add_argument("guild")
    p.add_argument("--role", help="the member role's id, or 'everyone' for every member of the server")
    p.add_argument("--members-profile", help="the member profile members' turns run in (one that passes "
                   "the member-profile check once prepared)")
    p.add_argument("--operators-profile", help="the profile the operators' turns in this server run in")
    p.add_argument("--dry-run", action="store_true")
    p.set_defaults(fn=_activate)
    for name, text in (("finish", "let a pending server's members in, once their route is in force"),
                       ("pause", "keep a server's members out (routes stay)"),
                       ("resume", "let a paused server's members in again")):
        p = sub.add_parser(name, help=text)
        p.add_argument("guild")
        p.set_defaults(fn=_simple(name))
    p = sub.add_parser("deactivate", help="take a server out (members, routes, entries)")
    p.add_argument("guild")
    p.add_argument("--purge", action="store_true", help="also delete the server's settings")
    p.set_defaults(fn=_deactivate)
    p = sub.add_parser("profiles", help="set a server's members' or operators' profile")
    p.add_argument("guild")
    p.add_argument("--members", help="a member profile (one that passes the member-profile check once "
                   "prepared), or 'general'")
    p.add_argument("--operators", help="a profile, or 'default'")
    p.set_defaults(fn=_profiles)
    p = sub.add_parser("role", help="set a server's member role ('everyone' for the server's @everyone role)")
    p.add_argument("guild")
    p.add_argument("role")
    p.set_defaults(fn=_role_cmd)
    p = sub.add_parser("general-profile", help="the member profile of the catch-all route ('none' to clear)")
    p.add_argument("name")
    p.set_defaults(fn=_general)
    p = sub.add_parser("check-profile", help="does a profile pass the member-profile check?")
    p.add_argument("name")
    p.set_defaults(fn=_profile_check)
    p = sub.add_parser("migrate", help="take over the settings of plugin 3.x")
    p.add_argument("--members-profile", help="the restricted profile members' turns run in (every server)")
    p.add_argument("--role", help="the member role of every migrated server ('everyone' or a role id)")
    p.add_argument("--dry-run", action="store_true")
    p.set_defaults(fn=_migrate)
    p = sub.add_parser("uninstall", help="every server out, then the plugin's entries out of config.yaml")
    p.add_argument("--dry-run", action="store_true")
    p.add_argument("--yes", action="store_true",
                   help="uninstall although it would leave the bot more open (the catch-all route gone while Hermes "
                        "lets in people without a member role, or an admin list empty); it says what follows")
    p.set_defaults(fn=_uninstall)
    p = sub.add_parser("release", help="after uninstall and a restart: give back member and operator profiles")
    p.add_argument("--dry-run", action="store_true")
    p.set_defaults(fn=_release)
    p = sub.add_parser("export", help="print a server's settings as JSON")
    p.add_argument("--guild")
    p.set_defaults(fn=_export)
    p = sub.add_parser("import", help="replace a server's settings from an export (state, role, profiles stay)")
    p.add_argument("file")
    p.add_argument("--guild", required=True)
    p.set_defaults(fn=_import)


def handler(args: argparse.Namespace) -> int:
    fn = getattr(args, "fn", None)
    if fn is None:
        return _status(args)
    return int(fn(args) or 0)


def register(ctx: Any) -> None:
    register_cli = getattr(ctx, "register_cli_command", None)
    if callable(register_cli):
        register_cli("ctx-discord-policy", "ctx_discord_policy: servers, member profiles, Hermes' configuration",
                     setup, handler, description=__doc__.splitlines()[0])
