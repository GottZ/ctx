"""File trees without git: scan, pack, materialise (layer L4, stdlib only; DESIGN §9.6, §10.3–§10.5).

Source: ``scan`` walks with ``os.scandir`` on raw byte names, never follows a symlink, applies the ignore rules
(``ignore.IgnoreMatcher``) and the secrets policy (``policy.check_source_file``), records links and skips special
files; ``pack_tree`` streams every file into blocks and writes a ``ctxh.tree`` manifest, also streamed (canonical
JSON, entries sorted).

Target: ``prepare_fresh`` builds the tree inside a 0700 partial directory — directories first, then files
(``O_EXCL|O_NOFOLLOW``, 0600 while written, then the recorded exec bit under the umask, mtime restored), symlinks
last and only when relative and inside the tree; ``commit`` renames the partial onto the destination.
``prepare_update`` is allowed only when the destination still equals the plugin's last fingerprint; changed
files are staged beside their destination and swapped in at commit after a ``(size, mtime_ns, inode)``
re-check, with backups for the inverse; a path that was free at PREPARE is only ever filled, never replaced
(H10). Both modes check the declared bytes against the target's cap and the free space before the first write
(H11).

Names: a manifest entry carries ``path`` (UTF-8) and, for a name that is not valid UTF-8, ``raw`` (base64 of the
bytes; ``path`` is then only a display form). POSIX targets accept control characters and non-UTF-8 bytes in
names (they are legal there); every other rule of ``paths.check_rel`` applies on every target.
"""

from __future__ import annotations

import base64
import contextlib
import errno
import hashlib
import json
import os
import shutil
import stat
from collections.abc import Callable, Collection, Iterable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field, replace
from pathlib import Path

from . import companions, exchange, newfolder
from .contracts import BlockSink, BlockSource
from .errors import (
    BadRequest,
    BlockCorrupt,
    ConflictError,
    HandoverError,
    InsufficientStorage,
    PayloadTooLarge,
    PolicyDenied,
)
from .gitops import (
    LeftOut,
    dec_path,
    enc_path,
    in_place_of,
    keep_mode,
    kept_warnings,
    may_not_have_arrived,
    object_manifest,
    open_partial,
    prepared_by_older,
    put_stream,
    read_json_object,
    refused_warnings,
    sha256_file,
    undo_failed,
    write_object_to,
)
from .ignore import IgnoreMatcher
from .model import DestMode, NotTransferred, ObjectManifest
from .paths import PlatformRules, check_rel, fold_key
from .policy import (
    PolicyConfig,
    SourceCheckCache,
    _entry_stat,
    check_source_file,
    check_tree_entry,
    is_denied_name,
    open_source_file,
)

TREE_KIND = "ctxh.tree"
TREE_MEDIA = "application/json"
FILE_MEDIA = "application/octet-stream"
FP_VERSION = 1
DEFAULT_MAX_BYTES = 10 * 1024**3  # ``Options.max_total_bytes``; callers pass the target's own cap
_DISK_MARGIN = 1.1
_NO_CASE = PlatformRules(windows=False, case_insensitive=True)  # to be careful: not every such disk is known as one


def _never() -> bool:
    return False


@dataclass(frozen=True)
class TreeEntry:
    """One manifest entry (DESIGN §9.1). ``raw`` (addition): base64 of the name bytes when they are not UTF-8."""

    path: str
    type: str
    mode: str
    size: int
    mtime_ns: int
    object: str | None
    target: str | None
    raw: str | None = None


@dataclass(frozen=True)
class TreeApplyState:
    """A prepared tree item (INTERFACES §4.3 plus additions with defaults)."""

    dest: Path
    mode: DestMode
    partial: Path | None
    staged: tuple[tuple[Path, Path], ...]
    backups: tuple[tuple[Path, Path], ...]
    removed: tuple[Path, ...]
    skipped: tuple[NotTransferred, ...] = ()
    fingerprint: dict = field(default_factory=dict)
    expect: tuple[tuple[Path, int, int, int], ...] = ()
    created_dirs: tuple[Path, ...] = ()
    fallback: Path | None = None
    staged_meta: tuple[tuple[int, int, int, str], ...] = ()
    warnings: tuple[str, ...] = ()
    partners: tuple[tuple[Path, int, int, int], ...] = ()
    """As ``expect``, for files that stay as they are and belong to one that is replaced or removed (``companions``)."""
    held: tuple[tuple[Path, Path, Path], ...] = ()
    """Where each of ``partners`` waits while the rest of its database is replaced: nobody may find a part of one. Then
    its place among the backups, when they do not go back."""
    proven: bool = True
    """``removed`` holds only what the sender deleted. False: a snapshot of a version before 0.1.9, which took every
    file the pack did not hold for deleted."""
    record: Path | None = None
    """Where commit and its undo write down beside which files they may have some of their own (``exchange.claim``).
    None: prepared by 0.1.17 or older."""
    folder: int = 0
    """The inode of ``dest`` (update mode; 0: not known): another folder of that name is not the one that was prepared
    (``_refuse_moved``)."""
    contents: tuple[str, ...] = ()
    """What each of ``expect`` holds (sha256, or where a link leads). Empty: prepared by 0.1.19 or older, or nothing is
    replaced."""
    made: tuple[int, ...] = ()
    """When each of ``staged_meta`` was made (``companions.made``). Empty: prepared by 0.1.19 or older."""
    laid: newfolder.Laid | Path | None = None
    """What PREPARE has put into the new folder (fresh mode), or the file that says it. None: prepared by 0.1.21 or
    older."""


# ---------------------------------------------------------------------------------------------------------
# Names
# ---------------------------------------------------------------------------------------------------------


def _name_fields(rel: bytes) -> tuple[str, str | None]:
    try:
        return rel.decode("utf-8"), None
    except UnicodeDecodeError:
        return rel.decode("utf-8", errors="backslashreplace"), base64.b64encode(rel).decode("ascii")


def _quoted(rel: bytes) -> str:
    """A name for a message of one line."""
    return repr(_name_fields(rel)[0][:200])


def entry_rel_bytes(entry: dict | TreeEntry) -> bytes:
    """The raw relative name of a manifest entry (``raw`` when present, else ``path`` as UTF-8)."""
    raw = entry.raw if isinstance(entry, TreeEntry) else entry.get("raw")
    path = entry.path if isinstance(entry, TreeEntry) else entry.get("path")
    if raw is not None:
        if not isinstance(raw, str):
            raise BadRequest("raw name must be base64", field="raw")
        try:
            return base64.b64decode(raw, validate=True)
        except ValueError:
            raise BadRequest("raw name must be base64", field="raw") from None
    if not isinstance(path, str):
        raise BadRequest("entry path must be a string", field="path")
    try:
        return path.encode("utf-8")
    except UnicodeEncodeError:
        raise BadRequest("entry path is not UTF-8", field="path") from None


def fp_key(rel: bytes) -> str:
    """Fingerprint key of a relative name (UTF-8 text, or ``b64:`` + base64 for other bytes)."""
    try:
        return rel.decode("utf-8")
    except UnicodeDecodeError:
        return "b64:" + base64.b64encode(rel).decode("ascii")


def safe_rel(rel: bytes, rules: PlatformRules) -> str:
    """Validate a received relative name with ``paths.check_rel``; on POSIX targets control characters and
    non-UTF-8 bytes are legal names there (``allow_control``, W095). Returns the name as a ``str``
    (surrogateescape)."""
    if b"\x00" in rel:
        raise PolicyDenied("NUL in a received name", reason="control_character")
    text = os.fsdecode(rel)
    if rules.windows:
        try:
            rel.decode("utf-8")
        except UnicodeDecodeError:
            raise PolicyDenied("name is not representable on Windows", reason="encoding") from None
    check_rel(text, rules, allow_control=True)
    return text


def _join(root: Path, rel: bytes) -> Path:
    return Path(os.fsdecode(os.path.join(os.fsencode(root), rel)))


def _parents_real(root: Path, rel: bytes) -> None:
    """Every existing parent of ``root/rel`` inside ``root`` must be a real directory (``lstat``)."""
    parts = rel.split(b"/")[:-1]
    cur = os.fsencode(root)
    for part in parts:
        cur = os.path.join(cur, part)
        try:
            st = os.lstat(cur)
        except FileNotFoundError:
            return
        if not stat.S_ISDIR(st.st_mode):
            raise PolicyDenied("a parent of a received path is not a directory", reason="symlink_component")


# ---------------------------------------------------------------------------------------------------------
# Source: scan and pack
# ---------------------------------------------------------------------------------------------------------


def _mode_of(st: os.stat_result) -> str:
    if stat.S_ISDIR(st.st_mode):
        return "040755"
    if stat.S_ISLNK(st.st_mode):
        return "120000"
    return "100755" if st.st_mode & 0o111 else "100644"


_MAX_LINK_HOPS = 40
"""Links followed in one resolution (Linux ``SYMLOOP_MAX``); beyond it, and in a loop, the chain rule stops."""
_GONE = object()
_STOP = object()


def links_through_left_out(
    links: Mapping[str, str], gone: Iterable[str], key: Callable[[str], str] = lambda s: s
) -> list[str]:
    """The links of a tree whose target leads through a link the tree leaves out (L3-F27, rest of H9): ``links``
    maps each kept link (path relative to the root, ``/``-separated) to its target — inside the tree by
    ``policy.check_tree_entry``, so ``..`` only leads and climbs real directories — and ``gone`` names the links left
    out. A target is followed component by component through the kept links (resolved once each); one that meets a
    left-out link, or a kept link that does, is listed — so a chain is transferred whole or not at all, never as a
    dangling half. A target that only names a missing path stays as the user made it; so do a loop and a chain longer
    than ``_MAX_LINK_HOPS`` (nothing left out on their way). ``key``: the path comparison (``paths.fold_key``)."""
    links = {key(p): t for p, t in links.items()}
    gone_keys = {key(p) for p in gone}
    memo: dict[str, object] = {}  # link -> its resolved path or _GONE

    def expand(path: str, depth: int) -> object:
        if path in memo:
            return memo[path]
        if depth >= _MAX_LINK_HOPS:
            return _STOP
        res = walk(path.rpartition("/")[0], links[path], depth + 1)
        if res is not _STOP:
            memo[path] = res
        return res

    def walk(base: str, target: str, depth: int) -> object:
        cur = base.split("/") if base else []
        for comp in target.replace("\\", "/").split("/"):
            if comp in ("", "."):
                continue
            if comp == "..":
                if cur:
                    cur.pop()
                continue
            cur.append(comp)
            k = key("/".join(cur))
            if k in gone_keys:
                return _GONE
            if k in links:
                res = expand(k, depth)
                if res is _GONE or res is _STOP:
                    return res
                cur = str(res).split("/") if res else []
        return "/".join(cur)

    if not gone_keys:
        return []
    return [p for p in sorted(links) if expand(p, 0) is _GONE]


def scan(
    root: Path,
    matcher: IgnoreMatcher,
    cfg: PolicyConfig,
    cancelled: Callable[[], bool] = _never,
    *,
    names: dict[bytes, str] | None = None,
    cache: SourceCheckCache | None = None,
) -> tuple[list[TreeEntry], list[NotTransferred]]:
    """Walk ``root`` (DESIGN §9.6): ignored entries pruned (one report per pruned directory or file), denied and
    special files reported, symlinks recorded as links (only relative targets inside the tree; a link whose target
    leads through a link left out goes too, reported ``symlink`` — ``links_through_left_out``, L3-F27), at most
    ``cfg.max_files`` entries (``PolicyDenied(reason=max_files)`` beyond). Entries are sorted by raw name. ``names``
    (when given) takes the raw name and the reason of everything left out (``gitops.LeftOut``). ``cache``: that of the
    plan, which counts what will stay; the scan of the pack step looks at everything anew."""
    root = Path(root)
    base = os.fsencode(root)
    entries: list[TreeEntry] = []
    left: list[NotTransferred] = []
    raw_left: dict[bytes, str] = names if names is not None else {}

    def leave(rel: bytes, why: str) -> None:
        left.append(NotTransferred(_name_fields(rel)[0], why))
        raw_left[rel] = why

    gone_links: set[str] = set()
    stack: list[bytes] = [b""]
    policy_cache = cache or SourceCheckCache()  # one scan, one cache (never across scans)
    while stack:
        if cancelled():
            from .errors import Cancelled

            raise Cancelled("cancelled while scanning")
        rel_dir = stack.pop()
        full_dir = os.path.join(base, rel_dir) if rel_dir else base
        try:
            with os.scandir(full_dir) as it:
                children = sorted(it, key=lambda e: e.name)
        except OSError:
            leave(rel_dir or b".", "unreadable")
            continue
        subdirs: list[bytes] = []
        for child in children:
            rel = os.path.join(rel_dir, child.name) if rel_dir else child.name
            text = os.fsdecode(rel)
            shown, raw = _name_fields(rel)
            try:
                st = child.stat(follow_symlinks=False)
            except OSError:
                leave(rel, "missing")
                continue
            is_dir = stat.S_ISDIR(st.st_mode)
            if matcher.ignored(text, is_dir):
                leave(rel, "ignored")
                if stat.S_ISLNK(st.st_mode):
                    gone_links.add(text)
                continue
            path = _join(root, rel)
            if stat.S_ISLNK(st.st_mode):
                if is_denied_name(text, case_insensitive=cfg.case_insensitive):
                    leave(rel, "secret")
                    gone_links.add(text)
                    continue
                try:
                    target = os.readlink(path)
                    target.encode("utf-8")
                except (OSError, UnicodeEncodeError):
                    leave(rel, "symlink")
                    gone_links.add(text)
                    continue
                entry = TreeEntry(shown, "symlink", "120000", 0, st.st_mtime_ns, None, target, raw)
                if not check_tree_entry({**entry.__dict__, "path": text}).allowed:
                    leave(rel, "symlink")
                    gone_links.add(text)
                    continue
                entries.append(entry)
            elif is_dir or stat.S_ISREG(st.st_mode):
                verdict = check_source_file(path, cfg, explicit=False, item_root=root, cache=policy_cache, opened=True)
                if not verdict.allowed:
                    leave(rel, verdict.reason or "special")
                    continue
                if is_dir:
                    entries.append(TreeEntry(shown, "dir", "040755", 0, st.st_mtime_ns, None, None, raw))
                    subdirs.append(rel)
                else:
                    entries.append(TreeEntry(shown, "file", _mode_of(st), st.st_size, st.st_mtime_ns, None, None, raw))
            else:
                leave(rel, "special")
            if len(entries) > cfg.max_files:
                raise PolicyDenied(
                    f"the folder holds more than {cfg.max_files} files and folders (max_files setting)",
                    reason="max_files",
                    max_files=cfg.max_files,
                    path=str(root),
                )
        stack.extend(reversed(subdirs))
    if gone_links:
        rules = cfg.platform_rules()
        linked = {os.fsdecode(entry_rel_bytes(e)): e for e in entries if e.type == "symlink"}
        chained = set(
            links_through_left_out(
                {p: str(e.target) for p, e in linked.items()}, gone_links, key=lambda s: fold_key(s, rules)
            )
        )
        if chained:
            drop = {id(e) for p, e in linked.items() if fold_key(p, rules) in chained}
            for e in entries:
                if id(e) in drop:
                    leave(entry_rel_bytes(e), "symlink")
            entries = [e for e in entries if id(e) not in drop]
    entries.sort(key=entry_rel_bytes)
    return entries, left


