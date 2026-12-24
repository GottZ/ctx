"""What a check looked at, and whether it is still the same: the signatures by which a check's result is reused.

The checker's process (:mod:`.checker`) notes every path the check opens, lists or asks the system about (:func:`noting`),
with the path's signature from just before the check first touched it. The result holds while every one of those paths has
the signature it had (:meth:`Seen.same`): a change made after the check read a path, or while it ran, shows. A list of
paths kept by hand would miss what a newer Hermes reads (a cache, an administrator's file, a folder of its own).

A signature is what ``stat`` says (:func:`sign`), never the content. A folder that was listed is compared by the names and
kinds of its entries where its times moved: Hermes writes temporary files into a home's folders at every turn, and one that
came and went changes nothing the check saw. A file changed so shortly before the check read it that a second change could
carry the same times (:data:`TICK`) makes the result one for the caller that asked, not for the next one.

Left out are the interpreter's and Hermes' own files (the running gateway keeps the code it loaded, a new process starts
without a result), the system's virtual folders, and the plugin's own data, which its caller reads itself.
"""

from __future__ import annotations

import contextlib
import hashlib
import os
import stat
import sys
import threading
import time
from typing import Any, Iterable, Iterator, Optional

from .. import hermes_api

# The coarsest times a file system the plugin can meet keeps (FAT: two seconds): two changes of one file within them can
# leave one and the same signature.
TICK = 2.0
MOST = hermes_api.HOME_ENTRIES
_MORE = "more"
_VIRTUAL = ("/proc", "/sys", "/dev")
_stat, _lstat, _scandir = os.stat, os.lstat, os.scandir


def sign(path: Any) -> Any:
    """A path's signature: ``None`` where nothing is, the error's name where it cannot be looked at, else its inode, mode,
    size and times; a link's own inode and what it leads to. A folder has no size and times here (those are
    :func:`listing`'s), nor has an empty file its times: what it holds is known, and Hermes' lock files, all of them empty,
    get new ones whenever somebody takes the lock, the check itself included."""
    try:
        st = _lstat(path)
        link = [st.st_ino] if stat.S_ISLNK(st.st_mode) else []
        if link:
            st = _stat(path)
    except (FileNotFoundError, NotADirectoryError):
        return None
    except (OSError, ValueError) as exc:
        return type(exc).__name__
    if stat.S_ISDIR(st.st_mode) or (stat.S_ISREG(st.st_mode) and not st.st_size):
        return [st.st_ino, st.st_mode, *link]
    return [st.st_ino, st.st_mode, st.st_size, st.st_mtime_ns, st.st_ctime_ns, *link]


def _times(path: Any) -> Any:
    try:
        st = _stat(path)
    except (OSError, ValueError) as exc:
        return type(exc).__name__
    return [st.st_mtime_ns, st.st_ctime_ns]


def listing(folder: Any, large: Optional[dict[str, bool]] = None) -> str:
    """A hash of the names of a folder's entries with their kinds, a link with the kind of what it leads to; of a folder with
    more than :data:`MOST` entries only that (:data:`_MORE`), which says nothing of what is in it. ``large``
    gets, for each ``.json`` file in it, whether it is larger than what Hermes may read of one: the look takes that from the
    listing (``hermes_api._state_kind``), and nobody opens the file."""
    rows: list[bytes] = []
    try:
        with _scandir(folder) as found:
            for entry in found:
                if len(rows) >= MOST:
                    return _MORE
                path = os.path.join(folder, entry.name)
                if entry.is_symlink():
                    kind = "l" + _kind(path)
                else:
                    kind = "d" if entry.is_dir(follow_symlinks=False) else "f" if entry.is_file(follow_symlinks=False) \
                        else _kind(path)
                if large is not None and entry.name.endswith(".json"):
                    large[path] = _large(path)
                rows.append(os.fsencode(entry.name) + b"\0" + kind.encode())
    except OSError as exc:
        return type(exc).__name__
    return hashlib.blake2b(b"\0\0".join(sorted(rows)), digest_size=16).hexdigest()


def _kind(path: str) -> str:
    try:
        return str(stat.S_IFMT(_stat(path).st_mode))
    except OSError as exc:
        return type(exc).__name__


def _large(path: str) -> bool:
    try:
        return _stat(path).st_size > hermes_api.HOME_READ_BYTES
    except OSError:
        return False


