"""Where a file cannot have a second name, or comes from another disk, what the step moves gets to its place as a copy
with an inode of its own. The undo takes that for the file the step put there, and what lay here before for that one:
by its size, its time and what is in it. What a user or a program changed differs in one of them; it stays, and is
named."""

import itertools
import os
import shutil
import sqlite3
import sys
import time
from pathlib import Path

import pytest

from ctx_handover.engine import companions, exchange, filetree
from ctx_handover.engine.errors import ConflictError
from ctx_handover.tests.unit.E import test_programs_that_stay
from ctx_handover.tests.unit.E.test_another_kind import _Kinds, no_fork
from ctx_handover.tests.unit.E.test_companion_files import _rows
from ctx_handover.tests.unit.E.test_database_moves import FOLDER, _outcome
from ctx_handover.tests.unit.E.test_names_of_the_step import FULL, MINE, _run
from ctx_handover.tests.unit.E.test_programs_that_stay import _dies
from ctx_handover.tests.unit.E.test_return_keeps import _resumed, tree_digest, trip  # noqa: F401 (fixture)

pytestmark = pytest.mark.filterwarnings("ignore:.*use of fork:DeprecationWarning")
NONE, TWO = "no second names", "two disks"
DB, LOG = "d/app.db", "d/app.db-wal"
STORE = {"s/CURRENT": "MANIFEST-000002\n", "s/MANIFEST-000002": "here\n", "s/000003.log": "h\n", "s/000005.ldb": "h\n"}
# what lies here, what comes back
PAIRS = list(
    itertools.product([{DB: "db"}, {DB: "db, log"}, {DB: "one\n"}], [{DB: "db"}, {DB: "db, log"}, {DB: "2\n"}])
)
PAIRS += [
    ({}, {DB: "db, log"}),
    ({}, STORE),
    ({DB: "db, log"}, {LOG: "there\n"}),
    ({DB: "db", LOG: "-> ../w.txt"}, {DB: "db"}),
    ({DB: "db"}, {DB: "db", LOG: "-> ../w.txt"}),
    (STORE, {"s/000003.log": "there\n", "s/000006.ldb": "there\n"}),
]
OFTEN = [PAIRS[1], PAIRS[5], PAIRS[8]]  # stopped before every move; every pair is with CTXH_ALL_MOVES


def _names(pair) -> str:
    return " to ".join(
        ", ".join(f"{os.path.basename(name)}={text.strip()}" for name, text in one.items()) for one in pair
    )


def _reused(snap: dict, path: Path, of: str, *, made: bool = True) -> dict:
    """The file system has given ``path`` the inode of a file that is gone: of the one that was ``staged`` for it, or of
    the one that lay there ``before``. ``made`` False: one that does not say when a file was made."""
    if os.path.lexists(path):
        (state,) = [item["state"] for item in snap["items"]]
        if not made:
            state.pop("made", None)
        at = [final for _, final in state["staged"]].index(str(path))
        rows, where = (state["staged_meta"], 0) if of == "staged" else (state["expect"], 3)
        row = rows[at] if of == "staged" else next(row for row in rows if row[0] == str(path))
        row[where] = path.lstat().st_ino
    return snap


def _again(monkeypatch, disk: str, t, snap: dict, staging: Path, step: str = "inverse") -> str | None:
    ((_, forward, inverse),) = _resumed(t, snap, staging).commit_steps()
    return _run(monkeypatch, disk, forward if step == "forward" else inverse)