def _entry_doc(e: TreeEntry) -> dict:
    doc = {"path": e.path, "type": e.type, "mode": e.mode, "size": e.size, "mtime_ns": e.mtime_ns}
    if e.type == "file":
        doc["object"] = e.object
    if e.type == "symlink":
        doc["target"] = e.target
    if e.raw is not None:
        doc["raw"] = e.raw
    return doc


def _canonical(doc: dict) -> bytes:
    return json.dumps(doc, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False).encode("utf-8")


class _ManifestReader:
    """Streams ``{"entries":[…],"kind":"ctxh.tree","v":1}`` (canonical: keys sorted) without building it whole."""

    def __init__(self, docs: Iterator[dict]):
        self._parts = self._gen(docs)
        self._buf = b""

    @staticmethod
    def _gen(docs: Iterator[dict]) -> Iterator[bytes]:
        yield b'{"entries":['
        first = True
        for d in docs:
            yield (b"" if first else b",") + _canonical(d)
            first = False
        yield b'],"kind":"' + TREE_KIND.encode() + b'","v":1}'

    def read(self, n: int) -> bytes:
        while len(self._buf) < n:
            try:
                self._buf += next(self._parts)
            except StopIteration:
                break
        out, self._buf = self._buf[:n], self._buf[n:]
        return out


def pack_tree(
    entries: Sequence[TreeEntry],
    root: Path,
    store: BlockSink,
    cancelled: Callable[[], bool] = _never,
    *,
    cfg: PolicyConfig,
    dropped: list[NotTransferred] | None = None,
    packed: dict[str, list] | None = None,
) -> str:
    """Stream every file of ``entries`` into ``store`` and return the object id of the tree manifest. Each file is
    opened and judged once more as what it is then (``policy.open_source_file``): one that is gone (``missing``), cannot
    be opened (``unreadable``) or is no longer what the scan allowed (``special``, ``secret``, ``hermes`` …) is left out
    of the manifest and appended to ``dropped`` (when given) — the caller reports it and does not count it. ``packed``
    (when given) takes the fingerprint of every file and link as it was packed: a file saved while the others are read
    is not what the other machine gets."""
    root = Path(root)
    policy_cache = SourceCheckCache()  # its own, not the scan's: this looks again

    def drop(e: TreeEntry, why: str) -> None:
        if dropped is not None:
            dropped.append(NotTransferred(e.path, why))

    def docs() -> Iterator[dict]:
        for e in entries:
            key = fp_key(entry_rel_bytes(e))
            if e.type != "file":
                if packed is not None and e.type == "symlink":
                    packed[key] = ["symlink", 0, 0, e.target]
                yield _entry_doc(e)
                continue
            path = _join(root, entry_rel_bytes(e))
            try:
                fd = open_source_file(path, cfg, item_root=root, cache=policy_cache)
            except PolicyDenied as exc:
                drop(e, str(exc.details.get("reason") or "special"))
                continue
            except FileNotFoundError:
                drop(e, "missing")
                continue
            except OSError:
                drop(e, "unreadable")
                continue
            with os.fdopen(fd, "rb") as fh:
                st = os.fstat(fh.fileno())
                m = put_stream(store, fh, media=FILE_MEDIA, cancelled=cancelled)
            if packed is not None:
                packed[key] = _fp_file(m.size, st.st_mtime_ns, m.sha256)
            yield _entry_doc(TreeEntry(e.path, "file", e.mode, m.size, st.st_mtime_ns, m.object_id, None, e.raw))

    m = put_stream(store, _ManifestReader(docs()), media=TREE_MEDIA, cancelled=cancelled)
    return m.object_id


# ---------------------------------------------------------------------------------------------------------
# Target
# ---------------------------------------------------------------------------------------------------------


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


def load_manifest(store: BlockSource, manifest_id: str, *, max_files: int) -> list[dict]:
    """A received tree manifest: size-capped (64 MiB) before parsing, shape checked, ``max_files`` enforced before
    anything is written (SEC 2.5)."""
    doc = read_json_object(store, manifest_id)
    if not isinstance(doc, dict) or doc.get("kind") != TREE_KIND or doc.get("v") != 1:
        raise BadRequest("not a ctxh.tree manifest", field="kind")
    entries = doc.get("entries")
    if not isinstance(entries, list):
        raise BadRequest("tree manifest without entries", field="entries")
    if len(entries) > max_files:
        raise PayloadTooLarge(
            "the handed-over folder has more files than the max_files setting on the receiving machine allows",
            entries=len(entries),
            max_files=max_files,
            field="max_files",
        )
    if not all(isinstance(e, dict) for e in entries):
        raise BadRequest("tree manifest entry is not an object", field="entries")
    return entries


def check_room(
    nbytes: int,
    where: Path,
    *,
    max_bytes: int,
    write_bytes: int | None = None,
    what: str,
    room: Callable[[int, Path, int, str], None] | None = None,
) -> None:
    """Before the first byte is written (H11, R28): ``nbytes`` (the declared size of what arrives) must not exceed
    ``max_bytes`` (the target's own cap), and ``write_bytes`` (default ``nbytes``: what is written now) × 1.1 must
    fit into the free space of the file system holding ``where`` (its nearest existing ancestor). One stored block
    can stand for any number of identical files, so the stored size bounds nothing. ``room``: the workspace
    transaction's job-wide check of the same numbers (``(nbytes, where, write_bytes, what)``; the cap holds per job,
    not per item — ``materialize``), called last."""
    if nbytes > max_bytes:
        raise PayloadTooLarge(
            f"the {what} is larger than the max_total_gb setting on the receiving machine allows",
            bytes=nbytes,
            max_bytes=max_bytes,
        )
    write = nbytes if write_bytes is None else write_bytes
    need = int(write * _DISK_MARGIN)
    probe = Path(where)
    while not probe.exists() and probe != probe.parent:
        probe = probe.parent
    free = shutil.disk_usage(probe).free
    if need > free:
        raise InsufficientStorage(
            f"not enough free space for the {what}", need_bytes=need, free_bytes=free, path=str(probe)
        )
    if room is not None:
        room(nbytes, probe, write, what)


@dataclass
class _Checked:
    rel: bytes
    entry: dict
    key: str


def _file_bytes(checked: Sequence[_Checked]) -> int:
    # sizes are whole and non-negative (policy.check_tree_entry)
    return sum(int(c.entry["size"]) for c in checked if c.entry["type"] == "file")


def _check_entries(entries: Sequence[dict], rules: PlatformRules) -> tuple[list[_Checked], list[NotTransferred]]:
    ok: list[_Checked] = []
    skipped: list[NotTransferred] = []
    seen: dict[str, str] = {}
    gone_links: set[str] = set()
    for e in entries:
        shown = str(e.get("path"))[:300]
        is_link = e.get("type") == "symlink"
        try:
            rel = entry_rel_bytes(e)
            text = safe_rel(rel, rules)
        except (PolicyDenied, BadRequest) as exc:
            skipped.append(NotTransferred(shown, "unsafe_path:" + str(exc.details.get("reason", "invalid"))))
            if is_link:
                gone_links.add(shown)
            continue
        verdict = check_tree_entry({**e, "path": text})
        if not verdict.allowed:
            skipped.append(NotTransferred(shown, verdict.reason or "special"))
            if is_link:
                gone_links.add(text)
            continue
        if e["type"] == "file" and not isinstance(e.get("object"), str):
            skipped.append(NotTransferred(shown, "special"))
            continue
        folded = fold_key(text, rules)
        if folded in seen:
            skipped.append(NotTransferred(shown, "case_collision"))
            if is_link:
                gone_links.add(text)
            continue
        seen[folded] = text
        ok.append(_Checked(rel, e, fp_key(rel)))
    # a link through a link left out is never created dangling: the whole chain is skipped (L3-F27)
    links = {os.fsdecode(c.rel): str(c.entry.get("target")) for c in ok if c.entry["type"] == "symlink"}
    chained = set(links_through_left_out(links, gone_links, key=lambda s: fold_key(s, rules)))
    if chained:
        out = {id(c) for c in ok if c.entry["type"] == "symlink" and fold_key(os.fsdecode(c.rel), rules) in chained}
        skipped.extend(NotTransferred(str(c.entry.get("path"))[:300], "symlink") for c in ok if id(c) in out)
        ok = [c for c in ok if id(c) not in out]
    return ok, skipped


def _perm(entry: dict) -> int:
    mode = entry.get("mode")
    value = int(mode, 8) if isinstance(mode, str) else int(mode or 0)
    return 0o755 if value & 0o111 else 0o644


def _rights_after(path: Path, entry: dict) -> tuple[int, int, int] | None:
    """Permissions, owner and group of the regular file ``path`` once ``entry`` has replaced it: its own, a pack carries
    nothing of them but whether the file can be executed. None when no regular file lies there (or the system has
    none)."""
    try:
        st = os.lstat(path)
    except OSError:
        return None
    if os.name == "nt" or not stat.S_ISREG(st.st_mode):
        return None
    return keep_mode(st.st_mode, executable=_perm(entry) == 0o755), st.st_uid, st.st_gid


def _write_file(
    store: BlockSource,
    entry: dict,
    path: Path,
    cancelled: Callable[[], bool],
    rights: tuple[int, int, int] | None = None,
) -> tuple[int, str]:
    """``rights``: ``_rights_after``; without them the permissions of the entry, as the umask has it."""
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0)
    fd = os.open(path, flags, 0o600)
    try:
        size, digest = write_object_to(store, entry["object"], fd, cancelled=cancelled, max_size=int(entry["size"]) + 1)
        if size != entry.get("size"):
            raise BlockCorrupt("file size does not match the manifest", path=str(entry.get("path"))[:200])
        if rights is not None:
            with contextlib.suppress(OSError):  # only root gives a file away
                os.fchown(fd, *rights[1:])
        os.fchmod(fd, _perm(entry) & ~_umask() if rights is None else rights[0])
    except BaseException:
        os.close(fd)
        with contextlib.suppress(OSError):
            os.unlink(path)
        raise
    os.close(fd)
    mtime = int(entry.get("mtime_ns") or 0)
    if mtime > 0:
        os.utime(path, ns=(mtime, mtime))
    return size, digest


def _fp_file(size: int, mtime_ns: int, digest: str) -> list:
    return ["file", size, mtime_ns, digest]


def prepare_fresh(
    store: BlockSource,
    manifest_id: str,
    partial: Path,
    rules: PlatformRules,
    cancelled: Callable[[], bool] = _never,
    *,
    dest: Path | None = None,
    max_files: int = 200_000,
    fallback: Path | None = None,
    claimed: bool = False,
    max_bytes: int = DEFAULT_MAX_BYTES,
    room: Callable[[int, Path, int, str], None] | None = None,
    record: Path | None = None,
) -> TreeApplyState:
    """Fresh mode PREPARE: build the tree in ``partial`` (created 0700; must not exist — ``claimed``: created empty
    and recorded by the caller). Something already at the path is never used or removed:
    ``ConflictError(kind=partial_exists)`` (L3-F08). Unsafe, colliding or unknown-type entries are skipped and
    reported in ``skipped``. The declared bytes of the files are checked against ``max_bytes`` and the free space
    first (``check_room``: ``PayloadTooLarge`` | ``InsufficientStorage``, H11; ``room`` the job-wide check). What is in
    the folder then is written down (``newfolder.lay``), in ``record`` when there is one."""
    entries = load_manifest(store, manifest_id, max_files=max_files)
    checked, skipped = _check_entries(entries, rules)
    partial = Path(partial)
    open_partial(partial, claimed=claimed, dest=dest)
    fp: dict[str, list] = {}
    dirs: list[_Checked] = []
    try:
        check_room(_file_bytes(checked), partial.parent, max_bytes=max_bytes, what="folder", room=room)
        for c in sorted((c for c in checked if c.entry["type"] == "dir"), key=lambda c: c.rel.count(b"/")):
            path = _join(partial, c.rel)
            _parents_real(partial, c.rel)
            try:
                os.mkdir(path, 0o777)
            except FileExistsError:
                if not stat.S_ISDIR(os.lstat(path).st_mode):
                    skipped.append(NotTransferred(c.entry.get("path", ""), "conflict"))
                    continue
            except FileNotFoundError:
                os.makedirs(path, 0o777, exist_ok=True)
            dirs.append(c)
        for c in (c for c in checked if c.entry["type"] == "file"):
            if cancelled():
                from .errors import Cancelled

                raise Cancelled("cancelled while writing files")
            path = _join(partial, c.rel)
            _parents_real(partial, c.rel)
            path.parent.mkdir(parents=True, exist_ok=True)
            size, digest = _write_file(store, c.entry, path, cancelled)
            fp[c.key] = _fp_file(size, os.lstat(path).st_mtime_ns, digest)
        for c in (c for c in checked if c.entry["type"] == "symlink"):
            path = _join(partial, c.rel)
            _parents_real(partial, c.rel)
            path.parent.mkdir(parents=True, exist_ok=True)
            try:
                os.symlink(c.entry["target"], path)
            except FileExistsError:
                skipped.append(NotTransferred(str(c.entry.get("path", ""))[:300], "conflict"))
                continue
            mtime = int(c.entry.get("mtime_ns") or 0)
            if mtime > 0:
                with contextlib.suppress(NotImplementedError, OSError):
                    os.utime(path, ns=(mtime, mtime), follow_symlinks=False)
            fp[c.key] = ["symlink", 0, 0, c.entry["target"]]
        for c in sorted(dirs, key=lambda c: -c.rel.count(b"/")):
            mtime = int(c.entry.get("mtime_ns") or 0)
            if mtime > 0:
                os.utime(_join(partial, c.rel), ns=(mtime, mtime))
        known = {_key_bytes(key): rec[3] for key, rec in fp.items() if rec[0] == "file"}
        laid = newfolder.keep(newfolder.lay(partial, known, cancelled=cancelled), record)
    except BaseException:
        shutil.rmtree(partial, ignore_errors=True)
        raise
    return TreeApplyState(
        dest=Path(dest) if dest is not None else partial,
        mode=DestMode.FRESH,
        partial=partial,
        staged=(),
        backups=(),
        removed=(),
        skipped=tuple(skipped),
        fingerprint={"v": FP_VERSION, "files": fp, "held": []},
        fallback=Path(fallback) if fallback is not None else None,
        warnings=tuple(refused_warnings(Path(dest) if dest is not None else partial, skipped)),
        laid=laid,
    )


