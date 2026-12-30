"""The folder a handover makes for a project where none was, and how it goes away again.

PREPARE builds the project in a folder beside its place and writes down what it has put there (``lay``). c1 renames
that folder to its place, where somebody can work in it at once. So the undo takes it away only when it still holds just
that, by content, and it is looked at once more before anything in it is deleted (``undo``, ``drop``). Anything else in
it is somebody's: then the whole folder stays, or goes back to its place, and the user is told what is in it.
"""

from __future__ import annotations

import base64
import contextlib
import errno
import hashlib
import itertools
import json
import os
import re
import secrets
import stat
import time
from collections.abc import Callable, Iterator, Mapping
from dataclasses import dataclass, field
from functools import cached_property
from pathlib import Path
from typing import Protocol

from . import companions
from .errors import Cancelled

_COARSE_NS = 2 * 10**9  # FAT keeps times in steps of two seconds, and no file system in coarser ones
_NEW, _CHANGED, _GONE, _SHUT = "new", "changed", "deleted", "Hermes may not read or change it"
_GIT = b".git"
_BY_FOLDER = os.open in os.supports_dir_fd  # not on Windows
_LINK = (errno.ENOTDIR, errno.ELOOP)
_FOLDER = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)
_FILE = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_BINARY", 0)
_LAST = b".ctxh-gone"
_MARK = re.compile(r"([0-9a-f]{16})?")  # as it is drawn, or none: a list of 0.1.22
_JUST_MADE = (-1, -1)
_OURS = 0o700
"""The permissions of that folder. Without a mark in its name nothing else tells it from an empty one of somebody's."""
_HELD = re.compile(r"([0-9a-f]{64}|sha1:[0-9a-f]{40}|sha256:[0-9a-f]{64})?")
"""What a ``Laid`` says of a file (``_read``); empty: it was written to while it was read."""

Entry = tuple[str, int | None, int, str]
"""``dir``, ``link`` or ``file``, permissions (None: not known), size, and content: sha256, or where a link leads."""
Stamp = tuple[int, int, int, int, int]
Seen = dict[bytes, tuple[Stamp, str]]
"""What each file held when it was read, and its stamp then."""
Listing = Callable[[Path], str]
"""What git has staged in a repository. ``git status`` may write ``.git/index`` anew, and that is no change."""
Tell = Callable[[str, Path], None]
"""Gets what the user has to know of a new folder, and where that folder is then."""


@dataclass(frozen=True)
class Laid:
    """What a handover has put into a new folder: every file, link and folder, by its name below that folder (with ``/``
    on every system)."""

    entries: Mapping[bytes, Entry] = field(default_factory=dict)
    staged: str | None = None
    """A repository's ``Listing``."""
    mark: str = ""
    """Drawn when the folder was prepared, for ``last``. Empty: 0.1.22 has prepared it."""
    which: tuple[int, int] | None = None
    """The folder itself: its inode, and when it was made (``companions.made``). None: 0.1.22 has prepared it."""

    @cached_property
    def last(self) -> bytes:
        """The folder for the last look: a name that nothing of the project has, also not on a disk that takes ``A`` and
        ``a`` for the same. After a process died it is the same again, and with ``mark`` in it nobody else has made that
        folder: which one it is could only be written down when it is there, and a process can die in between."""
        taken = {rel.lower() for rel in self.entries if b"/" not in rel}
        first = _LAST + b"-" + self.mark.encode("ascii") if self.mark else _LAST
        names = itertools.chain([first], (first + b"-%d" % n for n in itertools.count(2)))
        return next(name for name in names if name not in taken)


class State(Protocol):
    """What this module reads of ``TreeApplyState`` and ``GitApplyState``."""

    @property
    def dest(self) -> Path: ...
    @property
    def partial(self) -> Path | None: ...
    @property
    def fallback(self) -> Path | None: ...