@no_fork
@pytest.mark.parametrize("pair", PAIRS, ids=_names)
@pytest.mark.parametrize("disk", [NONE, TWO])
def test_a_return_is_taken_back_without_a_word(trip, tmp_path, monkeypatch, pair, disk):  # noqa: F811
    """At its end, and stopped before any of its moves, or of those of the undo."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    often = FULL or (pair in OFTEN and disk == NONE)
    for stopped in ("forward", "inverse") if often else ("",):
        way, at, ended = _Kinds(trip, tmp_path / stopped, FOLDER, False, *pair), 0, False
        while not ended:
            at += 1
            t = way.ready(at)
            txn = t.prepare_back()
            snap, ((_, forward, inverse),) = txn.snapshot(), txn.commit_steps()
            if stopped == "forward":
                with monkeypatch.context() as patch:
                    ended = not _dies(patch, disk, forward, at)
                if at % 2:  # the next one goes on with it
                    assert _again(monkeypatch, disk, t, snap, txn.staging, "forward") is None, at
            else:
                assert _run(monkeypatch, disk, forward) is None
                ended, snap = True, txn.snapshot()
                if stopped:
                    with monkeypatch.context() as patch:
                        ended = not _dies(patch, disk, inverse, at)
            if stopped == "inverse" and at % 2:  # or is refused, when something of it is gone
                _again(monkeypatch, disk, t, snap, txn.staging, "forward")
            for _ in range(2):
                assert _again(monkeypatch, disk, t, snap, txn.staging) is None, at
                assert tree_digest(t.a) == way.before, at
            shutil.rmtree(t.tmp)
        assert at > 5 or not stopped


CHANGES = {  # what is in the log then, and whether it has the time it had
    "other bytes, the time kept": (lambda data: bytes([data[0] ^ 1]) + data[1:], True),
    "other bytes, as many": (lambda data: bytes([data[0] ^ 1]) + data[1:], False),
    "more": (lambda data: data + b"more", True),
    "made anew, the same in it": (lambda data: data, False),
    "a copy with its time": (lambda data: data, True),
    "emptied, the time kept": (lambda data: b"", True),
}


HOW = [("full", how) for how in CHANGES] + [("empty", how) for how in list(CHANGES)[2:5]]
# (not a new one with the same in it: it can have the inode of the staged file, and is that file with another time then)
HOW += [("alone", how) for how in CHANGES if how != "made anew, the same in it"]


@pytest.mark.parametrize(("log", "how"), HOW)
def test_a_log_somebody_changed_is_not_the_copy(trip, tmp_path, monkeypatch, log, how):  # noqa: F811
    """The database is as it arrived; what lies beside it tells that a program was there. An empty log that was made
    anew is told by its time. ``alone``: only the log came, the database is the one from here."""
    pair = (
        ({DB: "db, log"}, {LOG: "there\n"})
        if log == "alone"
        else ({DB: "db"}, {DB: "db" if log == "empty" else "db, log"})
    )
    t = _Kinds(trip, tmp_path, FOLDER, False, *pair).ready(1)
    before = tree_digest(t.a)
    if log == "empty":
        (t.b / LOG).touch()
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    assert _run(monkeypatch, NONE, forward) is None
    path, (change, keeps) = t.a / LOG, CHANGES[how]
    was, st, new = path.read_bytes(), path.stat(), path.with_name("new")
    data = change(was)
    new.write_bytes(data)
    if keeps:
        os.utime(new, ns=(st.st_atime_ns, st.st_mtime_ns))
    new.replace(path)
    if how == "a copy with its time":  # nothing of it is different
        assert _run(monkeypatch, NONE, inverse) is None and tree_digest(t.a) == before
        return
    for snap in (txn.snapshot(), txn.snapshot(), _reused(txn.snapshot(), path, "staged")):
        told = _again(monkeypatch, NONE, t, snap, txn.staging)
        assert told and str(t.a / DB) in told and path.read_bytes() == data, told


def test_what_is_a_copy_of_a_file(tmp_path):
    """The size, the time and what is in it: all three. A link: where it leads."""
    file, copy, link = tmp_path / "file", tmp_path / "copy", tmp_path / "link"
    file.write_text("text")
    shutil.copy2(file, copy)
    link.symlink_to("file")
    st, at = file.stat(), link.lstat()
    meta = st.st_ino, st.st_size, st.st_mtime_ns, filetree.sha256_file(file), 0
    assert filetree._copy_of(copy, meta) and filetree._copy_of(file, meta)
    assert not filetree._copy_of(copy, (*meta[:3], "another", 0)) and not filetree._copy_of(copy, (0, 4, 1, *meta[3:]))
    assert not filetree._copy_of(tmp_path, meta) and not filetree._copy_of(tmp_path / "gone", meta)
    there = (0, at.st_size, at.st_mtime_ns)
    assert filetree._copy_of(link, (*there, "file", 0)) and not filetree._copy_of(link, (*there, "copy", 0))
    assert not filetree._copy_of(link, (0, at.st_size, 1, "file", 0))


def test_which_file_is_the_one_of_the_step(tmp_path, monkeypatch):
    """Its inode, the time it was made, and what is in it, whatever its time is by now. A link: where it leads."""
    file, copy, link = tmp_path / "file", tmp_path / "copy", tmp_path / "link"
    file.write_text("text")
    link.symlink_to("file")
    st, since = file.stat(), companions.made(file)
    meta = st.st_ino, st.st_size, st.st_mtime_ns, filetree.sha256_file(file), since
    shutil.copy2(file, copy)
    assert filetree._ours(file, meta) and filetree._ours(file, (*meta[:4], 0))
    assert not filetree._ours(copy, meta) and filetree._ours(copy, meta, copy=True)
    assert not filetree._ours(copy, (*meta[:4], 0))
    os.rename(file, tmp_path / "moved")
    os.link(tmp_path / "moved", file)
    os.utime(file, ns=(1, 1))
    file.chmod(0o755)
    assert companions.made(file) == since and filetree._ours(file, meta)  # nothing of that makes another file of it
    if since:
        assert not filetree._ours(file, (*meta[:4], since - 1)) and not filetree._itself(file, (*meta[:4], since - 1))
    file.write_text("tex.")  # in place, and then with its time from before
    assert filetree._itself(file, meta) and not filetree._ours(file, meta) and not filetree._ours(file, meta, copy=True)
    os.utime(file, ns=(1, st.st_mtime_ns))
    assert not filetree._ours(file, meta)
    of = link.lstat()
    mine = of.st_ino, of.st_size, of.st_mtime_ns
    for copied in (False, True):
        assert filetree._ours(link, (*mine, "file", 0), copy=copied)
        assert not filetree._ours(link, (*mine, "copy", 0), copy=copied)
    assert filetree._ours(tmp_path / "gone", None) and not filetree._ours(tmp_path / "gone", meta)
    monkeypatch.setattr(companions, "made", lambda path: 0)  # the system does not say it any more
    assert filetree._itself(file, (*meta[:4], 1)) and not filetree._itself(copy, (*meta[:4], 1))


@pytest.mark.skipif(sys.platform != "linux", reason="the inode of a file that is gone goes to the next one on Linux")
def test_a_new_file_was_made_later(tmp_path):
    file = tmp_path / "file"
    file.write_text("text")
    os.utime(file, ns=(1, 1))
    first = companions.made(file)
    if not first:
        pytest.skip("this file system or C library does not say it")
    assert first > 1 and first == companions.made(os.fsencode(file))
    file.unlink()
    time.sleep(0.05)
    file.symlink_to("nowhere")
    assert companions.made(file) > first and companions.made(tmp_path / "gone") == 0


@no_fork
@pytest.mark.parametrize("stopped", ["forward", "inverse"])
@pytest.mark.parametrize("disk", ["one disk", NONE, TWO, "staged", "before"])
def test_a_log_that_differs_in_its_mode_only_is_not_lost(trip, tmp_path, monkeypatch, disk, stopped):  # noqa: F811
    """What arrives has the size, the time and the content of what lay here. The undo does not take what lay here for
    it: not when it has not left yet, and not when an undo that died has put it back. ``staged``, ``before``: it has
    the inode of that one (``_reused``)."""
    disk, of = (NONE, disk) if disk in ("staged", "before") else (disk, "")
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at, ended, stayed = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db, log", "d/k": "k\n"}, {}), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        for name in (DB, LOG, "d/k"):
            (t.b / name).chmod(0o755)
        log, txn = (t.a / LOG).stat(), t.prepare_back()
        ((_, *steps),) = txn.commit_steps()
        if stopped == "inverse":
            assert _run(monkeypatch, disk, steps[0]) is None and (t.a / LOG).stat().st_mode & 0o100
        with monkeypatch.context() as patch:
            ended = not _dies(patch, disk, steps[stopped == "inverse"], at)
        now = (t.a / LOG).stat() if (t.a / LOG).exists() else None  # (what has arrived can have its inode)
        still = now is not None and (now.st_ino, now.st_mode) == (log.st_ino, log.st_mode)
        snap = _reused(txn.snapshot(), t.a / LOG, of) if of else txn.snapshot()
        assert _again(monkeypatch, disk, t, snap, txn.staging) is None, at
        assert tree_digest(t.a) == way.before, at
        if still and stopped == "forward" and not of:  # it is the file itself: a program may have it open
            stayed += 1
            assert (t.a / LOG).stat().st_ino == log.st_ino, at
        shutil.rmtree(t.tmp)
    assert at > 5 and (stayed or stopped == "inverse" or of)


@no_fork
@pytest.mark.parametrize("there", ["another log", "another mode"])
def test_a_return_goes_on_when_the_log_has_the_inode_of_the_one_before(trip, tmp_path, monkeypatch, there):  # noqa: F811
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    pair = {DB: "db, log"}, ({DB: "db, log"} if there == "another log" else {})
    way, at, ended = _Kinds(trip, tmp_path, FOLDER, False, *pair), 0, False
    while not ended:
        at += 1
        t = way.ready(at)
        for name in (DB, LOG):
            (t.b / name).chmod(0o755)
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, NONE, forward, at)
        snap = _reused(txn.snapshot(), t.a / LOG, "before")
        assert _again(monkeypatch, NONE, t, snap, txn.staging, "forward") is None, at
        assert tree_digest(t.a / "d") == tree_digest(t.b / "d"), at
        assert _again(monkeypatch, NONE, t, snap, txn.staging) is None and tree_digest(t.a) == way.before, at
        shutil.rmtree(t.tmp)
    assert at > 5


def test_who_has_put_a_file_there(tmp_path):
    """The staged name, whether it was dropped, the record of the moves, the inodes and the database beside a log tell
    it, not only the content."""
    dest, staging = tmp_path / "proj", tmp_path / "tree-backup/w0"
    dest.mkdir()
    staging.mkdir(parents=True)
    metas: dict[str, tuple] = {}

    def there(name: str, *, record: bool = True) -> bool:
        state = filetree.TreeApplyState(
            dest=dest,
            mode=filetree.DestMode.UPDATE,
            partial=None,
            staged=tuple((dest / f".{name}.ctxh-000000", dest / name) for name in metas),
            backups=(),
            removed=(),
            staged_meta=tuple(meta[:4] for meta in metas.values()),
            made=tuple(meta[4] for meta in metas.values()),
            record=staging.with_name(".w0.begun") if record else None,
        )
        known = filetree._metas(state)
        beside = filetree._beside_database(state, known)
        return filetree._put_there(state, dest / name, dest / f".{name}.ctxh-000000", known.get(dest / name), beside)

    for name in ("app.db", "app.db-wal"):
        (dest / name).write_text(name)
        metas[name] = _what_it_is(dest / name)
    assert there("app.db") and there("app.db-wal")  # their staged names are gone
    for name in ("app.db", "app.db-wal"):
        os.link(dest / name, dest / f".{name}.ctxh-000000")
    assert there("app.db") and there("app.db-wal")  # they have both names
    _made_anew(dest / "app.db-wal")
    assert there("app.db-wal", record=False) and not there("app.db-wal")
    exchange.claim(os.fsencode(staging.with_name(".w0.begun")), os.fsencode(dest), [b"app.db", b"app.db-wal"])
    assert there("app.db-wal")  # its database has not followed
    (dest / ".app.db-wal.ctxh-000000").write_text("a program wrote to it")
    assert not there("app.db-wal")
    for name in ("app.db", "app.db-wal"):
        (dest / f".{name}.ctxh-000000").unlink()
    assert there("app.db") and there("app.db-wal")  # a copy, beside the database that came with it
    os.utime(dest / "app.db-wal", ns=(1, 1))
    assert not there("app.db-wal")
    os.utime(dest / "app.db-wal", ns=(1, metas["app.db-wal"][2]))
    os.rename(dest / "app.db", tmp_path / "away")
    assert not there("app.db-wal")  # a copy, and nothing shows whose it is
    shutil.copy2(tmp_path / "away", dest / "app.db")
    assert not there("app.db") and not there("app.db-wal")  # the same database, brought here by somebody
    metas["app.db-wal"] = _what_it_is(dest / "app.db-wal")
    assert not there("app.db-wal")  # that one needs its log, wherever the log came from
    (dest / "app.db").write_text("another database")
    assert there("app.db-wal")
    os.replace(tmp_path / "away", dest / "app.db")
    assert there("app.db") and there("app.db-wal")
    staging.with_name(".w0.ended").touch()  # they were dropped
    assert not there("app.db") and not there("app.db-wal")
    assert there("app.db", record=False)


def test_a_store_is_the_one_of_the_step_as_a_whole(tmp_path):
    """More than one of its files can say which version is the current one, and all of them have to be the step's."""
    dest = tmp_path / "proj"
    dest.mkdir()
    names = "CURRENT", (marker := "marker.manifest.000001.MANIFEST-000002"), "000003.log"
    for name in names:
        (dest / name).write_text("MANIFEST-000002\n")
    metas = {dest / name: _what_it_is(dest / name) for name in names}
    state = filetree.TreeApplyState(
        dest=dest,
        mode=filetree.DestMode.UPDATE,
        partial=None,
        staged=tuple((dest / f".{name}.ctxh-000000", dest / name) for name in names),
        backups=(),
        removed=(),
    )
    log = dest / "000003.log"
    assert filetree._beside_database(state, metas) == {log: True}
    _made_anew(dest / marker)
    assert filetree._beside_database(state, metas) == {log: False}  # like it, and somebody has put it there
    (dest / marker).write_text("another")
    assert filetree._beside_database(state, metas) == {}  # not theirs, and not the one of the step
    _made_anew(dest / "CURRENT")
    assert filetree._beside_database(state, metas) == {log: False}


