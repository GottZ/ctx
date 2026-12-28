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
import errno
import os
import re
import signal
import stat
import struct
import sys
from collections.abc import Callable, Collection, Iterable, Iterator, Mapping, Sequence
from types import MappingProxyType

from .errors import ConflictError
from .paths import PlatformRules, fold_key

if sys.platform == "linux":
    import fcntl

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
_BESIDE = (*_ALL_ENDINGS, _SHARED)
Group = tuple[bytes, str]
"""What makes one database: ``groups``."""
_NO_CASE = PlatformRules(windows=False, case_insensitive=True)


def _partners(name: bytes) -> Iterator[bytes]:
    for endings in ENDINGS:
        for base in (name, *(name[: -len(end)] for end in endings if _ends(name, (end,)) and len(name) > len(end))):
            for partner in (base, *(base + end for end in endings)):
                if partner != name:
                    yield partner


def _ends(name: bytes, endings: tuple[bytes, ...]) -> bool:
    return name.lower().endswith(endings)


def _plain(path: str | bytes | os.PathLike, flags: int) -> int:
    """``opener`` for a file of a project: no link leads out of it, and a pipe with such a name keeps nobody waiting."""
    fd = os.open(path, flags | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0))
    if stat.S_ISREG(os.fstat(fd).st_mode):
        return fd
    os.close(fd)
    raise OSError(errno.EINVAL, "not a regular file")


def _begins(path: bytes, n: int) -> bytes | None:
    """The first ``n`` bytes of a regular file; None when there is none or it cannot be read."""
    try:
        with open(path, "rb", opener=_plain) as fh:
            return fh.read(n)
    except OSError:
        return None


def unreadable(path: bytes) -> bool:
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


Away = Mapping[bytes, str | bytes | os.PathLike]
_NOTHING: Away = MappingProxyType({})


def beside(
    root: str | os.PathLike, paths: Iterable[bytes], away: Away = _NOTHING
) -> Iterator[tuple[Sequence[bytes], Sequence[bytes]]]:
    """What belongs together: some of ``paths`` (raw, relative to ``root``, there or not) and all their partners on the
    disk. The caller knows which ones came from the other machine as well. Upper and lower case and the Unicode form
    make no difference: not every disk without them is known as one. In the folder of a LevelDB each file belongs to all
    of them. A file a program here is at work with (``in_use``) is its own partner. ``away``: where those of ``paths``
    are that have been taken out of the folder."""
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
        if store and _is_store(where, up, here or (), away):
            yield store, [up + n for n in sorted(here or ()) if _STORE_FILE.fullmatch(n)]


def _is_store(where: bytes, up: bytes, here: Iterable[bytes], away: Away) -> bool:
    """Is the folder ``where`` (``up``: its name in the project, with a slash) a LevelDB? ``here``: the files in it."""
    current = os.path.join(where, b"CURRENT")
    if not os.path.lexists(current):
        current = os.fsencode(away.get(up + b"CURRENT", current))
    if _begins(current, 9) == b"MANIFEST-" or unreadable(current):
        return True
    return any(_STORE_MARK.fullmatch(n) for n in here) or any(
        path.startswith(up) and _STORE_MARK.fullmatch(path[len(up) :]) for path in away
    )


def _named_after(where: bytes, names: Iterable[bytes], here: Iterable[bytes] | None) -> Iterator[tuple[bytes, bytes]]:
    """``here``: the files of the folder ``where``, None when it cannot be listed."""
    alike: dict[str, list[bytes]] = {}
    for n in here or ():
        alike.setdefault(fold_key(os.fsdecode(n), _NO_CASE), []).append(n)
    for name in names:
        needs = name[: -len(_SHARED)] + b"-wal" if name.endswith(_SHARED) else name[: -len(b"-journal")]
        if in_use(name) and all(os.path.isfile(os.path.join(where, n)) for n in (name, needs)):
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


Stamp = tuple[int, int, int]


@contextlib.contextmanager
def gone() -> Iterator[None]:
    """For what is only done with a file that is there: it may have gone, or its folder is something else by now, a file
    or a link that leads to itself. Every other error is one."""
    try:
        yield
    except OSError as exc:
        if exc.errno not in (errno.ENOENT, errno.ENOTDIR, errno.ELOOP):
            raise


def seen(path: str | bytes | os.PathLike, *, follow: bool = False) -> os.stat_result | None:
    """What lies at ``path``. None: nothing does, or can (a name that is too long for the disk). Every other error is
    one, and not a "no" as for ``os.path.lexists``: a folder that may not be entered, or a disk that does not answer."""
    try:
        return os.stat(path) if follow else os.lstat(path)
    except OSError as exc:
        if exc.errno not in (errno.ENOENT, errno.ENOTDIR, errno.ELOOP, errno.ENAMETOOLONG):
            raise
        return None


def there(path: str | bytes | os.PathLike) -> bool:
    return seen(path) is not None


def is_folder(path: str | bytes | os.PathLike, *, follow: bool = False) -> bool:
    found = seen(path, follow=follow)
    return found is not None and stat.S_ISDIR(found.st_mode)


