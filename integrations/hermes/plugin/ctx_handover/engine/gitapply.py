"""Target side of a git item: quarantine, verify, materialise (layer L4, stdlib only; DESIGN §9.5, R4, R21).

Received git material is hostile until verified:

1. **Quarantine** — a fresh bare repository per attempt (never resumed into); the pack object is streamed block
   by block into ``index-pack --stdin --fix-thin --strict=<ids>=error`` (no bundle file on disk).
2. **Integrity** — ``fsck --strict --no-dangling`` with ``FSCK_ERROR_IDS`` raised to ``error``; failure deletes
   the quarantine (``VerifyFailed``).
3. **Refs only from the pack document** — names through the namespace allowlist and ``check-ref-format``, values
   must exist (heads/remotes/notes as commits), I/W must be the commits of the announced trees on the announced
   parents.
4. **Transfer** — the verified, self-contained pack and index are copied into the destination's object store
   (idx last); no fetch protocol, no hooks.

Checkouts run in the ``received`` profile: user global/system config nulled, every filter driver of the
destination's local config and of the received tree's ``.gitattributes`` emptied, hooks and fsmonitor off.

Modes: **fresh** (partial directory 0700, renamed onto the destination at commit; a destination that appeared
meanwhile ⇒ ``fallback``), **update** (clean repository, same identity, fast-forward; preconditions re-checked
at commit), **return** (the destination is provably what this host handed away — recomputed state equals the
recorded out-state, dirty work included; R4). Every forward step has an inverse (``rollback``).

Update and return mode put in place what arrived, and take a path away only when the sender deleted it (``_spare``):
what it still has and did not send — too large, held back, ignored — stays here as it is, and so do uncommitted changes
of a file whose changes it held back. Neither the step nor its inverse writes over a file that holds something neither
side knows (``_foreign``).
"""

from __future__ import annotations

import contextlib
import dataclasses
import errno
import hashlib
import os
import re
import secrets
import shutil
import stat
import sys
import tempfile
import time
import unicodedata
from collections import Counter
from collections.abc import Callable, Collection, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from pathlib import Path

from . import companions, exchange, newfolder
from .contracts import BlockSource
from .errors import (
    BadRequest,
    ConflictError,
    HandoverError,
    InsufficientStorage,
    PayloadTooLarge,
    PolicyDenied,
    VerifyFailed,
)
from .gitops import (
    FSCK_ERROR_IDS,
    LFS_MAX_POINTER,
    LFS_MIN_POINTER,
    RECEIVED,
    Git,
    GitCommandError,
    GitEnvSpec,
    GitProbe,
    LeftOut,
    attribute_filter_names,
    compute_state,
    dec_path,
    display_path,
    enc_path,
    git_dirs,
    head_info,
    in_progress_op,
    is_sha,
    iter_object,
    keep_mode,
    kept_warnings,
    lfs_pointer_blobs,
    one_file_for_two,
    open_partial,
    parse_lfs_pointer,
    pathspec_path,
    prepared_by_older,
    read_json_object,
    read_left,
    sha256_file,
    undo_failed,
    valid_everywhere,
    validate_ref,
    validate_remote,
    worktree_state,
)
from .model import DestMode, GitState
from .paths import PlatformRules, check_rel, collisions, fold_key
from .policy import PolicyConfig

_MSG_MAX = 1000
_DISK_MARGIN = 1.1


def _never() -> bool:
    return False


@dataclass(frozen=True)
class GitApplyState:
    """What a prepared git item needs for commit, rollback and discard (INTERFACES §4.3 plus additions with
    defaults: quarantine dir, fallback, planned ref moves, stash depth, warnings, collisions)."""

    dest: Path
    mode: DestMode
    partial: Path | None
    h0: str | None
    old_refs: dict[str, str]
    added_paths: tuple[str, ...]
    out_state: GitState | None
    qdir: Path | None = None
    fallback: Path | None = None
    head_ref_before: str | None = None
    planned_refs: dict[str, str] = field(default_factory=dict)
    skipped_refs: tuple[str, ...] = ()
    stash_before: int = 0
    warnings: tuple[str, ...] = ()
    case_collisions: tuple[tuple[str, str], ...] = ()
    tmp: Path | None = None
    case_insensitive: bool = False
    new_dirs: tuple[str, ...] | None = None
    """Update/return mode: the parent directories of ``added_paths`` that were no directory at PREPARE — the ones
    the forward step creates and the inverse may remove (R2-L3). None: unknown (a snapshot of an older version);
    the inverse then removes every empty parent of an added path, as before."""
    worktree_tree: str | None = None
    index_tree: str | None = None
    """The trees the step puts in place where they are not the received ones: with what stays here (``_spare``)."""
    staged: tuple[tuple[str, str, str], ...] = ()
    """What is staged here of the files this machine held back itself: ``(mode, blob, path)``, mode ``000000`` for a
    staged deletion. No tree of the handover holds it, so it goes back into the index after each one read into it."""
    modes: tuple[tuple[str, int, int, int, int], ...] = ()
    """``(path, permissions here, permissions of what replaces it, owner, group)`` of files where these are not what a
    file gets that git writes: it writes them anew and knows only whether they can be executed."""
    proven: bool = True
    """False: a snapshot of a version before 0.1.9, which took every path the pack did not hold for deleted."""
    laid: newfolder.Laid | Path | None = None
    """What PREPARE has put into the new folder, or the file that says it. None: prepared by 0.1.21 or older."""


# ---------------------------------------------------------------------------------------------------------
# Pack document item (untrusted peer data)
# ---------------------------------------------------------------------------------------------------------


@dataclass(frozen=True)
class _Item:
    fmt: str
    pack: str | None
    head_ref: str | None
    head_commit: str | None
    index_commit: str
    worktree_commit: str
    index_tree: str
    worktree_tree: str
    refs: dict[str, str]
    stash: tuple[tuple[str, str], ...]
    remotes: tuple[dict, ...]
    upstreams: dict
    lfs: str | None
    held: frozenset[bytes]
    """Paths the sender held back (its ``exclude_pathspecs``): in the trees they stand as the last commit has them, or
    not at all."""
    checked_out: bool | None = None
    """Whether the sender ever had the files of the repository in place (``materialize.pack_plan_item``); None: it does
    not say."""


def _sha(d: dict, key: str, *, optional: bool = False) -> str | None:
    value = d.get(key)
    if value is None and optional:
        return None
    if not is_sha(value):
        raise BadRequest(f"pack item field {key} is not an object id", field=key)
    return value


def parse_item(item_pack: dict) -> _Item:
    """Validate the shape of a ``git_repo`` pack-document item (DESIGN §9.1); ``BadRequest`` on any deviation."""
    if not isinstance(item_pack, dict) or item_pack.get("kind") != "git_repo":
        raise BadRequest("not a git_repo pack item", field="kind")
    fmt = item_pack.get("object_format", "sha1")
    if fmt not in {"sha1", "sha256"}:
        raise BadRequest("unknown object format", field="object_format")
    head = item_pack.get("head") or {}
    if not isinstance(head, dict):
        raise BadRequest("head must be an object", field="head")
    head_ref = head.get("ref")
    if head_ref is not None and (not isinstance(head_ref, str) or not head_ref.startswith("refs/heads/")):
        raise PolicyDenied("HEAD must name a branch", reason="special", field="head.ref")
    refs = item_pack.get("refs") or {}
    if not isinstance(refs, dict) or not all(isinstance(k, str) and is_sha(v) for k, v in refs.items()):
        raise BadRequest("refs must map names to object ids", field="refs")
    stash = []
    for entry in item_pack.get("stash") or []:
        if not isinstance(entry, dict) or not is_sha(entry.get("commit")):
            raise BadRequest("invalid stash entry", field="stash")
        msg = str(entry.get("message", ""))[:_MSG_MAX]
        msg = "".join(ch if ch >= " " and ch != "\x7f" else " " for ch in msg)
        stash.append((entry["commit"], msg))
    remotes = item_pack.get("remotes") or []
    upstreams = item_pack.get("upstreams") or {}
    if not isinstance(remotes, list) or not isinstance(upstreams, dict):
        raise BadRequest("invalid remotes", field="remotes")
    lfs = item_pack.get("lfs_objects")
    if lfs is not None and not is_sha(lfs):
        raise BadRequest("invalid lfs_objects", field="lfs_objects")
    held = item_pack.get("exclude_pathspecs") or []
    if not isinstance(held, list):
        raise BadRequest("invalid exclusions", field="exclude_pathspecs")
    pack = item_pack.get("pack")
    if pack is not None and not is_sha(pack):
        raise BadRequest("invalid pack object id", field="pack")
    hexlen = 40 if fmt == "sha1" else 64
    item = _Item(
        fmt=fmt,
        pack=pack,
        head_ref=head_ref,
        head_commit=_sha(head, "commit", optional=True),
        index_commit=_sha(item_pack, "index_commit"),  # type: ignore[arg-type]
        worktree_commit=_sha(item_pack, "worktree_commit"),  # type: ignore[arg-type]
        index_tree=_sha(item_pack, "index_tree"),  # type: ignore[arg-type]
        worktree_tree=_sha(item_pack, "worktree_tree"),  # type: ignore[arg-type]
        refs=dict(refs),
        stash=tuple(stash),
        remotes=tuple(r for r in remotes if isinstance(r, dict)),
        upstreams={k: v for k, v in upstreams.items() if isinstance(k, str) and isinstance(v, dict)},
        lfs=lfs,
        held=frozenset(pathspec_path(s) for s in held),
        checked_out=item_pack["checked_out"] if isinstance(item_pack.get("checked_out"), bool) else None,
    )
    for sha in (item.index_commit, item.worktree_commit, item.index_tree, item.worktree_tree, *item.refs.values()):
        if len(sha) != hexlen:
            raise BadRequest("object id length does not match the object format", field="object_format")
    return item


# ---------------------------------------------------------------------------------------------------------
# Small git helpers
# ---------------------------------------------------------------------------------------------------------


def _bare(q: Path) -> list[str]:
    return ["--git-dir", str(q)]


def _wt_spec(repo: Path, *, filters: Sequence[str] = (), identity: bool = False) -> GitEnvSpec:
    return GitEnvSpec(
        profile="received",
        ceiling=Path(repo).parent,
        filters_from=Path(repo),
        filter_names=tuple(filters),
        technical_identity_at=time.time() if identity else None,
    )


def _exists(git: Git, gitdir_args: list[str], cwd: Path | None, spec: GitEnvSpec, rev: str) -> bool:
    proc = git.run([*gitdir_args, "cat-file", "-e", "--end-of-options", rev], cwd=cwd, spec=spec, check=False)
    return proc.returncode == 0


def _rev(git: Git, gitdir_args: list[str], cwd: Path | None, spec: GitEnvSpec, rev: str) -> str | None:
    proc = git.run([*gitdir_args, "rev-parse", "--verify", "-q", rev], cwd=cwd, spec=spec, check=False)
    out = proc.stdout.decode("ascii", errors="replace").strip()
    return out if proc.returncode == 0 and is_sha(out) else None


def _current_refs(git: Git, repo: Path) -> dict[str, str]:
    # must succeed: an empty answer would read as "no refs" (a rollback would keep the refs it should delete)
    proc = git.run(["for-each-ref", "--format=%(objectname) %(refname)"], cwd=repo, spec=_wt_spec(repo))
    out = {}
    for line in proc.stdout.decode("utf-8", errors="surrogateescape").split("\n"):
        sha, _, name = line.partition(" ")
        if is_sha(sha) and name:
            out[name] = sha
    return out


def _update_refs(git: Git, repo: Path, cmds: Sequence[tuple[str, ...]]) -> None:
    if not cmds:
        return
    chunks = []
    for verb, ref, *values in cmds:
        arity = {"create": 1, "update": 2, "delete": 1}[verb]
        values = (list(values) + [""] * arity)[:arity]
        chunks.append(f"{verb} {ref}".encode() + b"\x00" + b"".join(v.encode() + b"\x00" for v in values))
    payload = b"".join(chunks)
    git.run(["update-ref", "--stdin", "-z"], cwd=repo, spec=_wt_spec(repo, identity=True), input=payload)


def _stash_list(git: Git, repo: Path) -> list[str]:
    proc = git.run(["stash", "list", "-z", "--format=%H"], cwd=repo, spec=_wt_spec(repo))  # rc 0 without a stash
    return [x.decode("ascii") for x in proc.stdout.split(b"\x00") if x]


def _stash_depth(git: Git, repo: Path) -> int:
    return len(_stash_list(git, repo))


def _stash_commits(git: Git, repo: Path) -> set[str]:
    return set(_stash_list(git, repo))


def _store_stash(git: Git, repo: Path, stash: Sequence[tuple[str, str]], *, skip: set[str] = frozenset()) -> None:
    for commit, message in reversed(stash):
        if commit in skip:
            continue
        git.run(
            ["stash", "store", "-q", "-m", message or "stash", commit],
            cwd=repo,
            spec=_wt_spec(repo, identity=True),
        )


def _umask() -> int:
    try:
        with open("/proc/self/status", encoding="ascii") as fh:
            for line in fh:
                if line.startswith("Umask:"):
                    return int(line.split()[1], 8)
    except (OSError, ValueError):
        pass
    current = os.umask(0o022)
    os.umask(current)
    return current


# ---------------------------------------------------------------------------------------------------------
# Quarantine (§9.5 steps 1–3)
# ---------------------------------------------------------------------------------------------------------


def stream_pack(
    git: Git, store: BlockSource, pack_id: str, qdir: Path, *, cancelled: Callable[[], bool] = _never
) -> None:
    """Feed the pack object block by block into ``index-pack --stdin --fix-thin --strict`` inside ``qdir``."""
    strict = "--strict=" + ",".join(f"{i}=error" for i in FSCK_ERROR_IDS)
    proc = git.popen_stdin(
        ["--git-dir", str(qdir), "index-pack", "--stdin", "--fix-thin", strict], cwd=None, spec=RECEIVED
    )
    assert proc.stdin is not None  # noqa: S101 - PIPE requested
    broken = False
    try:
        for chunk in iter_object(store, pack_id, cancelled=cancelled):
            try:
                proc.stdin.write(chunk)
            except BrokenPipeError:
                broken = True
                break
    except BaseException:
        proc.kill()
        raise
    finally:
        with contextlib.suppress(BrokenPipeError, OSError):
            proc.stdin.close()
        rc = proc.wait()
    if rc != 0 or broken:
        err = b""
        if proc.stderr is not None:
            with contextlib.suppress(OSError, ValueError):
                proc.stderr.seek(0)
                err = proc.stderr.read()[-1024:]
        raise VerifyFailed(
            "the received git data is damaged: git refused it (git index-pack)",
            stage="index-pack",
            stderr=err.decode(errors="replace"),
        )


def _fsck(git: Git, qdir: Path) -> None:
    alternates = qdir / "objects" / "info" / "alternates"
    saved = alternates.read_bytes() if alternates.exists() else None
    if saved is not None:
        alternates.unlink()
    try:
        extra = [arg for i in FSCK_ERROR_IDS for arg in ("-c", f"fsck.{i}=error")]
        if saved is not None:
            # A thin update pack may reference .gitmodules/.gitattributes blobs that live only in the destination;
            # index-pack --strict already checked them through the alternate, fsck here sees the pack alone.
            extra += ["-c", "fsck.gitmodulesMissing=ignore", "-c", "fsck.gitattributesMissing=ignore"]
        proc = git.run(
            ["--git-dir", str(qdir), *extra, "fsck", "--strict", "--no-dangling", "--no-reflogs", "--no-progress"],
            cwd=None,
            spec=RECEIVED,
            check=False,
        )
    finally:
        if saved is not None:
            alternates.write_bytes(saved)
    if proc.returncode != 0:
        raise VerifyFailed(
            "the received git data failed git's integrity check (git fsck)",
            stage="fsck",
            stderr=proc.stderr[-1024:].decode(errors="replace"),
        )


def _verify_refs(git: Git, qdir: Path, item: _Item) -> None:
    gd = _bare(qdir)
    for name, sha in item.refs.items():
        validate_ref(git, name)
        rev = sha if name.startswith("refs/tags/") else sha + "^{commit}"
        if not _exists(git, gd, None, RECEIVED, rev):
            raise VerifyFailed(
                "a received git reference (a branch, tag or similar) points to git data that was not sent",
                stage="refs",
                ref=name,
            )
    if item.head_ref is not None:
        validate_ref(git, item.head_ref)
    for sha in (item.index_commit, item.worktree_commit, *(c for c, _ in item.stash)):
        if not _exists(git, gd, None, RECEIVED, sha + "^{commit}"):
            raise VerifyFailed(
                "the saved state of the repository (staged or uncommitted changes, or a stash entry) is missing from "
                "the received git data",
                stage="refs",
                commit=sha,
            )
    if item.head_commit is not None and not _exists(git, gd, None, RECEIVED, item.head_commit + "^{commit}"):
        raise VerifyFailed("the checked-out commit (HEAD) is missing from the received git data", stage="refs")
    if item.head_ref is not None and item.head_ref in item.refs and item.refs[item.head_ref] != item.head_commit:
        raise VerifyFailed("the received checked-out commit (HEAD) does not match its branch", stage="refs")
    if _rev(git, gd, None, RECEIVED, item.index_commit + "^{tree}") != item.index_tree:
        raise VerifyFailed(
            "the received staged changes (git index) do not match what was announced for them", stage="refs"
        )
    if _rev(git, gd, None, RECEIVED, item.worktree_commit + "^{tree}") != item.worktree_tree:
        raise VerifyFailed("the received uncommitted changes do not match what was announced for them", stage="refs")
    i_parent = _rev(git, gd, None, RECEIVED, item.index_commit + "^1")
    if i_parent != item.head_commit:
        raise VerifyFailed(
            "the received staged changes (git index) are not based on the checked-out commit (HEAD)", stage="refs"
        )
    if _rev(git, gd, None, RECEIVED, item.worktree_commit + "^1") != item.index_commit:
        raise VerifyFailed("the received uncommitted changes are not based on the staged changes", stage="refs")


def quarantine_and_verify(
    git: Git,
    store: BlockSource,
    item_pack: dict,
    qdir: Path,
    *,
    alternates: Path | None,
    cancelled: Callable[[], bool] = _never,
) -> Path:
    """Steps 1–3 of DESIGN §9.5. ``qdir`` is always recreated (a failed or resumed quarantine is never reused);
    ``alternates`` is the destination's object directory (update/return mode). Any failure deletes ``qdir`` and
    raises ``VerifyFailed`` (or ``PolicyDenied`` for a forbidden ref name)."""
    item = parse_item(item_pack)
    qdir = Path(qdir)
    shutil.rmtree(qdir, ignore_errors=True)
    qdir.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    try:
        git.run(
            ["init", "-q", "--bare", "--template=", f"--object-format={item.fmt}", str(qdir)], cwd=None, spec=RECEIVED
        )
        os.chmod(qdir, 0o700)
        if alternates is not None:
            (qdir / "objects" / "info").mkdir(parents=True, exist_ok=True)
            (qdir / "objects" / "info" / "alternates").write_text(str(alternates) + "\n", encoding="utf-8")
        if item.pack is not None:
            stream_pack(git, store, item.pack, qdir, cancelled=cancelled)
        _fsck(git, qdir)
        _verify_refs(git, qdir, item)
    except BaseException:
        shutil.rmtree(qdir, ignore_errors=True)
        raise
    return qdir


def transfer_pack(qdir: Path, dest_gitdir: Path) -> None:
    """Copy the verified pack(s) of ``qdir`` into ``dest_gitdir/objects/pack`` (temp name, fsync, rename; the
    ``.idx`` last, so git never sees an index without its pack)."""
    src = Path(qdir) / "objects" / "pack"
    dst = Path(dest_gitdir) / "objects" / "pack"
    if not src.is_dir():
        return
    dst.mkdir(parents=True, exist_ok=True)
    names = sorted(p.name for p in src.iterdir() if p.name.startswith("pack-"))
    order = [n for n in names if n.endswith(".pack")] + [n for n in names if n.endswith(".rev")]
    order += [n for n in names if n.endswith(".idx")]
    for name in order:
        final = dst / name
        if final.exists():
            continue
        # unique per attempt: a restarted process may carry the pid of the one that died (containers) and must not
        # trip over its temp file, nor take over one a live writer still fills
        tmp = dst / f".tmp-ctxh-{os.getpid()}-{secrets.token_hex(4)}-{name}"
        with open(src / name, "rb") as fin:
            fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0), 0o444)
            try:
                with os.fdopen(fd, "wb") as fout:
                    shutil.copyfileobj(fin, fout, 1024 * 1024)
                    fout.flush()
                    os.fsync(fout.fileno())
                os.rename(tmp, final)
            except BaseException:
                with contextlib.suppress(OSError):
                    os.unlink(tmp)
                raise
    exchange.fsync_dir(dst)


# ---------------------------------------------------------------------------------------------------------
# Remote config and LFS (§9.5 steps 5–6)
# ---------------------------------------------------------------------------------------------------------


