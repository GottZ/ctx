"""Source side of a git item: pack a repository without touching it (layer L4, stdlib only; DESIGN §9.3, §9.4).

``pack_repo`` records refs, HEAD and stash, captures the index and the work tree as two synthetic commits
(I on HEAD, W on I — technical identity and the job's creation time, so a repeat yields the same ids, R5/SK M2),
and streams ``git pack-objects --revs --thin`` straight into blocks. Every new object goes into a temporary bare
repository under the job's staging directory whose alternates point at the source's object store; the user's
``.git`` (refs, index, objects, config) and work tree stay byte-identical.

Secrets policy (I6, R23): untracked files go through ``policy.check_source_file`` (name, directory, second name of a
credential, content sniff, size); tracked paths with a denied name and modified tracked files whose content, in the work
tree or staged, sniffs as a key or that are a second name of a credential are excluded (a staged copy is reset to HEAD
in the temporary index); every stash entry is checked over its work-tree, index and untracked commits and withheld as a
whole when it carries a denied path or key that differs from its base. git reads the work tree by itself; the check runs
again after it, and what came in meanwhile is taken out of what git read. Everything left behind is reported
(``excluded``/``skipped``).
"""

from __future__ import annotations

import contextlib
import hashlib
import json
import os
import shutil
import stat
from collections import Counter
from collections.abc import Callable, Container, Iterable, Mapping, Sequence
from dataclasses import dataclass, field
from pathlib import Path

from . import companions
from .contracts import BlockSink
from .errors import CapabilityMissing, ConflictError, PolicyDenied
from .gitops import (
    LFS_MAX_POINTER,
    LFS_MIN_POINTER,
    RECEIVED,
    Git,
    GitCommandError,
    GitEnvSpec,
    GitProbe,
    StateWork,
    add_unsent,
    compute_state,
    display_path,
    encode_pathspec,
    git_dirs,
    head_info,
    in_progress_op,
    is_sha,
    leave_out,
    lfs_pointer_blobs,
    name_report,
    no_folder_above,
    object_format,
    put_bytes,
    put_left,
    put_stream,
    worktree_state,
)
from .jsonutil import canonical_bytes
from .model import GitState, NotTransferred
from .paths import strip_url_userinfo
from .policy import PolicyConfig, SourceCheckCache, check_source_file, is_denied_name, sniff_bytes

PACK_MEDIA = "application/x-git-pack"
TREE_MEDIA = "application/json"
_SNIFF_BYTES = 8 * 1024
_CACHE_FILE = "pack-cache.json"


def _never() -> bool:
    return False


@dataclass(frozen=True)
class GitPackResult:
    """Everything the pack document needs for one git item (DESIGN §9.1). ``lfs_manifest`` (tree manifest object
    of the shipped LFS objects), ``warnings``, ``case_collisions`` and ``ntfs_invalid`` (``gitops.name_report`` over
    the work-tree tree W, JSON-safe) are additions over INTERFACES §4.3."""

    state: GitState
    index_commit: str
    worktree_commit: str
    refs: dict[str, str]
    head: dict
    stash: tuple[dict, ...]
    remotes: tuple[dict, ...]
    upstreams: dict
    excluded: tuple[NotTransferred, ...]
    skipped: tuple[NotTransferred, ...]
    lfs_files: tuple[tuple[str, Path], ...]
    object_format: str
    basis: tuple[str, ...]
    pack_object: str | None
    lfs_manifest: str | None = None
    warnings: tuple[str, ...] = ()
    reused: bool = False
    case_collisions: tuple[tuple[str, str], ...] = ()
    ntfs_invalid: tuple[str, ...] = ()
    left: str | None = None
    """Object that lists everything still here that was not sent (``gitops.LeftOut``)."""


@dataclass
class _Scan:
    excluded: list[NotTransferred] = field(default_factory=list)
    skipped: list[NotTransferred] = field(default_factory=list)
    pathspecs: set[str] = field(default_factory=set)
    withheld: dict[bytes, str] = field(default_factory=dict)
    warnings: list[str] = field(default_factory=list)
    names: dict[bytes, str] = field(default_factory=dict)
    """Raw path and reason of everything left out (``gitops.LeftOut``)."""
    untracked: set[bytes] = field(default_factory=set)
    """What git does not track and that is sent."""

    def withhold(self, rec: bytes, why: str) -> None:
        """What the policy does not release: named as left behind, and taken out of what git read when it came in
        meanwhile (``pack_repo``)."""
        self.excluded.append(NotTransferred(display_path(rec), why))
        self.pathspecs.add(encode_pathspec(rec))
        self.withheld[rec] = self.names[rec] = why

    def skip(self, rec: bytes, why: str) -> None:
        """What cannot travel for what it is (too large, gone, unreadable …)."""
        self.skipped.append(NotTransferred(display_path(rec), why))
        self.pathspecs.add(encode_pathspec(rec))
        self.names[rec] = why


# ---------------------------------------------------------------------------------------------------------
# Exclusions (I6, SK M9)
# ---------------------------------------------------------------------------------------------------------


def _abs(root: Path, rel: bytes) -> Path:
    return Path(os.fsdecode(os.path.join(os.fsencode(root), rel)))


def _lifted(cfg: PolicyConfig, path: Path) -> bool:
    return os.path.normpath(str(path)) in cfg.include_secret


