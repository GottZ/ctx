"""Secrets and file policy (layer L2, stdlib only; DESIGN §10.1–§10.4, R18, R19, R23, INTERFACES §3.5).

Source side (I6): a file leaves the source only when it is not on the secrets denylist (name, directory,
content sniff), not inside the Hermes root, a Hermes credential store or a protected system path, not a
special file, and within the limits. The reserved ``<HERMES_HOME>/handover-workspaces`` (R29) is the one Hermes-home
area a source may read from (return trip R4 from a Docker host; integrator decision G′); credential stores and the
plugin data dir stay protected there too. ``include_secret`` — local flags of this job only, never from a peer,
never from settings (R18) — lifts the name/directory/content denylist for exactly the named paths; it never
lifts the Hermes root, Hermes credential stores or system paths (R19).

Target side (I5, R19): a write lands only under ``allow_roots`` (or at a path this host recorded itself or the
local user typed) and never on the target denylist: the Hermes root and every profile, the plugin data dir,
credential directories, shell/login startup files, autostart locations, ``~/.local/bin``, ``~/bin``, git/ssh/
package configuration (on Windows targets also the PowerShell profile folders and ``WindowsApps``), every dot entry
directly under a home that is not opened by an allow-root — and never at a home itself or any ancestor of a denied
location (a tree written there would land its entries inside one). The home rules hold for **every** home on the
host, not only the process's ``$HOME``: the homes of the password database, ``/home/<x>``,
``/Users/<x>``, ``/var/home/<x>``, ``/root``. System configuration, autostart and program places (``/etc``,
``/usr``, ``/var/spool``, ``/Library`` …; Windows ``Windows``, ``Program Files``, ``ProgramData``) are denied
as a whole. All of it applies however wide ``allow_roots`` is. The one exception for the Hermes home (R29) is the
directory the plugin reserves there, ``<HERMES_HOME>/handover-workspaces`` (``paths.HERMES_WORKSPACES_DIR``) and
everything below it — the default write root when ``~/hermes-handover`` lies in the Hermes home
(``paths.default_workspace_root``).

Every check looks at the path as given **and** at its ``realpath``; components are compared NFC-normalised and,
on case-insensitive filesystems, case-folded. No check reads a file before the never-releasable rules passed. A regular
file with more than one link is compared by identity ``(st_dev, st_ino)`` with the credential files the policy knows
(``$HOME``'s secrets stores and denied names, the Hermes credential stores; L9): a hard link to one is refused like a
symlink to it. The walk that learns those identities runs once per scan, only when a linked file shows up, and stops
after ``LINKED_SCAN_MAX`` entries; when it stopped before it had looked at everything, a linked file it does not know
is refused as well (``secret``, or ``hermes`` while a Hermes place was left unread; R3-M2). Other accounts' homes are
not walked. A session file of Hermes is judged the same way (``check_session_file``), except where all its names lie in
the folders Hermes itself links such files between.

A name can lead to another file between its check and the read. So nothing is read out by name: ``open_source_file``
opens the place the check resolved, follows no link on the way, and judges the open file once more.

``PolicyConfig`` describes the host where the checks run: ``case_insensitive`` is its filesystem's behaviour,
``target_os`` the OS whose naming rules apply to paths written here.
"""

from __future__ import annotations

import contextlib
import errno
import fnmatch
import functools
import os
import re
import stat
import time
import unicodedata
from collections import deque
from collections.abc import Callable, Collection, Iterable, Iterator
from contextvars import ContextVar
from dataclasses import dataclass
from pathlib import Path, PurePath
from typing import NamedTuple

from .errors import PolicyDenied
from .model import Options
from .paths import (
    HERMES_WORKSPACES_DIR,
    PlatformRules,
    expand_handover_root,
    expand_root,
    is_dotgit,
    reject_windows_device_prefix,
    rules_for,
    under_any,
)

SNIFF_BYTES = 8 * 1024

# Reasons a Verdict can carry. "missing" and "unreadable" are K0 additions to the INTERFACES §3.5 list.
REASONS = frozenset(
    {
        "secret",
        "hermes",
        "size",
        "outside_home",
        "special",
        "symlink",
        "target_denied",
        "not_allowed_root",
        "suspected_secret",
        "missing",
        "unreadable",
    }
)

SOURCE_DENY_NAMES: tuple[str, ...] = (
    ".env",
    ".env[!a-z]*",
    ".envrc",
    ".netrc",
    "_netrc",
    ".pgpass",
    ".npmrc",
    ".pypirc",
    ".yarnrc",
    ".yarnrc.yml",
    "pip.conf",
    "pip.ini",
    ".git-credentials",
    ".dockercfg",
    ".vault-token",
    ".htpasswd",
    ".boto",
    ".s3cfg",
    "rclone.conf",
    ".terraformrc",
    "credentials.tfrc.json",
    "credentials",
    "credentials.json",
    ".credentials.json",
    "credentials.toml",
    "auth.json",
    "oauth_creds.json",
    "client_secret*.json",
    "service-account*.json",
    "*.tfstate",
    "*.tfstate.backup",
    "*.tfvars",
    "kubeconfig",
    "id_rsa",
    "id_dsa",
    "id_ecdsa",
    "id_ed25519",
    "id_ecdsa_sk",
    "id_ed25519_sk",
    "*.pem",
    "*.key",
    "*.p12",
    "*.pfx",
    "*.jks",
    "*.keystore",
    "*.kdbx",
    "*.ovpn",
    "*.ppk",
    ".*_history",
)
"""Basename patterns, compared case-insensitively (DESIGN §10.1, SEC 5.1). ``.env[!a-z]*`` takes every copy of a
``.env`` (``.env.local``, ``.env-prod``, ``.env_backup``) and leaves ``.environment`` alone; ``.*_history`` is what
shells, database clients and interpreters keep. Both follow Hermes' own list
(``agent.file_safety.CREDENTIAL_NAME_GLOBS``, v1.0.3), without its globs for names that are no secret by themselves
(``id_rsa.pub``: a private key is found by its content)."""

SOURCE_DENY_NAME_EXCEPTIONS: tuple[str, ...] = (".env.example", ".env.sample", ".env.template", ".env.dist")
"""Template files that match ``.env[!a-z]*`` but carry no secrets."""

SOURCE_DENY_DIRS: tuple[str, ...] = (
    ".ssh",
    ".aws",
    ".gnupg",
    ".kube",
    ".docker",
    ".azure",
    ".config/gh",
    ".config/gcloud",
    ".password-store",
    ".config/op",
    ".config/github-copilot",
    ".local/share/keyrings",
    "Library/Keychains",
    "Library/Cookies",
    ".mozilla",
    ".config/google-chrome",
    ".config/chromium",
    "Library/Application Support/Google/Chrome",
    "AppData/Roaming/Microsoft/Credentials",
    "AppData/Roaming/Microsoft/Protect",
    "AppData/Local/Microsoft/Credentials",
    "AppData/Roaming/GitHub CLI",
    "AppData/Roaming/gcloud",
    "AppData/Roaming/gnupg",
)
"""Credential directories (component sequences, matched anywhere in a path; DESIGN §10.1), and where a link leads one of
``$HOME`` to (``SourceCheckCache._listed_keys``). What the running Hermes lists beyond them counts below the home only
(``PolicyConfig.credential_dirs``)."""

TARGET_DENY: tuple[str, ...] = (
    *SOURCE_DENY_DIRS,
    ".bashrc",
    ".bash_profile",
    ".bash_login",
    ".bash_logout",
    ".profile",
    ".zshrc",
    ".zprofile",
    ".zshenv",
    ".zlogin",
    ".zlogout",
    ".config/fish",
    ".config/autostart",
    ".config/systemd/user",
    "Library/LaunchAgents",
    "AppData/Roaming/Microsoft/Windows/Start Menu/Programs/Startup",
    ".local/bin",
    "bin",
    ".gitconfig",
    ".config/git",
    ".npmrc",
    ".pypirc",
    ".pip",
    ".config/pip",
)
"""Home-relative target denylist (DESIGN §10.4, R19); applies even inside ``allow_roots``, under every home of the
host (``_homes_of``), to the location itself, everything below it and every ancestor up to the home."""

ONEDRIVE_DOCUMENTS_NAMES: tuple[str, ...] = (
    "Documents",
    "Dokumente",
    "Documentos",
    "Documenti",
    "Documenten",
    "Documente",
    "Dokumenty",
    "Dokument",
    "Dokumenter",
    "Dokumenti",
    "Dokumentai",
    "Dokumendid",
    "Dokumentumok",
    "Dokumen",
    "Tiedostot",
    "Belgeler",
    "Tài liệu",
    "Документы",
    "Документи",
    "Έγγραφα",
    "מסמכים",
    "المستندات",
    "เอกสาร",
    "ドキュメント",
    "文档",
    "文件",
    "문서",
)
"""On-disk names of the documents folder OneDrive's known-folder move creates, by display language (English, German,
Spanish/Portuguese, Italian, Dutch, Romanian, Polish/Czech/Slovak, Swedish, Danish/Norwegian, Croatian/Slovenian/
Latvian, Lithuanian, Estonian, Hungarian, Indonesian, Finnish, Turkish, Vietnamese, Russian, Ukrainian/Bulgarian,
Greek, Hebrew, Arabic, Thai, Japanese, Chinese, Korean). Windows' own ``C:\\Users\\<x>\\Documents`` keeps its English
name on disk in every language; only OneDrive localises it. A language not listed here is a named limit: a glob on
that level would deny every direct subfolder of OneDrive as a destination (ancestor rule)."""

TARGET_DENY_WINDOWS: tuple[str, ...] = (
    "Documents/PowerShell",
    "Documents/WindowsPowerShell",
    *(f"OneDrive*/{name}/{ps}" for name in ONEDRIVE_DOCUMENTS_NAMES for ps in ("PowerShell", "WindowsPowerShell")),
    "AppData/Local/Microsoft/WindowsApps",
)
"""Home-relative target denylist of Windows homes in addition to ``TARGET_DENY`` (R19): the profile folders of
PowerShell 7 and Windows PowerShell 5.1 (run at every PowerShell start), in ``Documents`` and in its OneDrive
known-folder place (``OneDrive`` or ``OneDrive - <organisation>``, the documents folder under each name of
``ONEDRIVE_DOCUMENTS_NAMES``), and the per-user folder Windows puts on ``PATH``. Components may be ``fnmatch`` globs;
compared case-insensitively. Applies on Windows targets and to the Windows homes a POSIX target sees through WSL's
drive mounts (``WSL_HOME_PARENTS``)."""

TARGET_SYSTEM_DENY: tuple[str, ...] = (
    "etc",
    "private/etc",
    "usr",
    "bin",
    "sbin",
    "lib",
    "lib32",
    "lib64",
    "libx32",
    "boot",
    "dev",
    "proc",
    "sys",
    "run",
    "var/run",
    "var/spool",
    "var/cron",
    "var/at",
    "private/var/at",
    "Library",
    "System",
    "opt/homebrew",
    "opt/local",
)
"""Absolute target denylist of POSIX hosts (component sequences below ``/``; R19 "autostart locations"):
system configuration (``/etc`` with cron, systemd, ``profile.d``, ``init.d``, XDG autostart, ``ld.so.preload`` …),
programs and ``PATH`` directories, crontab spools, kernel and runtime trees, macOS ``/Library`` (``LaunchAgents``,
``LaunchDaemons``) and ``/System``, Homebrew and MacPorts prefixes. The location, everything below it and every
ancestor are denied, however wide ``allow_roots`` is."""

TARGET_SYSTEM_DENY_WINDOWS: tuple[str, ...] = ("Windows", "Program Files", "Program Files (x86)", "ProgramData")
"""Absolute target denylist of Windows hosts (components after the drive): the system, program folders
and ``ProgramData`` (all-users Startup folder, machine-wide tool directories on ``PATH``). The POSIX list does not
apply there (``C:\\dev`` and ``C:\\bin`` are common workspace roots)."""