def lay(
    root: Path,
    known: Mapping[bytes, str] | None = None,
    *,
    staged: str | None = None,
    git: str = "",
    cancelled: Callable[[], bool] = lambda: False,
) -> Laid:
    """Write down what is in ``root``. ``known``: sha256 of files that need not be read again. ``git``: the hash of a
    repository. Its packs end with their own (git has just checked it), so nobody waits here until they are read."""
    entries: dict[bytes, Entry] = {}
    with contextlib.closing(_Held(root)) as held:
        for rel, st, path, at in _walk(held, entries):
            if cancelled():
                raise Cancelled("cancelled while writing files")
            what = _kind(st)
            content = ""
            if what == "file":
                content = (known or {}).get(rel) or (git and _own_hash(path, rel, git, at)) or _read(path, st, at=at)
            elif what == "link":
                content = os.fsdecode(os.readlink(path, dir_fd=at))
            entries[rel] = (what, _mode(st), st.st_size if what == "file" else 0, content)
        return Laid(entries, staged, secrets.token_hex(8), _number(held))  # short: Windows has paths of 260 characters


def keep(laid: Laid, record: Path | None) -> Laid | Path:
    """What a state carries: ``record``, when there is one. A journal has every state of a job, and a list is long."""
    return write(record, laid) if record is not None else laid


def write(record: Path, laid: Laid) -> Path:
    """The file is there whole or not at all."""
    record.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    part = record.with_name(record.name + ".part")
    fd = os.open(part, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0), 0o600)
    with open(fd, "w", encoding="ascii") as fh:
        fh.write(json.dumps(_plain(laid)))
        fh.flush()
        os.fsync(fd)
    os.replace(part, record)
    return record


def read(laid: Laid | Path | None) -> Laid | None:
    """None: nobody knows. A list that is damaged says nothing, whatever is wrong in it."""
    if not isinstance(laid, Path):
        return laid
    try:
        return _laid(json.loads(laid.read_text(encoding="ascii")))
    except (OSError, ValueError, TypeError, KeyError, AttributeError, RecursionError):
        return None


def _text_of(name: bytes) -> str:
    with contextlib.suppress(UnicodeDecodeError):
        if not (text := name.decode("utf-8")).startswith("b64:"):
            return text
    return "b64:" + base64.b64encode(name).decode("ascii")


def _name(key: str) -> bytes:
    return base64.b64decode(key[4:], validate=True) if key.startswith("b64:") else key.encode("utf-8")


def _plain(laid: Laid) -> dict:
    entries = {_text_of(rel): list(e) for rel, e in laid.entries.items()}
    return {"staged": laid.staged, "mark": laid.mark, "which": laid.which, "entries": entries}


def _laid(data: dict) -> Laid:
    """``ValueError`` and the like for anything ``_plain`` does not write."""
    staged, mark, which = data["staged"], data.get("mark", ""), data.get("which")
    if not isinstance(staged, str | None):
        raise ValueError("no hash")
    if not _MARK.fullmatch(mark) or (which is not None and [type(n) for n in which] != [int, int]):
        raise ValueError("no folder")
    entries = {_below(key): _entry(*e) for key, e in data["entries"].items()}
    return Laid(entries, staged, mark, which and (which[0], which[1]))


def _below(key: str) -> bytes:
    """A name that stays below the folder."""
    name = _name(key).replace(os.fsencode(os.sep), b"/")  # 0.1.22 wrote it with the one of the system
    if b"\0" in name or not {b"", b".", b".."}.isdisjoint(name.split(b"/")):
        raise ValueError("no name")
    return name


def _entry(what: str, mode: int | None, size: int, held: str) -> Entry:
    if type(size) is not int or type(mode) not in (int, type(None)) or not isinstance(held, str):
        raise ValueError("no entry")
    if what not in ("dir", "link", "file", "other") or (what == "file" and not _HELD.fullmatch(held)):
        raise ValueError("no entry")
    return what, mode, size, held


def to_dict(laid: Laid | Path | None) -> dict | None:
    """For the snapshot of a state."""
    return {"record": _text_of(os.fsencode(laid))} if isinstance(laid, Path) else laid and _plain(laid)