def _scan_untracked(
    git: Git,
    root: Path,
    cfg: PolicyConfig,
    include: frozenset[str],
    out: _Scan,
    cancelled: Callable[[], bool],
    policy_cache: SourceCheckCache,
) -> None:
    spec = GitEnvSpec(profile="source", ceiling=root.parent)
    count = 0
    per_dir: Counter[str] = Counter()
    for rec in git.iter_z(["ls-files", "-o", "--exclude-standard", "-z"], cwd=root, spec=spec, cancelled=cancelled):
        if not rec:
            continue
        if rec.endswith(b"/"):
            out.excluded.append(NotTransferred(display_path(rec.rstrip(b"/")), "nested_repo"))
            out.names[rec.rstrip(b"/")] = "nested_repo"
            continue
        count += 1
        top = rec.split(b"/", 1)[0] if b"/" in rec else b"."
        per_dir[display_path(top)] += 1
        if count > cfg.max_untracked_files:
            continue
        path = _abs(root, rec)
        try:
            st = os.lstat(path)
        except OSError:
            out.skip(rec, "missing")
            continue
        if stat.S_ISLNK(st.st_mode):
            if is_denied_name(os.fsdecode(rec), case_insensitive=cfg.case_insensitive) and not _lifted(cfg, path):
                out.withhold(rec, "secret")
            else:
                out.untracked.add(rec)
            continue
        if not stat.S_ISREG(st.st_mode):
            out.skip(rec, "special")
            continue
        explicit = os.path.normpath(str(path)) in include
        verdict = check_source_file(path, cfg, explicit=explicit, item_root=root, cache=policy_cache)
        if verdict.allowed:
            out.untracked.add(rec)
            continue
        why = verdict.reason or "special"
        if why in {"size", "missing", "unreadable", "special"}:
            out.skip(rec, why)
        else:
            out.withhold(rec, why)
    if count > cfg.max_untracked_files:
        top = [name for name, _ in per_dir.most_common(5)]
        raise PolicyDenied(
            f"the repository has {count} untracked files, more than the max_untracked_files setting allows "
            f"({cfg.max_untracked_files})",
            reason="untracked_count",
            count=count,
            top_dirs=top,
        )


_WITHHOLDS = frozenset({"secret", "hermes", "unreadable"})
"""Refusals of the policy that keep a tracked file here. The others are no matter of git's: it has no size limit, and it
reads nothing through a linked folder."""


def _unwatched_changes(
    git: Git,
    root: Path,
    marked: Mapping[bytes, bytes],
    left: Container[bytes],
    spec: GitEnvSpec,
    cancelled: Callable[[], bool],
) -> list[bytes]:
    """The paths among ``marked`` (``assume-unchanged``, ``skip-worktree``, each with its tag of ``ls-files -v``) that
    are not what the index has: another content, target or executable bit, something else in their place, or nothing
    there. git packs the index's and says nothing. A path below a link or a file that took the place of a folder is
    named too: git packs the index's when it does not pack what is there (ignored, held back). Not named are a folder in
    their place of which git packs a file (``left``: the untracked ones it does not), then the index's is gone, and what
    a sparse checkout does not have: git took it away itself."""
    if not marked:
        return []
    staged: dict[bytes, list[bytes]] = {}
    for entry in git.iter_z(["ls-files", "-s", "-z"], cwd=root, spec=spec, cancelled=cancelled):
        meta, _, path = entry.partition(b"\t")
        if path in marked:
            staged[path] = meta.split()
    asked = ["config", "--type=bool", "--get-regexp", r"^core\.(sparsecheckout|filemode|symlinks)$"]
    core = dict(line.split() for line in git.run(asked, cwd=root, spec=spec, check=False).stdout.splitlines())
    folders: dict[bytes, bool] = {}
    here, changed = [], []
    for rec, (kind, oid, *_) in sorted(staged.items()):
        if kind == b"160000":  # a submodule: git packs its commit
            continue
        if no_folder_above(root, rec, folders):
            changed.append(rec)
            continue
        path = _abs(root, rec)
        try:
            mode = os.lstat(path).st_mode
            target = os.fsencode(os.readlink(path)) if stat.S_ISLNK(mode) else None
        except OSError as exc:  # a folder nobody can read says nothing: git did not take the file away
            sparse = core.get(b"core.sparsecheckout") == b"true" and marked[rec].upper() == b"S"
            if not (sparse and isinstance(exc, FileNotFoundError)):
                changed.append(rec)
            continue
        if stat.S_ISREG(mode):
            if kind == b"120000":  # without links git writes the target into a file
                same = core.get(b"core.symlinks") == b"false"
            else:
                same = core.get(b"core.filemode") == b"false" or (kind == b"100755") == bool(mode & stat.S_IXUSR)
            (here if same else changed).append(rec)
        elif target is not None:
            if kind != b"120000" or _blob_id(target, oid) != oid:
                changed.append(rec)
        elif not stat.S_ISDIR(mode):
            changed.append(rec)
        else:
            below = ["ls-files", "-o", "--exclude-standard", "-z", "--", b":(top,literal)" + rec + b"/"]
            if all(p.rstrip(b"/") in left for p in git.iter_z(below, cwd=root, spec=spec, cancelled=cancelled)):
                changed.append(rec)
    named = [rec for rec in here if b"\n" not in rec]
    lines = b"".join(rec + b"\n" for rec in named)
    proc = git.run(["hash-object", "--stdin-paths"], cwd=root, spec=spec, input=lines, check=False, cancelled=cancelled)
    now = dict(zip(named, proc.stdout.split(), strict=False)) if proc.returncode == 0 else {}
    return [*changed, *(rec for rec in here if now.get(rec) != staged[rec][1])]


def _with_a_part_that_stays(root: Path, held: Mapping[bytes, str], more: Iterable[bytes]) -> dict[bytes, str]:
    """Those of ``more`` that belong to a database of which one of ``held`` is a part (``companions.groups``), with the
    reason. The part that stays arrives as the last commit has it, or not at all, and the others beside it as they are
    now would make another database of the two. A database that travels without a log git does not track is none of
    these: it can be read (``companions.mark_unfinished`` says when it cannot)."""
    if not held:
        return {}
    folders = {os.path.dirname(rec) for rec in held}
    rest = {rec for rec in more if os.path.dirname(rec) in folders} - held.keys()
    group = companions.groups(root, {*held, *rest}) if rest else {}
    why = {group[rec]: reason if reason in {"secret", "hermes"} else "partner" for rec, reason in held.items() if group}
    return {rec: why[group[rec]] for rec in sorted(rest) if group[rec] in why}