def write_remote_config(git: Git, repo: Path, remotes: Sequence[dict], upstreams: dict) -> list[str]:
    """Write the remotes and upstreams of the pack document into ``repo``'s config — only the five keys
    ``remote.<n>.url``/``pushurl``/``fetch`` (fixed default refspec) and ``branch.<b>.remote``/``merge``, each with
    ``git config --file <cfg> --end-of-options``; existing remotes are left alone. Invalid entries are skipped
    and returned as warnings (DESIGN §9.5 step 5)."""
    _, common = git_dirs(git, Path(repo))
    cfg = common / "config"
    spec = RECEIVED
    warnings: list[str] = []
    written: set[str] = set()

    def has(key: str) -> bool:
        return git.run(["config", "--file", str(cfg), "--get", key], cwd=None, spec=spec, check=False).returncode == 0

    def put(key: str, value: str) -> None:
        git.run(["config", "--file", str(cfg), "--end-of-options", key, value], cwd=None, spec=spec)

    for remote in remotes:
        try:
            name, url = validate_remote(remote.get("name"), remote.get("fetch_url"))  # type: ignore[arg-type]
        except PolicyDenied as exc:
            warnings.append(
                f"git remote {str(remote.get('name'))[:64]!r} was not set up in the received copy: {exc.message}"
            )
            continue
        if has(f"remote.{name}.url"):
            written.add(name)
            continue
        push = remote.get("push_url")
        push_url = None
        if push is not None:
            try:
                push_url = validate_remote(name, push)[1]
            except PolicyDenied as exc:
                warnings.append(
                    f"the push address of git remote {name!r} was not set up in the received copy: {exc.message}"
                )
        put(f"remote.{name}.url", url)
        if push_url:
            put(f"remote.{name}.pushurl", push_url)
        put(f"remote.{name}.fetch", f"+refs/heads/*:refs/remotes/{name}/*")
        written.add(name)
    for branch, up in upstreams.items():
        remote, merge = up.get("remote"), up.get("merge")
        try:
            validate_ref(git, "refs/heads/" + branch)
            validate_ref(git, merge)  # type: ignore[arg-type]
        except PolicyDenied:
            warnings.append(
                f"the upstream of branch {branch[:64]!r} (the remote branch it pulls from) was not set up in the "
                "received copy; set it there with `git branch --set-upstream-to` if you need it"
            )
            continue
        if remote not in written or not str(merge).startswith("refs/heads/"):
            warnings.append(
                f"the upstream of branch {branch[:64]!r} (the remote branch it pulls from) was not set up in the "
                "received copy; set it there with `git branch --set-upstream-to` if you need it"
            )
            continue
        if has(f"branch.{branch}.remote"):
            continue
        put(f"branch.{branch}.remote", remote)  # type: ignore[arg-type]
        put(f"branch.{branch}.merge", merge)  # type: ignore[arg-type]
    return warnings


_OID_RE = re.compile(r"[0-9a-f]{64}")


def place_lfs(git: Git, repo: Path, store, lfs_manifest: str | None, *, checkout: bool = True) -> list[str]:
    """Place shipped LFS objects into ``<common>/lfs/objects`` after checking ``sha256(content) == oid`` and the
    size (SEC 3.5); a mismatching object is refused and reported. Nothing contacts a network; ``git lfs checkout``
    (local) runs only when ``git-lfs`` exists, otherwise the pointers stay. Returns warnings."""
    if lfs_manifest is None:
        return []
    doc = read_json_object(store, lfs_manifest)
    if not isinstance(doc, dict) or doc.get("kind") != "ctxh.tree" or not isinstance(doc.get("entries"), list):
        raise BadRequest("invalid LFS manifest", field="lfs_objects")
    _, common = git_dirs(git, Path(repo))
    base = common / "lfs" / "objects"
    tmpdir = common / "lfs" / "tmp"
    tmpdir.mkdir(parents=True, exist_ok=True, mode=0o700)
    warnings: list[str] = []
    placed = 0
    for entry in doc["entries"]:
        oid = entry.get("path") if isinstance(entry, dict) else None
        size = entry.get("size") if isinstance(entry, dict) else None
        obj = entry.get("object") if isinstance(entry, dict) else None
        if not isinstance(oid, str) or not _OID_RE.fullmatch(oid) or not isinstance(size, int) or not is_sha(obj):
            warnings.append(
                "a large file stored with Git LFS was not placed: its entry in the received data is not valid"
            )
            continue
        final = base / oid[:2] / oid[2:4] / oid
        if final.exists():
            continue
        tmp = tmpdir / f"ctxh-{oid}-{os.getpid()}"
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0), 0o600)
        h = hashlib.sha256()
        n = 0
        try:
            with os.fdopen(fd, "wb") as fh:
                for raw in iter_object(store, obj, max_size=size + 1):
                    fh.write(raw)
                    h.update(raw)
                    n += len(raw)
        except BaseException:
            with contextlib.suppress(OSError):
                tmp.unlink()
            raise
        if h.hexdigest() != oid or n != size:
            tmp.unlink()
            warnings.append(
                f"a large file stored with Git LFS (object {oid[:12]}) was not placed: its content does not match its "
                "checksum or size"
            )
            continue
        final.parent.mkdir(parents=True, exist_ok=True)
        os.chmod(tmp, 0o644 & ~_umask())
        os.rename(tmp, final)
        placed += 1
    if placed and checkout:
        warnings += lfs_checkout(git, Path(repo))
    return warnings


_NO_LFS = (
    "git-lfs is not installed on the receiving machine, so large files stored with Git LFS stay placeholder files "
    "(small text files that only name the real content). Install git-lfs there, then run `git lfs checkout` in the "
    "repository"
)

_LINK_MODE = b"120000"
_REPARSE_LINKS = frozenset(
    tag
    for tag in (getattr(stat, "IO_REPARSE_TAG_SYMLINK", None), getattr(stat, "IO_REPARSE_TAG_MOUNT_POINT", None))
    if tag is not None
)
"""Windows reparse tags that redirect a path like a link does (symbolic link, junction)."""


LFS_FILTER: tuple[tuple[str, str], ...] = (
    ("filter.lfs.clean", "git-lfs clean -- %f"),
    ("filter.lfs.smudge", "git-lfs smudge -- %f"),
    ("filter.lfs.process", "git-lfs filter-process"),
    ("filter.lfs.required", "true"),
)
"""The filter ``git lfs install`` writes, declared on the command line of the plugin's one ``git lfs checkout`` call
(``-c`` wins over the profile's emptied drivers). The received profile nulls the global and system configuration
and empties every filter driver; without a declared filter git-lfs answers "Git LFS is not installed" with exit
code 0 and fills nothing."""


LFS_SAFE_VERSION = (3, 7, 1)
"""git-lfs checks for symbolic links before it writes a file from this release on and removes the file it replaces
(CVE-2025-26625, GHSA-6pvw-g552-53c5); older releases write through a link."""

_LFS_VERSION_RE = re.compile(rb"git-lfs/(\d+)\.(\d+)\.(\d+)")


def lfs_version(git: Git, cwd: Path | None) -> tuple[int, int, int] | None:
    """``(major, minor, patch)`` of the git-lfs git starts (``git lfs version``), None when it cannot be read."""
    try:
        proc = git.run(["lfs", "version"], cwd=cwd, spec=RECEIVED, check=False, timeout=30)
    except (OSError, GitCommandError):
        return None
    match = _LFS_VERSION_RE.search(proc.stdout or b"") if proc.returncode == 0 else None
    return (int(match.group(1)), int(match.group(2)), int(match.group(3))) if match else None


def _lfs_link_warning(path: str, version: tuple[int, int, int] | None) -> str:
    """``path``: the link in the way; ``""`` when the paths could not be checked at all."""
    what = (
        f"{path!r} in the repository is a symbolic link (a shortcut to another place)"
        if path
        else "the plugin could not check the paths git lfs checkout would write for symbolic links"
    )
    which = (
        f"git-lfs here is version {'.'.join(map(str, version))}, older than 3.7.1"
        if version is not None
        else "the version of git-lfs here could not be read"
    )
    return (
        f"Large files stored with Git LFS stay placeholder files: {what}, and {which}. Older git-lfs versions can "
        "follow such a link and write outside the repository. Update git-lfs to 3.7.1 or newer, check the link, then "
        "run git lfs checkout in the repository."
    )


def _lfs_link_stops(git: Git, link: str | None, cwd: Path | None) -> list[str]:
    """The warning when a link (``link``; ``""`` = not checkable) stops the LFS checkout: only while git-lfs is
    older than ``LFS_SAFE_VERSION`` or its version cannot be read. Empty when the checkout may run."""
    if link is None:
        return []
    version = lfs_version(git, cwd)
    if version is not None and version >= LFS_SAFE_VERSION:
        return []
    return [_lfs_link_warning(link, version)]


def _link_on_disk(root: Path, raw: bytes, checked: set[bytes], ignore: frozenset[bytes]) -> bytes | None:
    """The part of the repo-relative path ``raw`` — the path itself or a directory on the way to it — that is a
    symbolic link (or a Windows junction) under ``root`` now; None when there is none. ``checked``: directories
    already found to be real ones. ``ignore``: links git's own update replaces before the LFS checkout runs (tracked
    links of the tree the work tree matches now). A component that cannot be inspected counts as a link
    (fail-closed)."""
    parts = raw.split(b"/")
    for i in range(1, len(parts) + 1):
        prefix = b"/".join(parts[:i])
        if prefix in checked:
            continue
        if prefix in ignore:
            return None
        try:
            st = os.lstat(os.path.join(root, os.fsdecode(prefix)))
        except (FileNotFoundError, NotADirectoryError):
            return None  # nothing there yet: git-lfs creates it as a plain file or directory
        except (OSError, ValueError):
            return prefix
        if stat.S_ISLNK(st.st_mode) or getattr(st, "st_reparse_tag", 0) in _REPARSE_LINKS:
            return prefix
        if i < len(parts):
            if not stat.S_ISDIR(st.st_mode):
                return None
            checked.add(prefix)
    return None


def lfs_link(
    git: Git,
    root: Path,
    listings: Sequence[Sequence[str]],
    *,
    cwd: Path | None,
    spec: GitEnvSpec,
    env_extra: dict | None = None,
    ignore: frozenset[bytes] = frozenset(),
) -> str | None:
    """The first path through which ``git lfs checkout`` could write via a link (catalog review 2026-11-10; git-lfs
    before 3.7.1 follows links when it writes a file, CVE-2025-26625 / GHSA-6pvw-g552-53c5): a link entry (mode
    120000) in one of the ``listings`` (``ls-tree -r -z`` / ``ls-files -s -z`` argv lists; records
    ``<mode> …<TAB><path>``), or the link a listed path is or passes through in the work tree ``root`` now
    (``_link_on_disk``). None when there is none."""
    checked: set[bytes] = set()
    for args in listings:
        records = git.iter_z(list(args), cwd=cwd, spec=spec, env_extra=env_extra)
        try:
            for rec in records:
                meta, sep, path = rec.partition(b"\t")
                if not sep or not path:
                    continue
                if meta.split(b" ", 1)[0] == _LINK_MODE:
                    return display_path(path)
                link = _link_on_disk(root, path, checked, ignore)
                if link is not None:
                    return display_path(link)
        finally:
            records.close()
    return None


def _ls_tree(gitdir_args: Sequence[str], tree: str) -> list[str]:
    return [*gitdir_args, "ls-tree", "-r", "-z", "--full-tree", "--end-of-options", tree]


def lfs_checkout(git: Git, repo: Path, trees: Sequence[str] = ()) -> list[str]:
    """``git lfs checkout`` (local only, received profile) when ``git-lfs`` exists; else a warning that the
    pointers stay. It runs after the plugin's own checkout, which writes every file from its blob (the pointer
    text): fresh mode at the end of PREPARE (still in the 0700 partial, H8), update/return mode in commit step c1
    after the work tree moved. It is skipped with a warning (the pointers stay) when a path git-lfs may write —
    of HEAD, of the index or of ``trees`` (the received work-tree and index trees) — is a link or passes through
    one (``lfs_link``) and git-lfs is older than ``LFS_SAFE_VERSION`` or its version cannot be read."""
    if not shutil.which("git-lfs"):
        return [_NO_LFS]
    repo = Path(repo)
    spec = _wt_spec(repo)
    head = _rev(git, [], repo, spec, "HEAD^{tree}")
    listings = [["ls-files", "-s", "-z"], *(_ls_tree([], t) for t in dict.fromkeys((*trees, head)) if t)]
    try:
        link = lfs_link(git, repo, listings, cwd=repo, spec=spec)
    except GitCommandError:
        link = ""  # the paths could not be listed: as a link in the way (fail-closed)
    stops = _lfs_link_stops(git, link, repo)
    if stops:
        return stops
    declared = [arg for key, value in LFS_FILTER for arg in ("-c", f"{key}={value}")]
    proc = git.run([*declared, "lfs", "checkout"], cwd=repo, spec=spec, check=False)
    if proc.returncode == 0:
        return []
    return [
        "git lfs checkout failed, so large files stored with Git LFS may still be placeholder files. Run git lfs "
        "checkout in the repository."
    ]


def _lfs_tool_warnings(
    git: Git, q: Path, item: _Item, dest: Path, base: str | None, env_extra: dict | None = None
) -> list[str]:
    """Update/return PREPARE: the c1 tail cannot report, so a missing git-lfs is named here (H8), and so is a link
    that will stop the tail's LFS checkout (``lfs_link`` over the received trees and the destination as it is now;
    tracked links of ``base`` — the tree the work tree matches now — are replaced by git's own update first; a
    git-lfs from ``LFS_SAFE_VERSION`` on runs anyway)."""
    if not item.lfs:
        return []
    if not shutil.which("git-lfs"):
        return [_NO_LFS]
    ignore: set[bytes] = set()
    trees = dict.fromkeys(t for t in (item.worktree_tree, item.index_tree, item.head_commit) if t)
    try:
        if base is not None:
            records = git.iter_z(_ls_tree(_bare(q), base), cwd=None, spec=RECEIVED, env_extra=env_extra)
            try:
                for rec in records:
                    meta, sep, path = rec.partition(b"\t")
                    if sep and meta.split(b" ", 1)[0] == _LINK_MODE:
                        ignore.add(path)
            finally:
                records.close()
        link = lfs_link(
            git,
            dest,
            [_ls_tree(_bare(q), t) for t in trees],
            cwd=None,
            spec=RECEIVED,
            env_extra=env_extra,
            ignore=frozenset(ignore),
        )
    except GitCommandError:
        link = ""  # as the tail decides: paths it cannot list stop the LFS checkout
    return _lfs_link_stops(git, link, dest)


# ---------------------------------------------------------------------------------------------------------
# Path safety and size pre-check
# ---------------------------------------------------------------------------------------------------------


def path_issues(paths: Sequence[str], rules: PlatformRules) -> list[tuple[str, str]]:
    """``(path, reason)`` for every received path that violates ``paths.check_rel`` on this target. On POSIX
    targets control characters and non-UTF-8 bytes are legal file names that git reproduces
    (``check_rel(..., allow_control=True)``, W095); every other rule (``.git`` spellings, traversal, length,
    Windows names) applies."""
    if rules.windows and not rules.long_paths:
        # git runs with core.longpaths=true on a Windows host (gitops, DESIGN §9.2/§9.4, M25): over-long paths
        # check out; the rest of the Windows rules still apply
        rules = dataclasses.replace(rules, long_paths=True)
    issues = []
    for p in paths:
        try:
            check_rel(p, rules, allow_control=True)
        except PolicyDenied as exc:
            issues.append((p, str(exc.details.get("reason", "unsafe"))))
    return issues


def _tree_budget(
    git: Git,
    qdir: Path,
    tree: str,
    *,
    max_entries: int,
    max_bytes: int | None,
    what: str,
    pointers: Counter[str] | None = None,
) -> int:
    """Blob bytes of ``tree`` in the quarantine, refused as soon as the listing passes ``max_entries`` entries
    or ``max_bytes`` bytes — git stops there instead of listing everything a few KiB of pack can describe
    (SEC 2.5; M23 for the index tree, receiver side of M24). ``pointers`` (given): counts the entries per blob of a
    size an LFS pointer can have (``_lfs_bytes``, R3-M3)."""
    total = entries = 0
    records = git.iter_z(
        [*_bare(qdir), "ls-tree", "-r", "-l", "-z", "--full-tree", "--end-of-options", tree], cwd=None, spec=RECEIVED
    )
    try:
        for rec in records:
            if not rec:
                continue
            entries += 1
            if entries > max_entries:
                raise PayloadTooLarge(
                    f"the {what} has more files than the max_files setting on the receiving machine allows",
                    entries=entries,
                    max_files=max_entries,
                    field="max_files",
                )
            meta = rec.partition(b"\t")[0].split()
            if len(meta) == 4 and meta[1] == b"blob" and meta[3].isdigit():
                size = int(meta[3])
                total += size
                if max_bytes is not None and total > max_bytes:
                    raise PayloadTooLarge(
                        f"the {what} is larger than the max_total_gb setting on the receiving machine allows",
                        bytes=total,
                        max_bytes=max_bytes,
                    )
                if pointers is not None and LFS_MIN_POINTER <= size <= LFS_MAX_POINTER:
                    pointers[meta[2].decode("ascii")] += 1
    finally:
        records.close()
    return total


RoomCheck = Callable[[int, Path, int, str], None]
"""``(declared bytes, where, bytes written there, what)``: the job-wide byte cap and free-space check of the workspace
transaction (``materialize``, H11); raises ``PayloadTooLarge`` | ``InsufficientStorage``."""


def _lfs_sizes(store: BlockSource, lfs_manifest: str) -> dict[str, int]:
    """``{oid: size}`` of the valid entries of an item's LFS manifest (the ones ``place_lfs`` would place)."""
    doc = read_json_object(store, lfs_manifest)
    if not isinstance(doc, dict) or doc.get("kind") != "ctxh.tree" or not isinstance(doc.get("entries"), list):
        raise BadRequest("invalid LFS manifest", field="lfs_objects")
    sizes: dict[str, int] = {}
    for entry in doc["entries"]:
        oid = entry.get("path") if isinstance(entry, dict) else None
        size = entry.get("size") if isinstance(entry, dict) else None
        obj = entry.get("object") if isinstance(entry, dict) else None
        if isinstance(oid, str) and _OID_RE.fullmatch(oid) and isinstance(size, int) and size >= 0 and is_sha(obj):
            sizes[oid] = max(size, sizes.get(oid, 0))
    return sizes


def _lfs_bytes(
    git: Git,
    qdir: Path,
    item: _Item,
    store: BlockSource,
    pointers: Counter[str],
    local_objects: Path | None,
) -> int:
    """What the item's LFS content writes beyond its pointer blobs (R3-M3), counted before anything of it is written:
    every shipped object ``place_lfs`` places (sizes from the pack item's LFS manifest; one the destination's
    ``local_objects`` already holds is not placed again) and — only when git-lfs exists here, i.e. when the plugin's
    ``git lfs checkout`` writes them — the object once per pointer file of the received work tree whose object is
    shipped or already lies in ``local_objects``. Many pointers to one object thus count as many copies (as H11).
    Pointers to objects nobody holds stay pointers and count as their blob only."""
    if item.lfs is None:
        return 0
    sizes = _lfs_sizes(store, item.lfs)

    def local_size(oid: str) -> int | None:
        if local_objects is None:
            return None
        try:
            st = os.stat(local_objects / oid[:2] / oid[2:4] / oid)
        except (OSError, ValueError):
            return None
        return st.st_size if stat.S_ISREG(st.st_mode) else None

    total = sum(size for oid, size in sizes.items() if local_size(oid) is None)
    if pointers and shutil.which("git-lfs"):
        for blob, (oid, _declared) in lfs_pointer_blobs(git, _bare(qdir), None, RECEIVED, pointers).items():
            size = sizes.get(oid)
            if size is None:
                size = local_size(oid)
            if size is not None:
                total += size * pointers[blob]
    return total


