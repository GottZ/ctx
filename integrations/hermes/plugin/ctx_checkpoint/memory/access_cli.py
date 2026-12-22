"""``hermes ctx_checkpoint access <status|check|provision|reset-marker>``.

Operator tools for access-group bindings (design 02 §4.7): ``status`` reads the per-binding status
files without network; ``check`` proves a group's fields (E1 to E7) and names every broken rule with
the expected value, then the configuration warnings; ``provision`` computes scope names and the
label, checks ctx's list of the tenant's keys, calls ``keyset-provision`` (with ``--replace``, naming by
id the keys it verified) with a tenant-admin key read from a named variable (never stored), adds the new
key to the profile's ``.env`` — check, requests and line under the profile's provision lock — and prints the
``/policy`` lines (``--emit-yaml``: the whole group entry); ``reset-marker`` lowers the profile's markers.

Every command works on the home it is given (the CLI's: the profile ``hermes -p <profile>`` runs in).
The plugin never reads the core's ``gateway.access_groups`` (design 02 A02-L9): ``check`` takes the
group's fields as ``--field name=value``, as ``/policy field`` takes them. No key value is printed,
logged or written anywhere but the one ``.env`` line ``provision`` adds (through Hermes' ``.env`` writer).

Naming (design 02 §3.4): a ctx scope name is 1 to 24 characters of lowercase letters, digits and
inner hyphens (ctx ``scopeNamePattern``). Group names may hold ``_``, ``-`` and 32 characters: ``_``
becomes ``-`` (so ``a_b`` and ``a-b`` are the same scope and refused as a collision), the edges are
cleaned, the text is cut; when the edges were cleaned or the text cut, its last four characters are
a hash of the original. One tenant per operator: ``d<server id in base 36>-k`` and
``d<server id in base 36>-<group part of at most 9>``; one tenant per community: ``k`` and
``<group>``. The key variable is ``CTX_KEY_<server id>_<PROFILE>`` (profile upper-cased, ``-`` as
``_``), at most 64 characters (a hash suffix replaces the rest).
"""

from __future__ import annotations

import argparse
import contextlib
import contextvars
import errno
import hashlib
import http.client
import io
import json
import os
import re
import secrets
import stat
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Collection, Iterator, Mapping, Sequence
from pathlib import Path
from typing import Any

from . import access, narrowing
from . import client as _client
from . import config as _config
from . import status as _status
from .config import FACT_STATE_DIR, derive_profile_name, env_secret, umbrella_section

try:
    import fcntl
except ImportError:  # no file lock on this platform: provision refuses (its lock fails closed)
    fcntl = None  # type: ignore[assignment]

# ctx: go/internal/handler/tenant_manage.go scopeNamePattern (name part of <slug>:<name>).
SCOPE_NAME = re.compile(r"^[a-z0-9](?:[a-z0-9-]{0,22}[a-z0-9])?$")
# Hermes: hermes_cli/access_fields.py ENV_NAME.
ENV_NAME = re.compile(r"^[A-Z][A-Z0-9_]{0,63}$")
KNOWLEDGE = "k"
# Hermes: gateway/access_groups.py _GROUP_NAME and ID; a platform name; a profile name.
GROUP_NAME = re.compile(r"^[a-z0-9][a-z0-9_-]{0,31}$")
NUMERIC_ID = re.compile(r"^[0-9]{1,20}$")
PLATFORM_NAME = re.compile(r"^[a-z0-9_]{1,32}$")
SERVER_ID = re.compile(r"^[A-Za-z0-9]{1,32}$")
PROFILE_NAME = re.compile(r"^[a-z0-9][a-z0-9_-]{0,63}$")
# Characters of a group part per tenant layout (design 02 §3.4): one tenant per operator leaves 9 after
# ``d<server id in base 36>-`` (a 64-bit id is at most 13 base-36 digits), one per community all 24.
GROUP_PART_MAX = 9
SCOPE_NAME_MAX = 24
HASH_CHARS = 4
# The server part of a scope name: ``d`` and the id in base 36 (14 characters at most).
SERVER_PART_MAX = 14
# A ctx key as ``.env`` holds it unquoted (ctx mints hex); anything else is not written.
KEY_VALUE = re.compile(r"^[A-Za-z0-9_.~-]{16,512}$")
# Bound of one operator request (keyset-provision runs one transaction under the tenant's lock).
REQUEST_TIMEOUT_S = 30.0
_BASE_URL_ENV = re.compile(r"^(?:CTX_BASE_URL|CTX_BASE_URL_[A-Z0-9_]+)$")
# One provision at a time per profile home (in ctx_state/): its key check, the requests that change ctx,
# its .env line and its record run under this lock, which fails closed — a run that cannot have it
# within PROVISION_LOCK_WAIT_S sends nothing. The .env line itself is written through Hermes' own .env
# writer, under Hermes' .env lock. It binds the runs of one machine; runs on two machines share none.
PROVISION_LOCK_FILE = "access-provision.lock"
PROVISION_LOCK_WAIT_S = 5.0
PROVISION_LOCK_POLL_S = 0.05
# The sets this profile home sent and wrote no .env line for yet (in ctx_state/, a JSON object with one note
# per set, by its request id: {"label", "url", "tenant", "sent": time, "group": the group's name, "request":
# the set's X-Request-ID, "id": the key's id once ctx answered}; no .json name, so the state pruning keeps
# it. Up to 0.21.0 there was one note per label, under the label, and it named no server). Only the key such a note
# of the same group explains is retired without --replace: the noted id, or without one the key that carries the
# noted request id as its client_ref, or in its create row in ctx's audit trail; every other key of the label is
# another machine's, or one made by hand.
PENDING_FILE = "access-provision.pending"
# The X-Request-ID a run sends its keyset-provision with, chosen and noted before it is sent: 32 random hex
# digits (ctx keeps a client's id of 1 to 64 hex digits and "-", go:handler/middleware.go isValidRequestID).
# The set also names it as the client_ref of its key, which ctx (5.103.57 on) stores and api-key-list answers.
# For an older ctx: it stamps the request id on the transaction of the set, and the audit row of every key the
# set makes carries it (docs/security.md "Who and how": metadata.request_id; a tenant-admin reads its tenant's
# rows with GET /api/audit). A proxy that sets its own id leaves no such proof there: the repeat then names the
# key with the way by hand instead of retiring it.
REQUEST_ID = re.compile(r"^[0-9a-f]{32}$")
_REQUEST_ID_BYTES = 16
# A ctx before 5.103.57 knows neither ``replace_ids`` nor ``client_ref`` and refuses the set that names them with
# 400 and the text of Go's decoder (go:handler/blocktype_manage.go decodeStrict), before anything is made.
_OLDER_CTX = re.compile(r'\bunknown field "(?:replace_ids|client_ref)"')
_SET_REQUEST_ID: contextvars.ContextVar[str] = contextvars.ContextVar("ctx_checkpoint_set_request_id", default="")
# The keys this profile home made (in ctx_state/, a JSON object key id -> {"label", "platform", "server",
# "group", "variable", "digest", "url", "tenant"}, the digest of the key as narrowing.key_digest gives it,
# never the key, and the ctx server URL and tenant slug the key was made at; no .json name, so the state
# pruning keeps it), written when ctx answers the set. What ctx stores of a key cannot tell its group: the
# label names server and profile, the home scope the group's name with "_" as "-". --replace rotates only
# keys recorded here for the same platform, server and group (or explained by that group's own stopped
# run). A run that wrote its .env line keeps only its key's record of the label, and drops the records of
# keys of its ctx and tenant that its check did not find active and that no .env line holds any more.
KEYS_FILE = "access-provision.keys"
_KEY_RECORD = ("label", "platform", "server", "group", "variable", "digest", "url", "tenant")
# The most bytes PENDING_FILE and KEYS_FILE may hold: a record of the longest form is about 600 bytes
# (measured: 251 for a Discord server, a group and a profile of seven letters), so 8 MiB hold some 14 000
# records, seven times the target of 2 000 groups in one profile home. A file that is larger, or that
# cannot be read, is never taken for an empty one: provision refuses to run on it, and a write that would
# pass the bound fails (the records stay as they were).
PROVISION_STATE_MAX_BYTES = 8 * 1024 * 1024
_STANDARD_KEYS = ("CTX_KEY", "CTX_API_KEY")
_BASE36 = "0123456789abcdefghijklmnopqrstuvwxyz"
_REVOKE = (
    "To cut a group off: deactivate its key (ctx manage api-key-update with active=false); ctx checks the key on "
    "every request, without a cache. A base-block text already rendered stays in the hook's cache until it "
    "expires (base_cache_s)."
)


# -- names ---------------------------------------------------------------------------------------


def _base36(number: int) -> str:
    out = ""
    while True:
        number, digit = divmod(number, 36)
        out = _BASE36[digit] + out
        if not number:
            return out


def _hash(text: str, chars: int) -> str:
    return _base36(int(hashlib.sha256(text.encode("utf-8", "surrogatepass")).hexdigest(), 16))[-chars:]


def _server_part(scope_id: str) -> str:
    """``d`` and a numeric server id in base 36; another id lower-cased behind ``s``; a hash when
    neither fits :data:`SERVER_PART_MAX`."""
    text = str(scope_id)
    part = "d" + _base36(int(text)) if text.isascii() and text.isdigit() else "s" + text.lower()
    if len(part) <= SERVER_PART_MAX and SCOPE_NAME.match(part):
        return part
    return "h" + _hash(text, SERVER_PART_MAX - 1)


def _group_part(group: str, budget: int) -> str:
    """The scope-name part of a group: lower case, ``_`` as ``-``; when the edges had to be cleaned,
    another character dropped or the text cut, the last four characters are a hash of the name."""
    plain = str(group).lower().replace("_", "-")
    if len(plain) <= budget and SCOPE_NAME.match(plain):
        return plain
    kept = re.sub(r"[^a-z0-9-]", "", plain).strip("-")[: budget - HASH_CHARS].rstrip("-")
    return kept + _hash(str(group), HASH_CHARS)


def scope_layout(scope_id: str, groups: Sequence[str], *, per_community: bool = False) -> Mapping[str, str]:
    """The ctx scope name (name part, no slug) for the server's knowledge scope (key ``"k"``) and for
    each group in *groups*; ``ValueError`` when two map to the same name."""
    if per_community:
        prefix, budget = "", SCOPE_NAME_MAX
    else:
        prefix, budget = f"{_server_part(scope_id)}-", GROUP_PART_MAX
    layout: dict[str, str] = {KNOWLEDGE: f"{prefix}{KNOWLEDGE}"}
    owner: dict[str, str | None] = {layout[KNOWLEDGE]: None}  # None: the knowledge scope (a group may be "k")
    for group in groups:
        name = prefix + _group_part(str(group), budget)
        if not SCOPE_NAME.match(name):
            raise ValueError(f"group {group!r} gives no ctx scope name")
        if name in owner and owner[name] != group:
            other = "the knowledge scope" if owner[name] is None else f"group {owner[name]!r}"
            raise ValueError(f"group {group!r} and {other} map to the same ctx scope {name}")
        owner[name] = group
        layout[str(group)] = name
    return layout