def _blob_id(data: bytes, like: bytes) -> bytes:
    """The id git gives a blob of ``data``, in the hash the id ``like`` is of."""
    name = "sha256" if len(like) == 64 else "sha1"
    return hashlib.new(name, b"blob %d\0" % len(data) + data, usedforsecurity=False).hexdigest().encode()


def _scan_tracked(
    git: Git,
    root: Path,
    cfg: PolicyConfig,
    out: _Scan,
    cancelled: Callable[[], bool],
    policy_cache: SourceCheckCache,
) -> None:
    """Tracked files that must not leave as they are now: a denied name, a changed file the policy refuses for what it
    is — a private key, or a second name (hard link) of a credential file —, and a private key that only the index still
    holds, because the file was changed or deleted after ``git add`` or git was told not to look at it. Changed means
    against the last commit, or against nothing in a repository without one. The size limit does not apply to what git
    tracks, and a file with two names is refused only when it is known to be a credential (``proven_only``): what is
    left out here arrives as the last commit has it. Changes git is told not to look at do not travel either, nor the
    rest of a database of which a part stays (``_with_a_part_that_stays``)."""
    spec = GitEnvSpec(profile="source", ceiling=root.parent)
    not_tracked, denied = dict(out.names), dict[bytes, str]()
    unwatched: dict[bytes, bytes] = {}
    for tagged in git.iter_z(["ls-files", "-v", "-z", "--cached"], cwd=root, spec=spec, cancelled=cancelled):
        tag, _, rec = tagged.partition(b" ")
        if tag != b"H":  # assume-unchanged, skip-worktree: diff-files says nothing about them
            unwatched[rec] = tag
        if (
            rec
            and is_denied_name(os.fsdecode(rec), case_insensitive=cfg.case_insensitive)
            and not _lifted(cfg, _abs(root, rec))
        ):
            denied[rec] = "secret"
    # both must succeed: a failed (killed) listing would read as "nothing changed" and skip the check
    head, _ = head_info(git, root)
    dirty = git.run(["diff-files", "--name-only", "-z", "--no-ext-diff"], cwd=root, spec=spec, cancelled=cancelled)
    edited = {r for r in dirty.stdout.split(b"\x00") if r}
    index = ["diff-index", "--cached", "-z", "--no-renames", "--no-ext-diff", head or _empty_tree(git, root)]
    staged = {path: oid for oid, path in _entries(git.run(index, cwd=root, spec=spec, cancelled=cancelled).stdout)}
    hidden = [r for r in staged if r in edited or r in unwatched]  # what the work tree shows is not what is staged
    keys = _secret_blobs(git, root, (staged[r] for r in hidden))
    denied.update((r, "secret") for r in hidden if staged[r] in keys and not _lifted(cfg, _abs(root, r)))
    marked = {rec: tag for rec, tag in unwatched.items() if rec not in denied}
    for rec in _unwatched_changes(git, root, marked, out.names, spec, cancelled):
        out.skip(rec, "unwatched")
    doubtful: list[str] = []
    for rec in sorted(edited | staged.keys()):
        if rec in denied:
            continue
        path = _abs(root, rec)
        try:
            st = os.lstat(path)
        except OSError:
            continue
        if not stat.S_ISREG(st.st_mode):
            if not (stat.S_ISDIR(st.st_mode) or stat.S_ISLNK(st.st_mode)):
                out.skip(rec, "special")  # git fails on a pipe or socket in place of a tracked file
            continue

        def judge(proven_only: bool, path: Path = path) -> str | None:
            verdict = check_source_file(
                path, cfg, explicit=True, item_root=root, cache=policy_cache, follow_link=False, proven_only=proven_only
            )
            return verdict.reason if verdict.reason in _WITHHOLDS else None

        why = judge(True)
        if why is not None:
            denied[rec] = why
        elif st.st_nlink > 1 and judge(False) is not None:
            doubtful.append(display_path(rec))
    if doubtful:
        more = f" and {len(doubtful) - 1} more" if len(doubtful) > 1 else ""
        out.warnings.append(
            f"{doubtful[0]}{more} went along although a second name (hard link) could not be compared with every place "
            "that holds credentials: there are too many files in them"
        )
    parts = {rec: why for rec, why in not_tracked.items() if companions.order(rec) and why != "nested_repo"}
    parts |= {rec: why for rec, why in out.names.items() if rec not in not_tracked} | denied
    for rec, why in _with_a_part_that_stays(root, parts, {*edited, *staged, *out.untracked}).items():
        if why == "partner":
            out.skip(rec, why)
        else:
            denied[rec] = why
    for rec, why in denied.items():
        in_head = head is not None and (
            git.run(["cat-file", "-e", b"HEAD:" + rec], cwd=root, spec=spec, check=False).returncode == 0
        )
        out.withhold(rec, why)
        if in_head:
            is_what = "cannot be read" if why == "unreadable" else "looks like a secret file"
            out.warnings.append(
                f"{display_path(rec)} {is_what}, but git tracks it: the version in the last commit "
                "travels with the git history, its uncommitted changes do not travel"
            )


def _ignored(git: Git, root: Path, cancelled: Callable[[], bool]) -> dict[bytes, str]:
    """What git ignores in the work tree: a folder the rules name as one entry, elsewhere each file. git lists a folder
    that merely holds nothing else too, with its files after it: the files say it."""
    spec = GitEnvSpec(profile="source", ceiling=root.parent)
    args = ["ls-files", "-o", "-i", "--exclude-standard", "--directory", "-z"]
    found = [rec for rec in git.iter_z(args, cwd=root, spec=spec, cancelled=cancelled) if rec]
    above: set[bytes] = set()
    for rec in found:
        folder = rec[: rec.rfind(b"/", 0, -1) + 1]
        while folder and folder not in above:
            above.add(folder)
            folder = folder[: folder.rfind(b"/", 0, -1) + 1]
    return {rec.rstrip(b"/"): "ignored" for rec in found if rec not in above}