class Seen:
    """The paths of one check with their signatures; ``fresh``: one of the files had changed within :data:`TICK`."""

    def __init__(self, paths: dict[str, Any], folders: dict[str, list], large: dict[str, bool], fresh: bool) -> None:
        self.paths, self.folders, self.large, self.fresh = paths, folders, large, fresh

    def same(self) -> bool:
        """Whether nothing the check looked at has changed since (and :attr:`fresh` does not forbid to say so)."""
        if self.fresh:
            return False
        for path, signature in self.paths.items():
            if sign(path) != signature:
                return False
        for path, large in self.large.items():
            if _large(path) != large:
                return False
        for path, noted in self.folders.items():
            times = _times(path)
            if noted[0] is None or noted[0] != times:
                now = listing(path)
                if now != noted[1] or now == _MORE:
                    return False
                noted[0] = None if _young(times) else times       # moved, and holds what it held
        return True

    def plain(self) -> dict[str, Any]:
        return {"paths": self.paths, "folders": self.folders, "large": self.large, "fresh": self.fresh}

    @classmethod
    def of(cls, plain: dict[str, Any]) -> "Seen":
        return cls(dict(plain["paths"]), {k: list(v) for k, v in plain["folders"].items()}, dict(plain["large"]),
                   bool(plain["fresh"]))


def _young(times: Any) -> bool:
    """Whether one of ``times`` is now, give or take :data:`TICK`. One further in the future was set by hand, which the time
    the system keeps beside it shows."""
    near, now = int(TICK * 1e9), time.time_ns()
    return isinstance(times, list) and any(now - near < t < now + near for t in times)


class Notes:
    def __init__(self, leave_out: Iterable[str]) -> None:
        self.paths: dict[str, Any] = {}
        self.folders: dict[str, list] = {}
        self.large: dict[str, bool] = {}
        self.fresh = False
        self.leave_out = tuple(os.path.join(p, "") for p in {os.path.abspath(p) for p in (*leave_out, *_VIRTUAL)})

    def note(self, path: Any, listed: bool = False) -> None:
        try:
            path = os.fsdecode(path)
        except TypeError:                     # a descriptor, or nothing
            return
        # not normalised: what "link/.." is the system knows, the text of the path does not
        path = os.path.join(os.getcwd(), path) if path else os.getcwd()
        if path in self.paths and not (listed and path not in self.folders):
            return
        if os.path.join(path, "").startswith(self.leave_out) and os.pardir not in path.split(os.sep):
            return
        if path not in self.paths:
            signature = self.paths[path] = sign(path)
            if isinstance(signature, list) and len(signature) >= 5 and _young(signature[3:5]):
                self.fresh = True
        if listed and path not in self.folders:
            times = _times(path)
            self.folders[path] = [None if _young(times) else times, listing(path, self.large)]

    def seen(self) -> Seen:
        return Seen(self.paths, self.folders, self.large, self.fresh)


_NOTES: Optional[Notes] = None
_INSIDE = threading.local()       # what noting itself asks for is no part of the check; Hermes loads plugins in threads
_HOOKED = False


def _note(path: Any, listed: bool = False) -> None:
    notes = _NOTES
    if notes is None or getattr(_INSIDE, "now", False):
        return
    _INSIDE.now = True
    try:
        notes.note(path, listed)
    finally:
        _INSIDE.now = False


def _hook(event: str, args: tuple) -> None:
    if _NOTES is not None and event in ("open", "os.listdir", "os.scandir"):
        target = args[0] if args else None
        _note("." if target is None else target, listed=event != "open")


def _asked(real: Any) -> Any:
    def ask(path: Any, *args: Any, **kwargs: Any) -> Any:
        if kwargs.get("dir_fd") is None:
            _note(path)
        return real(path, *args, **kwargs)

    return ask


_ASKS = ("stat", "lstat", "access", "readlink")


@contextlib.contextmanager
def noting(leave_out: Iterable[str]) -> Iterator[Notes]:
    """Note what this process looks at inside the block, in any thread. The calls of :data:`_ASKS` have no audit event, so
    their names in :mod:`os` are replaced for the block's time; this belongs into a process that does one check at a time."""
    global _HOOKED, _NOTES
    if not _HOOKED:
        sys.addaudithook(_hook)
        _HOOKED = True
    real = {name: getattr(os, name) for name in _ASKS}
    for name in _ASKS:
        setattr(os, name, _asked(real[name]))
    _NOTES = Notes(leave_out)
    try:
        yield _NOTES
    finally:
        _NOTES = None
        for name in _ASKS:
            setattr(os, name, real[name])