def _precheck(
    git: Git,
    qdir: Path,
    item: _Item,
    dest_for_disk: Path,
    cfg: PolicyConfig,
    room: RoomCheck | None = None,
    *,
    store: BlockSource | None = None,
    local_lfs: Path | None = None,
) -> None:
    """Size, entry and free-space checks of a received work tree before anything of it is written: its blob bytes
    plus its LFS content (``_lfs_bytes``, R3-M3 — needs ``store``; ``local_lfs`` is the destination's own LFS object
    store in update/return mode) against ``max_total_bytes``, × 1.1 against the free space, then the job's ``room``."""
    pointers: Counter[str] | None = Counter() if item.lfs is not None and store is not None else None
    total = _tree_budget(
        git,
        qdir,
        item.worktree_tree,
        max_entries=cfg.max_files,
        max_bytes=cfg.max_total_bytes,
        what="repository",
        pointers=pointers,
    )
    if item.index_tree != item.worktree_tree:  # I becomes the index file: its entries are capped like W's (M23)
        _tree_budget(
            git, qdir, item.index_tree, max_entries=cfg.max_files, max_bytes=None, what="staging area (git index)"
        )
    if pointers is not None:
        assert store is not None  # noqa: S101 - pointers are counted only with a store
        total += _lfs_bytes(git, qdir, item, store, pointers, local_lfs)
        if total > cfg.max_total_bytes:
            raise PayloadTooLarge(
                "the repository's files together with its large files stored with Git LFS are larger than the "
                "max_total_gb setting on the receiving machine allows",
                bytes=total,
                max_bytes=cfg.max_total_bytes,
            )
    probe = dest_for_disk
    while not probe.exists() and probe != probe.parent:
        probe = probe.parent
    free = shutil.disk_usage(probe).free
    if total * _DISK_MARGIN > free:
        raise InsufficientStorage(
            "not enough free space for the repository",
            need_bytes=int(total * _DISK_MARGIN),
            free_bytes=free,
            path=str(probe),
        )
    if room is not None:
        room(total, probe, total, "repository")


def _paths_of(git: Git, qdir: Path, tree: str) -> list[str]:
    return GitProbe(git, profile="received").ls_tree_paths(str(qdir), tree)


# ---------------------------------------------------------------------------------------------------------
# What lies in the way of an in-place update (B2)
# ---------------------------------------------------------------------------------------------------------


def _in_base(git: Git, repo: Path, base: str, rel: bytes, env: dict | None) -> bool:
    """Does ``base`` (a commit or tree the destination provably holds) contain ``rel``?"""
    proc = git.run(
        ["cat-file", "-e", "--end-of-options", base.encode("ascii") + b":" + rel],
        cwd=repo,
        spec=_wt_spec(repo),
        env_extra=env,
        check=False,
    )
    return proc.returncode == 0


def _base_below(git: Git, repo: Path, base: str, rel: bytes, env: dict | None) -> set[bytes]:
    """Paths (relative to ``rel``) that ``base`` holds below the directory ``rel``; empty when it holds none."""
    proc = git.run(
        ["ls-tree", "-r", "-z", "--name-only", "--end-of-options", base.encode("ascii") + b":" + rel],
        cwd=repo,
        spec=_wt_spec(repo),
        env_extra=env,
        check=False,
    )
    if proc.returncode != 0:
        return set()
    return {p for p in proc.stdout.split(b"\x00") if p}


def _fold(name: bytes) -> str:
    # the comparison key of paths.fold_key on a case-insensitive target
    return unicodedata.normalize("NFC", unicodedata.normalize("NFC", os.fsdecode(name)).casefold())


def _disk_rel(root: bytes, rel: bytes, case_insensitive: bool) -> bytes:
    """``rel`` as the file system spells it: on a case-insensitive one the stored names of its components (a
    case-only rename of a tracked file is no obstruction); ``rel`` itself elsewhere."""
    if not case_insensitive:
        return rel
    out: list[bytes] = []
    for part in rel.split(b"/"):
        parent = os.path.join(root, *out) if out else root
        try:
            names = os.listdir(parent)
        except OSError:
            names = []
        want = _fold(part)
        out.append(next((n for n in names if _fold(n) == want), part))
    return b"/".join(out)


def _entries_below(path: bytes) -> Iterator[bytes]:
    """Relative names of everything below the directory ``path`` that is not a directory (links not followed);
    an unreadable directory is yielded itself (it cannot be shown to hold nothing)."""
    stack = [b""]
    while stack:
        rel = stack.pop()
        try:
            with os.scandir(os.path.join(path, rel) if rel else path) as it:
                children = [(c.name, c.is_dir(follow_symlinks=False)) for c in it]
        except OSError:
            yield rel or b"."
            continue
        for name, is_dir in children:
            child = os.path.join(rel, name) if rel else name
            if is_dir:
                stack.append(child)
            else:
                yield child


def obstructions(
    git: Git,
    repo: Path,
    base: str,
    added: Sequence[str],
    *,
    case_insensitive: bool = False,
    env: dict | None = None,
    limit: int = 5,
) -> list[str]:
    """Paths at the destination that the forward step would overwrite or delete although ``base`` does not hold
    them (B2) — up to ``limit``. ``base`` is what the destination provably holds (H0 in update mode, the out-state
    work tree on the return trip), ``added`` the paths the received work tree has and ``base`` lacks. git's
    two-way ``read-tree -u -m`` treats ignored entries as expendable (git ≥ 2.35) and the clean-status check never
    lists them, so each added path is checked on disk: something at the path itself, a non-directory at one of its
    parent directories, or anything inside a directory the path replaces that ``base`` does not hold."""
    root = os.fsencode(repo)
    prefixes: dict[bytes, str] = {}
    found: list[str] = []

    def note(rel: bytes) -> None:
        shown = os.fsdecode(rel)
        if shown not in found:
            found.append(shown)

    def prefix_kind(pre: bytes) -> str:
        try:
            st = os.lstat(os.path.join(root, pre))
        except (FileNotFoundError, NotADirectoryError):
            return "absent"
        if stat.S_ISDIR(st.st_mode):
            return "dir"
        return "replaced" if _in_base(git, repo, base, _disk_rel(root, pre, case_insensitive), env) else "blocked"

    for rel in added:
        if len(found) >= limit:
            break
        rb = os.fsencode(rel)
        parts = rb.split(b"/")
        stopped = False
        for i in range(1, len(parts)):
            pre = b"/".join(parts[:i])
            kind = prefixes.get(pre)
            if kind is None:
                kind = prefixes[pre] = prefix_kind(pre)
            if kind == "dir":
                continue
            if kind == "blocked":
                note(pre)
            stopped = True
            break
        if stopped:
            continue
        try:
            st = os.lstat(os.path.join(root, rb))
        except (FileNotFoundError, NotADirectoryError):
            continue
        disk = _disk_rel(root, rb, case_insensitive)
        if stat.S_ISDIR(st.st_mode):
            known = _base_below(git, repo, base, disk, env)
            for sub in _entries_below(os.path.join(root, disk)):
                if sub not in known:
                    note(disk + b"/" + sub)
                    break
        elif not (disk != rb and _in_base(git, repo, base, disk, env)):
            note(rb)
    return found[:limit]


def _new_dirs(repo: Path, added: Sequence[str]) -> tuple[str, ...]:
    """The parent directories of ``added`` (relative, as git names them) that are no directory at ``repo`` now —
    what the forward step will create (R2-L3). A missing directory's descendants are missing too (not probed)."""
    root = os.fsencode(repo)
    kind: dict[bytes, bool] = {}  # prefix -> is a directory now
    out: list[bytes] = []
    for rel in added:
        parts = os.fsencode(rel).split(b"/")
        missing = False
        for i in range(1, len(parts)):
            pre = b"/".join(parts[:i])
            if pre not in kind:
                if missing:
                    kind[pre] = False
                else:
                    try:
                        kind[pre] = stat.S_ISDIR(os.lstat(os.path.join(root, pre)).st_mode)
                    except (FileNotFoundError, NotADirectoryError):
                        kind[pre] = False
                if not kind[pre]:
                    out.append(pre)
            missing = missing or not kind[pre]
    return tuple(os.fsdecode(p) for p in out)


def _refuse_obstructions(
    git: Git, repo: Path, base: str, added: Sequence[str], *, case_insensitive: bool, env: dict | None = None
) -> None:
    found = obstructions(git, repo, base, added, case_insensitive=case_insensitive, env=env)
    if found:
        shown = ", ".join(repr(p[:200]) for p in found)
        raise ConflictError(
            "files that git does not track (or ignores) lie in the repository at the destination where the handover "
            f"would write ({shown}); the plugin never overwrites them",
            kind="dirty",
            paths=found,
            path=str(repo),
        )


# ---------------------------------------------------------------------------------------------------------
# What stays here although the pack does not hold it
# ---------------------------------------------------------------------------------------------------------


_PLAIN = (b"100644", b"100755")
_GITLINK = b"160000"
_Entry = tuple[bytes, bytes]
"""``(mode, object id)`` of an index or tree entry; zeros: no such path."""


@dataclass(frozen=True)
class _Change:
    status: bytes
    old: _Entry
    new: _Entry


def _changes(
    git: Git, args: Sequence[str], *, cwd: Path | None, spec: GitEnvSpec, env: dict | None
) -> dict[bytes, _Change]:
    """``{path: _Change}`` of a raw ``diff-tree``/``diff-index`` listing."""
    recs = git.run(args, cwd=cwd, spec=spec, env_extra=env).stdout.split(b"\x00")
    out: dict[bytes, _Change] = {}
    for meta, path in zip(recs[::2], recs[1::2], strict=False):
        old_mode, new_mode, old, new, status = meta.lstrip(b":").split()
        out[path] = _Change(status[:1], (old_mode, old), (new_mode, new))
    return out


def _graft(
    git: Git,
    where: Sequence[str],
    tree: str,
    entries: Mapping[bytes, _Entry],
    *,
    cwd: Path | None,
    spec: GitEnvSpec,
    env: dict | None,
    scratch: Path | None,
) -> str:
    """``tree`` with ``entries`` in place of its own, as a new tree. Every other path of ``tree`` is still in it
    (``ConflictError`` otherwise: a file where another one needs a folder)."""
    with tempfile.TemporaryDirectory(prefix="graft-", dir=scratch) as tmp:
        env = {**(env or {}), "GIT_INDEX_FILE": os.path.join(tmp, "index")}
        git.run([*where, "read-tree", "--end-of-options", tree], cwd=cwd, spec=spec, env_extra=env)
        _index_info(git, where, entries, cwd=cwd, spec=spec, env=env)
        new = git.out([*where, "write-tree"], cwd=cwd, spec=spec, env_extra=env)
        listing = [*where, "diff-tree", "-r", "-z", "--raw", "--no-renames", "--end-of-options", tree, new]
        if not _changes(git, listing, cwd=cwd, spec=spec, env=env).keys() <= entries.keys():
            raise ConflictError(
                "a file that has to stay at the destination is where the handover needs a folder, or the reverse",
                kind="dirty",
            )
    return new


def _index_info(
    git: Git,
    where: Sequence[str],
    entries: Mapping[bytes, _Entry],
    *,
    cwd: Path | None,
    spec: GitEnvSpec,
    env: dict | None,
) -> None:
    if entries:
        lines = b"".join(b"%s %s\t%s\x00" % (mode, oid, path) for path, (mode, oid) in sorted(entries.items()))
        git.run([*where, "update-index", "-z", "--index-info"], cwd=cwd, spec=spec, env_extra=env, input=lines)


def _refuse_never_arrived(
    git: Git,
    q: Path,
    item: _Item,
    worktree_tree: str,
    back: Mapping[bytes, _Change],
    env: dict | None,
    checked_out: bool | None,
) -> None:
    """``ConflictError`` where the other machine cannot say what became of files because it never had them: a repository
    with a name that is not valid there arrives without its files (``DestMode.NO_CHECKOUT``: no index, no work tree),
    and of names that differ only in case one file is there for both. ``back``: what the pack changes here.

    ``checked_out``: what the other machine answered when it got the repository from here; the pack may say it too. When
    neither does (it went out with a plugin before 0.1.9, or never went out from here), an empty index beside a commit
    with files means that it never was, and when files are missing in it and one of the names here is not valid
    everywhere, it may never have been checked out. When it was, an empty index is somebody's work."""
    never = "the repository was never checked out on the other machine, so what is missing in it was not deleted"
    said = {checked_out, item.checked_out}
    if False in said:
        raise ConflictError(never, kind="dirty")
    empty = git.out([*_bare(q), "hash-object", "-t", "tree", "--stdin"], cwd=None, spec=RECEIVED, input=b"")
    if True not in said and item.index_tree == empty and worktree_tree != empty:
        there = _rev(git, _bare(q), None, RECEIVED, f"{item.head_commit}^{{tree}}") if item.head_commit else None
        if there != empty and (there is not None or item.worktree_tree == empty):
            raise ConflictError(never, kind="dirty")
    touched = {os.fsdecode(p) for p, c in back.items() if c.status != b"A"}
    if not touched:
        return
    args = [*_bare(q), "ls-tree", "-r", "-z", "--name-only", "--full-tree", worktree_tree]
    listed = git.run(args, cwd=None, spec=RECEIVED, env_extra=env).stdout.split(b"\x00")
    names = [os.fsdecode(p) for p in listed if p]
    if True not in said and any(c.status == b"D" for c in back.values()):
        refused = next((n for n in names if not valid_everywhere(n)), None)
        if refused is not None:
            raise ConflictError(
                "the repository may never have been checked out on the other machine, so what is missing in it may not "
                f"have been deleted (not every machine accepts the name {display_path(os.fsencode(refused))!r})",
                kind="dirty",
            )
    twins = sorted(one_file_for_two(touched, names))
    if twins:
        raise ConflictError(
            "names that differ only in upper and lower case came back changed; the other machine may have had one "
            f"file for both ({display_path(os.fsencode(twins[0]))!r})",
            kind="case_collision",
        )


def _spare(
    git: Git,
    q: Path,
    item: _Item,
    head: str | None,
    index_tree: str,
    worktree_tree: str,
    left: LeftOut,
    tmp: Path | None,
    *,
    case_insensitive: bool,
    checked_out: bool | None = None,
) -> tuple[_Item, list[tuple[str, str | None]]]:
    """``item`` with the trees the destination gets, and the ``(name, reason)`` of what stays there as it is. ``head``,
    ``index_tree`` and ``worktree_tree`` are what the destination provably holds.

    A path the received work tree lacks goes only when the sender deleted it: git tracked it there and found it gone;
    ``left`` is complete and does not name it; something else has its place there; or a commit took it away and nothing
    here goes beyond the last commit, so the history keeps it. A path whose changes the sender held back arrives as its
    last commit has it: that replaces what is here only where a commit there changed it. The same goes for a file whose
    changes the sender stashed and held back with the stash entry. What stays keeps what is staged of it.

    ``ConflictError`` (the caller puts the copy elsewhere) where neither is right: a link or a repository in place of a
    folder says nothing about the uncommitted files that are in the folder here, and a version of a file of which the
    sender held back other changes does not say what became of uncommitted changes here."""
    env = None
    if tmp is not None:
        for sub in ("info", "pack"):
            (_out_objects(tmp) / sub).mkdir(parents=True, exist_ok=True)
        env = {"GIT_ALTERNATE_OBJECT_DIRECTORIES": str(_out_objects(tmp))}

    def diff(a: str, b: str) -> dict[bytes, _Change]:
        listing = [*_bare(q), "diff-tree", "-r", "-z", "--raw", "--no-renames", "--end-of-options", a, b]
        return _changes(git, listing, cwd=None, spec=RECEIVED, env=env)

    back = diff(worktree_tree, item.worktree_tree)
    _refuse_never_arrived(git, q, item, worktree_tree, back, env, checked_out)
    lost = [p for p, c in back.items() if c.status == b"D"]
    held = item.held | left.stashed
    if not lost and not held and not left.unnamed_stash:
        return item, []
    base = head or git.out([*_bare(q), "hash-object", "-t", "tree", "--stdin"], cwd=None, spec=RECEIVED, input=b"")
    here, there, staged = diff(base, worktree_tree), diff(base, item.worktree_tree), diff(base, index_tree)
    dropped = {p for p, c in diff(item.index_tree, item.worktree_tree).items() if c.status == b"D"}
    new = {p: c.new[0] for p, c in back.items() if c.status == b"A"}
    folders = {p[:i] for p in new for i, ch in enumerate(p) if ch == 0x2F}
    folded = {_fold(p) for p in new} if case_insensitive else set()
    trees: dict[bytes, _Entry] = {}
    kept: list[tuple[str, str | None]] = []
    for path in lost:
        committed = path not in here
        above = next((new[path[:i]] for i, ch in enumerate(path) if ch == 0x2F and path[:i] in new), None)
        why = left.why(path)
        gone = path in folders or above in _PLAIN or (case_insensitive and _fold(path) in folded)
        if gone or above is not None:  # something else has its place there
            if committed or (gone and why is None):
                continue
            raise ConflictError(
                f"something else is on its way to where the destination has uncommitted files ({display_path(path)!r})",
                kind="dirty",
            )
        if why is None and (left.complete or committed or path in dropped):
            continue
        trees[path] = back[path].old
        kept.append((display_path(path), why))
    restaged = diff(index_tree, item.index_tree) if held & there.keys() & staged.keys() else {}
    for path in held & there.keys():
        # what goes would be the file as it is here, or what is staged of a file that is as the last commit has it
        goes = path in back if path in here else path in staged and path in restaged
        if there[path].status != b"D" and goes:
            raise ConflictError(
                "the other machine held back changes to a file, and what it sent of the file would replace uncommitted "
                f"changes here ({display_path(path)!r})",
                kind="dirty",
            )
    for path in back.keys() if left.unnamed_stash else held & back.keys():
        change = back[path]
        if change.status == b"D" or path in there:
            if change.status != b"D" and path in here and path not in held:  # an older sender held back a stash entry
                kept.append((display_path(path), "replaced"))
            continue
        trees[path] = change.old
        if change.status != b"A":
            kept.append((display_path(path), left.why(path) or ("secret" if path in item.held else None)))
    stays = {p for p in held if p not in there or there[p].status == b"D"} | trees.keys()
    index = {p: staged[p].new for p in stays & staged.keys()}
    kept.sort(key=lambda k: k[0])
    if not trees and not index:
        return item, kept
    if tmp is None:
        raise ConflictError("the destination has files that have to stay as they are", kind="dirty")
    env = {"GIT_OBJECT_DIRECTORY": str(_out_objects(tmp)), "GIT_ALTERNATE_OBJECT_DIRECTORIES": str(q / "objects")}

    def graft(tree: str, entries: dict) -> str:
        return _graft(git, _bare(q), tree, entries, cwd=None, spec=RECEIVED, env=env, scratch=tmp) if entries else tree

    applied = dataclasses.replace(
        item, worktree_tree=graft(item.worktree_tree, trees), index_tree=graft(item.index_tree, index)
    )
    return applied, kept


def _staged_aside(git: Git, repo: Path, held: frozenset[bytes]) -> tuple[tuple[str, str, str], ...]:
    """What the index of ``repo`` holds of the files this machine did not hand over (``GitApplyState.staged``)."""
    if not held:
        return ()
    head, _ = head_info(git, repo)
    spec = _wt_spec(repo)
    base = head or git.out(["hash-object", "-t", "tree", "--stdin"], cwd=repo, spec=spec, input=b"")
    listing = ["diff-index", "--cached", "-z", "--raw", "--no-renames", "--no-ext-diff", base]
    return tuple(
        (c.new[0].decode("ascii"), c.new[1].decode("ascii"), enc_path(os.fsdecode(p)))
        for p, c in sorted(_changes(git, listing, cwd=repo, spec=spec, env=None).items())
        if p in held and c.status != b"U"
    )


def _restage(git: Git, repo: Path, state: GitApplyState, spec: GitEnvSpec, alt: dict | None) -> None:
    entries = {os.fsencode(dec_path(p)): (mode.encode("ascii"), oid.encode("ascii")) for mode, oid, p in state.staged}
    _index_info(git, [], entries, cwd=repo, spec=spec, env=alt)


def _private_changes(
    git: Git, repo: Path, changes: Mapping[bytes, _Change], *, env: dict | None, scratch: Path | None
) -> list[bytes]:
    """The files of ``changes`` that the step replaces or deletes and that are not what should lie here (what this
    machine handed over, or its last commit): held back then, or changed where git does not look. Asked as the forward
    step will ask, with an index of its own."""
    entries = {p: c.old for p, c in changes.items() if c.status != b"A" and c.old[0] != _GITLINK}
    if not entries:
        return []
    spec = _wt_spec(repo)
    with tempfile.TemporaryDirectory(prefix="look-", dir=scratch) as tmp:
        env = {**(env or {}), "GIT_INDEX_FILE": os.path.join(tmp, "index")}
        _index_info(git, [], entries, cwd=repo, spec=spec, env=env)
        git.run(["update-index", "-q", "--refresh"], cwd=repo, spec=spec, env_extra=env, check=False)
        proc = git.run(["diff-files", "-z", "--name-only"], cwd=repo, spec=spec, env_extra=env)
    root = os.fsencode(repo)
    return [p for p in proc.stdout.split(b"\x00") if p and os.path.lexists(os.path.join(root, p))]


def _refuse_filled_folder(repo: Path, path: bytes) -> None:
    """A submodule's folder arrives empty at the other machine; what took its place there says nothing about the files,
    the changes and the history that lie in it here, and git would remove them with it."""
    folder = os.path.join(os.fsencode(repo), path)
    if not os.path.islink(folder) and os.path.isdir(folder) and os.listdir(folder):
        raise ConflictError(
            "a file or link is on its way to where the destination has a submodule with files "
            f"({display_path(path)!r})",
            kind="dirty",
            path=str(repo),
        )