def _scan_all(git: Git, root: Path, cfg: PolicyConfig, include: frozenset[str], cancelled: Callable[[], bool]) -> _Scan:
    """One look at the repository, with one look at the credential places for both lists. ``pack_repo`` looks a second
    time after git has read the files, and that has to read the places anew: a link can have come in between."""
    out, cache = _Scan(), SourceCheckCache()
    _scan_untracked(git, root, cfg, include, out, cancelled, cache)
    _scan_tracked(git, root, cfg, out, cancelled, cache)
    return out


# ---------------------------------------------------------------------------------------------------------
# Stash (R23, SEC 5.5)
# ---------------------------------------------------------------------------------------------------------


def _empty_tree(git: Git, root: Path) -> str:
    return git.out(
        ["hash-object", "-t", "tree", "--stdin"],
        cwd=root,
        spec=GitEnvSpec(profile="source", ceiling=root.parent),
        input=b"",
    )


def _blob_head(git: Git, root: Path, oid: str, n: int = _SNIFF_BYTES) -> bytes:
    proc = git.popen_stdout(
        ["cat-file", "blob", "--end-of-options", oid],
        cwd=root,
        spec=GitEnvSpec(profile="source", ceiling=root.parent),
        input_lines=[],
    )
    assert proc.stdout is not None  # noqa: S101 - PIPE requested
    data, whole = b"", False
    try:
        data = proc.stdout.read(n)
        whole = len(data) < n  # end of output before n bytes: the whole blob, if cat-file succeeded
    finally:
        if not whole:
            proc.kill()  # the head is all the sniff needs (or the read failed)
        proc.stdout.close()
        rc = proc.wait()
    if whole and rc != 0:  # a failed cat-file is no empty, harmless blob
        raise GitCommandError(f"git cat-file failed (rc {rc}) for blob {oid}", subcommand="cat-file", rc=rc)
    return data


def _blob_is_secret(git: Git, root: Path, oid: str) -> bool:
    """The policy's content sniff on the head of a blob, in memory (``policy.sniff_bytes``, W093)."""
    return sniff_bytes(_blob_head(git, root, oid))


def _secret_blobs(git: Git, root: Path, oids: Iterable[str]) -> set[str]:
    """Those of the blobs ``_blob_is_secret`` is true for, read by one git; no more than the head of one is held in
    memory."""
    todo, found = list(dict.fromkeys(oids)), set()
    if not todo:
        return found
    spec = GitEnvSpec(profile="source", ceiling=root.parent)
    proc = git.popen_stdout(["cat-file", "--batch"], cwd=root, spec=spec, input_lines=todo, answers=True)
    assert proc.stdout is not None  # noqa: S101 - PIPE requested
    whole = False
    try:
        for oid in todo:
            header = proc.stdout.readline().split()
            size = int(header[2]) if len(header) == 3 and header[2].isdigit() else -1
            head = proc.stdout.read(min(size, _SNIFF_BYTES)) if size >= 0 else b""
            rest = size + 1 - len(head)  # a line break ends each blob
            while rest > 0 and (chunk := proc.stdout.read(min(rest, 1 << 20))):
                rest -= len(chunk)
            if size < 0 or rest:  # a blob that cannot be read is no harmless blob
                raise GitCommandError(f"git cat-file failed for blob {oid}", subcommand="cat-file", rc=-1)
            if sniff_bytes(head):
                found.add(oid)
        whole = True
    finally:
        if not whole:
            proc.kill()
        proc.stdout.close()
        rc = proc.wait()
    if rc != 0:
        raise GitCommandError(f"git cat-file failed (rc {rc})", subcommand="cat-file", rc=rc)
    return found


