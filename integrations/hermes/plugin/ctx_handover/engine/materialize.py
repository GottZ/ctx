"""Workspace decisions, the journaled workspace transaction and the pack-item entry (layer L5, stdlib only).

``assess`` decides per plan item and destination how it materialises (DESIGN §8.6, §9.5–§9.7, §10.4): the
target denylist and allow-roots first (R19), then fresh / update / return / conflict ⇒ fresh at the fallback.
Local uncommitted changes are never overwritten (I5): a dirty repository, a foreign directory, a file, a changed
tree or anything an extra would write into without a local choice goes to a fresh directory instead.

Every fallback the transaction builds itself — a conflict PREPARE finds in update or return mode, a fresh
destination taken at c1 — comes from ``WorkspaceTxn._fallback`` = ``pathmap.fallback_dest`` with the target's
policy, the rule ``LocalTarget`` applies at negotiation (DESIGN §9.7, V35): the sibling ``<dest>-handover-<stamp>``
only under ``allow_roots``, else ``<workspace_root>/<basename>-handover-<stamp>`` (R29: the schema default is
``<HERMES_HOME>/handover-workspaces`` when it lies in the Hermes home). A destination outside ``allow_roots`` — a
return-trip origin, a recorded or typed path — never gets a fallback beside it (L3-F23): a conflict in PREPARE goes
under ``workspace_root``; at c1, where only a rename beside the destination is possible, a taken destination of
that kind ends the step (``dest_appeared``) instead.

``WorkspaceTxn`` runs one target job's workspace part: ``prepare_item`` (heavy, invisible: partial directories,
quarantined git objects, staged files), then ``commit_steps`` hands the conductor's commit op the c1 steps as
``(name, forward, inverse)`` in plan order, ``place_hermes_files`` the c3 pair; ``discard`` drops whatever was
prepared and not committed. Every sub-step is reported through ``journal(kind, step, data)``.

Crash resumption (contract X11): the caller journals ``snapshot()`` after PREPARE and after every c1/c3 step;
``WorkspaceTxn.restore`` rebuilds the transaction from the newest snapshot in another process. Every forward and
inverse step can run again after the process that ran it died at any point: a fresh directory or a staged extra
file is recognised by the ``(st_dev, st_ino)`` PREPARE recorded, a git update/return step leaves a marker in
``staging/ws-steps/`` before its first change, and a placed session file is recorded there before it is linked
in. A forward step that ran completely is only finished, a partial one is undone and run again, and an inverse
touches only what this job put there.

PREPARE is repeatable the same way (L3-F08: a target restarted in TARGET_PREPARING prepares the job again): the
partial directory of a fresh item and the staged file of an extra file are recorded in ``staging/ws-steps/`` before
they exist (with the parent directories PREPARE creates for them) and with their ``(st_dev, st_ino)`` right after;
a tree update records its destination. A later PREPARE of the job drops what an earlier one left and prepares
again; what the records do not name is never touched (``ConflictError(kind=partial_exists)``). ``discard`` drops
the recorded leftovers also when no snapshot names them (the abort of a job whose PREPARE was cut short).

``map_state_of`` is the one producer of ``MapRow.state`` (contract X09); ``pack_plan_item`` the one entry the
source's orchestration packs a plan item through (contract X12).
"""

from __future__ import annotations

import contextlib
import hashlib
import json
import os
import re
import shutil
import stat
import time
from collections.abc import Callable, Collection, Mapping, Sequence
from dataclasses import dataclass, field, replace
from datetime import datetime
from pathlib import Path

from . import companions, exchange, filetree, gitapply, gitpack, newfolder, pathmap
from .contracts import BlockSink
from .errors import BadRequest, ConflictError, HandoverError, InsufficientStorage, PayloadTooLarge, PolicyDenied
from .gitops import (
    DOC_LIST_CAP,
    Git,
    GitProbe,
    add_unsent,
    dec_path,
    enc_path,
    git_dirs,
    is_sha,
    iter_object,
    name_report,
    object_manifest,
    partial_exists,
    put_left,
    read_left,
    sha256_file,
    undo_failed,
    worktree_state,
)
from .ignore import IgnoreMatcher
from .model import (
    Conflict,
    DestMode,
    EnvFacts,
    GitState,
    ItemKind,
    MapRow,
    NotTransferred,
    PlanItem,
    TargetDecision,
)
from .paths import DEFAULT_WORKSPACE_SPEC, PlatformRules
from .policy import (
    HERMES_FILE_KINDS,
    PolicyConfig,
    SourceCheckCache,
    check_session_file,
    check_source_file,
    check_target_dest,
)

SNAPSHOT_VERSION = 2
"""``snapshot()`` format; ``restore`` reads 1 (no identities) and 2."""
STEP_DIR = "ws-steps"
"""Staging subdirectory of the transaction's durable step records (with ``quarantine/``, ``git-tmp/``,
``tree-backup/``)."""
_NEW_FOLDER = (DestMode.FRESH, DestMode.NO_CHECKOUT)


def _never() -> bool:
    return False


@dataclass(frozen=True)
class Assessment:
    """How an item lands at a destination (INTERFACES §4.3)."""

    mode: DestMode
    conflict: Conflict | None
    git_have: tuple[str, ...]
    need_bytes: int
    warnings: tuple[str, ...]


def fallback_dest(dest: str, now: float | None = None) -> str:
    """The bare sibling name ``<dest>-handover-<YYYYmmdd-HHMMSS>`` without any root or policy check — kept for callers
    that hand ``assess`` a fallback of their own (tests). The transaction never uses it: its fallbacks come from
    ``WorkspaceTxn._fallback`` (``pathmap.fallback_dest``, L3-F23)."""
    stamp = time.strftime("%Y%m%d-%H%M%S", time.localtime(now if now is not None else time.time()))
    return f"{str(dest).rstrip('/')}-handover-{stamp}"


def _need(item: PlanItem) -> int:
    est = max(0, int(item.size_estimate))
    return est * 3 if item.kind is ItemKind.GIT_REPO else est * 2


# ---------------------------------------------------------------------------------------------------------
# Workspace-map row state (contract X09, DESIGN §9.8)
# ---------------------------------------------------------------------------------------------------------

_GIT_STATE_KEYS = ("head", "index_tree", "worktree_tree", "branch", "exclude_pathspecs")


def _is_fingerprint(value: object) -> bool:
    return isinstance(value, Mapping) and isinstance(value.get("files"), Mapping)


def tree_fingerprint_of(row_state: Mapping | None) -> dict | None:
    """The file-tree fingerprint of a map row's ``state``: ``{"tree": fp}`` (contract X09) or a bare fingerprint
    (rows written before X09); None for anything else."""
    if not isinstance(row_state, Mapping):
        return None
    inner = row_state.get("tree")
    if _is_fingerprint(inner):
        return dict(inner)
    if _is_fingerprint(row_state):
        return dict(row_state)
    return None


def _git_fields(state: object) -> dict | None:
    if isinstance(state, GitState):
        return {k: getattr(state, k) for k in _GIT_STATE_KEYS}
    if not isinstance(state, Mapping):
        return None
    nested = state.get("git")
    if isinstance(nested, Mapping):  # the nested form A wrote in layer 1: {"git": GitState, "branch": …}
        fields = dict(nested)
        if fields.get("branch") is None and state.get("branch") is not None:
            fields["branch"] = state.get("branch")
        return fields
    if "index_tree" in state or "worktree_tree" in state:
        return dict(state)
    return None


def _flat_git(fields: Mapping, branch: str | None) -> dict:
    head = fields.get("head") or ""
    index_tree, worktree_tree = fields.get("index_tree"), fields.get("worktree_tree")
    if not (is_sha(index_tree) and is_sha(worktree_tree)) or (head and not is_sha(head)):
        raise BadRequest("git state without valid tree ids", field="state")
    ref = branch if branch is not None else fields.get("branch")
    if ref is not None and not isinstance(ref, str):
        raise BadRequest("git state branch must be a string", field="state.branch")
    excl = fields.get("exclude_pathspecs") or ()
    if isinstance(excl, str) or not all(isinstance(x, str) for x in excl):
        raise BadRequest("git state exclusions must be strings", field="state.exclude_pathspecs")
    return {
        "head": head,
        "index_tree": index_tree,
        "worktree_tree": worktree_tree,
        "branch": ref,
        "exclude_pathspecs": list(excl),
    }


def map_state_of(state: GitState | Mapping | None, branch: str | None = None) -> dict | None:
    """``MapRow.state`` of a workspace item — the one producer for ``out`` rows (source, r3) and ``in`` rows
    (target, c7) (contract X09, DESIGN §9.8).

    Git: a ``GitState``, its wire form or the nested ``{"git": …, "branch": …}`` form ⇒ flat
    ``{"head", "index_tree", "worktree_tree", "branch", "exclude_pathspecs"}`` (``branch`` overrides when given).
    File tree: a fingerprint (``filetree.pack_tree``, ``TreeApplyState.fingerprint``) or ``{"tree": fp}`` ⇒
    ``{"tree": fp}``. None ⇒ None. Idempotent.
    ``BadRequest`` (``field=state…``) for anything else."""
    if state is None:
        return None
    fp = tree_fingerprint_of(state) if isinstance(state, Mapping) else None
    if fp is not None:
        return {"tree": fp}
    fields = _git_fields(state)
    if fields is None:
        raise BadRequest("not a workspace state", field="state")
    return _flat_git(fields, branch)


_SAVED_WHILE_PACKED = (
    "a file was saved here while an older version of the plugin handed the folder over, so the other machine may have "
    "the version before"
)
ANOTHER_COPY = (
    "the other machine cannot say that its folder is the copy that belongs to this one (it was replaced or restored "
    "there, handed over more than once, or last handed over by an older version of the plugin)"
)


AN_OLDER_ONE = "a later copy of the same folder came here before, and this one was packed earlier"