def _same_here(git: Git, repo: Path, new: Mapping[bytes, _Entry]) -> dict[bytes, bool]:
    """The regular files of ``new`` that already lie here: does each have the same content and executable bit?"""
    root = os.fsencode(repo)
    here: dict[bytes, bytes] = {}
    for path, (mode, _) in new.items():
        with contextlib.suppress(OSError):
            st = os.lstat(os.path.join(root, path))
            if mode in _PLAIN and b"\n" not in path and stat.S_ISREG(st.st_mode):
                here[path] = b"100755" if st.st_mode & 0o111 else b"100644"
    if not here:
        return {}
    args = ["hash-object", "--no-filters", "--stdin-paths"]
    lines = b"".join(p + b"\n" for p in here)
    proc = git.run(args, cwd=repo, spec=_wt_spec(repo), input=lines, check=False)
    now = dict(zip(here, proc.stdout.split(), strict=False)) if proc.returncode == 0 else {}
    return {p: (mode, now.get(p)) == new[p] for p, mode in here.items()}


def _leave_own(
    git: Git,
    q: Path,
    repo: Path,
    base: str,
    applied: _Item,
    received: str | None,
    tmp: Path | None,
    kept: list[tuple[str, str | None]],
) -> tuple[_Item, tuple[str, ...]]:
    """``applied`` without this machine's own versions of files it held back, and the paths it adds to ``base``. Such a
    file lies here beside what the plugin knows of. It stays when what arrives is the same, or when the other machine
    still has what it sent before (``received``, the work tree of its last handover to here): that one is older. The
    second kind is named in ``kept`` (``"own"``). The index gets them as they were received. Any other content of
    this machine that would be replaced is a ``ConflictError``."""
    env = {"GIT_ALTERNATE_OBJECT_DIRECTORIES": str(_out_objects(tmp))} if tmp is not None else None
    tree = applied.worktree_tree

    def diff(a: str) -> dict[bytes, _Change]:
        listing = [*_bare(q), "diff-tree", "-r", "-z", "--raw", "--no-renames", "--end-of-options", a, tree]
        return _changes(git, listing, cwd=None, spec=RECEIVED, env=env)

    changes = diff(base)
    for path, change in changes.items():
        if change.old[0] == _GITLINK and change.new[0] not in (_GITLINK, b"000000"):
            _refuse_filled_folder(repo, path)
    private = _private_changes(git, repo, changes, env=env, scratch=tmp)
    beside = _same_here(git, repo, {p: c.new for p, c in changes.items() if c.status == b"A"}) if tmp else {}
    stays = {p for p, same in beside.items() if same}
    if received is not None and tmp is not None and (private or len(stays) < len(beside)):
        with contextlib.suppress(GitCommandError):  # git may have dropped that tree by now: then nobody knows
            since = diff(received)
            own = {p for p in (*private, *beside) if p not in since and p not in stays}
            kept.extend((display_path(p), "own") for p in sorted(own))
            stays |= own
    lost = [p for p in private if p not in stays]
    if lost:
        shown = ", ".join(repr(display_path(p)[:200]) for p in lost[:5])
        raise ConflictError(
            f"the handover would replace files that have changes here which were not handed over ({shown})",
            kind="dirty",
            path=str(repo),
        )
    if stays:
        objects = {
            "GIT_OBJECT_DIRECTORY": str(_out_objects(tmp)),
            "GIT_ALTERNATE_OBJECT_DIRECTORIES": str(q / "objects"),
        }
        entries = {p: changes[p].old for p in stays}
        without = _graft(git, _bare(q), tree, entries, cwd=None, spec=RECEIVED, env=objects, scratch=tmp)
        applied = dataclasses.replace(applied, worktree_tree=without)
    return applied, tuple(os.fsdecode(p) for p, c in changes.items() if c.status == b"A" and p not in stays)


def _tree_entries(
    git: Git, where: Sequence[str], tree: str, *, cwd: Path | None, spec: GitEnvSpec, env: dict | None
) -> dict[bytes, _Entry]:
    args = [*where, "ls-tree", "-r", "-z", "--full-tree", tree]
    found: dict[bytes, _Entry] = {}
    for line in git.run(args, cwd=cwd, spec=spec, env_extra=env).stdout.split(b"\x00"):
        meta, _, path = line.partition(b"\t")
        if path:
            mode, _, oid = meta.split()
            found[path] = (mode, oid)
    return found


def _step(
    git: Git, where: Sequence[str], base: str, applied: _Item, *, cwd: Path | None, spec: GitEnvSpec, env: dict | None
) -> dict[bytes, _Change]:
    """What the step from the work tree ``base`` to that of ``applied`` adds, replaces and removes."""
    trees = (base, applied.worktree_tree)
    listing = [*where, "diff-tree", "-r", "-z", "--raw", "--no-renames", "--end-of-options", *trees]
    return _changes(git, listing, cwd=cwd, spec=spec, env=env)


def _own_modes(repo: Path, changes: Mapping[bytes, _Change]) -> tuple[tuple[str, int, int, int, int], ...]:
    """``GitApplyState.modes``"""
    if os.name == "nt":
        return ()
    root, usual, me, out = os.fsencode(repo), 0o777 & ~_umask(), (os.geteuid(), os.getegid()), []
    for path, change in changes.items():
        with contextlib.suppress(OSError):
            st = os.lstat(os.path.join(root, path))
            mode, owner = st.st_mode & 0o777, (st.st_uid, st.st_gid)
            if stat.S_ISREG(st.st_mode) and (mode, owner) != (usual if mode & 0o111 else usual & ~0o111, me):
                after = keep_mode(mode, executable=change.new[0] == b"100755")
                out.append((enc_path(os.fsdecode(path)), mode, after, *owner))
    return tuple(out)


@contextlib.contextmanager
def _opened_file(repo: Path, path: bytes) -> Iterator[int]:
    """A descriptor of the regular file ``path`` of ``repo``: folder by folder and through no link, so that what is done
    with it reaches nothing else, whatever takes the place of the file or of a folder above it meanwhile. ``OSError``
    otherwise."""
    *folders, name = path.split(b"/")
    folder = os.O_DIRECTORY | getattr(os, "O_PATH", os.O_RDONLY)
    fd = os.open(repo, folder)
    try:
        for part, kind in (*((part, folder) for part in folders), (name, os.O_RDONLY | os.O_NONBLOCK)):
            above, fd = fd, os.open(part, os.O_NOFOLLOW | kind, dir_fd=fd)
            os.close(above)
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            raise OSError(errno.EINVAL, "not a regular file")
        yield fd
    finally:
        os.close(fd)


def _set_modes(
    git: Git, repo: Path, state: GitApplyState, *, after: bool, but: Collection[bytes] = (), again: bool = False
) -> None:
    """``GitApplyState.modes``: of what replaced the files, or (the inverse) as they were. ``again``: in a later
    process, where a file that no longer has the permissions git gave it keeps those somebody chose since."""
    usual = 0o777 & ~_umask()
    for name, before, now, *owner in state.modes:
        path = os.fsencode(dec_path(name))
        if path not in but:
            with contextlib.suppress(OSError), _opened_file(repo, path) as fd:
                if again and os.fstat(fd).st_mode & 0o777 not in (usual, usual & ~0o111):
                    continue
                with contextlib.suppress(OSError):  # only root gives a file away
                    os.fchown(fd, *owner)
                os.fchmod(fd, now if after else before)
    if state.modes:
        git.run(
            ["update-index", "-q", "--refresh"], cwd=repo, spec=_wt_spec(repo), env_extra=_alt_env(state), check=False
        )


def _refuse_companions(
    git: Git,
    where: Sequence[str],
    repo: Path,
    changes: Mapping[bytes, _Change],
    received: _Item,
    case_insensitive: bool,
    *,
    cwd: Path | None,
    spec: GitEnvSpec,
    env: dict | None,
    scratch: Path | None,
    left: LeftOut | None = None,
) -> None:
    """``ConflictError`` when ``changes`` (``_step``) would put another version of a file beside a partner
    (``companions``) that the other machine does not have like that, or take the file away from it. ``received`` is what
    arrived: a partner that is neither replaced nor removed has to be here as it is there. The same when a database was
    sent half written (``left``: ``companions.refuse_unfinished``)."""
    if left is not None:
        mine = sorted(path for path, change in changes.items() if change.status != b"A")
        companions.refuse_unfinished(mine, left.names, repo, kind="dirty")
    if received.held:  # by 0.1.15 or older: 0.1.16 holds back the rest too
        base = received.head_commit or git.out(
            [*where, "hash-object", "-t", "tree", "--stdin"], cwd=cwd, spec=spec, input=b""
        )
        since = _step(git, where, base, received, cwd=cwd, spec=spec, env=env).keys() - received.held
        group = companions.groups(repo, {*received.held, *since, *changes})
        both = {group[p] for p in received.held} & {group[p] for p in changes}
        sent = sorted(p for p in since if group[p] in both)
        # what git does not track there and stays does not arrive in another version, but not at all
        old = _tree_entries(git, where, received.worktree_tree, cwd=cwd, spec=spec, env=env) if sent else {}
        for path, stayed in ((p, h) for p in sent for h in sorted(received.held & old.keys()) if group[p] == group[h]):
            raise ConflictError(
                f"the other machine held back changes to {display_path(stayed)!r} and sent those to "
                f"{display_path(path)!r}, and the two make one database",
                kind="dirty",
                path=str(repo),
            )
    rules = PlatformRules(windows=False, case_insensitive=case_insensitive)
    beside = companions.beside(repo, sorted(changes))
    pairs = [(some[0], p) for some, partners in beside for p in partners if p not in changes or companions.in_use(p)]
    if pairs:
        there = {
            fold_key(os.fsdecode(path), rules): entry
            for path, entry in _tree_entries(git, where, received.worktree_tree, cwd=cwd, spec=spec, env=env).items()
        }
        same = {p: there.get(fold_key(os.fsdecode(p), rules)) for _, p in pairs}
        known = {
            p: _Change(b"M", entry, entry) for p, entry in same.items() if entry is not None and entry[0] != _GITLINK
        }
        differs = set(_private_changes(git, repo, known, env=env, scratch=scratch))
        for rel, partner in pairs:
            if partner not in known or partner in differs or companions.in_use(partner):
                raise companions.refusal(rel, partner, repo, kind="dirty")
    for rel in companions.at_work(repo, changes.keys()):
        raise companions.refusal(rel, rel, repo, kind="dirty")
    group = companions.groups(repo, changes)
    near = {rel for rel, _ in pairs}
    databases = companions.databases(repo, group)
    for rel in sorted(rel for rel in databases if changes[rel].status == b"A"):
        taken = _in_the_way(os.fsencode(repo), rel)
        if taken is not None:  # git takes that away later than the plugin puts a database in its place
            raise ConflictError(
                f"{display_path(taken)!r} is a file or link here and the folder of a database on the other machine",
                kind="dirty",
                path=str(repo),
            )
    for rel in sorted(databases - _movable(repo, changes, group)):
        if rel in near or not companions.order(rel):  # git replaces it, and one file after the other
            raise ConflictError(
                f"{display_path(rel)!r} is a part of a database here and no plain file on the other machine",
                kind="dirty",
                path=str(repo),
            )


def _store_tree(git: Git, repo: Path, tree: str, spec: GitEnvSpec, alt: dict | None, scratch: Path | None) -> None:
    """Write ``tree`` into the repository where only ``alt`` holds it. git remembers with an index the tree it was read
    from, and ``git gc`` fails later on one it cannot find. The files it names are in the repository already."""
    if alt is None:
        return
    listing = git.run(["ls-tree", "-r", "-z", "--full-tree", tree], cwd=repo, spec=spec, env_extra=alt).stdout
    with tempfile.TemporaryDirectory(prefix="store-", dir=scratch) as tmp:
        env = {"GIT_INDEX_FILE": os.path.join(tmp, "index")}
        git.run(["update-index", "-z", "--index-info"], cwd=repo, spec=spec, env_extra=env, input=listing)
        git.run(["write-tree"], cwd=repo, spec=spec, env_extra=env, check=False)


# ---------------------------------------------------------------------------------------------------------
# Prepare
# ---------------------------------------------------------------------------------------------------------


def prepare_fresh(
    git: Git,
    store: BlockSource,
    item_pack: dict,
    partial: Path,
    *,
    rules: PlatformRules,
    cfg: PolicyConfig,
    cancelled: Callable[[], bool] = _never,
    dest: Path | None = None,
    fallback: Path | None = None,
    qdir: Path | None = None,
    alternates: Path | None = None,
    claimed: bool = False,
    room: RoomCheck | None = None,
    record: Path | None = None,
) -> GitApplyState:
    """Fresh mode PREPARE (DESIGN §9.5): ``partial`` (must not exist; its parent must) is created 0700, gets a new
    repository, the verified objects, refs from the pack document, remote config, HEAD, the checkout
    (W → work tree, I → index) and the stash. NTFS-invalid or otherwise unsafe paths ⇒ ``NO_CHECKOUT`` (objects
    and refs only). ``dest`` is where ``commit`` renames the partial to; ``fallback`` where it goes when ``dest``
    appeared meanwhile. ``alternates`` (late fallback from update/return mode, whose pack is thin against that
    repository): its objects complete the new repository, which is repacked self-contained before PREPARE ends.
    ``claimed``: the caller created ``partial`` (empty, recorded — ``materialize``). Something already at the path
    is never used or removed: ``ConflictError(kind=partial_exists)`` (L3-F08). A failure removes the partial.
    ``room`` (the workspace transaction's job-wide check, H11): called with the work tree's
    declared bytes before anything of it is written; it raises when the job's items together pass the cap or the
    free space. What is in the folder then is written down (``newfolder.lay``), in ``record`` when there is one."""
    git.ensure_supported()
    item = parse_item(item_pack)
    partial = Path(partial)
    if dest is None:
        raise ValueError("prepare_fresh needs dest")
    open_partial(partial, claimed=claimed, dest=dest)
    warnings: list[str] = []
    try:
        git.run(["init", "-q", "--template=", f"--object-format={item.fmt}", str(partial)], cwd=None, spec=RECEIVED)
        q = Path(qdir) if qdir is not None else partial / ".git" / "ctxh-quarantine"
        quarantine_and_verify(git, store, item_pack, q, alternates=alternates, cancelled=cancelled)
        _precheck(git, q, item, partial, cfg, room, store=store)
        paths = _paths_of(git, q, item.worktree_tree)
        issues = path_issues(paths, rules)
        found = collisions(paths, rules) if rules.case_insensitive else []
        filters = attribute_filter_names(git, q, item.worktree_tree)
        transfer_pack(q, partial / ".git")
        shutil.rmtree(q, ignore_errors=True)
        alt_file = partial / ".git" / "objects" / "info" / "alternates"
        if alternates is not None:
            alt_file.write_text(str(alternates) + "\n", encoding="utf-8")
        cmds = [("create", name, sha) for name, sha in sorted(item.refs.items())]
        _update_refs(git, partial, cmds)
        if item.head_ref is not None:
            git.run(["symbolic-ref", "HEAD", item.head_ref], cwd=partial, spec=_wt_spec(partial))
        elif item.head_commit is not None:
            git.run(
                ["update-ref", "--no-deref", "HEAD", item.head_commit],
                cwd=partial,
                spec=_wt_spec(partial, identity=True),
            )
        warnings += write_remote_config(git, partial, item.remotes, item.upstreams)
        warnings += place_lfs(git, partial, store, item.lfs, checkout=False) if item.lfs else []
        mode = DestMode.FRESH
        if issues:
            mode = DestMode.NO_CHECKOUT
            shown = ", ".join(f"{p!r} ({why})" for p, why in issues[:5])
            warnings.append(
                f"the repository arrived, but its files were not checked out: {len(issues)} path(s) are not valid on "
                f"the receiving machine: {shown}"
            )
        else:
            _checkout(git, partial, item, filters, cancelled)
            if item.lfs:  # after checkout-index, which writes every file as its blob (the pointer text) (H8)
                warnings += lfs_checkout(git, partial, (item.worktree_tree, item.index_tree))
            if found:
                shown = ", ".join(f"{a!r}/{b!r}" for a, b in found[:5])
                warnings.append(
                    "some paths differ only in upper/lower case, and the file system of the receiving machine cannot "
                    "keep them apart: only one file of each pair exists in the copy, and git shows the other as "
                    f"modified: {shown}"
                )
        _store_stash(git, partial, item.stash)
        if alternates is not None:
            git.run(["repack", "-a", "-d", "-q"], cwd=partial, spec=_wt_spec(partial), cancelled=cancelled)
            alt_file.unlink()
            git.run(
                ["rev-list", "--objects", "--all", "--indexed-objects", "--quiet"], cwd=partial, spec=_wt_spec(partial)
            )
        laid = newfolder.lay(partial, staged=_staged(git, partial), git=item.fmt, cancelled=cancelled)
        kept = newfolder.keep(laid, record)
    except BaseException:
        shutil.rmtree(partial, ignore_errors=True)
        raise
    return GitApplyState(
        dest=Path(dest),
        mode=mode,
        partial=partial,
        h0=None,
        old_refs={},
        added_paths=(),
        out_state=None,
        qdir=None,
        fallback=Path(fallback) if fallback is not None else None,
        planned_refs=dict(item.refs),
        warnings=tuple(warnings),
        case_collisions=tuple(found),
        laid=kept,
    )


def _staged(git: Git, repo: Path) -> str:
    """What is staged, as ``newfolder.Laid`` has it. When git cannot say it, it is nothing that was."""
    try:
        out = git.run(["ls-files", "--stage", "-v", "-z"], cwd=repo, spec=_wt_spec(repo)).stdout
    except (HandoverError, OSError):
        return ""
    return hashlib.sha256(out).hexdigest()


def _checkout(git: Git, repo: Path, item: _Item, filters: Sequence[str], cancelled: Callable[[], bool]) -> None:
    spec = _wt_spec(repo, filters=filters)
    git.run(["read-tree", "--end-of-options", item.worktree_tree], cwd=repo, spec=spec, cancelled=cancelled)
    git.run(["checkout-index", "-a", "-f"], cwd=repo, spec=spec, cancelled=cancelled)
    git.run(["read-tree", "--end-of-options", item.index_tree], cwd=repo, spec=spec, cancelled=cancelled)
    git.run(["update-index", "-q", "--refresh"], cwd=repo, spec=spec, check=False, cancelled=cancelled)


def _plan_refs(
    git: Git, qdir: Path, item: _Item, current: dict[str, str], *, head_ref: str | None, head_old_allowed: str | None
) -> tuple[dict[str, str], tuple[str, ...], dict[str, str]]:
    """``(planned new values, skipped ref names, old values of planned refs)``: new refs are created, existing ones
    move only fast-forward (tags never); ``head_ref`` may move non-fast-forward when its old value is exactly
    ``head_old_allowed`` (return mode)."""
    gd = _bare(qdir)
    planned: dict[str, str] = {}
    skipped: list[str] = []
    old: dict[str, str] = {}
    for name, new in sorted(item.refs.items()):
        cur = current.get(name)
        if cur == new:
            continue
        if cur is None:
            planned[name] = new
            continue
        if name == head_ref and head_old_allowed is not None and cur == head_old_allowed:
            planned[name], old[name] = new, cur
            continue
        if name.startswith("refs/tags/"):
            skipped.append(name)
            continue
        ff = git.run(
            [*gd, "merge-base", "--is-ancestor", "--end-of-options", cur, new], cwd=None, spec=RECEIVED, check=False
        )
        if ff.returncode == 0:
            planned[name], old[name] = new, cur
        else:
            skipped.append(name)
    return planned, tuple(skipped), old


def refuse_orphaned_lock(git: Git, repo: Path) -> None:
    """Raise when ``index.lock`` exists in the repository at ``repo`` (README limit): a git killed in the middle of
    a command leaves it behind and git then refuses every index change. The plugin never removes it — a live git
    process may own it — so the step stops with ``ConflictError(kind=index_lock, needs_attention=True)`` naming
    the lock and what to do."""
    gitdir, _ = git_dirs(git, Path(repo))
    lock = gitdir / "index.lock"
    if os.path.lexists(lock):
        raise ConflictError(
            f"an interrupted git command left {lock} behind in {repo}; the plugin does not remove it (a running git "
            "process may own it): remove it once no git process runs in this repository, then hand over again",
            kind="index_lock",
            needs_attention=True,
            path=str(repo),
            lock=str(lock),
        )


def _open_existing(git: Git, dest: Path) -> tuple[Path, Path]:
    probe = GitProbe(git, profile="received")
    top = probe.toplevel(str(dest))
    if top is None or os.path.realpath(top) != os.path.realpath(dest):
        raise ConflictError(
            "the folder at the destination is not the top folder of a git repository", kind="not_ours", path=str(dest)
        )
    gitdir, common = git_dirs(git, dest)
    op = in_progress_op(gitdir)
    if op:
        raise ConflictError(
            f"a git {op} is in progress in the repository at the destination", kind="dirty", path=str(dest)
        )
    if (gitdir / "index.lock").exists():
        raise ConflictError(
            "the repository at the destination holds a git lock file (index.lock): a git command may be running in it",
            kind="dirty",
            path=str(dest),
        )
    return gitdir, common