def _what_it_is(file: Path) -> tuple:
    st = file.lstat()
    return st.st_ino, st.st_size, st.st_mtime_ns, filetree.sha256_file(file), companions.made(file)


def _made_anew(file: Path) -> None:
    """A copy with its time takes its place."""
    shutil.copy2(file, file.with_name("copy"))
    os.replace(file.with_name("copy"), file)


@pytest.mark.parametrize(
    "there", [{DB: "db, log"}, STORE, {"d/new.txt": "new\n"}], ids=["a database", "a store", "a file"]
)
@pytest.mark.parametrize("when", ["before it arrives", "after it was taken back"])
@pytest.mark.parametrize("disk", ["one disk", NONE])
def test_the_same_files_brought_here_in_another_way_stay(trip, tmp_path, monkeypatch, disk, when, there):  # noqa: F811
    """Somebody copies them from the other machine, with their time. They are not the step's, whatever is in them, also
    when one of them has got the inode of its staged file."""
    names = [name for name in (*there, LOG) if name in there or DB in there]
    for n, some in enumerate((names, names[-1:])):
        t = _Kinds(trip, tmp_path / str(n), FOLDER, False, {}, there).ready(1)
        txn = t.prepare_back()
        ((_, forward, inverse),) = txn.commit_steps()
        if when != "before it arrives":
            assert _run(monkeypatch, disk, forward) is None and _run(monkeypatch, disk, inverse) is None
            assert not any((t.a / name).exists() for name in names)
        for name in some:
            (t.a / name).parent.mkdir(exist_ok=True)
            shutil.copy2(t.b / name, t.a / name)
        if when == "before it arrives":
            assert "a file appeared" in (_run(monkeypatch, disk, forward) or "")
        for _ in range(2):
            assert _run(monkeypatch, disk, inverse) is None
            assert all((t.a / name).read_bytes() == (t.b / name).read_bytes() for name in some), some
        snap = _reused(txn.snapshot(), t.a / some[-1], "staged", made=False)
        assert _again(monkeypatch, disk, t, snap, txn.staging) is None and (t.a / some[-1]).exists()