def make_folders(path: str | bytes | os.PathLike, mode: int = 0o777) -> None:
    """``os.makedirs`` takes one that is there for a file when it may not look at it by then: ``PermissionError``."""
    try:
        os.makedirs(path, mode, exist_ok=True)
    except FileExistsError:
        if not is_folder(path, follow=True):
            raise


def stamp(path: str | bytes | os.PathLike) -> Stamp | None:
    """Size, time and inode of a file; None when there is none (``gone``): a program has just ended its transaction."""
    with gone():
        st = os.lstat(path)
        return st.st_size, st.st_mtime_ns, st.st_ino
    return None


def made(path: str | bytes | os.PathLike) -> int:
    """When a file, or a link, was made, in ns. Linux gives the inode of a file that is gone to the next one, on ext4 at
    once; this time tells the two apart, and no move, no second name and no program that writes to the file changes it.
    0: the file system does not say it, or the system gives no inode away again (NTFS, APFS; and NTFS gives a file that
    takes the name of another one the time of that one)."""
    if sys.platform != "linux":
        return 0
    try:
        import ctypes

        statx = ctypes.CDLL(None).statx
    except (ImportError, AttributeError, OSError, TypeError):
        return 0
    buf, birth = ctypes.create_string_buffer(256), 0x800  # AT_FDCWD, AT_SYMLINK_NOFOLLOW, STATX_BTIME; stx_btime at 80
    if statx(-100, os.fsencode(path), 0x100, birth, buf) or not struct.unpack_from("I", buf)[0] & birth:
        return 0
    seconds, ns = struct.unpack_from("qI", buf, 80)
    return seconds * 10**9 + ns


def stamps(root: str | os.PathLike, paths: Iterable[bytes]) -> set[Stamp | None]:
    """Of everything that lies beside ``paths`` now: what ``strangers`` takes for known afterwards."""
    base = os.fsencode(root)
    return {stamp(os.path.join(base, p)) for _, partners in beside(root, paths) for p in partners} - {None}


def strangers(
    root: str | os.PathLike,
    paths: Iterable[bytes],
    known: Collection[Stamp | None],
    away: Away = _NOTHING,
    ours: Callable[[bytes], bool] = lambda partner: False,
) -> dict[bytes, bytes]:
    """Those of ``paths`` with a partner that is not one of ``known``, and that partner: a program has written to that
    database since. ``away`` as in ``beside``. ``ours``: is that partner, which is not one of them, a copy the caller
    has made?"""
    base, found = os.fsencode(root), dict[bytes, bytes]()
    for some, partners in beside(root, sorted(paths), away):
        since = next((p for p in partners if stamp(os.path.join(base, p)) not in known and not ours(p)), None)
        if since is not None:
            found = dict.fromkeys(some, since) | found
    return found


def is_database(path: str | bytes | os.PathLike) -> bool:
    """By its first bytes: SQLite, or DuckDB (duckdb.org/docs/stable/internals/storage). One that is encrypted cannot
    be told from other files."""
    head = _begins(os.fsencode(path), 16) or b""
    return head == b"SQLite format 3\0" or head[8:12] == b"DUCK"


def databases(root: str | os.PathLike, group: Mapping[bytes, Group]) -> set[bytes]:
    """Those of the paths of ``group`` (``groups``) that belong to a database, by their names (a file and its log, here
    or on the way) or because one of them is one."""
    base, found = os.fsencode(root), set[Group]()
    first = {one for path, one in group.items() if order(path)}
    for path, one in group.items():
        full = os.path.join(base, path)
        part = (os.path.lexists(full) or one in first) and (not one[1] or _ends(path, _BESIDE))
        if part or is_database(full):
            found.add(one)
    return {path for path, one in group.items() if one in found}


def at_work(root: str | os.PathLike, paths: Collection[bytes]) -> Iterator[bytes]:
    """Those of ``paths`` a program holds a lock on with which it writes, whether a file beside them shows it or not:
    SQLite in a transaction, and between two of them with ``locking_mode=exclusive`` (sqlite.org/lockingv3.html), DuckDB
    as long as it is open, LevelDB and RocksDB on the ``LOCK`` of their folder. Such a program goes on with the file it
    has open, whatever takes its place, and is not told. Also a database that only lies open (``in_hand``)."""
    base, stores = os.fsencode(root), dict[bytes, bool]()
    for path in sorted(paths):
        folder, _, name = path.rpartition(b"/")
        if _STORE_FILE.fullmatch(name) and folder not in stores:
            stores[folder] = locked(os.path.join(base, folder, b"LOCK"))
        full, log = os.path.join(base, path), any(path + end in paths for end in _ALL_ENDINGS)
        if (_STORE_FILE.fullmatch(name) and stores[folder]) or in_hand(path, full, full, log):
            yield path


_FLOCK = "hhqqi4x"
"""``struct flock`` of 64-bit Linux: type, whence, start, length, process."""
_OFD_GETLK = 36
"""``F_OFD_GETLK`` (``linux/fcntl.h``). A Python built with older headers does not have it by name."""