def _landed_mode(ack: object, dest: str) -> str | None:
    """The mode the receiving machine named for ``dest`` in its answer (``CommitAck.dests``, as the ledger keeps it)."""
    dests = ack.get("dests") if isinstance(ack, Mapping) else None
    for entry in dests if isinstance(dests, (list, tuple)) else ():
        if isinstance(entry, (list, tuple)) and len(entry) == 3 and entry[1] == dest:
            return str(entry[2])
    return None


def older_out_state(row: MapRow, ack: object, held_since: float | None) -> dict:
    """What the ``out`` row of a plugin before 0.1.9 leaves open, from the hold its handover left in the ledger
    (``ack``: the answer of the receiving machine, ``held_since``: when the session was locked, before anything was
    packed). Fields for ``MapRow.state``; none when the row says it itself or nobody knows.

    * git: ``checked_out`` — False when the repository arrived without its files (``DestMode.NO_CHECKOUT``).
    * folder: ``unsure`` — such a row was read from the disk after packing (``files`` without ``packed``), so a file
      saved in between is in it as it was afterwards, and nobody knows that an older one travelled. The time a file was
      last touched at all (ctime) shows also one that was put there with an older time of its own."""
    state = row.state or {}
    fp = tree_fingerprint_of(state)
    if fp is None:
        mode = None if "checked_out" in state else _landed_mode(ack, row.remote_path)
        return {"checked_out": mode != DestMode.NO_CHECKOUT.value} if mode is not None else {}
    if fp.get("packed"):
        return {}
    if held_since is None:
        return {"unsure": _SAVED_WHILE_PACKED}
    since = int((float(held_since) - _MTIME_SLACK_S) * 1e9)
    for key, entry in fp["files"].items():
        touched = int(entry[2])
        with contextlib.suppress(OSError):
            touched = max(touched, filetree.touched_ns(Path(row.local_path), key))
        if touched >= since:
            return {"unsure": _SAVED_WHILE_PACKED}
    return {}


def same_state(a: MapRow, b: MapRow) -> bool:
    """Do two rows of one folder describe the same content, as far as it travelled?"""
    trees = [tree_fingerprint_of(r.state) for r in (a, b)]
    if None not in trees:
        files = [{key: (f[0], f[1], f[3]) for key, f in t["files"].items()} for t in trees]
        return files[0] == files[1]
    states = [git_state_of(r.state) for r in (a, b)]
    if None in states:
        return False
    parts = [(s.head, s.index_tree, s.worktree_tree, frozenset(s.exclude_pathspecs)) for s in states]
    return parts[0] == parts[1]


def older_in_state(row: MapRow, ack: object) -> bool | None:
    """``checked_out`` of an ``in`` row that a plugin before 0.1.9 wrote, from this host's own answer to the sender."""
    return False if _landed_mode(ack, row.local_path) == DestMode.NO_CHECKOUT.value else None


_MTIME_SLACK_S = 2.0
"""The coarsest file times (FAT) come in steps of two seconds."""


def git_state_of(row_state: Mapping | None) -> GitState | None:
    """The ``GitState`` of a map row's ``state`` (every form ``map_state_of`` accepts), or None when the row holds
    no usable git state (a reader never raises: no state means no return mode)."""
    fields = _git_fields(row_state)
    if fields is None:
        return None
    try:
        flat = _flat_git(fields, None)
    except BadRequest:
        return None
    return GitState(
        head=flat["head"],
        index_tree=flat["index_tree"],
        worktree_tree=flat["worktree_tree"],
        branch=flat["branch"],
        exclude_pathspecs=tuple(flat["exclude_pathspecs"]),
    )


def _doubt(out_row: MapRow | None, in_state: Mapping | None = None) -> str | None:
    """Why the state a return or an update starts from may not be what the other machine has (``unsure``)."""
    state = out_row.state if out_row is not None and out_row.state else in_state
    said = state.get("unsure") if isinstance(state, Mapping) else None
    return said if isinstance(said, str) else None


def assess(
    item: PlanItem,
    dest: str,
    *,
    git: Git,
    probe: GitProbe,
    out_row: MapRow | None,
    tree_fingerprint: dict | None,
    target_facts: EnvFacts,
    fallback: Callable[[str], str],
    tmp: Path,
    cfg: PolicyConfig,
    recorded: bool,
    local_choice: bool,
) -> Assessment:
    """Decide fresh / update / return / conflict for ``item`` at ``dest`` (see module docstring).

    ``policy.check_target_dest`` runs first: a denied destination ⇒ conflict ``not_allowed`` with a fallback under
    ``workspace_root``. ``recorded`` = the destination comes from this host's own workspace map (return trip);
    ``local_choice`` = typed on this host. ``out_row`` is this host's ``out`` row for the destination (return
    mode); ``tree_fingerprint`` the plugin's last write there (tree update mode; the ``in`` row's state in either
    form ``tree_fingerprint_of`` reads). ``need_bytes`` counts bytes on the destination's filesystem (W023)."""
    d = Path(dest)
    need = _need(item)
    warnings: list[str] = []

    def conflict(kind: str, detail: str, alt: str | None = None) -> Assessment:
        return Assessment(DestMode.FRESH, Conflict(kind, detail, alt or fallback(dest)), (), need, tuple(warnings))

    doubt = _doubt(out_row, tree_fingerprint)
    verdict = check_target_dest(d, cfg, recorded=recorded, local_choice=local_choice)
    if not verdict.allowed:
        root = Path(target_facts.workspace_root or (cfg.allow_roots[0] if cfg.allow_roots else cfg.home))
        alt = str(root / (d.name or "workspace"))
        if os.path.lexists(alt):
            alt = fallback(alt)
        return conflict("not_allowed", f"destination not allowed ({verdict.reason})", alt)
    if item.kind in (ItemKind.EXTRA_FILE, ItemKind.EXTRA_DIR) and not (recorded or local_choice):
        return conflict("remote_extra", "extras land at their path only through a local map or the return trip")
    if not os.path.lexists(d):
        # the folder is this machine's own: a log beside a database that is not the one it was written for destroys it
        names = [os.fsencode(d.name)] if item.kind is ItemKind.EXTRA_FILE else []
        partner = next((p for _, near in companions.beside(d.parent, names) for p in near), None)
        if partner is not None:
            what = f"{os.fsdecode(partner)[:200]!r} lies beside the destination and makes one database with the file"
            return conflict("exists_file", what)
        return Assessment(DestMode.FRESH, None, (), need, tuple(warnings))
    st = os.lstat(d)
    if stat.S_ISLNK(st.st_mode):
        return conflict("not_ours", "the destination is a symbolic link")
    if not stat.S_ISDIR(st.st_mode):
        if item.kind is ItemKind.EXTRA_FILE and stat.S_ISREG(st.st_mode):
            return conflict("exists_file", "a different file may exist at the destination")
        return conflict("exists_file", "a file exists at the destination")
    if item.kind is ItemKind.EXTRA_FILE:
        return conflict("exists_file", "a directory exists at the destination")
    try:
        empty = not any(os.scandir(d))
    except OSError:
        return conflict("not_ours", "the destination cannot be read")
    if empty:
        return Assessment(DestMode.FRESH, None, (), need, tuple(warnings))
    if item.kind is ItemKind.GIT_REPO:
        top = probe.toplevel(str(d))
        if top is None or os.path.realpath(top) != os.path.realpath(d):
            return conflict("not_ours", "the destination holds other content")
        roots = set(probe.root_commits(str(d)))
        theirs = set(item.git.root_commits) if item.git else set()
        out_state = git_state_of(out_row.state) if out_row is not None and out_row.direction == "out" else None
        if out_state is not None and (out_row.state or {}).get("checked_out") is False:
            return conflict("dirty", "its files were never put in place on the other machine")
        if doubt:
            return conflict("dirty", doubt)
        if not (roots & theirs) and out_state is None:
            return conflict("foreign", "a different repository is at the destination")
        if out_state is not None:
            now = worktree_state(git, str(d), out_state.exclude_pathspecs, tmp)
            if (now.head, now.index_tree, now.worktree_tree) == (
                out_state.head,
                out_state.index_tree,
                out_state.worktree_tree,
            ):
                return Assessment(DestMode.RETURN, None, probe.ref_tips(str(d)), need, tuple(warnings))
            return conflict("dirty", "the repository changed since it was handed over")
        clean, why = probe.status_clean(str(d))
        if not clean:
            return conflict("dirty", why or "uncommitted changes at the destination")
        return Assessment(DestMode.UPDATE, None, probe.ref_tips(str(d)), need, tuple(warnings))
    fp = tree_fingerprint_of(tree_fingerprint)
    mode = DestMode.UPDATE
    out_fp = tree_fingerprint_of(out_row.state) if out_row is not None and out_row.direction == "out" else None
    if out_fp is not None:
        fp, mode = out_fp, DestMode.RETURN
    if not fp:
        return conflict("not_ours", "the destination holds content the plugin did not write")
    if doubt:
        return conflict("foreign", doubt)
    same, why = filetree.matches_fingerprint(d, dict(fp.get("files") or {}), held=filetree.held_back(fp))
    if not same:
        return conflict("foreign", f"the destination changed since the plugin wrote it ({why})")
    return Assessment(mode, None, (), need, tuple(warnings))


# ---------------------------------------------------------------------------------------------------------
# Workspace transaction
# ---------------------------------------------------------------------------------------------------------

_DISK_MARGIN = 1.1