def _walk_files(root: Path, passed: Collection[bytes] = ()) -> Iterator[tuple[bytes, os.stat_result]]:
    """Every file and link below ``root`` with its stat, on every platform with the file's identity (``_entry_stat``).
    ``passed``: names that are neither listed nor entered."""
    base = os.fsencode(root)
    stack = [b""]
    while stack:
        rel_dir = stack.pop()
        with os.scandir(os.path.join(base, rel_dir) if rel_dir else base) as it:
            for child in it:
                rel = os.path.join(rel_dir, child.name) if rel_dir else child.name
                if rel in passed:
                    continue
                st = _entry_stat(child, follow=False)
                if stat.S_ISDIR(st.st_mode):
                    stack.append(rel)
                else:
                    yield rel, st


_OR_HELD_BACK = ", or one that an older version of the plugin held back when it handed the folder over"


def is_own_staged(rel: bytes, tag: str) -> bool:
    """``.<name>.ctxh-<tag>`` (``_staged_name``): a file the tree update of the job with this tag stages beside its
    destination."""
    name = os.path.basename(rel)
    suffix = b".ctxh-" + tag.encode("ascii")
    return name.startswith(b".") and name.endswith(suffix) and len(name) > len(suffix) + 1


def held_keys(names: Mapping[bytes, str]) -> list[str]:
    """``held`` of a fingerprint: what lay in the folder when it was packed and was not sent (``names`` as
    ``gitops.LeftOut`` has them; the name of a folder stands for everything in it). What was gone by then is not in it:
    a file made there later is a new one."""
    return sorted(fp_key(rel) for rel, why in names.items() if why != "missing")


def held_back(fingerprint: Mapping | None) -> frozenset[bytes] | None:
    """The names ``held_keys`` recorded; None for a state that does not know them (0.1.10 and older)."""
    held = (fingerprint or {}).get("held")
    return frozenset(_key_bytes(key) for key in held) if isinstance(held, list) else None


def matches_fingerprint(
    root: Path,
    recorded: dict[str, list],
    *,
    held: Collection[bytes] | None = None,
    own_tag: str | None = None,
    own: list[bytes] | None = None,
    stamps: dict[tuple[int, int], tuple[int, int, int]] | None = None,
) -> tuple[bool, str]:
    """Does the directory still hold exactly what the plugin wrote (hash only on stat mismatch)? What was held back
    when it was packed (``held_back``) is no change, whatever became of it: the other machine never had it, and nothing
    that arrives takes its place (``_in_the_way``). With ``own_tag``, an unrecorded regular file or symlink this job's
    tree update staged (``is_own_staged``) is no change: it is listed in ``own``. ``stamps`` takes what was looked at,
    by identity (``_stamp``)."""
    seen: set[str] = set()
    for rel, st in _walk_files(root, held or ()):
        key = fp_key(rel)
        rec = recorded.get(key)
        own_kind = stat.S_ISREG(st.st_mode) or stat.S_ISLNK(st.st_mode)
        if rec is None and own_tag is not None and own_kind and is_own_staged(rel, own_tag):
            if own is not None:
                own.append(rel)
            continue
        if rec is None:
            return False, f"new file {key[:200]}" + ("" if held is not None else _OR_HELD_BACK)
        seen.add(key)
        if stamps is not None:
            stamps[(st.st_dev, st.st_ino)] = (st.st_size, st.st_mtime_ns, st.st_ino)
        if rec[0] == "symlink":
            if not stat.S_ISLNK(st.st_mode) or os.fsdecode(os.readlink(_join(root, rel))) != rec[3]:
                return False, f"changed link {key[:200]}"
            continue
        if not stat.S_ISREG(st.st_mode):
            return False, f"changed type {key[:200]}"
        if st.st_size == rec[1] and st.st_mtime_ns == rec[2]:
            continue
        if st.st_size != rec[1] or sha256_file(_join(root, rel)) != rec[3]:
            return False, f"changed file {key[:200]}"
    missing = set(recorded) - seen
    if missing:
        return False, f"missing file {sorted(missing)[0][:200]}"
    return True, ""


def touched_ns(root: Path, key: str) -> int:
    """When the file or link ``key`` (of a fingerprint) below ``root`` last changed in any way (ctime)."""
    path = _join(root, _key_bytes(key))
    if key.startswith("b64:") and not os.path.lexists(path):  # a name of its own that reads like an encoded one
        path = _join(root, key.encode("utf-8"))
    return os.lstat(path).st_ctime_ns


def _folders(root: Path, passed: Collection[bytes] = ()) -> Iterator[str]:
    """Every folder below ``root``, also an empty one (a fingerprint knows files and links only). ``passed``: folders
    that are not entered."""
    base = os.fsencode(root)
    stack = [b""]
    while stack:
        rel_dir = stack.pop()
        with os.scandir(os.path.join(base, rel_dir) if rel_dir else base) as it:
            found = [os.path.join(rel_dir, c.name) for c in it if c.is_dir(follow_symlinks=False)]
        stack.extend(rel for rel in found if rel not in passed)
        yield from (os.fsdecode(rel) for rel in found)


def _left_out_there(
    dest: Path,
    recorded: Mapping[str, list],
    lost: Sequence[str],
    checked: Sequence[_Checked],
    held: Collection[bytes],
    replaced: Collection[str] = (),
) -> set[str]:
    """The names of the files and links of ``dest`` that did not come back (``lost``, keys of ``recorded``) and that the
    other machine may have left out when it got the folder: by the name (``gitops.may_not_have_arrived``), or a link
    that leads through such a link (``links_through_left_out``: a chain is left out as a whole). Such links also among
    ``replaced``, names that came back with something else."""
    if not lost:
        return set()
    handed = {key: os.fsdecode(_key_bytes(key)) for key in recorded}
    names = {handed[key] for key in lost}
    came = {os.fsdecode(c.rel) for c in checked if c.entry["type"] != "dir"}
    doubtful = may_not_have_arrived(names, handed.values(), _folders(dest, held), came)
    links = {handed[key]: str(rec[3]) for key, rec in recorded.items() if rec[0] == "symlink"}
    chained = set(links_through_left_out(links, doubtful & links.keys(), key=lambda s: fold_key(s, _NO_CASE)))
    return doubtful | {name for name in names.union(replaced) if fold_key(name, _NO_CASE) in chained}


def _identity(path: Path) -> tuple[int, int] | None:
    """What the file system knows ``path`` by; None when it does not say."""
    try:
        st = os.lstat(path)
    except OSError:
        return None
    return st.st_dev, st.st_ino


def _in_the_way(
    dest: Path, checked: Sequence[_Checked], held: Collection[bytes], recorded: Mapping[str, list], rules: PlatformRules
) -> tuple[bytes | None, list[bytes]]:
    """The entry held back here (``held_back``) whose place something that arrives would take, or into which it would
    go; and all of them that lie here. The other machine never saw such an entry, so nothing it sends replaces it or
    adds to it.

    Two names are one place when ``rules`` say so (upper and lower case, Unicode form) or the file system does: a disk
    without upper and lower case is not always known as one. Not looked at here, because nothing is replaced: a folder
    that arrives in the very place of an entry (one that could not be read here was sent as an empty one; where no
    folder lies it is a conflict of its own), and a file or link in the place of a folder with such an entry in it."""
    here: list[bytes] = []
    by_name: dict[str, bytes] = {}
    by_identity: dict[tuple[int, int] | None, bytes] = {}
    for rel in sorted(held):
        try:
            st = os.lstat(_join(dest, rel))
        except (FileNotFoundError, NotADirectoryError):
            continue  # gone here: the place is free
        except OSError:
            pass  # there, as far as anybody can tell
        else:
            by_identity[(st.st_dev, st.st_ino)] = rel
        here.append(rel)
        by_name[fold_key(os.fsdecode(rel), rules)] = rel
    known: dict[bytes, bytes | None] = {}

    def at(rel: bytes) -> bytes | None:
        """The held-back entry that ``rel`` is or lies in."""
        found, end = None, 0
        while end >= 0:
            end = rel.find(b"/", end + 1)
            part = rel if end < 0 else rel[:end]
            if part not in known:
                if found is None and fp_key(part) not in recorded:  # a recorded name is the file the plugin knows
                    found = by_name.get(fold_key(os.fsdecode(part), rules)) or by_identity.get(
                        _identity(_join(dest, part))
                    )
                known[part] = found
            found = known[part]
        return found

    for c in checked if here else ():
        name = at(c.rel)
        if name is not None and (c.entry["type"] != "dir" or at(c.rel.rpartition(b"/")[0]) is not None):
            return name, here
    return None, here


def _make_folder(path: Path, created: list[Path]) -> None:
    """Make ``path`` and the folders above it that are missing (a manifest may leave them out, or one of two names that
    are one folder here was refused); all of them go into ``created``."""
    missing = [path]
    while not missing[-1].parent.exists():
        missing.append(missing[-1].parent)
    for folder in reversed(missing):
        os.mkdir(folder, 0o777)
        created.append(folder)


def _staged_name(final: Path, tag: str) -> Path:
    return final.parent / f".{final.name}.ctxh-{tag}"


def _waiting_name(final: Path, tag: str) -> Path:
    """Not one that ``is_own_staged`` knows: the file that waits there is the one of this machine."""
    return final.parent / f".{final.name}.ctxh-{tag}.held"


def _slot_names(rels: Sequence[bytes], group: Mapping[bytes, companions.Group]) -> dict[bytes, str]:
    """A name in the backup folder for each of ``rels``. The files of one database get names that belong together too
    (``b0000001`` and ``b0000001-wal``, a LevelDB a folder): whoever opens the first one finds the others."""
    number: dict[companions.Group, int] = {}
    names: dict[bytes, str] = {}
    taken: set[str] = set()
    for rel in rels:
        one = group[rel]
        base = f"b{number.setdefault(one, len(number) + 1):07d}"
        end = os.fsdecode(companions.ending(rel))
        name = f"{base}/{os.path.basename(os.fsdecode(rel))}" if not one[1] else base + end
        if name in taken:  # two names that differ in upper and lower case only
            name = f"b{len(rels) + len(names) + 1:07d}{end}"
        names[rel] = name
        taken.add(name)
    return names