@pytest.mark.parametrize("disk", ["one disk", NONE])
def test_a_new_database_that_was_changed_keeps_its_log(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    """A program that is killed while it moves the log into the database has changed the database only, and needs the
    log to repair it."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {}, {DB: "db, log"}).ready(1)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    assert _run(monkeypatch, disk, forward) is None
    log, half = (t.a / LOG).read_bytes(), (t.a / DB).read_bytes()[:-9] + b"half of it"
    (t.a / DB).write_bytes(half)
    assert _run(monkeypatch, disk, inverse) is None
    assert (t.a / LOG).read_bytes() == log and (t.a / DB).read_bytes() == half


@pytest.mark.parametrize("name", ["new.txt", "w.txt"])
def test_a_step_that_dies_leaves_no_empty_file(trip, tmp_path, monkeypatch, name):  # noqa: F811
    """No file can have a second name: what appears at a free place is the whole file, and one that is there stays."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {}, {"new.txt": "new\n"}).ready(1)
    before, txn, seen, final = tree_digest(t.a), t.prepare_back(), [], t.a / name
    snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()

    def watched(run):
        def moves(src, dst, *args, **kw):
            if Path(os.fsdecode(dst)) == final:
                seen.append(os.path.lexists(final))
            return run(src, dst, *args, **kw)

        return moves

    for move in ("rename", "replace"):
        monkeypatch.setattr(os, move, watched(getattr(os, move)))
    assert _run(monkeypatch, NONE, forward) is None and seen == [False]
    assert _again(monkeypatch, NONE, t, snap, txn.staging) is None and tree_digest(t.a) == before
    temp = t.tmp / "temp"
    temp.write_text("new\n")
    final.write_text(MINE)
    with monkeypatch.context() as patch, pytest.raises(ConflictError, match="a file appeared"):
        patch.setattr(os, "link", lambda *args, **kw: (_ for _ in ()).throw(PermissionError(1, "no second names")))
        filetree._swap_in(temp, final)
    assert final.read_text() == MINE and temp.exists()


SECOND = ".app.db-wal.ctxh-moved"


@no_fork
@pytest.mark.parametrize("stopped", ["forward", "inverse"])
def test_a_file_that_became_the_log_is_named_and_the_log_comes_back(trip, tmp_path, monkeypatch, stopped):  # noqa: F811
    """Two disks, and somebody makes a file with the second name of the log after a stop. The clean-up may put it at
    the place of the log: then the message says so, and when it is away the next try ends."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    pair = {DB: "db, log"}, {DB: "db, log"}
    way, at, ended, met = _Kinds(trip, tmp_path, FOLDER, False, *pair), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        snap, ((_, *steps),) = txn.snapshot(), txn.commit_steps()
        if stopped == "inverse":
            assert _run(monkeypatch, TWO, steps[0]) is None
            snap = txn.snapshot()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, TWO, steps[stopped == "inverse"], at)
        mine, log = t.a / "d" / SECOND, t.a / LOG
        if not ended and not mine.exists() and list(t.tmp.rglob("*.begun")):
            mine.write_text(MINE)
            told = _again(monkeypatch, TWO, t, snap, txn.staging)
            if log.exists() and log.read_text(errors="replace") == MINE:
                met += 1
                assert told and f"{log} is not the file the handover knows; it stays" in told, told
                assert all(str(path) in told for path in t.tmp.rglob("tree-backup/*/b*")), told
                log.rename(t.tmp / "mine")
                assert _again(monkeypatch, TWO, t, snap, txn.staging) is None, at
                assert tree_digest(t.a) == way.before and (t.tmp / "mine").read_text() == MINE
        shutil.rmtree(t.tmp)
    assert met >= 2


@pytest.mark.parametrize("since", ["a program wrote to it", "it is gone", "a program has it open"])
@pytest.mark.parametrize("disk", ["one disk", NONE])
def test_the_log_from_before_has_no_database(trip, tmp_path, monkeypatch, disk, since):  # noqa: F811
    """Only the log was changed there, and here the program has closed the database since: the log is gone. The one from
    before is not for a database that was written to; the message says what to do with it, and that ends it."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db, log"}, {LOG: "there\n"}).ready(1)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    assert _run(monkeypatch, disk, forward) is None
    before, db = _rows(t.a / DB, tmp_path), t.a / DB
    (t.a / LOG).unlink()
    if since == "a program wrote to it":
        con = sqlite3.connect(db, isolation_level=None)
        con.execute("insert into t values(7000, 'typed')")
        con.close()
        before = before | {(7000, "typed")}
    elif since == "it is gone":
        db.unlink()
    with monkeypatch.context() as patch:
        if since == "a program has it open":
            patch.setattr(filetree.companions, "locked", lambda path, **kw: os.fsdecode(path) == str(db))
        told = _run(patch, disk, inverse) or ""
    (log,) = t.tmp.rglob("tree-backup/*/*-wal")
    assert f"nothing lies at {t.a / LOG}, and the file from before is {log} (" in told, told
    if since == "a program has it open":
        assert f"a program has {db} open: close it, then try again" in told, told
    else:
        assert f"it belongs to {db} as that was before" in told and "cp -p" in told and "then try again" in told, told
        assert _run(monkeypatch, disk, inverse) == told
        log.rename(t.tmp / "log")
    assert _run(monkeypatch, disk, inverse) is None and (t.a / LOG).exists() == (since == "a program has it open")
    if since == "a program wrote to it":
        assert _rows(db, tmp_path) == before