class _JobRoom:
    """The room one job's workspace items take at the target (H11, R28; DESIGN §10.2: ``max_total_gb`` per job).
    ``max_bytes`` (``cfg.max_total_bytes``) caps the declared bytes of all items together — each item's own check
    (``filetree.check_room``, ``gitapply._precheck``) compares the same quantity per item — and the bytes they write
    × 1.1 must fit the free space each file system had when the job first measured it: measured once, so items that
    each fit the space the ones before them left cannot fill the disk together.

    ``check`` is handed to the item functions, which call it right before an item writes its first byte; it only
    checks. ``settle`` counts the item once it is prepared, so an update that fell back to a fresh directory (checked
    twice) counts once; ``reset`` drops what an item that failed had checked."""

    def __init__(self, max_bytes: int):
        self.max_bytes = int(max_bytes)
        self.declared = 0
        self._free: dict[int, int] = {}  # st_dev -> free bytes when the job first measured it
        self._writes: dict[int, int] = {}  # st_dev -> bytes the job's prepared items write there
        self._pending: tuple[int, int, int] | None = None

    def check(self, declared: int, where: Path, write: int, what: str) -> None:
        total = self.declared + int(declared)
        if total > self.max_bytes:
            raise PayloadTooLarge(
                "the handed-over folders and files together are larger than the max_total_gb setting on the "
                f"receiving machine allows (stopped before writing a {what})",
                bytes=total,
                max_bytes=self.max_bytes,
                item_bytes=int(declared),
            )
        probe = Path(where)
        while not probe.exists() and probe != probe.parent:
            probe = probe.parent
        dev = os.stat(probe).st_dev
        free = self._free.get(dev)
        if free is None:
            free = self._free[dev] = shutil.disk_usage(probe).free
        need = int((self._writes.get(dev, 0) + int(write)) * _DISK_MARGIN)
        if need > free:
            raise InsufficientStorage(
                f"not enough free space for the handed-over folders and files (stopped before writing a {what})",
                need_bytes=need,
                free_bytes=free,
                path=str(probe),
            )
        self._pending = (int(declared), dev, int(write))

    def settle(self) -> None:
        if self._pending is not None:
            declared, dev, write = self._pending
            self.declared += declared
            self._writes[dev] = self._writes.get(dev, 0) + write
        self._pending = None

    def reset(self) -> None:
        self._pending = None


@dataclass
class _Prepared:
    item_id: str
    kind: str
    mode: DestMode
    dest: Path
    pack_item: dict
    state: object
    created_parents: list[Path] = field(default_factory=list)
    final: Path | None = None
    committed: bool = False
    ident: tuple[int, int] | None = None
    """``(st_dev, st_ino)`` of the partial directory (fresh) or the staged temp file (extra) at PREPARE: a rename or
    link keeps it, so a resumed step recognises its own result at the destination or the fallback."""


def _ident(path: Path | None) -> tuple[int, int] | None:
    if path is None:
        return None
    try:
        st = os.lstat(path)
    except OSError:
        return None
    return st.st_dev, st.st_ino


def _same(path: Path | None, ident: tuple[int, int] | None) -> bool:
    return ident is not None and path is not None and _ident(path) == tuple(ident)


def _lies_at(path: Path, ident: tuple[int, int] | None) -> bool:
    """``_same`` where a wrong "no" would count (``companions.seen``)."""
    found = companions.seen(path) if ident is not None else None
    return found is not None and (found.st_dev, found.st_ino) == tuple(ident)


def _drop_path(path: Path) -> None:
    """Remove a partial directory (its whole tree, no symlink followed) or a staged file of this job."""
    if stat.S_ISDIR(os.lstat(path).st_mode):
        shutil.rmtree(path)
    else:
        os.unlink(path)


_PATH_IN = {"staged:": "dest", "partial:": "path", "c3:": "target", "c3dir:": "dir"}
"""The path a record of that name has to have."""


def _whole(record: object) -> bool:
    """Has it what ``_StepLog.put`` was given, each field of its kind? Somebody can have changed it."""
    if not isinstance(record, dict) or not isinstance(name := record.get("name"), str):
        return False
    paths, parents = [record.get(_PATH_IN[at]) for at in _PATH_IN if name.startswith(at)], record.get("parents")
    if not isinstance(parents, list | None) or not isinstance(record.get("told", ""), str):
        return False
    paths += [record["at"]] if "at" in record else []
    if any(type(record.get(number)) not in (int, type(None)) for number in ("dev", "ino")):
        return False
    try:
        return all("\0" not in dec_path(path) for path in [*paths, *(parents or ())])
    except (TypeError, AttributeError, ValueError):
        return False


class _StepLog:
    """Durable records of the transaction under ``staging/ws-steps/`` (0700 directory, 0600 files, fsynced): a
    marker per git update/return step written before its first change, one record per session file before it is
    linked in and per directory created for one."""

    def __init__(self, staging: Path):
        self.root = Path(staging) / STEP_DIR

    def _path(self, name: str) -> Path:
        return self.root / (hashlib.sha256(name.encode("utf-8", "surrogateescape")).hexdigest()[:40] + ".json")

    def beside(self, name: str) -> Path:
        """Where something that is too long for a record is written. It is none (``items``)."""
        return self._path(name).with_suffix(".long")

    def put(self, name: str, data: dict) -> None:
        self.root.mkdir(parents=True, exist_ok=True, mode=0o700)
        path = self._path(name)
        tmp = path.with_suffix(".tmp")
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0), 0o600)
        try:
            os.write(fd, json.dumps({"name": name, **data}, sort_keys=True).encode("utf-8"))
            os.fsync(fd)
        finally:
            os.close(fd)
        os.replace(tmp, path)
        exchange.fsync_dir(self.root)

    def _read(self, path: Path) -> dict | None:
        """The record at ``path``; None only when it does not exist. A record that exists but cannot be read, or is
        damaged, is no "step never began" (a git step would rerun without its resume check): ``ConflictError`` with
        ``needs_attention``."""
        try:
            with open(path, "rb") as fh:
                data = json.loads(fh.read(1024 * 1024))
        except FileNotFoundError:
            return None
        except (OSError, ValueError, RecursionError) as exc:
            raise ConflictError(
                f"unreadable workspace step record {path}: {exc}",
                kind="step_record",
                needs_attention=True,
                path=str(path),
            ) from exc
        if not _whole(data):
            raise ConflictError(
                f"malformed workspace step record {path}", kind="step_record", needs_attention=True, path=str(path)
            )
        return data

    def get(self, name: str) -> dict | None:
        data = self._read(self._path(name))
        return data if data is not None and data["name"] == name else None

    def drop(self, name: str) -> None:
        with contextlib.suppress(FileNotFoundError):
            os.unlink(self._path(name))

    def items(self, prefix: str) -> list[dict]:
        """Every record whose name starts with ``prefix`` (sorted by name)."""
        out = []
        try:
            entries = sorted(os.listdir(self.root))
        except FileNotFoundError:  # no record yet; an unreadable directory is no "no records"
            return out
        for entry in entries:
            if not entry.endswith(".json"):
                continue
            data = self._read(self.root / entry)
            if data is not None and data["name"].startswith(prefix):
                out.append(data)
        return sorted(out, key=lambda d: d["name"])


def only_copies(staging: Path) -> list[Path]:
    """What of the destinations of a job that did not finish lies only in its staging folder: files moved aside
    (``tree-backup``), the versions from before of files changed since (``git-tmp/…/before``), and the objects of a
    repository that a step left half done. Nothing of a finished job is one: there they are the replaced versions."""
    staging = Path(staging)
    found = [p for item in _entries(staging / "tree-backup") for p in _entries(item)]
    found = [p for p in found if not exchange.never_whole(os.fsencode(p))]
    for item in _entries(staging / "git-tmp"):
        found += _entries(item / "before")
    try:
        half_done = _StepLog(staging).items("c1:")
    except ConflictError:  # a record nobody can read may be one
        return [*found, staging / STEP_DIR]
    for record in half_done:
        objects = staging / "git-tmp" / record["name"].removeprefix("c1:").removesuffix(":forward") / "out-objects"
        if record["name"].endswith(":forward") and objects.is_dir():
            found.append(objects)
    return found


_STAGED_HERE = frozenset({"assess", "git", "git-tmp", "quarantine", "recheck", "tree-backup", STEP_DIR})


def unknown_entries(staging: Path) -> list[Path]:
    """What else a staging folder has: of a job marked ``needs_attention`` it may be all that is left of something."""
    return [p for p in _entries(Path(staging)) if p.name not in _STAGED_HERE]


def files_named(lines: Sequence[str], most: int = 20) -> str:
    return ", ".join(lines[:most]) + (f" and {len(lines) - most} more" if len(lines) > most else "")


def backup_origins(snapshot: object) -> dict[str, str]:
    """``{file in the staging folder: the path it was moved away from}`` of a journaled ``WorkspaceTxn.snapshot``."""
    out: dict[str, str] = {}
    items = snapshot.get("items") if isinstance(snapshot, Mapping) else None
    for item in items or ():
        state = item.get("state") if isinstance(item, Mapping) and item.get("kind") == "tree" else None
        for origin, backup in (state or {}).get("backups") or ():
            out[dec_path(backup)] = dec_path(origin)
    return out


def _entries(folder: Path) -> list[Path]:
    try:
        return sorted(folder.iterdir())
    except (FileNotFoundError, NotADirectoryError):
        return []