def prepare_update(
    store: BlockSource,
    manifest_id: str,
    dest: Path,
    fingerprint: dict,
    rules: PlatformRules,
    staging: Path,
    cancelled: Callable[[], bool] = _never,
    *,
    tag: str = "000000",
    max_files: int = 200_000,
    max_bytes: int = DEFAULT_MAX_BYTES,
    room: Callable[[int, Path, int, str], None] | None = None,
    left: LeftOut | None = None,
) -> TreeApplyState:
    """Update mode PREPARE (DESIGN §9.6): allowed only when ``dest`` still equals ``fingerprint`` (the plugin's
    last write there, or the out-state recorded at retire for the return trip); any foreign change ⇒
    ``ConflictError(kind=foreign)``. What was held back when the folder was packed (``held_back``) is no change, and
    something that arrives in its place, or in it, is a ``ConflictError`` too (``_in_the_way``): only a file of
    ``fingerprint`` is ever replaced or removed. Changed and new files are staged beside their destination
    (``.<name>.ctxh-<tag>``); replaced and removed files get backup slots under ``staging``.

    A recorded file the tree does not hold is removed only when the sender deleted it: ``left`` (``gitops.read_left``)
    says all it still has and does not name it, and the name is one every machine takes (else it may never have arrived
    there: ``gitops.may_not_have_arrived``). Otherwise — also without ``left`` — the file stays as it is, belongs
    to the new fingerprint and is named in ``warnings``. A folder where the tree has a file or link is not replaced
    either (``ConflictError``): what is in it would go with it.

    Repeatable (L3-F08 class): files staged by an earlier PREPARE with the same ``tag`` whose process died are no
    foreign change — they are staged again or removed (``tag`` is the job's). The tree's declared bytes are checked
    against ``max_bytes`` and the files to stage against the free space before anything is written (H11; ``room``
    the job-wide check)."""
    dest = Path(dest)
    recorded = dict((fingerprint or {}).get("files") or {})
    held = held_back(fingerprint)
    leftover: list[bytes] = []
    stamps: dict[tuple[int, int], tuple[int, int, int]] = {}
    same, why = matches_fingerprint(dest, recorded, held=held, own_tag=tag, own=leftover, stamps=stamps)
    if not same:
        raise ConflictError(
            f"the folder at the destination changed since the plugin last wrote it ({why})", kind="foreign", detail=why
        )

    def looked_at(path: Path) -> tuple[int, int, int]:
        """What ``path`` was when it was compared with ``fingerprint``, and still is."""
        st = os.lstat(path)
        stamp = stamps.get((st.st_dev, st.st_ino))
        if stamp is None:
            raise _appeared(path)
        if stamp != (st.st_size, st.st_mtime_ns, st.st_ino):
            raise _changed(path)
        return stamp

    entries = load_manifest(store, manifest_id, max_files=max_files)
    checked, skipped = _check_entries(entries, rules)
    taken, stay = _in_the_way(dest, checked, held or (), recorded, rules)
    if taken is not None:
        raise ConflictError(
            f"{_quoted(taken)} was held back here when the folder was handed over, and the other machine sends "
            "something that has its place or belongs into it",
            kind="foreign",
        )
    new_fp: dict[str, list] = {}
    todo: list[_Checked] = []
    for c in checked:  # read-only: what must be staged
        final = _join(dest, c.rel)
        try:
            _parents_real(dest, c.rel)
        except PolicyDenied as exc:  # what lies here is what the plugin knows (checked above): no attack
            raise ConflictError(
                f"a file at the destination is where the handover needs a folder ({_quoted(c.rel)})", kind="foreign"
            ) from exc
        if c.entry["type"] == "dir":
            continue
        rec = recorded.get(c.key)
        if c.entry["type"] == "file":
            m: ObjectManifest = object_manifest(store, c.entry["object"])
            if rec and rec[0] == "file" and rec[3] == m.sha256 and _perm_of(final) == _perm(c.entry):
                new_fp[c.key] = rec
                continue
        elif rec and rec[0] == "symlink" and rec[3] == c.entry.get("target"):
            new_fp[c.key] = rec
            continue
        if final.is_dir() and not final.is_symlink():
            raise ConflictError(
                f"a folder at the destination is where the handover needs a file ({_quoted(c.rel)})", kind="foreign"
            )
        todo.append(c)
    left = left or LeftOut({}, False)
    refused = {n.path for n in skipped}  # sent, but not accepted here: no deletion either
    arrives = {fold_key(os.fsdecode(c.rel), rules) for c in checked}
    gone: list[bytes] = []
    kept: list[tuple[str, str | None]] = []
    lost = sorted(set(recorded) - {c.key for c in checked if c.entry["type"] != "dir"})
    newer = [c.rel for c in todo if c.key in recorded]
    came_anew = {os.fsdecode(rel) for rel in newer}
    doubtful = _left_out_there(dest, recorded, lost, checked, held or (), came_anew)
    absent: set[str] = set()
    for key in lost:
        rel = _key_bytes(key)
        if fold_key(os.fsdecode(rel), rules) in arrives:
            continue  # one file here, its name comes back in other letters: replaced below
        shown = _name_fields(rel)[0]
        why = "refused" if shown[:300] in refused else left.why(rel)
        if why is None:
            absent.add(os.fsdecode(rel))
        if why is None and os.fsdecode(rel) in doubtful:
            why = "name"
        if why is None and left.complete:
            gone.append(rel)
        else:
            new_fp[key] = recorded[key]
            kept.append((shown, why))
    never_there = in_place_of(came_anew, absent) | (came_anew & doubtful)
    if never_there:
        raise ConflictError(
            "names that differ only in upper and lower case came back changed; the other machine may have had one file "
            f"for both ({_quoted(os.fsencode(min(never_there)))})",
            kind="foreign",
        )
    companions.refuse_unfinished(newer, left.names, dest, kind="foreign")
    replaced = {c.rel for c in todo} | set(gone)
    pairs = [(some[0], p) for some, near in companions.beside(dest, sorted(replaced)) for p in near]
    came = [c.rel for c in checked if c.entry["type"] != "dir"] if pairs else []
    settled = {fold_key(os.fsdecode(rel), rules) for rel in (*came, *gone)}
    partners: list[tuple[Path, int, int, int]] = []
    for rel, partner in pairs:
        # held back, kept or refused here, or new
        if companions.in_use(partner) or fold_key(os.fsdecode(partner), rules) not in settled:
            raise companions.refusal(rel, partner, dest, kind="foreign")
        if partner not in replaced:  # as the other machine has it, and it has to be that at commit too
            partners.append((_join(dest, partner), *looked_at(_join(dest, partner))))
    for rel in companions.at_work(dest, replaced):
        raise companions.refusal(rel, rel, dest, kind="foreign")
    check_room(_file_bytes(checked), dest, max_bytes=max_bytes, write_bytes=_file_bytes(todo), what="folder", room=room)
    staging = Path(staging)
    staging.mkdir(parents=True, exist_ok=True, mode=0o700)
    staged: list[tuple[Path, Path]] = []
    staged_meta: list[tuple[int, int, int, str]] = []
    made: list[int] = []
    backups: list[tuple[Path, Path]] = []
    removed: list[Path] = []
    expect: list[tuple[Path, int, int, int]] = []
    contents: list[str] = []
    created: list[Path] = []
    own_staged = {_join(dest, rel) for rel in leftover}
    group = companions.groups(dest, {*replaced, *(partner for _, partner in pairs)})
    slots = _slot_names(sorted(rel for rel in group if os.path.lexists(_join(dest, rel))), group)
    held = {final: (_waiting_name(final, tag), staging / slots[_rel_in(dest, final)]) for final, *_ in partners}

    def goes(rel: bytes) -> None:
        """``rel`` is replaced or removed at commit: only as it was when it was compared with ``fingerprint``."""
        final = _join(dest, rel)
        stamp = looked_at(final)
        slot = staging / slots[rel]
        slot.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        backups.append((final, slot))
        expect.append((final, *stamp))
        contents.append((recorded.get(fp_key(rel)) or ("", 0, 0, ""))[3])

    try:
        for c in sorted((c for c in checked if c.entry["type"] == "dir"), key=lambda c: c.rel.count(b"/")):
            path = _join(dest, c.rel)
            _parents_real(dest, c.rel)
            if not os.path.lexists(path):
                _make_folder(path, created)
            elif not stat.S_ISDIR(os.lstat(path).st_mode):
                raise ConflictError(
                    f"a file at the destination is where the handover needs a folder ({_quoted(c.rel)})", kind="foreign"
                )
        for c in todo:
            final = _join(dest, c.rel)
            _parents_real(dest, c.rel)
            if not final.parent.exists():
                _make_folder(final.parent, created)
            temp = _staged_name(final, tag)
            if os.path.lexists(temp):
                if temp not in own_staged:
                    raise _appeared(temp)
                os.unlink(temp)
            if c.entry["type"] == "file":
                size, digest = _write_file(store, c.entry, temp, cancelled, _rights_after(final, c.entry))
                st_t = os.lstat(temp)
                new_fp[c.key] = _fp_file(size, st_t.st_mtime_ns, digest)
                staged_meta.append((st_t.st_ino, size, st_t.st_mtime_ns, digest))
            else:
                os.symlink(c.entry["target"], temp)
                new_fp[c.key] = ["symlink", 0, 0, c.entry["target"]]
                st_t = os.lstat(temp)
                staged_meta.append((st_t.st_ino, st_t.st_size, st_t.st_mtime_ns, c.entry["target"]))
            made.append(companions.made(temp))
            staged.append((temp, final))
            if os.path.lexists(final):
                goes(c.rel)
        for rel in gone:
            final = _join(dest, rel)
            if os.path.lexists(final):
                goes(rel)
                removed.append(final)
    except BaseException:
        for temp, _ in staged:
            with contextlib.suppress(OSError):
                os.unlink(temp)
        for d in reversed(created):
            with contextlib.suppress(OSError):
                d.rmdir()
        raise
    restaged = {temp for temp, _ in staged}
    for rel in leftover:  # staged by an earlier run of this job and not staged again
        if _join(dest, rel) not in restaged:
            with contextlib.suppress(FileNotFoundError):
                os.unlink(_join(dest, rel))
    return TreeApplyState(
        dest=dest,
        mode=DestMode.UPDATE,
        partial=None,
        staged=tuple(staged),
        backups=tuple(backups),
        removed=tuple(removed),
        skipped=tuple(skipped),
        fingerprint={"v": FP_VERSION, "files": new_fp, "held": [fp_key(rel) for rel in stay]},
        expect=tuple(expect),
        created_dirs=tuple(created),
        staged_meta=tuple(staged_meta),
        partners=tuple(partners),
        held=tuple((final, *names) for final, names in held.items()),
        record=staging.with_name(f".{staging.name}.begun"),
        folder=os.lstat(dest).st_ino,
        contents=tuple(contents),
        made=tuple(made),
        warnings=(*refused_warnings(dest, skipped), *kept_warnings(dest, kept)),
    )


def _perm_of(path: Path) -> int:
    try:
        st = os.lstat(path)
    except OSError:
        return -1
    return 0o755 if st.st_mode & 0o111 else 0o644


def _key_bytes(key: str) -> bytes:
    """Inverse of ``fp_key``. A name that itself begins with ``b64:`` is its own key: only what ``fp_key`` would have
    written for the bytes behind it was encoded."""
    if key.startswith("b64:"):
        with contextlib.suppress(ValueError):
            rel = base64.b64decode(key[4:], validate=True)
            if fp_key(rel) == key:
                return rel
    return key.encode("utf-8")


def _stamp(path: Path) -> tuple[int, int, int]:
    st = os.lstat(path)
    return st.st_size, st.st_mtime_ns, st.st_ino


def _move(src: Path, dst: Path, expected: tuple[int, int, int] | None = None) -> None:
    """``os.replace`` across filesystems too. The copy goes to ``<dst>.part`` and is renamed into place before
    ``src`` is removed, so ``dst`` existing always means a complete copy (crash resumption, contract X11).
    ``expected`` (``_stamp``): what ``src`` is; a file written to until it was moved ⇒ ``ConflictError``."""
    try:
        os.replace(src, dst)
        if expected is not None and _stamp(dst)[:2] != expected[:2]:  # a rename keeps the inode, not every system does
            raise _changed(src)
    except OSError as exc:
        if exc.errno != errno.EXDEV:
            raise
        part = Path(str(dst) + ".part")
        with contextlib.suppress(FileNotFoundError):
            os.unlink(part)
        if os.path.islink(src):
            os.symlink(os.readlink(src), part)
        else:
            shutil.copy2(src, part, follow_symlinks=False)
        if expected is not None and _stamp(src) != expected:
            os.unlink(part)
            raise _changed(src) from None
        os.replace(part, dst)
        os.unlink(src)


_NO_HARDLINK = frozenset(
    e for e in (errno.EPERM, errno.EMLINK, errno.ENOTSUP, getattr(errno, "EOPNOTSUPP", None), errno.ENOSYS) if e
)
_Meta = tuple[int, int, int, str, int]
"""What a file of this step is: its inode, size and time, what it holds (sha256, or where a link leads), and when it was
made (``companions.made``; 0: not known)."""


def _same_file(a: Path, b: Path) -> bool:
    try:
        sa, sb = os.lstat(a), os.lstat(b)
    except OSError:
        return False
    return (sa.st_dev, sa.st_ino) == (sb.st_dev, sb.st_ino)


def _appeared(final: Path) -> ConflictError:
    return ConflictError(
        "a file appeared at the destination while the handover was in progress", kind="foreign", path=str(final)[:300]
    )


def _changed(final: Path) -> ConflictError:
    return ConflictError(
        "a file at the destination changed while the handover was in progress", kind="foreign", path=str(final)[:300]
    )


def _swap_in(temp: Path, final: Path) -> None:
    """Put the staged ``temp`` at ``final`` only while nothing is there (H10): a hard link (fails on an existing
    name), then the staged name goes; a file system without hard links gets a look and a rename. (Not an empty file
    that keeps the place for it: a step that dies there leaves it, and what a program writes to it between the two calls
    is lost with one too. Only a program that insists on a new file, ``O_EXCL``, was told so by one, and is not now.)
    Something at ``final`` ⇒ ``ConflictError(kind=foreign)`` — unless it is the staged file itself, linked
    by a run of this step that died before removing the staged name (contract X11)."""
    try:
        os.link(temp, final, follow_symlinks=False)
    except FileExistsError:
        if not _same_file(temp, final):
            raise _appeared(final) from None
    except (NotImplementedError, OSError) as exc:
        if isinstance(exc, OSError) and exc.errno not in _NO_HARDLINK:
            raise
        if os.path.lexists(final):
            raise _appeared(final) from None
        os.rename(temp, final)
        return
    os.unlink(temp)


def _copy_of(final: Path, meta: _Meta) -> bool | None:
    """Is ``final`` a copy this step made of the file ``meta``, and as it made it? Where no file can have a second name
    a log gets to its place as one (``exchange``), and from another disk every file does: it has an inode of its own,
    but the size, the time and what is in it are those of the file. What somebody has written to, or made anew, differs
    in one of the three; an empty file only in its time, so that one has to be the same whatever is in it. None: it
    looks like one, and cannot be read (``_holds``)."""
    now = companions.stamp(final)
    return now is not None and now[:2] == meta[1:3] and _holds(final, meta[3])


def _holds(final: Path, what: str) -> bool | None:
    """Is ``what`` in it, or where the link leads (``_Meta``)? None: it cannot be read, so nothing shows it."""
    try:
        if final.is_symlink():
            return os.readlink(final) == what
        return final.is_file() and sha256_file(final) == what
    except OSError:
        return None


def _itself(path: Path, meta: _Meta) -> bool:
    """Is it the file ``meta`` itself, whatever its name is, and whatever a program has written to it? Its inode alone
    does not say it: the next file gets that of one that is gone. Where nobody knows when they were made, two files that
    hold the same cannot be told apart."""
    now = companions.stamp(path)
    return now is not None and now[2] == meta[0] and (not meta[4] or companions.made(path) in (0, meta[4]))


def _ours(path: Path, meta: _Meta | None, *, copy: bool = False) -> bool | None:
    """Is it the file of this step (``_itself``), and is in it, or does the link lead to, what the step has put there? A
    state without ``staged_meta`` (older snapshot) cannot tell and answers True. ``copy``: the caller knows where the
    file came from, and only asks whether somebody has written to it: its size and its time say that too, where it was
    read already (``_still``) or nothing is taken away. None: it is the file, and cannot be read (``_holds``)."""
    if meta is None:
        return True
    now = companions.stamp(path)
    if now is None or not (copy or _itself(path, meta)):
        return False
    if copy and now[:2] == meta[1:3] and not path.is_symlink():
        return path.is_file()
    return _still(path, meta)