def _changed_entries(git: Git, root: Path, base: str, tree: str) -> list[tuple[str, bytes]]:
    proc = git.run(
        ["diff-tree", "-r", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", "--end-of-options", base, tree],
        cwd=root,
        spec=GitEnvSpec(profile="source", ceiling=root.parent),
    )
    return _entries(proc.stdout)


def _entries(raw: bytes) -> list[tuple[str, bytes]]:
    """``(blob, path)`` of every regular file a raw ``diff-tree``/``diff-index`` listing (``-z``) adds or changes."""
    recs = raw.split(b"\x00")
    out: list[tuple[str, bytes]] = []
    i = 0
    while i + 1 < len(recs):
        meta, path = recs[i], recs[i + 1]
        i += 2
        parts = meta.lstrip(b":").split()
        if len(parts) >= 5 and parts[4][:1] in (b"A", b"M", b"T") and parts[1] in (b"100644", b"100755"):
            out.append((parts[3].decode("ascii"), path))
    return out


def _stash_sides(git: Git, root: Path, commit: str) -> list[tuple[str, str]]:
    """``(before, after)`` trees of a stash entry: its work tree, its index and its untracked files; empty for a commit
    that is no stash entry."""
    spec = GitEnvSpec(profile="source", ceiling=root.parent)
    line = git.out(["rev-list", "--parents", "-n", "1", "--end-of-options", commit], cwd=root, spec=spec)
    parents = [f"{sha}^{{tree}}" for sha in line.split()[1:]]
    if not parents:
        return []
    sides = [(parents[0], f"{commit}^{{tree}}"), *((parents[0], index) for index in parents[1:2])]
    return sides + [(_empty_tree(git, root), untracked) for untracked in parents[2:3]]


def _stashed_away(git: Git, root: Path, commits: Sequence[str], state: StateWork, objects: Path) -> dict[bytes, str]:
    """What the stash entries ``commits`` took out of the repository and what is sent (``state``, with the objects made
    for it in ``objects``) does not have either (``gitops.LeftOut``)."""
    spec = GitEnvSpec(profile="source", ceiling=root.parent)
    env = {"GIT_ALTERNATE_OBJECT_DIRECTORIES": str(objects)}

    def differ(a: str, b: str) -> set[bytes]:
        args = ["diff-tree", "-r", "-z", "--name-only", "--no-renames", "--end-of-options", a, b]
        return {p for p in git.iter_z(args, cwd=root, spec=spec, env_extra=env) if p}

    found: set[bytes] = set()
    for commit in commits:
        for before, after in _stash_sides(git, root, commit):
            found |= differ(before, after) & differ(after, state.worktree_tree) & differ(after, state.index_tree)
    return dict.fromkeys(found, "stash")


def filter_stash(
    git: Git, root: str, entries: Sequence[dict], cfg: PolicyConfig, *, scratch: Path | None = None
) -> tuple[list[dict], list[NotTransferred]]:
    """R23: keep a stash entry only when none of its work-tree, index and untracked (``stash -u``) commits adds or
    changes a path with a denied name or a key-sniffing blob relative to its base; such an entry is withheld as a
    whole and listed, unless the path was released locally with ``--include-secret``. Blobs are sniffed in memory
    (``policy.sniff_bytes``); ``scratch`` is accepted for compatibility and no longer written to."""
    r = Path(root)
    kept: list[dict] = []
    withheld: list[NotTransferred] = []
    for n, entry in enumerate(entries):
        commit = entry.get("commit")
        if not is_sha(commit):
            continue
        pairs = _stash_sides(git, r, commit)
        if not pairs:
            continue
        bad: str | None = None
        for left, right in pairs:
            for oid, path in _changed_entries(git, r, left, right):
                lifted = _lifted(cfg, _abs(r, path))
                if lifted:
                    continue
                if is_denied_name(os.fsdecode(path), case_insensitive=cfg.case_insensitive):
                    bad = display_path(path)
                    break
                if _blob_is_secret(git, r, oid):
                    bad = display_path(path)
                    break
            if bad:
                break
        if bad:
            withheld.append(NotTransferred(f"stash@{{{n}}} ({entry.get('message', '')}): {bad}", "stash_secret"))
        else:
            kept.append({"commit": commit, "message": str(entry.get("message", ""))})
    return kept, withheld


def _stash_entries(git: Git, root: Path) -> list[dict]:
    proc = git.run(  # rc 0 also without any stash; a failure must not read as "no stash"
        ["stash", "list", "-z", "--format=%H %ct %gs"],
        cwd=root,
        spec=GitEnvSpec(profile="source", ceiling=root.parent),
    )
    out = []
    for rec in proc.stdout.decode("utf-8", errors="replace").split("\x00"):
        sha, at, msg = (*rec.split(" ", 2), "", "")[:3]
        if is_sha(sha):
            out.append({"commit": sha, "message": msg, "at": int(at)})
    return out


# ---------------------------------------------------------------------------------------------------------
# Refs, remotes, upstreams
# ---------------------------------------------------------------------------------------------------------


def _refs(git: Git, root: Path) -> dict[str, str]:
    proc = git.run(
        ["for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags", "refs/remotes", "refs/notes"],
        cwd=root,
        spec=GitEnvSpec(profile="source", ceiling=root.parent),
    )
    refs: dict[str, str] = {}
    for line in proc.stdout.decode("utf-8", errors="surrogateescape").split("\n"):
        sha, _, name = line.partition(" ")
        if is_sha(sha) and name and not name.endswith("/HEAD"):
            refs[name] = sha
    return refs


def _config_sections(git: Git, root: Path, pattern: str) -> list[tuple[str, str]]:
    proc = git.run(
        ["config", "--local", "-z", "--get-regexp", pattern],
        cwd=root,
        spec=GitEnvSpec(profile="source", ceiling=root.parent),
        check=False,
    )
    if proc.returncode not in (0, 1):  # 1 = no match; anything else is a failed read, not "none"
        raise GitCommandError(
            f"git config failed (rc {proc.returncode}): {proc.stderr[-300:].decode('utf-8', 'replace')}",
            subcommand="config",
            rc=proc.returncode,
        )
    out = []
    for rec in proc.stdout.split(b"\x00"):
        if rec:
            key, _, value = rec.partition(b"\n")
            out.append((key.decode("utf-8", errors="replace"), value.decode("utf-8", errors="replace")))
    return out


def _remotes(git: Git, root: Path) -> tuple[tuple[dict, ...], dict]:
    remotes: dict[str, dict] = {}
    for key, value in _config_sections(git, root, r"^remote\..*\.(url|pushurl)$"):
        name, _, prop = key[len("remote.") :].rpartition(".")
        entry = remotes.setdefault(name, {"name": name, "fetch_url": None, "push_url": None})
        if prop == "url":
            entry["fetch_url"] = strip_url_userinfo(value)
        else:
            entry["push_url"] = strip_url_userinfo(value)
    upstreams: dict[str, dict] = {}
    for key, value in _config_sections(git, root, r"^branch\..*\.(remote|merge)$"):
        branch, _, prop = key[len("branch.") :].rpartition(".")
        upstreams.setdefault(branch, {})[prop] = value
    ups = {b: v for b, v in upstreams.items() if "remote" in v and "merge" in v}
    return tuple(remotes[n] for n in sorted(remotes)), dict(sorted(ups.items()))


# ---------------------------------------------------------------------------------------------------------
# LFS (DESIGN §9.4)
# ---------------------------------------------------------------------------------------------------------


def lfs_pointers(git: Git, gitdir_args: list[str], cwd: Path | None, spec: GitEnvSpec, trees: Sequence[str]) -> dict:
    """``{oid: size}`` of every LFS pointer blob in ``trees`` (small blobs only are read)."""
    small: dict[str, None] = {}
    for tree in trees:
        for rec in git.iter_z([*gitdir_args, "ls-tree", "-r", "-l", "-z", "--full-tree", tree], cwd=cwd, spec=spec):
            meta = rec.partition(b"\t")[0].split()
            if (
                len(meta) == 4
                and meta[1] == b"blob"
                and meta[3].isdigit()
                and LFS_MIN_POINTER <= int(meta[3]) <= LFS_MAX_POINTER
            ):
                small[meta[2].decode("ascii")] = None
    found: dict[str, int] = {}
    for oid, size in lfs_pointer_blobs(git, gitdir_args, cwd, spec, small).values():
        found[oid] = size
    return found


def _ship_lfs(
    git: Git,
    repo: Path,
    common: Path,
    trees: Sequence[str],
    store: BlockSink,
    cancelled: Callable[[], bool],
) -> tuple[str | None, tuple[tuple[str, Path], ...], list[str]]:
    pointers = lfs_pointers(git, ["--git-dir", str(repo)], None, RECEIVED, trees)
    if not pointers:
        return None, (), []
    entries, files, warnings = [], [], []
    for oid, size in sorted(pointers.items()):
        path = common / "lfs" / "objects" / oid[:2] / oid[2:4] / oid
        try:
            st = os.lstat(path)
        except OSError:
            warnings.append(
                f"a large file stored with Git LFS (object {oid[:12]}) is missing from the repository being handed "
                "over, so it stays a placeholder file in the copy; run `git lfs pull` in the copy to download it"
            )
            continue
        if not stat.S_ISREG(st.st_mode) or st.st_size != size:
            warnings.append(
                f"a large file stored with Git LFS (object {oid[:12]}) has the wrong size in the repository being "
                "handed over and was not sent"
            )
            continue
        fd = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
        with os.fdopen(fd, "rb") as fh:
            m = put_stream(store, fh, media="application/octet-stream", cancelled=cancelled)
        if m.sha256 != oid:
            warnings.append(
                f"a large file stored with Git LFS (object {oid[:12]}) does not match its checksum in the repository "
                "being handed over and was not sent"
            )
            continue
        entries.append(
            {"path": oid, "type": "file", "mode": "100644", "size": size, "mtime_ns": 0, "object": m.object_id}
        )
        files.append((oid, path))
    if not entries:
        return None, (), warnings
    doc = {"kind": "ctxh.tree", "v": 1, "entries": entries}
    return put_bytes(store, canonical_bytes(doc), TREE_MEDIA).object_id, tuple(files), warnings


# ---------------------------------------------------------------------------------------------------------
# pack_repo
# ---------------------------------------------------------------------------------------------------------


def _init_temp_repo(git: Git, repo: Path, common: Path, fmt: str) -> None:
    if not (repo / "objects").is_dir():
        repo.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        git.run(["init", "-q", "--bare", "--template=", f"--object-format={fmt}", str(repo)], cwd=None, spec=RECEIVED)
    alternates = repo / "objects" / "info" / "alternates"
    alternates.parent.mkdir(parents=True, exist_ok=True)
    alternates.write_text(str(common / "objects") + "\n", encoding="utf-8")


def _commit_tree(git: Git, repo: Path, tree: str, parent: str | None, message: bytes, at: float) -> str:
    args = ["--git-dir", str(repo), "commit-tree"]
    if parent:
        args += ["-p", parent]
    args += ["--end-of-options", tree]
    spec = GitEnvSpec(profile="received", technical_identity_at=at)
    return git.out(args, cwd=None, spec=spec, input=message)


def _stream_pack(
    git: Git, repo: Path, tips: Sequence[str], basis: Sequence[str], store: BlockSink, cancelled: Callable[[], bool]
) -> str | None:
    lines = sorted(set(tips)) + [f"^{b}" for b in sorted(set(basis))]
    proc = git.popen_stdout(
        ["--git-dir", str(repo), "pack-objects", "--revs", "--thin", "--stdout", "-q", "--delta-base-offset"],
        cwd=None,
        spec=RECEIVED,
        input_lines=lines,
    )
    assert proc.stdout is not None  # noqa: S101 - PIPE requested
    try:
        header = b""
        while len(header) < 12:
            chunk = proc.stdout.read(12 - len(header))
            if not chunk:
                break
            header += chunk
        if len(header) < 12 or header[:4] != b"PACK":
            raise GitCommandError("pack-objects produced no pack", subcommand="pack-objects", rc=proc.poll())
        count = int.from_bytes(header[8:12], "big")
        if count == 0:
            proc.stdout.read()
            manifest = None
        else:
            manifest = put_stream(store, proc.stdout, media=PACK_MEDIA, cancelled=cancelled, first=header)
    except BaseException:
        proc.kill()
        raise
    finally:
        proc.stdout.close()
        rc = proc.wait()
    if rc != 0:
        err = b""
        if proc.stderr is not None:
            with contextlib.suppress(OSError, ValueError):
                proc.stderr.seek(0)
                err = proc.stderr.read()
        raise GitCommandError(f"pack-objects failed: {err[-300:]!r}", subcommand="pack-objects", rc=rc)
    return manifest.object_id if manifest else None


def _cache_key(state: GitState, refs: dict, stash: list[dict], basis: Sequence[str], lfs: bool) -> str:
    doc = {
        "head": state.head,
        "index_tree": state.index_tree,
        "worktree_tree": state.worktree_tree,
        "excl": sorted(state.exclude_pathspecs),
        "refs": refs,
        "stash": [s["commit"] for s in stash],
        "basis": sorted(basis),
        "lfs": lfs,
    }
    return hashlib.sha256(canonical_bytes(doc)).hexdigest()


def _load_cache(workdir: Path, key: str, store: BlockSink) -> dict | None:
    try:
        data = json.loads((workdir / _CACHE_FILE).read_text("utf-8"))
    except (OSError, ValueError, RecursionError):
        return None
    if not isinstance(data, dict) or data.get("key") != key:
        return None
    if not all(k in data for k in _CACHE_KEYS) or not _as_saved(data):
        return None
    # a hit needs the blocks of every object it names, known and present (an unknown list is not "nothing")
    needed: list[str] = []
    for obj, listed in (("pack_object", "blocks"), ("lfs_manifest", "lfs_blocks")):
        if data.get(obj) is None:
            continue
        blocks = data.get(listed)
        if not isinstance(blocks, list) or not blocks:
            return None
        needed += blocks
    if needed and store.missing(needed):
        return None
    return data


def _as_saved(data: dict) -> bool:
    """Is each field of the kind ``_save_cache`` was given? One that somebody has changed is no cache."""
    lists = [data["lfs_files"], data["lfs_warnings"], data.get("blocks") or [], data.get("lfs_blocks") or []]
    if not all(isinstance(some, list) for some in lists):
        return False
    if not all(isinstance(pair, list) and len(pair) == 2 for pair in lists[0]):
        return False
    texts = [data["index_commit"], data["worktree_commit"], data["pack_object"] or "", data["lfs_manifest"] or ""]
    texts += [text for some in (*lists[0], *lists[1:]) for text in some]
    return all(isinstance(text, str) for text in texts)


_CACHE_KEYS = ("index_commit", "worktree_commit", "pack_object", "lfs_manifest", "lfs_files", "lfs_warnings")


def _save_cache(workdir: Path, key: str, data: dict) -> None:
    tmp = workdir / (_CACHE_FILE + ".tmp")
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0), 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as fh:
        json.dump({"key": key, **data}, fh, sort_keys=True)
    os.replace(tmp, workdir / _CACHE_FILE)