def key_env_name(scope_id: str, profile: str) -> str:
    """The ``.env`` variable holding a restricted group's key on server *scope_id* served by
    *profile*: ``CTX_KEY_<SERVER>_<PROFILE>`` (the form rule E1 asks of a restricted group's ``key``,
    ``access.restricted_key_prefix``), cut with a hash suffix to 64 characters. ``ValueError`` when the
    server id cannot be part of a variable name."""
    prefix = access.restricted_key_prefix(scope_id)
    if prefix is None:
        raise ValueError("the server id cannot be part of a variable name (letters and digits only)")
    part = re.sub(r"[^A-Z0-9_]", "_", str(profile).upper())
    name = prefix + part
    if len(name) > 64:
        digest = hashlib.sha256(str(profile).encode("utf-8", "surrogatepass")).hexdigest()[:8].upper()
        keep = 64 - len(prefix) - 1 - len(digest)
        if keep < 1:
            raise ValueError("the server id leaves no room for the profile in a variable name")
        name = f"{prefix}{part[:keep].rstrip('_') or 'P'}_{digest}"
    if not ENV_NAME.match(name) or len(name) <= len(prefix):
        raise ValueError("the profile gives no variable name")
    return name


# -- command line --------------------------------------------------------------------------------


class _Usage(Exception):
    """A wrong argument: printed with ``✗``, exit code 2, nothing sent or written."""


def add_arguments(parser: argparse.ArgumentParser) -> None:
    """The ``access`` subcommands on *parser* (``hermes ctx_checkpoint access`` and :func:`run_access`)."""
    subs = parser.add_subparsers(dest="access_command")
    status = subs.add_parser("status", help="Show every access-group binding of this profile (no network)")
    status.add_argument("--server", help="Only this server, as <platform>:<server id>")
    check = subs.add_parser("check", help="Prove a group's fields against ctx (E1 to E7) and warn of risky setups")
    check.add_argument("--server", required=True, help="<platform>:<server id>")
    check.add_argument("--profile", help="The profile serving the group (default: this profile)")
    check.add_argument("--group", default="", help="The group's name (shown only)")
    strictness = check.add_mutually_exclusive_group()
    strictness.add_argument("--restricted", action="store_true", help="The group is restricted (default)")
    strictness.add_argument("--unrestricted", action="store_true", help="The group is not restricted")
    check.add_argument(
        "--field",
        action="append",
        default=[],
        metavar="NAME=VALUE",
        help="A ctx_checkpoint field of the group as /policy field takes it (lists comma-separated); repeatable",
    )
    provision = subs.add_parser("provision", help="Create a restricted group's ctx scopes and key and add the key")
    provision.add_argument("--server", required=True, help="<platform>:<server id>")
    provision.add_argument("--profile", help="The profile serving the group (default: this profile)")
    provision.add_argument("--group", required=True, help="The group's name in gateway.access_groups")
    provision.add_argument(
        "--read", action="extend", nargs="+", default=[], metavar="SCOPE", help="More scopes the group reads"
    )
    provision.add_argument("--admin-key-env", required=True, metavar="VAR", help="Variable holding a tenant-admin key")
    provision.add_argument("--base-url-env", metavar="VAR", help="CTX_BASE_URL_<...>: another ctx server (https)")
    provision.add_argument("--per-community", action="store_true", help="Scope names for a tenant of this server alone")
    provision.add_argument("--roles", default="", help="Role ids of the group, for --emit-yaml and /policy group")
    provision.add_argument("--users", default="", help="User ids of the group, for --emit-yaml and /policy group")
    provision.add_argument("--emit-yaml", action="store_true", help="Also print the group entry with its fields")
    provision.add_argument(
        "--replace",
        action="store_true",
        help="Rotate the key of this same group: a new key in the .env, the earlier one deactivated (no other group)",
    )
    reset = subs.add_parser("reset-marker", help="Lower this profile's markers (it served restricted/governed groups)")
    reset.add_argument("--profile", help="The profile (shown; the markers are this profile's)")
    reset.add_argument("--restricted", action="store_true", help="Lower restricted_seen")
    reset.add_argument("--governed", action="store_true", help="Lower governed_seen")


def run_access(argv: Sequence[str], *, hermes_home: str) -> int:
    """Run ``access <argv...>`` for the home; the exit code (2: wrong arguments)."""
    parser = argparse.ArgumentParser(prog="hermes ctx_checkpoint access")
    add_arguments(parser)
    usage = io.StringIO()
    try:
        with contextlib.redirect_stderr(usage):
            args = parser.parse_args(list(argv))
    except SystemExit as exit_:
        print(usage.getvalue().strip())
        return int(exit_.code or 0)
    return run_parsed(args, hermes_home=hermes_home)


def run_parsed(args: argparse.Namespace, *, hermes_home: str) -> int:
    """Run the parsed ``access`` command (``hermes ctx_checkpoint access …`` parses on its own tree)."""
    commands = {"status": _cmd_status, "check": _cmd_check, "provision": _cmd_provision, "reset-marker": _cmd_reset}
    command = commands.get(getattr(args, "access_command", None) or "")
    if command is None:
        print("Usage: hermes ctx_checkpoint access <status|check|provision|reset-marker>")
        return 2
    try:
        return command(args, str(hermes_home))
    except _Usage as exc:
        print(f"✗ {exc}")
        return 2


def _server(value: str | None) -> tuple[str, str]:
    platform, colon, scope_id = str(value or "").partition(":")
    if not (colon and PLATFORM_NAME.match(platform) and SERVER_ID.match(scope_id)):
        raise _Usage("--server takes <platform>:<server id> (for example discord:123456789012345678)")
    return platform, scope_id


def _profile(args: argparse.Namespace, home: str) -> str:
    profile = getattr(args, "profile", None) or derive_profile_name(home)
    if not PROFILE_NAME.match(profile):
        raise _Usage("--profile takes a profile name")
    if profile != derive_profile_name(home):
        print(f"  note: this runs in profile {derive_profile_name(home)} ({home}); its files are the ones used")
    return profile


def _known_profile(home: str) -> str | None:
    """The name of the profile at *home* where it is certain: a home ``…/profiles/<name>`` or the
    account's default home (``default``); ``None`` for any other home."""
    parts = Path(home).expanduser().parts
    if len(parts) >= 2 and parts[-2] == "profiles" and parts[-1]:
        return parts[-1]
    try:
        from hermes_constants import account_default_hermes_home

        if os.path.realpath(home) == os.path.realpath(str(account_default_hermes_home())):
            return "default"
    except Exception:
        return None
    return None


def _own_profile_only(args: argparse.Namespace, home: str, command: str) -> None:
    """A command that writes into the profile's files refuses to name another profile than the one it
    runs in: the key, its label and ``ungoverned`` would land in the wrong profile."""
    known = _known_profile(home)
    wanted = getattr(args, "profile", None)
    if wanted and known and wanted != known:
        raise _Usage(
            f"this runs in profile {known} ({home}), not {wanted}: run it there, "
            f"hermes -p {wanted} ctx_checkpoint access {command} …"
        )


def _ids(text: str, option: str) -> list[str]:
    items = [item.strip() for item in str(text or "").split(",") if item.strip()]
    if not all(NUMERIC_ID.match(item) for item in items):
        raise _Usage(f"{option} takes numeric ids, comma-separated")
    return items


def _secret(name: str) -> str:
    """The tenant-admin key of ``provision``, which belongs in the shell's environment: the secret scope,
    then the process environment; never printed. ``check`` and ``provision --base-url-env`` read the
    group's variables from the profile only (:func:`_profile_secrets`), as the binding does."""
    try:
        value = env_secret(name)
    except Exception:
        value = ""
    return value or os.environ.get(name, "").strip()


def _profile_secrets(home: str) -> dict[str, str] | None:
    """The profile's own secrets — its ``.env`` and secret sources, the mapping Hermes binds for the
    profile's turns (``agent.secret_scope.build_profile_secret_scope``) — never the environment of the
    shell this runs in, which may carry another profile's values; ``None`` when they cannot be read."""
    try:
        from agent.secret_scope import build_profile_secret_scope

        return {str(name): str(value) for name, value in build_profile_secret_scope(Path(home)).items()}
    except Exception:
        return None


def _shell_has(name: str) -> str:
    """A note when the shell's environment has *name* (never its value)."""
    if not os.environ.get(name):
        return ""
    return " (this shell's environment has it, but that may be another profile's; the gateway reads the profile's)"


def _user_config(home: str) -> dict[str, Any]:
    """The home's config.yaml as written (``{}`` when missing or unreadable)."""
    try:
        from hermes_cli.config import read_user_config_raw

        data = read_user_config_raw(Path(home) / "config.yaml")
    except Exception:
        return {}
    return data if isinstance(data, dict) else {}


def _profile_url(home: str) -> str:
    config = _user_config(home)
    return _config.profile_base_url(home, umbrella_section(config), config.get("mcp_servers"))


def _env_names(home: str) -> tuple[str, ...]:
    """The variable names of the home's ``.env`` (values dropped at once; Hermes' tokenizer)."""
    path = Path(home) / ".env"
    if not path.is_file():
        return ()
    try:
        from agent.secret_scope import load_env_file

        return tuple(load_env_file(path))
    except Exception:
        return ()


# -- status --------------------------------------------------------------------------------------


def _yes(value: bool) -> str:
    return "yes" if value else "no"


def _cmd_status(args: argparse.Namespace, home: str) -> int:
    server = _server(args.server) if args.server else None
    markers = access.read_markers(home)
    print(f"ctx_checkpoint access groups — profile {derive_profile_name(home)} ({home})")
    print(f"  markers: restricted_seen {_yes(markers.restricted_seen)}, governed_seen {_yes(markers.governed_seen)}")
    rows = [row for row in _status.read_access(home) if server is None or (row["platform"], row["scope_id"]) == server]
    for name in _status.unreadable_access(home):
        print(f"  ✗ {name} cannot be read: the state of its bindings is unknown")
    if not rows:
        print("  no access-group binding recorded" + (" for that server" if server else ""))
    for row in rows:
        kind = _status.access_class(row)
        mark = {"bound": "✓", "unset": "·", "off": "✗"}.get(kind, "?")
        state = row["state"] or "no binding state recorded yet"
        print(f"  {mark} {row['platform']}:{row['scope_id']} · profile {row['profile']} · {state}")
        for rule, expected in (row.get("rules") or {}).items():
            print(f"      {rule}: expected {expected}")
        detail = [
            f"tenant {row.get('tenant_slug') or '?'}",
            f"read {','.join(row.get('read') or []) or '?'}",
            f"write {row.get('write') or '?'}",
            f"key digest {row.get('key_digest') or '?'}",
            f"since {row.get('since') or '?'}",
        ]
        print(f"      {' · '.join(detail)}")
        for group, entry in sorted(_status.base_block_groups(row).items()):
            print(f"      {_status.base_block_line(group, entry)}")
        print(f"      status file: {row['file']}")
    seen = _status.read_sessions_without_access(home)
    on_profile = sorted((platform, kinds["profile"]) for platform, kinds in seen.items() if "profile" in kinds)
    if on_profile and server is None:
        names = ", ".join(f"{platform} (since {since})" for platform, since in on_profile)
        print(
            f"  ! messaging sessions without an access group ran on the profile's connection: {names}. They read "
            "and write with the profile's own key; for a profile that serves Discord set "
            "memory.ctx_checkpoint.ungoverned: local"
        )
    print(f"  {_REVOKE}")
    return 0