def _common_checks(
    git: Git,
    q: Path,
    item: _Item,
    dest: Path,
    cfg: PolicyConfig,
    rules: PlatformRules | None,
    room: RoomCheck | None = None,
    *,
    store: BlockSource | None = None,
    common: Path | None = None,
) -> tuple[list[str], list[tuple[str, str]]]:
    _precheck(
        git, q, item, dest, cfg, room, store=store, local_lfs=common / "lfs" / "objects" if common is not None else None
    )
    rules = rules or cfg.platform_rules()
    paths = _paths_of(git, q, item.worktree_tree)
    issues = path_issues(paths, rules)
    if issues:
        raise ConflictError(
            "some received file names are not valid on the receiving machine", kind="unsafe_paths", count=len(issues)
        )
    found = collisions(paths, rules) if rules.case_insensitive else []
    if found:
        raise ConflictError(
            "some received file names differ only in upper/lower case, and the file system of the receiving machine "
            "cannot keep them apart",
            kind="case_collision",
            pairs=[list(p) for p in found[:20]],
        )
    return attribute_filter_names(git, q, item.worktree_tree), found


def prepare_update(
    git: Git,
    store: BlockSource,
    item_pack: dict,
    dest: Path,
    *,
    cfg: PolicyConfig,
    cancelled: Callable[[], bool] = _never,
    qdir: Path | None = None,
    rules: PlatformRules | None = None,
    room: RoomCheck | None = None,
    tmp: Path | None = None,
    received: str | None = None,
) -> GitApplyState:
    """Update mode PREPARE (DESIGN §9.5): the destination must be a clean repository (status empty incl.
    untracked, no in-progress operation, no ``index.lock``) whose HEAD is an ancestor of the source HEAD; only
    objects are transferred now. Raises ``ConflictError`` (``dirty`` | ``diverged`` | ``case_collision`` |
    ``unsafe_paths`` | ``not_ours``) — the caller then materialises fresh at the fallback. ``dirty`` also when an
    ignored file or directory lies where the update writes (``obstructions``, B2). ``room``: as in ``prepare_fresh``.
    ``tmp`` holds the trees with what stays here (``_spare``) until the job is over; without it such a file is a
    conflict. ``received``: the work tree the other machine sent here before (``_leave_own``)."""
    git.ensure_supported()
    item = parse_item(item_pack)
    dest = Path(dest)
    _, common = _open_existing(git, dest)
    clean, why = GitProbe(git, profile="received").status_clean(str(dest))
    if not clean:
        raise ConflictError(
            "the repository at the destination has uncommitted changes", kind="dirty", detail=why, path=str(dest)
        )
    h0, head_ref = head_info(git, dest)
    if h0 is None or item.head_commit is None:
        raise ConflictError(
            "the repository at the destination or the one handed over has no commit yet",
            kind="diverged",
            path=str(dest),
        )
    q = Path(qdir) if qdir is not None else common / "ctxh-quarantine"
    quarantine_and_verify(git, store, item_pack, q, alternates=common / "objects", cancelled=cancelled)
    try:
        anc = git.run(
            [*_bare(q), "merge-base", "--is-ancestor", "--end-of-options", h0, item.head_commit],
            cwd=None,
            spec=RECEIVED,
            check=False,
        )
        if anc.returncode != 0:
            raise ConflictError(
                "the repository at the destination has commits that the handed-over repository does not contain",
                kind="diverged",
            )
        current = _current_refs(git, dest)
        planned, skipped, old = _plan_refs(git, q, item, current, head_ref=None, head_old_allowed=None)
        target_branch = item.head_ref
        if target_branch is not None and target_branch in skipped:
            raise ConflictError(
                "the checked-out branch at the destination has commits that the handed-over repository does not "
                "contain",
                kind="diverged",
                ref=target_branch,
            )
        _, found = _common_checks(git, q, item, dest, cfg, rules, room, store=store, common=common)
        ci = (rules or cfg.platform_rules()).case_insensitive
        left = read_left(store, item_pack)
        applied, kept = _spare(git, q, item, h0, h0, h0, left, tmp, case_insensitive=ci)
        applied, added = _leave_own(git, q, dest, h0, applied, received, tmp, kept)
        _refuse_obstructions(git, dest, h0, added, case_insensitive=ci)
        env = {"GIT_ALTERNATE_OBJECT_DIRECTORIES": str(_out_objects(Path(tmp)))} if tmp is not None else None
        look = {"cwd": None, "spec": RECEIVED, "env": env}
        changes = _step(git, _bare(q), h0, applied, **look)
        _refuse_companions(git, _bare(q), dest, changes, item, ci, scratch=tmp, left=left, **look)
        new_dirs = _new_dirs(dest, added)
        lfs_warnings = place_lfs(git, dest, store, item.lfs, checkout=False) if item.lfs else []
        lfs_warnings += _lfs_tool_warnings(git, q, item, dest, h0)
        transfer_pack(q, common)
    finally:
        shutil.rmtree(q, ignore_errors=True)
    warnings = [
        f"{name} was not updated at the destination: it has commits there that the handed-over version does not contain"
        for name in skipped
    ] + lfs_warnings
    warnings += kept_warnings(dest, kept)
    return GitApplyState(
        dest=dest,
        mode=DestMode.UPDATE,
        partial=None,
        h0=h0,
        old_refs=old,
        added_paths=added,
        out_state=None,
        head_ref_before=head_ref,
        planned_refs=planned,
        skipped_refs=skipped,
        stash_before=_stash_depth(git, dest),
        warnings=tuple(warnings),
        case_collisions=tuple(found),
        tmp=Path(tmp) if tmp is not None else None,
        case_insensitive=ci,
        new_dirs=new_dirs,
        modes=_own_modes(dest, changes),
        **_trees_of(applied, item),
    )


def _out_objects(tmp: Path) -> Path:
    """Object directory holding the recomputed out-state trees and untracked blobs of a return-mode destination
    (the outgoing pack's temporary objects never landed in the user's repository); used as an alternate by the
    return-mode checkout and its inverse."""
    return Path(tmp) / "out-objects"


def _trees_of(applied: _Item, item: _Item) -> dict[str, str]:
    if applied is item:
        return {}
    return {"worktree_tree": applied.worktree_tree, "index_tree": applied.index_tree}


def _applied(item: _Item, state: GitApplyState) -> _Item:
    """``item`` as the step puts it in place (``GitApplyState.worktree_tree``)."""
    return dataclasses.replace(
        item,
        worktree_tree=state.worktree_tree or item.worktree_tree,
        index_tree=state.index_tree or item.index_tree,
    )


def _aside(state: GitApplyState) -> tuple[Path, ...]:
    """Object directories of the step outside the repository: trees and blobs of its index may lie there."""
    if state.tmp is not None and (state.mode is DestMode.RETURN or state.worktree_tree is not None):
        return (_out_objects(state.tmp),)
    return ()


def _alt_env(state: GitApplyState) -> dict | None:
    aside = _aside(state)
    return {"GIT_ALTERNATE_OBJECT_DIRECTORIES": str(aside[0])} if aside else None


def _state_diff(a: GitState, b: GitState) -> list[str]:
    parts = []
    if a.head != b.head:
        parts.append("the checked-out commit (HEAD) changed")
    if a.index_tree != b.index_tree:
        parts.append("the staged changes changed")
    if a.worktree_tree != b.worktree_tree:
        parts.append("the files changed")
    return parts


def prepare_return(
    git: Git,
    store: BlockSource,
    item_pack: dict,
    dest: Path,
    out_state: GitState,
    *,
    tmp: Path,
    cfg: PolicyConfig,
    cancelled: Callable[[], bool] = _never,
    qdir: Path | None = None,
    rules: PlatformRules | None = None,
    room: RoomCheck | None = None,
    received: str | None = None,
    checked_out: bool | None = None,
) -> GitApplyState:
    """Return mode PREPARE (R4, DESIGN §9.5): the destination's current ``(HEAD, index tree, work-tree tree)``,
    recomputed with the **recorded** exclusions, must equal ``out_state`` — "unchanged since the handover", dirty
    work included, not "clean". Otherwise ``ConflictError(kind=changed_since_handover)`` names what changed;
    ``ConflictError(kind=dirty)`` when an ignored file or directory lies where the return writes (B2), or a file this
    machine held back has changes of its own that the return would replace. ``room``: as in ``prepare_fresh``;
    ``received``: as in ``prepare_update``; ``checked_out``: whether the other machine put the files in place when it
    got the repository from here (``_refuse_never_arrived``)."""
    git.ensure_supported()
    item = parse_item(item_pack)
    dest = Path(dest)
    _, common = _open_existing(git, dest)
    Path(tmp).mkdir(parents=True, exist_ok=True, mode=0o700)
    sw = compute_state(
        git,
        dest,
        out_state.exclude_pathspecs,
        _out_objects(Path(tmp)),
        Path(tmp) / "scratch",
        force=True,
        cancelled=cancelled,
    )
    now = GitState(sw.head or "", sw.index_tree, sw.worktree_tree, sw.branch, tuple(out_state.exclude_pathspecs))
    diff = _state_diff(now, out_state)
    if diff:
        raise ConflictError(
            "the repository at the destination changed since it was handed over: " + ", ".join(diff),
            kind="changed_since_handover",
            detail=diff,
            path=str(dest),
        )
    _, head_ref = head_info(git, dest)
    q = Path(qdir) if qdir is not None else Path(tmp) / "quarantine"
    quarantine_and_verify(git, store, item_pack, q, alternates=common / "objects", cancelled=cancelled)
    try:
        current = _current_refs(git, dest)
        planned, skipped, old = _plan_refs(
            git, q, item, current, head_ref=head_ref, head_old_allowed=out_state.head or None
        )
        if item.head_ref in skipped:  # its files on the commits of this branch here would show as changes
            raise ConflictError(
                "the checked-out branch of the handed-over repository has other commits at the destination",
                kind="diverged",
                ref=item.head_ref,
            )
        _, found = _common_checks(git, q, item, dest, cfg, rules, room, store=store, common=common)
        ci = (rules or cfg.platform_rules()).case_insensitive
        alt = {"GIT_ALTERNATE_OBJECT_DIRECTORIES": str(_out_objects(Path(tmp)))}
        ours = (out_state.head or None, out_state.index_tree, out_state.worktree_tree)
        left = read_left(store, item_pack)
        applied, kept = _spare(git, q, item, *ours, left, Path(tmp), case_insensitive=ci, checked_out=checked_out)
        applied, added = _leave_own(git, q, dest, out_state.worktree_tree, applied, received, Path(tmp), kept)
        staged = _staged_aside(git, dest, frozenset(pathspec_path(s) for s in out_state.exclude_pathspecs))
        _refuse_obstructions(git, dest, out_state.worktree_tree, added, case_insensitive=ci, env=alt)
        look = {"cwd": None, "spec": RECEIVED, "env": alt}
        changes = _step(git, _bare(q), out_state.worktree_tree, applied, **look)
        _refuse_companions(git, _bare(q), dest, changes, item, ci, scratch=Path(tmp), left=left, **look)
        new_dirs = _new_dirs(dest, added)
        lfs_warnings = place_lfs(git, dest, store, item.lfs, checkout=False) if item.lfs else []
        lfs_warnings += _lfs_tool_warnings(git, q, item, dest, out_state.worktree_tree, env_extra=alt)
        transfer_pack(q, common)
    finally:
        shutil.rmtree(q, ignore_errors=True)
    warnings = [
        f"{name} was not updated at the destination: it has commits there that the handed-over version does not contain"
        for name in skipped
    ] + lfs_warnings
    warnings += kept_warnings(dest, kept)
    return GitApplyState(
        dest=dest,
        mode=DestMode.RETURN,
        partial=None,
        h0=out_state.head or None,
        old_refs=old,
        added_paths=added,
        out_state=out_state,
        head_ref_before=head_ref,
        planned_refs=planned,
        skipped_refs=skipped,
        stash_before=_stash_depth(git, dest),
        warnings=tuple(warnings),
        case_collisions=tuple(found),
        tmp=Path(tmp),
        case_insensitive=ci,
        new_dirs=new_dirs,
        modes=_own_modes(dest, changes),
        staged=staged,
        **_trees_of(applied, item),
    )


# ---------------------------------------------------------------------------------------------------------
# Commit, rollback, discard
# ---------------------------------------------------------------------------------------------------------


def _rename_dir(partial: Path, dest: Path) -> None:
    if sys.platform == "win32":  # pragma: no cover - exercised on Windows targets only
        if dest.exists():
            if dest.is_dir() and not any(dest.iterdir()):
                dest.rmdir()
            else:
                raise FileExistsError(errno.EEXIST, "destination appeared", str(dest))
        for attempt in range(5):
            if dest.exists():
                raise FileExistsError(errno.EEXIST, "destination appeared", str(dest))
            try:
                os.rename(partial, dest)
                return
            except PermissionError:
                time.sleep(min(2.0, 0.2 * (2**attempt)))
        os.rename(partial, dest)
        return
    os.rename(partial, dest)


_APPEARED = (errno.ENOTEMPTY, errno.EEXIST, errno.ENOTDIR, errno.EISDIR)


def commit_fresh(state: GitApplyState) -> Path:
    """c1 for fresh/no-checkout: permissions from the umask, then ``rename(partial, dest)`` — on POSIX directly
    (replaces an empty directory, fails on a non-empty one: no ``rmdir`` window). A destination that appeared
    meanwhile ⇒ ``fallback``. Returns the final path."""
    assert state.partial is not None  # noqa: S101 - fresh states always carry their partial
    os.chmod(state.partial, 0o777 & ~_umask())
    try:
        _rename_dir(state.partial, state.dest)
        exchange.fsync_dir(state.dest.parent)
        return state.dest
    except OSError as exc:
        if exc.errno not in _APPEARED or state.fallback is None:
            os.chmod(state.partial, 0o700)
            if exc.errno not in _APPEARED:  # a permission: the caller says of what (``filetree.kept_out``)
                raise
            raise ConflictError(
                "the destination folder appeared while the handover was putting the copy in place",
                kind="dest_appeared",
                path=str(state.dest),
            ) from exc
    try:
        _rename_dir(state.partial, state.fallback)
    except OSError as exc:
        os.chmod(state.partial, 0o700)
        if exc.errno not in _APPEARED:
            raise
        raise ConflictError(
            "the alternative folder for the copy exists too", kind="dest_appeared", path=str(state.fallback)
        ) from exc
    exchange.fsync_dir(state.fallback.parent)
    return state.fallback


def _move_head(git: Git, repo: Path, item: _Item, head_before: str | None) -> None:
    if item.head_ref is not None:
        if item.head_ref != head_before:
            git.run(["symbolic-ref", "HEAD", item.head_ref], cwd=repo, spec=_wt_spec(repo))
    elif item.head_commit is not None:
        git.run(["update-ref", "--no-deref", "HEAD", item.head_commit], cwd=repo, spec=_wt_spec(repo, identity=True))


def _apply_refs(git: Git, repo: Path, state: GitApplyState) -> None:
    cmds = []
    for name, new in sorted(state.planned_refs.items()):
        old = state.old_refs.get(name)
        cmds.append(("update", name, new, old) if old else ("create", name, new))
    _update_refs(git, repo, cmds)


def _peer_filters(git: Git, state: GitApplyState, item: _Item, repo: Path) -> tuple[str, ...]:
    """Filter drivers the received trees (W, I) name in a ``.gitattributes`` and the destination's own trees
    (H0; the out-state W and I) do not (M22). A state check over a destination that may hold received files
    empties them: a received ``.gitattributes`` never picks a driver of the user the repository did not use."""
    bare = _bare_of(git, repo)
    alt = _alt_env(state)
    theirs = {
        n for t in {item.worktree_tree, item.index_tree} for n in attribute_filter_names(git, bare, t, env_extra=alt)
    }
    if state.mode is DestMode.UPDATE:
        base = [state.h0]
    else:
        assert state.out_state is not None  # noqa: S101 - return states carry it
        base = [state.out_state.worktree_tree, state.out_state.index_tree]
    ours = {n for t in base if t for n in attribute_filter_names(git, bare, t, env_extra=alt)}
    return tuple(sorted(theirs - ours))


def _post_state(
    git: Git, state: GitApplyState, item: _Item, repo: Path, tmp: Path, filters: Sequence[str] = ()
) -> bool:
    """True when the repository already shows the whole effect of ``commit`` (refs, HEAD, index tree and
    work-tree tree as planned): a forward step that finished in a process which died before its result was
    journaled. Stash and LFS checkout are idempotent and are repeated by the caller. ``filters``: the drivers
    the received tree introduced (``_peer_filters``), emptied for the state check (M22)."""
    current = _current_refs(git, repo)
    if any(current.get(name) != new for name, new in state.planned_refs.items()):
        return False
    h_now, ref_now = head_info(git, repo)
    want_ref = item.head_ref if item.head_ref is not None else (None if item.head_commit else state.head_ref_before)
    if ref_now != want_ref or (item.head_commit is not None and h_now != item.head_commit):
        return False
    excl = state.out_state.exclude_pathspecs if state.out_state is not None else ()
    now = worktree_state(git, str(repo), excl, tmp, filter_names=filters, alternates=_aside(state))
    return (now.index_tree, now.worktree_tree) == (item.index_tree, item.worktree_tree)


def _added_on_disk(repo: Path, added: Sequence[str]) -> bool:
    """Does any path the forward step adds hold a file, link or other non-directory? PREPARE proved them free
    (``obstructions``, B2), so one that holds something was written since — whatever ignore rule hides it."""
    root = os.fsencode(repo)
    for rel in added:
        with companions.gone():
            if not stat.S_ISDIR(os.lstat(os.path.join(root, os.fsencode(rel))).st_mode):
                return True
    return False


def _pre_state(git: Git, state: GitApplyState, repo: Path, tmp: Path, filters: Sequence[str] = ()) -> bool:
    """True when nothing of ``commit`` has touched the repository yet (the preconditions PREPARE recorded).
    ``filters`` as in ``_post_state``. Besides refs and HEAD: no added path holds anything (``_added_on_disk``), the
    stash is as deep as at PREPARE, and update mode counts untracked files without the user's global ignore file —
    that file belongs to the precondition (R2-M4), here a received file it hides must not read as "untouched"
    (R3-M1)."""
    current = _current_refs(git, repo)
    if any(current.get(name) != old for name, old in state.old_refs.items()):
        return False
    if any(name in current for name in state.planned_refs if name not in state.old_refs):
        return False
    h_now, ref_now = head_info(git, repo)
    if ref_now != state.head_ref_before:
        return False
    if _added_on_disk(repo, state.added_paths) or _stash_depth(git, repo) != state.stash_before:
        return False
    if state.mode is DestMode.UPDATE:
        clean, _ = GitProbe(git, profile="received").status_clean(str(repo), user_excludes=False)
        return clean and h_now == state.h0
    assert state.out_state is not None  # noqa: S101 - return states carry it
    excl = state.out_state.exclude_pathspecs
    now = worktree_state(git, str(repo), excl, tmp, filter_names=filters, alternates=_aside(state))
    return not _state_diff(now, state.out_state)


def _step_dir(git: Git, repo: Path, state: GitApplyState) -> Path:
    """Where the step keeps the databases it takes out of the work tree (``old``) and those it puts there: on the disk
    of the repository, so that a file keeps its inode and a program that has it open goes on with it when it comes
    back. There only while a step runs, or after one that stopped; no two jobs share it."""
    job = hashlib.sha256(os.fsencode(state.tmp or repo)).hexdigest()[:12]
    return git_dirs(git, repo)[0] / f"ctxh-step-{job}"


def _held(folder: Path) -> set[bytes]:
    """The files below ``folder``, by their names in the work tree. What is half way to or from another disk is none."""
    return _held_of(_names(folder))


def _held_of(names: Collection[bytes]) -> set[bytes]:
    return {path for path in names if exchange.meant(path) == path}


def _names(folder: Path) -> set[bytes]:
    root = os.fsencode(folder)
    return {
        os.path.relpath(os.path.join(at, name), root).replace(os.fsencode(os.sep), b"/")
        for at, _, names in os.walk(root)
        for name in names
    }


def _record(where: Path) -> bytes:
    """Where ``exchange.claim`` writes down the databases beside which a step may have files of its own."""
    return os.fsencode(where / "begun")


def _claim(repo: Path, where: Path, paths: Collection[bytes], arrives: Collection[bytes] = (), **details) -> None:
    """Nothing moves while a file has a name the step itself needs beside one of ``paths`` (``exchange.claim``)."""
    root = os.fsencode(repo)
    name = exchange.claim(_record(where), root, paths, arrives)
    if name is not None:
        raise ConflictError(exchange.in_the_way(name, root, arrives), path=str(repo), **details)


def _release(repo: Path, where: Path) -> None:
    """The moves of this run are done (``exchange.release``)."""
    for name in exchange.release(_record(where), os.fsencode(repo)):
        raise _left_over(repo, name)


