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

That something lies at the place does not say that it is the file of this step: a program, or the user, makes a new
database there when the folder was moved or removed after a crash. So a copy never goes because the place is taken, but
because it is known what lies there: it has another name in the folder until every other copy is gone (one file,
whatever a program has written to it since), or it holds the same.

Nor does a name of this module say whose the file is. So nothing moves before it is known that no file has one of these
names beside the places of the step (``claim``): what has one while the step runs, or after it died, is the step's, and
a file somebody had there before stops the step and is never touched. The places are on record from then until the
last of the names is gone (``release``), whatever becomes of the slots.

``filetree`` (folders without git) and ``gitapply`` (repositories) move databases with this only; ``companions`` says
what belongs to one."""

from __future__ import annotations

import contextlib
import errno
import os
import shutil
import stat
import sys
from collections.abc import Collection, Iterable, Iterator
from dataclasses import dataclass

from . import companions
from .errors import ConflictError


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


def _beside(place: bytes) -> tuple[bytes, ...]:
    """Every name that a move from ``place``, or to it, may use for a moment in its folder."""
    copy = _copied(place)
    return _near(place), copy, _kept(place), *_halves(place)


def _halves(name: bytes) -> tuple[bytes, ...]:
    """Those of marks, and of copies that are not complete."""
    return _half(name), _half(_near(name)), _half(_copied(name)), _copied(name) + b".part"  # (the last one: 0.1.13)


def never_whole(name: bytes) -> bool:
    """Is that the name of a mark, or of a copy that is not complete? What it stands for is somewhere else."""
    return name.endswith((b".ctxh-part", b".part"))


def meant(name: bytes) -> bytes:
    """The file for which one of the names above stands, ``name`` itself when it is none of them."""
    folder, base = os.path.split(name)
    while base.startswith(b".") and base.endswith(_NAMES):
        base = base[1 : base.rindex(b".ctxh-")]
    return os.path.join(folder, base)


def claimed(record: bytes) -> dict[bytes, int] | None:
    """The places beside which a step may have files under the names above, by their names in the project, each with
    the inode of its folder when that was written down (0: there was none). None: there is no record. One that is
    damaged does not say whose a file under one of these names is: ``ConflictError`` with ``needs_attention``."""
    try:
        with open(record, "rb") as fh:
            fields = fh.read().split(b"\0")
    except FileNotFoundError:
        return None
    if fields == [b""]:
        return {}
    try:
        return {name: int(ino) for name, ino in zip(fields[::2], fields[1::2], strict=True)}
    except ValueError:
        at = os.fsdecode(record)
        told = f"the notes of the handover in {at} are damaged: they do not say any more which files it was moving"
        raise ConflictError(told, kind="foreign", needs_attention=True, path=at[:300]) from None


def claim(record: bytes | None, root: bytes, names: Iterable[bytes], arrives: Collection[bytes] = ()) -> bytes | None:
    """Before the first move of the files ``names`` below ``root``: from here on what has one of the names above beside
    them is the step's. Returns a file that has one already, or that is one of ``arrives`` and will get it: it is
    somebody's, and nothing is written down then (``in_the_way``). ``arrives``: only of a step that has not begun. An
    undo asks for what lies there: what had arrived is of no more use to it, and nobody could ever move that away.
    ``record`` None: no place for it (a step an older version prepared)."""
    known = (claimed(record) if record is not None else None) or {}
    new = sorted(set(names) - known.keys())
    comes = {os.path.join(root, name) for name in arrives if meant(name) != name}
    for name in new:
        place = os.path.join(root, name)
        for other in _beside(place):
            if other in comes or os.path.lexists(other):
                return other
    if new and record is not None:
        _write_down(record, known | {name: _folder(os.path.join(root, name)) for name in new})
    elif known and record is not None:  # a try that ended here may have left it before its name was on the disk
        _sync_name(record)
    return None


def in_the_way(name: bytes, root: bytes, arrives: Collection[bytes] = ()) -> str:
    """What to say of a file ``claim`` returned, and where it has to go."""
    full, what = os.fsdecode(name), os.fsdecode(os.path.basename(meant(name)))
    rel = next((os.fsdecode(path) for path in arrives if os.path.join(root, path) == name), None)
    needs = f"has a name the handover needs while it moves {what}"
    if rel is None:
        return f"{full} {needs}: move it away, then try again"
    if os.path.lexists(name):
        return f"{full} {needs}, and so has {rel} on the other machine: move both away, then hand over again"
    return f"{rel} on the other machine {needs} here: move it away there, then hand over again"


def release(record: bytes, root: bytes) -> list[bytes]:
    """The moves are done: what is known to have left no other name is off the record, which stays, maybe with nothing
    in it. Returns the names that are still there. A place whose folder is another one by now stays on record: they may
    be in the one that was here (``elsewhere``)."""
    known = claimed(record) or {}
    left = [other for name in sorted(known) for other in _beside(os.path.join(root, name)) if os.path.lexists(other)]
    held = {meant(name) for name in left}
    stay = {
        name: ino
        for name, ino in known.items()
        if os.path.join(root, name) in held or ino not in (0, _folder(os.path.join(root, name)))
    }
    if stay != known:
        _write_down(record, stay)
    return left


def forget(record: bytes, names: Iterable[bytes]) -> None:
    """Off the record, whatever is there: ``names``, for which the caller asks anew (``claim``), and what they would be
    second names of. ``release`` would take them for those when they are at their places again."""
    known, whose = claimed(record) or {}, {meant(name) for name in names}
    stay = {name: ino for name, ino in known.items() if meant(name) not in whose}
    if stay != known:
        _write_down(record, stay)


def elsewhere(record: bytes, root: bytes) -> str | None:
    """What to say of the places that are still on record at the end."""
    known = claimed(record) or {}
    gone = sorted(name for name, ino in known.items() if ino not in (0, _folder(os.path.join(root, name))))
    if not gone:
        return None
    folder, base = os.path.split(os.path.join(root, gone[0]))
    return (
        f"{os.fsdecode(folder)} is another folder than when the handover was interrupted: if that one was moved or "
        f"renamed, a file in it with a name like {os.fsdecode(os.path.basename(_near(base)))} or "
        f"{os.fsdecode(os.path.basename(_kept(base)))} is a second name the handover gave a file there"
    )


def _folder(place: bytes) -> int:
    try:
        return os.stat(os.path.dirname(place)).st_ino
    except OSError:
        return 0


def _write_down(record: bytes, places: dict[bytes, int]) -> None:
    """On the disk when this returns: after a power failure a step that had moved something has its record."""
    folder = os.path.dirname(record)
    companions.make_folders(folder, 0o700)
    with open(record + b".new", "wb") as fh:
        fh.write(b"\0".join(field for name, ino in sorted(places.items()) for field in (name, b"%d" % ino)))
        fh.flush()
        os.fsync(fh.fileno())
    os.replace(record + b".new", record)
    _sync_name(record)


def _sync_name(record: bytes) -> None:
    folder = os.path.dirname(record)
    fsync_dir(folder, needed=True)
    fsync_dir(os.path.dirname(folder), needed=True)


def fsync_dir(path: bytes | os.PathLike, *, needed: bool = False) -> None:
    """``needed``: the caller goes no further when the disk fails. Not every system can do this for a folder, and that
    is no error."""
    try:
        fd = os.open(path, os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    except OSError as exc:
        if needed and exc.errno in (errno.EIO, errno.ENOSPC, errno.EDQUOT):
            raise


def _one_file(a: bytes, b: bytes) -> bool:
    return os.path.lexists(a) and os.path.lexists(b) and _inode(a) == _inode(b)


def _drop(*names: bytes) -> None:
    for name in names:
        with companions.gone():
            os.unlink(name)


def _aside_of(name: bytes) -> bytes:
    """``_near``, for a file that goes there: somebody may have made one of that name since ``claim``."""
    near = _near(name)
    if os.path.lexists(near):
        raise _appeared(near)
    return near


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
    return alike(one, two)


def alike(a: bytes, b: bytes) -> bool:
    """Do two files hold the same? They are read every time: the answer of ``filecmp`` is one from before as long as
    size and time are, and somebody may have changed a file since. False too when one cannot be read."""
    if not os.path.isfile(a) or not os.path.isfile(b):
        return False
    try:
        with open(a, "rb") as one, open(b, "rb") as two:
            while (part := one.read(1 << 20)) == two.read(1 << 20):
                if not part:
                    return True
    except OSError:
        pass
    return False


def _copy(src: bytes, dst: bytes) -> None:
    """``dst`` is there when it is complete. In a slot: what has that name, or that of its half, is the step's."""
    part = _half(dst)
    _drop(part)
    _write(src, part)
    os.replace(part, dst)


