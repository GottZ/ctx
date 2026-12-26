"""How the files of a database leave their place, and how others get there (layer L3, stdlib only; DESIGN §9.5, §9.6).

Nobody can move two files at once. A program may open a database between the two moves, and the plugin may die there.
So the order is one in which everybody finds the whole database or none, at every moment:

* Away (``take``): the log gets a second name, then the database goes, then the name of the log at the place. The other
  way round a program would open the database without what was written last, and write into that. A log that lies there
  alone harms nobody, but SQLite and DuckDB delete it when a program makes a new database of that name
  (``pagerOpenWalIfPresent`` and ``hasHotJournal`` in SQLite's ``pager.c``): that is what the second name is for.
* Before the name of the log goes the plugin asks who has the database open. Nobody can open it any more then, and a
  program that has it looks for the log by its name, now or later: the database goes back, its log has never been away.
* There (``put``): the log first, with a second name until the database has followed.

``filetree`` (folders without git) and ``gitapply`` (repositories) move databases with this only; ``companions`` says
what belongs to one."""

from __future__ import annotations

import contextlib
import errno
import filecmp
import os
import shutil
import stat
import sys
from collections.abc import Collection, Iterable
from dataclasses import dataclass

from . import companions


@dataclass(frozen=True)
class Part:
    """One file of a database: its name in the project, its place there, and where it goes or comes from. ``was``: its
    ``companions.stamp`` when the caller looked at it, None when that is not to be compared."""

    path: bytes
    place: bytes
    slot: bytes
    was: companions.Stamp | None = None


def _near(name: bytes) -> bytes:
    """Another name in the same folder, for a moment: only there a move is one step on every disk."""
    folder, base = os.path.split(name)
    return os.path.join(folder, b"." + base + b".ctxh-moved")


def _copied(name: bytes) -> bytes:
    """The same for a copy: what lies there is never the only one."""
    folder, base = os.path.split(name)
    return os.path.join(folder, b"." + base + b".ctxh-copy")


def _inode(name: bytes) -> tuple[int, int]:
    st = os.lstat(name)
    return st.st_dev, st.st_ino


def same(a: bytes | os.PathLike, b: bytes | os.PathLike) -> bool:
    """One file under two names, or a copy of it that was made for a move to another disk or without a second name.
    Size and time alone do not say that: what comes back from the other machine can have both."""
    one, two = os.fsencode(a), os.fsencode(b)
    first, second = companions.stamp(one), companions.stamp(two)
    if first is None or second is None or first[:2] != second[:2]:
        return False
    if _inode(one) == _inode(two):
        return True
    if os.path.islink(one) or os.path.islink(two):
        return os.path.islink(one) and os.path.islink(two) and os.readlink(one) == os.readlink(two)
    return os.path.isfile(one) and os.path.isfile(two) and filecmp.cmp(one, two, shallow=False)


def _copy(src: bytes, dst: bytes) -> None:
    """``dst`` is there when it is complete."""
    part = dst + b".part"
    with contextlib.suppress(FileNotFoundError):
        os.unlink(part)
    if os.path.islink(src):
        os.symlink(os.readlink(src), part)
        os.utime(part, ns=(os.lstat(src).st_mtime_ns,) * 2, follow_symlinks=False)
    else:
        shutil.copy2(src, part, follow_symlinks=False)
    os.replace(part, dst)


def _link(src: bytes, dst: bytes) -> bool:
    """A second name for ``src``. False: there is none on this disk, or ``dst`` is on another one."""
    try:
        os.link(src, dst, follow_symlinks=False)
    except (FileExistsError, FileNotFoundError):
        raise
    except (NotImplementedError, OSError):
        return False
    return True


def _appeared(name: bytes) -> FileExistsError:
    return FileExistsError(errno.EEXIST, "a file appeared", os.fsdecode(name))


def place(src: bytes, dst: bytes) -> None:
    """Move a file to where nothing is (``FileExistsError`` otherwise), from another disk too."""
    if not _link(src, dst):
        if os.path.lexists(dst):
            raise _appeared(dst)
        try:
            os.rename(src, dst)
        except OSError as exc:
            if exc.errno != errno.EXDEV:
                raise
        else:
            return
        _place_copy(src, dst)
    os.unlink(src)


def _place_copy(src: bytes, dst: bytes) -> None:
    copy = _copied(dst)
    _copy(src, copy)
    try:
        place(copy, dst)
    except FileExistsError:
        os.unlink(copy)
        raise


def leave(name: bytes, other: bytes) -> None:
    """Remove ``name`` of a file that is safe as ``other``. What a program has put there meanwhile goes back."""
    near = _near(name)
    try:
        os.rename(name, near)  # not a look and then a removal: a program may make its own file in between
    except FileNotFoundError:
        return
    if same(near, other):
        os.unlink(near)
        return
    with contextlib.suppress(FileExistsError):
        place(near, name)


def tidy(parts: Iterable[Part]) -> None:
    """Finish what a run that died had in its hands, before anybody looks at the places: a file between its two names,
    or a database half way to another disk."""
    for p in parts:
        near = _near(p.place)
        for name in (_copied(p.place), _copied(p.place) + b".part"):
            with contextlib.suppress(FileNotFoundError):
                os.unlink(name)
        if not os.path.lexists(near):
            continue
        free = not os.path.lexists(p.place)
        safe = any(same(near, name) for name in (p.slot, p.place))
        if free and (not safe or companions.still_open(near)):  # a program goes on with the file itself
            os.rename(near, p.place)
        elif safe:
            os.unlink(near)


