"""Files that are one thing with another file beside them: a database and what its program keeps next to it (layer L2,
stdlib only; DESIGN §9.5, §9.6).

The log of a database holds what was written last, or what was there before a transaction that is not over. Beside
another version of its database it destroys that one when the program opens it, and without its database it is worth
nothing. It is ignored almost everywhere, so it stays behind when a project goes to another machine. Whoever puts
another version of a file in its place, or removes it, therefore looks here first — at the disk, not at a list of names:
the log may have been written after the handover (``beside``) — and leaves the folder alone when a partner lies there
that did not come from the other machine (``refusal``). ``filetree`` (folders without git) and ``gitapply``
(repositories) ask here; what counts as a partner is only said here.
"""

from __future__ import annotations

import contextlib
import os
import re
import stat
import sys
from collections.abc import Iterable, Iterator, Mapping, Sequence

from .errors import ConflictError
from .paths import PlatformRules, fold_key

ENDINGS: tuple[tuple[bytes, ...], ...] = (
    # SQLite: "if the journal file does exist, it must be kept together with the database to avoid corruption"
    # (sqlite.org/howtocorrupt.html, 1.4; the names: sqlite.org/tempfiles.html, 2.1 and 2.2). ``-shm`` is no part of
    # it (sqlite.org/walformat.html, 1.3), but see ``in_use``.
    (b"-wal", b"-journal"),
    # DuckDB: "if DuckDB crashes, the WAL file is required to recover data" (duckdb.org/docs, "Files Created by
    # DuckDB"; the page beside it advises to ignore ``*.wal``); the last two only while it checkpoints or recovers
    # (``StorageManager::GetCheckpointWALPath``, ``GetRecoveryWALPath``).
    (b".wal", b".wal.checkpoint", b".wal.recovery"),
)
"""What a program adds to the name of its database for the files beside it, one tuple per program."""

_STORE_FILE = re.compile(rb"CURRENT|MANIFEST-\d+|marker\.[a-z-]+\.\d+\..+|\d+\.(?:log|ldb|sst|blob)")
_STORE_MARK = re.compile(rb"marker\.manifest\.\d+\.MANIFEST-\d+")
"""LevelDB and RocksDB: a database is a folder, and ``CURRENT`` in it names its ``MANIFEST-…``, which names the tables
and the number of the log (github.com/google/leveldb, ``doc/impl.md``; RocksDB ``file/filename.cc``). Pebble has a file
``marker.manifest.000001.MANIFEST-000001`` for that (``vfs/atomicfs/marker.go``). The log is ``000003.log``, which many
projects ignore with ``*.log``. Not ``LOG``, ``LOCK`` and the other files nothing is lost with."""


_SHARED = b"-shm"

UNFINISHED = "unfinished"
"""The reason ``mark_unfinished`` gives."""

_ALL_ENDINGS = tuple(end for endings in ENDINGS for end in endings)
_NO_CASE = PlatformRules(windows=False, case_insensitive=True)


def _partners(name: bytes) -> Iterator[bytes]:
    for endings in ENDINGS:
        for base in (name, *(name[: -len(end)] for end in endings if _ends(name, (end,)) and len(name) > len(end))):
            for partner in (base, *(base + end for end in endings)):
                if partner != name:
                    yield partner


def _ends(name: bytes, endings: tuple[bytes, ...]) -> bool:
    return name.lower().endswith(endings)


def _begins(path: bytes, n: int) -> bytes | None:
    """The first ``n`` bytes of a regular file; None when there is none or it cannot be read."""
    try:
        if not stat.S_ISREG(os.stat(path).st_mode):
            return None
        with open(path, "rb") as fh:
            return fh.read(n)
    except OSError:
        return None


def _idle(path: bytes) -> bool:
    """Is this a rollback journal with nothing in it? With ``journal_mode`` ``TRUNCATE`` or ``PERSIST`` it stays beside
    the database for good, empty or with a header of zeros (sqlite.org/lockingv3.html, "hot journals")."""
    return _ends(path, (b"-journal",)) and _begins(path, 1) in (b"", b"\0")