# -- check ---------------------------------------------------------------------------------------


def _field_value(name: str, text: str) -> Any:
    """A ``--field`` value as ``/policy field`` types it by the schema (lists comma-separated)."""
    kind = access.SCHEMA[name]["type"]
    if kind == "list":
        return [item.strip() for item in text.split(",") if item.strip()]
    if kind == "bool":
        lowered = text.strip().lower()
        if lowered not in ("true", "false", "yes", "no", "on", "off", "1", "0"):
            raise _Usage(f"field {name} takes true or false")
        return lowered in ("true", "yes", "on", "1")
    if kind == "int":
        try:
            return int(text)
        except ValueError:
            raise _Usage(f"field {name} takes a whole number") from None
    return text


def _fields(items: Sequence[str]) -> dict[str, Any]:
    fields: dict[str, Any] = {}
    for item in items:
        name, eq, value = str(item).partition("=")
        name = name.strip().removeprefix(f"{access.NAMESPACE}.")
        if not eq or name not in access.SCHEMA:
            raise _Usage(f"--field takes <name>=<value> with a field of {access.NAMESPACE}: {', '.join(access.SCHEMA)}")
        fields[name] = _field_value(name, value)
    return fields


def _cmd_check(args: argparse.Namespace, home: str) -> int:
    platform, scope_id = _server(args.server)
    profile = _profile(args, home)
    strict = not args.unrestricted
    raw = _fields(args.field)
    print(
        f"access check — {platform}:{scope_id} · group {args.group or '?'} · profile {profile} · "
        f"{'restricted' if strict else 'not restricted'}"
    )
    parsed = access.parse_fields(raw, scope_id=scope_id, strict=strict)
    proof: dict[str, Any] = {}
    if isinstance(parsed, access.FieldError):
        print(f"  ✗ E1 field {parsed.field}: expected {parsed.reason}")
        broken = 1
    elif not parsed.enabled:
        print("  · enabled is false: this group gets no ctx, nothing to prove")
        broken = 0
    elif not parsed.key:
        print("  · no key: this group gets no ctx of its own (memory.ctx_checkpoint.governed_unbound decides)")
        broken = 0
    else:
        broken, proof = _prove(home, platform, scope_id, profile, strict, parsed)
        unchecked = []
        if parsed.base_blocks:
            unchecked.append("the base blocks (E6; `access status` shows what the hook did with them)")
        if not strict and parsed.store and parsed.store != parsed.write:
            unchecked.append("the store client of field store")
        if unchecked:
            print(f"  · not checked here: {'; '.join(unchecked)}")
    warnings = _warnings(home, platform, strict, proof)
    for warning in warnings:
        print(f"  ⚠ {warning}")
    print(
        f"result: {broken} {'rule' if broken == 1 else 'rules'} broken, "
        f"{len(warnings)} {'warning' if len(warnings) == 1 else 'warnings'}"
    )
    return 1 if broken else 0


def _prove(
    home: str, platform: str, scope_id: str, profile: str, strict: bool, fields: access.GroupFields
) -> tuple[int, dict[str, Any]]:
    """The proof of the binding as the provider makes it (design 02 §4.2 step 5): URL, key, E7 inputs,
    the narrowed and the unnarrowed ``whoami`` judged by ``narrowing.evaluate``, and the write client's
    own proof when the group writes. Prints a line per rule; the broken count and the raw answers."""
    secrets = _profile_secrets(home)
    if secrets is None:
        print("  ✗ the profile's secrets (its .env and secret sources) cannot be read")
        return 1, {}
    if fields.base_url:
        url = secrets.get(fields.base_url, "").strip()
        if not url:
            print(
                f"  ✗ base_url: {fields.base_url} is not in the profile's .env or its secret sources"
                f"{_shell_has(fields.base_url)}"
            )
            return 1, {}
        if not access.valid_base_url(url):
            print(f"  ✗ base_url: expected an https URL of a ctx server in {fields.base_url}")
            return 1, {}
    else:
        url = _profile_url(home)
        if not url:
            print("  ✗ base_url: expected a ctx server URL of the profile (CTX_BASE_URL or rest_base_url)")
            return 1, {}
    print(f"  ctx server: {_status.display_url(url)}")
    key = secrets.get(fields.key, "").strip()
    if not key:
        print(f"  ✗ key: {fields.key} is not in the profile's .env or its secret sources{_shell_has(fields.key)}")
        return 1, {}
    inputs = access.e7_inputs(home, platform) if strict else ((), ())
    settings = access.load_settings(home)
    budget = REQUEST_TIMEOUT_S
    narrowing.reset_proofs()
    try:
        plain = _client.CtxClient(url, key, timeout=budget)
        unnarrowed = narrowing.whoami_raw(plain, narrowed=False, budget_s=budget)
        read, write = fields.read, fields.write
        if not (read and write):  # an unrestricted group takes what it does not name from the key
            home_scope = unnarrowed.get("home_scope")
            write = write or (home_scope if isinstance(home_scope, str) else "")
            known = unnarrowed.get("read_scopes")
            read = read or tuple(
                str(s) for s in (known if isinstance(known, list) else ()) if s not in (home_scope, write)
            )
            if not read or len(read) > access.READ_MAX:
                print(f"  ✗ read: expected 1 to {access.READ_MAX} scopes; the key reads {len(read)} besides {write}")
                return 1, {"unnarrowed": unnarrowed}
        reader = _client.CtxClient(url, key, timeout=budget, narrowing=narrowing.Narrowing(read=tuple(read)))
        narrowed = narrowing.whoami_raw(reader, narrowed=True, budget_s=budget)
    except (_client.CtxApiError, ValueError) as exc:
        print(f"  ✗ proof: ctx gave no identity of the key ({_status.redact_error(exc, (key,))})")
        return 1, {}
    expect = narrowing.Expect(
        narrowing=narrowing.Narrowing(read=tuple(read)),
        strict=strict,
        tenant=fields.tenant or None,
        label=narrowing.expected_label(platform, scope_id, profile) if strict else None,
        env_names=tuple(inputs[0]) if inputs else (),
        platform_toolsets=tuple(inputs[1]) if inputs else (),
        scope_id=scope_id,
        write=write or None,
    )
    verdict = narrowing.evaluate(narrowed, unnarrowed, expect)
    failed = dict(verdict.detail)
    if strict and inputs is None:
        failed["E7"] = f"a readable .env and a saved toolset list platform_toolsets.{platform} in the profile"
    for rule in ("E2", "E3", "E4", "E5", "E7"):
        if rule in failed:
            print(f"  ✗ {rule}: expected {failed[rule]}")
    held = [rule for rule in ("E2", "E3", "E4", "E5", "E7") if rule not in failed and (strict or rule in ("E3", "E5"))]
    if held:
        print(f"  ✓ {' '.join(held)} hold")
    broken = len(failed)
    capture = fields.capture if fields.capture is not None else not strict
    if capture and (not strict or "capture" in settings["restricted_allow"]):
        broken += _prove_writer(url, key, write, fields.tenant, scope_id)
    return broken, {"unnarrowed": unnarrowed, "tenant": fields.tenant, "read": read, "write": write}


def _prove_writer(url: str, key: str, write: str, tenant: str, scope_id: str) -> int:
    """The write client's own proof (E5, E3's home scope): a group that writes needs it."""
    try:
        writer = _client.CtxClient(
            url, key, timeout=REQUEST_TIMEOUT_S, narrowing=narrowing.Narrowing(read=(write,), write=write)
        )
        raw = narrowing.whoami_raw(writer, narrowed=True, budget_s=REQUEST_TIMEOUT_S)
    except (_client.CtxApiError, ValueError) as exc:
        print(f"  ✗ write client: ctx refused the write narrowing ({_status.redact_error(exc, (key,))})")
        return 1
    verdict = narrowing.evaluate(
        raw,
        None,
        narrowing.Expect(
            narrowing=narrowing.Narrowing(read=(write,), write=write),
            strict=False,
            tenant=tenant or None,
            label=None,
            env_names=(),
            platform_toolsets=(),
            scope_id=scope_id,
            write=write,
        ),
    )
    for rule in verdict.failed:
        print(f"  ✗ {rule} (write client): expected {verdict.detail.get(rule, '')}")
    return len(verdict.failed)


def _ctx_mcp_entries(config: Mapping[str, Any]) -> list[str]:
    """``mcp_servers`` entries that reach ctx: the one ``memory.ctx_checkpoint.mcp_server`` names
    (``ctx``) and every entry that signs in with a ctx key (``X-Context-Key``, a ``CTX_*`` variable)."""
    servers = config.get("mcp_servers")
    if not isinstance(servers, Mapping):
        return []
    named = str(umbrella_section(dict(config)).get("mcp_server") or "ctx")
    found = []
    for name, entry in servers.items():
        if not isinstance(entry, Mapping) or entry.get("enabled") is False:
            continue
        headers = entry.get("headers")
        signs = isinstance(headers, Mapping) and any(
            str(header).strip().lower() == "x-context-key" or "${CTX_" in str(value) or "${env:CTX_" in str(value)
            for header, value in headers.items()
        )
        if name == named or signs:
            found.append(str(name))
    return sorted(found)