HOME_PARENTS: tuple[str, ...] = ("home", "Users", "var/home")
"""Directories whose children are user homes (Linux, macOS and Windows ``C:\\Users``, Fedora Atomic): a path below
``<parent>/<x>`` is judged against the home ``<parent>/<x>`` too, and the parent itself is never a destination."""

FIXED_HOMES: tuple[str, ...] = ("root", "var/root", "private/var/root")
"""Homes of the superuser on Linux and macOS (POSIX hosts only)."""

WSL_DRIVES: tuple[str, ...] = ("mnt/[a-z]", "[a-z]")
"""Where a POSIX host sees Windows drives through WSL (``/mnt/c``; ``/c`` with ``automount.root = /``): a single
letter, so ``/mnt/data`` is never taken for a drive."""
WSL_HOME_PARENTS: tuple[str, ...] = tuple(f"{drive}/Users" for drive in WSL_DRIVES)
"""Windows user folders through WSL's drive mounts (POSIX hosts): ``<parent>/<x>`` is a Windows home and gets the rules
of a Windows target there (``TARGET_DENY`` and ``TARGET_DENY_WINDOWS``, case-folded: the drives are case-insensitive);
the parent and its ancestors are never a destination."""
TARGET_SYSTEM_DENY_WSL: tuple[str, ...] = tuple(
    f"{drive}/{name}" for drive in WSL_DRIVES for name in TARGET_SYSTEM_DENY_WINDOWS
)
"""``TARGET_SYSTEM_DENY_WINDOWS`` on the WSL drive mounts of a POSIX host (``/mnt/c/Windows``, ``/mnt/c/ProgramData``
…), compared case-insensitively."""

HERMES_CREDENTIAL_PATHS: tuple[str, ...] = (
    ".anthropic_oauth.json",
    ".aws",
    ".azure",
    ".codex",
    ".config/gcloud",
    ".config/gh",
    ".copilot_jwt.json",
    ".docker",
    ".env",
    ".envrc",
    ".gnupg",
    ".kube",
    ".op.env",
    ".ssh",
    "AppData/Roaming/GitHub CLI",
    "AppData/Roaming/gcloud",
    "AppData/Roaming/gnupg",
    "auth.json",
    "auth/google_oauth.json",
    "backend_migration",
    "backend_migration.json",
    "backups",
    "bot-desktop",
    "browser-profile",
    "browser-profiles",
    "browser_auth",
    "browser_profiles",
    "bws_cache.enc.json",
    "bws_cache.json",
    "cache/bws_cache.enc.json",
    "cache/bws_cache.json",
    "cache/op_cache.json",
    "chrome-debug",
    "feishu_comment_pairing.json",
    "gateway-connection-tokens.json",
    "gateway-connections.json",
    "google_chat_user_client_secret.json",
    "google_chat_user_oauth_pending",
    "google_chat_user_oauth_pending.json",
    "google_chat_user_token.json",
    "google_chat_user_tokens",
    "google_client_secret.json",
    "google_oauth_pending.json",
    "google_token.json",
    "home",
    "honcho.json",
    "matrix/store",
    "mcp-tokens",
    "mem0.json",
    "npmrc",
    "op_cache.json",
    "pairing",
    "photon-sidecar.json",
    "platforms/matrix/store",
    "platforms/pairing",
    "platforms/whatsapp/session",
    "proxy",
    "proxy_token",
    "runtime/photon-sidecar.json",
    "slack_tokens.json",
    "state-snapshots",
    "teams_pipeline_store.json",
    "vault",
    "webapp",
    "webhook_subscriptions.json",
    "weixin/accounts",
    "whatsapp/session",
    "workspace/meetings/node_token.json",
)
"""Copy of the core's private ``hermes_cli.profiles.PROFILE_CREDENTIAL_PATHS`` (not in ``plugin_api.json``, so the
plugin does not import it), relative to a profile home. A K0 test fails when the core list grows beyond this copy; the
daily run against Hermes' latest release and main shows it there first. A path below a Hermes home stays here without
this list too: it is for a second name (hard link) of such a file, and for the folders of the session files. The part of
the core list about credential folders of a home is public and read at run time (``PolicyConfig.credential_dirs``)."""

SYSTEM_DENY: tuple[tuple[str, ...], ...] = (
    ("etc", "shadow"),
    ("etc", "gshadow"),
    ("etc", "sudoers*"),
    ("etc", "ssl", "private"),
    ("private", "etc", "shadow"),
    ("private", "etc", "sudoers*"),
    ("private", "etc", "ssl", "private"),
)
"""Absolute system paths that are never releasable (component globs below ``/``; DESIGN §10.1, SEC 5.4).
``/private/etc`` is where ``/etc`` resolves on macOS."""

HERMES_FILE_KINDS: tuple[str, ...] = (
    "spillover",
    "hook_outputs",
    "native_inputs",
    "terminal_output",
    "pruned",
    "exec_output",
    "subagent_output",
)
"""Session-file kinds (DESIGN §6.11) and the only Hermes-home areas the plugin may read from or place into:
``<document cache>/native-inputs`` and the folders of ``HERMES_FILE_AREAS``. A target of an earlier version places the
kinds it knows and names the others in its warnings (``local_target._hermes_placement``).

``cache/web`` (the full text of long web pages) is not one of them: Hermes answers later requests for the same address
from that folder (``tools/web_result_cache.py``), so another machine must not be able to write there."""

HERMES_FILE_AREAS: dict[str, tuple[str, ...]] = {
    "spillover": ("cache", "spillover"),
    "hook_outputs": ("hook_outputs",),
    "terminal_output": ("cache", "terminal-output"),
    "pruned": ("cache", "pruned"),
    "exec_output": ("cache", "exec"),
    "subagent_output": ("cache", "delegation"),
}
"""The folder of each kind below the Hermes home, as components; ``native_inputs`` lies in the document cache."""

_SNIFF_MARKERS: tuple[tuple[bytes, bytes], ...] = (
    (b"-----BEGIN ", rb"-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----"),
    (b"PuTTY-User-Key-File-", rb"PuTTY-User-Key-File-"),
    (b"AGE-SECRET-KEY-1", rb"AGE-SECRET-KEY-1"),
    (b"PrivateKey", rb"^[ \t]*PrivateKey[ \t]*="),
)
"""Private-key markers of the content sniff: (a literal every match of the alternative contains, the regex
alternative)."""
_SNIFF_RE = re.compile(b"|".join(pattern for _, pattern in _SNIFF_MARKERS), re.MULTILINE)
_SNIFF_LITERALS = tuple(literal for literal, _ in _SNIFF_MARKERS)


@dataclass(frozen=True)
class Verdict:
    """Outcome of a policy check. ``reason`` is None when allowed; ``"suspected_secret"`` comes with
    ``allowed=True`` and means "only as a proposal, never automatic" (DESIGN §8.7)."""

    allowed: bool
    reason: str | None


_OK = Verdict(True, None)


@dataclass(frozen=True)
class PolicyConfig:
    """Resolved policy for one job on one host (see module docstring)."""

    max_file_bytes: int
    max_extra_dir_bytes: int
    max_hermes_file_bytes: int
    max_files: int
    max_untracked_files: int
    max_total_bytes: int
    allow_roots: tuple[Path, ...]
    export_roots: tuple[Path, ...]
    home: Path
    hermes_home: Path
    hermes_root: Path
    plugin_dir: Path
    include_secret: frozenset[str]
    case_insensitive: bool
    target_os: str
    document_cache: Path | None = None
    credential_dirs: tuple[str, ...] = ()
    """What the running Hermes lists as credential folders of a home (``hostcompat.credential_dirs``), as far as an
    entry can be used (``_listed_dirs``). It adds to the lists above and takes nothing from them: below ``$HOME`` such a
    folder is a secret like one of ``SOURCE_DENY_DIRS``, below a home of the target nothing is written there, and in a
    Hermes home it is a credential store. Relative to a home, not anywhere in a path: Hermes means them so, and a
    project may have a folder of the same name (``.codex``)."""

    @classmethod
    def from_options(
        cls,
        o: Options,
        *,
        home: Path,
        hermes_home: Path,
        hermes_root: Path,
        plugin_dir: Path,
        case_insensitive: bool,
        target_os: str,
        include_secret: Iterable[str] = (),
        document_cache: Path | None = None,
        credential_dirs: object = (),
    ) -> PolicyConfig:
        """Build the policy from resolved options. ``include_secret`` must hold only flags typed locally for this
        job; ``o.hints.include_secret`` is deliberately NOT read (a remote peer's hints may carry it, R18). A path that
        is a link releases what it leads to now, too: that is the file the user means.
        ``plugin_dir`` is the plugin's data directory (``hostcompat.plugin_dir``). ``allow_roots`` expand through
        ``paths.expand_handover_root``: the default ``~/hermes-handover`` is ``<HERMES_HOME>/handover-workspaces``
        when it lies in the Hermes home or root (R29). ``credential_dirs`` is what the running Hermes lists, in
        whatever form."""
        home = Path(home)
        named = {os.path.normpath(str(expand_root(p, home))) for p in include_secret if str(p).strip()}
        lifted = frozenset(named | {os.path.realpath(p) for p in named})
        ci = bool(case_insensitive)
        return cls(
            max_file_bytes=o.max_file_bytes,
            max_extra_dir_bytes=o.max_extra_dir_bytes,
            max_hermes_file_bytes=o.max_hermes_file_bytes,
            max_files=o.max_files,
            max_untracked_files=o.max_untracked_files,
            max_total_bytes=o.max_total_bytes,
            allow_roots=tuple(
                expand_handover_root(r, home, hermes_home, hermes_root=hermes_root, case_insensitive=ci)
                for r in o.allow_roots
            ),
            export_roots=tuple(expand_root(r, home) for r in o.export_roots),
            home=home,
            hermes_home=Path(hermes_home),
            hermes_root=Path(hermes_root),
            plugin_dir=Path(plugin_dir),
            include_secret=lifted,
            case_insensitive=ci,
            target_os=target_os,
            document_cache=Path(document_cache) if document_cache is not None else None,
            credential_dirs=_listed_dirs(credential_dirs),
        )

    def platform_rules(self) -> PlatformRules:
        """``paths.PlatformRules`` for paths written on this host."""
        return rules_for(self.target_os, self.case_insensitive)


# ---------------------------------------------------------------------------------------------------------
# Component helpers
# ---------------------------------------------------------------------------------------------------------


def _fold(text: str, case_insensitive: bool) -> str:
    text = unicodedata.normalize("NFC", text)
    return unicodedata.normalize("NFC", text.casefold()) if case_insensitive else text


_DRIVE_RE = re.compile(r"^[A-Za-z]:/")


def _components(rel_or_path: str) -> list[str]:
    """Path components of a POSIX or Windows spelling (both separators), without root, drive and ``.``."""
    text = str(rel_or_path).replace("\\", "/")
    if _DRIVE_RE.match(text):
        text = text[3:]
    return [c for c in text.split("/") if c not in {"", "."}]


def _seq(spec: str, case_insensitive: bool) -> tuple[str, ...]:
    return tuple(_fold(c, case_insensitive) for c in spec.split("/"))


def _listed_dirs(listed: object) -> tuple[str, ...]:
    """The usable entries of a list of folders below a home, each as ``a/b``, sorted. Whatever is no list of texts is an
    empty one, and an entry that is no text or names no folder below a home (absolute, with a drive, empty, ``.`` or
    ``..`` on the way, a control character) is left out: the lists of the plugin hold without it. ``~/`` before an entry
    says what it is relative to anyway."""
    if not isinstance(listed, (tuple, list, set, frozenset)):
        return ()
    out = set()
    for entry in listed:
        if not isinstance(entry, str) or any(unicodedata.category(ch) in {"Cc", "Cs"} for ch in entry):
            continue
        comps = entry.replace("\\", "/").removeprefix("~/").removesuffix("/").split("/")
        if comps != ["~"] and ":" not in comps[0] and not any(not c.strip(". ") for c in comps):
            out.add("/".join(comps))
    return tuple(sorted(out))