@pytest.mark.parametrize("beside", ["d/k", "d/notes.txt"], ids=["nobody needs its name", "its name is needed"])
def test_a_program_that_only_has_a_file_open_does_not_keep_it_here(trip, tmp_path, monkeypatch, beside):  # noqa: F811
    """It opens the file in the moment in which the undo takes it from its place, and writes nothing."""
    note = "d/.notes.txt.ctxh-moved"
    t = _Kinds(trip, tmp_path, FOLDER, False, {beside: "one\n"}, {beside: "two\n", note: "theirs\n"}).ready(1)
    before, look, program = tree_digest(t.a), filetree.companions.still_open, []
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    assert _run(monkeypatch, "one disk", forward) is None

    def looks(path):
        said = look(path)
        if os.fsdecode(path) == str(t.a / note) and not program:
            program.append((t.a / note).open("r+"))
        return said

    with monkeypatch.context() as patch:
        patch.setattr(filetree.companions, "still_open", looks)
        told = _outcome(inverse)
    assert program, told
    if beside == "d/k":  # nobody waits for the name: the file goes, open as it is
        assert told is None and tree_digest(t.a) == before, told
    program[0].close()
    assert _outcome(inverse) is None and tree_digest(t.a) == before


@pytest.mark.parametrize("name", [DB, LOG, "d/k"])
def test_a_link_goes_to_another_disk_and_comes_back(trip, tmp_path, monkeypatch, name):  # noqa: F811
    here, there = {DB: "db", "d/k": "k\n", name: "-> ../w.txt"}, {DB: "db", "d/k": "there\n"}
    t = _Kinds(trip, tmp_path, FOLDER, False, here, there | ({LOG: ""} if name == LOG else {})).ready(1)
    before, txn = tree_digest(t.a), t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    assert _run(monkeypatch, TWO, forward) is None and not (t.a / name).is_symlink()
    links = [os.readlink(path) for path in t.tmp.rglob("tree-backup/*/*") if path.is_symlink()]
    assert links == ["../w.txt"]
    assert _run(monkeypatch, TWO, inverse) is None and tree_digest(t.a) == before