def _warnings(home: str, platform: str, strict: bool, proof: Mapping[str, Any]) -> list[str]:
    """The setups design 02 §4.7 warns of (none of them is a rule a binding fails on)."""
    markers = access.read_markers(home)
    restricted = strict or markers.restricted_seen
    config = _user_config(home)
    out: list[str] = []
    if restricted:
        standard = [name for name in _STANDARD_KEYS if name in _env_names(home)]
        if standard:
            out.append(
                f"the profile's .env holds the standard key {', '.join(standard)} while the profile serves restricted "
                "groups: a session without its access group (a direct message, a route into this profile) or an "
                "older ctx_checkpoint reaches ctx with it. A restricted profile carries no standard key"
            )
        for name in _ctx_mcp_entries(config):
            out.append(
                f"mcp_servers.{name} reaches ctx past the plugin while the profile serves restricted groups: the "
                "model calls its tools with that entry's key, which no access group narrows. Remove it here"
            )
    unnarrowed = proof.get("unnarrowed")
    tenant = proof.get("tenant") or (unnarrowed.get("tenant_slug") if isinstance(unnarrowed, Mapping) else "")
    if isinstance(unnarrowed, Mapping) and tenant and unnarrowed.get("tenant_slug") == tenant:
        known = unnarrowed.get("read_scopes")
        granted = sorted(
            str(s) for s in (known if isinstance(known, list) else ()) if not str(s).startswith(f"{tenant}:")
        )
        if granted:
            out.append(
                f"the key reads scopes of another tenant ({', '.join(granted)}): a tenant grant reaches every key of "
                f"tenant {tenant}, so every restricted binding of the tenant fails E3 at once. Give tenants with "
                "restricted groups no incoming grant"
            )
    if restricted:
        seen = _status.read_sessions_without_access(home)
        if seen:
            names = ", ".join(sorted(seen))
            out.append(
                f"this profile also served messaging sessions without an access group ({names}): a profile of "
                "restricted ctx groups is no catch-all route or member profile of a server that is not governed. "
                "Give those sessions another profile"
            )
    if access.load_settings(home).get("ungoverned") == "profile" and markers.governed_seen:
        out.append(
            "memory.ctx_checkpoint.ungoverned: profile in a profile that serves governed servers: /background, cron "
            "and sessions without their access group take the profile's own connection (private recall can reach a "
            "public channel). Set it to local"
        )
    return out


# -- provision -----------------------------------------------------------------------------------


def _env_writable(name: str) -> None:
    """``ValueError`` when Hermes' ``.env`` writer refuses *name* (a managed install, a variable the
    administrator pins): asked before ctx is, since ``save_env_value`` refuses by returning."""
    try:
        from hermes_cli.config import require_env_writable
    except ImportError as exc:
        raise ValueError("this Hermes offers no .env writer to plugins (hermes_cli.config)") from exc
    require_env_writable(name, "set")


def _mounted(path: Path) -> bool:
    """Whether *path* is a mount of its own (a file bound into a container): no rename goes over it."""
    try:
        mounts = Path("/proc/self/mountinfo").read_text(encoding="utf-8", errors="surrogateescape").splitlines()
    except OSError:
        return os.path.ismount(path)
    points = {line.split(" ")[4] for line in mounts if line.count(" ") > 4}
    return re.sub(r"[\\ \t\n]", lambda found: f"\\{ord(found.group()):03o}", str(path)) in points


def _env_refusal(env_path: Path) -> str:
    """Why Hermes' ``.env`` writer could not replace *env_path* (``""``: nothing seen that would stop it),
    asked before ctx makes a key nobody can store. The writer puts a temp file beside the file (a symlink's
    beside its target, or beside the link where that folder refuses) and renames it over the file; a
    file that is a mount of its own it rewrites in place. So a temp file of its size has to fit there, and the
    file must not be one that cannot be changed at all (a read-only mount, an immutable file). A file mode
    without the write bit is an obstacle only for such a mount: the rename does not ask for it."""
    real = Path(os.path.realpath(env_path))
    for folder in (real.parent, env_path.parent):
        try:
            with tempfile.TemporaryFile(dir=folder) as probe:
                probe.write(b"\0" * ((real.stat().st_size if real.exists() else 0) + len(env_path.name) + 1024))
            break
        except PermissionError as exc:
            if folder == env_path.parent:
                return f"no file can be written in {folder}: {exc.strerror}"
        except OSError as exc:
            return f"no file can be written in {folder}: {exc.strerror}"
    try:
        os.close(os.open(real, os.O_WRONLY | os.O_NONBLOCK))  # opened, never written
    except FileNotFoundError:
        pass
    except OSError as exc:
        if exc.errno != errno.EACCES or _mounted(real):
            return str(exc.strerror)
    return ""


def _write_env_line(home: str, name: str, value: str) -> None:
    """``name=value`` into the profile's ``.env`` through Hermes' own writer (``hermes_cli.config
    .save_env_value``, pointed at *home*): it reads the file, replaces the first line that sets *name* (or
    appends one) and replaces the file under Hermes' ``.env`` lock, so a variable Hermes saves meanwhile is
    neither lost nor overwrites this line; a new file gets Hermes' mode (0600 outside a container), an
    existing one keeps its mode. The caller holds the provision lock. Read back through Hermes' tokenizer:
    raises ``OSError`` when the profile then gives *name* another value (a later line that sets it too),
    ``OSError``/``ValueError`` when it cannot be written."""
    _env_writable(name)
    from hermes_cli.config import save_env_value
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(home)  # Hermes' writer, pointed at this home for this call
    try:
        save_env_value(name, value)
    finally:
        reset_hermes_home_override(token)
    if _env_values(home).get(name) != value:
        raise OSError(
            f"{name} is set by more than one line of the profile's .env, and a later one than the new key's wins: "
            f"remove every line that sets {name}"
        )


class _Busy(Exception):
    """The provision lock of the profile home cannot be had: nothing was sent."""


@contextlib.contextmanager
def _provision_lock(home: str) -> Iterator[None]:
    """The provision lock of *home* (:data:`PROVISION_LOCK_FILE`), held for the key check, the requests
    that change ctx and the ``.env`` line. Fails closed: without a file lock on this platform, with a lock
    file that cannot be opened, or while another run holds it past :data:`PROVISION_LOCK_WAIT_S`,
    ``_Busy`` — before anything is sent. A ``flock`` binds the runs of one machine (and of one file
    system that passes it on); runs on two machines share none."""
    if fcntl is None:
        raise _Busy("this platform offers no file lock (fcntl), and provision runs only under one")
    directory = Path(home) / FACT_STATE_DIR
    try:
        directory.mkdir(parents=True, exist_ok=True)
        fd = os.open(str(directory / PROVISION_LOCK_FILE), os.O_RDWR | os.O_CREAT, 0o600)
    except OSError as exc:
        raise _Busy(f"the lock file in {directory} cannot be opened ({type(exc).__name__})") from None
    try:
        deadline = time.monotonic() + PROVISION_LOCK_WAIT_S
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    raise _Busy("another provision runs in this profile") from None
                time.sleep(PROVISION_LOCK_POLL_S)
            except OSError as exc:  # a file system without flock (ENOLCK, EINVAL): no lock, no run
                raise _Busy(f"the lock file in {directory} cannot be locked ({type(exc).__name__})") from None
        yield
    finally:
        os.close(fd)  # releases the lock


class _Unreadable(OSError):
    """A file of :data:`PENDING_FILE` or :data:`KEYS_FILE` that exists and cannot be read."""


def _state_records(home: str, name: str, fields: Sequence[str]) -> dict[str, dict[str, str]]:
    """The entries of the JSON object in ``ctx_state/<name>`` with their string *fields* (a missing file:
    none). :class:`_Unreadable` when the file exists but cannot be read, is larger than
    :data:`PROVISION_STATE_MAX_BYTES` or holds no JSON object: it is never read as empty, so no write
    replaces what it holds."""
    path = Path(home) / FACT_STATE_DIR / name
    try:
        with path.open("rb") as handle:
            raw = handle.read(PROVISION_STATE_MAX_BYTES + 1)
    except FileNotFoundError:
        return {}
    except OSError as exc:
        raise _Unreadable(f"{path} cannot be read ({type(exc).__name__})") from None
    if len(raw) > PROVISION_STATE_MAX_BYTES:
        raise _Unreadable(f"{path} cannot be read (more than {PROVISION_STATE_MAX_BYTES} bytes)")
    try:
        data = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        data = None
    if not isinstance(data, dict):
        raise _Unreadable(f"{path} cannot be read (no JSON object)")
    entries: dict[str, dict[str, str]] = {}
    for item, entry in data.items():
        if isinstance(entry, Mapping):
            entries[str(item)] = {field: entry[field] for field in fields if isinstance(entry.get(field), str)}
    return entries


def _write_state(home: str, name: str, data: Mapping[str, Any]) -> None:
    """*data* into ``ctx_state/<name>`` through the status writer (atomic, mode 0600); ``OSError`` without
    a write when it would pass :data:`PROVISION_STATE_MAX_BYTES`, so the file stays one the reader takes."""
    size = len(json.dumps(data, ensure_ascii=False, sort_keys=True).encode("utf-8"))  # as the writer dumps it
    if size > PROVISION_STATE_MAX_BYTES:
        raise OSError(f"{FACT_STATE_DIR}/{name} would hold {size} bytes, more than {PROVISION_STATE_MAX_BYTES}")
    _status._write_json_file(Path(home) / FACT_STATE_DIR / name, data)


def _stopped_runs(home: str) -> dict[str, dict[str, str]]:
    """The notes of :data:`PENDING_FILE`, each under its request id."""
    return _state_records(home, PENDING_FILE, ("label", "url", "tenant", "sent", "group", "request", "id"))


def _notes_of(runs: Mapping[str, dict[str, str]], label: str) -> dict[str, dict[str, str]]:
    """The notes of *label*, of whatever server and run: a note proves a key by the key's id or the request
    that made it, so one of another server explains nothing here, one of this server under another URL
    still does, and so does one of a set ctx committed only after a later run had looked. A note of 0.21.0 or
    older names no label, it stands under it."""
    return {slot: note for slot, note in runs.items() if label in (slot, note.get("label"))}


def _same_ctx(one: Mapping[str, str], other: Mapping[str, str]) -> bool:
    """Whether two records name the same ctx server and tenant."""
    urls = [str(entry.get("url") or "").rstrip("/") for entry in (one, other)]
    return urls[0] == urls[1] and one.get("tenant") == other.get("tenant")


def _note_run(home: str, identity: Mapping[str, str], request: str, *, key_id: str = "") -> None:
    """Note in :data:`PENDING_FILE` that this home sends the set *request* (its X-Request-ID) for *identity*
    (``label``, ``group`` and the ``url`` and ``tenant`` of the ctx it goes to), before it is sent, and with
    *key_id* the id ctx answered for it. Raises ``OSError`` on a failed write."""
    runs = _stopped_runs(home)
    note = {name: identity[name] for name in ("label", "url", "tenant", "group")}
    note.update(request=request, sent=runs.get(request, {}).get("sent") or _status._now_text())
    runs[request] = {**note, "id": key_id} if key_id else note
    _write_state(home, PENDING_FILE, runs)