def _still(path: Path, meta: _Meta | None) -> bool | None:
    """Whatever file it is: is in it, or does the link lead to, what the step has put there? True and None as ``_ours``
    has them."""
    now = companions.stamp(path)
    return meta is None or (now is not None and now[0] == meta[1] and _holds(path, meta[3]))


def _metas(state: TreeApplyState) -> dict[Path, _Meta]:
    """What is known of the staged files, by their places."""
    made = state.made or (0,) * len(state.staged_meta)
    rows = zip(state.staged, state.staged_meta, made, strict=False)
    return {final: (*meta, since) for (_, final), meta, since in rows}


def _ended(state: TreeApplyState) -> Path | None:
    """What says that the staged files were dropped (``discard``). It goes with the staging folder."""
    return state.record.with_suffix(".ended") if state.record is not None else None


def _dropped(state: TreeApplyState) -> bool:
    ended = _ended(state)
    return ended is not None and ended.exists()


def _beside_database(state: TreeApplyState, metas: Mapping[Path, _Meta]) -> dict[Path, bool]:
    """The logs of this step beside which their database lies. True: it is the one of the step, the file that arrived
    with them or the one from here that made way for them (``held``). False: it holds the same, or cannot be read, and
    somebody else has put it there. Not the logs beside which none lies, or another one (``_opened``)."""
    stay = {final: (size, mtime, ino) for final, size, mtime, ino in state.partners}
    known = {final: meta for final, meta in _from_here(state).items() if final in stay} | metas
    group = _groups(state, known)
    found: dict[companions.Group, set[bool | None]] = {}
    for final, one in group.items():
        if companions.order(_rel(state, final)) and (now := companions.stamp(final)) is not None:
            its = _itself(final, metas[final]) if final in metas else now == stay[final]
            found.setdefault(one, set()).add(its or (None if _copy_of(final, known[final]) is False else False))
    whose = {one: False not in some for one, some in found.items() if some == {True} or False in some}
    return {f: whose[one] for f, one in group.items() if one in whose and not companions.order(_rel(state, f))}


def _put_there(state: TreeApplyState, final: Path, temp: Path, new: _Meta | None, beside: Mapping[Path, bool]) -> bool:
    """Is what lies at ``final`` there because of this step? Something has to show it, and that it holds the same as the
    file that was staged as ``temp`` does not: the same files brought here in another way are not the step's. A file
    keeps its inode on its way (``_swap_in``, ``exchange.place``): it has both names, or it is that file (``_itself``)
    and has lost the staged name, and not because that was dropped. Only a log gets there as a copy (``exchange.put``):
    while its database has not followed the staged name is there too, and its place is on record (``exchange.claim``);
    then its database shows it (``beside``: ``_beside_database``). And it never goes from beside a database like its own
    that somebody else has put there: that one needs it, wherever it came from."""
    rel = _rel(state, final)
    log, named = not companions.order(rel), os.path.lexists(temp)
    if log and not beside.get(final, True):
        return False
    if named and _identity(temp) == _identity(final):
        return True
    if named:
        known = state.record is None or rel in _claimed(state)
        return log and known and exchange.same(temp, final)
    if _dropped(state):
        return False
    return new is None or _itself(final, new) or (final in beside and bool(_copy_of(final, new)))


def _from_here(state: TreeApplyState) -> dict[Path, _Meta]:
    """What lay here before the step and is replaced or removed, or moves with that (``held``)."""
    files = (state.fingerprint or {}).get("files") or {}
    known = {
        final: (ino, size, mtime, what, 0)
        for (final, size, mtime, ino), what in zip(state.expect, state.contents, strict=False)
    }
    for final, size, mtime, ino in state.partners:
        known[final] = ino, size, mtime, (files.get(fp_key(_rel(state, final))) or ("", 0, 0, ""))[3], 0
    return known


def _as_before(final: Path, slot: Path) -> bool:
    """Is it the file from before that lies at its place, or a copy of it, also in what a stamp does not say?"""
    return exchange.same(final, slot) and os.lstat(final).st_mode == os.lstat(slot).st_mode


def _opened(state: TreeApplyState, finals: Iterable[Path], arrived: Collection[Path] | None = None) -> dict[Path, Path]:
    """Those of ``finals`` with a partner beside them that PREPARE did not see like that and this step did not put
    there: a program has written to that database since. ``arrived``: it is the undo that asks, and those of the staged
    files that are the step's at their places. No other one is, whatever is in it, and the undo also looks into a log
    that has the size, the time and the inode it should have: the staged file can be gone, and its inode is free."""
    known = {(size, mtime, ino) for _, size, mtime, ino in (*state.expect, *state.partners)}
    came, here = _metas(state), _from_here(state)
    known |= {(size, mtime, ino) for ino, size, mtime, _ in state.staged_meta}
    if arrived is not None:
        logs = (
            meta for some in (came, here) for final, meta in some.items() if not companions.order(_rel(state, final))
        )
        known -= {(size, mtime, ino) for ino, size, mtime, what, _ in logs if what}

    def ours(partner: bytes) -> bool:
        final = _join(state.dest, partner)
        some = (here, came) if arrived is None or final in arrived else (here,)
        return any(final in known and bool(_copy_of(final, known[final])) for known in some)

    found = companions.strangers(state.dest, (_rel(state, final) for final in finals), known, _away(state), ours)
    return {_join(state.dest, rel): _join(state.dest, partner) for rel, partner in found.items()}


def _rel_in(dest: Path, final: Path) -> bytes:
    """Inverse of ``_join(dest, …)``"""
    return os.fsencode(final)[len(os.path.join(os.fsencode(dest), b"")) :]


def _rel(state: TreeApplyState, final: Path) -> bytes:
    return _rel_in(state.dest, final)


def _finals(state: TreeApplyState) -> set[Path]:
    return {final for _, final in state.staged} | {final for final, _ in state.backups}


def _held(state: TreeApplyState) -> dict[Path, Path]:
    return {final: parked if os.path.lexists(parked) else waits for final, waits, parked in state.held}


def _slots(state: TreeApplyState) -> dict[Path, Path]:
    return {**dict(state.backups), **_held(state)}


def _away(state: TreeApplyState) -> dict[bytes, Path]:
    return {_rel(state, final): slot for final, slot in _slots(state).items() if os.path.lexists(slot)}


def _groups(state: TreeApplyState, finals: Iterable[Path]) -> dict[Path, companions.Group]:
    rels = {_rel(state, final): final for final in finals}
    comes = {_rel(state, final): temp for temp, final in state.staged if os.path.lexists(temp)}
    return {rels[rel]: group for rel, group in companions.groups(state.dest, rels, comes | _away(state)).items()}


def _part(state: TreeApplyState, final: Path, slot: Path, was: companions.Stamp | None = None) -> exchange.Part:
    return exchange.Part(_rel(state, final), os.fsencode(final), os.fsencode(slot), was)


def _claimed(state: TreeApplyState) -> Collection[bytes]:
    """``exchange.claimed`` of the step. When that is damaged, nobody goes on: the message says too where all lies that
    is from before."""
    try:
        return exchange.claimed(os.fsencode(state.record)) or () if state.record is not None else ()
    except ConflictError as exc:
        whole = _whole(_in_backup(state))
        told = "; ".join([exc.message, *([_from_before(whole)] if whole else [])])
        raise ConflictError(told, details=exc.details) from exc


def _tidy(state: TreeApplyState) -> list[Path]:
    """``exchange.tidy``, before anybody looks at the slots. Not where nothing of ``dest`` can lie (``_taken``). Returns
    what is left, under names that no slot has."""
    taken = _taken(state)
    names = [*state.backups, *((final, temp) for temp, final in state.staged)]
    names += [(final, name) for final, *both in state.held for name in both]
    mine = None if state.record is None else _claimed(state)
    left = exchange.tidy((_part(state, final, slot) for final, slot in names if final not in taken), mine)
    return [Path(os.fsdecode(name)) for name in left]


def _claim(state: TreeApplyState, finals: Iterable[Path], left: Collection[Path] | None = None) -> None:
    """Nothing moves while a file has a name the step itself needs beside one of ``finals`` (``exchange.claim``).
    ``left``: it is the undo that asks, and those ``_tidy`` could not place are named at its end."""
    arrives = [_rel(state, final) for _, final in state.staged] if left is None else []
    record, root = os.fsencode(state.record) if state.record is not None else None, os.fsencode(state.dest)
    name = exchange.claim(record, root, {_rel(state, final) for final in finals}, arrives)
    if name is None or Path(os.fsdecode(name)) in (left or ()):
        return
    told = [exchange.in_the_way(name, root, arrives)]
    if left is not None:
        whole = _whole(_in_backup(state))
        told += [text for text in (_from_before(whole) if whole else None, left_elsewhere(state)) if text]
    raise ConflictError(
        "; ".join(told),
        kind="foreign",
        path=os.fsdecode(name)[:300],
        **({} if left is None else {"needs_attention": True}),
    )


def _release(state: TreeApplyState) -> list[Path]:
    """The moves of this run are done (``exchange.release``): what is there still under one of its names."""
    if state.record is None:
        return []
    left = exchange.release(os.fsencode(state.record), os.fsencode(state.dest))
    if not exchange.claimed(os.fsencode(state.record)):
        state.record.unlink(missing_ok=True)
    return [Path(os.fsdecode(name)) for name in left]


def left_elsewhere(state: TreeApplyState) -> str | None:
    """What the user has to know when the step has ended (``exchange.elsewhere``)."""
    if state.record is None:
        return None
    return exchange.elsewhere(os.fsencode(state.record), os.fsencode(state.dest))


def _meant(name: Path) -> Path:
    return Path(os.fsdecode(exchange.meant(os.fsencode(name))))


def _second(name: Path) -> int:
    """0, or for a file of the project that has the name of a second one itself more than for the file it would stand
    for: that one needs the name while it moves."""
    return len(name.name) - len(_meant(name).name)


def _databases(state: TreeApplyState) -> list[list[Path]]:
    """The files of this step that make up a database, those of each one together. Every other file is on its own."""
    slots = _slots(state)
    staged = {final: temp for temp, final in state.staged}
    sets: dict[companions.Group, list[Path]] = {}
    for final, one in _groups(state, slots.keys() | staged.keys()).items():
        sets.setdefault(one, []).append(final)
    return [
        sorted(finals)
        for finals in sets.values()
        if len(finals) > 1
        or companions.ending(_rel(state, finals[0]))
        or any(companions.is_database(p) for p in (finals[0], slots.get(finals[0]), staged.get(finals[0])) if p)
    ]


def _still_open(state: TreeApplyState) -> set[Path]:
    """The files whose version from before a program has open after they went to their backups."""
    return {final for final, backup in state.backups if companions.still_open(backup)}


def _of_before(state: TreeApplyState, opened: Mapping[Path, Path], still: Collection[Path] = ()) -> dict[Path, Path]:
    """The files of this step whose version from before a program is at work with, and the partner that shows it (the
    file itself when none does). A log that a program began (``opened``) belongs to the version that lay at the place
    when it was opened. That is the one from before as long as nothing has taken its place: the step looks when the old
    files are gone and the new ones are not there yet. Later it is the new one, except when a program had the old one
    open by then (``still``: ``_still_open``) and none has the new one open: SQLite looks for the log by its name only
    when it reads for the first time. And a program that writes to the old one, or holds a lock on it to write, is at
    work with it in any case."""
    originals = {final: (size, mtime, ino) for final, size, mtime, ino in state.expect}
    used: dict[Path, Path] = {}
    group = _groups(state, {*_finals(state), *(partner for partner, *_ in state.partners)})
    slots = _slots(state)
    first = {f for f in group.keys() & slots.keys() if companions.order(_rel(state, f))}
    away = {group[f] for f in first if os.path.lexists(slots[f])}
    here = {group[f] for f in first} - away  # never left its place: whoever works with it works with what lies there
    for final, backup in state.backups:
        now, was = companions.stamp(backup), originals.get(final)
        if now is not None and was is not None and group[final] not in here:
            written = now[2] == was[2] and now[:2] != was[:2]  # a copy on another file system is a file of its own
            late = final in opened and final in still and not companions.locked(final, reading=True)
            if written or late or companions.locked(backup):
                used[final] = opened.get(final, final)
    if not opened:
        return used
    # not a log on its own
    there = {one for path, one in group.items() if companions.order(_rel(state, path)) and os.path.lexists(path)}
    return used | {f: partner for f, partner in opened.items() if group[f] not in there}


def _no_folder(dest: Path, final: Path) -> Path | None:
    """What has the place of ``dest`` or of a folder between it and ``final``: a file, or a link wherever it leads. No
    link was there at PREPARE (``_parents_real``) and no step puts one there: what is behind it is not in ``dest``."""
    for folder in reversed(final.parents[: len(final.parts) - len(dest.parts)]):
        try:
            st = os.lstat(folder)
        except OSError:
            return None  # gone
        if not stat.S_ISDIR(st.st_mode):
            return folder
    return None


def _taken(state: TreeApplyState) -> dict[Path, Path]:
    """The files of this step at whose place none of ``dest`` can lie, and what is in the way (``_no_folder``)."""
    finals = _finals(state) | _slots(state).keys()
    return {final: at for final in finals if (at := _no_folder(state.dest, final)) is not None}


def _in_backup(state: TreeApplyState) -> list[Path]:
    """What a run of this step has moved to the backups, or was about to."""
    found: list[Path] = []
    for folder in sorted({slot.parent for slot in (*dict(state.backups).values(), *(at for *_, at in state.held))}):
        with contextlib.suppress(FileNotFoundError):
            found += (path for path in sorted(folder.iterdir()) if path.is_symlink() or not path.is_dir())
    return found


def _whole(files: Iterable[Path]) -> list[Path]:
    """Those that can be the file from before: no mark, and no copy that was not finished."""
    return [path for path in files if not exchange.never_whole(os.fsencode(path))]