def clear(p: Part) -> bool:
    """Remove an empty file from the place of a database. A program that found none there made it, and has gone: while
    it has the file open it may delete a log by its name, so where the system does not say that, the file stays."""
    if not companions.order(p.path) or not companions.is_database(p.slot) or not _empty(p.place):
        return False
    if sys.platform != "linux":
        return False
    near = _near(p.place)
    os.rename(p.place, near)
    if _empty(near) and not companions.still_open(near):
        os.unlink(near)
        return True
    with contextlib.suppress(FileExistsError):
        place(near, p.place)
    return False


def _empty(name: bytes) -> bool:
    st = os.lstat(name) if os.path.lexists(name) else None
    return st is not None and stat.S_ISREG(st.st_mode) and st.st_size == 0


def _in_two(parts: Iterable[Part]) -> tuple[list[Part], list[Part]]:
    """What a program opens first (the database), and what belongs to it (its log)."""
    parts = sorted(parts, key=lambda p: p.path)
    return [p for p in parts if companions.order(p.path)], [p for p in parts if not companions.order(p.path)]


def _aside(p: Part) -> bytes:
    """Take the database from its place. Returns where it is now: in its slot, or, when that is on another disk and has
    a copy, beside its place."""
    if _twice(p):
        os.unlink(p.place)  # two names of one file: a rename would leave both
        return p.slot
    try:
        os.rename(p.place, p.slot)
        return p.slot
    except OSError as exc:
        if exc.errno != errno.EXDEV:
            raise
    _copy(p.place, p.slot)
    os.rename(p.place, _near(p.place))
    return _near(p.place)


def _twice(p: Part) -> bool:
    return os.path.lexists(p.place) and os.path.lexists(p.slot) and _inode(p.place) == _inode(p.slot)


def _changed(name: bytes, was: companions.Stamp | None) -> bool:
    now = companions.stamp(name)
    return was is not None and (now is None or now[:2] != was[:2])  # not every system keeps the inode in a rename


def take(parts: Collection[Part]) -> bytes | None:
    """Move the files of one database (``companions.groups``) from their places to their slots. Returns None, or the
    name of a file that was written to since the caller looked, or of a database a program has open: that one lies at
    its place as before then, unless something has taken the place meanwhile. A file that is in its slot already stays
    there (a step that goes on after a crash)."""
    first, logs = _in_two(parts)
    ways: list[tuple[Part, bytes]] = []
    before = {p.slot for p in logs if os.path.lexists(p.slot) and not _twice(p)}
    stop = None
    try:
        for p in logs:
            if stop is None and not os.path.lexists(p.slot):
                try:
                    if not _link(p.place, p.slot):
                        _copy(p.place, p.slot)
                except FileNotFoundError:  # its program has just closed the database
                    stop = p.path
        if stop is not None:
            first = []
        for p in first:
            there, away = os.path.lexists(p.place), os.path.lexists(p.slot)
            if not there and not away:
                stop = p.path
            elif there and (not away or _twice(p) or (p.was is not None and companions.stamp(p.place) == p.was)):
                ways.append((p, _aside(p)))
            elif away:
                ways.append((p, p.slot))
        for p, way in ways:
            if stop is None and (_changed(way, p.was) or companions.in_hand(p.path, p.place, way, bool(logs))):
                stop = p.path
        if stop is None:
            stop = next((p.path for p in logs if _changed(p.slot, p.was)), None)
    except BaseException:
        _back(ways)
        raise
    if stop is not None and _back(ways):  # and its log has never been away, whatever became of it
        for p in logs:
            if p.slot not in before:
                with contextlib.suppress(FileNotFoundError):
                    os.unlink(p.slot)
        return stop
    for p in logs:
        if os.path.lexists(p.place) and same(p.place, p.slot):
            leave(p.place, p.slot)
    for p, way in ways:
        if way != p.slot:
            os.unlink(way)
    return stop


def _back(ways: Iterable[tuple[Part, bytes]]) -> bool:
    """The database lies at its place again. False: something else does."""
    for p, way in ways:
        try:
            place(way, p.place)
        except FileExistsError:
            return False
    return True


def put(parts: Collection[Part]) -> None:
    """Move the files of one database from their slots to their places. ``FileExistsError`` when there is something at
    one of them: then none of them is there, and all are in their slots. What an earlier run has put there counts."""
    first, logs = _in_two(p for p in parts if os.path.lexists(p.slot))
    begun: list[Part] = []

    def look(some: Iterable[Part]) -> None:
        for p in some:
            if os.path.lexists(p.place) and not same(p.place, p.slot) and not clear(p):
                raise _appeared(p.place)

    look((*first, *logs))
    done: list[Part] = []
    try:
        for p in logs:
            begun.append(p)
            if os.path.lexists(p.place):
                continue
            if not _link(p.slot, p.place):
                _place_copy(p.slot, p.place)
        look(first)  # a program that has made a database there since would take this log for its own
        for p in first:
            try:
                place(p.slot, p.place)
            except FileExistsError:
                if not same(p.place, p.slot):
                    raise
                os.unlink(p.slot)
            done.append(p)
    except FileExistsError:
        for p in done:
            os.rename(p.place, p.slot)
        for p in begun:
            if os.path.lexists(p.place) and same(p.place, p.slot):
                leave(p.place, p.slot)
        raise
    for p in logs:
        with contextlib.suppress(FileNotFoundError):
            os.unlink(p.slot)


def keep(parts: Iterable[Part]) -> None:
    """Move databases from their slots to their places, for the program that goes on with them there, and leave a copy
    in the slots: beside a log that has to stay there it is what lay here before."""
    for p in parts:
        spare = p.slot + b".kept"
        _copy(p.slot, spare)
        try:
            place(p.slot, p.place)
        finally:
            if os.path.lexists(p.slot):
                os.unlink(spare)
            else:
                os.rename(spare, p.slot)