def from_dict(data: dict | None) -> Laid | Path | None:
    if not data:
        return None
    return Path(os.fsdecode(_name(data["record"]))) if "record" in data else _laid(data)


# ---------------------------------------------------------------------------------------------------------
# Looking
# ---------------------------------------------------------------------------------------------------------


@dataclass
class _Open:
    """A folder that is held open: the folder itself, wherever it is by now."""

    at: int | None
    """Its descriptor, for a name in it; None (Windows, which has none of that): ``before`` is its path."""
    before: bytes
    way: list[tuple[bytes, int | None, tuple[int, int]]]
    """How it was reached: each folder on the way, the one it is in, and which one it was."""

    def here(self) -> bool:
        """Is it still where it was reached? Somebody can have moved it away, and put a link there."""
        try:
            return all(_which(os.lstat(name, dir_fd=above)) == which for name, above, which in self.way)
        except (FileNotFoundError, NotADirectoryError):
            return False

    def names(self) -> list[bytes]:
        return sorted(map(os.fsencode, os.listdir(self.before or self.at)))


def _join(rel: bytes, name: bytes) -> bytes:
    """The name of what is in the folder ``rel``, with ``/`` also where the system has another separator: every folder
    on the way is opened, or looked at, by itself (``_Held.folder``)."""
    return rel + b"/" + name if rel else name


def _which(st: os.stat_result) -> tuple[int, int]:
    return st.st_dev, st.st_ino


def _step(name: bytes, above: int | None) -> tuple[int | None, tuple[int, int]]:
    """Open one folder; ``NotADirectoryError`` (or ``ELOOP``) when it is a link by now."""
    if _BY_FOLDER:
        fd = os.open(name, _FOLDER, dir_fd=above)
        return fd, _which(os.fstat(fd))
    st = os.lstat(name)
    if not stat.S_ISDIR(st.st_mode):
        raise NotADirectoryError(errno.ENOTDIR, "no folder any more", os.fsdecode(name))
    return None, _which(st)


class _Held:
    """The folder that is looked at and deleted, open all the time. What is below it is reached from it one folder after
    the other, never by a path, and no link is followed: nothing outside of it is ever read or deleted."""

    def __init__(self, path: Path):
        self.path = path
        self.top, self.which = _step(os.fsencode(path), None)
        self.last: tuple[int, int] | None = None
        """The folder for the last look that ``_delete`` has made in it."""

    def close(self) -> None:
        if self.top is not None:
            os.close(self.top)

    def is_at(self, path: Path) -> bool:
        """``PermissionError`` when nobody can say so."""
        st = companions.seen(path)
        return st is not None and stat.S_ISDIR(st.st_mode) and _which(st) == self.which

    @contextlib.contextmanager
    def folder(self, rel: bytes, *, way_open: bool = False) -> Iterator[_Open]:
        """``way_open``: for ``_Open.here``; each folder on the way takes a descriptor then."""
        path = os.fsencode(self.path)
        way: list[tuple[bytes, int | None, tuple[int, int]]] = [(path, None, self.which)]
        opened: list[int] = []
        at = self.top
        if at is None and _step(path, None)[1] != self.which:
            raise NotADirectoryError(errno.ENOTDIR, "another folder by now", os.fsdecode(path))
        try:
            for part in rel.split(b"/") if rel else ():
                path += os.fsencode(os.sep) + part
                name = part if _BY_FOLDER else path
                below, which = _step(name, at)
                if below is not None:
                    opened.append(below)
                if way_open:
                    way.append((name, at, which))
                elif len(opened) > 1:
                    os.close(opened.pop(0))
                at = below
            yield _Open(at, b"" if _BY_FOLDER else path + os.fsencode(os.sep), way)
        finally:
            for fd in opened:
                os.close(fd)


def _number(held: _Held) -> tuple[int, int]:
    """Which folder it is. The inode alone does not say so: that of a folder that is gone can be the next one's."""
    return held.which[1], companions.made(held.path)