def _refuse_moved(state: TreeApplyState) -> None:
    """The folder itself is gone, or another one has its name. Somebody has moved it, and nothing of this step belongs
    where it was."""
    there = companions.there(state.dest)  # (``PermissionError`` when a folder above it may not be entered)
    if there and not _another_folder(state):
        return
    whole = _whole(_in_backup(state))
    told = f"{state.dest} is gone (if it was moved or renamed, move it back, then try again)"
    if there:
        told = (
            f"{state.dest} is another folder than the one the handover worked in, and has nothing of it (if that one "
            "was moved or renamed, move this one away and that one back, then try again)"
        )
    raise ConflictError(
        f"{told}, and {_from_before(whole)}" if whole else told,
        kind="foreign",
        path=str(state.dest)[:300],
        **({"needs_attention": True} if _begun(state) else {}),
    )


def _begun(state: TreeApplyState) -> bool:
    """Has a run of this step moved something, or was it about to?"""
    return bool(_in_backup(state)) or (state.record is not None and state.record.exists())


def _another_folder(state: TreeApplyState) -> bool:
    """Is ``dest`` another folder than at PREPARE? One that was copied back is not: something of this step is in it, a
    staged file, one that has arrived, or one from before that has not left (by what they hold: a copy has an inode of
    its own). Of a step with nothing like that, or prepared by a version that did not note the folder, nobody can
    say."""
    with contextlib.suppress(OSError):
        st = os.lstat(state.dest)
        if not state.folder or st.st_ino == state.folder or not stat.S_ISDIR(st.st_mode):
            return False
    slots, metas = _slots(state), _metas(state)
    was = {final: at for final, *at in (*state.expect, *state.partners)}
    stay = [final for final in was if final not in slots or not os.path.lexists(slots[final])]
    if any(os.path.lexists(temp) or _ours(final, metas.get(final), copy=True) for temp, final in state.staged):
        return False
    if any((companions.stamp(final) or ())[:2] == tuple(was[final][:2]) for final in stay):
        return False
    return bool(state.staged or stay)


def _made_anew(anew: Collection[Path]) -> str:
    return (
        f"made anew for the files from before, because it was gone: {', '.join(map(str, sorted(anew)))} (if it was "
        "moved or renamed, what else was in it is there)"
    )


def _let_go(state: TreeApplyState) -> None:
    """A run that died had put a database in its place and not yet removed the second names of its files: a program may
    have worked with it since."""
    temps = {final: temp for temp, final in state.staged}
    names = {**_held(state), **temps}
    metas = _metas(state)
    for finals in _databases(state):
        first = [f for f in finals if f in names and companions.order(_rel(state, f))]
        came = {f for f in first if f in temps and not os.path.lexists(temps[f]) and os.path.lexists(f)}
        waits = [f for f in names.keys() & set(finals) if os.path.lexists(names[f])]
        for f in (f for f in came if waits and f in metas and not _itself(f, metas[f])):
            raise _changed(f)  # another database: the log is not for it
        if first and all(f in came or _same_file(names[f], f) for f in first):
            for f in waits:
                names[f].unlink()


def _refuse_opened(state: TreeApplyState, opened: Mapping[Path, Path]) -> None:
    for final, partner in opened.items():
        raise companions.refusal(_rel(state, final), _rel(state, partner), state.dest, kind="foreign")


def _refuse_of_before(state: TreeApplyState, still: Collection[Path]) -> None:
    _refuse_opened(state, _of_before(state, _opened(state, _finals(state)), still))


_APPEARED = (errno.ENOTEMPTY, errno.EEXIST, errno.ENOTDIR, errno.EISDIR)


def commit(state: TreeApplyState) -> dict:
    """Forward c1 step: fresh ⇒ permissions from the umask and ``rename(partial, dest)`` (``fallback`` when the
    destination appeared meanwhile); update ⇒ re-check ``(size, mtime_ns, inode)`` of every file about to be
    replaced or removed, move it to its backup, swap the staged file in. Returns ``{"dest", "fingerprint"}``.

    Update mode is repeatable (contract X11): a backup slot that exists already holds its file (moved by an earlier
    run of this step), a staged file that is gone was swapped in already — a process that resumes after a crash
    only does what is missing. A path that was free at PREPARE is filled only while it is still free
    (``_swap_in``): something that appeared there meanwhile ⇒ ``ConflictError(kind=foreign)`` (H10). An exception
    in the middle undoes the step (``rollback``) before it propagates; an undo that fails too raises
    ``gitops.undo_failed`` (``details.needs_attention``). A state prepared by a version that did not check what the
    sender deleted is undone and refused (``proven``).
    Fresh mode is one rename (``fallback`` when the destination appeared; both taken ⇒
    ``ConflictError(kind=dest_appeared)`` with the partial 0700 again, L16); resuming it is the caller's (directory
    identity). When permissions keep the step from going on, the error says so (``_kept_out``)."""
    with _kept_out(replace(state, backups=(), held=()), undo=False):  # what is in a backup goes back when it is dropped
        return _commit(state)


def _commit(state: TreeApplyState) -> dict:
    if state.mode is DestMode.FRESH:
        assert state.partial is not None  # noqa: S101 - fresh states carry their partial
        os.chmod(state.partial, 0o777 & ~_umask())
        final = state.dest
        try:
            os.rename(state.partial, state.dest)
        except OSError as exc:
            if exc.errno not in _APPEARED or state.fallback is None:
                os.chmod(state.partial, 0o700)
                if exc.errno not in _APPEARED:
                    raise
                raise ConflictError(
                    "the destination folder appeared while the handover was putting the copy in place",
                    kind="dest_appeared",
                ) from exc
            try:
                os.rename(state.partial, state.fallback)
            except OSError as exc2:
                os.chmod(state.partial, 0o700)
                if exc2.errno not in _APPEARED:
                    raise
                raise ConflictError(
                    "the alternative folder for the copy exists too",
                    kind="dest_appeared",
                    path=str(state.fallback)[:300],
                ) from exc2
            final = state.fallback
        return {"dest": str(final), "fingerprint": state.fingerprint}
    if _finals(state):
        _refuse_moved(state)
    if state.removed and not state.proven:
        _undo_update(state)
        raise prepared_by_older(state.dest)
    expected = {p: (size, mtime, ino) for p, size, mtime, ino in state.expect}
    taken = _taken(state)
    left = _tidy(state)
    pending = [(final, backup) for final, backup in state.backups if not os.path.lexists(backup)]
    backed, waiting = dict(state.backups), {final for final, _ in pending}
    still: set[Path] = set()
    try:  # from here on every refusal undoes what an earlier run of this step did: only the backups hold those files
        for at in sorted({*taken.values()}):
            raise ConflictError(f"{at} has the place of a folder", kind="foreign", path=str(at)[:300])
        for name in left:
            raise _changed(_meant(name))
        _let_go(state)
        for final, _ in pending:
            now = companions.stamp(final)
            if now is None:
                raise ConflictError(
                    "a file at the destination was removed while the handover was in progress",
                    kind="foreign",
                    path=str(final)[:300],
                )
            if now != expected.get(final):
                raise _changed(final)
        metas, dropped = _metas(state), _dropped(state)
        beside = _beside_database(state, metas)
        for temp, final in state.staged:  # free at PREPARE: still free (or the staged file itself), before any change
            named, there = os.path.lexists(temp), os.path.lexists(final)
            arrived = _put_there(state, final, temp, metas.get(final), beside) if named and there else not dropped
            if final not in backed and there and not arrived:
                raise _appeared(final)
            if not named and (final in waiting or not there):  # not swapped in either
                raise _changed(temp)
        for final in backed.keys() - waiting:  # its copy is on another disk, the file itself had not gone yet
            now, was = companions.stamp(final), expected.get(final)
            if now is None or was is None or now[2] != was[2] or now == was:
                continue
            if final not in metas or not _copy_of(final, metas[final]):  # (what came can have the inode of the other)
                raise _changed(final)
        goes = {final for temp, final in state.staged if os.path.lexists(temp)} | waiting
        _refuse_opened(state, _opened(state, goes))
        for rel in companions.at_work(state.dest, {_rel(state, final) for final in goes}):
            raise companions.refusal(rel, rel, state.dest, kind="foreign")
        temps = {final: temp for temp, final in state.staged}
        databases = _databases(state)
        apart = {final for finals in databases for final in finals}
        held, slots = _held(state), _slots(state)
        was = expected | {final: (size, mtime, ino) for final, size, mtime, ino in state.partners}
        waits = waiting | {f for f, name in (*temps.items(), *held.items()) if os.path.lexists(name)}
        there = {f for f in slots if f not in temps or os.path.lexists(temps[f])}  # else the new one has its place
        waits |= {f for f in there if os.path.lexists(slots[f]) and companions.stamp(f) == was.get(f)}
        databases = [finals for finals in databases if not waits.isdisjoint(finals)]
        _claim(state, (final for finals in databases for final in finals))
        ended = _ended(state)
        if ended is not None and ended.exists():  # none was dropped yet, and what comes to a place now is the step's
            ended.unlink()
        for final in sorted(waiting - apart):
            _move(final, backed[final], expected[final])
        for final in backed.keys() - apart:  # a cross-device move that stopped after the copy left the original
            if companions.stamp(final) == expected.get(final) and exchange.same(final, backed[final]):
                os.unlink(final)
        for final in sorted(temps.keys() - apart):  # free at PREPARE or moved to its backup: filled only while free
            if os.path.lexists(temps[final]):
                _swap_in(temps[final], final)
        # The databases come last, one step after the other: while one is away a program finds none, and may make one
        for finals in databases:
            try:
                busy = exchange.take([_part(state, f, slots[f], was.get(f)) for f in finals if f in slots])
            except FileExistsError as exc:  # somebody made a file with one of the names it needs (``_claim``)
                raise _appeared(Path(os.fsdecode(exc.filename2 or exc.filename or b""))) from None
            if busy is not None:
                raise companions.refusal(busy, busy, state.dest, kind="foreign")
        still = _still_open(state)
        _refuse_of_before(state, still)  # written while the files were moved
        for finals in databases:
            source = {f: {**held, **temps}[f] for f in finals if f in held or f in temps}
            try:
                exchange.put([_part(state, f, name) for f, name in source.items()])
            except FileExistsError as exc:
                raise _appeared(Path(os.fsdecode(exc.filename2 or exc.filename or b""))) from None
        _refuse_of_before(state, still)  # begun by a program that has had the old version open all along
        for name in _release(state):
            raise _changed(_meant(name))
    except Exception as exc:
        try:
            told = _undo_update(state, still)
        except Exception as undo:  # the destination is half-swapped: report it, never as untouched
            raise undo_failed(exc, undo, path=state.dest) from exc
        if isinstance(exc, PermissionError):
            exc = _refused(state, exc, undo=False) or exc
        if told and type(exc) in (ConflictError, HandoverError):
            raise type(exc)(f"{exc.message}; {told}", details=exc.details) from exc
        raise exc
    return {"dest": str(state.dest), "fingerprint": state.fingerprint}


def rollback(state: TreeApplyState) -> str | None:
    """Inverse of ``commit`` (idempotent): fresh ⇒ rename back into the partial, only while the folder holds what
    PREPARE put there (``newfolder``); update ⇒ remove swapped-in new files, restore every backup, remove directories
    the prepare created. Returns what the user has to know."""
    if state.mode is DestMode.FRESH:
        with _kept_out(state):
            return newfolder.undo(state, newfolder.read(state.laid))
    told = _undo_update(state)
    try:
        left = discard(state)
    except ConflictError as exc:  # the next try does not know what this one has made anew
        raise ConflictError("; ".join(filter(None, [exc.message, told])), details=exc.details) from exc
    return "; ".join(filter(None, [told, _not_deleted(left) if left else None])) or None


def _undo_update(state: TreeApplyState, still: Collection[Path] = (), *, undo: bool = True) -> str | None:
    """``_put_back``, and what to do when the permissions of a file or a folder keep it from going on (``_refused``).
    What was moved before that is where the next try looks for it."""
    with _kept_out(state, undo=undo, back=True):
        return _put_back(state, still)


def kept_out(folder: Path, *, undo: bool = False) -> contextlib.AbstractContextManager[None]:
    """``_kept_out`` for all but an update: a project that goes to a new folder in ``folder``, or leaves it, a single
    file, and what a step writes down in ``folder``."""
    return _kept_out(TreeApplyState(folder, DestMode.UPDATE, None, (), (), ()), undo=undo)


@contextlib.contextmanager
def _kept_out(state: TreeApplyState, *, undo: bool = True, back: bool = False) -> Iterator[None]:
    """A ``PermissionError`` becomes an error that names what Hermes may not use and says what to do (``_refused``)."""
    try:
        yield
    except PermissionError as exc:
        if (told := _refused(state, exc, undo=undo, back=back)) is None:
            raise
        raise told from exc


def _refused(state: TreeApplyState, exc: PermissionError, *, undo: bool, back: bool = False) -> HandoverError | None:
    """None when to change the permissions would not help. A folder that is open again by now does not say what it was:
    the next try does. ``undo``: a step is taken back, and nobody asks for that again, so it needs a person. Else what
    was only prepared, or put there by half, is dropped after this, and that is tried until it works: the error is like
    the one of the system, worth another try. ``back``: files from before are on their way back for that. What is shut
    now needs a person then too, so that the handover ends and the session is not locked for as long as it is."""
    names = [Path(os.fsdecode(name)) for name in (exc.filename, exc.filename2) if isinstance(name, (str, bytes))]
    names = [path if os.path.lexists(path) else _meant(path) for path in names]
    if shut := _shut_out(state, names):
        do = "Hermes has to be able to read, write and enter that folder: correct its permissions, then try again"
        told = [
            f"the handover cannot read or change what is in {at} ({do})"
            if at.is_dir()
            else f"{at} cannot be read (make it readable, then try again)"
            for at in shut
        ]
    elif names and exc.errno == errno.EACCES:
        told = [
            f"{names[0]} could not be read or changed ({exc.strerror}), and by now nothing shows why (try again; when "
            "that does not help, another program or a rule of this machine keeps Hermes from it)"
        ]
    else:
        return None
    with contextlib.suppress(OSError):
        told += [_from_before(whole)] if (whole := _whole(_in_backup(state))) else []
    details = {"kind": "foreign", "reason": "permissions", "path": str((shut or names)[0])[:300]}
    if undo or (back and shut):
        return ConflictError(", and ".join(told), details={**details, "needs_attention": True})
    return HandoverError(", and ".join(told), details=details)