def _pack_blocks(store: BlockSink, object_id: str | None) -> list[str]:
    if object_id is None:
        return []
    manifests = getattr(store, "manifests", None)
    if manifests is None:
        return []
    found = manifests([object_id])
    return list(found[0].blocks) if found else []


def pack_repo(
    git: Git,
    root: str,
    workdir: Path,
    *,
    basis_candidates: Sequence[str],
    cfg: PolicyConfig,
    store: BlockSink,
    created_at: float,
    force: bool,
    cancelled: Callable[[], bool] = _never,
    include: frozenset[str] = frozenset(),
    since: float | None = None,
) -> GitPackResult:
    """Pack the repository whose work-tree root is ``root`` (DESIGN §9.3). ``workdir`` is
    ``staging/<job>/git/<item>`` (created 0700); ``basis_candidates`` are the target's ``git_have`` commits;
    ``include`` holds absolute paths released from the size limit (``--include``); ``since``: when the repository last
    arrived here from the machine it goes to, an older stash entry took nothing of what that one has. Never writes into
    ``root``.

    Raises ``CapabilityMissing`` (git below 2.38, shallow or partial clone — such repositories travel as file
    trees), ``ConflictError(kind=in_progress)`` for an in-progress operation or unmerged paths without ``force``,
    ``PolicyDenied(reason=untracked_count)`` above ``max_untracked_files``."""
    git.ensure_supported()
    r = Path(root)
    probe = GitProbe(git)
    top = probe.toplevel(str(r))
    if top is None or os.path.realpath(top) != os.path.realpath(r):
        raise PolicyDenied("the folder is not the top folder of a git repository", reason="special", path=str(r))
    if probe.is_shallow(str(r)) or probe.is_partial(str(r)):
        raise CapabilityMissing(
            "a shallow or partial clone (one without its full history) travels as plain files, not as a git repository",
            capability="git.full_history",
        )
    gitdir, common = git_dirs(git, r)
    op = in_progress_op(gitdir)
    if op and not force:
        raise ConflictError(f"a git {op} is in progress in the repository", kind="in_progress", operation=op)
    fmt = object_format(git, r)
    workdir = Path(workdir)
    workdir.mkdir(parents=True, exist_ok=True, mode=0o700)
    os.chmod(workdir, 0o700)
    repo = workdir / "repo"
    _init_temp_repo(git, repo, common, fmt)

    scan = _scan_all(git, r, cfg, include, cancelled)
    objects, scratch = repo / "objects", workdir / "state"
    excl = tuple(sorted(scan.pathspecs))
    sw = compute_state(git, r, excl, objects, scratch, force=force, cancelled=cancelled)
    # git reads the files itself, by name: what the policy refuses now and did not refuse before came in meanwhile. It
    # leaves what git read; nothing is read once more, so this ends however many more such files appear
    again = _scan_all(git, r, cfg, include, cancelled)
    came_in = {path: why for path, why in again.withheld.items() if path not in scan.withheld}
    late = again.names.keys() - scan.names.keys() - came_in.keys()  # one of them, and the rest of its database
    came_in |= {path: again.names[path] for path in late if again.names[path] in {"unwatched", "partner"}}
    if came_in:
        sw = leave_out(git, r, sw, [encode_pathspec(p) for p in came_in], objects, scratch, cancelled=cancelled)
        for path, why in came_in.items():
            (scan.withhold if path in again.withheld else scan.skip)(path, why)
        scan.warnings = list(dict.fromkeys([*scan.warnings, *again.warnings]))
    state = GitState(
        head=sw.head or "",
        index_tree=sw.index_tree,
        worktree_tree=sw.worktree_tree,
        branch=sw.branch,
        exclude_pathspecs=sw.exclude_pathspecs,
    )
    refs = _refs(git, r)
    stash_all = _stash_entries(git, r)
    stash, withheld = filter_stash(git, str(r), stash_all, cfg)
    sent = {s["commit"] for s in stash}
    recent = (s["commit"] for s in stash_all if since is None or s["at"] >= int(since))
    stashed = _stashed_away(git, r, [c for c in recent if c not in sent], sw, objects)
    remotes, upstreams = _remotes(git, r)
    basis = tuple(sorted(b for b in set(basis_candidates) if probe.has_commit(str(r), b)))
    lfs_wanted = (common / "lfs").is_dir()
    key = _cache_key(state, refs, stash, basis, lfs_wanted)
    excluded = tuple(scan.excluded) + tuple(withheld)
    skipped = tuple(scan.skipped)
    warnings = list(scan.warnings)
    if sw.unmerged:
        warnings.append(
            "files with unresolved merge conflicts were sent as they are in the folder; the merge itself does not "
            "travel, so it is not in progress in the copy"
        )
    if op:
        warnings.append(f"a git {op} was in progress; it does not travel, so it is not in progress in the copy")

    cached = _load_cache(workdir, key, store)
    if cached is not None:
        index_commit, worktree_commit = cached["index_commit"], cached["worktree_commit"]
        pack_object, lfs_manifest = cached.get("pack_object"), cached.get("lfs_manifest")
        lfs_files = tuple((o, Path(p)) for o, p in cached.get("lfs_files", []))
        warnings += cached.get("lfs_warnings", [])
        reused = True
    else:
        index_commit = _commit_tree(git, repo, state.index_tree, sw.head, b"ctx_handover index state\n", created_at)
        worktree_commit = _commit_tree(
            git, repo, state.worktree_tree, index_commit, b"ctx_handover work-tree state\n", created_at
        )
        lfs_manifest, lfs_files, lfs_warn = (None, (), [])
        if lfs_wanted:
            lfs_manifest, lfs_files, lfs_warn = _ship_lfs(
                git, repo, common, [x for x in (sw.head, worktree_commit) if x], store, cancelled
            )
        warnings += lfs_warn
        tips = [*refs.values(), *(s["commit"] for s in stash), index_commit, worktree_commit]
        if sw.head:
            tips.append(sw.head)
        pack_object = _stream_pack(git, repo, tips, basis, store, cancelled)
        _save_cache(
            workdir,
            key,
            {
                "index_commit": index_commit,
                "worktree_commit": worktree_commit,
                "pack_object": pack_object,
                "lfs_manifest": lfs_manifest,
                "lfs_files": [[o, str(p)] for o, p in lfs_files],
                "lfs_warnings": lfs_warn,
                "blocks": _pack_blocks(store, pack_object),
                "lfs_blocks": _pack_blocks(store, lfs_manifest),
            },
        )
        reused = False
    head_doc = {"ref": sw.branch, "commit": sw.head}
    paths = GitProbe(git, profile="received").ls_tree_paths(str(repo), state.worktree_tree)
    case_pairs, ntfs_invalid, name_warnings = name_report(paths)
    warnings += name_warnings
    names = {**stashed, **_ignored(git, r, cancelled), **again.names, **scan.names}
    add_unsent(r, {os.fsencode(p) for p in paths}, names, cancelled)
    companions.mark_unfinished(r, names)
    return GitPackResult(
        state=state,
        index_commit=index_commit,
        worktree_commit=worktree_commit,
        refs=refs,
        head=head_doc,
        stash=tuple(stash),
        remotes=remotes,
        upstreams=upstreams,
        excluded=excluded,
        skipped=skipped,
        lfs_files=lfs_files,
        object_format=fmt,
        basis=basis,
        pack_object=pack_object,
        lfs_manifest=lfs_manifest,
        warnings=tuple(warnings),
        reused=reused,
        case_collisions=tuple((a, b) for a, b in case_pairs),
        ntfs_invalid=tuple(ntfs_invalid),
        left=put_left(store, names),
    )