def _write(src: bytes, dst: bytes) -> None:
    if os.path.islink(src):
        if not os.path.lexists(dst):  # (``_copy_beside`` has made it)
            os.symlink(os.readlink(src), dst)
        os.utime(dst, ns=(os.lstat(src).st_mtime_ns,) * 2, follow_symlinks=False)
    elif os.path.islink(dst):  # what it leads to is not the copy
        raise _appeared(dst)
    else:
        shutil.copy2(src, dst, follow_symlinks=False)


def _copy_beside(src: bytes, dst: bytes) -> bytes:
    """``_copy`` to another name beside ``dst``, in a folder of the project: somebody may have made a file of that name,
    or of the one of its half, since ``claim``, and also while this one is written. ``FileExistsError`` then, and that
    file stays. Returns the name."""
    copy = _copied(dst)
    part = _half(copy)
    if os.path.islink(src):
        os.symlink(os.readlink(src), part)
    else:
        os.close(os.open(part, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600))
    made = _inode(part)
    try:
        _write(src, part)
        if _inode(part) != made:
            raise _appeared(part)
        place(part, copy)
    except BaseException:
        if os.path.lexists(part) and _inode(part) == made:
            _drop(part)
        raise
    return copy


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
    once. The copy keeps its other name until ``src`` is gone: that says what lies at ``dst``. An empty file beside
    ``src`` stays to the end: whoever looks for these names looks where the slots are (``gitapply._tidy``). Not the one
    of ``_mark``: that says that something is leaving for the slot."""
    gone, copy = _aside_of(src), None
    with open(_half(gone), "xb"):  # in the project it can be somebody's
        pass
    os.rename(src, gone)
    try:
        copy = _copy_beside(gone, dst)
        linked = _link(copy, dst)
        if not linked:
            place(copy, dst)
    except BaseException:
        with contextlib.suppress(FileExistsError):  # one was made there meanwhile: ``gone`` stays, for ``tidy``
            place(gone, src)
            _drop(_half(gone))
        _drop(*([copy] if copy else []))
        raise
    os.unlink(gone)
    if linked:
        os.unlink(copy)
    os.unlink(_half(gone))


def _place_copy(src: bytes, dst: bytes) -> None:
    copy = _copy_beside(src, dst)
    try:
        place(copy, dst)
    except FileExistsError:
        os.unlink(copy)
        raise


def leave(name: bytes, other: bytes) -> None:
    """Remove ``name`` of a file that is safe as ``other``. What a program has put there meanwhile goes back."""
    near, there = _aside_of(name), False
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


def tidy(parts: Iterable[Part], mine: Collection[bytes] | None = None) -> list[bytes]:
    """Finish what a run that died had in its hands, before anybody looks at the places: a file between its two names,
    or a database half way to another disk. After that a database is in its slot when it has left its place, and only
    then. ``parts``: with every slot a file may have. A whole file goes only when it is known to be somewhere else; one
    of which nobody can say where it belongs stays under the name it has, and so does half a copy beside a place that is
    not the beginning of what was copied there. Those names are returned: the caller goes no further then, and somebody
    has to be told. ``mine``: the places on record (``claimed``). What lies beside another one is left alone, unless one
    of its slots shows that a run was at work there. None: the run was one of 0.1.17 or older, which kept no record, and
    every one counts."""
    slots: dict[bytes, dict[bytes, bytes]] = {}
    for p in parts:
        slots.setdefault(p.place, {})[p.slot] = p.path
    left = set(_unfinished({os.path.dirname(name) for there, some in slots.items() for name in (there, *some)}))
    whole: list[bytes] = []
    for there, some in slots.items() if left else ():
        shown = any(name in left for slot in some for name in _beside(slot))
        if mine is not None and not shown and not any(name in mine for name in some.values()):
            continue
        copy, near, stays = _copied(there), _near(there), _kept(there)
        for slot in some:
            gone, kept = _near(slot), _kept(slot)
            if gone in left:  # ``_place_across``
                if (copy in left and _one_file(copy, there) and not _written(gone, there)) or same(gone, there):
                    os.unlink(gone)
                else:
                    if not _one_file(copy, there) and _begins_as(copy, gone):
                        _drop(copy)
                    _give(gone, slot)
            if kept in left:  # ``keep``: a copy of what is in the slot
                os.unlink(kept) if os.path.lexists(slot) else os.rename(kept, slot)
        begun = [slot for slot, name in some.items() if companions.order(name)]  # a log never waits beside its place
        begun = [slot for slot in begun if os.path.lexists(_copied(slot)) or os.path.lexists(_half(slot))]
        # it is at its place still, under one more name: what lies beside it under another one is not of this move
        still = any(_one_file(name, there) for name in (stays, *map(_copied, begun)))
        if stays in left:  # ``_aside``, for another disk: the database itself, while it is copied
            if _one_file(stays, there):
                os.unlink(stays)
            elif begun and not still and not os.path.lexists(near):
                os.rename(stays, near)
            elif any(same(stays, name) for name in (near, *some)):
                os.unlink(stays)
        if os.path.lexists(near):
            free, names = not os.path.lexists(there), [name for name in (*some, there) if os.path.lexists(name)]
            half = [slot for slot in begun if not still and not _one_file(_copied(slot), slot)]  # (``_place_across``)
            if any(_inode(near) == _inode(name) for name in names):  # it has another name, so its copy goes first
                _drop(*map(_copied, some), near)
            elif half and not free:  # it was leaving for this slot, and its place is taken: it has left
                if not os.path.lexists(half[0]) or same(near, half[0]):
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
            if not os.path.lexists(near):
                _drop(*map(_copied, some))
        for slot in some:  # its place was empty, or taken by another one, before the file itself was found
            leaving = _copied(slot)
            if leaving in left and os.path.lexists(leaving) and (still or not os.path.lexists(near)):
                os.unlink(leaving) if still or same(leaving, there) else _give(leaving, slot)
        # what had come from another disk; a log keeps its slot until its database has followed
        for part in {*_halves(there)} & left:
            if any(_begins_as(part, name) for name in (there, copy, *some)):
                _drop(part)
        if copy in left and any(same(copy, name) for name in (there, *some)):
            _drop(copy)
        for name in some:
            _drop(*({*_halves(name)} & left))
        whole += (*_beside(there), *(other(name) for name in some for other in (_near, _copied, _kept)))
    return [name for name in whole if os.path.lexists(name)]


def _begins_as(half: bytes, name: bytes) -> bool:
    """Is ``half`` what a copy of ``name`` that was not finished leaves: nothing yet, or its beginning?"""
    if not os.path.lexists(half) or _empty(half):
        return True
    if os.path.islink(half) or os.path.islink(name):
        return os.path.islink(half) and os.path.islink(name) and os.readlink(half) == os.readlink(name)
    if not os.path.isfile(half) or not os.path.isfile(name):
        return False
    try:
        with open(half, "rb") as part, open(name, "rb") as all_of_it:
            while begun := part.read(1 << 20):
                if all_of_it.read(len(begun)) != begun:
                    return False
    except OSError:  # nobody can say
        return False
    return True


def _give(name: bytes, slot: bytes) -> None:
    """A slot has its file back, unless it has another one: then this one keeps the name it has."""
    if not os.path.lexists(slot):
        os.rename(name, slot)
    elif same(name, slot):
        os.unlink(name)


def _written(gone: bytes, there: bytes) -> bool:
    """Has a program that has the file open gone on with it after its copy had got the place ``there``? The copy has the
    time of the file. When that is the later one of the two, the file was written to; the copy may have been too."""
    since = os.lstat(gone).st_mtime_ns >= os.lstat(there).st_mtime_ns
    return not same(gone, there) and (since or companions.still_open(gone))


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
    if os.path.lexists(near):
        return False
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
    way, spare, stays, held = _near(p.place), _copied(p.slot), _kept(p.place), False
    _drop(spare)
    _aside_of(p.place)
    try:
        os.link(p.place, spare, follow_symlinks=False)
    except OSError as exc:
        if exc.errno == errno.EXDEV:
            held = _link(p.place, stays)  # one that lies there later and is not this file is somebody's
            _mark(p.slot)  # after it: as long as the database is at its place the two names say so (``tidy``)
            _copy(p.place, spare)  # before it leaves: that can take a while
        else:
            _mark(p.slot)
    except NotImplementedError:
        _mark(p.slot)
    os.rename(p.place, _aside_of(p.place))  # the copy can have taken a while
    if held:
        os.unlink(stays)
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
    except BaseException as exc:
        known = {p.path for p, _ in ways}
        if not isinstance(exc, FileExistsError):  # then the name beside the place is somebody's (``_aside_of``)
            ways += ((p, _near(p.place)) for p in first if p.path not in known and os.path.lexists(_near(p.place)))
        if _back(ways):  # as below, and the one that could not leave has no other name either
            for p in (p for p in first if os.path.lexists(p.place)):
                _drop(_copied(p.slot), _half(p.slot), _half(_copied(p.slot)))
                if _one_file(_kept(p.place), p.place):  # else it is somebody's, or all there is of what was here
                    _drop(_kept(p.place))
            _drop(*(name for p in logs if p.slot not in before for name in (p.slot, _half(p.slot))))
        raise
    if stop is not None and _back(ways):  # and its log has never been away, whatever became of it
        for p in logs:
            if p.slot not in before:
                _drop(p.slot)
        return stop
    across = [(p, way) for p, way in ways if way != p.slot]
    for p, way in across:
        spare = _copied(p.slot)
        if companions.there(spare):
            if not same(way, spare):
                _copy(way, spare)  # somebody wrote to it while it was copied: it is the newer
            if os.path.lexists(_half(p.slot)):  # it says that the file beside the place has to go back
                os.unlink(_half(p.slot))
            os.replace(spare, p.slot)
        else:
            os.replace(way, p.slot)
    for p in logs:
        if os.path.lexists(p.place) and same(p.place, p.slot):
            leave(p.place, p.slot)
    _drop(*(way for _, way in across), *(_half(p.slot) for p, _ in across))
    return stop


def _back(ways: Iterable[tuple[Part, bytes]]) -> bool:
    """The database lies at its place again, and there only. False: something else does. It keeps its other name until
    its copy is gone: a program may write to it at once, and what is left of the copy would pass for the one that has
    left its place (``tidy``)."""
    linked: list[bytes] = []
    for p, way in ways:
        try:
            if _link(way, p.place):
                linked.append(way)
            else:
                place(way, p.place)
        except FileExistsError:
            return False
    _drop(*(name(p.slot) for p, _ in ways for name in (_copied, _half)), *linked)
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
            _mark(p.slot)  # (``_place_across``)
            place(p.place, p.slot)
            os.unlink(_half(p.slot))
        for p in begun:
            if os.path.lexists(p.place) and same(p.place, p.slot):
                leave(p.place, p.slot)
        raise
    _drop(*(p.slot for p in logs))


def keep(parts: Iterable[Part]) -> None:
    """Move databases from their slots to their places, for the program that goes on with them there, and leave a copy
    in the slots: beside a log that has to stay there it is what lay here before. One that does not find its place free
    stays in its slot."""
    for p in parts:
        spare = _kept(p.slot)
        _copy(p.slot, spare)
        try:
            with contextlib.suppress(FileExistsError):
                place(p.slot, p.place)
        finally:
            if os.path.lexists(p.slot):
                os.unlink(spare)
            else:
                os.rename(spare, p.slot)