def left_elsewhere(git: Git, state: GitApplyState) -> str | None:
    """What the user has to know when the step has ended (``exchange.elsewhere``)."""
    return exchange.elsewhere(_record(_step_dir(git, state.dest, state)), os.fsencode(state.dest))


@contextlib.contextmanager
def _says_where(state: GitApplyState, where: Path) -> Iterator[None]:
    """An undo that stops before git has put anything back says where all that is from before lies, and what
    ``left_elsewhere`` says."""
    try:
        yield
    except ConflictError as exc:
        old = [where / "old" / os.fsdecode(path) for path in sorted(_held(where / "old"))]
        more = [f"the {'files from before are' if old[1:] else 'file from before is'} {_listed(old)}"] if old else []
        if state.out_state is not None and state.tmp is not None:
            more.append(f"the files as they were before are in the git objects in {_out_objects(state.tmp)}")
        elif state.h0 is not None:
            more.append(f"the files as they were before are those of commit {state.h0}")
        with contextlib.suppress(ConflictError):  # its record is damaged: ``exc`` can be just that
            more.append(exchange.elsewhere(_record(where), os.fsencode(state.dest)) or "")
        more = [text for text in more if text and text not in exc.message]
        raise ConflictError("; ".join([exc.message, *more]), details=exc.details) from exc


def _clear(where: Path) -> None:
    """Remove what a step kept. Not the record while there may be a file it speaks of."""
    record = Path(os.fsdecode(_record(where)))
    if not exchange.claimed(_record(where)):
        shutil.rmtree(where, ignore_errors=True)
        return
    for name in where.iterdir():
        if name.is_dir():
            shutil.rmtree(name, ignore_errors=True)
        elif name != record:
            name.unlink()


def _left_over(repo: Path, name: bytes) -> ConflictError:
    return ConflictError(
        f"another version of {display_path(os.path.basename(exchange.meant(name)))}, that lay in {repo} after the "
        f"handover had been interrupted, is {os.fsdecode(name)}: move it away, then try again",
        kind="changed_since_handover",
        needs_attention=True,
        path=str(repo),
    )


def _tidy(repo: Path, where: Path) -> None:
    """What a step, or an inverse, that died had in its hands (``exchange.tidy``). Afterwards the folders of ``where``
    say of every database where it is. ``ConflictError`` when one was on its way and a link, or a file, has the place of
    its folder by now (nothing behind it is touched), and when a version is left that belongs to none of them."""
    root = os.fsencode(repo)
    names = {name: _names(where / name) for name in ("old", "new", "gone", "base")}
    meant = {name: {exchange.meant(path) for path in paths} for name, paths in names.items()}
    begun = exchange.claimed(_record(where))
    mine = begun.keys() if begun is not None else None
    meant["old"] |= mine or set()  # these may have another name when none of the folders shows it
    placed = _placed(root, set().union(*meant.values()))
    for path in sorted(exchange.meant(path) for paths in names.values() for path in paths - _held_of(paths)):
        if path not in placed:
            at = _in_the_way(root, path) or path
            raise ConflictError(
                f"{display_path(at)} in {repo} has the place of the folder {display_path(path)} was in when the "
                "handover was interrupted: move it away and the folder back, then try again",
                kind="changed_since_handover",
                needs_attention=True,
                path=str(repo),
            )
    parts = (
        exchange.Part(p, os.path.join(root, p), os.path.join(os.fsencode(where / name), p))
        for name, paths in meant.items()
        for p in paths & placed
    )
    left = exchange.tidy(parts, mine)
    for name in left:
        raise _left_over(repo, name)


def _write_out(
    git: Git, repo: Path, folder: Path, entries: Mapping[bytes, _Entry], spec: GitEnvSpec, state: GitApplyState
) -> None:
    """The files of ``entries`` below ``folder``, as git writes them into the work tree."""
    env = {**(_alt_env(state) or {}), "GIT_INDEX_FILE": str(folder.parent / "index")}
    if not entries:
        return
    folder.mkdir(mode=0o700, parents=True, exist_ok=True)
    _index_info(git, [], entries, cwd=repo, spec=spec, env=env)
    names = b"".join(path + b"\0" for path in sorted(entries))
    git.run(["checkout-index", "-z", "--stdin", f"--prefix={folder}/"], cwd=repo, spec=spec, env_extra=env, input=names)
    os.unlink(folder.parent / "index")


def _exchange(
    repo: Path,
    was: Mapping[bytes, companions.Stamp | None],
    away: Path,
    arrives: Mapping[bytes, Path],
    known: Collection[companions.Stamp | None],
    group: Mapping[bytes, companions.Group],
    late: Collection[bytes] = (),
) -> dict[bytes, bytes]:
    """Take the files ``was`` (databases with all their parts, by ``group``; ``companions.stamp`` of each when the
    caller compared it, None where nothing lies) out of the work tree to ``away`` and put ``arrives`` in their places
    (``exchange``). In between nothing is there: a log that is not one of ``known`` (``companions.stamps``) and lies
    there then belongs to what has just gone. Then, or when a file was written to since the caller compared it, or a
    program has it open, everything goes back that finds its place free, and these files are returned with what shows
    it. Not for ``late``: the log beside these belongs to what arrives, and it may grow. The same, with nothing to show
    it (``b""``), when a file has appeared where one of ``arrives`` belongs: that database is in ``away`` then."""
    root, out = os.fsencode(repo), os.fsencode(away)
    sets: dict[companions.Group, set[bytes]] = {}
    for path in {*was, *arrives}:
        sets.setdefault(group[path], set()).add(path)
    taken: list[list[exchange.Part]] = []
    since: dict[bytes, bytes] = {}
    for paths in sets.values():
        parts = [
            exchange.Part(p, os.path.join(root, p), os.path.join(out, p), was[p]) for p in sorted(paths) if was.get(p)
        ]
        for p in parts:
            os.makedirs(os.path.dirname(p.slot), mode=0o700, exist_ok=True)
        try:
            busy = exchange.take(parts)
        except PermissionError:  # Windows: a program holds it
            busy = parts[0].path
        except FileExistsError as exc:  # somebody made a file with one of the names it needs (``_claim``)
            since[exchange.meant(os.fsencode(exc.filename2 or exc.filename or b"")[len(root) + 1 :])] = b""
            break
        if busy is not None:
            since[busy] = busy
            break
        taken.append(parts)
    gone = {p.path: p.slot for parts in taken for p in parts}
    if not since:
        since = {path: path for path, full in gone.items() if companions.stamp(full)[:2] != was[path][:2]}
        since |= companions.strangers(repo, was.keys() - late, known, gone)
    if since:
        for parts in taken:
            try:
                exchange.put(parts)
            except FileExistsError:  # a program made one of that name, or began a log; its database it goes on with
                if any(group[path] == group[parts[0].path] for path in since):
                    first = [p for p in parts if companions.order(p.path)]
                    if not any(os.path.lexists(p.place) for p in first):
                        exchange.keep(first)
        return since
    for paths in sets.values():
        parts = [
            exchange.Part(p, os.path.join(root, p), os.path.join(os.fsencode(arrives[p]), p))
            for p in sorted(paths & arrives.keys())
        ]
        for p in parts:
            os.makedirs(os.path.dirname(p.place), exist_ok=True)
        try:
            exchange.put(parts)
        except FileExistsError as exc:
            since[os.fsencode(exc.filename2 or exc.filename or b"")[len(root) + 1 :]] = b""
    return since


def _lstat(path: bytes) -> os.stat_result | None:
    try:
        return os.lstat(path)
    except OSError:
        return None


def _movable(repo: Path, changes: Mapping[bytes, _Change], group: Mapping[bytes, companions.Group]) -> set[bytes]:
    """The databases among ``changes`` that lie here, with all their parts (``group``: ``companions.groups``):
    ``_exchange`` replaces them, not git. Not what is no plain file on one of both sides."""
    found = {path for path in companions.databases(repo, group) if exchange.meant(path) == path}  # (``_held``)
    plain = (*_PLAIN, b"000000")
    stay = {group[path] for path in found if changes[path].old[0] not in plain or changes[path].new[0] not in plain}
    return {path for path in found if group[path] not in stay}


def _gone(
    repo: Path, folder: Path, paths: Collection[bytes], group: Mapping[bytes, companions.Group]
) -> set[companions.Group]:
    """The databases of ``paths``, which a step has in ``folder``, that have left their place. That something of one is
    there does not say it: a log gets its second name there while its database is still at its place, and has it still
    when the step dies then (``exchange``; 0.1.13 gave the database one too). Whoever works with such a database works
    with what lies at its place, and that is whole."""
    root, slots = os.fsencode(repo), os.fsencode(folder)
    first = {p for p in paths if companions.order(p)}
    away = {group[p] for p in first if not _one_file(os.path.join(slots, p), os.path.join(root, p))}
    rest = {group[p] for p in paths} - away
    return away | {one for one in rest if not _has(root, os.path.join(one[0], os.fsencode(one[1] or "CURRENT")))}


def _still_used(
    repo: Path,
    old: Path,
    began: Collection[bytes],
    was: Mapping[bytes, companions.Stamp | None],
    group: Mapping[bytes, companions.Group],
) -> set[companions.Group]:
    """The databases a program is at work with in their version from before (``old``): it wrote to it since (``was``:
    ``companions.stamp`` of each when it went there), holds a lock on it to write, or began a log beside the new one
    (``began``: those it had open by then) that no program has open."""
    used, held = set(), _held(old) & group.keys()
    gone = _gone(repo, old, held, group)
    for path in (path for path in held if group[path] in gone):
        full, now = (os.path.join(os.fsencode(root), path) for root in (old, repo))
        written = bool(was.get(path)) and companions.stamp(full)[:2] != was[path][:2]  # an inode is not kept by a copy
        if written or companions.locked(full) or (path in began and not companions.locked(now, reading=True)):
            used.add(group[path])
    return used


def commit(
    git: Git,
    state: GitApplyState,
    item_pack: dict,
    *,
    mark: Callable[[], None] | None = None,
    resume: bool = False,
    tmp: Path | None = None,
) -> Path:
    """Forward c1 step of one git item (DESIGN §3.4, §9.5); preconditions are re-checked first. Returns the final
    path (``fallback`` when a fresh destination appeared). Raises ``ConflictError`` when the destination changed
    since PREPARE (the caller rolls back the done steps).

    Update/return mode is atomic towards its caller: ``mark`` (if given) runs right before the first change to
    the repository — the caller records durably that this step began — and an exception after it undoes the
    partial change (``rollback(partial=True)``, only when the repository no longer shows its prepared state — a
    refused first ``read-tree`` changed nothing and must not be "undone") before it propagates. ``resume=True``
    (the step began in a process that died; contract X11): a repository that already shows the full effect only
    gets the idempotent tail (stash, LFS checkout); one that shows part of it is rolled back to its prepared state
    first; then the step runs normally. ``tmp``: scratch directory for those state checks (default: the state's
    own ``tmp``). Fresh mode is one rename (``commit_fresh``); its resumption is the caller's (directory
    identity)."""
    if state.mode in (DestMode.FRESH, DestMode.NO_CHECKOUT):
        return commit_fresh(state)
    received = parse_item(item_pack)
    item = _applied(received, state)
    repo = state.dest
    _refuse_gone(repo, resume)
    scratch = Path(tmp or state.tmp or (Path(state.qdir).parent if state.qdir is not None else repo.parent))
    where = _step_dir(git, repo, state)
    if not resume and _names(where / "old"):  # only a step that stopped leaves something there: it is all there is
        raise half_done(state)
    if resume:
        try:
            # the step began in a process that died: a lock left now is that process's git, killed mid-way
            refuse_orphaned_lock(git, repo)
            _open_existing(git, repo)
            peer = _peer_filters(git, state, item, repo)
            with _says_where(state, where):
                _tidy(repo, where)
            left = {path: os.path.join(os.fsencode(where / "old"), path) for path in _held(where / "old")}
            still = {path for path, full in left.items() if companions.still_open(full)}
            used = _still_used(repo, where / "old", still, {}, companions.groups(repo, left, left))
            if state.proven and not used and _post_state(git, state, item, repo, scratch / "resume", peer):
                _tail(git, repo, received)
                _set_modes(git, repo, state, after=True, again=True)
                _release(repo, where)
                _clear(where)
                return repo
            _step_back(git, state, item_pack, repo, scratch / "resume", peer, used)
        except Exception as exc:
            details = exc.details if isinstance(exc, HandoverError) else {}
            if details.get("needs_attention") and "lock" not in details:
                raise
            untouched = False
            with contextlib.suppress(Exception):  # it died before it changed anything, and git is busy here now
                untouched = not _names(where / "old") and _pre_state(git, state, repo, scratch / "resume")
            if untouched:
                raise
            raise half_done(state, exc) from exc
    if not state.proven:
        raise prepared_by_older(repo)
    _open_existing(git, repo)
    peer = _peer_filters(git, state, item, repo)
    h_now, ref_now = head_info(git, repo)
    if state.mode is DestMode.UPDATE:
        clean, why = GitProbe(git, profile="received").status_clean(str(repo))
        if not clean or h_now != state.h0 or ref_now != state.head_ref_before:
            raise ConflictError(
                "the repository at the destination changed while the handover was in progress",
                kind="dirty",
                detail=why,
                path=str(repo),
            )
    else:
        assert state.out_state is not None and state.tmp is not None  # noqa: S101 - return states carry both
        now = worktree_state(git, str(repo), state.out_state.exclude_pathspecs, state.tmp, filter_names=peer)
        diff = _state_diff(now, state.out_state)
        own = frozenset(pathspec_path(s) for s in state.out_state.exclude_pathspecs)
        if not diff and _staged_aside(git, repo, own) != state.staged:
            diff = ["the staged changes changed"]
        if diff or ref_now != state.head_ref_before:
            raise ConflictError(
                "the repository at the destination changed while the handover was in progress: "
                + ", ".join(diff or ["the checked-out branch changed"]),
                kind="changed_since_handover",
                path=str(repo),
            )
    current = _current_refs(git, repo)
    for name, old in state.old_refs.items():
        if current.get(name) != old:
            raise ConflictError(
                "a branch or tag in the repository at the destination changed while the handover was in progress",
                kind="dirty",
                ref=name,
            )
    alt = _alt_env(state)
    base = state.h0 if state.mode is DestMode.UPDATE else state.out_state.worktree_tree  # type: ignore[union-attr]
    assert base is not None  # noqa: S101 - update states carry H0, return states their out-state
    _refuse_obstructions(git, repo, base, state.added_paths, case_insensitive=state.case_insensitive, env=alt)
    look = {"cwd": repo, "spec": _wt_spec(repo), "env": alt}
    changes = _step(git, [], base, item, **look)
    known = companions.stamps(repo, sorted(changes))  # what the next line finds in order
    _refuse_companions(git, [], repo, changes, received, state.case_insensitive, scratch=state.tmp, **look)
    filters = attribute_filter_names(git, _bare_of(git, repo), received.worktree_tree)
    spec = _wt_spec(repo, filters=filters)
    if state.index_tree is not None:
        _store_tree(git, repo, state.index_tree, spec, alt, state.tmp)
    if mark is not None:
        mark()
    group = companions.groups(repo, changes)
    late: set[companions.Group] = set()
    untouched = False
    try:
        _clear(where)
        moved = _movable(repo, changes, group)
        # what the other machine has like that and belongs to one of these goes and comes with it
        near = {p for _, partners in companions.beside(repo, sorted(moved)) for p in partners} - changes.keys()
        group = companions.groups(repo, changes.keys() | near)
        was = {path: companions.stamp(os.path.join(os.fsencode(repo), path)) for path in moved | near}
        asked = {path: changes[path] for path in moved}
        for path in _private_changes(git, repo, asked, env=alt, scratch=state.tmp):  # written to since PREPARE
            untouched = True
            raise companions.refusal(path, path, repo, kind="dirty")
        for path in sorted(path for path in near if was[path] not in known):
            untouched = True
            raise companions.refusal(path, path, repo, kind="dirty")
        taken = {group[path] for path in moved if changes[path].status == b"A" and was[path]}
        moved = {path for path in moved if group[path] not in taken}  # git refuses those
        was = {path: at for path, at in was.items() if path in moved or (path in near and group[path] not in taken)}
        if moved:
            arrives = {path: changes[path].new for path in moved if changes[path].status != b"D"}
            untouched = True
            _claim(repo, where, was.keys() | moved, [p for p in changes if changes[p].status != b"D"], kind="dirty")
            untouched = False
            _write_out(git, repo, where / "new", arrives, spec, state)
            source = {**dict.fromkeys(arrives, where / "new"), **dict.fromkeys(near & was.keys(), where / "old")}
            since = _exchange(repo, was, where / "old", source, known, group)
            _release(repo, where)
            for rel, partner in since.items():
                untouched = not _names(where / "old")  # it is all back
                if partner:
                    raise companions.refusal(rel, partner, repo, kind="dirty")
                raise ConflictError(
                    f"a file appeared at the destination while the handover was in progress ({display_path(rel)!r})",
                    kind="dirty",
                    path=str(repo),
                )
        if state.mode is DestMode.UPDATE:
            # a file that was only touched is no change (checked before), but this step goes by its times
            _index_info(git, [], {path: changes[path].new for path in moved}, cwd=repo, spec=spec, env=alt)
            git.run(["update-index", "-q", "--refresh"], cwd=repo, spec=spec, env_extra=alt, check=False)
            git.run(
                ["read-tree", "-u", "-m", "--no-sparse-checkout", "--end-of-options", state.h0, item.worktree_tree],
                cwd=repo,
                spec=spec,
                env_extra=alt,
            )
        else:
            assert state.out_state is not None  # noqa: S101
            git.run(
                ["read-tree", "--end-of-options", state.out_state.worktree_tree], cwd=repo, spec=spec, env_extra=alt
            )
            _index_info(git, [], {path: changes[path].new for path in moved}, cwd=repo, spec=spec, env=alt)
            git.run(["update-index", "-q", "--refresh"], cwd=repo, spec=spec, env_extra=alt, check=False)
            git.run(
                [
                    "read-tree",
                    "-u",
                    "-m",
                    "--no-sparse-checkout",
                    "--end-of-options",
                    state.out_state.worktree_tree,
                    item.worktree_tree,
                ],
                cwd=repo,
                spec=spec,
                env_extra=alt,
            )
        opened = _opened(git, repo, state, received, spec, alt)
        late = _still_used(repo, where / "old", (), was, group)
        # of a file git replaced nobody can say when its log was begun: before, unless a program has the new one open
        late |= {
            group[path]
            for path in opened - moved
            if not companions.locked(os.path.join(os.fsencode(repo), path), reading=True)
        }
        if late:
            name = min(path for path in changes if group[path] in late)
            raise ConflictError(
                "a program wrote to a database at the destination while the handover was in progress "
                f"({display_path(name)!r})",
                kind="dirty",
                path=str(repo),
            )
        _remove_empty_parents(repo, [os.fsdecode(path) for path in moved if changes[path].status == b"D"])  # as git
        git.run(["read-tree", "--end-of-options", item.index_tree], cwd=repo, spec=spec, env_extra=alt)
        _restage(git, repo, state, spec, alt)
        git.run(["update-index", "-q", "--refresh"], cwd=repo, spec=spec, env_extra=alt, check=False)
        _apply_refs(git, repo, state)
        _move_head(git, repo, item, state.head_ref_before)
        _tail(git, repo, received)
        _set_modes(git, repo, state, after=True)
        _clear(where)
    except Exception as exc:
        if untouched:
            _clear(where)
            raise
        # undo the partial change; an undo that fails (an orphaned index.lock of the killed git, …) is reported as
        # such — the caller must not take the repository for untouched
        try:
            _step_back(git, state, item_pack, repo, scratch / "resume", peer, late)
        except Exception as undo:
            raise undo_failed(exc, undo, path=repo) from exc
        raise
    return repo


def half_done(state: GitApplyState, cause: BaseException | None = None) -> ConflictError:
    """The step is half done and cannot be undone now: what was uncommitted here lies in its own object folder only."""
    text = str(getattr(cause, "message", None) or cause or "it did not end")
    details = getattr(cause, "details", None) or {}
    how = ""
    if state.out_state is not None and state.tmp is not None:
        tree = state.out_state.worktree_tree
        how = (
            f"; the files as they were before are in {_out_objects(state.tmp)}. To get them back, end what git is "
            f"doing there, then run: GIT_ALTERNATE_OBJECT_DIRECTORIES={_out_objects(state.tmp)} git -C {state.dest} "
            f"checkout {tree} -- ."
        )
    return ConflictError(
        f"an interrupted handover left the repository {state.dest} half updated, and it cannot be undone now: {text}"
        f"{how}",
        kind="index_lock" if "lock" in details else "half_done",
        needs_attention=True,
        path=str(state.dest),
        **({"lock": details["lock"]} if "lock" in details else {}),
    )