def _shut_out(state: TreeApplyState, names: Sequence[Path]) -> list[Path]:
    """What keeps Hermes from the one of ``names``, or from giving the first of them the name of the second: a folder it
    may not enter; else the file when it cannot be read, and the folder it is in (a move does not read it). When it is
    none of these: one above them, of the project or of the backups, that it may not use. (A move to another disk is a
    copy; the name the file had for that is gone when the move ends.)"""
    roots = [state.dest.parent if state.mode is DestMode.FRESH else state.dest]
    roots += [state.record.parent] if state.record is not None else []

    def ours(at: Path) -> bool:
        return any(at == root or root in at.parents for root in roots)

    def closed(at: Path) -> bool:
        return ours(at) and at.is_dir() and not os.access(at, os.R_OK | os.W_OK | os.X_OK)

    above = [at for path in names for at in reversed(path.parents)]
    for at in above:
        if at.is_dir() and not os.access(at, os.X_OK):
            return [at]
    dark = [path for path in names if ours(path) and companions.unreadable(os.fsencode(path))]
    near = [path.parent for path in names if closed(path.parent)]
    far = [at for at in above if closed(at)][:1]
    if len(names) == 1:
        return names if closed(names[0]) else [*dark, *near] or far
    return list(dict.fromkeys(near)) or far or dark


def _put_back(state: TreeApplyState, still: Collection[Path] = ()) -> str | None:
    """Put an update-mode destination back as PREPARE found it, from wherever the forward step stopped:
    swapped-in new files go back to their staged names — only while they are the file this step put there
    (``_put_there``, ``_ours``; a file replaced or edited since stays, H10) — and every backup returns. The staged
    files stay (``discard`` drops them). A backup does not return over a file somebody changed since the step, nor over
    or beside a database a program has written to since (``_opened``), and no part of that database goes: a log is only
    ever left beside the version it was written for (``_of_before``; ``still`` as there). Nor into a folder that is a
    file or a link by now (``_taken``): nothing behind it is touched. One that is gone is made anew, and what the user
    has to know of it is returned; when it is ``dest`` itself nothing is (``_refuse_moved``). The rest returns, then
    ``ConflictError`` (``needs_attention``) names what stays and its backups. An empty file in the place of a database
    is not one (``exchange.clear``)."""
    if _begun(state):
        _refuse_moved(state)
    taken = _taken(state)
    metas = _metas(state) if len(state.staged_meta) == len(state.staged) else {}
    temps = {final: temp for temp, final in state.staged}
    meta: dict[Path, _Meta | None] = {final: metas.get(final) for final in temps}
    left = _tidy(state)
    held, slots = _held(state), _slots(state)
    originals = {p: (size, mtime, ino) for p, size, mtime, ino in (*state.expect, *state.partners)}
    from_here, backed = _from_here(state), dict(state.backups)
    written: set[Path] = set()  # what is there now is this step's file
    beyond: set[Path] = set()  # the same, and it is not in ``dest`` any more
    alike: list[Path] = []  # a new file that holds the same, and nothing shows that this step has put it there
    kept: list[Path] = []  # this step's file, and the one from before is not in its backup any more
    shut: dict[
        Path, bool
    ] = {}  # what looks like this step's file, and cannot be read. True: that would show that it is
    beside, dropped = _beside_database(state, metas), _dropped(state)
    for final, temp in temps.items():
        now, new, slot = companions.stamp(final), meta[final], backed.get(final)
        if now is None:
            continue
        named = os.path.lexists(temp)
        # the file from here can be just like what came, but for its mode, and can have its inode by now. It lies there
        # while it is not in its backup; when it is there too, all that can be seen of it has to be the same
        if slot is not None and not os.path.lexists(slot):
            holds = new is not None and not named and _ours(final, new)
            kept += [final] if holds else []
        elif not _put_there(state, final, temp, new, beside):
            holds = new is not None and not dropped and _copy_of(final, new)
            alike += [final] if holds and slot is None else []
        elif slot is not None and _as_before(final, slot):
            continue
        else:
            holds = _still(final, new)
            (beyond if final in taken else written).update([final] if holds else [])
        if holds is None and final in taken:
            beyond.add(final)
        elif holds is None:
            shut[final] = _itself(final, new) or final in beside
    bare = {final for final in shut if final in backed and not os.path.lexists(backed[final])}  # as ``kept``
    back = {final: slot for final, slot in slots.items() if os.path.lexists(slot)}
    group = _groups(state, {*temps, *slots})
    moves = {group[final] for final in written | back.keys()}  # with what is the same on both sides and goes along
    for final in sorted(filter(_second, written)):  # its name is needed: it goes first, and that needs no other name
        temp = temps[final]
        if _ours(final, meta[final]) and not companions.still_open(final):
            if _same_file(temp, final):  # two names of one file: a rename would leave both
                temp.unlink()
            os.rename(final, temp)
            # as below (``edited``): nobody finds it by its name any more, and what somebody did before that shows
            if companions.still_open(temp) or not _ours(temp, meta[final]):
                with contextlib.suppress(FileExistsError):  # another one is there by now: this one is named (``away``)
                    exchange.place(os.fsencode(temp), os.fsencode(final))
                    continue
            written.discard(final)
    _claim(state, {final for final in group if group[final] in moves} - taken.keys(), left)
    # its backup is a second name or a copy only, the file itself is at its place still, or again
    twice = {final for final in back.keys() - written - taken.keys() if exchange.same(final, back[final])}
    for final in {final for final in twice if companions.order(_rel(state, final))}:  # a program finds it there
        twice.discard(final)
        back.pop(final).unlink()
    begun = {group[final] for final in written | (back.keys() - twice)}
    for final in {final for final in twice if group[final] not in begun}:  # nothing of that database was moved yet
        twice.discard(final)
        back.pop(final).unlink()
    for final in back.keys() - written - twice - taken.keys():
        exchange.clear(_part(state, final, back[final]))
    opened = _opened(state, written | back.keys(), written)
    # a log like the one that came belongs to that one, whoever has put it there, and not to the version from before
    theirs = {log for log in {*opened.values()} & metas.keys() if _copy_of(log, metas[log])}
    before = _of_before(state, {f: log for f, log in opened.items() if log not in theirs}, still)
    there = {final: _stamp(final) for final in back.keys() - written - twice if os.path.lexists(final)}
    stays = {f for f, now in there.items() if now != originals.get(f)}
    stays |= opened.keys() - before.keys()  # a program has written to that database

    def before_lies(final: Path) -> bool:
        """Is the file from before at its place, or a copy of it? Its inode, size and time only say so where nobody
        knows what was in it, or where it cannot be read: somebody can have changed it and kept all three."""
        was = from_here.get(final)
        holds = _copy_of(final, was) if was and was[3] else None
        now = companions.stamp(final)
        return holds if holds is not None else now is not None and now == originals.get(final)

    # a database that never left its place while its log did (0.1.12 took the log first): it has to be the same still
    behind: dict[companions.Group, set[Path]] = {}
    without: dict[Path, str] = {}  # such a log, and what there is to do
    for final in back.keys() - twice:
        behind.setdefault(group[final], set()).add(final)
    for final, one in group.items():
        first = companions.order(_rel(state, final)) and final in originals and final not in back
        logs = behind.get(one, set()) - {final}
        if first and logs and final not in written:
            rel, place = _rel(state, final), os.fsencode(final)
            same = before_lies(final)
            if not same or companions.in_hand(rel, place, place, True):
                stays |= logs
                without |= dict.fromkeys(logs, _without_log(final, same=same))

    def whole(some: Iterable[Path]) -> set[Path]:
        groups = {group[final] for final in some}
        return {final for final, one in group.items() if one in groups}

    lent = {group[final] for final in before}  # a program goes on with the version from before: that one comes back
    stays = whole(f for f in stays if group[f] not in lent)
    stays |= whole(shut.keys() | taken.keys())
    sets: dict[companions.Group, list[Path]] = {}
    for final in sorted(written | back.keys()):
        sets.setdefault(group[final], []).append(final)
    remade: list[Path] = []  # folders
    aside: dict[companions.Group, list[exchange.Part]] = {}
    blocked: set[Path] = set()
    sealed: set[Path] = set()  # logs from here that go along, and cannot be read to be copied
    with_it: dict[companions.Group, list[Path]] = {}
    for final in held:
        with_it.setdefault(group[final], []).append(final)
    for one, finals in sets.items():
        mine = [f for f in finals if f in written]
        if not stays.isdisjoint(finals):
            # a database somebody made in the place of one that was away: no log that lies there now is for it
            anew = [f for f in finals if f not in mine and companions.order(_rel(state, f)) and os.path.lexists(f)]
            away = {f for f in anew if (os.path.lexists(temps[f]) if f in temps else f in back)}
            if any(f not in temps or not exchange.same(f, temps[f]) for f in away):
                for f in finals:
                    if f in mine and not os.path.lexists(temps[f]):
                        os.rename(f, temps[f])
                    elif f in mine or f in twice:
                        exchange.leave(os.fsencode(f), os.fsencode(temps[f] if f in mine else back[f]))
            continue
        also = [f for f in with_it.get(one, ()) if f not in back and os.path.lexists(f)]
        parts = [_part(state, f, temps[f], _stamp(f)) for f in mine]
        parts += [_part(state, f, held[f], originals[f]) for f in also]
        try:
            busy = exchange.take(parts) is not None  # a program has it open
        except FileExistsError:  # a file has one of the names it needs, and is named at the end
            busy = True
            blocked |= whole(finals)
        except PermissionError:
            sealed |= {f for f in also if companions.unreadable(os.fsencode(f))}
            if sealed.isdisjoint(also):
                raise
            busy = True
        if busy:
            stays |= whole(finals)
        else:
            aside[one] = parts
            back |= {f: held[f] for f in also}
            finals += [f for f in also if f not in finals]
    # nothing is there now: a log that was not there before belongs to what has just gone, and so does an edit
    away = {f for one in aside for f in sets[one] if f in written}
    edited = {final for final in away if not _ours(temps[final], meta[final], copy=True)}
    since = whole((_opened(state, away, ()).keys() - opened.keys()) | edited)
    for one in {group[f] for f in since} & aside.keys():
        with contextlib.suppress(FileExistsError):
            exchange.put(aside[one])
            back = {f: slot for f, slot in back.items() if os.path.lexists(slot)}
    stays |= since
    lost = None
    for one, finals in sorted(sets.items(), key=lambda of: max(map(_second, of[1]))):
        if not stays.isdisjoint(finals):
            continue
        if any(map(_second, finals)):  # and it comes last, when nothing with that name can be the step's any more
            if waits := _release(state):
                left += waits
                stays |= set(finals)
                continue
            lost = lost or left_elsewhere(state)
            if state.record is not None:  # not the others: they may be in a folder that was moved (``elsewhere``)
                exchange.forget(os.fsencode(state.record), [_rel(state, final) for final in finals])
            _claim(state, finals, left)
        parts = [_part(state, f, back[f]) for f in finals if f in back and f not in twice]
        try:
            for p in parts:
                place = Path(os.fsdecode(p.place))
                remade += [folder for folder in place.parents if not os.path.lexists(folder)][-1:]
                companions.make_folders(place.parent)
            exchange.put(parts)
        except FileExistsError:
            stays |= set(finals)
            if one in lent:  # its program has begun another log: the one from before stays with a copy of its database
                exchange.keep(p for p in parts if companions.order(p.path) and not os.path.lexists(p.place))
        else:
            for f in twice & set(finals):
                back[f].unlink(missing_ok=True)
    for final, waits, parked in state.held:  # with the rest of its database, under a name that goes with them
        if final in stays and final not in taken and os.path.lexists(waits):
            companions.make_folders(parked.parent, 0o700)
            _move(waits, parked)
            back[final] = parked
    changed = sorted((f for f in back if f in stays), key=lambda f: (f in taken, not os.path.lexists(f), f))
    # another program made a database while one was at work with the version that had arrived, and that was away. One
    # that somebody has written to is named as long as it is there, with nothing at its place too: ``discard`` drops it
    away = {f: temp for f, temp in temps.items() if os.path.lexists(temp) and not _same_file(temp, f)}
    # they are read once more: until one was away somebody could change it, and keep its size and its time. Not before
    # the files from before are back: a program must not find the place of its database empty for so long
    holds = {f: _still(temp, meta[f]) for f, temp in away.items()}
    away = {f: temp for f, temp in away.items() if not holds[f] or (os.path.lexists(f) and companions.still_open(temp))}
    dark = whole(f for f in away if holds[f] is None)  # nobody can say what is in it: it stays until somebody can
    more = [str(temps[f]) for f in sorted(whole(away) - dark) if f in temps and os.path.lexists(temps[f])]
    again = {f for f in whole(away) if f in from_here and before_lies(f)}
    others = sorted(f for f in whole(away) - again if os.path.lexists(f))
    rest = _in_backup(state) if taken and not changed else []  # on its way there when the step died
    left = list(dict.fromkeys([*left, *_release(state)]))
    lost = lost or left_elsewhere(state)
    lies = {_meant(name): name for name in left}
    if changed or more or dark or rest or beyond or left or sealed:
        first = sorted(away, key=lambda f: (not os.path.lexists(f), f))
        final = (changed or first or sorted(taken) or sorted(lies) or sorted(sealed))[0]
        if changed and os.path.lexists(final) and exchange.same(final, back[final]):  # the one from before, again
            final = next((f for f in changed if os.path.lexists(f) and not exchange.same(f, back[f])), final)
        parts = [back[f] for f in changed] or _whole(rest)
        # the version from before must not come to lie beside a log like the one that came (``theirs``)
        waits = {group[f] for f in changed if opened.get(f) in theirs} if not os.path.lexists(final) else set()
        blocks = sorted(f for f in alike if group[f] in waits)
        told = [_not_as_before(blocks, (), blocks=True)] if blocks else []
        closed = sorted(f for f in shut if group[f] in {group[one] for one in changed})
        told += [_cannot_read(closed, bare=bare, then=all(shut[f] for f in closed))] if closed else []
        # nor does anything show that a log that was the same on both sides still is
        logs = {opened[f] for f in changed if f in opened} & from_here.keys() - temps.keys()
        logs = sorted(sealed | {f for f in logs if not f.is_symlink() and companions.unreadable(os.fsencode(f))})
        if logs and not told:
            told = [
                f"{_some(logs)} cannot be read (make {'it' if len(logs) == 1 else 'them'} readable, then try again)"
            ]
        final = (blocks or closed or logs or [final])[0]
        if (changed or more) and not told and final not in {*taken, *blocked} | (set() if changed else again):
            log = opened.get(final) if opened.get(final) not in theirs else None
            told = [_what_stays(final, log, arrived=final in temps and not os.path.lexists(temps[final]))]
        told += [f"{at} has the place of a folder (move it away, then try again)" for at in sorted({*taken.values()})]
        told += [_from_before(parts) + without.get(final, "") * (not os.path.lexists(final))] if parts else []
        alike = [f for f in alike if f not in blocks]
        both = [str(f) for f in others if f in changed]  # until that one is away its version from before is not back
        move = f"that and {', '.join(both)}" if both else "that" if others else "it"
        told += [
            f"what a program wrote to the version that had arrived is in {', '.join(more)} (move {move} away, then try "
            "again)"
        ] * bool(more)
        if dark:
            unread = [temps[f] for f in away if holds[f] is None]
            told += [_cannot_read(unread, [temps[f] for f in dark if f in temps], bare=(), then=True)]
        told += [
            f"another version of {at.name}, that lay there after the handover had been interrupted, is {name} (move it "
            "away, then try again)"
            for at, name in sorted(lies.items())
        ]
        told += [_made_anew(remade)] if remade else []
        told += [_not_as_before(alike, kept)] if alike or kept else []
        shut = {f: shows for f, shows in shut.items() if f not in closed}
        told += [_cannot_read(shut, whole(shut), bare=bare)] if shut else []
        told += [lost] if lost else []
        raise ConflictError(
            ", and ".join(told),
            kind="foreign",
            needs_attention=True,
            path=str(final)[:300],
            count=len(changed),
        )
    for slot in slots.values():  # a backup in a folder that may not be entered any more counted as none
        companions.there(slot)
    stay = _not_as_before(alike, kept) if alike or kept else None
    closed = _cannot_read(shut, whole(shut), bare=bare) if shut else None
    return "; ".join(filter(None, [_made_anew(remade) if remade else None, stay, closed, lost])) or None