def _end_run(home: str, identity: Mapping[str, str], request: str, spent: Collection[str], *, written: bool) -> None:
    """The run *request* is over (``""``: it is not, its note stays): its note goes, and so do the notes
    *spent* on the keys it retired. When its ``.env`` line is *written*, the other notes of the label at this
    ctx go too: the label's active key is this run's, and ctx refuses a set of theirs that is still on its way
    (409: a first one, and a rotation, whose ``replace_ids`` do not name this key; at a ctx before 5.103.57 a
    late rotation still deactivates it). When ctx refused this set they stay: the key that stood in the way
    may be the one an earlier set made late. Raises ``OSError`` on a failed write."""

    def over(slot: str, note: Mapping[str, str]) -> bool:
        if slot == request or slot in spent:
            return True
        return written and note.get("label") == identity["label"] and _same_ctx(note, identity)

    runs = {slot: note for slot, note in _stopped_runs(home).items() if not over(slot, note)}
    _write_state(home, PENDING_FILE, runs)


def _made_keys(home: str) -> dict[str, dict[str, str]]:
    """The records of :data:`KEYS_FILE` by key id."""
    return _state_records(home, KEYS_FILE, _KEY_RECORD)


def _record_key(
    home: str, key_id: str, record: Mapping[str, str], *, last: bool, live: Collection[str] | None = None
) -> None:
    """Record that this home made *key_id* for *record*'s group; *last* (its ``.env`` line is written):
    the other records of its label at the same ctx and tenant go, since ctx keeps no other active key of a
    label after a set, and with *live* (the ids of the active keys the run's check listed) so do the records
    of that ctx and tenant whose keys are not among them and that no ``.env`` line holds: they tie no key to a
    group any more. The records of another ctx or tenant stay: nothing here says what is active there.
    Raises ``OSError`` on a failed write (:class:`_Unreadable`: the file is not replaced)."""
    records = _made_keys(home)
    if last:
        lines = {(name, narrowing.key_digest(value)) for name, value in _env_values(home).items() if value}

        def superseded(item: str, entry: Mapping[str, str]) -> bool:
            if not _same_ctx(entry, record):
                return False
            if entry.get("label") == record.get("label"):
                return True
            unused = (entry.get("variable"), entry.get("digest")) not in lines
            return live is not None and item not in live and unused

        records = {item: entry for item, entry in records.items() if not superseded(item, entry)}
    records[key_id] = {field: str(record[field]) for field in _KEY_RECORD}
    _write_state(home, KEYS_FILE, records)


def _of_group(entry: Mapping[str, str] | None, group: tuple[str, str, str]) -> bool:
    """Whether a record names the group ``(platform, server id, group name as given)``."""
    return entry is not None and (entry.get("platform"), entry.get("server"), entry.get("group")) == group


@contextlib.contextmanager
def _sent_as(request_id: str) -> Iterator[None]:
    """The requests :func:`_manage_once` sends within carry ``X-Request-ID: request_id``."""
    token = _SET_REQUEST_ID.set(request_id)
    try:
        yield
    finally:
        _SET_REQUEST_ID.reset(token)


def _left_by(url: str, admin_key: str, key: Mapping[str, Any], note: Mapping[str, str]) -> bool:
    """Whether *key* is the one the stopped run of *note* made: the id ctx answered it, or — when the
    answer never came — the key that carries the run's request id (:data:`REQUEST_ID`) as its ``client_ref``;
    a key without one (an older ctx took the set, or the run was one of 0.21.1) by its create row in ctx's
    audit trail. A key made by any other request (another machine's run, a key made by hand) is not, however
    close its time; a note without either proves no key. ``CtxApiError`` when the audit trail does not answer."""
    key_id = str(key.get("id") or "")
    if note.get("id"):
        return key_id == note["id"]
    request = note.get("request") or ""
    if not key_id or not REQUEST_ID.match(request):
        return False
    if key.get("client_ref"):  # whose set made it, as ctx keeps it: no other proof is needed, for or against
        return key["client_ref"] == request
    return _made_by_request(url, admin_key, key_id) == request


def _made_by_request(url: str, admin_key: str, key_id: str) -> str:
    """The request id in the audit row of *key_id*'s creation (``GET /api/audit?entity=api_key&id=…``;
    a tenant-admin reads the rows of its own tenant), ``""`` when there is none. ``CtxApiError`` when ctx
    answers no rows."""
    query = urllib.parse.urlencode({"entity": "api_key", "id": key_id})
    try:
        trail = _client.CtxClient(url, admin_key, timeout=REQUEST_TIMEOUT_S)._request("GET", f"/api/audit?{query}")
    except _client.CtxApiError as exc:
        raise _client.CtxApiError(f"the audit trail of the key {key_id} did not answer ({exc})") from None
    rows = trail.get("rows") if trail.get("success") is True else None
    if not isinstance(rows, list):
        raise _client.CtxApiError(
            f"the audit trail of the key {key_id} answered no rows ({str(trail.get('error') or '')[:120]})"
        )
    for row in rows:
        if isinstance(row, Mapping) and row.get("entity_key") == key_id and row.get("action") == "create":
            meta = row.get("metadata")
            made_by = meta.get("request_id") if isinstance(meta, Mapping) else None
            return made_by if isinstance(made_by, str) else ""
    return ""


class _LabelsTaken(_client.CtxApiError):
    """ctx's 409 of ``keyset-provision`` that names ``labels``: an active key of the tenant that the set does
    not replace carries one of them, a key the set replaces is no member key, or an id of ``replace_ids`` is no
    key of the label (go:keyset_provision.go ``writeKeysetError``)."""

    def __init__(self, message: str, labels: list[str]) -> None:
        super().__init__(message, status=409, from_ctx=True)
        self.labels = labels


def _conflict(exc: urllib.error.HTTPError, client: _client.CtxClient) -> _client.CtxApiError:
    """A 409 answer as an error: :class:`_LabelsTaken` when it names labels, else as the client words it."""
    try:
        body = exc.read(16384).decode("utf-8", "replace")
    except Exception:  # an unreadable body: the status alone
        body = ""
    code, text = _client._parse_error_body(body)
    message = f"HTTP 409{f' [{code}]' if code else ''}: {(client._redact(text) or client._redact(body))[:300]}"
    try:
        labels = json.loads(body).get("labels")
    except (ValueError, AttributeError):
        labels = None
    ours = _client.refused_by_ctx(body)
    named = isinstance(labels, list) and labels and all(isinstance(it, str) and 0 < len(it) <= 200 for it in labels)
    if ours and named:
        return _LabelsTaken(message, [client._redact(item) for item in labels[:64]])
    return _client.CtxApiError(message, status=409, code=code, from_ctx=ours)


def _manage_once(url: str, key: str, payload: Mapping[str, Any]) -> dict[str, Any]:
    """One ``POST /api/manage`` with *key*, without the client's 429 retry (a refused set wrote nothing;
    asking again changes nothing); within :func:`_sent_as`, with its ``X-Request-ID``. Errors are
    ``CtxApiError`` with the key redacted."""
    client = _client.CtxClient(url, key, timeout=REQUEST_TIMEOUT_S)
    if client._url_refused:
        raise _client.CtxApiError(_client.BASE_URL_REFUSED)
    headers = {"X-Context-Key": key, "Content-Type": "application/json", "Accept": "application/json"}
    if _SET_REQUEST_ID.get():
        headers["X-Request-ID"] = _SET_REQUEST_ID.get()
    request = urllib.request.Request(  # noqa: S310 — http(s) only (CtxClient checked the URL)
        f"{client.base_url}/api/manage", data=json.dumps(payload).encode("utf-8"), headers=headers, method="POST"
    )
    failure: _client.CtxApiError | None = None
    try:
        with _client._urlopen(request, timeout=REQUEST_TIMEOUT_S) as answer:
            raw = answer.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as exc:
        failure = _conflict(exc, client) if exc.code == 409 else client._http_failure(exc)
    except (urllib.error.URLError, TimeoutError, OSError, http.client.HTTPException) as exc:
        failure = _client.CtxApiError(f"connection error: {client._redact(exc)}")
    except ValueError:
        failure = _client.CtxApiError("invalid request: key or URL rejected before any connection")
    if failure is not None:
        raise failure
    try:
        data = json.loads(raw)
    except ValueError:
        return {"success": False, "error": "invalid JSON response from CTX"}
    return data if isinstance(data, dict) else {"success": False, "error": "unexpected response shape from CTX"}


def _active_keys(url: str, admin_key: str) -> list[Mapping[str, Any]]:
    """The tenant's active keys as ctx lists them (``api-key-list``); ``CtxApiError`` without a list."""
    listed = _manage_once(url, admin_key, {"action": "api-key-list", "data": {"active_only": True}})
    keys = listed.get("keys")
    if listed.get("success") is not True or not isinstance(keys, list):
        raise _client.CtxApiError(f"api-key-list answered no list ({str(listed.get('error') or '')[:120]})")
    return [key for key in keys if isinstance(key, Mapping)]


def _of_tenant(keys: Sequence[Mapping[str, Any]], slug: str) -> list[Mapping[str, Any]]:
    """The keys homed in a scope of tenant *slug*: ctx lists a server-admin the keys of every tenant."""
    return [key for key in keys if str(key.get("home_scope") or "").startswith(f"{slug}:")]


def _send_set(
    url: str, admin_key: str, scopes: Sequence[str], key: Mapping[str, Any], replaced: Sequence[str], request_id: str
) -> dict[str, Any]:
    """Send the set of one *key*: with the ids of the keys it replaces (*replaced*, the ones the check
    verified; ctx refuses the set while the label has another active key) and *request_id* as the key's
    ``client_ref``. A ctx that knows neither field refused the set for them and made nothing
    (:data:`_OLDER_CTX`): the set is sent again as 0.21.1 sent it, with ``replace_label`` where it replaces
    a key, and the operator is told what that ctx cannot decide."""

    def send(more: Mapping[str, Any]) -> dict[str, Any]:
        data = {"scopes": list(scopes), "keys": [{**key, **more}]}
        with _sent_as(request_id):
            return _manage_once(url, admin_key, {"action": "keyset-provision", "data": data})

    try:
        return send({"replace_ids": list(replaced), "client_ref": request_id})
    except _client.CtxApiError as exc:
        if not (exc.from_ctx and exc.status == 400 and _OLDER_CTX.search(str(exc))):
            raise
    print(
        "  ⚠ this ctx is older than 5.103.57 and knows neither replace_ids nor client_ref: the key set is sent "
        "again without them, as ctx_checkpoint 0.21.1 sent it. "
        + (
            "ctx deactivates every active key of the label when it takes the set, also one made after this run's check"
            if replaced
            else "A run whose answer gets lost finds its key only through ctx's audit trail"
        )
    )
    return send({"replace_label": bool(replaced)})


def _full(scope: str, slug: str) -> str:
    return scope if ":" in scope else f"{slug}:{scope}"


