"""The folder a handover makes for a project where none was, and how it goes away again.

PREPARE builds the project in a folder beside its place and writes down what it has put there (``lay``). c1 renames
that folder to its place, where somebody can work in it at once. So the undo takes it away only when it still holds just
that, by content, and it is looked at once more before anything in it is deleted (``undo``, ``drop``). Anything else in
it is somebody's: then the whole folder stays, or goes back to its place, and the user is told what is in it.
"""

from __future__ import annotations

import base64
import contextlib
import hashlib
import itertools
import json
import os
import stat
import time
from collections.abc import Callable, Iterator, Mapping
from dataclasses import dataclass, field
from pathlib import Path
from typing import Protocol

from . import companions
from .errors import Cancelled

_COARSE_NS = 2 * 10**9  # FAT keeps times in steps of two seconds, and no file system in coarser ones
_NEW, _CHANGED, _GONE, _SHUT = "new", "changed", "deleted", "Hermes may not read or change it"
_GIT = b".git"

Entry = tuple[str, int | None, int, str]
"""``dir``, ``link`` or ``file``, permissions (None: not known), size, and content: sha256, or where a link leads."""
Stamp = tuple[int, int, int, int, int]
Seen = dict[bytes, tuple[Stamp, str]]
"""What each file held when it was read, and its stamp then."""
Listing = Callable[[Path], str]
"""What git has staged in a repository. ``git status`` may write ``.git/index`` anew, and that is no change."""


@dataclass(frozen=True)
class Laid:
    """What a handover has put into a new folder: every file, link and folder, by its name below that folder."""

    entries: Mapping[bytes, Entry] = field(default_factory=dict)
    staged: str | None = None
    """A repository's ``Listing``."""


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
    for rel, st in _walk(root, entries):
        if cancelled():
            raise Cancelled("cancelled while writing files")
        what = _kind(st)
        held = ""
        if what == "file":
            held = (known or {}).get(rel) or (git and _own_hash(root, rel, git)) or _read(_at(root, rel), st)
        elif what == "link":
            held = os.fsdecode(os.readlink(_at(root, rel)))
        entries[rel] = (what, _mode(st), st.st_size if what == "file" else 0, held)
    return Laid(entries, staged)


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
    """None: nobody knows."""
    if not isinstance(laid, Path):
        return laid
    try:
        return _laid(json.loads(laid.read_text(encoding="ascii")))
    except (OSError, ValueError, TypeError, KeyError, AttributeError):
        return None


def _key(name: bytes) -> str:
    with contextlib.suppress(UnicodeDecodeError):
        if not (text := name.decode("utf-8")).startswith("b64:"):
            return text
    return "b64:" + base64.b64encode(name).decode("ascii")


def _name(key: str) -> bytes:
    return base64.b64decode(key[4:], validate=True) if key.startswith("b64:") else key.encode("utf-8")


def _plain(laid: Laid) -> dict:
    return {"staged": laid.staged, "entries": {_key(rel): list(e) for rel, e in laid.entries.items()}}


def _laid(data: dict) -> Laid:
    return Laid({_name(key): _entry(*e) for key, e in data["entries"].items()}, data["staged"])


def _entry(what: str, mode: int | None, size: int, held: str) -> Entry:
    return str(what), None if mode is None else int(mode), int(size), str(held)


def to_dict(laid: Laid | Path | None) -> dict | None:
    """For the snapshot of a state."""
    return {"record": _key(os.fsencode(laid))} if isinstance(laid, Path) else laid and _plain(laid)


def from_dict(data: dict | None) -> Laid | Path | None:
    if not data:
        return None
    return Path(os.fsdecode(_name(data["record"]))) if "record" in data else _laid(data)


# ---------------------------------------------------------------------------------------------------------
# Looking
# ---------------------------------------------------------------------------------------------------------


def _at(root: Path, rel: bytes) -> bytes:
    top = os.fsencode(root)
    return top + os.fsencode(os.sep) + rel if rel else top


def _kind(st: os.stat_result) -> str:
    for what, test in (("dir", stat.S_ISDIR), ("file", stat.S_ISREG), ("link", stat.S_ISLNK)):
        if test(st.st_mode):
            return what
    return "other"


def _mode(st: os.stat_result) -> int | None:
    return None if os.name == "nt" or stat.S_ISLNK(st.st_mode) else stat.S_IMODE(st.st_mode)


def _stamp(st: os.stat_result) -> Stamp:
    return st.st_dev, st.st_ino, st.st_size, st.st_mtime_ns, st.st_ctime_ns


def _names(folder: bytes) -> list[bytes]:
    try:
        return sorted(os.listdir(folder))
    except (FileNotFoundError, NotADirectoryError):
        return []


