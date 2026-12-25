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


def _unreadable(path: bytes) -> bool:
    """A regular file that cannot be read: nobody can say what is in it."""
    return os.path.isfile(path) and _begins(path, 1) is None


def _idle(path: bytes) -> bool:
    """Is this a rollback journal of a transaction that is over? With ``journal_mode`` ``TRUNCATE`` or ``PERSIST`` it
    stays beside the database for good, empty or with a header of zeros. All 28 bytes of it: in a transaction that has
    not written to the database yet, only the first 12 are zeros (``writeJournalHdr`` and ``zeroJournalHdr`` in SQLite's
    ``pager.c``). An empty ``-wal`` says nothing: with ``locking_mode=exclusive`` a program can be in the middle of a
    transaction beside it, without a ``-shm``."""
    head = _begins(path, 28) if _ends(path, (b"-journal",)) else None
    return head is not None and not head.strip(b"\0")


def beside(root: str | os.PathLike, paths: Iterable[bytes]) -> Iterator[tuple[Sequence[bytes], Sequence[bytes]]]:
    """What belongs together: some of ``paths`` (raw, relative to ``root``, there or not) and all their partners on the
    disk. The caller knows which ones came from the other machine as well. Upper and lower case and the Unicode form
    make no difference: not every disk without them is known as one. In the folder of a LevelDB each file belongs to all
    of them. A file a program here is at work with (``in_use``) is its own partner."""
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
            for name, partner in _named_after(where, names, here):
                if (partner != name or in_use(name)) and not _idle(os.path.join(where, partner)):
                    yield (up + name,), (up + partner,)
        store = [up + n for n in names if _STORE_FILE.fullmatch(n)]
        current = os.path.join(where, b"CURRENT")
        if store and (
            _begins(current, 9) == b"MANIFEST-"
            or _unreadable(current)
            or any(_STORE_MARK.fullmatch(n) for n in here or ())
        ):
            yield store, [up + n for n in sorted(here or ()) if _STORE_FILE.fullmatch(n)]


def _named_after(where: bytes, names: Iterable[bytes], here: Iterable[bytes] | None) -> Iterator[tuple[bytes, bytes]]:
    """``here``: the files of the folder ``where``, None when it cannot be listed."""
    alike: dict[str, list[bytes]] = {}
    for n in here or ():
        alike.setdefault(fold_key(os.fsdecode(n), _NO_CASE), []).append(n)
    for name in names:
        needs = name[: -len(_SHARED)] + b"-wal" if name.endswith(_SHARED) else name
        if in_use(name) and all(os.path.lexists(os.path.join(where, n)) for n in (name, needs)):
            yield name, name
        for partner in _partners(name):
            full = os.path.join(where, partner)
            if here is not None:
                found = alike.get(fold_key(os.fsdecode(partner), _NO_CASE), [])
            else:
                found = [partner] if os.path.lexists(full) and not os.path.isdir(full) else []
            yield from ((name, n) for n in found)
            log = next((n for n in (*found, name) if _ends(n, (b"-wal",))), None) if found else None
            if log is not None:
                shared = log[: -len(b"-wal")] + _SHARED
                if all(os.path.lexists(os.path.join(where, n)) for n in (log, shared)):
                    yield name, shared


def in_use(partner: bytes) -> bool:
    """Does ``beside`` name this file only because a program here is at work with the database? SQLite removes ``-wal``
    and ``-shm`` when the last program closes it (sqlite.org/wal.html, 2.2), and a journal is over with its transaction
    (``_idle``). Such a program goes on with the files it has open, whatever takes their place, so it does not count
    that the other machine has this one too."""
    return partner.endswith(_SHARED) or _ends(partner, (b"-journal",))


def _half_copied(wal: bytes) -> bool:
    """Is a part of this write-ahead log in its database already, and another one not? Then the database alone cannot be
    read. The index beside the log says how far a checkpoint came (sqlite.org/walformat.html, 2.1: ``mxFrame``,
    ``nBackfill``, ``nBackfillAttempted``, in the byte order of the machine) once it is filled (``isInit``): it does not
    outlast a power failure."""
    if _begins(wal, 1) in (b"", None):
        return _unreadable(wal)
    said = []
    try:
        with open(wal[: -len(b"-wal")] + _SHARED, "rb", buffering=0) as fh:
            for at in (12, 16, 96, 128):  # not in one go: Windows locks what lies between
                fh.seek(at)
                said.append(fh.read(4))
    except OSError:
        said = []
    if [len(part) for part in said] != [4, 4, 4, 4] or not said[0][0]:
        return True  # nobody can say
    last, done, tried = (int.from_bytes(part, sys.byteorder) for part in said[1:])
    return tried > 0 and done < last


def mark_unfinished(root: str | os.PathLike, names: dict[bytes, str]) -> None:
    """In the list of what the sender keeps back (``gitops.LeftOut``): the logs without which their database is half
    written, the journal of a transaction that is not over and a write-ahead log that was copied back in part."""
    base = os.fsencode(root)
    for name in names:
        path = os.path.join(base, name)
        # the magic number is there before anything is written to the database (``syncJournal`` in ``pager.c``)
        journal = _ends(name, (b"-journal",)) and (_begins(path, 1) not in (b"", b"\0", None) or _unreadable(path))
        if journal or (_ends(name, (b"-wal",)) and _half_copied(path)):
            names[name] = UNFINISHED


def refuse_unfinished(paths: Iterable[bytes], left: Mapping[bytes, str], root: str | os.PathLike, *, kind: str) -> None:
    """``ConflictError`` when one of ``paths``, files here that something newer replaces, was sent without such a log:
    the version here can be read, the one that arrived cannot. In other letters too: a log is named as the program named
    its database, not as the disk does."""
    logs = {fold_key(os.fsdecode(name), _NO_CASE): name for name, why in left.items() if why == UNFINISHED}
    for path in paths if logs else ():
        key = fold_key(os.fsdecode(path), _NO_CASE)
        log = next((logs[key + end] for end in ("-wal", "-journal") if key + end in logs), None)
        if log is not None:
            raise ConflictError(
                f"the other machine sent {os.fsdecode(path)[:200]!r} half written: a program was working with it "
                f"there, and its log {os.fsdecode(log)[:200]!r} stayed there",
                kind=kind,
                path=str(root),
            )


def refusal(path: bytes, partner: bytes, root: str | os.PathLike, *, kind: str) -> ConflictError:
    mine, theirs = (repr(os.fsdecode(name)[:200]) for name in (partner, path))
    what = f"{mine} of this machine lies beside {theirs}, which the other machine changed or deleted, and the two make "
    if path == partner:
        what = f"the other machine changed or deleted {mine}, and a program on this machine is at work with it: it is "
    return ConflictError(
        what + "one database",
        kind=kind,
        path=str(root),
    )