def _prepared(held: _Held, laid: Laid) -> bool:
    """Is it the folder the handover had prepared?"""
    if laid.which is None:
        return True
    (inode, made), (was, made_then) = _number(held), laid.which
    return inode == was and (made == made_then or 0 in (made, made_then))


def _somebodys(held: _Held, laid: Laid) -> bool:
    """Is it an empty folder that somebody has made? What is in any other says whose it is."""
    with held.folder(b"") as here:
        return not here.names() and not _prepared(held, laid)


def _kind(st: os.stat_result) -> str:
    for what, test in (("dir", stat.S_ISDIR), ("file", stat.S_ISREG), ("link", stat.S_ISLNK)):
        if test(st.st_mode):
            return what
    return "other"


def _mode(st: os.stat_result) -> int | None:
    return None if os.name == "nt" or stat.S_ISLNK(st.st_mode) else stat.S_IMODE(st.st_mode)


def _stamp(st: os.stat_result) -> Stamp:
    return st.st_dev, st.st_ino, st.st_size, st.st_mtime_ns, st.st_ctime_ns


def _walk(
    held: _Held, enter: Mapping[bytes, object], shut: Callable[[bytes], None] | None = None
) -> Iterator[tuple[bytes, os.stat_result, bytes, int | None]]:
    """Everything below ``held``: its name there, its stat, and its name in the folder that is open with it. A folder
    comes before what is in it, and is not entered when it is not in ``enter`` after it was handed out. ``shut`` is told
    of what cannot be looked at (None: that is an error)."""
    stack = [b""]
    while stack:
        rel = stack.pop()
        try:
            with held.folder(rel) as here:
                for name in here.names():
                    child = _join(rel, name)
                    try:
                        st = os.lstat(here.before + name, dir_fd=here.at)
                    except FileNotFoundError:
                        continue
                    except OSError:
                        if shut is None:
                            raise
                        shut(child)
                        continue
                    yield child, st, here.before + name, here.at
                    if stat.S_ISDIR(st.st_mode) and child in enter:
                        stack.append(child)
        except FileNotFoundError:
            continue
        except OSError:
            if shut is None:
                raise
            shut(rel)


def _own_hash(path: bytes, rel: bytes, git: str, at: int | None) -> str:
    """``<hash>:`` and what a pack of git, or its index, says at its end about all that is before; empty for others."""
    if not (rel.startswith(_GIT + b"/objects/pack/pack-") and rel.endswith((b".pack", b".idx", b".rev"))):
        return ""
    size = hashlib.new(git).digest_size
    with open(os.open(path, _FILE, dir_fd=at), "rb") as fh:
        if fh.seek(0, os.SEEK_END) < size:
            return ""
        fh.seek(-size, os.SEEK_END)
        return f"{git}:{fh.read().hex()}"


def _read(path: bytes, st: os.stat_result, like: str = "", at: int | None = None) -> str:
    """sha256 of the file that had ``st``, or what ``_own_hash`` said of it when that is still so (``like``); empty when
    it is another one, or was written to since. ``at``: the folder ``path`` is in (``_Open``)."""
    git = like.partition(":")[0] if ":" in like else ""
    digest = hashlib.new(git or "sha256")
    end = digest.digest_size if git else 0
    with open(os.open(path, _FILE, dir_fd=at), "rb", buffering=0) as fh:
        rest = b""
        while chunk := fh.read(1024 * 1024):
            rest += chunk
            digest.update(rest[: len(rest) - end])
            rest = rest[len(rest) - end :] if end else b""
        same = os.name == "nt" or _stamp(os.fstat(fh.fileno())) == _stamp(st)
    if git:
        return like if same and rest == digest.digest() and like == f"{git}:{rest.hex()}" else ""
    return digest.hexdigest() if same else ""


def _content(
    path: bytes, at: int | None, rel: bytes, st: os.stat_result, seen: Seen, since: int, like: str = ""
) -> str:
    """What is in the file, read again unless its stamp proves that nobody wrote to it since it was."""
    stamp, content = seen.get(rel, (None, ""))
    if stamp != _stamp(st) or st.st_ctime_ns >= since or os.name == "nt":
        content = _read(path, st, like, at)
    seen[rel] = (_stamp(st), content)
    return content