def locked(path: str | bytes | os.PathLike, *, reading: bool = False) -> bool:
    """Does a program hold a lock to write on this file, or with ``reading`` any lock? One that has a SQLite database
    open in WAL mode keeps one to read. The question takes no lock (``F_OFD_GETLK``). Only 64-bit Linux answers;
    everywhere else, and where the file cannot be opened, this is False."""
    if sys.platform != "linux" or sys.maxsize < 2**32:
        return False
    ask = struct.pack(_FLOCK, fcntl.F_WRLCK if reading else fcntl.F_RDLCK, os.SEEK_SET, 0, 0, 0)
    try:
        with open(path, "rb", buffering=0, opener=_plain) as fh:
            said = fcntl.fcntl(fh, _OFD_GETLK, ask)
    except OSError:
        return False
    return struct.unpack(_FLOCK, said)[0] != fcntl.F_UNLCK


_SETLEASE, _SETSIG = 1024, 10
"""``F_SETLEASE``, ``F_SETSIG`` (``linux/fcntl.h``, ``asm-generic/fcntl.h``)"""


def still_open(path: str | bytes | os.PathLike) -> bool:
    """Does a program have this file open to write, whether it locks it or not? A lease that lets nobody else write
    (``F_SETLEASE``) is only given when nobody has. It is handed back at once; a program that opens the file in that
    moment waits for it, and the signal that tells the plugin so is one that does nothing. False where the system does
    not say (not Linux, a file of somebody else)."""
    if sys.platform != "linux":
        return False
    try:
        with open(path, "rb", buffering=0, opener=_plain) as fh:
            fcntl.fcntl(fh, _SETSIG, signal.SIGURG)
            fcntl.fcntl(fh, _SETLEASE, fcntl.F_RDLCK)
            fcntl.fcntl(fh, _SETLEASE, fcntl.F_UNLCK)
    except OSError as exc:
        return exc.errno == errno.EAGAIN
    return False


def groups(root: str | os.PathLike, paths: Iterable[bytes], away: Away = _NOTHING) -> dict[bytes, Group]:
    """What each of ``paths`` is one thing with: its folder and the name of the database in it (none for LevelDB: there
    it is the folder). For any other file that is the file itself. ``away`` as in ``beside``."""
    base, stores, found = os.fsencode(root), dict[bytes, bool](), dict[bytes, Group]()
    for path in paths:
        folder, _, name = path.rpartition(b"/")
        if _STORE_FILE.fullmatch(name):
            if folder not in stores:
                where = os.path.join(base, folder)
                here = os.listdir(where) if os.path.isdir(where) else ()
                stores[folder] = _is_store(where, folder + b"/" if folder else b"", here, away)
            if stores[folder]:
                found[path] = folder, ""
                continue
        end = max((e for e in _BESIDE if _ends(name, (e,)) and len(name) > len(e)), key=len, default=b"")
        found[path] = folder, fold_key(os.fsdecode(name[: len(name) - len(end)]), _NO_CASE)
    return found


def order(path: bytes) -> int:
    """1 for the file a program opens first (the database; ``CURRENT``), 0 for what belongs to it. ``exchange`` moves
    them so that a program that opens the database in between finds it whole or not at all."""
    name = path.rpartition(b"/")[2]
    if name == b"CURRENT" or _STORE_MARK.fullmatch(name):
        return 1
    return 0 if _ends(name, _BESIDE) or _STORE_FILE.fullmatch(name) else 1


def ending(path: bytes) -> bytes:
    """What the name of a file adds to the one of its database. A copy that keeps it can be opened with its database."""
    name = path.rpartition(b"/")[2]
    return max((name[-len(e) :] for e in _BESIDE if _ends(name, (e,)) and len(name) > len(e)), key=len, default=b"")


def in_hand(path: bytes, place: bytes, now: bytes, log: bool) -> bool:
    """Does a program have the database ``path`` open, whose place is ``place`` and that is at ``now`` at the moment?
    One that only lies open counts too: SQLite looks for the log by its name when it reads for the first time, and that
    may be after the return, beside another version. ``log``: it has one, so it is a database whatever its first bytes
    are. And an empty file is one that is about to be made."""
    name = path.rpartition(b"/")[2]
    store = name == b"CURRENT" or _STORE_MARK.fullmatch(name)
    if locked(now) or (store and locked(os.path.join(os.path.dirname(place), b"LOCK"))):
        return True
    return still_open(now) and (log or is_database(now) or _begins(now, 1) == b"")


def _half_copied(wal: bytes) -> bool:
    """Is a part of this write-ahead log in its database already, and another one not? Then the database alone cannot be
    read. The index beside the log says how far a checkpoint came (sqlite.org/walformat.html, 2.1: ``mxFrame``,
    ``nBackfill``, ``nBackfillAttempted``, in the byte order of the machine) once it is filled (``isInit``): it does not
    outlast a power failure."""
    if _begins(wal, 1) in (b"", None):
        return unreadable(wal)
    said = []
    try:
        with open(wal[: -len(b"-wal")] + _SHARED, "rb", buffering=0, opener=_plain) as fh:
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
        journal = _ends(name, (b"-journal",)) and (_begins(path, 1) not in (b"", b"\0", None) or unreadable(path))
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