def _policy_value(values: Any) -> str:
    return ",".join(values) if isinstance(values, (list, tuple)) else str(values)


def _yaml(value: Any) -> str:
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, list):
        return "[" + ", ".join(json.dumps(str(item)) for item in value) + "]"
    return json.dumps(str(value))


def _cmd_provision(args: argparse.Namespace, home: str) -> int:
    platform, scope_id = _server(args.server)
    _own_profile_only(args, home, "provision")
    profile = _profile(args, home)
    group = str(args.group)
    if not GROUP_NAME.match(group):
        raise _Usage(f"--group takes a group name as gateway.access_groups names it ({GROUP_NAME.pattern})")
    roles, users = _ids(args.roles, "--roles"), _ids(args.users, "--users")
    try:
        layout = scope_layout(scope_id, [group], per_community=args.per_community)
        variable = key_env_name(scope_id, profile)
    except ValueError as exc:
        raise _Usage(str(exc)) from None
    knowledge, own = layout[KNOWLEDGE], layout[group]
    extra = [str(scope) for scope in args.read]
    for scope in extra:
        if not (SCOPE_NAME.match(scope) or access.SCOPE_PATTERN.match(scope)) or scope in (knowledge, own):
            raise _Usage(f"--read takes other ctx scopes, <name> or <tenant>:<name> ({scope!r})")
    if len(extra) + 1 > access.READ_MAX:
        raise _Usage(f"a group reads at most {access.READ_MAX} scopes")
    if not ENV_NAME.match(str(args.admin_key_env)):
        raise _Usage("--admin-key-env takes a variable name")
    if args.base_url_env is not None and not _BASE_URL_ENV.match(str(args.base_url_env)):
        raise _Usage("--base-url-env takes CTX_BASE_URL or CTX_BASE_URL_<...>")
    label = narrowing.expected_label(platform, scope_id, profile)
    print(f"access provision — {platform}:{scope_id} · group {group} · profile {profile}")
    env_path = Path(home) / ".env"
    try:  # the .env is read before ctx is asked: a key nobody can store is not created
        env_text = env_path.read_text(encoding="utf-8") if env_path.exists() else ""
    except (OSError, UnicodeDecodeError) as exc:
        print(f"  ✗ {env_path} cannot be read ({type(exc).__name__}); nothing was sent")
        return 1
    setters = _env_lines_setting(env_text, variable)
    if setters > 1:  # Hermes' writer replaces the first of them, and the profile reads the last
        print(
            f"  ✗ {variable} is set by {setters} lines of {env_path}: Hermes' .env writer replaces the first, "
            "the profile reads the last, so a new key would not take effect; keep at most one of these lines, "
            "then run the command again; nothing was sent"
        )
        return 1
    try:
        _env_writable(variable)
    except ValueError as exc:
        print(f"  ✗ Hermes' .env writer does not set {variable} here ({str(exc)[:200]}); nothing was sent")
        return 1
    refusal = _env_refusal(env_path)
    if refusal:  # a key made now could not be stored, and every repeat would make another one
        print(f"  ✗ {env_path} cannot be replaced ({refusal}); nothing was sent")
        return 1
    if args.admin_key_env in _env_names(home):
        print(
            f"  ⚠ {args.admin_key_env} is in this profile's .env: a tenant-admin key in a profile that serves "
            "groups is within reach of its tools; keep it in the shell's environment for this command only"
        )
    if args.base_url_env:  # read where the binding and access check read it: never the shell's environment
        secrets = _profile_secrets(home)
        if secrets is None:
            print("  ✗ the profile's .env and secret sources cannot be read; nothing was sent")
            return 1
        url = secrets.get(args.base_url_env, "").strip()
        if not url:
            print(
                f"  ✗ {args.base_url_env} is not in the profile's .env or its secret sources, where the gateway "
                f"and access check read it{_shell_has(args.base_url_env)}; nothing was sent"
            )
            return 1
        if not access.valid_base_url(url):
            print(f"  ✗ {args.base_url_env} holds no https URL of a ctx server; nothing was sent")
            return 1
    else:
        url = _profile_url(home)
    if _status.insecure_http(url):
        print(
            f"  ✗ {_status.display_url(url)} is http:// to a host outside this computer and the local network: "
            "the tenant-admin key would travel unencrypted. Use https; nothing was sent"
        )
        return 1
    admin_key = _secret(args.admin_key_env)
    if not url or not admin_key:
        missing = "the ctx server URL (CTX_BASE_URL or rest_base_url)" if not url else args.admin_key_env
        print(f"  ✗ {missing} is not set; nothing was sent")
        return 1
    try:
        with _provision_lock(home):
            return _provision_locked(
                args,
                home,
                platform=platform,
                scope_id=scope_id,
                profile=profile,
                group=group,
                roles=roles,
                users=users,
                knowledge=knowledge,
                own=own,
                extra=extra,
                variable=variable,
                label=label,
                env_path=env_path,
                url=url,
                admin_key=admin_key,
            )
    except _Busy as exc:
        print(f"  ✗ {exc}; nothing was sent")
        return 1


def _provision_locked(
    args: argparse.Namespace,
    home: str,
    *,
    platform: str,
    scope_id: str,
    profile: str,
    group: str,
    roles: list[str],
    users: list[str],
    knowledge: str,
    own: str,
    extra: list[str],
    variable: str,
    label: str,
    env_path: Path,
    url: str,
    admin_key: str,
) -> int:
    """The part of ``provision`` under the profile's provision lock (:func:`_provision_lock`): the key
    check, the retired keys of a stopped run, the set at ctx, the ``.env`` line and the record of the run
    — so a second run in this home sees what the first committed, and the ``.env`` ends with the key ctx
    committed last. Then the fields."""
    try:  # before anything is sent: a record file that cannot be read is never replaced as an empty one
        runs, made = _stopped_runs(home), _made_keys(home)
    except _Unreadable as exc:
        print(
            f"  ✗ {exc}: it holds what this profile recorded of its runs and of the keys it made, and is not "
            "replaced while it cannot be read; repair it, or move it aside (a key only it tied to its group is "
            "then replaced by hand); nothing was sent"
        )
        return 1
    try:
        slug = _tenant_slug(url, admin_key)
    except ValueError:  # a URL CtxClient does not take (no http(s), no host)
        print(f"  ✗ {_status.display_url(url) or url!r} is no http(s) URL of a ctx server; nothing was sent")
        return 1
    except _client.CtxApiError as exc:
        cause = _status.redact_error(exc, (admin_key,))
        print(f"  ✗ ctx did not list the tenant's keys ({cause}); nothing was created")
        return 1
    extra = [_full(scope, slug) for scope in extra]
    fields, problem = _bound_fields(
        slug, scope_id=scope_id, knowledge=knowledge, own=own, extra=extra, base_url_env=args.base_url_env, key=variable
    )
    if problem:  # every scope qualified now: the fields the binding parses, before anything changes at ctx
        print(
            f"  ✗ the group's fields would not bind ({problem}): name each --read scope once, neither the group's "
            f"own nor the knowledge scope, and only scopes of tenant {slug}; nothing was created"
        )
        return 1
    live: set[str] = set()  # the ids of the active keys the check lists
    spent: set[str] = set()  # the notes that explain one of the keys this set replaces
    try:
        conflict, found = _key_conflict(
            url,
            admin_key,
            slug=slug,
            label=label,
            own=own,
            variable=variable,
            env_value=_env_values(home).get(variable, ""),
            replace=args.replace,
            stopped=_notes_of(runs, label),
            made=made,
            group=(platform, scope_id, group),
            live=live,
            spent=spent,
        )
    except ValueError:  # a URL CtxClient does not take (no http(s), no host)
        print(f"  ✗ {_status.display_url(url) or url!r} is no http(s) URL of a ctx server; nothing was sent")
        return 1
    except _client.CtxApiError as exc:  # the list of keys, or the audit row that ties a key to a stopped run
        cause = _status.redact_error(exc, (admin_key,))
        print(f"  ✗ ctx did not answer the key check ({cause}); nothing was created")
        return 1
    if conflict:
        print(f"  ✗ {conflict}. Nothing was created")
        return 1
    # --replace: the keys the check proved this group's, which the set names and ctx deactivates (a key made
    # since by anyone is ctx's 409, not deactivated); else the stopped run's
    replaced, stopped_keys = (found, []) if args.replace else ([], found)
    identity = {"label": label, "platform": platform, "server": scope_id, "group": group, "variable": variable}
    identity.update(url=url, tenant=slug)  # where the key lives: a later run prunes only its own ctx's records
    for key_id in replaced:  # one only the stopped run's note proved (its answer was lost): recorded before the
        if key_id not in made:  # set, so a set that fails now does not lose the proof with the note
            with contextlib.suppress(OSError):
                _record_key(home, key_id, {**identity, "digest": ""}, last=False)
    for key_id in stopped_keys:  # the key a stopped run of this home made, by id (never the label's others)
        retire = {"action": "api-key-update", "data": {"id": key_id, "active": False}}
        try:
            retired = _manage_once(url, admin_key, retire)
        except _client.CtxApiError as exc:
            retired = {"error": _status.redact_error(exc, (admin_key,))}
        if retired.get("success") is not True:
            print(
                f"  ✗ ctx did not deactivate the key {key_id} a stopped run of this profile made "
                f"({str(retired.get('error') or '')[:120]}); nothing was created"
            )
            return 1
        print(f"  key {key_id} of a run that stopped before its .env line: deactivated")
    request_id = secrets.token_hex(_REQUEST_ID_BYTES)  # the set's X-Request-ID and its key's client_ref
    try:  # before the set is sent (a failed retire above keeps the earlier note): the repeat finds this run
        _note_run(home, identity, request_id)
    except OSError as exc:
        record = Path(home) / FACT_STATE_DIR / PENDING_FILE
        print(f"  ✗ {record} cannot be written ({type(exc).__name__}); no key set was sent")
        return 1
    rights = {"home_scope": own, "allowed_scopes": [knowledge, *extra], "write_scopes": []}
    key = {"label": label, **rights, "scope_narrowing": "required"}
    try:
        answer = _send_set(url, admin_key, [knowledge, own], key, replaced, request_id)
    except ValueError:  # a URL CtxClient does not take (no http(s), no host)
        print(f"  ✗ {_status.display_url(url) or url!r} is no http(s) URL of a ctx server; nothing was sent")
        return 1
    except _client.CtxApiError as exc:
        if exc.from_ctx and exc.status is not None and 400 <= exc.status < 500:
            _refused(home, url, admin_key, exc, identity=identity, request=request_id, spent=spent, replaced=replaced)
        else:  # no answer, a server error, or an answer of something before ctx: the set may be committed
            print(
                f"  ✗ no clear answer from ctx ({_status.redact_error(exc, (admin_key,))}): whether the key set was "
                "created is unknown (with --replace, the earlier key of this label may be inactive now). Run the "
                "same command again: it deactivates the key this run may have made and no key it cannot tie to this "
                "group, so one key stays active and lands in the .env"
            )
        return 1
    keys = answer.get("keys")
    key_id = keys[0].get("id") if isinstance(keys, list) and keys and isinstance(keys[0], Mapping) else None
    if isinstance(key_id, str) and key_id:  # the repeat of a run that stops from here retires exactly this key
        with contextlib.suppress(OSError):
            _note_run(home, identity, request_id, key_id=key_id)
    made = _made_key(answer, label, own, [_full_name(scope) for scope in (knowledge, *extra)])
    if isinstance(made, str):
        print(
            f"  ✗ {made}. A key may have been created at ctx; run the same command again: it deactivates "
            "that key, so one key stays active"
        )
        return 1
    secret, _slug, scopes = made
    record = {**identity, "digest": narrowing.key_digest(secret)}
    if isinstance(key_id, str) and key_id:  # before the line: a stopped run's key is tied to its group too
        with contextlib.suppress(OSError):
            _record_key(home, key_id, record, last=False)
    try:
        _write_env_line(home, variable, secret)
    except Exception as exc:  # Hermes' writer: OSError, ValueError, or its own (a home it cannot set up)
        cause = _status.redact_error(exc, (secret, admin_key))
        print(
            f"  ✗ the key was created at ctx but {env_path} could not be written ({type(exc).__name__}: {cause}); "
            "run the same command again: it deactivates that key, so one key stays active"
        )
        return 1
    with contextlib.suppress(OSError):  # the run is over; a record that stays only allows its own repeat
        _end_run(home, identity, request_id, spent, written=True)
    if isinstance(key_id, str) and key_id:
        with contextlib.suppress(OSError):
            _record_key(home, key_id, record, last=True, live=live)
    try:
        recorded = isinstance(key_id, str) and key_id in _made_keys(home)
    except OSError:
        recorded = False
    if not recorded:
        print(
            f"  ⚠ {FACT_STATE_DIR}/{KEYS_FILE} does not record this key: a later --replace of this group cannot tie "
            "it to the group and is refused (the way by hand still works)"
        )
    with contextlib.suppress(OSError):
        mode = stat.S_IMODE(env_path.stat().st_mode)
        if mode & 0o077:
            print(f"  ⚠ {env_path} is readable beyond its owner (mode {mode:o}; Hermes keeps an existing file's mode)")
    for entry in scopes:
        print(f"  ctx scope {entry.get('scope')} ({'created' if entry.get('created') else 'there already'})")
    print(
        f"  key: {variable} in {env_path} (label {label}, key digest {narrowing.key_digest(secret)})"
        + ("; an earlier key of this label is inactive now" if replaced else "")
    )
    print(
        f"  sessions bound with an earlier key of this label lose ctx until their agent is rebuilt; "
        f"/policy field {group} server={scope_id} {access.NAMESPACE}.base_rev=<n+1> rebuilds them at once"
    )
    rc = _ungoverned_local(home)
    print(f"  {_REVOKE}")
    _print_fields(platform, scope_id, profile, group, fields, roles, users, emit_yaml=args.emit_yaml)
    return rc