def _seq_index(specs: Iterable[str], case_insensitive: bool) -> dict[str, tuple[tuple[str, ...], ...]]:
    """Folded component sequences of ``specs``, grouped by their first component."""
    index: dict[str, list[tuple[str, ...]]] = {}
    for spec in specs:
        seq = _seq(spec, case_insensitive)
        index.setdefault(seq[0], []).append(seq)
    return {first: tuple(seqs) for first, seqs in index.items()}


# Precompiled forms of the constant lists above (pure functions of those constants, no filesystem state).
_DENY_DIR_INDEX = {ci: _seq_index(SOURCE_DENY_DIRS, ci) for ci in (False, True)}
_DENY_NAME_RE = re.compile("|".join(f"(?:{fnmatch.translate(pattern)})" for pattern in SOURCE_DENY_NAMES))
_CREDENTIAL_SEQS = tuple(_seq(c, True) for c in HERMES_CREDENTIAL_PATHS)
_SYSTEM_DEPTH = max(len(pattern) for pattern in SYSTEM_DENY)
_SYSTEM_FIRST_RE = re.compile(
    "|".join(f"(?:{fnmatch.translate(first)})" for first in dict.fromkeys(p[0] for p in SYSTEM_DENY))
)


def _name_denied(basename: str) -> bool:
    name = _fold(basename, True)
    if name in SOURCE_DENY_NAME_EXCEPTIONS:
        return False
    return _DENY_NAME_RE.match(name) is not None


def _deny_dir_in(folded: tuple[str, ...], case_insensitive: bool) -> bool:
    """A ``SOURCE_DENY_DIRS`` sequence occurs anywhere in the folded components."""
    index = _DENY_DIR_INDEX[bool(case_insensitive)]
    for i, comp in enumerate(folded):
        for seq in index.get(comp, ()):
            if folded[i : i + len(seq)] == seq:
                return True
    return False


def is_denied_name(rel_or_path: str, *, case_insensitive: bool) -> bool:
    """True when the basename is on the secrets name list (always case-insensitive) or the path contains a
    credential directory of ``SOURCE_DENY_DIRS`` anywhere (casefold + NFC per component when
    ``case_insensitive``; DESIGN §10.1, SEC 5.2)."""
    comps = _components(rel_or_path)
    if not comps:
        return False
    if _name_denied(comps[-1]):
        return True
    return _deny_dir_in(tuple(_fold(c, case_insensitive) for c in comps), case_insensitive)


def _parts_abs(path: Path, case_insensitive: bool) -> tuple[str, ...]:
    """Folded components of an absolute path without its anchor."""
    parts = PurePath(path).parts[1:]
    return tuple(_fold(p, case_insensitive) for p in parts)


def _inside(path: Path, base: Path, case_insensitive: bool) -> bool:
    """``path`` equals or lies under ``base`` (lexical, folded)."""
    return under_any(Path(path), [Path(base)], case_insensitive=case_insensitive)


def _key(parts: tuple[str, ...], case_insensitive: bool) -> tuple[str, ...] | None:
    """The comparison key ``paths.under_any`` uses for the components of an absolute path: NFC per component
    (plus casefold and NFC again when ``case_insensitive``); None for a path with a ``..`` component, which is
    never under anything."""
    if ".." in parts:
        return None
    nfc = tuple(unicodedata.normalize("NFC", p) for p in parts)
    if case_insensitive:
        return tuple(unicodedata.normalize("NFC", p.casefold()) for p in nfc)
    return nfc


def _root_key(path: Path | str, case_insensitive: bool) -> tuple[str, ...] | None:
    """``_key`` of a root; None for a relative root (``under_any`` skips those)."""
    pure = PurePath(path)
    return _key(pure.parts, case_insensitive) if pure.is_absolute() else None


def _under(key: tuple[str, ...] | None, root: tuple[str, ...] | None) -> bool:
    """``paths.under_any`` for one root, on precomputed keys: ``key`` equals or lies under ``root``."""
    return key is not None and root is not None and key[: len(root)] == root


class _Cand(NamedTuple):
    """One spelling of a checked path (as given, normalised, or resolved): text, components, ``_key``."""

    text: str
    parts: tuple[str, ...]
    key: tuple[str, ...] | None


def _cand(path: Path | str, case_insensitive: bool) -> _Cand:
    pure = PurePath(path)
    return _Cand(str(pure), pure.parts, _key(pure.parts, case_insensitive) if pure.is_absolute() else None)


def _system_denied(path: Path) -> bool:
    return _system_denied_parts(PurePath(path).parts)


def _system_denied_parts(parts: tuple[str, ...]) -> bool:
    """``SYSTEM_DENY`` on the components after the anchor (only the first ``_SYSTEM_DEPTH`` can match; a first
    component no pattern starts with ends the check)."""
    if len(parts) < 2:
        return False
    first = _fold(parts[1], True)
    if _SYSTEM_FIRST_RE.match(first) is None:
        return False
    head = (first, *(_fold(p, True) for p in parts[2 : 1 + _SYSTEM_DEPTH]))
    for pattern in SYSTEM_DENY:
        if len(head) >= len(pattern) and all(
            fnmatch.fnmatchcase(p, q) for p, q in zip(head[: len(pattern)], pattern, strict=False)
        ):
            return True
    return False


def _comp_match(actual: str, pattern: str) -> bool:
    """One folded component against one folded spec component (``fnmatch`` glob when it has ``*?[``)."""
    if "*" in pattern or "?" in pattern or "[" in pattern:
        return fnmatch.fnmatchcase(actual, pattern)
    return actual == pattern


def _seq_hits(rel: tuple[str, ...], seqs: Iterable[tuple[str, ...]]) -> bool:
    """``rel`` is one of ``seqs``, lies below one or is an ancestor of one (the empty ``rel`` is an ancestor of
    all)."""
    for seq in seqs:
        n = min(len(rel), len(seq))
        if all(_comp_match(rel[i], seq[i]) for i in range(n)):
            return True
    return False


_TARGET_DENY_SEQS = {ci: tuple(_seq(spec, ci) for spec in TARGET_DENY) for ci in (False, True)}
_TARGET_DENY_WINDOWS_SEQS = tuple(_seq(spec, True) for spec in TARGET_DENY_WINDOWS)
_SYSTEM_TARGET_SEQS = {ci: tuple(_seq(spec, ci) for spec in TARGET_SYSTEM_DENY) for ci in (False, True)}
_SYSTEM_TARGET_WINDOWS_SEQS = tuple(_seq(spec, True) for spec in TARGET_SYSTEM_DENY_WINDOWS)
_HOME_PARENT_SEQS = tuple(_seq(spec, True) for spec in HOME_PARENTS)
_WSL_PARENT_SEQS = tuple(_seq(spec, True) for spec in WSL_HOME_PARENTS)
_SYSTEM_TARGET_WSL_SEQS = tuple(_seq(spec, True) for spec in TARGET_SYSTEM_DENY_WSL)
_ACCOUNT_HOMES_MAX = 65536


def _prefix_match(folded: tuple[str, ...], seq: tuple[str, ...]) -> bool:
    """The first ``len(seq)`` folded components match ``seq`` (``fnmatch`` per component, ``_comp_match``)."""
    return len(folded) >= len(seq) and all(_comp_match(folded[i], seq[i]) for i in range(len(seq)))


def _wsl_homes(path: Path) -> tuple[Path, ...]:
    """``<drive>/Users/<x>`` when ``path`` lies below a WSL user folder (``WSL_HOME_PARENTS``), in the path's own
    spelling; POSIX hosts only (the caller decides)."""
    pure = PurePath(path)
    folded = _parts_abs(path, True)
    out = []
    for parent in _WSL_PARENT_SEQS:
        k = len(parent)
        if len(folded) > k and _prefix_match(folded, parent):
            out.append(Path(pure.parts[0], *pure.parts[1 : k + 2]))
    return tuple(out)


@functools.lru_cache(maxsize=256)
def _uid_home(uid: int) -> Path | None:
    """The home of account ``uid`` by the name service (``pwd.getpwuid`` — also accounts the password database does
    not enumerate, e.g. LDAP), normalised; None without one, for ``/`` and for a non-absolute entry."""
    try:
        import pwd
    except ImportError:
        return None
    try:
        text = pwd.getpwuid(uid).pw_dir
    except (KeyError, OSError, OverflowError, TypeError):
        return None
    if not isinstance(text, str) or not text.startswith("/") or text.startswith("//"):
        return None
    home = Path(os.path.normpath(text))
    return home if len(home.parts) >= 2 else None


def _owner_homes(path: Path) -> tuple[Path, ...]:
    """The homes of the accounts owning the existing directories on the way to ``path`` (``_uid_home``, as given and
    resolved): a home outside the enumerated password database and the ``HOME_PARENTS`` (``/srv/users/alice`` of an
    LDAP account) is known once its owner is (H5 rest). POSIX targets only."""
    homes: dict[Path, None] = {}
    seen: set[int] = set()
    pure = Path(path)
    for directory in (pure, *pure.parents):
        try:
            uid = os.lstat(directory).st_uid
        except (OSError, ValueError):
            continue
        if uid in seen:
            continue
        seen.add(uid)
        home = _uid_home(uid)
        if home is not None:
            homes[home] = None
            homes[Path(os.path.realpath(home))] = None
    return tuple(homes)


@functools.lru_cache(maxsize=1)
def _account_homes() -> tuple[Path, ...]:
    """Home directories of this host's accounts from the password database (POSIX ``pwd``), as given and resolved,
    read once per process; empty where there is none (Windows) or it cannot be read. ``/`` and non-absolute entries
    are skipped — a home of ``/`` would make every path home-relative. Accounts added later in the process's life are
    still covered when their home lies in a ``HOME_PARENTS`` directory."""
    try:
        import pwd
    except ImportError:
        return ()
    try:
        entries = pwd.getpwall()
    except (OSError, KeyError):
        return ()
    homes: dict[Path, None] = {}
    for entry in entries[:_ACCOUNT_HOMES_MAX]:
        text = getattr(entry, "pw_dir", None)
        if not isinstance(text, str) or not text.startswith("/") or text.startswith("//"):
            continue
        for spelling in (os.path.normpath(text), os.path.realpath(text)):
            if len(PurePath(spelling).parts) >= 2:
                homes[Path(spelling)] = None
    return tuple(homes)


def _homes_of(path: Path, cfg: PolicyConfig, windows: bool) -> tuple[Path, ...]:
    """The homes ``path`` is judged against: the process's ``$HOME`` (as given and resolved), every account home
    (``_account_homes``), the superuser homes (POSIX) and ``<parent>/<x>`` when ``path`` lies below a
    ``HOME_PARENTS`` directory (in the path's own spelling)."""
    homes = [Path(cfg.home), Path(os.path.realpath(cfg.home))]
    if not windows:
        homes.extend(_account_homes())
        homes.extend(Path("/", *fixed.split("/")) for fixed in FIXED_HOMES)
    pure = PurePath(path)
    folded = _parts_abs(path, True)
    for parent in _HOME_PARENT_SEQS:
        k = len(parent)
        if len(folded) > k and folded[:k] == parent:
            homes.append(Path(pure.parts[0], *pure.parts[1 : k + 2]))
    if not windows:
        homes.extend(_wsl_homes(path))
    return tuple(dict.fromkeys(homes))