def _walk(
    root: Path, enter: Mapping[bytes, object], shut: Callable[[bytes], None] | None = None
) -> Iterator[tuple[bytes, os.stat_result]]:
    """Everything below ``root`` and its stat, a folder before what is in it. A folder that is not in ``enter`` after it
    was handed out is not entered. ``shut`` is told of what cannot be looked at (None: that is an error)."""
    stack = [b""]
    while stack:
        rel = stack.pop()
        try:
            names = _names(_at(root, rel))
        except OSError:
            if shut is None:
                raise
            shut(rel)
            continue
        for name in names:
            child = os.path.join(rel, name) if rel else name
            try:
                st = os.lstat(_at(root, child))
            except FileNotFoundError:
                continue
            except OSError:
                if shut is None:
                    raise
                shut(child)
                continue
            yield child, st
            if stat.S_ISDIR(st.st_mode) and child in enter:
                stack.append(child)


def _own_hash(root: Path, rel: bytes, git: str) -> str:
    """``<hash>:`` and what a pack of git, or its index, says at its end about all that is before; empty for others."""
    if not (rel.startswith(_GIT + b"/objects/pack/pack-") and rel.endswith((b".pack", b".idx", b".rev"))):
        return ""
    size = hashlib.new(git).digest_size
    with open(_at(root, rel), "rb") as fh:
        if fh.seek(0, os.SEEK_END) < size:
            return ""
        fh.seek(-size, os.SEEK_END)
        return f"{git}:{fh.read().hex()}"


def _read(path: bytes, st: os.stat_result, like: str = "") -> str:
    """sha256 of the file that had ``st``, or what ``_own_hash`` said of it when that is still so (``like``); empty when
    it is another one, or was written to since."""
    git = like.partition(":")[0] if ":" in like else ""
    digest = hashlib.new(git or "sha256")
    end = digest.digest_size if git else 0
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_BINARY", 0)
    with open(os.open(path, flags), "rb", buffering=0) as fh:
        rest = b""
        while chunk := fh.read(1024 * 1024):
            rest += chunk
            digest.update(rest[: len(rest) - end])
            rest = rest[len(rest) - end :] if end else b""
        same = os.name == "nt" or _stamp(os.fstat(fh.fileno())) == _stamp(st)
    if git:
        return like if same and rest == digest.digest() and like == f"{git}:{rest.hex()}" else ""
    return digest.hexdigest() if same else ""


def _held(path: bytes, rel: bytes, st: os.stat_result, seen: Seen, since: int, like: str = "") -> str:
    """What is in the file, read again unless its stamp proves that nobody wrote to it since it was."""
    stamp, held = seen.get(rel, (None, ""))
    if stamp != _stamp(st) or st.st_ctime_ns >= since or os.name == "nt":
        held = _read(path, st, like)
    seen[rel] = (_stamp(st), held)
    return held


def _look(root: Path, laid: Laid, seen: Seen, listing: Listing | None, *, partly: bool = False) -> dict[bytes, str]:
    """What in ``root`` is not as the handover put it there, and in which way. ``partly``: its deletion had begun."""
    since = time.time_ns() - _COARSE_NS
    found: dict[bytes, str] = {}
    there: dict[bytes, object] = {}
    if not os.access(root, os.R_OK | os.W_OK | os.X_OK):
        return {b"": _SHUT}
    index = None
    for rel, st in _walk(root, there, lambda rel: found.update({rel: _SHUT})):
        was = laid.entries.get(rel)
        if was is None:
            found[rel] = _NEW
            continue
        what, mode, size, held = was
        if what != _kind(st):
            found[rel] = _CHANGED
            continue
        there[rel] = was
        try:
            if what == "link":
                same = os.fsdecode(os.readlink(_at(root, rel))) == held
            elif what == "file":
                same = st.st_size == size and _held(_at(root, rel), rel, st, seen, since, held) == held
                if not same and laid.staged and rel == _GIT + b"/index":
                    index = _held(_at(root, rel), rel, st, seen, since)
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
    if index is not None and (found or not index or listing is None or listing(root) != laid.staged):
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
    if partial is None or companions.stamp(partial) is not None or not companions.is_folder(state.dest):
        return None
    if laid is None:
        return _stays(state.dest, None)
    seen: Seen = {}
    if found := _look(state.dest, laid, seen, listing):
        return _stays(state.dest, found)
    os.rename(state.dest, partial)
    if found := _look(partial, laid, seen, listing):  # put there while it was looked at
        return _back(state, partial, found)
    return None


def drop(
    state: State, laid: Laid | None, listing: Listing | None = None, *, tell: Callable[[str], None] = lambda _: None
) -> str | None:
    """Delete a folder that has been at its place and is at ``state.partial`` now: what the handover put there, and only
    while there is nothing else in it. Otherwise it goes back to its place, or to a free one beside it. Returns what the
    user has to know; ``tell`` gets it before the folder moves."""
    partial = state.partial
    if partial is None:
        return None
    told = None
    try:
        begun, whole = companions.is_folder(going(partial)), companions.is_folder(partial)
    except PermissionError:  # it is there, or it is gone: nobody can look
        tell(told := _stays(state.dest, {b"": _SHUT}, at=partial))
        return told
    if begun:  # a process died that had begun with it
        told = _drop(state, going(partial), laid, listing, tell)
    if whole:
        told = _drop(state, partial, laid, listing, tell) or told
    return told