def _refused(
    home: str,
    url: str,
    admin_key: str,
    exc: _client.CtxApiError,
    *,
    identity: Mapping[str, str],
    request: str,
    spent: Collection[str],
    replaced: Collection[str],
) -> None:
    """ctx refused the set *request* (*exc*, a 4xx in ctx's own form): end its run and say why. Where ctx
    names the label (409), the key that carries it may be this set's own: something between the plugin and
    ctx sent the request twice, ctx took the first and refused the second, whose answer came back. So ctx's
    list is read once more; a key of this very request keeps the run's note, with the key's id, and so does
    a list that cannot be read: the repeat then retires that key. The note goes when nothing of this run is
    there, so a key made later is never taken for its own."""
    cause, label = _status.redact_error(exc, (admin_key,)), identity["label"]
    mine, others, unread = "", [], ""
    if isinstance(exc, _LabelsTaken):
        try:
            for key in _of_tenant(_active_keys(url, admin_key), identity["tenant"]):
                key_id = str(key.get("id") or "")
                if key.get("label") != label:
                    continue
                if _left_by(url, admin_key, key, {"request": request}):
                    mine = key_id
                elif key_id not in replaced:
                    others.append(key_id)
        except _client.CtxApiError as failed:
            unread = _status.redact_error(failed, (admin_key,))
    with contextlib.suppress(OSError):
        if mine:
            _note_run(home, identity, request, key_id=mine)
        _end_run(home, identity, "" if mine or unread else request, spent, written=False)
    if mine:
        print(
            f"  ✗ ctx answered that the label {label} is taken, by the key {mine} that this run's own request made: "
            "something between here and ctx sent the request twice, and the answer that holds the key is lost. Run "
            "the same command again: it deactivates that key, so one key stays active and lands in the .env"
        )
    elif unread:
        print(
            f"  ✗ ctx refused the key set ({cause}), and which key carries the label could not be read ({unread}): "
            "it may be this run's own, when something between here and ctx sent the request twice. Run the same "
            "command again: it deactivates the key this run may have made and no key it cannot tie to this group"
        )
    elif others:  # ctx's lock decided: a key the check did not see
        print(
            f"  ✗ ctx refused the key set, nothing was created and no key replaced: an active key of the tenant "
            f"already carries the label {label}, made after this run's check: {', '.join(others)} (another group of "
            f"this server and profile, another machine with a profile of this name, or a key made by hand). Run it "
            f"again to see that key: a key this profile recorded for this group is rotated with --replace, any other "
            f"is named with the way to replace it by hand (or give this group a profile of its own)"
        )
    else:
        print(f"  ✗ ctx refused the key set, nothing was created: {cause}")


def _env_values(home: str) -> dict[str, str]:
    """The variables of the home's ``.env`` with their values (Hermes' tokenizer; never printed)."""
    path = Path(home) / ".env"
    if not path.is_file():
        return {}
    try:
        from agent.secret_scope import load_env_file

        return {str(name): str(value) for name, value in load_env_file(path).items()}
    except Exception:
        return {}


def _env_lines_setting(text: str, name: str) -> int:
    """How many lines of a ``.env`` *text* set *name*, read the way Hermes' tokenizer reads them
    (``agent.secret_scope._parse_env_text``: blank lines and ``#`` comments skipped, an ``export `` prefix
    and the blanks around the name dropped; the last line wins)."""
    count = 0
    for raw in text.removeprefix("﻿").splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("export "):
            line = line[len("export ") :].lstrip()
        key, sep, _value = line.partition("=")
        count += bool(sep) and key.strip() == name
    return count


def _tenant_slug(url: str, admin_key: str) -> str:
    """The tenant slug ``whoami`` of the tenant-admin key names; ``CtxApiError`` when it names none."""
    who = _client.CtxClient(url, admin_key, timeout=REQUEST_TIMEOUT_S).whoami()
    slug = who.get("tenant_slug") if isinstance(who, Mapping) and who.get("success") is not False else None
    if not isinstance(slug, str) or not access.SLUG_PATTERN.match(slug):
        raise _client.CtxApiError("whoami of the tenant-admin key names no tenant")
    return slug


def _bound_fields(
    slug: str, *, scope_id: str, knowledge: str, own: str, extra: Sequence[str], base_url_env: str | None, key: str
) -> tuple[dict[str, Any], str]:
    """The group's fields as ``provision`` prints them (every scope ``<slug>:<name>``), and why the binding
    would refuse them (``access.parse_fields``, strict: a scope named twice, ``write`` within ``read``, a
    scope of another tenant); ``""`` when they bind."""
    fields: dict[str, Any] = {"key": key, "tenant": slug, "read": [_full(knowledge, slug), *extra]}
    fields["write"] = _full(own, slug)
    if base_url_env:
        fields["base_url"] = base_url_env
    parsed = access.parse_fields(fields, scope_id=scope_id, strict=True)
    return fields, (f"{parsed.field}: {parsed.reason}" if isinstance(parsed, access.FieldError) else "")