def homes_of(path: Path, cfg: PolicyConfig, *, windows: bool) -> tuple[Path, ...]:
    """The homes ``path`` is judged against (``_homes_of``; additive, M35): the process's ``$HOME`` (as given and
    resolved), every account home of the password database, the superuser homes (POSIX, ``windows`` False) and
    ``<parent>/<x>`` when ``path`` lies below a ``HOME_PARENTS`` directory (in the path's own spelling). The target
    denylist and the source's home rule (``collector.HomeRule``: no home and no ancestor of one is a workspace or an
    extra) read the same list."""
    return _homes_of(Path(path), cfg, bool(windows))


def _home_denied(path: Path, home: Path, cfg: PolicyConfig, windows: bool, ci: bool | None = None) -> bool:
    """The home rules of the target denylist for one home: the home itself and its ancestors, ``TARGET_DENY`` (plus
    ``TARGET_DENY_WINDOWS`` for a Windows home: on a Windows target, or through WSL), the credential folders the running
    Hermes lists (``cfg.credential_dirs``) and every dot entry directly under the home that no allow-root opens. ``ci``
    overrides the host's case rule (a WSL drive is case-insensitive)."""
    ci = cfg.case_insensitive if ci is None else bool(ci)
    if _inside(home, path, ci):
        return True
    if not _inside(path, home, ci):
        return False
    depth = len(PurePath(home).parts) - 1
    rel = _parts_abs(path, ci)[depth:]
    if _seq_hits(rel, _TARGET_DENY_SEQS[ci]):
        return True
    listed = (_seq(spec, ci) for spec in cfg.credential_dirs)
    if any(rel[: len(seq)] == seq[: len(rel)] for seq in listed):  # the folder, below it, or on the way to it
        return True
    if windows and _seq_hits(_parts_abs(path, True)[depth:], _TARGET_DENY_WINDOWS_SEQS):
        return True
    if rel and rel[0].startswith("."):
        for root in cfg.allow_roots:
            for r in {Path(root), Path(os.path.realpath(root))}:
                if not _inside(r, home, ci):
                    continue
                root_rel = _parts_abs(r, ci)[depth:]
                if root_rel and root_rel[0] == rel[0] and _inside(path, r, ci):
                    return False
        return True
    return False


def _system_target_denied(path: Path, windows: bool, case_insensitive: bool) -> bool:
    """``TARGET_SYSTEM_DENY`` (``TARGET_SYSTEM_DENY_WINDOWS`` on Windows) on the components after the anchor, plus
    the ``HOME_PARENTS`` directories and their ancestors; on POSIX also the Windows system folders and user folders
    of WSL's drive mounts (``TARGET_SYSTEM_DENY_WSL``, ``WSL_HOME_PARENTS``) and their ancestors."""
    folded = _parts_abs(path, True)
    if windows:
        if _seq_hits(folded, _SYSTEM_TARGET_WINDOWS_SEQS):
            return True
    else:
        if _seq_hits(_parts_abs(path, case_insensitive), _SYSTEM_TARGET_SEQS[bool(case_insensitive)]):
            return True
        if _seq_hits(folded, _SYSTEM_TARGET_WSL_SEQS):
            return True
        for parent in _WSL_PARENT_SEQS:
            if len(folded) <= len(parent) and all(_comp_match(folded[i], parent[i]) for i in range(len(folded))):
                return True
    return any(len(folded) <= len(parent) and folded == parent[: len(folded)] for parent in _HOME_PARENT_SEQS)


def _candidates(path: Path) -> tuple[Path, Path]:
    """(lexically normalised absolute path, realpath)."""
    lexical = Path(os.path.normpath(path))
    return lexical, Path(os.path.realpath(path))


# ---------------------------------------------------------------------------------------------------------
# Per-scan cache
# ---------------------------------------------------------------------------------------------------------

_REAL_MEMO_MAX = 65536
_RESOLVE_BY_PARENT = os.name == "posix"

LINKED_SCAN_MAX = 4096
"""Directory entries (and fixed places) whose files are asked for their identity per scan, to know a credential file by
another name (hard links, L9). The credential files at fixed places come first, the directories breadth first — every
place's top level before anything deeper — and browser profiles last. Past the bound a walk still reads the credential
folders to their end, for the links in them: an entry says itself whether it is one, and only asking each file costs. A
linked file that a walk past the bound does not know is refused (R3-M2; the README names this limit)."""
_LINKED_DEPTH = 8
_BROWSER_DENY_DIRS = (
    ".mozilla",
    ".config/google-chrome",
    ".config/chromium",
    "Library/Cookies",
    "Library/Application Support/Google/Chrome",
)
"""``SOURCE_DENY_DIRS`` entries that hold browser profiles (many files): queued after every other credential place."""


class _Listing(NamedTuple):
    """One directory the identity walk still has to list: ``reason`` of its credential place, ``depth`` on how many
    levels below it files are asked for their identity (below 0: on none any more), ``names`` True when only files with
    a denied name count (the top of the home, ``~/.config``), ``leads`` True when a folder in it that is a link counts
    by where it leads (``SOURCE_DENY_DIRS``), ``wide`` the store that is a link to a home, or to a folder above one, for
    what lies there (``_IdentityWalk.wide``), else empty."""

    path: Path
    reason: str
    depth: int
    names: bool = False
    leads: bool = False
    wide: str = ""


def _entry_stat(entry: os.DirEntry, *, follow: bool) -> os.stat_result:
    """``entry.stat`` with the file's identity, which Windows leaves out of a listing (0): then the file is asked."""
    st = entry.stat(follow_symlinks=follow)
    return st if st.st_ino else os.stat(entry.path, follow_symlinks=follow)


TELL_AFTER_S = 1.0
"""A walk that lasts longer says that it is still at it, and how many folders it has read, once in this time
(``telling``)."""
_TELL: ContextVar[Callable[[int], None] | None] = ContextVar("ctx_handover_walk_tell", default=None)


@contextlib.contextmanager
def telling(tell: Callable[[int], None]) -> Iterator[None]:
    """While this is entered, ``tell`` gets the number of folders a long walk over the credential places has read, again
    and again until it ends: after a start of the machine, large ones can take a minute. What ``tell`` raises ends the
    walk (a cancel)."""
    token = _TELL.set(tell)
    try:
        yield
    finally:
        _TELL.reset(token)


class _IdentityWalk:
    """Collects ``(st_dev, st_ino) → reason`` of the regular files at the credential places a policy knows
    (``_credential_identities``); bounded by ``LINKED_SCAN_MAX`` entries. Files with a single name are kept too: one can
    get its second name after the walk. ``unread`` holds the reasons of the places where the bound kept it from asking
    every file (R3-M2): empty means the walk knows them all. ``led`` maps where a link at a credential place or in a
    store leads, a file or a folder, to its reason: what lies there belongs to the store, read or not. No bound ends the
    search for these links. The folders are read after all places (``later``, ``_walk_listed``; ``beyond`` the ones
    found past the bound), those a link in ``~/.config`` leads to at last and only for the names (``named``). A store
    that is a link to a home or above one makes no place of it: its files are known by their identity alone, apart from
    the others (``wide``). They are read with the other places and count in the same bound, and are not read past it:
    ``homes`` holds these stores, with the reason, where that left something out."""

    __slots__ = (
        "bases",
        "beyond",
        "budget",
        "ci",
        "folders",
        "found",
        "home",
        "homes",
        "later",
        "led",
        "named",
        "resolve",
        "seen",
        "since",
        "unread",
        "wide",
    )

    def __init__(self, home: Path, case_insensitive: bool, resolve: Callable[[str], str]) -> None:
        self.home, self.ci, self.resolve = home, case_insensitive, resolve
        self.bases: dict[Path, None] = {}
        self.led: dict[tuple[str, ...] | None, str] = {}
        self.seen: set[Path] = set()
        self.later: deque[_Listing] = deque()
        self.beyond: deque[_Listing] = deque()
        self.named: deque[_Listing] = deque()
        self.budget = LINKED_SCAN_MAX
        self.found: dict[tuple[int, int], str] = {}
        self.wide: dict[tuple[int, int], str] = {}
        self.unread: set[str] = set()
        self.homes: dict[str, str] = {}
        self.folders, self.since = 0, time.monotonic()

    def above_home(self, folder: Path) -> bool:
        return _inside(self.home, folder, self.ci)

    def note(self, st: os.stat_result, reason: str, *, wide: bool = False) -> None:
        if stat.S_ISREG(st.st_mode):
            found, key = self.wide if wide else self.found, (st.st_dev, st.st_ino)
            if found.get(key) != "hermes":
                found[key] = reason

    def spend(self, reason: str) -> bool:
        """One entry of the bound; False — and ``reason`` remembered as not known in full — once it is used up."""
        if self.budget <= 0:
            self.unread.add(reason)
            return False
        self.budget -= 1
        return True

    def leads_to(self, real: Path, reason: str) -> None:
        key = _root_key(real, self.ci)
        if self.led.get(key) != "hermes":
            self.led[key] = reason

    def place(self, base: Path, spec: str, reason: str, queue: deque[_Listing], *, leads: bool = False) -> None:
        """The credential place ``spec`` below ``base``: a file is noted, a directory queued for the walk, past the
        bound, too: the places are few. A link at the place or on the way to it is followed: its target is the
        credential. When that is a home or a Hermes home or lies above one, no project there counts by its place, but
        the files the walk reads there are known (``wide``): a credential of the store can be one of them. A store of
        the home that leads above the Hermes home alone does count (``_listed_keys``)."""
        self.spend(reason)
        path = base.joinpath(*spec.split("/"))
        try:
            st = os.stat(path)
        except (OSError, ValueError):
            return
        real = Path(self.resolve(str(path))) if _behind_link(base, spec) else path
        if not stat.S_ISDIR(st.st_mode):
            self.note(st, reason)
        elif real != path and (
            self.above_home(real) or (reason == "hermes" and any(_inside(b, real, self.ci) for b in self.bases))
        ):
            queue.append(_Listing(path, reason, _LINKED_DEPTH, wide=str(path)))
            return
        else:
            queue.append(_Listing(path, reason, _LINKED_DEPTH, leads=leads))
        if real != path or reason == "hermes":  # a profile that is a link lies in no Hermes home by its path
            self.leads_to(real, reason)

    def lead(self, link: str) -> None:
        """A folder in a store of the home is a link to a folder that is not the home and does not lie above it. Past
        the bound, one in a folder that is read to its end anyway is not read a second time."""
        real = Path(os.path.realpath(link))
        if self.budget <= 0 and not self.seen.isdisjoint(real.parents):
            return
        if real not in self.seen and not self.above_home(real):
            self.seen.add(real)
            self.leads_to(real, "secret")
            later = self.later if self.budget > 0 else self.beyond
            later.append(_Listing(real, "secret", _LINKED_DEPTH, leads=True))

    def entries(self, directory: Path) -> list[os.DirEntry]:
        try:
            with os.scandir(directory) as it:
                return sorted(it, key=lambda e: e.name)
        except (OSError, ValueError):
            return []

    def run(self, queue: deque[_Listing]) -> None:
        """Breadth first over the queued directories: what a listing finds below itself goes to the end of the queue,
        so the top level of every place is read before anything deeper."""
        while queue:
            self._list(queue.popleft(), queue)

    def _list(self, job: _Listing, queue: deque[_Listing]) -> None:
        """List ``job``. Past the bound, and more than ``_LINKED_DEPTH`` levels below a store, its reason goes to
        ``unread``, and only the links and folders in it count; of a home behind a link (``wide``) nothing does."""
        self.folders += 1
        if (tell := _TELL.get()) is not None and (now := time.monotonic()) - self.since >= TELL_AFTER_S:
            self.since = now
            tell(self.folders)
        if self.budget <= 0 or job.depth < 0:
            self.unread.add(job.reason)
        try:
            with os.scandir(job.path) as it:
                for entry in it:
                    known = job.depth >= 0 and self.spend(job.reason)
                    if job.wide and not known:
                        self.homes[job.wide] = job.reason
                        return
                    try:
                        if entry.is_dir(follow_symlinks=False):
                            if not known and getattr(entry, "is_junction", bool)():  # Windows: it can lead back up
                                if job.leads:
                                    self.lead(entry.path)
                            elif job.depth > 0 or not job.names:
                                queue.append(job._replace(path=Path(entry.path), depth=job.depth - 1))
                        elif not known and not entry.is_symlink():
                            continue
                        elif job.leads and entry.is_symlink() and entry.is_dir():
                            self.lead(entry.path)
                        elif not job.names or _name_denied(entry.name):
                            st = _entry_stat(entry, follow=True)
                            self.note(st, job.reason, wide=bool(job.wide))
                            if entry.is_symlink() and stat.S_ISREG(st.st_mode) and not job.wide:
                                self.leads_to(Path(os.path.realpath(entry.path)), job.reason)
                        elif job.depth > 0 and entry.is_dir():
                            self.named.append(job._replace(path=Path(entry.path), depth=0))
                    except OSError:
                        continue
        except (OSError, ValueError):
            pass