class WorkspaceTxn:
    """One target job's workspace work (see module docstring). ``cfg``/``rules`` (additions with defaults) are
    the target's policy and path rules; ``now`` the clock for fallback names; ``workspace_root`` (additive) the
    job's configured ``Options.workspace_root`` — the root of every fallback outside ``allow_roots`` (``_fallback``);
    None = the schema default ``~/hermes-handover`` (R29-resolved)."""

    def __init__(
        self,
        job_id: str,
        staging: Path,
        git: Git,
        store,
        journal: Callable[[str, str, dict], None],
        *,
        cfg: PolicyConfig | None = None,
        rules: PlatformRules | None = None,
        now: Callable[[], float] = time.time,
        cancelled: Callable[[], bool] = _never,
        workspace_root: str | None = None,
    ):
        self.job_id = job_id
        self.workspace_root = workspace_root
        self.job6 = job_id[-6:].lower()
        self.staging = Path(staging)
        self.git = git
        self.store = store
        self.journal = journal
        self.cfg = cfg
        self.rules = rules or (cfg.platform_rules() if cfg is not None else None)
        self.now = now
        self.cancelled = cancelled
        self.items: list[_Prepared] = []
        self.skipped: list[NotTransferred] = []
        self.warnings: list[str] = []
        self._hermes_placed: list[Path] = []
        self._hermes_dirs: list[Path] = []
        self._steps = _StepLog(self.staging)
        self._room = _JobRoom(cfg.max_total_bytes if cfg is not None else filetree.DEFAULT_MAX_BYTES)

    # -- helpers ------------------------------------------------------------------------------------------

    def _require_cfg(self) -> PolicyConfig:
        if self.cfg is None:
            raise ValueError("WorkspaceTxn needs the target's PolicyConfig")
        return self.cfg

    def _partial_for(self, dest: Path, item_id: str) -> Path:
        name = f".ctxh-{self.job6}"
        if any(p.dest.parent == dest.parent for p in self.items):
            name += f"-{item_id[:8]}"
        return dest.parent / name

    def _ensure_parent(self, dest: Path) -> list[Path]:
        created: list[Path] = []
        missing = []
        cur = dest.parent
        while not cur.exists():
            missing.append(cur)
            cur = cur.parent
        for d in reversed(missing):
            os.mkdir(d, 0o777)
            created.append(d)
        return created

    def _fallback(self, dest: Path, *, later: float = 0.0) -> Path:
        """Where an item goes when ``dest`` cannot take it — the one rule of every fallback this transaction builds
        (L3-F23): ``pathmap.fallback_dest`` with this host's policy (home, Hermes home and root, denylist), the rule
        ``LocalTarget`` uses at negotiation (DESIGN §9.7, V35, R19, R29). ``<dest>-handover-<stamp>`` while that
        sibling lies under ``allow_roots`` and passes the target check, else ``<workspace_root>/<basename>-handover-
        <stamp>``; ``later`` seconds move the stamp (the fallback of a fallback)."""
        cfg = self._require_cfg()
        return Path(
            pathmap.fallback_dest(
                str(dest),
                now=datetime.fromtimestamp(self.now() + later),
                workspace_root=self.workspace_root or DEFAULT_WORKSPACE_SPEC,
                allow_roots=tuple(str(r) for r in cfg.allow_roots),
                cfg=cfg,
            )
        )

    def _c1_fallback(self, dest: Path, *, later: float = 0.0) -> Path | None:
        """The fallback of a fresh item whose destination is taken when c1 renames (``gitapply.commit_fresh``,
        ``filetree.commit``): ``_fallback(dest)`` when it lies in ``dest``'s directory — the partial sits there, so
        only that rename needs no new parent and stays on one file system. Beyond it (a destination outside
        ``allow_roots``: ``_fallback`` answers under ``workspace_root``) None — the step then ends with
        ``dest_appeared`` and nothing is written beside a destination the policy accepts only as recorded or typed."""
        fb = self._fallback(dest, later=later)
        return fb if fb.parent == dest.parent else None

    def _fresh_target(self, decision: TargetDecision) -> tuple[Path, Path | None]:
        cfg = self._require_cfg()
        dest = Path(decision.conflict.fallback_dest if decision.conflict else decision.dest)
        recorded = decision.reason in {"return-mapping", "user"} and decision.conflict is None
        verdict = check_target_dest(dest, cfg, recorded=recorded, local_choice=recorded)
        if not verdict.allowed:
            raise PolicyDenied(
                f"the destination {dest} is not allowed on the receiving machine ({verdict.reason})",
                reason="target_denied",
                path=str(dest),
            )
        return dest, self._c1_fallback(dest)

    def _check_fresh(self, dest: Path) -> None:
        verdict = check_target_dest(dest, self._require_cfg(), recorded=False, local_choice=False)
        if not verdict.allowed:
            raise PolicyDenied(
                f"the alternative folder {dest} is not allowed on the receiving machine ({verdict.reason})",
                reason="target_denied",
                path=str(dest),
            )

    def _prepare_git_fresh(
        self, item_id: str, dest: Path, fb: Path | None, pack_item: dict, *, alternates: Path | None = None
    ) -> _Prepared:
        cfg = self._require_cfg()
        partial = self._partial_for(dest, item_id)
        created = self._claim(partial, dest, item_id, "dir")
        try:
            state = gitapply.prepare_fresh(
                self.git,
                self.store,
                pack_item,
                partial,
                rules=self.rules,
                cfg=cfg,
                cancelled=self.cancelled,
                dest=dest,
                fallback=fb,
                qdir=self.staging / "quarantine" / item_id,
                alternates=alternates,
                claimed=True,
                room=self._room.check,
                record=self._steps.beside(f"laid:{item_id}"),
            )
        except BaseException:
            self._unclaim(partial, created)
            raise
        return _Prepared(item_id, "git", state.mode, dest, pack_item, state, created, ident=_ident(state.partial))

    def _prepare_tree_fresh(self, item_id: str, dest: Path, fb: Path | None, pack_item: dict) -> _Prepared:
        cfg = self._require_cfg()
        partial = self._partial_for(dest, item_id)
        created = self._claim(partial, dest, item_id, "dir")
        try:
            state = filetree.prepare_fresh(
                self.store,
                pack_item["manifest"],
                partial,
                self.rules,
                self.cancelled,
                dest=dest,
                max_files=cfg.max_files,
                fallback=fb,
                claimed=True,
                max_bytes=cfg.max_total_bytes,
                room=self._room.check,
                record=self._steps.beside(f"laid:{item_id}"),
            )
        except BaseException:
            self._unclaim(partial, created)
            raise
        self.skipped.extend(state.skipped)
        return _Prepared(item_id, "tree", DestMode.FRESH, dest, pack_item, state, created, ident=_ident(state.partial))

    @staticmethod
    def _remove_dirs(dirs: Sequence[Path]) -> None:
        for d in sorted(dirs, key=lambda p: -len(p.parts)):
            with contextlib.suppress(OSError):
                d.rmdir()

    # -- what PREPARE creates outside the staging (L3-F08) ------------------------------------------------

    @staticmethod
    def _record_name(path: Path) -> str:
        return "partial:" + enc_path(str(path))

    @staticmethod
    def _own_leftover(path: Path, rec: Mapping) -> bool:
        """Is what lies at ``path`` the thing this job's record names? Its recorded identity — or, when the process
        died between the record and the identity: an empty directory (``kind`` dir; nothing is written into a partial
        before its identity is recorded) or a regular file (``kind`` file, created ``O_EXCL`` after the record)."""
        if rec.get("ino") is not None:
            return _same(path, (rec.get("dev"), rec.get("ino")))
        try:
            st = os.lstat(path)
        except FileNotFoundError:
            return False
        if rec.get("kind") == "dir":
            return stat.S_ISDIR(st.st_mode) and not os.listdir(path)
        return rec.get("kind") == "file" and stat.S_ISREG(st.st_mode)

    def _claim(self, path: Path, dest: Path, item_id: str, kind: str) -> list[Path]:
        """Before PREPARE creates ``path`` beside ``dest`` (``kind`` dir: the partial directory, created here 0700;
        file: the staged extra file, created by the caller): what an earlier PREPARE of this job left there is
        dropped (its process died — a target restarted in TARGET_PREPARING, L3-F08); anything the records do not
        name raises ``partial_exists`` untouched. The record (path, the parents of ``dest`` this job creates) is
        durable before anything is created; the identity follows (``_identify``). Returns the parent directories
        this job created for ``dest`` — in this run or the earlier one — that exist."""
        name = self._record_name(path)
        rec = self._steps.get(name) or {}
        if os.path.lexists(path):
            if not rec or not self._own_leftover(path, rec):
                raise partial_exists(path, dest)
            _drop_path(path)
            self.journal("info", f"prepare:{item_id}", {"dropped": str(path)})
        missing = []
        cur = dest.parent
        while not cur.exists():
            missing.append(cur)
            cur = cur.parent
        missing.reverse()
        earlier = [Path(dec_path(x)) for x in rec.get("parents") or () if os.path.isdir(dec_path(x))]
        parents = earlier + [d for d in missing if d not in earlier]
        record = {"kind": kind, "path": enc_path(str(path)), "parents": [enc_path(str(d)) for d in parents]}
        self._steps.put(name, record)
        for d in missing:
            os.mkdir(d, 0o777)
        if kind == "dir":
            try:
                os.mkdir(path, 0o700)
            except FileExistsError:  # appeared since the check above: not ours
                self._steps.drop(name)
                self._remove_dirs(missing)
                raise partial_exists(path, dest) from None
            self._identify(path)
        return parents

    def _identify(self, path: Path) -> None:
        name = self._record_name(path)
        st = os.lstat(path)
        self._steps.put(name, {**(self._steps.get(name) or {}), "dev": st.st_dev, "ino": st.st_ino})

    def _unclaim(self, path: Path, parents: Sequence[Path]) -> None:
        """A PREPARE that failed after ``_claim``: its record goes once the path is gone; the parents it made go."""
        if not os.path.lexists(path):
            self._steps.drop(self._record_name(path))
        self._remove_dirs(parents)

    def _drop_recorded(self, landed: Collection[Path] = ()) -> None:
        """``discard`` of what the records name and no prepared item covers: partials and staged extra files of
        this job (by identity), the parents made for them, the staged files of tree updates (``filetree.drop_staged``
        with this job's tag). ``landed``: partials that were at their place, where somebody can have put something in
        them (``_drop_new_folder``): what is left of one is not deleted without a look."""
        covered = {p.dest for p in self.items if p.kind == "tree" and p.mode in (DestMode.UPDATE, DestMode.RETURN)}
        for rec in self._steps.items("staged:"):
            dest = Path(dec_path(rec["dest"]))
            if dest not in covered:
                with contextlib.suppress(OSError):
                    filetree.drop_staged(dest, str(rec.get("tag") or self.job6))
        for rec in self._steps.items("partial:"):
            path = Path(dec_path(rec["path"]))
            if os.path.lexists(path) and path not in landed and self._own_leftover(path, rec):
                with contextlib.suppress(OSError):
                    _drop_path(path)
            if not os.path.lexists(path):
                self._remove_dirs([Path(dec_path(x)) for x in rec.get("parents") or ()])

    # -- prepare ------------------------------------------------------------------------------------------

    def prepare_item(
        self,
        item: PlanItem,
        decision: TargetDecision,
        pack_item: dict,
        *,
        out_row: MapRow | None = None,
        in_row: MapRow | None = None,
    ) -> None:
        """PREPARE one item according to ``decision`` (DESIGN §3.4 step 1). Update/return attempts that turn out
        to conflict (dirty, diverged, changed since the handover, case collision) fall back to a fresh directory at
        the conflict's fallback. ``out_row`` is the map row whose state applies: the ``out`` row (return mode) or
        the ``in`` row with the tree fingerprint (tree update mode); ``in_row`` the ``in`` row in any case, which says
        what the other machine sent here before. The target's byte cap and free space hold for all items of the job
        together (``_JobRoom``, H11)."""
        self._room.reset()
        if decision.mode is DestMode.SKIP:
            self.journal("info", f"prepare:{item.item_id}", {"mode": "skip"})
            return
        kind = pack_item.get("kind")
        prepared: _Prepared
        if kind == "git_repo":
            prepared = self._prepare_git(item, decision, pack_item, out_row, in_row)
        elif kind == "file_tree":
            prepared = self._prepare_tree(item, decision, pack_item, out_row)
        elif kind == "extra_file":
            prepared = self._prepare_extra_file(item, decision, pack_item)
        else:
            raise PolicyDenied(f"unknown pack item kind {kind!r}", reason="special")
        self._room.settle()
        self.items.append(prepared)
        warnings = list(getattr(prepared.state, "warnings", ()) or ())
        self.warnings.extend(warnings)
        self.journal(
            "done",
            f"prepare:{item.item_id}",
            {"mode": prepared.mode.value, "dest": str(prepared.dest), "warnings": warnings},
        )

    def _prepare_git(self, item, decision, pack_item, out_row, in_row) -> _Prepared:
        cfg = self._require_cfg()
        before = git_state_of(in_row.state if in_row else None)
        received = before.worktree_tree if before is not None else None
        if decision.mode in (DestMode.UPDATE, DestMode.RETURN) and decision.conflict is None:
            dest = Path(decision.dest)
            try:
                if _doubt(out_row):
                    raise ConflictError(str(_doubt(out_row)), kind="dirty")
                if decision.mode is DestMode.RETURN:
                    out_state = git_state_of(out_row.state if out_row else None)
                    if out_state is None:
                        raise ConflictError(
                            "the receiving machine has no record of the repository as it was handed over, so it "
                            "cannot be updated in place",
                            kind="changed_since_handover",
                        )
                    state = gitapply.prepare_return(
                        self.git,
                        self.store,
                        pack_item,
                        dest,
                        out_state,
                        tmp=self.staging / "git-tmp" / item.item_id,
                        cfg=cfg,
                        cancelled=self.cancelled,
                        qdir=self.staging / "quarantine" / item.item_id,
                        rules=self.rules,
                        room=self._room.check,
                        received=received,
                        checked_out=(out_row.state or {}).get("checked_out"),
                    )
                else:
                    state = gitapply.prepare_update(
                        self.git,
                        self.store,
                        pack_item,
                        dest,
                        cfg=cfg,
                        cancelled=self.cancelled,
                        qdir=self.staging / "quarantine" / item.item_id,
                        rules=self.rules,
                        room=self._room.check,
                        tmp=self.staging / "git-tmp" / item.item_id,
                        received=received,
                    )
                return _Prepared(item.item_id, "git", state.mode, dest, pack_item, state)
            except ConflictError as exc:
                fb = self._fallback(dest)
                self.warnings.append(f"{dest}: {exc.message}; the copy went to a new folder instead: {fb}")
                self.journal("info", f"prepare:{item.item_id}", {"fallback": str(fb), "why": exc.details.get("kind")})
                self._check_fresh(fb)
                alt = None
                with contextlib.suppress(Exception):
                    alt = git_dirs(self.git, dest)[1] / "objects"
                return self._prepare_git_fresh(
                    item.item_id, fb, self._c1_fallback(fb, later=1), pack_item, alternates=alt
                )
        dest, fb = self._fresh_target(decision)
        return self._prepare_git_fresh(item.item_id, dest, fb, pack_item)

    def _prepare_tree(self, item, decision, pack_item, out_row) -> _Prepared:
        cfg = self._require_cfg()
        if decision.mode in (DestMode.UPDATE, DestMode.RETURN) and decision.conflict is None:
            dest = Path(decision.dest)
            fp = tree_fingerprint_of(out_row.state) if out_row is not None else None
            again = False
            try:
                if fp is None:
                    raise ConflictError(
                        "the receiving machine has no record of what the plugin last wrote to that folder",
                        kind="foreign",
                    )
                if _doubt(out_row):
                    raise ConflictError(str(_doubt(out_row)), kind="foreign")
                staged = "staged:" + enc_path(str(dest))
                again = self._steps.get(staged) is not None
                self._steps.put(staged, {"dest": enc_path(str(dest)), "tag": self.job6, "item": item.item_id})
                state = filetree.prepare_update(
                    self.store,
                    pack_item["manifest"],
                    dest,
                    fp,
                    self.rules,
                    self.staging / "tree-backup" / item.item_id,
                    self.cancelled,
                    tag=self.job6,
                    max_files=cfg.max_files,
                    max_bytes=cfg.max_total_bytes,
                    room=self._room.check,
                    left=read_left(self.store, pack_item),
                )
                self.skipped.extend(state.skipped)
                return _Prepared(item.item_id, "tree", decision.mode, dest, pack_item, state)
            except ConflictError as exc:
                if again:  # prepare_update removed what it staged, not what a run that died before it had staged
                    with contextlib.suppress(OSError):
                        filetree.drop_staged(dest, self.job6)
                self._steps.drop("staged:" + enc_path(str(dest)))
                fb = self._fallback(dest)
                self.warnings.append(f"{dest}: {exc.message}; the copy went to a new folder instead: {fb}")
                self.journal("info", f"prepare:{item.item_id}", {"fallback": str(fb), "why": exc.details.get("kind")})
                self._check_fresh(fb)
                return self._prepare_tree_fresh(item.item_id, fb, self._c1_fallback(fb, later=1), pack_item)
        dest, fb = self._fresh_target(decision)
        return self._prepare_tree_fresh(item.item_id, dest, fb, pack_item)

    def _prepare_extra_file(self, item, decision, pack_item) -> _Prepared:
        dest, _ = self._fresh_target(decision)
        obj = pack_item.get("object")
        content_sha = object_manifest(self.store, obj).sha256
        if os.path.lexists(dest):
            st = os.lstat(dest)
            if stat.S_ISREG(st.st_mode) and sha256_file(dest) == content_sha:
                return _Prepared(item.item_id, "extra", DestMode.SKIP, dest, pack_item, None)
            raise ConflictError(
                "a different file already exists at the destination", kind="exists_file", path=str(dest)
            )
        size = pack_item.get("size")
        if isinstance(size, bool) or not isinstance(size, int) or size < 0:
            raise BadRequest("extra file size must be a whole non-negative number", field="size")
        filetree.check_room(  # H11: the item, then the job (``_JobRoom``)
            size, dest.parent, max_bytes=self._require_cfg().max_total_bytes, what="file", room=self._room.check
        )
        temp = dest.parent / f".{dest.name}.ctxh-{self.job6}"
        created = self._claim(temp, dest, item.item_id, "file")
        entry = {
            "path": dest.name,
            "type": "file",
            "mode": pack_item.get("mode", "100644"),
            "size": size,
            "mtime_ns": int(pack_item.get("mtime_ns", 0)),
            "object": obj,
        }
        try:
            filetree._write_file(self.store, entry, temp, self.cancelled)
        except BaseException:
            self._unclaim(temp, created)
            raise
        self._identify(temp)
        return _Prepared(item.item_id, "extra", DestMode.FRESH, dest, pack_item, temp, created, ident=_ident(temp))

    # -- commit -------------------------------------------------------------------------------------------

    def commit_steps(self) -> list[tuple[str, Callable[[], None], Callable[[], None]]]:
        """The c1 steps in plan order: ``(name, forward, inverse)``. A forward step records the final
        destination (a fresh destination that appeared meanwhile ⇒ fallback) in the journal."""
        steps = []
        for p in self.items:
            if p.mode is DestMode.SKIP:
                continue
            steps.append((f"c1:{p.item_id}", self._forward(p), self._inverse(p)))
        return steps

    def _fresh_landed(self, p: _Prepared) -> Path | None:
        """Where an earlier run of this fresh/extra step put the prepared directory or file (identity check at the
        destination and the fallback), or None. ``PermissionError`` when nobody can say so."""
        fallback = getattr(p.state, "fallback", None)
        for cand in (p.final, p.dest, fallback):
            if cand is not None and _lies_at(cand, p.ident):
                return Path(cand)
        return None

    @staticmethod
    def _half_done(p: _Prepared) -> str:
        """The record of a git update/return step that began and neither ended nor was undone."""
        return f"c1:{p.item_id}:forward"

    def _forward(self, p: _Prepared) -> Callable[[], None]:
        def run() -> None:
            with filetree.kept_out(p.dest.parent if p.mode in _NEW_FOLDER else p.dest):
                put()

        def put() -> None:
            final: Path | None = None
            if p.kind in ("git", "tree") and p.mode in _NEW_FOLDER:
                partial = getattr(p.state, "partial", None)
                if p.ident is not None and partial is not None and not companions.there(partial):
                    final = self._fresh_landed(p)  # resumed: the rename happened in a process that died
                    if final is None:
                        raise ConflictError(
                            "the copy the handover had prepared is gone", kind="partial_missing", path=str(partial)
                        )
            if final is None and p.kind == "git":
                marker = self._half_done(p)
                resume = self._steps.get(marker) is not None
                try:
                    final = Path(
                        gitapply.commit(
                            self.git,
                            p.state,
                            p.pack_item,
                            mark=lambda: self._steps.put(marker, {}),
                            resume=resume,
                            tmp=self.staging / "git-tmp" / p.item_id,
                        )
                    )
                except HandoverError as exc:
                    if not exc.details.get("needs_attention"):  # nothing of the step is left in the repository
                        self._steps.drop(marker)
                    raise
                told = gitapply.left_elsewhere(self.git, p.state) if resume else None
                self.warnings.extend([told] if told else [])
            elif final is None and p.kind == "tree":
                final = Path(filetree.commit(p.state)["dest"])
                told = filetree.left_elsewhere(p.state)
                self.warnings.extend([told] if told else [])
            elif final is None:
                final = self._extra_forward(p)
            p.final, p.committed = Path(final), True
            self.journal("done", f"c1:{p.item_id}", {"dest": str(final), "mode": p.mode.value})

        return run

    def _ours_by_content(self, p: _Prepared, path: Path) -> bool:
        """A snapshot of format 1 carries no file identity: a file at ``path`` counts as this step's only when it is
        a regular file holding the packed content (never just because something exists there)."""
        if os.path.islink(path) or not os.path.isfile(path):
            return False
        return sha256_file(path) == object_manifest(self.store, p.pack_item.get("object")).sha256

    def _extra_forward(self, p: _Prepared) -> Path:
        temp: Path = p.state
        if not companions.there(temp):
            if _lies_at(p.dest, p.ident) or (p.ident is None and self._ours_by_content(p, p.dest)):
                return p.dest  # linked and the temp name removed by a process that died
            raise ConflictError("the file the handover had prepared is gone", kind="partial_missing", path=str(temp))
        try:
            os.link(temp, p.dest)
        except FileExistsError:
            if not os.path.samefile(temp, p.dest):
                raise ConflictError(
                    "a file appeared at the destination while the handover was in progress",
                    kind="dest_appeared",
                    path=str(p.dest),
                ) from None
        os.unlink(temp)
        return p.dest

    def _extra_inverse(self, p: _Prepared, final: Path) -> str | None:
        """Take the file back while it is the one of this step and holds what came. Its inode alone does not say so:
        somebody can have written to it, or made a new one that got the inode of the one that is gone. Returns what the
        user has to know of a file that stays."""
        temp: Path = p.state
        do = "it stays (delete it if you do not want it)"
        changed = f"{final} was changed or replaced after the handover had put it there: {do}"
        try:
            was = companions.stamp(final)
            if was is None:
                return None
            ident = p.ident or _ident(final)
            if not _same(final, ident):
                # with the staged name, and the step not done, it never got there: what lies there is somebody's
                return changed if p.committed or not os.path.lexists(temp) else None
            if not self._ours_by_content(p, final):
                return changed if p.ident is not None else None
            if not os.path.lexists(temp):
                os.link(final, temp)
            if companions.stamp(final) != was:  # since it was read
                os.unlink(temp)
                return changed
            os.unlink(final)
        except OSError as exc:
            why = f"Hermes cannot read it, or not change what is in {final.parent} ({exc.strerror or exc})"
        except HandoverError:
            why = "what came is not there any more to compare it with"
        else:
            return None
        return f"the handover could not take {final} back, because {why}: {do}"

    def _inverse(self, p: _Prepared) -> Callable[[], None]:
        def run() -> None:
            final = p.final or p.dest
            if p.kind in ("git", "tree") and p.mode in _NEW_FOLDER:
                with filetree.kept_out(final.parent, undo=True):
                    landed = self._fresh_landed(p) if p.ident is not None else final
                    told = None
                    if landed is not None:
                        p.final = final = landed
                        if p.kind == "git":
                            told = gitapply.rollback(self.git, replace(p.state, dest=final), p.pack_item)
                        else:
                            told = filetree.rollback(replace(p.state, dest=final))
                    elif p.committed and companions.there(final) and not self._put_aside(p):
                        told = newfolder.another(final)
                    self.warnings.extend([told] if told else [])
                    if told and _same(final, p.ident):
                        p.final = None  # it stays there: ``discard`` has nothing of it to look for
            elif p.kind == "git":
                # a rollback that was itself interrupted resets (partial); a first one merges, and resets what git
                # refuses to merge. Neither overwrites what someone changed in the repository since the forward step
                marker = f"c1:{p.item_id}:inverse"
                interrupted = self._steps.get(marker) is not None
                self._steps.put(marker, {})
                told = gitapply.rollback(self.git, replace(p.state, dest=final), p.pack_item, partial=interrupted)
                self.warnings.extend([told] if told else [])
                self._steps.drop(self._half_done(p))
            elif p.kind == "tree":
                told = filetree.rollback(replace(p.state, dest=final))
                self.warnings.extend([told] if told else [])
            else:
                told = self._extra_inverse(p, final)
                self.warnings.extend([told] if told else [])
            p.committed = False
            self.journal("done", f"c1-inverse:{p.item_id}", {"dest": str(final)})

        return run

    @staticmethod
    def _put_aside(p: _Prepared) -> bool:
        """Has the new folder left its place already (an undo that died after that)?"""
        partial = getattr(p.state, "partial", None)
        return partial is not None and (companions.there(partial) or companions.there(newfolder.going(partial)))

    def _stands(self, p: _Prepared) -> bool:
        """Is what this step did still there? A snapshot can be from before the undo, and the new folder be aside."""
        with contextlib.suppress(PermissionError):
            return p.committed and not self._put_aside(p)
        return p.committed

    def aside(self, said: str = "", *, waits: bool = False) -> list[str]:
        """The new folders that are not at their places now, under the hidden names they were prepared with
        (``newfolder.aside``), but for those that ``said`` names. For the end of a handover that does not drop them."""
        told = []
        for p in self.items:
            partial = getattr(p.state, "partial", None) if p.mode in _NEW_FOLDER else None
            if partial is None:
                continue
            names = [partial, newfolder.going(partial)]
            found, sure = [], True
            for at in names:
                try:
                    found += [[at]] if companions.there(at) else []
                except PermissionError:  # one whose step stands is at its place, as far as anybody knows
                    if at == partial and not p.committed:
                        found, sure = [names if p.final is not None else [partial]], False
                    break
            for at in found:
                if not re.search(re.escape(str(at[0])) + r"(?![\w.-])", said):
                    told.append(newfolder.aside(p.final or p.dest, *at, waits=waits, sure=sure))
        return told

    # -- HERMES files (c3) --------------------------------------------------------------------------------

    def place_hermes_files(self, files: Sequence[tuple[dict, Path]]) -> tuple[Callable[[], None], Callable[[], None]]:
        """c3 forward/inverse (DESIGN §6.11, §10.6): each ``(pack item, target path)`` — the path is built by the
        caller from kind and checked basename — is written with ``O_EXCL|O_NOFOLLOW`` only inside a session-file
        area of this host (``policy.check_target_dest(hermes_file_kind=…)``); an identical existing file counts as
        placed, a different one is skipped and reported. The inverse deletes what was placed.

        Both are repeatable (contract X11): before a file is linked in, its target and the identity of the
        written file are recorded under ``staging/ws-steps/``; a resumed forward step counts a target holding that
        identity as placed by this job, and the inverse removes exactly those targets (and the directories it
        created), also when the snapshot that names them was never journaled. A failing forward step undoes itself
        before the error propagates; an undo that fails too raises ``gitops.undo_failed`` (``needs_attention``)."""
        cfg = self._require_cfg()

        def forward() -> None:
            try:
                for pack_item, target in files:
                    self._place_one(cfg, pack_item, Path(target))
            except Exception as exc:
                try:
                    inverse()
                except Exception as undo:  # placed files stay in the session area: report it, never as untouched
                    where = files[0][1] if files else self.staging
                    raise undo_failed(exc, undo, path=Path(where).parent) from exc
                raise
            self.journal("done", "c3", {"placed": [str(p) for p in self._hermes_placed]})

        def inverse() -> None:
            recorded = set()
            for rec in self._steps.items("c3:"):
                target = Path(dec_path(rec["target"]))
                recorded.add(target)
                if _same(target, (rec.get("dev"), rec.get("ino"))):
                    os.unlink(target)
                self._steps.drop(rec["name"])
            for path in reversed(self._hermes_placed):
                if path not in recorded:  # snapshot of format 1: no records
                    with contextlib.suppress(FileNotFoundError):
                        os.unlink(path)
            self._hermes_placed.clear()
            dirs = list(self._hermes_dirs)
            for rec in self._steps.items("c3dir:"):
                dirs.append(Path(dec_path(rec["dir"])))
                self._steps.drop(rec["name"])
            self._remove_dirs(sorted(set(dirs)))
            self._hermes_dirs.clear()
            self.journal("done", "c3-inverse", {})

        return forward, inverse

    def _place_one(self, cfg: PolicyConfig, pack_item: dict, target: Path) -> None:
        kinds = [pack_item.get("hermes_kind")] if pack_item.get("hermes_kind") else list(HERMES_FILE_KINDS)
        allowed = any(
            check_target_dest(target, cfg, recorded=False, local_choice=False, hermes_file_kind=k).allowed
            for k in kinds
            if k in HERMES_FILE_KINDS
        )
        if not allowed:
            self.skipped.append(NotTransferred(str(target), "target_denied"))
            return
        obj = pack_item.get("object")
        want = object_manifest(self.store, obj).sha256
        name = "c3:" + enc_path(str(target))
        temp = target.parent / f".{target.name}.ctxh-{self.job6}"
        if os.path.lexists(target):
            rec = self._steps.get(name)
            if rec is not None and _same(target, (rec.get("dev"), rec.get("ino"))):
                if target not in self._hermes_placed:  # linked by a run of this step that died before its result
                    self._hermes_placed.append(target)
                with contextlib.suppress(FileNotFoundError):
                    os.unlink(temp)
                return
            same = stat.S_ISREG(os.lstat(target).st_mode) and sha256_file(target) == want
            if not same:
                self.skipped.append(NotTransferred(str(target), "exists"))
            return
        for d in self._ensure_parent(target):
            self._hermes_dirs.append(d)
            self._steps.put("c3dir:" + enc_path(str(d)), {"dir": enc_path(str(d))})
        with contextlib.suppress(FileNotFoundError):
            os.unlink(temp)
        fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0), 0o600)
        try:
            for raw in iter_object(self.store, obj, cancelled=self.cancelled):
                os.write(fd, raw)
            os.fsync(fd)
            st = os.fstat(fd)
        finally:
            os.close(fd)
        self._steps.put(name, {"target": enc_path(str(target)), "dev": st.st_dev, "ino": st.st_ino})
        try:
            os.link(temp, target)
        except FileExistsError:
            self.skipped.append(NotTransferred(str(target), "exists"))
            os.unlink(temp)
            self._steps.drop(name)
            return
        os.unlink(temp)
        self._hermes_placed.append(target)

    # -- snapshot / restore (crash recovery of the journaled commit op) ------------------------------------

    def snapshot(self) -> dict:
        """JSON-safe state of every prepared item and of the placed HERMES files; journal it after PREPARE and after
        each c1/c3 step so a new process can ``restore`` the transaction and continue in the journaled direction."""
        items = []
        for p in self.items:
            if p.kind == "git":
                state = gitapply.state_to_dict(p.state)
            elif p.kind == "tree":
                state = filetree.state_to_dict(p.state)
            else:
                state = enc_path(str(p.state)) if p.state is not None else None
            items.append(
                {
                    "item_id": p.item_id,
                    "kind": p.kind,
                    "mode": p.mode.value,
                    "dest": enc_path(str(p.dest)),
                    "pack_item": p.pack_item,
                    "state": state,
                    "created_parents": [enc_path(str(d)) for d in p.created_parents],
                    "final": enc_path(str(p.final)) if p.final is not None else None,
                    "committed": p.committed,
                    "ident": list(p.ident) if p.ident is not None else None,
                }
            )
        return {
            "v": SNAPSHOT_VERSION,
            "job_id": self.job_id,
            "items": items,
            "hermes_placed": [enc_path(str(x)) for x in self._hermes_placed],
            "hermes_dirs": [enc_path(str(x)) for x in self._hermes_dirs],
        }

    @classmethod
    def restore(
        cls,
        snapshot: dict,
        staging: Path,
        git: Git,
        store,
        journal: Callable[[str, str, dict], None],
        *,
        cfg: PolicyConfig | None = None,
        rules: PlatformRules | None = None,
        now: Callable[[], float] = time.time,
        cancelled: Callable[[], bool] = _never,
        workspace_root: str | None = None,
    ) -> WorkspaceTxn:
        """A transaction rebuilt from ``snapshot()`` in another process (same staging directory): its steps continue
        in the journaled direction and run only what is missing (module docstring). Reads formats 1 and 2."""
        if not isinstance(snapshot, dict) or snapshot.get("v") not in (1, SNAPSHOT_VERSION):
            raise BadRequest("unknown workspace snapshot format", field="snapshot.v")
        txn = cls(
            snapshot["job_id"],
            staging,
            git,
            store,
            journal,
            cfg=cfg,
            rules=rules,
            now=now,
            cancelled=cancelled,
            workspace_root=workspace_root,
        )
        for d in snapshot.get("items") or ():
            kind = d["kind"]
            if kind == "git":
                state = gitapply.state_from_dict(d["state"])
            elif kind == "tree":
                state = filetree.state_from_dict(d["state"])
            else:
                state = Path(dec_path(d["state"])) if d.get("state") is not None else None
            txn.items.append(
                _Prepared(
                    item_id=d["item_id"],
                    kind=kind,
                    mode=DestMode(d["mode"]),
                    dest=Path(dec_path(d["dest"])),
                    pack_item=d["pack_item"],
                    state=state,
                    created_parents=[Path(dec_path(x)) for x in d.get("created_parents") or ()],
                    final=Path(dec_path(d["final"])) if d.get("final") else None,
                    committed=bool(d.get("committed")),
                    ident=(int(d["ident"][0]), int(d["ident"][1])) if d.get("ident") else None,
                )
            )
        txn._hermes_placed = [Path(dec_path(x)) for x in snapshot.get("hermes_placed") or ()]
        txn._hermes_dirs = [Path(dec_path(x)) for x in snapshot.get("hermes_dirs") or ()]
        return txn

    # -- discard and results ------------------------------------------------------------------------------

    def discard(self) -> None:
        """Drop everything prepared and not committed (partials, staged files, quarantines, created parents) — also
        what a PREPARE that was cut short left without a snapshot naming it (``_drop_recorded``). ``ConflictError``
        (``needs_attention``) while the staging holds the only copy of a file of the destination: the caller keeps
        it. When permissions keep it from looking, the error says so (``reason`` ``permissions``), and the caller tries
        again. A new folder that has something of somebody's goes back to its place, and ``warnings`` names it, and one
        that could not be deleted."""
        for p in reversed(self.items):
            if self._stands(p):
                continue
            if p.kind == "git" and self._steps.get(self._half_done(p)) is not None:
                raise gitapply.half_done(p.state)
            if p.kind in ("git", "tree") and p.mode in _NEW_FOLDER:
                told = self._drop_new_folder(p)
                self.warnings.extend([told] if told else [])
            elif p.kind == "git":
                gitapply.discard(self.git, p.state)
            elif p.kind == "tree":
                filetree.discard(p.state, undo=False)
            elif p.state is not None:
                with contextlib.suppress(OSError):
                    os.unlink(p.state)
            self._remove_dirs(p.created_parents)
        with filetree.kept_out(self.staging):
            folders = [p for p in self.items if p.kind in ("git", "tree") and p.mode in _NEW_FOLDER]
            self._drop_recorded({p.state.partial for p in folders if p.final is not None})
        self.warnings.extend(self.aside("; ".join(self.warnings)))
        for sub in ("quarantine", "git-tmp", "tree-backup", STEP_DIR):
            shutil.rmtree(self.staging / sub, ignore_errors=True)
        self.journal("done", "discard", {})

    def _drop_new_folder(self, p: _Prepared) -> str | None:
        """Delete it, or put it back when something in it is not of the handover: ``discard`` tells the user, also when
        this process dies before. One that never was at its place has only what came."""
        if p.final is None:
            if p.kind == "git":
                gitapply.discard(self.git, p.state)
            else:
                filetree.discard(p.state)
            return None

        def tell(text: str, at: Path) -> None:
            with contextlib.suppress(OSError):  # a full disk does not keep the folder from its place
                self._steps.put(f"stays:{p.item_id}", {"told": text, "at": enc_path(str(at))})

        state = replace(p.state, dest=p.final)
        if p.kind == "git":
            told = gitapply.discard_landed(self.git, state, tell)
        else:
            told = filetree.discard_landed(state, tell)
        if told is None:  # a process that died can have put it back
            try:
                told = self._noted(p)
            except ConflictError:  # it has, and what it wrote down is damaged
                told = newfolder.unknown(p.final) if os.path.lexists(p.final) else None
        return told

    def _noted(self, p: _Prepared) -> str | None:
        """What a process that died has written down of the new folder, as long as something is where that says."""
        note = self._steps.get(f"stays:{p.item_id}") or {}
        with contextlib.suppress(PermissionError):
            if "at" in note and not companions.there(Path(dec_path(note["at"]))):  # 0.1.22 wrote down no place
                return None
        return note.get("told")

    def dests(self) -> list[tuple[str, str, DestMode]]:
        """``(item_id, destination, mode)`` per prepared item (the final path after commit)."""
        return [(p.item_id, str(p.final or p.dest), p.mode) for p in self.items]

    def map_states(self) -> dict[str, dict]:
        """Per item the ``MapRow.state`` of its ``in`` row after commit (``map_state_of``: git — the received state,
        flat; tree — ``{"tree": fingerprint}``). Single extra files have none."""
        out: dict[str, dict] = {}
        for p in self.items:
            if p.kind == "git":
                pi = p.pack_item
                head = pi.get("head") or {}
                state = map_state_of(
                    {
                        "head": head.get("commit") or "",
                        "index_tree": pi.get("index_tree"),
                        "worktree_tree": pi.get("worktree_tree"),
                        "branch": head.get("ref"),
                        "exclude_pathspecs": list(pi.get("exclude_pathspecs") or []),
                    }
                )
                # what comes from here later says of itself whether its files were ever there (``pack_plan_item``)
                state["checked_out"] = False if p.mode is DestMode.NO_CHECKOUT else pi.get("checked_out")
            elif p.kind == "tree":
                state = map_state_of(dict(p.state.fingerprint))
            else:
                continue
            if state is not None:
                folder, at = p.pack_item.get("folder"), p.pack_item.get("packed_at")
                if is_sha(folder):  # which one there it came from, and when (``_map_rows``)
                    state["from"] = folder
                if isinstance(at, (int, float)):
                    state["packed_at"] = at
                out[p.item_id] = state
        return out