def _key_conflict(
    url: str,
    admin_key: str,
    *,
    slug: str,
    label: str,
    own: str,
    variable: str,
    env_value: str,
    replace: bool,
    stopped: Mapping[str, Mapping[str, str]],
    made: Mapping[str, Mapping[str, str]],
    group: tuple[str, str, str],
    live: set[str] | None = None,
    spent: set[str] | None = None,
) -> tuple[str, list[str]]:
    """Why this set would replace something it must not, from ctx's own list of the tenant's active keys
    (``api-key-list`` with the tenant-admin key; ``""``: nothing), and the ids of the keys the set
    replaces: with *replace* the label's keys proven this group's (the set names them and deactivates no
    other), without it the key a stopped run of this home left (to retire before the set).
    A key serves one group per server and profile: its label names them, its home is the group's scope;
    which group (*group*: platform, server id, name as given) only this home's records tell (*made*,
    :data:`KEYS_FILE`). Refused: (1) the label's key homed in another group's scope; (2) the group's scope
    homing a key of another label (another server, profile or group whose name maps to the same scope);
    (3) a key of the label recorded here for another group (``a_b`` and ``a-b`` share scope and label);
    (4) a ``.env`` variable that holds a key recorded for another group (it names the server id, not the
    platform); with *replace*, (5) a variable holding a key without a record, or a key of the label neither
    recorded here for this group nor left by this group's stopped run — the way by hand is named; without
    *replace*, (6) a key in the variable already (rotation is asked for, not done by a repeat), (7) a key
    of the label that is no member key, (8) a key of the label that the ``.env`` does not hold and the
    notes of this group's stopped runs (*stopped* by their key, see :func:`_left_by`) do not explain.
    The key the note explains is the stopped run's: the repeat retires it by id before its set, which
    replaces no key, so it never deactivates another group's key, and ctx takes the new set (a deactivated
    key does not hold the label). *live* gets the ids of every key the
    list names (the run's last record keeps the records of these), *spent* the notes that explained one."""
    keys = _active_keys(url, admin_key)
    if live is not None:
        live.update(str(key.get("id") or "") for key in keys)
    mine = [key for key in _of_tenant(keys, slug) if key.get("active") is not False]
    target = f"{slug}:{own}"
    for key in mine:
        if key.get("label") == label and key.get("home_scope") != target:
            return (
                f"the key {label} of this server and profile is homed in {key.get('home_scope')}, the scope of "
                f"another group: a key serves one group per server and profile, so give this group another "
                f"profile (or deactivate that key first if its group is gone)"
            ), []
    for key in mine:
        if key.get("home_scope") == target and key.get("label") != label:
            return (
                f"{target} is the home of the key {key.get('label') or '(no label)'}: another group of this server "
                f"uses that scope (group names that differ only in _ and - share it); give this group another name"
            ), []
    held = [key for key in mine if key.get("label") == label]
    for key in held:
        entry = made.get(str(key.get("id") or ""))
        if entry is not None and not _of_group(entry, group):
            return (
                f"the key {key.get('id')} {label} was made in this profile for group {entry.get('group')} of "
                f"{entry.get('platform')}:{entry.get('server')}, and the name {group[2]} gives the same scope "
                f"{target} (_ and - give the same scope name): give this group another name"
            ), []
    owner = _env_owner(made, variable, env_value)
    if owner is not None and not _of_group(owner[1], group):
        return (
            f"{variable} in the profile's .env holds the key {owner[0]} of group {owner[1].get('group')} of "
            f"{owner[1].get('platform')}:{owner[1].get('server')} ({owner[1].get('label')}): the variable names the "
            f"server id and the profile, not the platform or the group, so give this group a profile of its own; "
            f"if group {owner[1].get('group')} is gone, deactivate that key (ctx manage api-key-update with its id "
            f"and active=false) and remove {variable} from the profile's .env first"
        ), []

    def left(key: Mapping[str, Any]) -> bool:
        """Whether a stopped run of this very group left *key*."""
        for slot, note in stopped.items():
            if note.get("group") == group[2] and _left_by(url, admin_key, key, note):
                if spent is not None:
                    spent.add(slot)
                return True
        return False

    if replace:
        if env_value and owner is None:
            return _by_hand(
                f"{variable} in the profile's .env holds a key (digest {narrowing.key_digest(env_value)}) that this "
                f"profile has no record of making for group {group[2]} of {group[0]}:{group[1]} (set by hand, or a "
                f"key of another group)",
                variable,
            ), []
        for key in held:
            if not (_of_group(made.get(str(key.get("id") or "")), group) or left(key)):
                return _by_hand(
                    f"ctx has an active key {label} ({key.get('id')}) that this profile has no record of making for "
                    f"group {group[2]} of {group[0]}:{group[1]}, and no run of this profile left it (another machine "
                    f"with a profile of this name, a key made by hand, or a group whose name gives the same scope)",
                    variable,
                ), []
        return "", [str(key.get("id") or "") for key in held]
    if env_value and owner is None:
        return _by_hand(
            f"{variable} in the profile's .env holds a key (digest {narrowing.key_digest(env_value)}) that this "
            f"profile has no record of making for group {group[2]} of {group[0]}:{group[1]} (set by hand, or a key "
            f"of another group)",
            variable,
        ), []
    if env_value:
        active = [str(key.get("id") or "") for key in held]
        if not _same_ctx(owner[1], {"url": url, "tenant": slug}):
            return (
                f"{variable} in the profile's .env holds this group's key {owner[0]} of another ctx "
                f"({_status.display_url(owner[1].get('url'))}, tenant {owner[1].get('tenant')}); --replace makes a key "
                f"at this one and overwrites the line, and that key stays active there until you deactivate it"
            ), []
        if owner[0] in active:
            where = f"its key {label} is active at ctx"
        elif active:  # a rotation ctx made and whose answer never came: the line still holds the earlier key
            where = f"that key, {owner[0]}, is inactive at ctx; the active key {label} there is {', '.join(active)}"
        else:
            where = f"ctx has no active key {label}"
        return (
            f"{variable} in the profile's .env holds this group's key already ({where}); --replace makes a new "
            f"key for this same group and deactivates the earlier one"
        ), []
    for key in held:  # provision makes member keys only; a set spares every other key too
        if key.get("tenant_role") != "member":
            return (
                f"the key {key.get('id')} labelled {label} is a {key.get('tenant_role') or 'non-member'} key, not "
                f"one provision made; revoke it with api-key-delete"
            ), []
    foreign = [key for key in held if not left(key)]
    if foreign and _of_group(made.get(str(foreign[0].get("id") or "")), group):
        return (
            f"ctx has an active key {label} of this group ({foreign[0].get('id')}) that this profile made and its "
            f".env does not hold (a line removed from the .env); --replace makes a new key for this group and "
            f"deactivates that one"
        ), []
    if foreign:
        return _by_hand(
            f"ctx has an active key {label} ({foreign[0].get('id')}) that the profile's .env does not hold, and no "
            f"run of this profile left it (another machine with a profile of this name, or a key made by hand)",
            variable,
        ), []
    return "", [str(key.get("id") or "") for key in held]


def _env_owner(
    made: Mapping[str, Mapping[str, str]], variable: str, value: str
) -> tuple[str, Mapping[str, str]] | None:
    """The id and record of the key *variable* holds in the ``.env`` (by the key's digest; ``None``: none,
    or no value): which binding owns the variable."""
    if not value:
        return None
    digest = narrowing.key_digest(value)
    found = [
        (key_id, entry)
        for key_id, entry in made.items()
        if entry.get("variable") == variable and entry.get("digest") == digest
    ]
    return found[0] if found else None


def _by_hand(what: str, variable: str) -> str:
    """*what* with the way to check and replace that key by hand (nothing here ties it to the group)."""
    return (
        f"{what}; check it at ctx (ctx manage api-key-list) and, if it is this group's key, deactivate it (ctx "
        f"manage api-key-update with its id and active=false), remove {variable} from the profile's .env and run "
        f"provision again without --replace"
    )


def _full_name(scope: str) -> str:
    """A scope of the request as the answer names it, the slug left open (``*:<name>`` for a bare name)."""
    return scope if ":" in scope else f"*:{scope}"


def _made_key(
    answer: Mapping[str, Any], label: str, own: str, allowed: Sequence[str]
) -> tuple[str, str, list[Mapping[str, Any]]] | str:
    """The new key's plaintext, the tenant slug and the scopes of a ``keyset-provision`` answer, or
    what is wrong with it: one key, of the label, homed in the group's scope, with exactly the rights
    asked for (*allowed* as :func:`_full_name` gives them, no write scope, narrowing required)."""
    keys, scopes = answer.get("keys"), answer.get("scopes")
    if answer.get("success") is not True or not isinstance(keys, list) or len(keys) != 1:
        return "ctx answered no key set"
    entry = keys[0] if isinstance(keys[0], Mapping) else {}
    home_scope = str(entry.get("home_scope") or "")
    slug, _colon, name = home_scope.partition(":")
    secret = entry.get("api_key")
    if entry.get("label") != label or name != own or not access.SLUG_PATTERN.match(slug):
        return "ctx answered a key of another label or scope"
    asked = [name if not name.startswith("*:") else f"{slug}:{name[2:]}" for name in allowed]
    if (
        entry.get("scope_narrowing") != "required"
        or entry.get("write_scopes") != []
        or [str(scope) for scope in entry.get("allowed_scopes") or []] != asked
    ):
        return "ctx answered a key of other rights than asked for"
    if not isinstance(secret, str) or not KEY_VALUE.match(secret):
        return "ctx answered a key the .env cannot hold"
    return secret, slug, [s for s in (scopes if isinstance(scopes, list) else []) if isinstance(s, Mapping)]


def _ungoverned_local(home: str) -> int:
    """``memory.ctx_checkpoint.ungoverned: local`` in the profile (``off`` stays): a profile that serves
    a restricted group gives sessions without their group no connection but a local one (design 02
    §4.7, BP-14). Written into *home*'s config.yaml through Hermes' own config writer (comments and
    every other key stay), then read back."""
    current = access.load_settings(home).get("ungoverned")
    if current in ("local", "off"):
        print(f"  memory.ctx_checkpoint.ungoverned: {current} (kept)")
        return 0
    try:
        from hermes_cli.config import save_config
        from hermes_constants import reset_hermes_home_override, set_hermes_home_override

        token = set_hermes_home_override(home)  # Hermes' writer, pointed at this home for this call
        try:
            save_config({"memory": {access.NAMESPACE: {"ungoverned": "local"}}}, merge_existing=True)
        finally:
            reset_hermes_home_override(token)
    except Exception as exc:
        print(
            f"  ✗ memory.ctx_checkpoint.ungoverned: local was not written ({type(exc).__name__}); set it in config.yaml"
        )
        return 1
    if access.load_settings(home).get("ungoverned") != "local":
        print("  ✗ memory.ctx_checkpoint.ungoverned: local did not take; set it in config.yaml")
        return 1
    print(f"  memory.ctx_checkpoint.ungoverned: local (was {current})")
    return 0


def _print_fields(
    platform: str,
    scope_id: str,
    profile: str,
    group: str,
    fields: Mapping[str, Any],
    roles: list[str],
    users: list[str],
    *,
    emit_yaml: bool,
) -> None:
    pairs = " ".join(f"{access.NAMESPACE}.{name}={_policy_value(value)}" for name, value in fields.items())
    members = (f" roles={','.join(roles)}" if roles else "") + (f" users={','.join(users)}" if users else "")
    print("  the group's fields in one write (an existing group):")
    print(f"    /policy field {group} server={scope_id} {pairs}")
    print("  a new group with its fields in one write:")
    print(
        f"    /policy group {group} server={scope_id} profile={profile} restricted=true"
        f"{members or ' roles=<role ids>'} {pairs}"
    )
    if not emit_yaml:
        return
    print("--- yaml")
    print(
        f'# one item of gateway.access_groups.{platform}."{scope_id}".groups (config.yaml): '
        "group and fields in one write"
    )
    print(f"- name: {_yaml(group)}")
    print(f"  profile: {_yaml(profile)}")
    print("  restricted: true")
    if roles:
        print(f"  roles: {_yaml(roles)}")
    if users:
        print(f"  users: {_yaml(users)}")
    if not (roles or users):
        print('  # roles: ["<role id>"]   the group needs roles, users or users_from before it is saved')
    print("  fields:")
    print(f"    {access.NAMESPACE}:")
    for name, value in fields.items():
        print(f"      {name}: {_yaml(value)}")


# -- reset-marker --------------------------------------------------------------------------------


def _cmd_reset(args: argparse.Namespace, home: str) -> int:
    if not (args.restricted or args.governed):
        raise _Usage("name the marker to lower: --restricted, --governed or both")
    _own_profile_only(args, home, "reset-marker")
    _profile(args, home)
    try:
        access.reset_markers(home, restricted=args.restricted, governed=args.governed)
    except OSError as exc:
        print(f"✗ the markers of {home} were not written ({type(exc).__name__})")
        return 1
    markers = access.read_markers(home)
    print(
        f"markers of {home}: restricted_seen {_yes(markers.restricted_seen)}, "
        f"governed_seen {_yes(markers.governed_seen)}"
    )
    return 0


__all__ = [
    "ENV_NAME",
    "KNOWLEDGE",
    "SCOPE_NAME",
    "add_arguments",
    "key_env_name",
    "run_access",
    "run_parsed",
    "scope_layout",
]