class _Identities(NamedTuple):
    """What ``_credential_identities`` learnt: ``found`` maps ``(st_dev, st_ino)`` to ``"secret" | "hermes"``;
    ``unknown`` is the verdict for a linked file not in ``found`` — None when the walk knows every file, ``"secret"``
    when the bound came after every Hermes place, ``"hermes"`` when it came before (the file may be a Hermes credential:
    never released, R19). ``led``: the keys of what links at the places lead to, with the reason. ``wide``: like
    ``found``, the files in a home that a store is a link to. ``homes``: the stores whose home the walk did not read in
    full, with the reason."""

    found: dict[tuple[int, int], str]
    unknown: str | None
    led: dict[tuple[str, ...] | None, str]
    wide: dict[tuple[int, int], str]
    homes: dict[str, str]

    @property
    def opened(self) -> str | None:
        """The verdict for every other file the plugin reads itself: None, unless one of ``homes`` may hold it."""
        return _strongest(self.homes.values())


def _walk_listed(w: _IdentityWalk, cfg: PolicyConfig) -> None:
    """The rest of ``_credential_identities``: the folders that links in the stores of the home lead to (``w.later``)
    and those only the running Hermes lists (``cfg.credential_dirs``), below the home and below the Hermes homes, with a
    bound of their own; then what was found past a bound, and with one more the names in the folders links in
    ``~/.config`` lead to. That a bound ends here changes nothing for a file nothing is known of: a folder a link leads
    to, or one that comes to Hermes' list, can be large (``~/.codex`` holds the sessions of a program), and the plugin's
    own places were read before. A home that such a folder is a link to is the exception (``w.homes``)."""
    w.budget = LINKED_SCAN_MAX
    queue = w.later  # what a link in one of these folders leads to comes to its end
    for spec in cfg.credential_dirs:
        if spec not in HERMES_CREDENTIAL_PATHS:
            for base in w.bases:
                w.place(base, spec, "hermes", queue)
        if spec not in SOURCE_DENY_DIRS:
            w.place(w.home, spec, "secret", queue)
    w.run(queue)
    while w.beyond:  # what links in there lead to comes to ``w.later`` again
        w.budget = LINKED_SCAN_MAX
        w.later.extend(w.beyond)
        w.beyond.clear()
        w.run(w.later)
    w.budget = LINKED_SCAN_MAX
    w.run(w.named)


def _credential_identities(cfg: PolicyConfig, resolve: Callable[[str], str]) -> _Identities:
    """The identities of the credential files this policy knows (L9, SEC 5.3): the
    ``HERMES_CREDENTIAL_PATHS`` of the active Hermes home, the Hermes root and every profile below it (``hermes``);
    in ``$HOME`` the files with a denied name at the top level and one folder below ``~/.config`` and the
    ``SOURCE_DENY_DIRS`` stores (``secret``). Order (R3-M2): the fixed places first (Hermes' credential paths, the
    stores' own entries, the names at the top of the home and of ``~/.config``), then the directories breadth first,
    Hermes' before the home's, browser profiles queued last — so the files a credential lives in are read before the
    caches that fill a store, and the bound (``LINKED_SCAN_MAX``) leaves the deep and large places to the search for
    links. A home that a store is a link to is one of these. Other accounts' homes are not looked at (a named limit).
    What links in the stores lead to and what only the running Hermes lists comes after that (``_walk_listed``)."""
    home = Path(resolve(str(cfg.home)))
    w = _IdentityWalk(home, cfg.case_insensitive, resolve)
    for base in (cfg.hermes_home, cfg.hermes_root):
        w.bases[Path(resolve(str(base)))] = None
    for profile in w.entries(Path(resolve(str(cfg.hermes_root))) / "profiles"):
        w.spend("hermes")
        try:
            if profile.is_dir(follow_symlinks=True):
                w.bases[Path(resolve(profile.path))] = None
        except OSError:
            continue
    queue: deque[_Listing] = deque()
    for base in w.bases:
        for spec in HERMES_CREDENTIAL_PATHS:
            w.place(base, spec, "hermes", queue)
    stores: deque[_Listing] = deque()
    for spec in SOURCE_DENY_DIRS:
        if spec not in _BROWSER_DENY_DIRS:
            w.place(home, spec, "secret", stores, leads=True)
    queue.appendleft(_Listing(home / ".config", "secret", 1, names=True))
    queue.appendleft(_Listing(home, "secret", 0, names=True))
    queue.extend(stores)
    for spec in _BROWSER_DENY_DIRS:
        w.place(home, spec, "secret", queue, leads=True)
    w.run(queue)
    unknown = "hermes" if "hermes" in w.unread else ("secret" if w.unread else None)
    _walk_listed(w, cfg)
    return _Identities(w.found, _strongest({unknown, *w.homes.values()}), w.led, w.wide, w.homes)


def _strongest(reasons: Collection[str | None]) -> str | None:
    """``"hermes"`` wins over ``"secret"``."""
    return "hermes" if "hermes" in reasons else ("secret" if "secret" in reasons else None)


def _behind_link(home: Path, spec: str) -> bool:
    """A link (on Windows any reparse point: a junction too) is at ``spec`` below the resolved ``home`` or on the way to
    it. Most homes have none: then nothing is resolved."""
    at = os.fspath(home)
    for comp in spec.split("/"):
        at = os.path.join(at, comp)
        try:
            st = os.lstat(at)
        except (OSError, ValueError):
            return False
        if stat.S_ISLNK(st.st_mode) or getattr(st, "st_reparse_tag", 0):
            return True
    return False


class SourceCheckCache:
    """Memo for the source checks of **one** scan (one tree walk, one ``git ls-files`` listing).

    Create it right before the scan, pass it as ``cache=`` to every ``check_source_file``/``check_extra``/
    ``is_hermes_protected`` call of that scan and drop it afterwards — never keep one across scans or jobs.
    It remembers filesystem answers from the moment they were first needed: the realpaths of the Hermes
    bases, ``$HOME``, the export roots, the item roots and (POSIX) of parent directories; a directory swapped
    for a symlink later in the same scan is therefore judged by its earlier realpath. Every checked path itself
    is still ``lstat``-ed, every link still resolved in full and every regular file still sniffed per call.
    The cache serves one ``PolicyConfig`` at a time; used with a different one it starts over. Without a cache
    every call uses a fresh one, i.e. resolves everything itself.
    """

    __slots__ = (
        "_cfg",
        "_credential",
        "_credential_seqs",
        "_item_roots",
        "_liftable",
        "_linked",
        "_listed",
        "_locations",
        "_protected",
        "_real",
        "_reserved",
    )

    def __init__(self) -> None:
        self._cfg: PolicyConfig | None = None
        self._clear()

    def _clear(self) -> None:
        self._linked: _Identities | None = None
        self._listed: tuple[tuple[str, ...], ...] | None = None
        self._protected: tuple[tuple[str, ...], ...] | None = None
        self._credential: tuple[tuple[str, ...], ...] | None = None
        self._credential_seqs: tuple[tuple[str, ...], ...] | None = None
        self._locations: tuple[tuple[str, ...] | None, ...] | None = None
        self._reserved: tuple[tuple[str, ...], ...] | None = None
        self._liftable: frozenset[tuple[str, ...]] | None = None
        self._item_roots: dict[str, tuple[str, ...] | None] = {}
        self._real: dict[str, str] = {}

    def _bind(self, cfg: PolicyConfig) -> SourceCheckCache:
        """Serve ``cfg``; a different configuration starts over. Touches no file (everything is resolved on
        first use, i.e. after the caller's device-prefix check)."""
        if self._cfg is not cfg and self._cfg != cfg:
            self._cfg = cfg
            self._clear()
        return self

    def _resolve(self, path: Path | str) -> str:
        """``os.path.realpath(path)``, remembered for this scan (directories: bases, roots, parents)."""
        text = os.fspath(path)
        real = self._real.get(text)
        if real is None:
            if len(self._real) >= _REAL_MEMO_MAX:
                self._real.clear()
            real = self._real[text] = os.path.realpath(text)
        return real

    def _protected_keys(self) -> tuple[tuple[str, ...], ...]:
        """Keys of ``_hermes_bases`` (Hermes root, active home, plugin data dir; as given and resolved)."""
        if self._protected is None:
            ci = self._cfg.case_insensitive
            keys = (_root_key(b, ci) for b in _hermes_bases(self._cfg, self._resolve))
            self._protected = tuple(k for k in keys if k is not None)
        return self._protected

    def _reserved_keys(self) -> tuple[tuple[str, ...], ...]:
        """Keys of the reserved workspace directory (``reserved_workspace_roots``: the active home as given and
        resolved, plus ``handover-workspaces`` — never the realpath of the reserved directory itself)."""
        if self._reserved is None:
            cfg = self._cfg
            homes = (Path(os.path.normpath(cfg.hermes_home)), Path(self._resolve(cfg.hermes_home)))
            keys = (_root_key(h / HERMES_WORKSPACES_DIR, cfg.case_insensitive) for h in homes)
            self._reserved = tuple(dict.fromkeys(k for k in keys if k is not None))
        return self._reserved

    def _liftable_keys(self) -> frozenset[tuple[str, ...]]:
        """Keys of the bases the reserved directory is exempt from: the active home and the Hermes root (as
        given and resolved) — never the plugin data dir."""
        if self._liftable is None:
            cfg = self._cfg
            bases = (b for h in (cfg.hermes_home, cfg.hermes_root) for b in (Path(h), Path(self._resolve(h))))
            self._liftable = frozenset(k for k in (_root_key(b, cfg.case_insensitive) for b in bases) if k)
        return self._liftable

    def _credential_keys(self) -> tuple[tuple[str, ...], ...]:
        """Keys of the bases whose credential stores are protected (active home and Hermes root, as given and
        resolved)."""
        if self._credential is None:
            cfg = self._cfg
            keys = []
            for base in (cfg.hermes_home, cfg.hermes_root):
                for b in {Path(base), Path(self._resolve(base))}:
                    key = _root_key(b, cfg.case_insensitive)
                    if key is not None:
                        keys.append(key)
            self._credential = tuple(keys)
        return self._credential

    def _stores_of_hermes(self) -> tuple[tuple[str, ...], ...]:
        """The folded components of the credential stores of a Hermes home, relative to it: the plugin's list and what
        the running Hermes lists."""
        if self._credential_seqs is None:
            self._credential_seqs = (*_CREDENTIAL_SEQS, *(_seq(spec, True) for spec in self._cfg.credential_dirs))
        return self._credential_seqs

    def _location_keys(self) -> tuple[tuple[str, ...] | None, ...]:
        """Keys of the resolved ``$HOME`` and export roots (where a file without item root must lie)."""
        if self._locations is None:
            cfg = self._cfg
            roots = (cfg.home, *cfg.export_roots)
            self._locations = tuple(_root_key(self._resolve(r), cfg.case_insensitive) for r in roots)
        return self._locations

    def _listed_keys(self) -> tuple[tuple[str, ...], ...]:
        """Keys of the credential folders below ``$HOME`` that their name does not say: those the running Hermes lists
        (``cfg.credential_dirs``), as given and resolved, and the place a link leads one of them or one of
        ``SOURCE_DENY_DIRS`` to: a path of a conversation is known by its realpath only (``collector``), and a project
        can lie there. A link to the home or above it does not count."""
        if self._listed is None:
            cfg = self._cfg
            ci = cfg.case_insensitive
            home = Path(self._resolve(cfg.home))
            listed = [spec for spec in cfg.credential_dirs if spec not in SOURCE_DENY_DIRS]
            named = [base / spec for base in (Path(os.path.normpath(cfg.home)), home) for spec in listed]
            linked = [home / spec for spec in (*SOURCE_DENY_DIRS, *listed) if _behind_link(home, spec)]
            places = [place for folder in linked if not _inside(home, place := Path(self._resolve(folder)), ci)]
            keys = (_root_key(folder, ci) for folder in (*named, *places))
            self._listed = tuple(dict.fromkeys(k for k in keys if k is not None))
        return self._listed

    def _linked_reason(self, st: os.stat_result, *, proven_only: bool = False) -> str | None:
        """``"secret"``/``"hermes"`` when the regular file ``st`` is another name of a known credential file (hard link,
        L9) — or may be one: the bounded walk does not know every file (``_Identities.unknown``, R3-M2) — else None;
        ``"hermes"`` wins (a known home credential may also be linked from a Hermes place left unread). ``proven_only``:
        known ones only, and any while a home behind a link was not read in full (``_Identities.opened``)."""
        linked, key = self._identities(), (st.st_dev, st.st_ino)
        doubt = linked.opened if proven_only else linked.unknown
        return _strongest((linked.found.get(key), linked.wide.get(key), doubt))

    def _identities(self) -> _Identities:
        if self._linked is None:
            self._linked = _credential_identities(self._cfg, self._resolve)
        return self._linked

    def homes_not_read(self) -> tuple[str, ...]:
        """The credential places that are a link to a home which the walk of this scan did not read in full."""
        return tuple(sorted(self._linked.homes)) if self._linked is not None else ()

    def _led_to(self, real: _Cand) -> str | None:
        """``"secret"``/``"hermes"`` when a link at a credential place or in a store of the home leads to ``real`` or to
        a folder it lies in: known by its place, whether the bounded walk read that folder or not."""
        led, key = self._identities().led, real.key or ()
        return _strongest({led.get(key[:n]) for n in range(1, len(key) + 1)} if led else ())

    def _stays_like_a_store(self, st: os.stat_result, real: _Cand) -> str | None:
        """``_led_to``, or the regular file ``st`` is one the walk found at a credential place all the same (a mount
        shows it a second time). ``"hermes"`` wins, also when only a home that a store of Hermes is a link to says it.
        Such a home alone is no reason here: it is one when a file is opened, and for a second name
        (``_linked_reason``)."""
        linked, key = self._identities(), (st.st_dev, st.st_ino) if stat.S_ISREG(st.st_mode) else None
        reasons = (self._led_to(real), linked.found.get(key))
        return _strongest((*reasons, linked.wide.get(key), linked.opened)) if any(reasons) else None

    def _item_root_key(self, item_root: Path) -> tuple[str, ...] | None:
        text = os.fspath(item_root)
        if text not in self._item_roots:
            self._item_roots[text] = _root_key(self._resolve(text), self._cfg.case_insensitive)
        return self._item_roots[text]

    def _realpath(self, path: Path, lst: os.stat_result) -> str:
        """``os.path.realpath(path)`` for a path whose ``lstat`` is ``lst``. On POSIX the realpath of a
        non-link is its parent's realpath plus its name, so only the parent is resolved (and remembered);
        a link, ``..`` or the root is resolved in full, every time."""
        text = os.fspath(path)
        if _RESOLVE_BY_PARENT and not stat.S_ISLNK(lst.st_mode):
            head, tail = os.path.split(text)
            if head and tail and tail not in {".", ".."}:
                return os.path.join(self._resolve(head), tail)
        return os.path.realpath(text)