def _not_as_before(alike: Collection[Path], kept: Collection[Path], *, blocks: bool = False) -> str:
    """The undo has ended, or ends once what it asks for is done, and leaves these where they are. ``blocks``: not
    before that one is gone."""
    told: list[str] = []
    then = "move {} away, then try again" if blocks else "delete {0} if you do not want {0}"
    if len(alike) == 1:
        told.append(
            f"{_some(alike)} holds what came with the return, but nothing shows that the handover put it there: it "
            f"stays ({then.format('it')})"
        )
    elif alike:
        told.append(
            f"{_some(alike)} hold what came with the return, but nothing shows that the handover put them there: "
            f"they stay ({then.format('them')})"
        )
    if len(kept) == 1:
        told.append(f"{_some(kept)} stays as it arrived: the file from before is not in the backup any more")
    elif kept:
        told.append(f"{_some(kept)} stay as they arrived: the files from before are not in the backup any more")
    return "; ".join(told)


def _not_deleted(left: Collection[Path]) -> str:
    """The undo has ended. These hold what came, and their folder may not be changed."""
    what, it = ("a copy", "it") if len(left) == 1 else ("copies", "them")
    return f"{_some(left)} could not be deleted: {what} the handover had made for itself (delete {it})"


def _cannot_read(
    shut: Collection[Path], whole: Collection[Path] = (), *, bare: Collection[Path], then: bool | None = None
) -> str:
    """As ``_not_as_before``, of files of which nobody can say what is in them. ``whole``: with the rest of their
    databases, that stays with them. ``bare``: those the return had replaced, and the file from before is not in its
    backup any more. ``then``: the undo goes on when they are away, and True: also when they can be read."""
    it, they = ("it", "it is") if len(shut) == 1 else ("them", "they are")
    do = f"delete {it} if you do not want {it}"
    if then is not None:
        do = f"make {it} readable or " * then + f"move {it} away, then try again"
    rest = [final for final in {*whole} - {*shut} if os.path.lexists(final)]
    also = f", and so {'does' if len(rest) == 1 else 'do'} {_some(rest)}" if rest else ""
    lost = [final for final in shut if final in bare]
    more = f"; the backup of what {_some(lost)} was before is gone" if lost else ""
    if len(lost) > 1:
        more = f"; the backups of what {_some(lost)} were before are gone"
    return (
        f"{_some(shut)} cannot be read, so nothing shows that {they} still what came with the return: "
        f"{'it stays' if len(shut) == 1 else 'they stay'}{also} ({do}){more}"
    )


def _some(files: Collection[Path], most: int = 20) -> str:
    more = f" and {len(files) - most} more" if len(files) > most else ""
    return ", ".join(map(str, sorted(files)[:most])) + more


def _what_stays(final: Path, log: Path | None = None, *, arrived: bool) -> str:
    """``log``: one that lies beside ``final``, and that the step does not know either. When only the database is moved
    away, a program seems to have begun that log with the version from before (``_of_before``)."""
    if companions.stamp(final) is None:  # (``PermissionError`` when nobody can say)
        return f"nothing lies at {final}"
    if not final.is_symlink() and companions.unreadable(os.fsencode(final)):
        return f"{final} cannot be read; it stays (move it away, then try again)"
    told = "was changed after the handover had put it there" if arrived else "is not the file the handover knows"
    both = f", with {log} beside it (move both away, then try again)" if log not in (None, final) else ""
    return f"{final} {told}; it stays{both}"


def _without_log(database: Path, *, same: bool) -> str:
    """What to do when the log from before cannot go back beside a database that has never left its place."""
    if same:
        return f" (a program has {database} open: close it, then try again)"
    return (
        f" (it belongs to {database} as that was before: when somebody has changed or removed that one since, move the "
        "file away, else move it to its place, with its time, as cp -p keeps it; then try again)"
    )


def _from_before(files: Sequence[Path], most: int = 20) -> str:
    if len(files) == 1:
        return f"the file from before is {files[0]}"
    more = f" and {len(files) - most} more beside them" if len(files) > most else ""
    return (
        f"the files from before are {', '.join(map(str, files[:most]))}{more} (keep the parts of a database together)"
    )


def drop_staged(dest: Path, tag: str) -> list[Path]:
    """Remove the files a tree update with this ``tag`` staged under ``dest`` (``is_own_staged``; regular files and
    symlinks only) — the abort of a job whose PREPARE died before a snapshot named them. Returns what it removed."""
    dest = Path(dest)
    removed: list[Path] = []
    if not dest.is_dir() or dest.is_symlink():
        return removed
    for rel, st in _walk_files(dest):
        if (stat.S_ISREG(st.st_mode) or stat.S_ISLNK(st.st_mode)) and is_own_staged(rel, tag):
            with contextlib.suppress(FileNotFoundError):
                os.unlink(_join(dest, rel))
                removed.append(_join(dest, rel))
    return removed


def _among_backups(state: TreeApplyState) -> list[Path]:
    """What has to go back before anything is dropped. ``PermissionError`` when nobody can look: that is not nothing."""
    return [*_tidy(state), *(slot for slot in _slots(state).values() if companions.there(slot))]


def discard_landed(state: TreeApplyState, tell: Callable[[str], None]) -> str | None:
    """``discard`` of a new folder that has been at its place, where somebody can have worked in it
    (``newfolder.drop``)."""
    return newfolder.drop(state, newfolder.read(state.laid), tell=tell)


def discard(state: TreeApplyState, *, undo: bool = True) -> list[Path]:
    """Drop a prepared, uncommitted item (partial or staged files and created directories). A file that lies in its
    backup only goes back first (``ConflictError`` with ``needs_attention`` when it cannot). Returns the staged files
    that could not be deleted. ``undo``: it is the last part of one (``_refused``)."""
    with _kept_out(state, undo=undo):
        return _discard(state, undo)


def _discard(state: TreeApplyState, undo: bool) -> list[Path]:
    if state.mode is DestMode.FRESH:
        if state.partial is not None and state.partial.exists():
            shutil.rmtree(state.partial, ignore_errors=True)
        return []
    if _among_backups(state):
        _undo_update(state, undo=undo)
        if _among_backups(state):  # nobody could look at them for a moment, and they counted as gone
            _undo_update(state, undo=undo)
        if left_there := _among_backups(state):
            raise ConflictError(
                f"not everything from before is back: {_from_before(left_there)}",
                kind="foreign",
                needs_attention=True,
                path=str(left_there[0])[:300],
            )
    if ended := _ended(state):  # before the first of them goes
        with contextlib.suppress(OSError):  # a full disk does not keep them in the project
            ended.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
            ended.touch()
            exchange.fsync_dir(ended.parent)
    left: list[Path] = []
    for temp, _ in state.staged:
        try:
            with companions.gone():
                os.unlink(temp)
        except OSError:
            left.append(temp)
    for d in sorted(state.created_dirs, key=lambda p: -len(p.parts)):
        with contextlib.suppress(OSError):
            if _no_folder(state.dest, d) is None:  # not an empty one of somebody, behind a link
                d.rmdir()
    return left


def manifest_sha256(store: BlockSource, object_id: str) -> str:
    """Content hash of a stored object (for single extra files)."""
    return object_manifest(store, object_id).sha256


def file_sha256(path: Path) -> str:
    """Streaming sha256 of a regular file (no symlink following)."""
    h = hashlib.sha256()
    fd = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
    with os.fdopen(fd, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def pack_file(
    path: Path,
    store: BlockSink,
    cancelled: Callable[[], bool] = _never,
    *,
    cfg: PolicyConfig,
    session_file_kind: str | None = None,
    cache: SourceCheckCache | None = None,
) -> dict:
    """Pack one extra file, or one session file of Hermes (``session_file_kind``), into ``store``; returns the
    pack-document item fields ``{"kind": "extra_file", "object", "size", "mode", "mtime_ns"}`` (the caller adds
    ``item_id``). The caller has checked the path; the open file is judged once more (``policy.open_source_file``, which
    raises ``PolicyDenied`` or ``OSError``)."""
    fd = open_source_file(path, cfg, explicit=True, session_file_kind=session_file_kind, cache=cache)
    with os.fdopen(fd, "rb") as fh:
        st = os.fstat(fh.fileno())
        m = put_stream(store, fh, media=FILE_MEDIA, cancelled=cancelled)
    return {
        "kind": "extra_file",
        "object": m.object_id,
        "size": m.size,
        "mode": _mode_of(st),
        "mtime_ns": st.st_mtime_ns,
    }


def _ps(value: Path | None) -> str | None:
    return enc_path(str(value)) if value is not None else None


def _pl(value: str | None) -> Path | None:
    return Path(dec_path(value)) if value is not None else None


def state_to_dict(s: TreeApplyState) -> dict:
    """JSON-safe snapshot of a prepared tree item (journal / crash recovery)."""
    return {
        "dest": _ps(s.dest),
        "mode": s.mode.value,
        "partial": _ps(s.partial),
        "staged": [[_ps(a), _ps(b)] for a, b in s.staged],
        "backups": [[_ps(a), _ps(b)] for a, b in s.backups],
        "removed": [_ps(p) for p in s.removed],
        "skipped": [[n.path, n.why] for n in s.skipped],
        "fingerprint": s.fingerprint,
        "expect": [[_ps(p), size, mtime, ino] for p, size, mtime, ino in s.expect],
        "created_dirs": [_ps(p) for p in s.created_dirs],
        "fallback": _ps(s.fallback),
        "staged_meta": [list(m) for m in s.staged_meta],
        "partners": [[_ps(p), size, mtime, ino] for p, size, mtime, ino in s.partners],
        "held": [[_ps(p) for p in names] for names in s.held],
        "proven": s.proven,
        "record": _ps(s.record),
        "folder": s.folder,
        "contents": list(s.contents),
        "made": list(s.made),
        "laid": newfolder.to_dict(s.laid),
    }


def state_from_dict(d: dict) -> TreeApplyState:
    """Inverse of ``state_to_dict``."""
    return TreeApplyState(
        dest=_pl(d["dest"]),  # type: ignore[arg-type]
        mode=DestMode(d["mode"]),
        partial=_pl(d.get("partial")),
        staged=tuple((_pl(a), _pl(b)) for a, b in d.get("staged") or ()),  # type: ignore[misc]
        backups=tuple((_pl(a), _pl(b)) for a, b in d.get("backups") or ()),  # type: ignore[misc]
        removed=tuple(_pl(p) for p in d.get("removed") or ()),  # type: ignore[misc]
        skipped=tuple(NotTransferred(p, w) for p, w in d.get("skipped") or ()),
        fingerprint=dict(d.get("fingerprint") or {}),
        expect=tuple((_pl(p), int(a), int(b), int(c)) for p, a, b, c in d.get("expect") or ()),  # type: ignore[misc]
        created_dirs=tuple(_pl(p) for p in d.get("created_dirs") or ()),  # type: ignore[misc]
        fallback=_pl(d.get("fallback")),
        staged_meta=tuple((int(a), int(b), int(c), str(t)) for a, b, c, t in d.get("staged_meta") or ()),
        partners=tuple((_pl(p), int(a), int(b), int(c)) for p, a, b, c in d.get("partners") or ()),  # type: ignore[misc]
        held=tuple((_pl(a), _pl(b), _pl(c)) for a, b, c in d.get("held") or ()),  # type: ignore[misc]
        proven=d.get("proven") is True,
        record=_pl(d.get("record")),
        folder=int(d.get("folder") or 0),
        contents=tuple(map(str, d.get("contents") or ())),
        made=tuple(map(int, d.get("made") or ())),
        laid=newfolder.from_dict(d.get("laid")),
    )