def beside(
    root: str | os.PathLike, paths: Iterable[bytes], rules: PlatformRules
) -> Iterator[tuple[Sequence[bytes], Sequence[bytes]]]:
    """What belongs together: some of ``paths`` (raw, relative to ``root``, there or not) and all their partners on the
    disk. The caller knows which ones came from the other machine as well. Two names are the same
    when ``rules`` or the file system say so. In the folder of a LevelDB each file belongs to all of them."""
    base = os.fsencode(root)
    folders: dict[bytes, list[bytes]] = {}
    for path in paths:
        folder, _, name = path.rpartition(b"/")
        folders.setdefault(folder, []).append(name)
    for folder, names in folders.items():
        where, up = os.path.join(base, folder) if folder else base, folder + b"/" if folder else b""
        here: list[bytes] | None = None
        with contextlib.suppress(OSError), os.scandir(where) as it:
            here = [entry.name for entry in it if not entry.is_dir(follow_symlinks=False)]
        if here is None or any(_ends(n, _ALL_ENDINGS) for n in (*here, *names)):
            for name, partner in _named_after(where, names, here, rules):
                if partner != name and not _idle(os.path.join(where, partner)):
                    yield (up + name,), (up + partner,)
        store = [up + n for n in names if _STORE_FILE.fullmatch(n)]
        if store and (
            _begins(os.path.join(where, b"CURRENT"), 9) == b"MANIFEST-"
            or any(_STORE_MARK.fullmatch(n) for n in here or ())
        ):
            yield store, [up + n for n in sorted(here or ()) if _STORE_FILE.fullmatch(n)]


def _named_after(
    where: bytes, names: Iterable[bytes], here: Iterable[bytes] | None, rules: PlatformRules
) -> Iterator[tuple[bytes, bytes]]:
    """``here``: the files of the folder ``where``, None when it cannot be listed."""
    alike: dict[str, list[bytes]] = {}
    for n in here or ():
        alike.setdefault(fold_key(os.fsdecode(n), _NO_CASE), []).append(n)
    for name in names:
        for partner in _partners(name):
            text = os.fsdecode(partner)
            near = alike.get(fold_key(text, _NO_CASE), [])
            found = [n for n in near if fold_key(os.fsdecode(n), rules) == fold_key(text, rules)]
            full = os.path.join(where, partner)
            if not found and (near or here is None) and os.path.lexists(full) and not os.path.isdir(full):
                found = [partner]  # a disk without upper and lower case is not always known as one
            yield from ((name, n) for n in found)
            log = next((n for n in (*found, name) if _ends(n, (b"-wal",))), None) if found else None
            if log is not None:
                shared = log[: -len(b"-wal")] + _SHARED
                if all(os.path.lexists(os.path.join(where, n)) for n in (log, shared)):
                    yield name, shared


def in_use(partner: bytes) -> bool:
    """Does ``beside`` name this file only because a program here has the database open? SQLite removes ``-wal`` and
    ``-shm`` when the last program closes it (sqlite.org/wal.html, 2.2). Such a program goes on with the files it has
    open, whatever takes their place, so it does not count that the other machine has this one too."""
    return partner.endswith(_SHARED)


def _half_copied(wal: bytes) -> bool:
    """Is a part of this write-ahead log in its database already, and another one not? Then the database alone cannot be
    read. The index beside the log says how far a checkpoint came (sqlite.org/walformat.html, 2.1: ``mxFrame``,
    ``nBackfill``, ``nBackfillAttempted``, in the byte order of the machine)."""
    if _begins(wal, 1) in (b"", None):
        return False
    said = []
    try:
        with open(wal[: -len(b"-wal")] + _SHARED, "rb", buffering=0) as fh:
            for at in (16, 96, 128):  # not in one go: Windows locks what lies between
                fh.seek(at)
                said.append(int.from_bytes(fh.read(4), sys.byteorder))
    except OSError:
        return True  # nobody can say
    last, done, tried = said
    return tried > 0 and done < last


def mark_unfinished(root: str | os.PathLike, names: dict[bytes, str]) -> None:
    """In the list of what the sender keeps back (``gitops.LeftOut``): the logs without which their database is half
    written, the journal of a transaction that is not over and a write-ahead log that was copied back in part."""
    base = os.fsencode(root)
    for name in names:
        path = os.path.join(base, name)
        journal = _ends(name, (b"-journal",)) and _begins(path, 1) not in (b"", b"\0", None)
        if journal or (_ends(name, (b"-wal",)) and _half_copied(path)):
            names[name] = UNFINISHED


def refuse_unfinished(paths: Iterable[bytes], left: Mapping[bytes, str], root: str | os.PathLike, *, kind: str) -> None:
    """``ConflictError`` when one of ``paths``, files here that something newer replaces, was sent without such a log:
    the version here can be read, the one that arrived cannot."""
    for path in paths:
        log = next((path + end for end in (b"-wal", b"-journal") if left.get(path + end) == UNFINISHED), None)
        if log is not None:
            raise ConflictError(
                f"the other machine sent {os.fsdecode(path)[:200]!r} half written: a program was working with it "
                f"there, and its log {os.fsdecode(log)[:200]!r} stayed there",
                kind=kind,
                path=str(root),
            )


def refusal(path: bytes, partner: bytes, root: str | os.PathLike, *, kind: str) -> ConflictError:
    mine, theirs = (repr(os.fsdecode(name)[:200]) for name in (partner, path))
    return ConflictError(
        f"{mine} of this machine lies beside {theirs}, which the other machine changed or deleted, and the two make "
        "one database",
        kind=kind,
        path=str(root),
    )