def _memo(cache: SourceCheckCache | None, cfg: PolicyConfig) -> SourceCheckCache:
    return (cache if cache is not None else SourceCheckCache())._bind(cfg)


# ---------------------------------------------------------------------------------------------------------
# Hermes protection
# ---------------------------------------------------------------------------------------------------------


def _credential_in(cand: _Cand, memo: SourceCheckCache) -> bool:
    """``cand`` lies in a Hermes credential store of the active home or the Hermes root (also of any profile
    below the root): one of the plugin's list or of the running Hermes' (``_stores_of_hermes``)."""
    stores = memo._stores_of_hermes()
    for base in memo._credential_keys():
        if not _under(cand.key, base):
            continue
        rel = tuple(_fold(p, True) for p in cand.parts[len(base) :])
        if len(rel) >= 2 and rel[0] == "profiles" and any(rel[2 : 2 + len(c)] == c for c in stores):
            return True
        if any(rel[: len(c)] == c for c in stores):
            return True
    return False


def _hermes_credential(path: Path, cfg: PolicyConfig) -> bool:
    return _credential_in(_cand(path, cfg.case_insensitive), _memo(None, cfg))


def _session_area(kind: str, cfg: PolicyConfig) -> Path | None:
    if kind == "native_inputs":
        cache = cfg.document_cache if cfg.document_cache is not None else cfg.hermes_home / "cache" / "documents"
        return cache / "native-inputs"
    area = HERMES_FILE_AREAS.get(kind)
    return None if area is None else cfg.hermes_home.joinpath(*area)


def _session_areas(kind: str, cfg: PolicyConfig) -> tuple[Path, ...]:
    """The folder of ``kind`` as given and where it really lies. Links may move it, with the Hermes home, its cache or
    alone, to another disk or into the same folder of another profile; a link that leads it to anything else of Hermes,
    a home, a system place or a credential folder does not count: a file there is no session file."""
    area = _session_area(kind, cfg)
    if area is None:
        return ()
    real = Path(os.path.realpath(area))
    if real == area:
        return (area,)
    ci = cfg.case_insensitive
    tail = ("native-inputs",) if kind == "native_inputs" else HERMES_FILE_AREAS[kind]
    if _parts_abs(real, ci)[-len(tail) :] != tail:
        around = (*_hermes_bases(cfg), Path(cfg.home), Path(os.path.realpath(cfg.home)))
        if (
            any(_inside(real, base, ci) for base in _hermes_bases(cfg))
            or any(_inside(base, real, ci) for base in around)
            or _system_denied(real)
            or is_denied_name(str(real), case_insensitive=ci)
        ):
            return (area,)
    return (area, real)


def _in_session_area(path: Path, kind: str, cfg: PolicyConfig) -> bool:
    ci = cfg.case_insensitive
    return any(_inside(path, a, ci) and Path(path) != a for a in _session_areas(kind, cfg))


def _hermes_bases(cfg: PolicyConfig, resolve: Callable[[Path], str] = os.path.realpath) -> list[Path]:
    bases = []
    for b in (cfg.hermes_root, cfg.hermes_home, cfg.plugin_dir):
        bases.append(Path(b))
        bases.append(Path(resolve(b)))
    return bases


def _protected(
    cands: tuple[_Cand, ...], cfg: PolicyConfig, memo: SourceCheckCache, session_file_kind: str | None
) -> bool:
    for cand in cands:
        if _credential_in(cand, memo):
            return True
        if session_file_kind is not None and _in_session_area(Path(cand.text), session_file_kind, cfg):
            continue
        reserved = any(_under(cand.key, r) for r in memo._reserved_keys())
        lifted = memo._liftable_keys() if reserved else frozenset()
        if any(_under(cand.key, base) for base in memo._protected_keys() if base not in lifted):
            return True
    return False


def is_hermes_protected(
    path: Path, cfg: PolicyConfig, *, session_file_kind: str | None = None, cache: SourceCheckCache | None = None
) -> bool:
    """True when ``path`` (as given or resolved) lies in the Hermes root, the active Hermes home, the plugin data
    dir or a Hermes credential store — never liftable (R19, SEC 2.4) — except inside the reserved
    ``<HERMES_HOME>/handover-workspaces`` (R29; each spelling judged on its own, so a link out of it is still
    protected; credential stores and the plugin data dir are never exempt). With ``session_file_kind`` (one of
    ``HERMES_FILE_KINDS``), a path inside that kind's area is not protected unless it is a credential store.
    ``cache``: the ``SourceCheckCache`` of the current scan (optional). This judges the place only: whether a session
    file may leave is ``check_session_file``."""
    if session_file_kind is not None and session_file_kind not in HERMES_FILE_KINDS:
        raise PolicyDenied(f"unknown session file kind {session_file_kind!r}", reason="hermes")
    ci = cfg.case_insensitive
    cands = tuple(_cand(c, ci) for c in _candidates(Path(path)))
    return _protected(cands, cfg, _memo(cache, cfg), session_file_kind)


# ---------------------------------------------------------------------------------------------------------
# Content sniffing
# ---------------------------------------------------------------------------------------------------------


def _head(path: Path, *, follow: bool) -> bytes | None:
    """First ``SNIFF_BYTES`` of a regular file, or None when it cannot be read as one."""
    flags = os.O_RDONLY | getattr(os, "O_NONBLOCK", 0)
    if not follow:
        flags |= getattr(os, "O_NOFOLLOW", 0)
    try:
        fd = os.open(path, flags)
    except OSError:
        return None
    try:
        return _head_of(fd)
    finally:
        os.close(fd)


def _head_of(fd: int) -> bytes | None:
    """``_head`` of an open file, from its current position."""
    try:
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            return None
        chunks = []
        remaining = SNIFF_BYTES
        while remaining > 0:
            chunk = os.read(fd, remaining)
            if not chunk:
                break
            chunks.append(chunk)
            remaining -= len(chunk)
        return b"".join(chunks)
    except OSError:
        return None


def _has_key_marker(head: bytes) -> bool:
    """``_SNIFF_RE`` finds a marker in ``head``. The regex runs only when one of the literals every match
    contains is present: a substring search costs a fraction of the multiline regex on an 8 KiB head."""
    return any(literal in head for literal in _SNIFF_LITERALS) and _SNIFF_RE.search(head) is not None


def sniff_secret(path: Path) -> bool:
    """True when the first 8 KiB carry a private-key marker (PEM/OpenSSH ``PRIVATE KEY`` block, PuTTY, age,
    WireGuard ``PrivateKey =``). Fail-closed: a file that cannot be read as a regular file counts as secret."""
    head = _head(Path(path), follow=True)
    return True if head is None else _has_key_marker(head)


def sniff_bytes(head: bytes) -> bool:
    """``sniff_secret`` for content already in memory (a git blob read through ``cat-file``, W093): True when the
    first ``SNIFF_BYTES`` of ``head`` carry a private-key marker. Only that window counts, the same one the file
    sniff reads, so a blob and the identical file get the same verdict. ``head`` is any bytes-like object."""
    return _has_key_marker(bytes(memoryview(head)[:SNIFF_BYTES]))


def suspected_secret(path: Path, redact: Callable[[str], str]) -> bool:
    """True when the first 8 KiB, read as text, change under ``redact`` (``redact_sensitive_text(force=True)``):
    a token-looking value is present (DESIGN §8.7). Binary content (NUL byte) is not text and returns False;
    an unreadable file returns True."""
    head = _head(Path(path), follow=True)
    if head is None:
        return True
    if b"\x00" in head:
        return False
    text = head.decode("utf-8", errors="replace")
    return redact(text) != text


# ---------------------------------------------------------------------------------------------------------
# Source checks
# ---------------------------------------------------------------------------------------------------------


def _lifted(cfg: PolicyConfig, *paths: Path) -> bool:
    return any(os.path.normpath(str(p)) in cfg.include_secret for p in paths)