def _look(held: _Held, laid: Laid, seen: Seen, listing: Listing | None, *, partly: bool = False) -> dict[bytes, str]:
    """What in ``held`` is not as the handover put it there, and in which way. ``partly``: its deletion had begun."""
    since = time.time_ns() - _COARSE_NS
    found: dict[bytes, str] = {}
    there: dict[bytes, object] = {}
    if not os.access(held.path, os.R_OK | os.W_OK | os.X_OK):
        return {b"": _SHUT}
    index = None
    for rel, st, path, at in _walk(held, there, lambda rel: found.update({rel: _SHUT})):
        was = laid.entries.get(rel)
        if was is None:
            found[rel] = _NEW
            continue
        what, mode, size, content = was
        if what != _kind(st):
            found[rel] = _CHANGED
            continue
        there[rel] = was
        try:
            if what == "link":
                same = os.fsdecode(os.readlink(path, dir_fd=at)) == content
            elif what == "file":
                same = st.st_size == size and _content(path, at, rel, st, seen, since, content) == content
                if not same and laid.staged and rel == _GIT + b"/index":  # git gives it the permissions of its caller
                    index = _content(path, at, rel, st, seen, since)
                    continue
            else:
                same = True
        except FileNotFoundError:
            del there[rel]
            continue
        except OSError:
            found[rel] = _SHUT
            continue
        if not same or (mode is not None and mode != _mode(st)):
            found[rel] = _CHANGED
    if not partly:
        for rel in laid.entries.keys() - there.keys() - found.keys():
            above = os.path.dirname(rel)
            if above not in found and (not above or above in there):
                found[rel] = _GONE
    if index is not None and (found or not index or listing is None or listing(held.path) != laid.staged):
        found[_GIT + b"/index"] = _CHANGED
    return found


# ---------------------------------------------------------------------------------------------------------
# Taking away
# ---------------------------------------------------------------------------------------------------------


def going(partial: Path) -> Path:
    """The name of a folder whose deletion has begun: what is missing in it, nobody else has deleted."""
    return partial.with_name(partial.name + ".gone")


def undo(state: State, laid: Laid | None, listing: Listing | None = None) -> str | None:
    """Take the folder at ``state.dest`` back to ``state.partial`` when it holds just what the handover put there. Else
    it stays; returns what the user has to know."""
    partial = state.partial
    if partial is None or companions.stamp(partial) is not None:
        return None
    if not companions.is_folder(state.dest):
        return another(state.dest) if companions.there(state.dest) else None
    if laid is None:
        return _stays(state.dest, None)
    try:
        holding = _Held(state.dest)
    except OSError as exc:
        if exc.errno in _LINK:
            return another(state.dest)
        return _stays(state.dest, {b"": _SHUT}) if companions.is_folder(state.dest) else None
    with contextlib.closing(holding) as held:
        seen: Seen = {}
        found = _look(held, laid, seen, listing)
        if held.is_at(state.dest):
            if found:
                return _stays(state.dest, found)
            with contextlib.suppress(FileNotFoundError):
                os.rename(state.dest, partial)
        if companions.stamp(partial) is None:  # moved away, or deleted, while it was looked at
            return another(state.dest) if companions.there(state.dest) else None
        if not held.is_at(partial):  # in that very moment, and something else was put there
            return _back(state, partial, lambda at: another(state.dest, at))
        held.path = partial
        if found := _look(held, laid, seen, listing):  # put there while it was looked at
            return _back(state, partial, lambda at: _stays(state.dest, found, at=at))
    return None