# ---------------------------------------------------------------------------------------------------------
# Source side: one entry that packs a plan item (contract X12, DESIGN §9.1)
# ---------------------------------------------------------------------------------------------------------


@dataclass(frozen=True)
class PackedItem:
    """One packed plan item: ``doc`` is its pack-document item (``item_id`` included), ``state`` the ``MapRow.state``
    of the source's ``out`` row (``map_state_of`` form; None for single files)."""

    doc: dict
    state: dict | None
    excluded: tuple[NotTransferred, ...] = ()
    skipped: tuple[NotTransferred, ...] = ()
    warnings: tuple[str, ...] = ()


_LEFT_BEHIND = frozenset({"secret", "hermes", "symlink"})
"""Reasons a tree entry goes into the pack item's ``excluded`` list — the one the conductor reports as left behind
(report, note, status): secrets (also a linked file the bounded identity walk could not verify, R3-M2), Hermes'
own files and hard links to its credential stores (R3-L2), and links the policy keeps out of the tree with the links
through them (L3-F27). Everything else the scan leaves out (ignored, special, unreadable …) is listed as
``skipped``."""


def _listed(entries: Sequence[NotTransferred], what: str, warnings: list[str]) -> list[dict]:
    if len(entries) > DOC_LIST_CAP:
        warnings.append(f"{len(entries) - DOC_LIST_CAP} more {what} paths are not listed in the handover data")
    return [{"path": n.path, "why": n.why} for n in entries[:DOC_LIST_CAP]]