def check_source_file(
    path: Path,
    cfg: PolicyConfig,
    *,
    explicit: bool,
    item_root: Path | None = None,
    cache: SourceCheckCache | None = None,
    follow_link: bool | None = None,
    proven_only: bool = False,
    opened: bool = False,
) -> Verdict:
    """May this source file or directory be transferred? (DESIGN §10.1–§10.3)

    Order: system paths and the Hermes root/credential stores (never liftable, decided before any read), symlinks
    (only an ``explicit`` path — an item root or an ``--include`` — is resolved, everything else is recorded as a
    link by the walker), special files, the name/directory denylist on the given path and its realpath, the
    location (``item_root`` given: the realpath must stay inside it; otherwise under ``$HOME`` or an
    ``export_roots`` entry), a hard link (``st_nlink > 1``) to a known credential file — judged like a symlink to it
    (``secret``, or ``hermes`` for a Hermes credential store; ``_credential_identities``, L9, SEC 5.3), and any linked
    file when the bounded walk could not look at every credential place (``secret``, ``hermes`` while a Hermes place
    was left unread; R3-M2) —, what a link at a credential place or in a store leads to, which is judged like that place
    (``_led_to``: a file, or the folder of an item or an extra; the folders in an item are not, their files are) — the
    size limit (``explicit`` lifts it), and the content sniff of every regular file (hard-linked files included).
    ``include_secret`` lifts the denylist, the link rules for ``secret`` and the sniff for those paths.

    ``follow_link`` decouples "resolve a symlink" from "lift the size limit" (W074): ``None`` keeps the coupling
    (a link is followed exactly when ``explicit``), ``True`` follows a link without lifting the size limit,
    ``False`` refuses a link (``symlink``) even for an ``explicit`` path. Every other check is unchanged; a
    followed link still has its link path and its realpath checked against the denylist and the location rule.

    ``proven_only`` allows a linked file that is no known credential, also when the bounded walk could not look at every
    credential place: for a file whose absence does more harm than a doubt (one git tracks).

    ``opened`` says that the plugin will read the file itself (no git reads it): then a file with one name is compared
    with the known credentials, too, as ``open_source_file`` does, so what stays is known before anything is read.

    Callers: a file inside a workspace item passes that item's root as ``item_root``; the primary workspace root
    itself is checked with ``item_root=<itself>`` (it may lie outside ``$HOME``, DESIGN §8.2); extras pass no
    ``item_root`` and use ``check_extra``. Directories get every check except size and sniff. A scan over many
    paths passes one ``SourceCheckCache`` as ``cache`` (created per scan, see there); the verdicts are the same.
    """
    follow = explicit if follow_link is None else bool(follow_link)
    raw = os.fspath(path)
    try:
        reject_windows_device_prefix(raw)
    except PolicyDenied:
        return Verdict(False, "special")
    p = Path(raw)
    if not p.is_absolute():
        return Verdict(False, "special")
    try:
        lst = os.lstat(p)
    except FileNotFoundError:
        return Verdict(False, "missing")
    except OSError:
        return Verdict(False, "unreadable")
    memo = _memo(cache, cfg)
    ci = cfg.case_insensitive
    lexical = _cand(os.path.normpath(p), ci)
    real = _cand(memo._realpath(p, lst), ci)
    verdict = _judge_place(lexical, real, cfg, memo)
    if verdict is not None:
        return verdict
    if stat.S_ISLNK(lst.st_mode):
        if not follow:
            return Verdict(False, "symlink")
        try:
            st = os.stat(p)
        except FileNotFoundError:
            return Verdict(False, "missing")
        except OSError:
            return Verdict(False, "unreadable")
    else:
        st = lst
    return _judge_file(
        st,
        lexical,
        real,
        cfg,
        memo,
        explicit=explicit,
        item_root=item_root,
        head=lambda: _head(p, follow=follow),
        proven_only=proven_only,
        opened=opened,
    )


def _in_listed_dir(cand: _Cand, memo: SourceCheckCache) -> bool:
    """``cand`` is or lies in a credential folder of ``$HOME`` that its name does not say (``_listed_keys``)."""
    return any(_under(cand.key, folder) for folder in memo._listed_keys())


def _judge_place(lexical: _Cand, real: _Cand, cfg: PolicyConfig, memo: SourceCheckCache) -> Verdict | None:
    """The never-releasable rules of ``check_source_file``: system paths, the Hermes root and its credential stores."""
    spellings = (lexical,) if real.text == lexical.text else (lexical, real)
    if any(_system_denied_parts(c.parts) for c in spellings):
        return Verdict(False, "secret")
    if _protected(spellings, cfg, memo, None):
        return Verdict(False, "hermes")
    return None


def _judge_file(
    st: os.stat_result,
    lexical: _Cand,
    real: _Cand,
    cfg: PolicyConfig,
    memo: SourceCheckCache,
    *,
    explicit: bool,
    item_root: Path | None,
    head: Callable[[], bytes | None],
    proven_only: bool = False,
    opened: bool = False,
) -> Verdict:
    """The rest of ``check_source_file``, on what ``st`` says the path is; ``head`` reads its beginning."""
    ci = cfg.case_insensitive
    if not (stat.S_ISREG(st.st_mode) or stat.S_ISDIR(st.st_mode)):
        return Verdict(False, "special")
    lifted = _lifted(cfg, lexical.text, real.text)
    spellings = (lexical,) if real.text == lexical.text else (lexical, real)
    denied = any(is_denied_name(c.text, case_insensitive=ci) or _in_listed_dir(c, memo) for c in spellings)
    if denied and not lifted:
        return Verdict(False, "secret")
    if item_root is not None:
        if not _under(real.key, memo._item_root_key(item_root)):
            return Verdict(False, "symlink")
    elif not any(_under(real.key, root) for root in memo._location_keys()):
        return Verdict(False, "outside_home")
    reasons = []
    if stat.S_ISREG(st.st_mode) and (st.st_nlink > 1 or opened):
        # L9: a hard link is a second name of a credential file — judged like a symlink to it (never a read first)
        reasons.append(memo._linked_reason(st, proven_only=proven_only or st.st_nlink < 2))
    if stat.S_ISREG(st.st_mode) or item_root is None or real.key == memo._item_root_key(item_root):
        # where a link at a credential place leads is that place, for a file and for a whole project or extra folder
        reasons.append(memo._stays_like_a_store(st, real))
    verdict = _refusal(_strongest(reasons), lifted)
    if verdict is not None:
        return verdict
    if stat.S_ISDIR(st.st_mode):
        return _OK
    if st.st_size > cfg.max_file_bytes and not explicit:
        return Verdict(False, "size")
    start = head()
    if start is None:
        return Verdict(False, "unreadable")
    if not lifted and _has_key_marker(start):
        return Verdict(False, "secret")
    return _OK


def _judge_linked(
    st: os.stat_result, memo: SourceCheckCache, *, lifted: bool, proven_only: bool = False
) -> Verdict | None:
    """The refusal of a file that is, or may be, another name of a known credential (L9), else None."""
    return _refusal(memo._linked_reason(st, proven_only=proven_only), lifted)


def _refusal(reason: str | None, lifted: bool) -> Verdict | None:
    """``--include-secret`` lifts ``secret``, never ``hermes`` (R19)."""
    return Verdict(False, reason) if reason == "hermes" or (reason is not None and not lifted) else None


def check_session_file(path: Path, kind: str, cfg: PolicyConfig, *, cache: SourceCheckCache | None = None) -> Verdict:
    """May this session file of Hermes (``kind``: one of ``HERMES_FILE_KINDS``) be transferred?

    It is a regular file, no link, within ``max_hermes_file_bytes``, in the folder of its kind by its name and by its
    realpath, in no credential store (``hermes``), and no second name of a credential file: that is judged as in
    ``check_source_file``, and ``--include-secret`` on its path releases the same. Its name and content are not judged
    (its name is where a link leads the folder out of the Hermes home):
    Hermes names these files, and they are parts of the conversation, which travels unredacted. Planning
    (``hermes_files.discover``, the plan builder) and packing ask this one function."""
    p = Path(path)
    try:
        lst = os.lstat(p)
    except FileNotFoundError:
        return Verdict(False, "missing")
    except (OSError, ValueError):
        return Verdict(False, "unreadable")
    lexical, real = (_cand(c, cfg.case_insensitive) for c in _candidates(p))
    return _judge_session_file(lst, lexical, real, kind, cfg, _memo(cache, cfg))


def _judge_session_file(
    st: os.stat_result, lexical: _Cand, real: _Cand, kind: str, cfg: PolicyConfig, memo: SourceCheckCache
) -> Verdict:
    if stat.S_ISLNK(st.st_mode):
        return Verdict(False, "symlink")
    if not stat.S_ISREG(st.st_mode):
        return Verdict(False, "special")
    if st.st_size > cfg.max_hermes_file_bytes:
        return Verdict(False, "size")
    if (
        kind not in HERMES_FILE_KINDS
        or not _in_session_area(Path(real.text), kind, cfg)
        or _protected((lexical, real), cfg, memo, kind)
    ):
        return Verdict(False, "hermes")
    lifted = _lifted(cfg, lexical.text, real.text)
    # a link leads the folder out of the Hermes home: there the names of folders count, and of files. Not of an attached
    # image: that has the user's name, and lies in a folder named after its content
    judged = os.path.dirname(real.text) + "/-" if kind == "native_inputs" else real.text
    if (
        not lifted
        and real.text != lexical.text
        and not _protected((real,), cfg, memo, None)
        and (
            is_denied_name(judged, case_insensitive=cfg.case_insensitive)
            or _in_listed_dir(real, memo)
            or _system_denied_parts(real.parts)
        )
    ):
        return Verdict(False, "secret")
    ordinary = st.st_nlink < 2 or _all_names_ordinary(st, Path(real.text), kind)
    reasons = (memo._linked_reason(st, proven_only=ordinary), memo._led_to(real))
    return _refusal(_strongest(reasons), lifted) or _OK


def _all_names_ordinary(st: os.stat_result, real: Path, kind: str) -> bool:
    """Every name of the session file ``st`` lies where only such files lie: in its own folder or, for an attached
    image, in ``files`` beside ``native-inputs``, where Hermes gives it a short second name (v1.1.0,
    ``gateway/session_ingress_media.py``). Then it is no credential, whatever the bounded walk could not read."""
    folders = [real.parent]
    if kind == "native_inputs":
        folders.append(real.parents[2] / "files")
    names = 0
    for folder in folders:
        try:
            with os.scandir(folder) as it:
                for entry in it:
                    if entry.inode() == st.st_ino:
                        names += os.path.samestat(_entry_stat(entry, follow=False), st)
        except OSError:
            continue
    return names >= st.st_nlink


_BY_NAME = getattr(os, "O_PATH", getattr(os, "O_SEARCH", None))
_THROUGH = (_BY_NAME or os.O_RDONLY) | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)


def _open_place(real: str) -> int:
    """Open the file at the resolved path ``real`` for reading and follow no link, neither at its name nor on the way (a
    folder that became a link since the path was resolved ends in ``OSError``). Only the name itself is protected where
    the platform cannot open below a folder (Windows, as far as ``O_NOFOLLOW`` exists), or where a folder on the way may
    be passed but not read and the platform has no flag for that."""
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_BINARY", 0)
    if os.open not in os.supports_dir_fd:
        return os.open(real, flags)
    root, *folders, name = PurePath(real).parts
    at = os.open(root, _THROUGH)
    try:
        for folder in folders:
            try:
                below = os.open(folder, _THROUGH, dir_fd=at)
            except PermissionError:
                if _BY_NAME is not None:
                    raise
                return os.open(real, flags)
            os.close(at)
            at = below
        return os.open(name, flags, dir_fd=at)
    finally:
        os.close(at)