def _step_back(
    git: Git,
    state: GitApplyState,
    item_pack: dict,
    repo: Path,
    scratch: Path,
    peer: Sequence[str],
    late: Collection[companions.Group] = (),
) -> None:
    """Undo what a forward step that stopped somewhere did. One that only read a tree into the index left the prepared
    state, except for what is staged outside the handover (``GitApplyState.staged``)."""
    where = _step_dir(git, repo, state)
    with _says_where(state, where):
        _tidy(repo, where)
    # git does not see everything (``skip-worktree``, ``assume-unchanged``): what the step took away tells more
    root, old = os.fsencode(repo), os.fsencode(where / "old")
    away = any(not exchange.same(os.path.join(old, p), os.path.join(root, p)) for p in _held(where / "old"))
    if not away and _pre_state(git, state, repo, scratch, peer):
        _release(repo, where)
        _clear(where)
        spec, alt = _wt_spec(repo), _alt_env(state)
        if state.out_state is not None:
            _store_tree(git, repo, state.out_state.index_tree, spec, alt, state.tmp)
        _restage(git, repo, state, spec, alt)
    else:
        rollback(git, state, item_pack, partial=True, late=late)


def _tail(git: Git, repo: Path, item: _Item) -> None:
    """The idempotent end of the update/return forward step: missing stash entries, LFS checkout."""
    _store_stash(git, repo, item.stash, skip=_stash_commits(git, repo))
    if item.lfs:
        lfs_checkout(git, repo, (item.worktree_tree, item.index_tree))


def _bare_of(git: Git, repo: Path) -> Path:
    return git_dirs(git, repo)[1]


def _is_part_of(git: Git, repo: Path, tree: str, path: bytes, spec: GitEnvSpec, alt: dict | None, *, lfs: bool) -> bool:
    """Is the file at ``path`` the one ``tree`` has there, or the beginning of it (git was killed while it wrote the
    file), or — ``lfs`` — the large file its Git LFS pointer stands for? A beginning a program has open to write is not
    one git left: every file begins empty."""
    full = os.path.join(os.fsencode(repo), path)
    rev = tree.encode("ascii") + b":" + path
    first = b""
    try:
        if not stat.S_ISREG(os.lstat(full).st_mode):
            return False
        with open(full, "rb") as fh:
            blob = git.iter_z(
                ["cat-file", "blob", "--end-of-options", rev], cwd=repo, spec=spec, sep=None, env_extra=alt
            )
            with contextlib.closing(blob):
                for chunk in blob:
                    first = first or chunk
                    got = fh.read(len(chunk))
                    if got != chunk[: len(got)] or (len(got) < len(chunk) and companions.still_open(full)):
                        break
                else:
                    if not fh.read(1):
                        return True
    except (OSError, GitCommandError):
        return False  # nothing at that path in the tree, or not readable: not the plugin's
    pointer = parse_lfs_pointer(first) if lfs else None
    if pointer is None:
        return False
    oid, size = pointer
    return os.path.getsize(full) == size and sha256_file(Path(os.fsdecode(full))) == oid


def _opened(
    git: Git, repo: Path, state: GitApplyState, received: _Item, spec: GitEnvSpec, alt: dict | None
) -> set[bytes]:
    """The files the step puts in place or removes that have a partner beside them (``companions``) which is neither
    from here nor from the other machine: a program has written to that database since."""
    base = state.h0 if state.mode is DestMode.UPDATE else state.out_state.worktree_tree  # type: ignore[union-attr]
    assert base is not None  # noqa: S101 - as in ``commit``
    item = _applied(received, state)
    changes = _step(git, [], base, item, cwd=repo, spec=spec, env=alt)
    trees = (base, item.worktree_tree, received.worktree_tree)
    groups = list(companions.beside(repo, sorted(_placed(os.fsencode(repo), changes))))
    strange = {p for _, partners in groups for p in partners}
    for tree in trees if strange else ():
        there = _tree_entries(git, [], tree, cwd=repo, spec=spec, env=alt)
        asked = {p: _Change(b"M", there[p], there[p]) for p in strange & there.keys()}
        strange -= asked.keys() - set(_private_changes(git, repo, asked, env=alt, scratch=state.tmp))
    strange = {p for p in strange if not any(_is_part_of(git, repo, t, p, spec, alt, lfs=True) for t in trees)}
    return {p for some, partners in groups if not strange.isdisjoint(partners) for p in some}


def _foreign(
    git: Git,
    repo: Path,
    state: GitApplyState,
    item: _Item,
    base: str,
    opened: set[bytes],
    spec: GitEnvSpec,
    alt: dict | None,
) -> set[bytes]:
    """The files that hold neither what was here before the step (``base``) nor what the step writes (``item``):
    somebody changed them after the step stopped, or they never were part of the handover (a tracked file this machine
    held back, with changes of its own); those of ``opened`` the step wrote; and what belongs to one of them
    (``companions``), there or not. Leaves the index at the received work tree, refreshed."""

    def differ(tree: str) -> set[bytes]:
        git.run(["read-tree", "--end-of-options", tree], cwd=repo, spec=spec, env_extra=alt)
        git.run(["update-index", "-q", "--refresh"], cwd=repo, spec=spec, env_extra=alt, check=False)
        proc = git.run(["diff-files", "-z", "--name-only"], cwd=repo, spec=spec, env_extra=alt)
        return {p for p in proc.stdout.split(b"\x00") if p}

    before = differ(base)
    after = differ(item.worktree_tree)
    root = os.fsencode(repo)
    found = {p for p in before if os.path.lexists(os.path.join(root, p))}
    opened = found & opened
    if found - after:  # as the step writes them, or deleted by it: then what is there now came later
        args = ["ls-files", "-z", "--cached"]
        came = {p for p in git.iter_z(args, cwd=repo, spec=spec, env_extra=alt)}
        found &= after | {p for p in found - came if not _made_of(root, p, came - after)}
    # a large file as it was here before the step is not in the way: the step left it alone, and so does the inverse
    trees = ((item.worktree_tree, True), (base, False))
    foreign = {p for p in found if not any(_is_part_of(git, repo, t, p, spec, alt, lfs=lfs) for t, lfs in trees)}
    foreign |= opened
    # nor does the log from before come back beside a database that stays as it is now
    beside = companions.beside(repo, sorted(before))
    return foreign | {p for some, partners in beside if not foreign.isdisjoint(partners) for p in some}


def _made_of(root: bytes, path: bytes, files: Collection[bytes]) -> bool:
    """Does nothing lie at ``path`` but ``files``: a folder with some of them in it, or what one of them leads to, a
    link in the place of a folder above it?"""
    above = _in_the_way(root, path)
    if above is not None:
        return above in files
    full = os.path.join(root, path)
    if os.path.islink(full) or not os.path.isdir(full):
        return False
    return all(os.path.join(path, name) in files for name in _entries_below(full))


def _save_originals(
    git: Git, repo: Path, state: GitApplyState, foreign: set[bytes], item: _Item
) -> list[tuple[str, Path]]:
    """Files somebody changed since the step stay. What they were before is written beside the step's objects as plain
    files when it was not committed, or when it belongs to a database of the step (from the last commit to ``item``):
    nobody sees there that it is the work of a program. ``(name, where)`` of each."""
    base = state.out_state.worktree_tree if state.out_state is not None else state.h0
    if not foreign or base is None or state.tmp is None:
        return []
    spec, alt = _wt_spec(repo), _alt_env(state)
    head = state.h0 or git.out(["hash-object", "-t", "tree", "--stdin"], cwd=repo, spec=spec, input=b"")
    args = ["diff-tree", "-r", "-z", "--raw", "--no-renames", "--end-of-options", head, base]
    held = {pathspec_path(s) for s in state.out_state.exclude_pathspecs} if state.out_state is not None else set()
    changes = _changes(git, args, cwd=repo, spec=spec, env=alt)
    own = companions.groups(repo, foreign)
    step = companions.groups(repo, _step(git, [], base, item, cwd=repo, spec=spec, env=alt))
    own = {path: one for path, one in own.items() if one in step.values()}  # not one this machine keeps for itself
    stay = {own[path] for path in companions.databases(repo, own)}

    def write(path: bytes, oid: bytes) -> Path:
        target = Path(state.tmp) / "before" / os.fsdecode(path)
        target.parent.mkdir(parents=True, exist_ok=True)
        blob = git.iter_z(["cat-file", "blob", "--end-of-options", oid], cwd=repo, spec=spec, sep=None, env_extra=alt)
        with open(target, "wb") as fh:
            for chunk in blob:
                fh.write(chunk)
        return target

    # what lies there now may be a database that is about to be made, or anything else: the version from before says it
    unsure = {path for path, one in own.items() if one not in stay} - changes.keys()
    there = _tree_entries(git, [], base, cwd=repo, spec=spec, env=alt) if stay or unsure else {}
    for path in sorted(path for path in unsure if there.get(path, (b"",))[0] in _PLAIN):
        target = write(path, there[path][1])
        if companions.is_database(target):
            stay.add(own[path])
        else:
            target.unlink()
    for path, one in companions.groups(repo, there).items():
        if one in stay:
            changes.setdefault(path, _Change(b"M", there[path], there[path]))
    group = companions.groups(repo, changes)
    parts = companions.databases(repo, group)  # of a database all files, one without the others is worth nothing
    wanted = {group[path] for path in changes if path in foreign and path in parts}
    saved = []
    for path, change in sorted(changes.items(), key=lambda c: (c[0] not in foreign, c[0])):
        if (
            (path not in foreign and group[path] not in wanted)
            or path in held
            or change.new[0] not in (*_PLAIN, _LINK_MODE)
        ):
            continue
        saved.append((display_path(path), write(path, change.new[1])))
    return saved


def _listed(files: Sequence[Path], most: int = 20) -> str:
    return ", ".join(map(str, files[:most])) + (f" and {len(files) - most} more" if len(files) > most else "")


def _reset(
    git: Git,
    repo: Path,
    state: GitApplyState,
    tree: str,
    foreign: set[bytes],
    spec: GitEnvSpec,
    alt: dict | None,
) -> None:
    """Index and files as ``tree`` has them, whatever they hold now, except ``foreign``: those files stay untouched."""
    target = tree
    if foreign:
        none = {p: (b"0", b"0" * len(tree)) for p in foreign}
        _index_info(git, [], none, cwd=repo, spec=spec, env=alt)
        env = alt
        if alt is not None and state.tmp is not None:
            env = {
                "GIT_OBJECT_DIRECTORY": str(_out_objects(state.tmp)),
                "GIT_ALTERNATE_OBJECT_DIRECTORIES": str(git_dirs(git, repo)[1] / "objects"),
            }
        target = _graft(git, [], tree, none, cwd=repo, spec=spec, env=env, scratch=state.tmp)
    git.run(
        ["read-tree", "-u", "--reset", "--no-sparse-checkout", "--end-of-options", target],
        cwd=repo,
        spec=spec,
        env_extra=alt,
    )
    if foreign:
        git.run(["read-tree", "--end-of-options", tree], cwd=repo, spec=spec, env_extra=alt)
        git.run(["update-index", "-q", "--refresh"], cwd=repo, spec=spec, env_extra=alt, check=False)


def _keep_changed(
    git: Git, repo: Path, added: Sequence[str], opened: set[bytes], spec: GitEnvSpec, alt: dict | None
) -> set[bytes]:
    """With the index at the received work tree (refreshed by the caller): the added paths that hold something
    other than what the forward step wrote — changed after c1, or never written by it with something else there
    now — and those of ``opened``. They leave the index, so the reset or merge that follows does not touch them: the
    inverse deletes only what it wrote (B2). Returns them (raw names)."""
    if not added:
        return set()
    proc = git.run(["diff-files", "-z", "--name-only"], cwd=repo, spec=spec, env_extra=alt)
    changed = {p for p in proc.stdout.split(b"\x00") if p} | opened
    root = os.fsencode(repo)
    keep = [p for p in (os.fsencode(r) for r in added) if p in changed and os.path.lexists(os.path.join(root, p))]
    if keep:
        git.run(
            ["update-index", "-z", "--force-remove", "--stdin"],
            cwd=repo,
            spec=spec,
            env_extra=alt,
            input=b"".join(p + b"\x00" for p in keep),
        )
    return set(keep)


def _release_added(
    git: Git,
    repo: Path,
    state: GitApplyState,
    kept: set[bytes],
    spec: GitEnvSpec,
    alt: dict | None,
    *,
    base: str | None = None,
) -> bool:
    """The inverse removes what the forward step added itself (R2-L3, B2): every added path leaves the index — with
    ``base`` also every other index entry ``base`` lacks — so the reset or merge that follows only writes and never
    deletes (git would also remove the parent directories a deletion empties, an empty directory the user had among
    them); the added paths not in ``kept`` (they hold what the forward step wrote, or nothing) are unlinked; then
    the directories the forward step created (``state.new_dirs``) go when empty. Returns whether the index
    changed."""
    names = {os.fsencode(p) for p in state.added_paths} - kept
    if base is not None:
        proc = git.run(
            ["diff", "--cached", "-z", "--name-only", "--no-renames", "--diff-filter=A", "--end-of-options", base],
            cwd=repo,
            spec=spec,
            env_extra=alt,
        )
        names |= {p for p in proc.stdout.split(b"\x00") if p}
    if names:
        git.run(
            ["update-index", "-z", "--force-remove", "--stdin"],
            cwd=repo,
            spec=spec,
            env_extra=alt,
            input=b"".join(p + b"\x00" for p in sorted(names)),
        )
    root = os.fsencode(repo)
    for rel in state.added_paths:
        raw = os.fsencode(rel)
        if raw in kept:
            continue
        path = os.path.join(root, raw)
        with companions.gone(), contextlib.suppress(IsADirectoryError):
            if not stat.S_ISDIR(os.lstat(path).st_mode):
                os.unlink(path)
    if state.new_dirs is None:
        _remove_empty_parents(repo, state.added_paths)
    else:
        for rel in sorted(state.new_dirs, key=lambda d: -d.count("/")):
            with contextlib.suppress(OSError):
                os.rmdir(os.path.join(root, os.fsencode(rel)))
    return bool(names)


def _refuse_gone(repo: Path, begun: bool) -> None:
    """The repository is not there. Somebody has moved it, with all that the step had put aside in it."""
    if not os.path.lexists(repo):
        raise ConflictError(
            f"{repo} is gone (if it was moved or renamed, move it back, then try again)"
            + (", and the files from before that the handover had put aside are in its git folder" if begun else ""),
            kind="changed_since_handover",
            path=str(repo),
            **({"needs_attention": True} if begun else {}),
        )


def _refuse_moved(git: Git, repo: Path, state: GitApplyState, item: _Item | None, current: Mapping[str, str]) -> None:
    """The inverse never takes a commit off a branch or out of HEAD that it did not put there."""
    moved = [n for n, new in state.planned_refs.items() if current.get(n) not in (None, new, state.old_refs.get(n))]
    if item is not None and not moved:
        head, ref = head_info(git, repo)
        known = {state.h0, item.head_commit, state.planned_refs.get(state.head_ref_before or "")}
        if head not in known or ref not in (state.head_ref_before, item.head_ref):
            moved = [ref or "HEAD"]
    if moved:
        raise ConflictError(
            f"{moved[0]} in {repo} was moved after the handover was interrupted (a commit or a checkout); the plugin "
            "does not take that back: put new commits on a branch of their own and check out what was there, then try "
            "again",
            kind="changed_since_handover",
            needs_attention=True,
            path=str(repo),
            ref=moved[0],
        )


def _give_back(
    git: Git,
    repo: Path,
    state: GitApplyState,
    received: _Item,
    late: Collection[companions.Group],
    spec: GitEnvSpec,
    alt: dict | None,
) -> tuple[set[bytes], dict[bytes, _Entry]]:
    """The databases of the inverse: ``(opened, back)``. ``opened``: those a program has written to since the step put
    them there, they stay. ``back``: those that lie here again as they were (the file itself when the step still had
    it), with their entries in the tree from before. The rest is for git."""
    base = state.h0 if state.mode is DestMode.UPDATE else state.out_state.worktree_tree  # type: ignore[union-attr]
    assert base is not None  # noqa: S101 - as in ``commit``
    item, where, root = _applied(received, state), _step_dir(git, repo, state), os.fsencode(repo)
    look = {"cwd": repo, "spec": spec, "env": alt}
    changes = _step(git, [], base, item, **look)
    _refuse_blocked(git, repo, state, changes, alt)
    _tidy(repo, where)
    old = os.fsencode(where / "old")
    strange = (_held(where / "old") | _held(where / "gone")) - changes.keys()  # as the other machine has them
    near = _near(git, repo, base, sorted(changes), strange, **look)
    attention = {"kind": "changed_since_handover", "needs_attention": True}
    _claim(repo, where, {p for name in ("old", "new", "gone", "base") for p in _held(where / name)}, **attention)
    _part_from(repo, where, changes, near)
    for name in ("new", "base", "told"):
        shutil.rmtree(where / name, ignore_errors=True)
    changes = {**changes, **{p: _Change(b"M", entry, entry) for p, entry in near.items()}}
    recalled = _recall(git, repo, where, changes, spec, state)
    kept = _held(where / "old") & changes.keys()
    away = {p: os.path.join(old, p) for p in kept}
    group = companions.groups(repo, changes, away)
    twice = {p for p in kept if exchange.same(os.path.join(root, p), away[p])}  # at its place still, or again
    for p in {p for p in twice if companions.order(p)}:  # there a program finds it
        os.unlink(away.pop(p))
        kept.discard(p)
        twice.discard(p)
    for p in _placed(root, kept - twice):
        exchange.clear(exchange.Part(p, os.path.join(root, p), away[p]))
    known = companions.stamps(repo, sorted(changes))
    opened = {p for p in _opened(git, repo, state, received, spec, alt) if group[p] not in late}
    opened |= {p for p in changes if group[p] in {group[path] for path in recalled}}
    names = _movable(repo, changes, group) | kept
    done = _back_already(git, repo, changes, {p: group[p] for p in names}, env=alt, scratch=state.tmp)
    kept -= done.keys()
    twice -= done.keys()
    names -= {p for p in names if group[p] in {group[path] for path in done}}
    opened -= {p for p in opened if group[p] in {group[path] for path in done}}
    names = {p for p in names if group[p] in {group[x] for x in names if x not in near or x in kept}}
    was = {p: companions.stamp(os.path.join(root, p)) for p in names}
    asked = {p: _Change(b"M", changes[p].new, changes[p].new) for p in names if changes[p].status != b"D"}
    changed = set(_private_changes(git, repo, asked, env=alt, scratch=state.tmp)) - twice
    tree = item.worktree_tree  # a large file, or one git had not written to the end, is for git
    names -= {p for p in changed - kept if _is_part_of(git, repo, tree, p, spec, alt, lfs=True)}
    # nor can anything be put into a folder that is a file now, or where a folder is
    free = {p for p in _placed(root, names) if not stat.S_ISDIR(getattr(_lstat(os.path.join(root, p)), "st_mode", 0))}
    names -= {p for p in names if group[p] in {group[x] for x in names - free}}
    # a program goes on with the version from before and has begun a log of its own: the other log stays where it is
    lent = {p for p in names & kept if group[p] in late and not companions.order(p) and was[p] and p not in twice}
    names -= lent
    stay = {group[p] for p in opened | ((changed - lent) & names)}
    stay |= {group[p] for p in names - asked.keys() - twice if was[p]}
    opened |= {p for p in names if group[p] in stay}
    names -= opened
    _claim(repo, where, names, **attention)
    lacking = {p: changes[p].old for p in names - kept - near.keys() if changes[p].status != b"A"}
    if lacking:
        _write_out(git, repo, where / "base", lacking, spec, state)
    while names:
        source = {
            p: where / ("old" if p in kept else "gone" if p in near else "base")
            for p in names
            if changes[p].status != b"A"
        }
        going = {p for p in names if group[p] in late}
        since = _exchange(repo, {p: was[p] for p in names}, where / "gone", source, known, group, going)
        if not since:
            _release(repo, where)
            return opened | lent, {**done, **{p: changes[p].old for p in names}}
        stay = {group[p] for p in since}
        opened |= {p for p in names if group[p] in stay}
        names -= opened
    _release(repo, where)
    return opened | lent, done


def _back_already(
    git: Git,
    repo: Path,
    changes: Mapping[bytes, _Change],
    group: Mapping[bytes, companions.Group],
    *,
    env: dict | None,
    scratch: Path | None,
) -> dict[bytes, _Entry]:
    """The databases that lie here as they were before the step, with their entries: the step never came to them, or an
    earlier run of the inverse did. A program may have them open by now, so nobody touches them again."""
    parts = {p: change for p, change in changes.items() if group.get(p)}
    root = os.fsencode(repo)
    there = {p for p in parts if os.path.lexists(os.path.join(root, p))}
    asked = {p: _Change(b"M", parts[p].old, parts[p].old) for p in there if parts[p].status != b"A"}
    same = asked.keys() - set(_private_changes(git, repo, asked, env=env, scratch=scratch))
    other = {group[p] for p in parts if (p in there if parts[p].status == b"A" else p not in same)}
    return {p: parts[p].old for p in same if group[p] not in other}