def drop(
    state: State, laid: Laid | None, listing: Listing | None = None, *, tell: Tell = lambda _, at: None
) -> str | None:
    """Delete a folder that has been at its place and is at ``state.partial`` now: what the handover put there, and only
    while there is nothing else in it. Otherwise it goes back to its place, or to a free one beside it. Returns what the
    user has to know; ``tell`` gets it before the folder moves, and where the folder is then."""
    partial = state.partial
    if partial is None:
        return None
    told = None
    try:
        begun, whole = companions.there(going(partial)), companions.there(partial)
    except PermissionError:  # nobody can look. ``tell`` does not get it: what a process that died has said is better
        return aside(state.dest, partial, going(partial), sure=False)
    if begun:  # a process died that had begun with it
        told = _drop(state, going(partial), laid, listing, tell)
    if whole:
        told = _drop(state, partial, laid, listing, tell) or told
    return told


def _drop(state: State, folder: Path, laid: Laid | None, listing: Listing | None, tell: Tell) -> str | None:
    begun = folder != state.partial

    def back(found: Mapping[bytes, str] | None, *, rest: bool = begun) -> str:
        return _back(state, folder, lambda at: _stays(state.dest, found, at=at, rest=rest), tell)

    if laid is None:
        return back(None, rest=False)
    try:
        with contextlib.closing(_Held(folder)) as held:
            if _somebodys(held, laid):
                tell(told := _taken(state.dest, folder, laid), folder)
                return told
            seen: Seen = {}
            if begun:
                _all_named_again(held, laid)
            if found := _look(held, laid, seen, listing, partly=begun):
                return back(found)
            if not begun:
                with contextlib.suppress(OSError):  # as it is when the folder it lies in may not be changed
                    if not companions.there(going(folder)):  # a rename takes the place of an empty one
                        os.rename(folder, going(folder))
                        folder = held.path = going(folder)
            for _ in range(2):  # what was closed for a moment only
                if found := _delete(held, laid, seen):
                    return back(found, rest=True)
                with contextlib.suppress(OSError):
                    if held.is_at(folder):
                        os.rmdir(folder)
                        return None
    except FileNotFoundError:
        return None
    except OSError as exc:  # a link, or closed
        if exc.errno in _LINK:
            return _back(state, folder, lambda at: another(state.dest, at), tell)
        return back({b"": _SHUT})
    with contextlib.suppress(PermissionError):
        if not companions.there(folder):
            return None
    tell(told := _left(state.dest, folder), folder)
    return told


def _give(path: bytes, at: int | None, to: bytes, there: int | None) -> bool:
    """Move a file or a link, and never over one that somebody has just made. False: there is one."""
    try:
        os.link(path, to, src_dir_fd=at, dst_dir_fd=there, follow_symlinks=False)
    except FileExistsError:
        return False
    except (OSError, NotImplementedError):  # a disk that cannot give a file two names
        with contextlib.suppress(FileNotFoundError):
            os.lstat(to, dir_fd=there)
            return False
        os.rename(path, to, src_dir_fd=at, dst_dir_fd=there)
        return True
    os.unlink(path, dir_fd=at)
    return True


def _key(rel: bytes) -> bytes:
    return hashlib.sha256(rel).hexdigest().encode("ascii")


def _named_again(name: bytes, here: _Open, last: _Open, rel: bytes) -> None:
    """A file that waits for the last look gets its name back, or one beside it when somebody has made another."""
    with contextlib.suppress(OSError):
        waits = os.lstat(last.before + _key(rel), dir_fd=last.at)
        with contextlib.suppress(FileNotFoundError):
            if _which(os.lstat(here.before + name, dir_fd=here.at)) == _which(waits):  # it has both names
                os.unlink(last.before + _key(rel), dir_fd=last.at)
                return
        for to in itertools.chain([name], (name + b"-%d" % n for n in itertools.count(2))):
            if _give(last.before + _key(rel), last.at, here.before + to, here.at):
                return


def _all_named_again(held: _Held, laid: Laid) -> None:
    """After a process died in ``_delete``."""
    with contextlib.suppress(OSError):
        with held.folder(laid.last) as last:
            for rel in laid.entries:
                above, name = os.path.split(rel)
                with contextlib.suppress(OSError), held.folder(above) as here:
                    _named_again(name, here, last, rel)
        with held.folder(b"") as here:
            st = os.lstat(here.before + laid.last, dir_fd=here.at)
            if laid.mark or _mode(st) is None or stat.S_IMODE(st.st_mode) & 0o777 == _OURS:
                os.rmdir(here.before + laid.last, dir_fd=here.at)