def open_source_file(
    path: Path,
    cfg: PolicyConfig,
    *,
    explicit: bool = False,
    item_root: Path | None = None,
    session_file_kind: str | None = None,
    cache: SourceCheckCache | None = None,
) -> int:
    """Open a file that ``check_source_file`` (with ``explicit``, ``item_root``) or ``check_session_file`` (with
    ``session_file_kind``) allowed, and judge the open file by the same rules. Returns the descriptor, at the beginning.

    Between the check of a name and the read, the name can come to lead to another file: a hard link to a credential, a
    folder that is now a link, a key written into it. The descriptor cannot: what is judged here is what is read. It is
    compared with the known credential files also when it has one name only: the link that led to one may be gone.
    ``PolicyDenied`` (``details["reason"]``) when it is refused (``symlink``: a link at its name or on the way);
    ``OSError`` when it cannot be opened. ``cache`` may be that of one pack step: a folder it resolved earlier that has
    become a link since is not followed."""
    memo = _memo(cache, cfg)
    p = Path(path)
    ci = cfg.case_insensitive
    real = os.path.join(memo._resolve(p.parent), p.name)
    try:
        fd = _open_place(real)
    except OSError as exc:
        if exc.errno not in (errno.ELOOP, errno.ENOTDIR):
            raise
        raise PolicyDenied("a link lies on the way to the file", reason="symlink", path=str(path)[:300]) from exc
    try:
        st = os.fstat(fd)
        lexical = _cand(os.path.normpath(p), ci)
        resolved = lexical if real == lexical.text else _cand(real, ci)
        if session_file_kind is not None:
            verdict = _judge_session_file(st, lexical, resolved, session_file_kind, cfg, memo)
        else:
            verdict = _judge_place(lexical, resolved, cfg, memo) or _judge_file(
                st, lexical, resolved, cfg, memo, explicit=explicit, item_root=item_root, head=lambda: _head_of(fd)
            )
        if verdict.allowed and not stat.S_ISREG(st.st_mode):
            verdict = Verdict(False, "special")
        lifted = _lifted(cfg, lexical.text, resolved.text)
        if verdict.allowed and st.st_nlink < 2:  # the other name of a credential file may be gone again by now
            verdict = _judge_linked(st, memo, lifted=lifted, proven_only=True) or verdict
        if verdict.allowed:  # a session file, too
            verdict = _refusal(memo._led_to(resolved), lifted) or verdict
        if not verdict.allowed:
            raise PolicyDenied(
                "the file is not what it was when it was checked", reason=str(verdict.reason), path=str(path)[:300]
            )
        os.lseek(fd, 0, os.SEEK_SET)
    except BaseException:
        os.close(fd)
        raise
    return fd


def check_extra(
    path: Path,
    cfg: PolicyConfig,
    *,
    explicit: bool,
    redact: Callable[[str], str],
    cache: SourceCheckCache | None = None,
    follow_link: bool | None = None,
) -> Verdict:
    """``check_source_file`` for an extra path outside the workspace, plus the suspected-secret rule: a regular
    file whose first 8 KiB change under ``redact`` is allowed only as a proposal (``reason="suspected_secret"``,
    DESIGN §8.7, SEC 5.1). ``include_secret`` on the path skips that rule. ``cache`` and ``follow_link`` as in
    ``check_source_file``."""
    verdict = check_source_file(path, cfg, explicit=explicit, cache=cache, follow_link=follow_link, opened=True)
    if not verdict.allowed:
        return verdict
    lexical, real = _candidates(Path(path))
    if os.path.isdir(real) or _lifted(cfg, lexical, real):
        return verdict
    if suspected_secret(real, redact):
        return Verdict(True, "suspected_secret")
    return verdict


# ---------------------------------------------------------------------------------------------------------
# Target checks
# ---------------------------------------------------------------------------------------------------------


def reserved_workspace_roots(cfg: PolicyConfig) -> tuple[Path, ...]:
    """The directory the plugin reserves in the active Hermes home (R29), as given and with the Hermes home
    resolved: ``<hermes_home>/handover-workspaces`` (``paths.HERMES_WORKSPACES_DIR``). Never the realpath of the
    reserved directory itself — a link there into the Hermes home must not widen the exception."""
    lexical = Path(os.path.normpath(cfg.hermes_home)) / HERMES_WORKSPACES_DIR
    real = Path(os.path.realpath(cfg.hermes_home)) / HERMES_WORKSPACES_DIR
    return (lexical,) if real == lexical else (lexical, real)


def _target_denied(path: Path, cfg: PolicyConfig) -> bool:
    ci = cfg.case_insensitive
    reserved = any(_inside(path, r, ci) for r in reserved_workspace_roots(cfg))
    liftable = {Path(b) for h in (cfg.hermes_home, cfg.hermes_root) for b in (h, os.path.realpath(h))}
    for base in _hermes_bases(cfg):
        if _inside(base, path, ci):
            return True
        if _inside(path, base, ci) and not (reserved and base in liftable):
            return True
    windows = cfg.platform_rules().windows
    if _system_target_denied(path, windows, ci):
        return True
    if any(_home_denied(path, home, cfg, windows) for home in _homes_of(path, cfg, windows)):
        return True
    if windows:
        return False
    # H5 rest: a Windows home through WSL gets the Windows rules, case-folded; a home only the name service knows
    # (the owner of a directory on the way) gets the home rules
    if any(_home_denied(path, home, cfg, True, ci=True) for home in _wsl_homes(path)):
        return True
    return any(_home_denied(path, home, cfg, False) for home in _owner_homes(path))


def check_target_dest(
    path: Path, cfg: PolicyConfig, *, recorded: bool, local_choice: bool, hermes_file_kind: str | None = None
) -> Verdict:
    """May the plugin write at ``path`` on this host? (DESIGN §10.4, R19)

    The target denylist is checked on the path as given and on its realpath (the existing prefix resolved) and
    applies always — under every home of the host and at the system places (module docstring). Then the destination
    must lie under ``allow_roots`` (realpath against the roots' realpaths),
    unless it is a path this host recorded itself (``recorded``, return trip) or the local user typed
    (``local_choice``). ``hermes_file_kind`` (one of ``HERMES_FILE_KINDS``) is the plugin's own placement of a
    session file: allowed only inside that kind's area of this host's Hermes home, never into a credential store.
    """
    raw = os.fspath(path)
    try:
        reject_windows_device_prefix(raw)
    except PolicyDenied:
        return Verdict(False, "target_denied")
    p = Path(raw)
    if not p.is_absolute():
        return Verdict(False, "not_allowed_root")
    lexical, real = _candidates(p)
    for candidate in (lexical, real):
        if _system_denied(candidate):
            return Verdict(False, "target_denied")
        if hermes_file_kind is not None:
            if hermes_file_kind not in HERMES_FILE_KINDS:
                return Verdict(False, "target_denied")
            if not _in_session_area(candidate, hermes_file_kind, cfg) or _hermes_credential(candidate, cfg):
                return Verdict(False, "target_denied")
            continue
        if _target_denied(candidate, cfg):
            return Verdict(False, "target_denied")
    if hermes_file_kind is not None:
        return _OK
    if not (recorded or local_choice):
        roots = [Path(os.path.realpath(r)) for r in cfg.allow_roots]
        if not under_any(real, roots, case_insensitive=cfg.case_insensitive):
            return Verdict(False, "not_allowed_root")
    return _OK


# ---------------------------------------------------------------------------------------------------------
# Tree manifests and git pathspecs
# ---------------------------------------------------------------------------------------------------------

_TYPE_BITS = {"file": 0o100000, "dir": 0o040000, "symlink": 0o120000}
_ALLOWED_PERMS = {"file": {0o644, 0o755}, "dir": {0o644, 0o755}, "symlink": {0, 0o644, 0o755, 0o777}}


def _parse_mode(mode: object) -> int | None:
    if isinstance(mode, bool):
        return None
    if isinstance(mode, int):
        return mode if mode >= 0 else None
    if isinstance(mode, str) and re.fullmatch(r"[0-7]{1,7}", mode):
        return int(mode, 8)
    return None


def _link_target_inside(link_path: str, target: str) -> bool:
    """A received link target is relative and stays inside the tree however its components resolve (DESIGN
    §10.3). ``..`` may only lead the target: the directories of a received tree are real directories
    (``filetree`` refuses a link as a parent), so leading ``..`` climb exactly as counted from the link's directory,
    and the names after them only descend — through a link of the same tree at worst, whose own target obeys this
    rule. A ``..`` behind a name would resolve against what that name really is (``u/..`` with ``u -> ../..``).
    Refused as well: a component of only dots and spaces other than ``.``/``..`` (Windows drops trailing dots and
    spaces) and a ``.git`` component in any spelling (``paths.is_dotgit``)."""
    if not target or "\x00" in target or any(unicodedata.category(c) == "Cc" for c in target):
        return False
    if target.startswith(("/", "\\")) or re.match(r"^[A-Za-z]:", target):
        return False
    stack = [c for c in link_path.replace("\\", "/").split("/")[:-1] if c not in {"", "."}]
    descended = False
    for comp in target.replace("\\", "/").split("/"):
        if comp in {"", "."}:
            continue
        if comp == "..":
            if descended or not stack:
                return False
            stack.pop()
            continue
        if not comp.strip(". ") or is_dotgit(comp):
            return False
        descended = True
        stack.append(comp)
    return True


def check_tree_entry(entry: dict) -> Verdict:
    """Validate one tree-manifest entry from a peer (DESIGN §10.3, SEC 2.3): ``type`` ∈ file|dir|symlink, mode
    permission bits 0644 or 0755 (symlinks: 0644/0755/0777 or none), no setuid/setgid/sticky, type bits (when
    present, e.g. ``100644``) matching the type, a whole non-negative ``size`` (required for a file, optional for a
    directory or symlink), and a symlink target that is relative, stays inside the tree however its components
    resolve (``..`` only as leading components) and does not point into a ``.git`` directory in any
    spelling. The entry's own ``path`` is checked separately with ``paths.check_rel``."""
    if not isinstance(entry, dict):
        return Verdict(False, "special")
    kind = entry.get("type")
    if kind not in _TYPE_BITS:
        return Verdict(False, "special")
    mode = _parse_mode(entry.get("mode", 0 if kind == "symlink" else None))
    if mode is None:
        return Verdict(False, "special")
    type_bits = mode & 0o170000
    if type_bits and type_bits != _TYPE_BITS[kind]:
        return Verdict(False, "special")
    if mode & ~0o177777:
        return Verdict(False, "special")
    perm = mode & 0o7777
    if perm & 0o7000 or perm not in _ALLOWED_PERMS[kind]:
        return Verdict(False, "special")
    size = entry.get("size", None if kind == "file" else 0)  # a file's size is never assumed (success sweep G′)
    if isinstance(size, bool) or not isinstance(size, int) or size < 0:
        return Verdict(False, "special")
    if kind == "symlink":
        target, link_path = entry.get("target"), entry.get("path")
        if not isinstance(target, str) or not isinstance(link_path, str):
            return Verdict(False, "symlink")
        if not _link_target_inside(link_path, target):
            return Verdict(False, "symlink")
    return _OK


# Deprecated (W096, contract K-4): no caller since cluster E encodes pathspecs with ``gitops.encode_pathspec``.
# Kept because K0 changes only additively; new code must not use it.
def exclude_pathspecs(paths: Iterable[str]) -> tuple[str, ...]:
    """Deprecated — use ``gitops.encode_pathspec``. git pathspecs ``:(exclude,literal)<p>`` for repo-relative paths
    (sorted, unique). Paths with NUL, CR or LF raise ``PolicyDenied``."""
    out = set()
    for p in paths:
        if not isinstance(p, str) or not p or any(ch in p for ch in "\x00\r\n"):
            raise PolicyDenied("invalid path for a git pathspec", reason="special", path=repr(p)[:200])
        out.add(":(exclude,literal)" + p)
    return tuple(sorted(out))