def _part_from(repo: Path, where: Path, changes: Mapping[bytes, _Change], near: Collection[bytes]) -> None:
    """Somebody made a database in the place of one that was away when the step, or an inverse, died: no log of the
    step is for it. Only one that has left its place is away, and that says the folder it went to, not where its log
    is: a log gets its second name while the database is still in use. ``near``: those the same on both sides."""
    root, slots = os.fsencode(repo), [where / name for name in ("old", "new", "gone", "base")]
    old, new, gone, base = map(os.fsencode, slots)
    has = {os.fsencode(folder): _held(folder) for folder in slots}
    held = _placed(root, set().union(*has.values()))
    group = companions.groups(repo, held, {p: os.path.join(old, p) for p in has[old]})
    for path in (p for p in held if companions.order(p) and (p in changes or p in near)):
        at, change = os.path.join(root, path), changes.get(path)
        if path in near:
            away = path in has[old] or path in has[gone]
        else:  # neither the one from before nor the one that arrives is there
            before = change.status != b"A" and path not in has[old] and path not in has[base]
            away = not before and (change.status == b"D" or path in has[new] or path in has[gone])
        if not away or not os.path.lexists(at) or companions.locked(at, reading=True):
            continue
        if any(exchange.same(at, os.path.join(folder, path)) for folder in has):
            continue
        for log in (p for p in held if group[p] == group[path] and not companions.order(p)):
            for folder in has:
                if exchange.same(os.path.join(root, log), os.path.join(folder, log)):
                    exchange.leave(os.path.join(root, log), os.path.join(folder, log))


def _near(
    git: Git,
    repo: Path,
    base: str,
    paths: Sequence[bytes],
    more: Collection[bytes],
    *,
    cwd: Path,
    spec: GitEnvSpec,
    env: dict | None,
) -> dict[bytes, _Entry]:
    """What belongs to one of ``paths`` (``companions``) and is the same on both sides, with its entry in ``base``, and
    those of ``more``: the step takes them away with the rest of their database."""
    found = {p for _, partners in companions.beside(repo, paths) for p in partners} | set(more)
    found -= set(paths)
    there = _tree_entries(git, [], base, cwd=cwd, spec=spec, env=env) if found else {}
    return {p: there[p] for p in found if p in there and there[p][0] in _PLAIN}


def _placed(root: bytes, paths: Collection[bytes]) -> set[bytes]:
    """Those of ``paths`` with a real folder below ``root``, or none at all yet: what a link in the place of the folder
    leads to does not lie at the path."""
    folders: dict[bytes, bool] = {}
    for path in paths:
        folder = os.path.dirname(path)
        if folder not in folders:
            folders[folder] = _in_the_way(root, path) is None
    return {path for path in paths if folders[os.path.dirname(path)]}


def _in_the_way(root: bytes, path: bytes) -> bytes | None:
    """What lies where ``path`` needs a folder, by its name in the project."""
    at = b""
    for part in path.split(b"/")[:-1]:
        at = os.path.join(at, part)
        found = _lstat(os.path.join(root, at))
        if found is None:
            return None
        if not stat.S_ISDIR(found.st_mode):
            return at
    return None


def _refuse_blocked(
    git: Git, repo: Path, state: GitApplyState, changes: Mapping[bytes, _Change], alt: dict | None
) -> None:
    """``ConflictError`` when something somebody made has the place of a folder that comes back: git deletes it without
    a word. Not what the step has put there itself."""
    root = os.fsencode(repo)
    found = {_in_the_way(root, path) for path, change in changes.items() if change.status != b"A"} - {None}
    came = {p: _Change(b"M", changes[p].new, changes[p].new) for p in found if p in changes}
    came = {p: change for p, change in came.items() if change.new[0] != b"000000"}
    since = found - (came.keys() - set(_private_changes(git, repo, came, env=alt, scratch=state.tmp)))
    for path in sorted(since):
        raise ConflictError(
            f"{display_path(path)} in {repo} has the place of a folder the other machine had deleted, and the plugin "
            "does not remove it: move it away, then try again",
            kind="changed_since_handover",
            needs_attention=True,
            path=str(repo),
        )


def _recall(
    git: Git, repo: Path, where: Path, changes: Mapping[bytes, _Change], spec: GitEnvSpec, state: GitApplyState
) -> set[bytes]:
    """An inverse that died had taken files away (``gone``). Drops those that are what arrived, or what was here
    before; one a program has written to since, or has open, goes back to its place with all of its database. Returns
    these. When their places are taken they stay where they are (``ConflictError``)."""
    gone, root = os.fsencode(where / "gone"), os.fsencode(repo)
    left = _held(where / "gone") & changes.keys()  # nothing else is of the step
    # a file with a second name is at its place: whoever writes to it works with what lies there
    left -= {p for p in left if _one_file(os.path.join(gone, p), os.path.join(root, p))}
    group = companions.groups(repo, left, {p: os.path.join(gone, p) for p in left})
    away = _gone(repo, where / "gone", left, group)
    left = {p for p in left if group[p] in away}
    if not left:
        shutil.rmtree(where / "gone", ignore_errors=True)
        return set()
    known: dict[str, set[bytes]] = {}
    for side in ("old", "new"):
        entries = {p: getattr(changes[p], side) for p in left & changes.keys()}
        entries = {p: entry for p, entry in entries.items() if entry[0] in _PLAIN}
        _write_out(git, repo, where / "told", entries, spec, state)
        told = os.fsencode(where / "told")
        known[side] = {p for p in entries if exchange.alike(os.path.join(gone, p), os.path.join(told, p))}
        shutil.rmtree(where / "told", ignore_errors=True)
    back: set[bytes] = set()
    for one in away:
        paths = {p for p in left if group[p] == one}
        mine = paths <= known["old"] | known["new"]
        log = any(not companions.order(p) for p in paths)
        parts = [exchange.Part(p, os.path.join(root, p), os.path.join(gone, p)) for p in sorted(paths)]
        first = [p for p in parts if companions.order(p.path)]
        if mine and not any(companions.in_hand(p.path, p.place, p.slot, log) for p in first):
            for p in parts:  # what is the same on both sides is needed again
                if p.path in known["old"] and not os.path.lexists(where / "old" / os.fsdecode(p.path)):
                    keep = os.path.join(os.fsencode(where / "old"), p.path)
                    os.makedirs(os.path.dirname(keep), mode=0o700, exist_ok=True)
                    os.rename(p.slot, keep)
            continue
        try:
            exchange.put(parts)
        except FileExistsError:
            files = ", ".join(os.fsdecode(p.slot) for p in parts)
            raise ConflictError(
                f"a program wrote to {display_path(parts[0].path)} in {repo} while a return was taken back; what it "
                f"wrote is in {files}, and another version is at its place",
                kind="changed_since_handover",
                needs_attention=True,
                path=str(repo),
            ) from None
        back |= paths
    shutil.rmtree(where / "gone", ignore_errors=True)
    return back


def _has(root: bytes, path: bytes) -> bool:
    """Is there a file of that name, in whatever letters (``companions.groups``)?"""
    folder, name = os.path.split(os.path.join(root, path))
    if os.path.lexists(os.path.join(folder, name)):
        return True
    rules = PlatformRules(windows=False, case_insensitive=True)
    with contextlib.suppress(OSError):
        return any(fold_key(os.fsdecode(n), rules) == os.fsdecode(name) for n in os.listdir(folder))
    return False


def _one_file(a: bytes, b: bytes) -> bool:
    one, two = _lstat(a), _lstat(b)
    return one is not None and two is not None and (one.st_dev, one.st_ino) == (two.st_dev, two.st_ino)


def rollback(
    git: Git,
    state: GitApplyState,
    item_pack: dict | None = None,
    *,
    partial: bool = False,
    late: Collection[companions.Group] = (),
) -> str | None:
    """Inverse of ``commit`` (DESIGN §3.4 c1 inverse); idempotent. Returns what the user has to know.
    For fresh mode ``state.dest`` must be the path
    ``commit`` returned, and the folder goes only while it holds what PREPARE put there (``newfolder``).
    ``partial=True``: the forward step may have stopped anywhere (an exception or a crash in
    its middle); return mode then resets the work tree to the out-state from an index that holds every path of
    the received tree (``read-tree -u --reset``) instead of the two-way merge, which refuses half-updated files
    (``_merge_back``; what it refuses is reset as well).
    Update mode always resets (``read-tree -u --reset H0``) and removes the paths the forward step added. With
    ``item_pack``, an added path that holds something other than the received content stays where it is, as an
    untracked file (``_keep_changed``, B2). The added paths are removed by the inverse itself, before git resets or
    merges, and of their parent directories only those the forward step created (``_release_added``, R2-L3). With
    ``item_pack`` a reset passes over every file that holds neither side's content (``_foreign``); a branch that moved
    on since the step (someone committed) stops the inverse before it changes anything (``needs_attention``). ``late``:
    databases (``companions.groups``) with a log that belongs to what comes back. Any other log that was written since
    belongs to what lies at the place now: that database stays with it. The inverse takes databases away and puts them
    back itself (``_give_back``), so that it can tell for one that is opened meanwhile too."""
    if state.mode in (DestMode.FRESH, DestMode.NO_CHECKOUT):
        return newfolder.undo(state, newfolder.read(state.laid), lambda repo: _staged(git, repo))
    repo = state.dest
    _refuse_gone(repo, True)
    refuse_orphaned_lock(git, repo)  # never run git against a locked index; the lock is the user's to remove
    spec = _wt_spec(repo)
    alt = _alt_env(state)
    item = _applied(parse_item(item_pack), state) if item_pack is not None else None
    current = _current_refs(git, repo)
    _refuse_moved(git, repo, state, item, current)
    saved: list[tuple[str, Path]] = []
    foreign: set[bytes] = set()
    opened: set[bytes] = set()
    back: dict[bytes, _Entry] = {}
    if item is not None:
        with _says_where(state, _step_dir(git, repo, state)):
            opened, back = _give_back(git, repo, state, parse_item(item_pack), late, spec, alt)
    mine = back.keys()
    if state.mode is DestMode.RETURN and not (partial or opened):
        partial = not _merge_back(git, repo, state, item, back, spec, alt)
    if state.mode is DestMode.RETURN and (partial or opened) and item is not None:
        out = state.out_state
        assert out is not None  # noqa: S101 - return states carry it
        foreign = _foreign(git, repo, state, item, out.worktree_tree, opened, spec, alt) - mine
        saved = _save_originals(git, repo, state, foreign, item)
        kept = _keep_changed(git, repo, state.added_paths, opened, spec, alt)
        _release_added(git, repo, state, kept, spec, alt)
        _reset(git, repo, state, out.worktree_tree, foreign | mine | _in_use(repo, opened, foreign), spec, alt)
        _store_tree(git, repo, out.index_tree, spec, alt, state.tmp)
        git.run(["read-tree", "--end-of-options", out.index_tree], cwd=repo, spec=spec, env_extra=alt)
        _restage(git, repo, state, spec, alt)
        git.run(["update-index", "-q", "--refresh"], cwd=repo, spec=spec, env_extra=alt, check=False)
    elif state.mode is DestMode.UPDATE:
        assert state.h0 is not None  # noqa: S101 - update states carry H0
        kept: set[bytes] = set()
        if item is not None:
            foreign = _foreign(git, repo, state, item, state.h0, opened, spec, alt) - mine
            saved = _save_originals(git, repo, state, foreign, item)
            kept = _keep_changed(git, repo, state.added_paths, opened, spec, alt)
        _release_added(git, repo, state, kept, spec, alt, base=state.h0)
        _reset(git, repo, state, state.h0, foreign | mine | _in_use(repo, opened, foreign), spec, alt)
    _set_modes(git, repo, state, after=False, but=foreign)
    told = left_elsewhere(git, state)
    _clear(_step_dir(git, repo, state))
    cmds = []
    for name in state.planned_refs:
        old = state.old_refs.get(name)
        if old is not None:
            if current.get(name) != old:
                cmds.append(("update", name, old))
        elif name in current:
            cmds.append(("delete", name))
    _update_refs(git, repo, cmds)
    if state.head_ref_before is not None:
        git.run(["symbolic-ref", "HEAD", state.head_ref_before], cwd=repo, spec=spec)
    elif state.h0 is not None:
        git.run(["update-ref", "--no-deref", "HEAD", state.h0], cwd=repo, spec=_wt_spec(repo, identity=True))
    entries = _stash_list(git, repo)
    ours = {c for c, _ in item.stash} if item is not None else set(entries)
    # last first, so that the numbers of the others hold; an entry somebody stashed since the step is not ours
    for n in reversed(range(max(0, len(entries) - state.stash_before))):
        if entries[n] in ours:
            git.run(["stash", "drop", "-q", f"stash@{{{n}}}"], cwd=repo, spec=spec)
    if saved:
        name, where = saved[0]
        more = f" and {len(saved) - 1} more" if saved[1:] else ""
        files = (
            f"file from before is {where}" if not more else f"files from before are {_listed([at for _, at in saved])}"
        )
        raise ConflictError(
            f"{name}{more} in {repo} was changed after the handover was interrupted; it stays, everything else is as "
            f"it was, and the {files}" + (f"; {told}" if told else ""),
            kind="changed_since_handover",
            needs_attention=True,
            path=str(repo),
            count=len(saved),
        )
    return told


def _in_use(repo: Path, opened: set[bytes], foreign: set[bytes]) -> set[bytes]:
    """The files of ``opened`` that are not for git, which writes one anew when only the index says that it differs: all
    of a database that lies there, also a log that has gone since when the database was written to (``foreign``). A log
    that is not there beside a database as it was before comes back, and so does a database that is away."""
    root, own = os.fsencode(repo), companions.groups(repo, opened)
    here = {p for p in own if _lstat(os.path.join(root, p))}
    there, written = ({own[p] for p in some if companions.order(p)} for some in (here, here & foreign))
    return {p for p, one in own.items() if one in written or (one in there and p in here)}


def _merge_back(
    git: Git,
    repo: Path,
    state: GitApplyState,
    item: _Item | None,
    back: Mapping[bytes, _Entry],
    spec: GitEnvSpec,
    alt: dict | None,
) -> bool:
    """The inverse of a return as a two-way merge, for a step that came to its end. False: git finds files that are
    not as the step left them (it died half way, or somebody changed one since) and has touched none."""
    out = state.out_state
    assert out is not None  # noqa: S101 - return states carry it
    w_in = None
    if item is not None:
        w_in = item.worktree_tree
        git.run(["read-tree", "--end-of-options", w_in], cwd=repo, spec=spec, env_extra=alt)
        git.run(["update-index", "-q", "--refresh"], cwd=repo, spec=spec, env_extra=alt, check=False)
        kept = _keep_changed(git, repo, state.added_paths, set(), spec, alt)
        if _release_added(git, repo, state, kept, spec, alt) or kept:
            # merge from the index as it now is (the received tree without the added paths): the two-way merge
            # would refuse a kept file as "untracked, would be removed", and it deletes nothing (R2-L3)
            w_in = git.out(["write-tree"], cwd=repo, spec=spec, env_extra=alt)
        _index_info(git, [], back, cwd=repo, spec=spec, env=alt)
        merge = ["read-tree", "-u", "-m", "--no-sparse-checkout", "--end-of-options", w_in, out.worktree_tree]
        try:
            git.run(merge, cwd=repo, spec=spec, env_extra=alt)
        except GitCommandError:
            return False
    _store_tree(git, repo, out.index_tree, spec, alt, state.tmp)
    git.run(["read-tree", "--end-of-options", out.index_tree], cwd=repo, spec=spec, env_extra=alt)
    _restage(git, repo, state, spec, alt)
    git.run(["update-index", "-q", "--refresh"], cwd=repo, spec=spec, env_extra=alt, check=False)
    return True


def _remove_empty_parents(repo: Path, rels: Sequence[str]) -> None:
    dirs = {os.path.dirname(r) for r in rels if "/" in r}
    for d in sorted(dirs, key=lambda x: -x.count("/")):
        cur = d
        while cur:
            path = Path(os.fsdecode(os.path.join(os.fsencode(repo), os.fsencode(cur))))
            try:
                path.rmdir()
            except OSError:
                break
            cur = os.path.dirname(cur)


def discard(git: Git, state: GitApplyState) -> None:
    """Drop a prepared, uncommitted item: the partial directory (fresh) and any quarantine; objects already copied
    into an existing repository are unreferenced and harmless (git's own gc removes them)."""
    if state.mode in (DestMode.FRESH, DestMode.NO_CHECKOUT) and state.partial is not None and state.partial.exists():
        shutil.rmtree(state.partial, ignore_errors=True)
    if state.qdir is not None:
        shutil.rmtree(state.qdir, ignore_errors=True)


def discard_landed(git: Git, state: GitApplyState, tell: Callable[[str], None]) -> str | None:
    """``discard`` of a new folder that has been at its place, where somebody can have worked in it
    (``newfolder.drop``)."""
    return newfolder.drop(state, newfolder.read(state.laid), lambda repo: _staged(git, repo), tell=tell)


__all__ = [
    "GitApplyState",
    "GitCommandError",
    "commit",
    "commit_fresh",
    "discard",
    "obstructions",
    "parse_item",
    "path_issues",
    "place_lfs",
    "prepare_fresh",
    "prepare_return",
    "prepare_update",
    "quarantine_and_verify",
    "refuse_orphaned_lock",
    "rollback",
    "state_from_dict",
    "state_to_dict",
    "stream_pack",
    "transfer_pack",
    "write_remote_config",
]


def _p(value: Path | None) -> str | None:
    return enc_path(str(value)) if value is not None else None


def _P(value: str | None) -> Path | None:
    return Path(dec_path(value)) if value is not None else None


def state_to_dict(s: GitApplyState) -> dict:
    """JSON-safe snapshot of a prepared git item (journal / crash recovery)."""
    out = None
    if s.out_state is not None:
        out = {
            "head": s.out_state.head,
            "index_tree": s.out_state.index_tree,
            "worktree_tree": s.out_state.worktree_tree,
            "branch": s.out_state.branch,
            "exclude_pathspecs": list(s.out_state.exclude_pathspecs),
        }
    return {
        "dest": _p(s.dest),
        "mode": s.mode.value,
        "partial": _p(s.partial),
        "h0": s.h0,
        "old_refs": dict(s.old_refs),
        "added_paths": [enc_path(p) for p in s.added_paths],
        "out_state": out,
        "qdir": _p(s.qdir),
        "fallback": _p(s.fallback),
        "head_ref_before": s.head_ref_before,
        "planned_refs": dict(s.planned_refs),
        "skipped_refs": list(s.skipped_refs),
        "stash_before": s.stash_before,
        "warnings": list(s.warnings),
        "case_collisions": [list(p) for p in s.case_collisions],
        "tmp": _p(s.tmp),
        "case_insensitive": s.case_insensitive,
        "new_dirs": [enc_path(p) for p in s.new_dirs] if s.new_dirs is not None else None,
        "worktree_tree": s.worktree_tree,
        "index_tree": s.index_tree,
        "staged": [list(e) for e in s.staged],
        "modes": [list(m) for m in s.modes],
        "proven": s.proven,
        "laid": newfolder.to_dict(s.laid),
    }


def state_from_dict(d: dict) -> GitApplyState:
    """Inverse of ``state_to_dict``."""
    out = d.get("out_state")
    return GitApplyState(
        dest=_P(d["dest"]),  # type: ignore[arg-type]
        mode=DestMode(d["mode"]),
        partial=_P(d.get("partial")),
        h0=d.get("h0"),
        old_refs=dict(d.get("old_refs") or {}),
        added_paths=tuple(dec_path(p) for p in d.get("added_paths") or ()),
        out_state=GitState(
            out["head"], out["index_tree"], out["worktree_tree"], out.get("branch"), tuple(out["exclude_pathspecs"])
        )
        if out
        else None,
        qdir=_P(d.get("qdir")),
        fallback=_P(d.get("fallback")),
        head_ref_before=d.get("head_ref_before"),
        planned_refs=dict(d.get("planned_refs") or {}),
        skipped_refs=tuple(d.get("skipped_refs") or ()),
        stash_before=int(d.get("stash_before") or 0),
        warnings=tuple(d.get("warnings") or ()),
        case_collisions=tuple(tuple(p) for p in d.get("case_collisions") or ()),
        tmp=_P(d.get("tmp")),
        case_insensitive=d.get("case_insensitive") is True,
        new_dirs=tuple(dec_path(p) for p in d["new_dirs"]) if d.get("new_dirs") is not None else None,
        worktree_tree=d.get("worktree_tree"),
        index_tree=d.get("index_tree"),
        staged=tuple((str(m), str(o), str(p)) for m, o, p in d.get("staged") or ()),
        modes=tuple((str(p), int(a), int(b), int(u), int(g)) for p, a, b, u, g in d.get("modes") or ()),
        proven=d.get("proven") is True,
        laid=newfolder.from_dict(d.get("laid")),
    )