def _delete(held: _Held, laid: Laid, seen: Seen) -> dict[bytes, str]:
    """Delete what was put there, each file only when it holds what ``_look`` has just read, in a folder of its own
    where nobody else looks for it. Stops at the first thing that is somebody's, and returns it. What the system does
    not let go stays where it is."""
    with contextlib.suppress(OSError), held.folder(b"") as here:
        with contextlib.suppress(FileExistsError):
            os.mkdir(here.before + laid.last, _OURS, dir_fd=here.at)
            held.last = _JUST_MADE
        there = _which(os.lstat(here.before + laid.last, dir_fd=here.at))
        held.last = there if held.last == _JUST_MADE else held.last
        if there != held.last:
            return {laid.last: _NEW}
        try:
            with held.folder(laid.last) as last:
                return _delete_all(held, last, laid, seen)
        finally:
            with contextlib.suppress(OSError):
                if _which(os.lstat(here.before + laid.last, dir_fd=here.at)) == there:
                    os.rmdir(here.before + laid.last, dir_fd=here.at)
    return {}


def _delete_all(held: _Held, last: _Open, laid: Laid, seen: Seen) -> dict[bytes, str]:
    folders = [b""]
    for rel in folders:
        with contextlib.suppress(OSError), held.folder(rel, way_open=True) as here:
            for name in here.names():
                child = _join(rel, name)
                if child == laid.last:
                    continue
                was = laid.entries.get(child)
                try:
                    what = _kind(os.lstat(here.before + name, dir_fd=here.at))
                    if was is None or was[0] != what:
                        return {child: _NEW if was is None else _CHANGED}
                    if what == "dir":
                        folders.append(child)
                    elif not _go(name, here, last, child, was, seen.get(child)):
                        return {child: _CHANGED}
                except OSError:  # it is gone, or cannot go
                    _named_again(name, here, last, child)
    for rel in reversed(folders[1:]):
        above, name = os.path.split(rel)
        with contextlib.suppress(OSError), held.folder(above) as here:
            os.rmdir(here.before + name, dir_fd=here.at)
            continue
        if found := _came(held, rel, laid):
            return found
    return _came(held, b"", laid)


def _came(held: _Held, rel: bytes, laid: Laid) -> dict[bytes, str]:
    """What is in a folder that was emptied, and was not put there by the handover."""
    with contextlib.suppress(OSError), held.folder(rel) as here:
        for name in here.names():
            child = _join(rel, name)
            if child not in laid.entries and child != laid.last:
                return {child: _NEW}
    return {}


def _go(name: bytes, here: _Open, last: _Open, rel: bytes, was: Entry, seen: tuple[Stamp, str] | None) -> bool:
    """Delete one file or link; False when it is not the one that was put there, or its folder is not there any more.
    ``seen``: of ``.git/index`` git may have written another that says the same."""
    path = last.before + _key(rel)
    os.rename(here.before + name, path, src_dir_fd=here.at, dst_dir_fd=last.at)
    if was[0] == "link":
        same = os.fsdecode(os.readlink(path, dir_fd=last.at)) == was[3]
    else:
        content = seen[1] if seen is not None else ""
        same = content != "" and _read(path, os.lstat(path, dir_fd=last.at), content, last.at) == content
    if not same or not here.here():
        _named_again(name, here, last, rel)
        return False
    os.unlink(path, dir_fd=last.at)
    return True


def _back(state: State, folder: Path, say: Callable[[Path], str], tell: Tell = lambda _, at: None) -> str:
    """Put something of somebody's back to the place of the new folder, or to a free one beside it. ``say``: what the
    user is told when it is there."""
    beside = (state.dest.with_name(f"{state.dest.name}-handover-{n}") for n in itertools.count(2))
    for place in itertools.chain([state.dest], [state.fallback] if state.fallback else [], beside):
        if os.path.lexists(place):
            continue
        tell(told := say(place), place)
        try:
            if companions.is_folder(folder):
                os.rename(folder, place)
            elif not _give(os.fsencode(folder), None, os.fsencode(place), None):
                continue
        except OSError:
            if os.path.lexists(place):  # it has just appeared
                continue
            break  # nothing can be put there now: it stays where it is, and nobody deletes it
        return told
    tell(told := say(folder), folder)
    return told


