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

After a crash the names tell what had happened, so they say it at every moment: **a database is in its slot when it
has left its place and nobody had it open, and only then**. Until that is known it waits beside its place, and what is
in the slot already has a name of its own: a second one, or the one of a copy when the slot is on another disk
(``tidy``). A log in a slot says nothing: it may be the second name of one that is at its place beside its database.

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
from collections.abc import Collection, Iterable, Iterator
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


def _kept(name: bytes) -> bytes:
    """The same for the copy ``keep`` leaves in a slot."""
    folder, base = os.path.split(name)
    return os.path.join(folder, b"." + base + b".ctxh-kept")


def _half(name: bytes) -> bytes:
    """The same for a copy that is not complete."""
    folder, base = os.path.split(name)
    return os.path.join(folder, b"." + base + b".ctxh-part")


_NAMES = (b".ctxh-moved", b".ctxh-copy", b".ctxh-copy.part", b".ctxh-kept", b".ctxh-part")


def meant(name: bytes) -> bytes:
    """The file for which one of the names above stands, ``name`` itself when it is none of them."""
    folder, base = os.path.split(name)
    while base.startswith(b".") and base.endswith(_NAMES):
        base = base[1 : base.rindex(b".ctxh-")]
    return os.path.join(folder, base)


def _drop(*names: bytes) -> None:
    for name in names:
        with companions.gone():
            os.unlink(name)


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
    part = _half(dst)
    _drop(part)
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
        _place_across(src, dst)
        return
    os.unlink(src)


def _place_across(src: bytes, dst: bytes) -> None:
    """``place`` from another disk. ``src`` has lost its name when ``dst`` appears: a program may write to that one at
    once, and then nothing but the names says that it is the same file."""
    copy, gone = _copied(dst), _near(src)
    _copy(src, copy)
    os.rename(src, gone)
    try:
        place(copy, dst)
    except FileExistsError:
        os.rename(gone, src)
        os.unlink(copy)
        raise
    os.unlink(gone)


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
    near, there = _near(name), False
    with companions.gone():
        os.rename(name, near)  # not a look and then a removal: a program may make its own file in between
        there = True
    if not there:
        return
    if same(near, other):
        os.unlink(near)
        return
    with contextlib.suppress(FileExistsError):
        place(near, name)


def tidy(parts: Iterable[Part]) -> None:
    """Finish what a run that died had in its hands, before anybody looks at the places: a file between its two names,
    or a database half way to another disk. After that a database is in its slot when it has left its place, and only
    then. ``parts``: with every slot a file may have."""
    slots: dict[bytes, list[bytes]] = {}
    for p in parts:
        slots.setdefault(p.place, []).append(p.slot)
    left = set(_unfinished({os.path.dirname(name) for there, some in slots.items() for name in (there, *some)}))
    for there, some in slots.items() if left else ():
        copy, near = _copied(there), _near(there)
        for slot in some:
            gone, kept = _near(slot), _kept(slot)
            if gone in left:  # ``_place_across``: it has arrived when its copy has lost the other name
                arrived = os.path.lexists(there) and (copy not in left or _inode(copy) == _inode(there))
                os.unlink(gone) if arrived else os.rename(gone, slot)
            if kept in left:  # ``keep``
                os.unlink(kept) if os.path.lexists(slot) else os.rename(kept, slot)
        if near in left:
            free, names = not os.path.lexists(there), [name for name in (*some, there) if os.path.lexists(name)]
            half = [slot for slot in some if _copied(slot) in left or _half(slot) in left]
            if any(_inode(near) == _inode(name) for name in names):  # it has another name
                os.unlink(near)
            elif half and not free:  # it was leaving for this slot, and its place is taken: it has left
                try:
                    os.replace(near, half[0])  # the file itself: a program may have it open
                except OSError as exc:
                    if exc.errno != errno.EXDEV:
                        raise
                    _copy(near, half[0])
                    os.unlink(near)
            # a program goes on with the file itself, not with a copy. What is like it may be the one that arrives
            elif free and (half or companions.still_open(near) or not any(same(near, name) for name in names)):
                os.rename(near, there)
            elif any(same(near, name) for name in names) or (_empty(near) and not companions.still_open(near)):
                os.unlink(near)
        elif not os.path.lexists(there):  # somebody has removed it while it was leaving: its other name is all there is
            for slot in some:
                if _copied(slot) in left and not os.path.lexists(slot):
                    os.rename(_copied(slot), slot)
        for name in (there, *some):
            for spare in (_copied(name), _half(name), _half(_copied(name)), _copied(name) + b".part"):  # (0.1.13)
                if spare in left:
                    _drop(spare)  # unless it has just served


def _unfinished(folders: Iterable[bytes]) -> Iterator[bytes]:
    """What lies in ``folders`` under one of the names of this module."""
    for folder in folders:
        with companions.gone():
            yield from (os.path.join(folder, n) for n in os.listdir(folder or b".") if meant(n) != n)


def clear(p: Part) -> bool:
    """Remove an empty file from the place of a database. A program that found none there made it, and has gone: while
    it has the file open it may delete a log by its name, so where the system does not say that, the file stays."""
    if not companions.order(p.path) or not companions.is_database(p.slot) or not _empty(p.place):
        return False
    if sys.platform != "linux" or companions.still_open(p.place):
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
    """Take the database from its place. Returns where it is now: beside it. It gets the name of the slot when nobody
    has it open (``take``): a run that dies before it could ask has moved nothing."""
    if _twice(p):
        os.unlink(p.place)  # two names of one file: a rename would leave both
        return p.slot
    way, spare = _near(p.place), _copied(p.slot)
    _drop(spare)
    try:
        os.link(p.place, spare, follow_symlinks=False)
    except OSError as exc:
        if exc.errno == errno.EXDEV:
            _copy(p.place, spare)  # before it leaves: that can take a while
        else:
            _mark(p.slot)
    except NotImplementedError:
        _mark(p.slot)
    os.rename(p.place, way)
    return way


def _mark(slot: bytes) -> None:
    """Something is leaving for ``slot``, and nothing of it can be there before (``tidy``)."""
    with open(_half(slot), "wb"):
        pass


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
                stop = p.path  # unless it is there, the same: its program has just closed the database, or wrote to it
                if _changed(p.place, p.was):
                    continue
                with companions.gone():
                    if not _link(p.place, p.slot):
                        _copy(p.place, p.slot)
                    stop = None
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
        _drop(*(name(p.slot) for p, _ in ways for name in (_copied, _half)))
        for p in logs:
            if p.slot not in before:
                _drop(p.slot)
        return stop
    across = [(p, way) for p, way in ways if way != p.slot]
    for p, way in across:
        os.replace(_copied(p.slot) if os.path.lexists(_copied(p.slot)) else way, p.slot)
    for p in logs:
        if os.path.lexists(p.place) and same(p.place, p.slot):
            leave(p.place, p.slot)
    _drop(*(way for _, way in across), *(_half(p.slot) for p, _ in across))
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
            place(p.place, p.slot)
        for p in begun:
            if os.path.lexists(p.place) and same(p.place, p.slot):
                leave(p.place, p.slot)
        raise
    _drop(*(p.slot for p in logs))


def keep(parts: Iterable[Part]) -> None:
    """Move databases from their slots to their places, for the program that goes on with them there, and leave a copy
    in the slots: beside a log that has to stay there it is what lay here before."""
    for p in parts:
        spare = _kept(p.slot)
        _copy(p.slot, spare)
        try:
            place(p.slot, p.place)
        finally:
            if os.path.lexists(p.slot):
                os.unlink(spare)
            else:
                os.rename(spare, p.slot)