def _drop(
    state: State, folder: Path, laid: Laid | None, listing: Listing | None, tell: Callable[[str], None]
) -> str | None:
    if laid is None:
        return _back(state, folder, None, tell)
    begun = folder != state.partial
    seen: Seen = {}
    for rel in laid.entries if begun else ():
        _named_again(folder, rel)
    if found := _look(folder, laid, seen, listing, partly=begun):
        return _back(state, folder, found, tell, rest=begun)
    if not begun:
        with contextlib.suppress(OSError):  # as it is when the folder it lies in may not be changed
            os.rename(folder, going(folder))
            folder = going(folder)
    for _ in range(2):  # what was closed for a moment only
        if found := _delete(folder, laid, seen):
            return _back(state, folder, found, tell, rest=True)
    return None


def _aside(path: bytes) -> bytes:
    """The name a file has while it is looked at for the last time: nobody opens it by that one."""
    folder, name = os.path.split(path)
    return os.path.join(folder, b".ctxh-gone-" + hashlib.sha256(name).hexdigest()[:32].encode("ascii"))


def _named_again(root: Path, rel: bytes) -> None:
    """A file that is ``_aside`` gets its name back, or one beside it when somebody has made another of that name."""
    path = _at(root, rel)
    if not os.path.lexists(_aside(path)):
        return
    for name in itertools.chain([path], (path + b"-%d" % n for n in itertools.count(2))):
        if not os.path.lexists(name):
            with contextlib.suppress(OSError):
                os.rename(_aside(path), name)
            return


def _delete(root: Path, laid: Laid, seen: Seen) -> dict[bytes, str]:
    """Delete what was put there, each file only when it holds what ``_look`` has just read, under a name nobody else
    knows. Stops at the first thing that is somebody's, and returns it. What the system does not let go stays where it
    is."""
    folders = [b""]
    for rel in folders:
        try:
            names = _names(_at(root, rel))
        except OSError:
            continue
        for name in names:
            child = os.path.join(rel, name) if rel else name
            path = _at(root, child)
            try:
                what = _kind(os.lstat(path))
                was = laid.entries.get(child)
                if was is None or was[0] != what:
                    return {child: _NEW if was is None else _CHANGED}
                if what == "dir":
                    folders.append(child)
                    continue
                os.rename(path, _aside(path))
                if not _still(_aside(path), what, was, seen.get(child)):
                    _named_again(root, child)
                    return {child: _CHANGED}
                os.unlink(_aside(path))
            except OSError:  # it is gone, or cannot go
                _named_again(root, child)
    for rel in reversed(folders):
        with contextlib.suppress(OSError):
            os.rmdir(_at(root, rel))
            continue
        with contextlib.suppress(OSError):  # something came, or could not go
            for name in _names(_at(root, rel)):
                child = os.path.join(rel, name) if rel else name
                if child not in laid.entries:
                    return {child: _NEW}
    return {}


def _still(path: bytes, what: str, was: Entry | None, seen: tuple[Stamp, str] | None) -> bool:
    """Is it what was put there? ``seen``: of ``.git/index`` git may have written another that says the same."""
    if what == "link":
        return was is not None and os.fsdecode(os.readlink(path)) == was[3]
    return seen is not None and seen[1] != "" and _read(path, os.lstat(path), seen[1]) == seen[1]


def _back(
    state: State,
    folder: Path,
    found: Mapping[bytes, str] | None,
    tell: Callable[[str], None] = lambda _: None,
    *,
    rest: bool = False,
) -> str:
    """Put a folder with something of somebody's back to its place, or to a free one beside it."""
    beside = (state.dest.with_name(f"{state.dest.name}-handover-{n}") for n in itertools.count(2))
    for place in itertools.chain([state.dest], [state.fallback] if state.fallback else [], beside):
        if os.path.lexists(place):
            continue
        told = _stays(state.dest, found, at=place, rest=rest)
        tell(told)
        try:
            os.rename(folder, place)
        except OSError:
            if os.path.lexists(place):  # it has just appeared
                continue
            break  # nothing can be put there now: it stays where it is, and nobody deletes it
        return told
    told = _stays(state.dest, found, at=folder, rest=rest)
    tell(told)
    return told


# ---------------------------------------------------------------------------------------------------------
# What the user is told
# ---------------------------------------------------------------------------------------------------------


def another(dest: Path) -> str:
    do = "(delete it if you do not want it)"
    return f"{dest} stays: it is not the folder any more that the handover had put there {do}"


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