def pack_item(item_id: str, result: GitPackResult) -> dict:
    """The ``git_repo`` item of the pack document (DESIGN §9.1), incl. ``lfs_objects``, ``case_collisions`` and
    ``ntfs_invalid``. Orchestration packs through ``materialize.pack_plan_item``, which calls this."""
    return {
        "item_id": item_id,
        "kind": "git_repo",
        "pack": result.pack_object,
        "object_format": result.object_format,
        "basis": list(result.basis),
        "head": dict(result.head),
        "index_commit": result.index_commit,
        "worktree_commit": result.worktree_commit,
        "index_tree": result.state.index_tree,
        "worktree_tree": result.state.worktree_tree,
        "refs": dict(sorted(result.refs.items())),
        "stash": [dict(s) for s in result.stash],
        "remotes": [dict(x) for x in result.remotes],
        "upstreams": {k: dict(v) for k, v in result.upstreams.items()},
        "excluded": [{"path": n.path, "why": n.why} for n in result.excluded],
        "skipped": [{"path": n.path, "why": n.why} for n in result.skipped],
        "exclude_pathspecs": list(result.state.exclude_pathspecs),
        "left": result.left,
        "lfs_objects": result.lfs_manifest,
        "case_collisions": [list(pair) for pair in result.case_collisions],
        "ntfs_invalid": list(result.ntfs_invalid),
    }


def recheck(git: Git, root: str, recorded: GitState, tmp: Path) -> tuple[bool, GitState]:
    """Prepare re-check (DESIGN §9.3 step 8): recompute ``(HEAD, index tree, work-tree tree)`` with the recorded
    exclusions; ``(equal, current)``. A difference means ``stale_worktree``."""
    current = worktree_state(git, root, recorded.exclude_pathspecs, tmp)
    same = (current.head, current.index_tree, current.worktree_tree) == (
        recorded.head,
        recorded.index_tree,
        recorded.worktree_tree,
    )
    return same, current


def discard_workdir(workdir: Path) -> None:
    """Remove a pack work directory (temp repository, cache)."""
    shutil.rmtree(workdir, ignore_errors=True)


__all__ = [
    "GitPackResult",
    "discard_workdir",
    "filter_stash",
    "lfs_pointers",
    "pack_item",
    "pack_repo",
    "recheck",
]