def _refused(item: PlanItem, kind: str, why: str) -> PackedItem:
    doc = {"item_id": item.item_id, "kind": kind, "object": None, "skipped": why}
    return PackedItem(doc, None, skipped=(NotTransferred(enc_path(item.source_path), why),))


def _pack_single(
    path: Path, store: BlockSink, cancelled: Callable[[], bool], cfg: PolicyConfig, cache: SourceCheckCache, **kind: str
) -> dict | str:
    try:
        return filetree.pack_file(path, store, cancelled, cfg=cfg, cache=cache, **kind)
    except PolicyDenied as exc:
        return str(exc.details.get("reason") or "special")
    except FileNotFoundError:
        return "missing"
    except OSError:
        return "symlink" if os.path.islink(path) else "unreadable"


def pack_plan_item(
    item: PlanItem,
    *,
    git: Git,
    store: BlockSink,
    cfg: PolicyConfig,
    workdir: Path,
    created_at: float,
    basis_candidates: Sequence[str] = (),
    force: bool = False,
    extra_ignore: Sequence[str] = (),
    hermes_home: str | os.PathLike | None = None,
    cancelled: Callable[[], bool] = _never,
    cache: SourceCheckCache | None = None,
    since: float | None = None,
    checked_out: bool | None = None,
    copy_of: Sequence[str] | None = None,
    folder: str | None = None,
    packed_at: float | None = None,
) -> PackedItem:
    """Pack one included plan item into ``store`` and build its pack-document item (DESIGN §9.1, §9.3, §9.6).

    * ``git_repo`` — ``gitpack.pack_repo`` in ``workdir`` (``staging/<job>/git/<item_id>``) against
      ``basis_candidates`` (the target's ``git_have``), item from ``gitpack.pack_item``: ``lfs_objects``,
      ``case_collisions``, ``ntfs_invalid``; ``state`` = the outgoing git state (R4).
    * ``file_tree`` and ``extra_dir`` — ``filetree.scan`` (ignore rules incl. ``extra_ignore``, the policy) and
      ``pack_tree``; one ``file_tree`` item with ``manifest``, ``entries``, ``bytes``, ``excluded`` (secrets,
      Hermes files, links left out: ``_LEFT_BEHIND``), ``skipped``, ``left`` (everything that is still here and was
      not sent, ``gitops.LeftOut``), ``case_collisions``, ``ntfs_invalid``; ``state`` = ``{"tree": fingerprint}``.
    * ``extra_file`` — the policy again (``check_source_file``, explicit, no link following), then
      ``filetree.pack_file`` (modes ``100644``/``100755``).
    * ``hermes_file`` — kind from ``PlanItem.hermes_kind``, the session-file check of planning again
      (``check_session_file``); ``rel`` relative to ``hermes_home`` (else the basename).

    Files are read through ``policy.open_source_file``: the policy judges the open file, not only its name. ``cache``:
    one look at the credential files for all single files of a pack. ``since``: when the folder last arrived here from
    the machine it goes to now (``gitpack.pack_repo``). ``checked_out``: False for a repository that arrived here, or
    where it came from, without its files (``DestMode.NO_CHECKOUT``): it travels with the item, because what is missing
    in it was not deleted by anybody; None when nobody knows. ``copy_of``: the handovers this folder took part in, as
    far as it is still the same folder (``local_source``); it travels too, so that the receiver does not take another
    copy of its project for the one that a row of its map is about. ``folder``: the folder in a word (a digest of what
    the file system knows it by), for a receiver that got an earlier copy in a file and has no handover to name;
    ``packed_at`` (this machine's clock) says which of two copies of it is the later one.
    A single file the policy refuses at pack time becomes ``{"item_id", "kind", "object": None, "skipped": why}``
    (the target skips it; the conductor reports it as left behind).

    Raises like ``gitpack.pack_repo`` (``CapabilityMissing`` for shallow/partial clones,
    ``ConflictError(in_progress)``, ``PolicyDenied(untracked_count)``), ``filetree.scan`` (``max_files``) and
    ``Cancelled``; ``PolicyDenied(reason=special)`` for an unknown item kind."""
    said = {"copy_of": None if copy_of is None else list(copy_of), "folder": folder, "packed_at": packed_at}
    copies = {key: value for key, value in said.items() if value is not None}
    if item.kind is ItemKind.GIT_REPO:
        res = gitpack.pack_repo(
            git,
            item.source_path,
            Path(workdir),
            basis_candidates=tuple(basis_candidates),
            cfg=cfg,
            store=store,
            created_at=created_at,
            force=force,
            cancelled=cancelled,
            since=since,
        )
        doc = {**gitpack.pack_item(item.item_id, res), **copies}
        if checked_out is not None:
            doc["checked_out"] = checked_out
        return PackedItem(doc, map_state_of(res.state), res.excluded, res.skipped, res.warnings)
    if item.kind in (ItemKind.FILE_TREE, ItemKind.EXTRA_DIR):
        root = Path(item.source_path)
        names: dict[bytes, str] = {}
        entries, left = filetree.scan(
            root, IgnoreMatcher.for_tree(root, tuple(extra_ignore)), cfg, cancelled, names=names
        )
        dropped: list[NotTransferred] = []
        packed: dict[str, list] = {}
        manifest = filetree.pack_tree(entries, root, store, cancelled, cfg=cfg, dropped=dropped, packed=packed)
        if dropped:  # gone or changed since the scan: reported, not counted
            gone = {n.path: n.why for n in dropped}
            names |= {filetree.entry_rel_bytes(e): gone[e.path] for e in entries if e.type == "file" and e.path in gone}
            entries = [e for e in entries if not (e.type == "file" and e.path in gone)]
            left = [*left, *dropped]
        add_unsent(root, {filetree.entry_rel_bytes(e) for e in entries if e.type != "dir"}, names, cancelled)
        companions.mark_unfinished(root, names)
        pairs, invalid, warnings = name_report(os.fsdecode(filetree.entry_rel_bytes(e)) for e in entries)
        excluded = tuple(n for n in left if n.why in _LEFT_BEHIND)
        # what the project ignores comes last: the list is cut at ``DOC_LIST_CAP``, and that is no loss
        skipped = tuple(sorted((n for n in left if n.why not in _LEFT_BEHIND), key=lambda n: n.why == "ignored"))
        doc = {
            "item_id": item.item_id,
            "kind": "file_tree",
            "manifest": manifest,
            "entries": len(entries),
            "bytes": sum(int(e.size) for e in entries if e.type == "file"),
            "excluded": _listed(excluded, "excluded", warnings),
            "skipped": _listed(skipped, "skipped", warnings),
            "left": put_left(store, names),
            "case_collisions": pairs,
            "ntfs_invalid": invalid,
            **copies,
        }
        fingerprint = {"v": filetree.FP_VERSION, "files": packed, "packed": True}
        if doc["left"] is not None:  # else too many names for a list: a state without one, as before 0.1.11
            fingerprint["held"] = filetree.held_keys(names)
        state = map_state_of(fingerprint)
        return PackedItem(doc, state, excluded, skipped, tuple(warnings))
    if item.kind is ItemKind.EXTRA_FILE:
        path, cache = Path(item.source_path), cache or SourceCheckCache()
        verdict = check_source_file(path, cfg, explicit=True, follow_link=False, cache=cache)
        if not verdict.allowed:
            return _refused(item, "extra_file", verdict.reason or "special")
        fields = _pack_single(path, store, cancelled, cfg, cache)
        if isinstance(fields, str):
            return _refused(item, "extra_file", fields)
        return PackedItem({"item_id": item.item_id, **fields, "kind": "extra_file"}, None)
    if item.kind is ItemKind.HERMES_FILE:
        path, cache = Path(item.source_path), cache or SourceCheckCache()
        kind = item.hermes_kind or ""
        verdict = check_session_file(path, kind, cfg, cache=cache)
        if not verdict.allowed:
            return _refused(item, "hermes_file", verdict.reason or "hermes")
        fields = _pack_single(path, store, cancelled, cfg, cache, session_file_kind=kind)
        if isinstance(fields, str):
            return _refused(item, "hermes_file", fields)
        rel = path.name
        if hermes_home is not None:
            with contextlib.suppress(ValueError):
                rel = path.relative_to(Path(hermes_home)).as_posix()
        doc = {"item_id": item.item_id, **fields, "kind": "hermes_file", "hermes_kind": kind, "rel": enc_path(rel)}
        return PackedItem(doc, None)
    raise PolicyDenied(f"unknown plan item kind {item.kind!r}", reason="special")