# ---------------------------------------------------------------------------------------------------------
# What the user is told
# ---------------------------------------------------------------------------------------------------------


def another(dest: Path, at: Path | None = None) -> str:
    do = "(delete it if you do not want it)"
    now = f" (it is {at} now)" if at not in (None, dest) else ""
    return f"{dest} stays{now}: it is not the folder any more that the handover had put there {do}"


def _taken(dest: Path, folder: Path, laid: Laid) -> str:
    """Of an empty folder of somebody's that has a hidden name of the new one, which can still be at its place then."""
    with contextlib.suppress(OSError), contextlib.closing(_Held(dest)) as held:
        if _prepared(held, laid):
            why = f"another one is at {folder}, where the handover would have put it to delete it"
            return f"the new folder {dest} stays, with everything in it, because {why} (delete those you do not want)"
    return another(folder)


def unknown(dest: Path) -> str:
    """Of a folder at its place, when nothing shows any more what the handover had put there."""
    return _stays(dest, None)


def aside(dest: Path, *at: Path, waits: bool = False, sure: bool = True) -> str:
    """Of a folder that is not at its place, and that nobody deletes now. ``waits``: the handover does when it ends.
    ``sure``: False when nobody can look whether it is there. One that was at its place can have either name then
    (``going``), and a process that died can have put it back."""
    here = f"{'is' if sure else 'can still be'} in {' or in '.join(map(str, at))}"
    if len(at) > 1:
        here += ", or be back at its place or beside it"
    if waits:
        return f"until the handover has ended, what it had prepared for the new folder {dest} {here}"
    return f"what the handover had prepared for the new folder {dest} {here} (delete it if you do not want it)"


def _left(dest: Path, at: Path) -> str:
    return (
        f"what the handover had put into the new folder {dest} is in {at} now and could not be deleted, because Hermes "
        "may not change it (delete it if you do not want it)"
    )


def _stays(dest: Path, found: Mapping[bytes, str] | None, *, at: Path | None = None, rest: bool = False) -> str:
    do = "(delete the folder if you do not want it)"
    stays = f"the new folder {dest} stays" + (f" (it is {at} now)" if at not in (None, dest) else "")
    if found is None:
        return f"{stays}, with everything in it, because nothing shows any more what the handover had put there {do}"
    if rest:
        return (
            f"{stays}, with what was put there while the handover removed it: {_listed(found)} {do}; what the handover "
            "had put there is where it came from"
        )
    why = "it was changed after the handover had put it there"
    if set(found.values()) == {_SHUT}:
        why = "nothing shows whether it still is what the handover had put there"
    return f"{stays}, with everything in it, because {why}: {_listed(found)} {do}"


def _listed(found: Mapping[bytes, str], most: int = 5) -> str:
    """A few names, what somebody has made first, then how many more. Of git's own files nobody knows the names."""
    git = [rel for rel in found if rel.startswith(_GIT + b"/")]
    order = [_NEW, _CHANGED, _SHUT, _GONE]
    names = sorted(found.keys() - set(git), key=lambda rel: (order.index(found[rel]), rel))
    parts = [f"{_text(rel)} ({found[rel]})" for rel in names[:most]]
    if len(names) > most:
        parts.append(f"{len(names) - most} more")
    if git:
        parts.append("what git keeps in .git (a commit, a branch, a stash or a setting, for example)")
    return ", ".join(parts[:-1]) + " and " + parts[-1] if len(parts) > 1 else parts[0]


def _text(rel: bytes) -> str:
    text = os.fsdecode(rel) or "the folder itself"
    return text[:200] if text.isprintable() else ascii(text[:200])
