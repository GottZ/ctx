"""The plugin dies in the middle of a return. A program opens the database before the next start and stays (0.1.14).

A program that closes the database takes its log away with it, and what it saved is in one file then. One that stays has
it in the log, writes on into the files it has open, and never learns that others have taken their places. Here the
plugin dies for real: a process of its own that ends before one of the calls that move a file, with nothing after it.
"""

from __future__ import annotations

import errno
import os
import shutil
import sqlite3
import sys
import time
from dataclasses import replace
from pathlib import Path

import pytest

from ctx_handover.engine import companions, exchange, filetree, gitapply
from ctx_handover.engine.errors import HandoverError
from ctx_handover.engine.model import DestMode
from ctx_handover.tests.fakes.repo_builder import RepoBuilder
from ctx_handover.tests.unit.E.test_companion_files import KINDS, _connect, _prepare_update, _Program, _rows
from ctx_handover.tests.unit.E.test_database_moves import DISKS, FOLDER, PARTS, REPO, _Case, _outcome, _read
from ctx_handover.tests.unit.E.test_return_keeps import Trip, _resumed, trip  # noqa: F401 (fixture)

pytestmark = [
    pytest.mark.skipif(sys.platform != "linux", reason="only Linux says who has a file open"),
    pytest.mark.filterwarnings("ignore:.*use of fork:DeprecationWarning"),  # the other threads wait for work
]

EVERY = bool(os.environ.get("CTXH_ALL_MOVES"))
MOVES = ("rename", "replace", "link", "unlink", "rmdir")
CHECKPOINT = "pragma wal_checkpoint(truncate)"


def _before_every_move(patch, act, disk: str) -> None:
    """``act()`` before each move of the database and what belongs to it, or of any file (``CTXH_ALL_MOVES``). Not of
    any where no file can have a second name: an ordinary file gets its place there with an empty one (``_swap_in``),
    and that stays when the step dies."""
    any_file = EVERY and disk != "no second names"

    def watched(run):
        def call(*args, **kw):
            if any_file or b"app.db" in b"".join(os.fsencode(a) for a in args if isinstance(a, (str, bytes, Path))):
                act()
            return run(*args, **kw)

        return call

    for name in MOVES:
        patch.setattr(os, name, watched(getattr(os, name)))


def _dies(patch, disk: str, step, at: int) -> bool:
    """``step`` in a process that ends before move number ``at``. False: it came to its end first."""
    child = os.fork()
    if not child:
        code = 1
        try:
            count = 0

            def act() -> None:
                nonlocal count
                count += 1
                if count == at:
                    os._exit(9)

            DISKS.get(disk, lambda patch: None)(patch)
            _before_every_move(patch, act, disk)
            _outcome(step)
            code = 0
        finally:
            os._exit(code)
    code = os.waitstatus_to_exitcode(os.waitpid(child, 0)[1])
    assert code in (0, 9)
    return code == 9


class _Stays(_Case):
    def whole(self, saved: set[int], where: str) -> None:
        """What lies at the place at this moment is one version with everything that is told to be saved in it."""
        try:
            now = _read(self.db, self.here)
        except sqlite3.DatabaseError as exc:
            files = {p.name: p.stat().st_size for p in self.db.parent.iterdir()}
            raise AssertionError(f"{where}: {exc}, {files}") from exc
        if now is None:
            return
        ours = {row for row in now if row[1] != "typed"}
        assert ours in (self.before, self.theirs or set(), set()), f"{where}: half a version, {len(ours)} rows"
        assert saved <= {n for n, text in now if text == "typed"} or not saved, f"{where}: saved rows are not there"


SINCE = {
    "writes": ["create table if not exists t(id integer primary key, text)", "insert into t values(7000, 'typed')"],
    "reads": ["select count(*) from sqlite_master"],
    "only opens": [],
}
CASES = [(FOLDER, False), (REPO, False), (REPO, True)]
QUICK = [("both", "writes"), ("both", "only opens"), ("only the mode", "writes")]  # in a repository


@pytest.mark.parametrize("parts", PARTS if EVERY else ["both", "only the mode"])
@pytest.mark.parametrize("since", SINCE)
@pytest.mark.parametrize("then", ["goes on", "is taken back", "had been taken back"])
@pytest.mark.parametrize("disk", ["one disk", *DISKS])
@pytest.mark.parametrize(("kind", "tracked"), CASES, ids=["folder", "repo", "repo-tracked"])
def test_a_program_that_stays(trip, tmp_path, monkeypatch, kind, tracked, disk, then, since, parts):  # noqa: F811
    """``had been taken back``: it dies in the inverse of a step that had come to its end. At the end the program copies
    its log into the database: before that what it reads is whole even when the plugin has replaced the file it has
    open, and its rows are in the log only."""
    if not EVERY and kind is REPO and (disk != "one disk" or (parts, since) not in QUICK):
        pytest.skip("the same code as in a folder: CTXH_ALL_MOVES")
    case, at = _Stays(trip, kind, tmp_path, parts, tracked), 0
    while True:
        at += 1
        t = case.ready()
        txn = t.prepare_back()
        assert txn.dests()[0][1] == str(t.a), txn.warnings
        snap = txn.snapshot()
        ((_, step, inverse),) = txn.commit_steps()
        if then == "had been taken back":
            step, _ = inverse, step()
            snap = txn.snapshot()
        with monkeypatch.context() as patch:
            if not _dies(patch, disk, step, at):
                break
        where = f"died before move {at}"
        if not case.db.parent.is_dir():
            shutil.rmtree(case.here)
            continue
        program, saved, told = _Program(case.db), set(), []
        try:
            if all(program.says(line) == "done" for line in SINCE[since]) and since == "writes":
                saved.add(7000)
            for turn in range(2):  # again: what a run has left has to be as good a start as what the crash left
                txn = _resumed(t, snap, txn.staging)
                ((_, forward, inverse),) = txn.commit_steps()
                with monkeypatch.context() as patch:
                    DISKS.get(disk, lambda patch: None)(patch)
                    _before_every_move(patch, lambda saved=saved, where=where: case.whole(saved, where), disk)
                    told.append(_outcome(forward if then == "goes on" else inverse))
                    if then == "goes on" and told[-1] is not None:
                        told.append(_outcome(txn.discard))  # what the job does with a step that was refused
                case.whole(saved, f"{where}, run {turn + 1}")
                if then == "goes on":
                    break
            if since != "writes":
                program.says(SINCE["writes"][0])
            if program.says("insert into t values(7001, 'typed')") == "done":
                saved.add(7001)
            program.says(CHECKPOINT)
        finally:
            program.ends()
        done = then == "goes on" and told[0] is None
        assert not list(t.a.rglob("*.ctxh-[cmkp]*")), f"{where}: a file with a name of the plugin"
        assert not any("git read-tree" in (text or "") for text in told), f"{where}: {told}"
        case.holds(t, txn, None if done else " from before ".join(text or "" for text in ("", *told)), saved, where)
        shutil.rmtree(case.here)
    assert at > 3


# -- one place each ---------------------------------------------------------------------------------------------------


def _crashed(case, t: Trip, monkeypatch, *, inverse: bool = False, prepare=Trip.prepare_back, disk: str = ""):
    """The step (or, after it, its ``inverse``) dies with everything in place but the database. From another ``disk``:
    with the copy beside the place."""
    txn = prepare(t)
    ((_, forward, back),) = txn.commit_steps()
    if inverse:
        forward()
    snap, link = txn.snapshot(), exchange._link
    child = os.fork()
    if not child:
        with monkeypatch.context() as patch:
            at, near = os.fsencode(case.db), b".ctxh-copy" if disk == "two disks" else b""
            DISKS.get(disk, lambda patch: None)(patch)

            def dies(src: bytes, dst: bytes) -> bool:
                if dst == at and src.endswith(near):
                    os._exit(9)
                return link(src, dst)

            patch.setattr(exchange, "_link", dies)
            _outcome(back if inverse else forward)
            os._exit(0)
    assert os.waitstatus_to_exitcode(os.waitpid(child, 0)[1]) == 9
    assert Path(f"{case.db}-wal").exists() == (case.parts != "no log") and not case.db.exists()
    return _resumed(t, snap, txn.staging)


@pytest.mark.parametrize("disk", ["one disk", "no second names"])
@pytest.mark.parametrize("step", ["forward", "inverse"])
@KINDS
def test_a_database_somebody_put_beside_a_log_that_waits(trip, tmp_path, monkeypatch, kind, step, disk):  # noqa: F811
    """What was there is away, and the log of what comes is in its place already. A database that is copied there is not
    the one that had arrived, nor the one from before."""
    case = _Stays(trip, kind, tmp_path, "both")
    txn = _crashed(case, case.ready(), monkeypatch, inverse=step == "inverse", disk=disk)
    con = _connect(tmp_path / "other.db", "delete")
    con.execute("insert into t values(1, 'mine')")
    con.close()
    shutil.copy2(tmp_path / "other.db", case.db)
    ((_, _, inverse),) = txn.commit_steps()
    assert "from before" in (_outcome(inverse) or "")
    assert _rows(case.db, tmp_path) == {(1, "mine")} and not Path(f"{case.db}-wal").exists()


@pytest.mark.parametrize("then", ["goes on", "is taken back"])
@pytest.mark.parametrize("second", ["the log", "both (0.1.13)"])
@pytest.mark.parametrize("name", ["app.db", "App.DB"])
def test_git_a_second_name_takes_nothing_from_a_database_that_stayed(trip, tmp_path, monkeypatch, name, second, then):  # noqa: F811
    """The step died before the database left. What it had in its folder by then is a second name, and says nothing
    about the version a program is at work with: that one lies at its place, whatever the letters of its name."""
    case = _Stays(trip, REPO, tmp_path, "only the mode")
    case.NAME = name
    t = case.ready()
    txn = t.prepare_back()
    snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()
    child = os.fork()
    if not child:
        monkeypatch.setattr(exchange, "_aside", lambda part: os._exit(9))
        _outcome(forward)
        os._exit(0)
    assert os.waitstatus_to_exitcode(os.waitpid(child, 0)[1]) == 9
    old = gitapply._step_dir(t.git, t.a, txn.items[0].state) / "old/data"
    assert [p.name for p in old.iterdir()] == [f"{name}-wal"]
    if second != "the log":
        os.link(case.db, old / name)
    program = _Program(case.db, *SINCE["writes"])
    files = [case.db, Path(f"{case.db}-wal")]
    was = [p.stat().st_ino for p in files]
    try:
        for _ in range(2):
            ((_, forward, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
            told = _outcome(forward if then == "goes on" else inverse)
            assert told and [p.stat().st_ino for p in files] == was, told
        assert program.says("insert into t values(7001, 'typed')") == program.says(CHECKPOINT) == "done"
    finally:
        program.ends()
    assert _rows(case.db, tmp_path) == case.before | {(7000, "typed"), (7001, "typed")}


def test_git_a_copy_to_another_disk_that_was_not_complete(trip, tmp_path):  # noqa: F811
    """What an inverse was taking away: the half of a copy is no file of the project."""
    case = _Stays(trip, REPO, tmp_path, "both")
    t = case.ready()
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    step = gitapply._step_dir(t.git, t.a, txn.items[0].state)
    for half in ("gone/data/app.db.part", "gone/data/.app.db.ctxh-part"):  # the first: as 0.1.13 called it
        (step / half).parent.mkdir(parents=True, exist_ok=True)
        (step / half).write_bytes(case.db.read_bytes()[:5000])
    assert _outcome(inverse) is None
    assert _rows(case.db, tmp_path) == case.before and not step.exists() and not list(t.a.rglob("*part*"))


@pytest.mark.parametrize("parts", ["both", "no log"])
@KINDS
def test_a_version_on_its_way_from_another_disk(trip, tmp_path, monkeypatch, kind, parts):  # noqa: F811
    """The only complete file of the version from before has a name that no slot has. Whoever comes next finds it, also
    when all that is left to do is to clean up."""
    case = _Stays(trip, kind, tmp_path, parts)
    t = case.ready()
    txn = _crashed(case, t, monkeypatch, inverse=True, disk="two disks")
    ((_, _, inverse),) = txn.commit_steps()
    filetree.discard(txn.items[0].state) if kind is FOLDER else inverse()
    assert _rows(case.db, tmp_path) == case.before and not list(t.a.rglob("*.ctxh-[cm]*"))


def _half_way(final: Path, slot: Path) -> filetree.TreeApplyState:
    """``slot`` is on another disk, and the step died just before its copy got the place."""
    slot.parent.mkdir()
    for name in (exchange._copied(os.fsencode(final)), exchange._near(os.fsencode(slot))):
        Path(os.fsdecode(name)).write_text("here")
    parts = {"staged": (), "backups": ((final, slot),), "removed": (), "skipped": (), "fingerprint": {}}
    return filetree.TreeApplyState(dest=final.parent, mode=DestMode.UPDATE, partial=None, **parts)


def test_cleaning_up_brings_back_the_only_file(tmp_path):
    final, slot = tmp_path / "app.db", tmp_path / "backup/b0000001"
    filetree.discard(_half_way(final, slot))
    assert final.read_text() == "here" and not list(slot.parent.iterdir()) and not list(tmp_path.glob(".app*"))


def test_a_version_that_was_on_its_way_from_where_the_message_said(tmp_path):
    """A part that is the same on both sides waits beside its place, or with the rest of its database when that is what
    the message names (``held``)."""
    final, waits, parked = (tmp_path / n for n in ("app.db", ".app.db.ctxh-1.held", "backup/b0000001"))
    state = _half_way(final, parked)
    filetree._tidy(replace(state, backups=(), held=((final, waits, parked),)))
    assert parked.read_text() == "here" and len(list(parked.parent.iterdir())) == 1
    assert not final.exists() and not list(tmp_path.glob(".app*"))


@pytest.mark.parametrize("times", [1, 2])
def test_git_an_empty_database_that_stays_open_beside_a_tracked_one(trip, tmp_path, monkeypatch, times):  # noqa: F811
    """The program found none and is about to fill it. git leaves an empty file too when it is killed, but nobody has
    that one open. What was there before is named, although the last commit has it."""
    case = _Stays(trip, REPO, tmp_path, "both", tracked=True)
    t = case.ready()
    txn, program = _crashed(case, t, monkeypatch), _Program(case.db)
    try:
        for _ in range(times):
            ((_, _, inverse),) = txn.commit_steps()
            case.holds(t, txn, _outcome(inverse) or "", set(), "it stays open")
        for line in SINCE["writes"]:
            assert program.says(line) == "done"
    finally:
        program.ends()
    assert _rows(case.db, tmp_path) == {(7000, "typed")}


@pytest.mark.parametrize("content", ["a database", "a text"])
def test_git_an_empty_file_of_a_program_in_the_place_of_a_tracked_one(trip, tmp_path, content):  # noqa: F811
    """What it is about to become only the version from before can tell. A database is named, a text that somebody
    emptied is in the last commit."""
    case = _Stays(trip, REPO, tmp_path, "no log", tracked=True)
    t = case.ready()
    name = "data/app.db" if content == "a database" else "w.txt"
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    (t.a / name).unlink()
    with open(t.a / name, "ab"):
        told = _outcome(inverse) or ""
    assert not (t.a / name).stat().st_size and ("before/data/app.db" in told) == (content == "a database")


def test_git_a_log_with_a_second_name_belongs_to_what_lies_there(trip, tmp_path, monkeypatch):  # noqa: F811
    """The inverse has put the version from before in its place and dies before the second name of the log goes. What a
    program writes then is in the log, under both names, and what had arrived is in nobody's hands."""
    case = _Stays(trip, REPO, tmp_path, "only the mode")
    t = case.ready()
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    snap, at = txn.snapshot(), 0

    def two_names() -> bool:
        gone = list(t.a.glob(".git/ctxh-step-*/gone/data/app.db"))
        return case.db.exists() and bool(gone) and case.db.stat().st_ino != gone[0].stat().st_ino

    while not two_names():
        at += 1
        assert at < 40, "it never came to the point this is about"
        ((_, _, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
        with monkeypatch.context() as patch:
            _dies(patch, "one disk", inverse, at)
    program = _Program(case.db, *SINCE["writes"])
    try:
        ((_, _, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
        told = _outcome(inverse) or ""
        assert "what it wrote is in" not in told
    finally:
        program.ends()
    case.holds(t, txn, told, {7000}, "a program wrote")
    assert not list(t.a.glob(".git/ctxh-*"))


@pytest.mark.parametrize("ignored", [False, True])
@pytest.mark.parametrize("what", ["a file", "a link", "what had arrived"])
def test_git_what_took_the_place_of_a_folder_is_not_deleted(trip, what, ignored):  # noqa: F811
    """The other machine had deleted the folder. git takes away what lies there now when the folder comes back."""
    t = trip(REPO)
    (t.a / "dir").mkdir(parents=True)
    (t.a / "dir/a.txt").write_text("one\n")
    (t.a / ".gitignore").write_text("dir\n" if ignored else "nothing\n")
    r = RepoBuilder.init(t.a)
    r.run("add", "-f", "dir/a.txt", ".gitignore")
    r.commit("one")
    t.go()
    shutil.rmtree(t.b / "dir")
    if what == "what had arrived":
        (t.b / "dir").write_text("arrived\n")
        RepoBuilder(t.b).run("add", "-f", "dir")
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    if what == "a file":
        (t.a / "dir").write_text("mine\n")
    elif what == "a link":
        (t.a / "dir").symlink_to(t.root)
    told = _outcome(inverse)
    if what == "what had arrived":
        assert told is None and (t.a / "dir/a.txt").read_text() == "one\n"
        return
    assert "move it away" in told and ((t.a / "dir").is_symlink() or (t.a / "dir").read_text() == "mine\n")
    (t.a / "dir").unlink()
    assert _outcome(inverse) is None and (t.a / "dir/a.txt").read_text() == "one\n"


@pytest.mark.parametrize("flag", ["--skip-worktree", "--assume-unchanged"])
def test_git_an_update_does_not_speak_of_a_database_it_leaves_alone(trip, tmp_path, flag):  # noqa: F811
    """git is told not to look at it, and it has changes of its own. Nothing of the step is about it."""
    case = _Stays(trip, REPO, tmp_path, "no log", tracked=True)
    t = case.ready()
    shutil.copy2(case.db, t.b / "data/app.db")
    RepoBuilder(t.a).run("update-index", flag, "data/app.db")
    _Program(case.db, *SINCE["writes"]).ends()
    ((_, forward, inverse),) = _prepare_update(t).commit_steps()
    forward()
    assert _outcome(inverse) is None and (7000, "typed") in _rows(case.db, tmp_path)


def test_a_database_that_left_before_anybody_asked_comes_back(tmp_path, monkeypatch):
    """The step died between the move and the question. A program had written to it, and had taken its journal away: the
    second name of that one is worth nothing any more, and would take back what was saved."""
    place, slot = tmp_path / "proj", tmp_path / "slot"
    for folder in (place, slot):
        folder.mkdir()
    for name in ("app.db", "app.db-journal"):
        (place / name).write_text("as it was")
    names = ("app.db", "app.db-journal")
    parts = [exchange.Part(n.encode(), os.fsencode(place / n), os.fsencode(slot / n)) for n in names]
    aside = exchange._aside

    def writes(p: exchange.Part) -> bytes:
        (place / "app.db").write_text("written to")
        (place / "app.db-journal").unlink()
        return aside(p)

    monkeypatch.setattr(exchange, "_aside", writes)
    monkeypatch.setattr(companions, "in_hand", lambda *a: os._exit(9))
    child = os.fork()
    if not child:
        exchange.take(parts)
        os._exit(0)
    assert os.waitstatus_to_exitcode(os.waitpid(child, 0)[1]) == 9
    exchange.tidy(parts)
    assert {p.name: p.read_text() for p in place.iterdir()} == {"app.db": "written to"}
    assert not (slot / "app.db").exists()


def test_git_a_database_in_use_is_not_written_anew(trip, tmp_path, monkeypatch):  # noqa: F811
    """Only its permissions had changed there, and the step died before it moved anything. What lies there is as it was,
    but for the log a program writes to: git, which has read the other tree by then, would make a new file of it."""
    case = _Stays(trip, REPO, tmp_path, "only the mode", tracked=True)
    t = case.ready()
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    snap, child = txn.snapshot(), os.fork()
    if not child:
        with monkeypatch.context() as patch:
            DISKS["two disks"](patch)
            patch.setattr(exchange, "_aside", lambda *a: os._exit(9))
            _outcome(forward)
            os._exit(0)
    assert os.waitstatus_to_exitcode(os.waitpid(child, 0)[1]) == 9
    program, inode = _Program(case.db, *SINCE["writes"]), case.db.stat().st_ino
    try:
        ((_, _, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
        told = _outcome(inverse) or ""
        assert case.db.stat().st_ino == inode
        assert program.says("insert into t values(7001, 'typed')") == "done"
    finally:
        program.ends()
    case.holds(t, txn, told, {7000, 7001}, "a program writes")


@pytest.mark.parametrize("parts", ["both", "new"])
def test_a_version_that_had_arrived_and_is_in_use_is_named(trip, tmp_path, monkeypatch, parts):  # noqa: F811
    """The inverse died with it in its hands, before it could ask who has it open, and another program made a database
    in its place. ``new``: there was none here before, so there is no version from before to name."""
    case = _Stays(trip, FOLDER, tmp_path, parts)
    t = case.ready()
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    snap, program, child = txn.snapshot(), _Program(case.db), os.fork()
    if not child:
        with monkeypatch.context() as patch:
            patch.setattr(companions, "in_hand", lambda *a: os._exit(9))
            _outcome(inverse)
            os._exit(0)
    assert os.waitstatus_to_exitcode(os.waitpid(child, 0)[1]) == 9 and not case.db.exists()
    try:
        _Program(case.db, *SINCE["writes"]).ends()
        ((_, _, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
        told = _outcome(inverse) or ""
    finally:
        program.ends()
    case.holds(t, txn, told, {7000}, "a program made another one")
    arrived = list(case.db.parent.glob(".app.db*.ctxh-*"))
    assert len(arrived) == 2 and all(str(p) in told for p in arrived)


def test_git_what_an_update_had_replaced_is_named_too(trip, tmp_path, monkeypatch):  # noqa: F811
    """The repository was clean, so the last commit has the database from before: nobody would look there."""
    case = _Stays(trip, REPO, tmp_path, "both", tracked=True)
    t = case.ready()
    txn = _crashed(case, t, monkeypatch, prepare=_prepare_update)
    _Program(case.db, *SINCE["writes"]).ends()
    ((_, _, inverse),) = txn.commit_steps()
    case.holds(t, txn, _outcome(inverse) or "", {7000}, "a program wrote")


@pytest.mark.parametrize("stays", [True, False])
def test_a_database_half_way_to_another_disk(tmp_path, stays):
    """0.1.13 gave the copy the name of the slot before it asked who has the database open. The file the program has
    open is the one beside the place, so that is the one that comes back."""
    (tmp_path / "slot").mkdir()
    place, slot, near = tmp_path / "app.db", tmp_path / "slot/app.db", tmp_path / ".app.db.ctxh-moved"
    con = _connect(place, "delete")
    con.execute("insert into t values(1, 'here')")
    con.close()
    shutil.copy2(place, slot)
    program = _Program(place) if stays else None
    place.rename(near)
    exchange.tidy([exchange.Part(b"app.db", os.fsencode(place), os.fsencode(slot))])
    assert not near.exists() and slot.exists() and place.exists() == stays
    if program is not None:
        assert program.says("insert into t values(7000, 'typed')") == "done"
        program.ends()
        assert (7000, "typed") in _rows(place, tmp_path)


@pytest.mark.parametrize("disk", ["one disk", *DISKS])
@pytest.mark.parametrize("way", ["take", "put"])
def test_a_database_is_in_its_slot_or_at_its_place(tmp_path, monkeypatch, disk, way):
    """After a stop before any move, and whatever a program wrote to the database at the place since (or it has both
    names for a moment: then it is one file). Where it is, its log is as well."""
    at, names, before = 0, ("app.db", "app.db-wal"), "as it was"
    while True:
        at += 1
        place, slot = (tmp_path / f"{folder}{at}" for folder in ("proj", "ctxh-step"))
        for folder in (place, slot):
            folder.mkdir()
        for name in names:
            ((place if way == "take" else slot) / name).write_text(before)
        parts = [exchange.Part(n.encode(), os.fsencode(place / n), os.fsencode(slot / n)) for n in names]
        with monkeypatch.context() as patch:
            if not _dies(patch, disk, lambda parts=parts: getattr(exchange, way)(parts), at):
                break
        saved = [name for name in names if (place / "app.db").exists()]
        for name in saved:
            with open(place / name, "a") as fh:
                fh.write(", and written to")
        exchange.tidy(parts)
        both = [folder / "app.db" for folder in (place, slot) if (folder / "app.db").exists()]
        if len(both) == 2 and both[0].samefile(both[1]):
            both.pop().unlink()
        there, away = ({p.name: p.read_text() for p in folder.iterdir()} for folder in (place, slot))
        assert ("app.db" in there) != ("app.db" in away), f"stopped before move {at}: {there}, {away}"
        has = there if "app.db" in there else away
        assert has is there or not saved
        assert "app.db" in has and has["app.db-wal"] == has["app.db"], f"stopped before move {at}: {there}, {away}"
        assert not [n for n in (*there, *away) if n not in names]
    assert at > 3


def test_a_log_that_is_in_one_of_its_slots_does_not_come_back(tmp_path):
    """It had lost its name at the place when the step died, and it was the log of the version that had arrived. What a
    program has put there since is another database, also when somebody still has the log open."""
    for folder in ("proj", "before", "arrived"):
        (tmp_path / folder).mkdir()
    place, before, arrived = (tmp_path / folder / "app.db-wal" for folder in ("proj", "before", "arrived"))
    (place.parent / "app.db").write_text("made since")
    before.write_text("another log")
    arrived.write_text("the log")
    os.link(arrived, place.with_name(".app.db-wal.ctxh-moved"))
    with open(arrived, "ab") as still:
        exchange.tidy(exchange.Part(b"app.db-wal", os.fsencode(place), os.fsencode(n)) for n in (before, arrived))
        still.write(b" goes on")
    assert [p.name for p in place.parent.iterdir()] == ["app.db"] and arrived.read_text() == "the log goes on"


LEAVING, GONE, KEPT = ".app.db.ctxh-copy", ".app.db.ctxh-moved", ".app.db.ctxh-kept"


@pytest.mark.parametrize("like_it", [False, True])
@pytest.mark.parametrize(
    ("place", "slot", "then"),
    [
        ({"app.db": "2"}, {LEAVING: "1"}, ("2", "1")),
        ({GONE: "1"}, {LEAVING: "1"}, ("1", None)),
        ({GONE: "1", "app.db": "2"}, {LEAVING: "1"}, ("2", "1")),
        ({GONE: "1", "app.db": "2"}, {".app.db.ctxh-part": ""}, ("2", "1")),
        ({"app.db": "2"}, {GONE: "1"}, ("2", "1")),
        ({LEAVING: "1"}, {GONE: "1"}, (None, "1")),
        ({LEAVING: "1", "app.db": "2"}, {GONE: "1"}, ("2", "1")),
        ({GONE: "", "app.db": "2"}, {"app.db": "1"}, ("2", "1")),
        ({"app.db": "2"}, {KEPT: "1"}, ("2", "1")),
        ({}, {KEPT: "1", "app.db": "1"}, (None, "1")),
        ({LEAVING: "1", ".app.db.ctxh-part": "1"}, {"app.db": "1"}, (None, "1")),
    ],
    ids=[
        "another one where it was about to leave",
        "leaving",
        "left, its place is taken",
        "left without a copy, its place is taken",
        "another one where it had arrived",
        "about to arrive",
        "about to arrive, its place is taken",
        "an empty one was looked at",
        "one for the program, one for the message",
        "about to be kept",
        "a copy that was not needed",
    ],
)
def test_on_the_way_between_two_disks(tmp_path, place, slot, then, like_it):
    """A database is in its slot when it has left its place, and only then: whoever goes on after a crash can tell what
    lies at the place. What is not known to be the same file stays (``test_last_names``). ``like_it``: only its
    permissions have changed on the other machine, so what arrives has the same bytes and the same time; that one is
    thrown away when the return is taken back."""
    for folder, files in (("place", place), ("slot", slot)):
        (tmp_path / folder).mkdir()
        for name, text in files.items():
            (tmp_path / folder / name).write_text(text)
            os.utime(tmp_path / folder / name, (1, 1))
    at, *slots = (os.fsencode(tmp_path / folder / "app.db") for folder in ("place", "slot", "arrives"))
    (tmp_path / "arrives").mkdir()
    if like_it:
        (tmp_path / "arrives/app.db").write_text("1")
        os.utime(tmp_path / "arrives/app.db", (1, 1))
    exchange.tidy(exchange.Part(b"app.db", at, one) for one in slots)
    found = [{p.name: p.read_text() for p in (tmp_path / folder).iterdir()} for folder in ("place", "slot")]
    assert found == [{} if text is None else {"app.db": text} for text in then]


M, NEW, DELETED, SAME = b"M", b"A", b"D", b"same"


@pytest.mark.parametrize(
    ("change", "slots", "linked", "stays"),
    [
        (M, {"old": ["wal"], "new": ["", "wal"]}, "old", True),
        (M, {"old": ["", "wal"], "new": ["", "wal"]}, "new", False),
        (M, {"old": ["", "wal"], "new": ["wal"]}, "new", True),
        (M, {"old": ["", "wal"], "gone": ["wal"]}, "gone", True),
        (M, {"old": ["", "wal"], "gone": ["", "wal"]}, "old", False),
        (M, {"base": ["", "wal"], "gone": ["", "wal"]}, "base", False),
        (M, {"base": ["wal"], "gone": ["", "wal"]}, "base", True),
        (DELETED, {"old": ["", "wal"]}, "old", False),
        (DELETED, {"old": ["wal"]}, "old", True),
        (NEW, {"new": ["", "wal"]}, "new", False),
        (NEW, {"new": ["wal"]}, "new", True),
        (SAME, {"old": ["wal"], "new": ["wal"]}, "old", True),
        (SAME, {"old": ["", "wal"], "new": ["wal"]}, "new", False),
        (SAME, {"gone": ["", "wal"], "old": ["wal"]}, "old", False),
    ],
)
def test_git_whose_database_lies_there(tmp_path, change, slots, linked, stays):
    """Every state a step, or its inverse, can die in with a log at the place, and a database there that is none of its
    files as they are now: written to since, or made by somebody. ``linked``: the folder where the log has its second
    name. It goes only when the database of the step is away."""
    repo, where = tmp_path / "proj", tmp_path / "step"
    repo.mkdir()
    (repo / "app.db").write_text("what lies there")
    for folder, ends in slots.items():
        (where / folder).mkdir(parents=True)
        for end in ends:
            (where / folder / f"app.db{end and '-' + end}").write_text(f"{folder} {end}")
    os.link(where / linked / "app.db-wal", repo / "app.db-wal")
    changes = {n: gitapply._Change(change, (b"100644", b"1"), (b"100644", b"2")) for n in (b"app.db", b"app.db-wal")}
    near = {b"app.db"} if change == SAME else set()
    gitapply._part_from(repo, where, {n: c for n, c in changes.items() if n not in near}, near)
    assert (repo / "app.db-wal").exists() == stays and (repo / "app.db").read_text() == "what lies there"


@pytest.mark.parametrize("reads", [True, False])
def test_git_a_program_reads_a_database_that_0_1_13_had_copied(tmp_path, reads):
    """On two disks 0.1.13 gave the copy its name in the slot while the database was still at its place. A program that
    has it open in WAL mode is at work with the log beside it."""
    repo, old, new = tmp_path / "proj", tmp_path / "step/old", tmp_path / "step/new"
    con = _connect(repo / "app.db", "wal")
    con.execute("insert into t values(1, 'here')")
    program = _Program(repo / "app.db", "select count(*) from t") if reads else None
    for folder in (old, new):
        folder.mkdir(parents=True)
        shutil.copy2(repo / "app.db", folder)
    os.link(repo / "app.db-wal", old / "app.db-wal")
    if not reads:
        os.rename(repo / "app.db-wal", tmp_path / "wal")
        con.close()
        os.rename(tmp_path / "wal", repo / "app.db-wal")
    os.utime(repo / "app.db", (1, 1))  # written to since
    changes = {n: gitapply._Change(M, (b"100644", b"1"), (b"100644", b"2")) for n in (b"app.db", b"app.db-wal")}
    gitapply._part_from(repo, tmp_path / "step", changes, set())
    assert (repo / "app.db-wal").exists() == reads
    if program is not None:
        program.ends()
        con.close()


def test_a_database_that_left_for_another_disk_is_copied_anew(tmp_path, monkeypatch):
    """Its place is taken, and an earlier copy had not come to its end."""
    place, slot = tmp_path / "proj", tmp_path / "ctxh-step"
    for folder, files in ((place, {GONE: "1", "app.db": "2"}), (slot, {LEAVING: "1", ".app.db.ctxh-part": ""})):
        folder.mkdir()
        for name, text in files.items():
            (folder / name).write_text(text)
    DISKS["two disks"](monkeypatch)
    exchange.tidy([exchange.Part(b"app.db", os.fsencode(place / "app.db"), os.fsencode(slot / "app.db"))])
    found = [{p.name: p.read_text() for p in folder.iterdir()} for folder in (place, slot)]
    assert found == [{"app.db": "2"}, {"app.db": "1"}]


def test_a_database_in_use_leaves_no_copy_on_the_other_disk(tmp_path, monkeypatch):
    place, slot = tmp_path / "proj", tmp_path / "ctxh-step"
    for folder in (place, slot):
        folder.mkdir()
    for name in ("app.db", "app.db-wal"):
        (place / name).write_text(name)
    parts = [exchange.Part(n.encode(), os.fsencode(place / n), os.fsencode(slot / n)) for n in ("app.db", "app.db-wal")]
    DISKS["two disks"](monkeypatch)
    monkeypatch.setattr(companions, "in_hand", lambda *a: True)
    assert exchange.take(parts) == b"app.db"
    assert not list(slot.iterdir()) and {p.name: p.read_text() for p in place.iterdir()} == {
        n: n for n in ("app.db", "app.db-wal")
    }


def test_git_what_belongs_to_a_database_in_use_is_not_for_git(tmp_path):
    """Also a log that has gone since a program wrote to the database: git would put the one from before beside it.
    When the database is as it was, the log that is missing comes back."""
    (tmp_path / "data").mkdir()
    (tmp_path / "data/app.db").write_text("a database")
    parts = {b"data/app.db", b"data/app.db-wal"}
    assert gitapply._in_use(tmp_path, parts, {b"data/app.db"}) == parts
    assert gitapply._in_use(tmp_path, parts, set()) == {b"data/app.db"}


def test_git_a_step_that_failed_puts_the_database_back_first(trip, tmp_path, monkeypatch):  # noqa: F811
    """It waits beside its place when the disk fails, and somebody works with git at that moment: git changes nothing.
    The database is at its place again all the same, not under a name nobody looks for."""
    case = _Stays(trip, REPO, tmp_path, "no log")
    t = case.ready()
    ((_, forward, _),) = t.prepare_back().commit_steps()
    replace = os.replace

    def fails(src, dst, **kw) -> None:
        if os.fsdecode(dst).endswith("old/data/app.db"):
            (t.a / ".git/index.lock").touch()
            raise OSError(errno.EIO, "Input/output error")
        replace(src, dst, **kw)

    monkeypatch.setattr(os, "replace", fails)
    with pytest.raises((OSError, HandoverError)):
        forward()
    assert _rows(case.db, tmp_path) == case.before and [p.name for p in case.db.parent.iterdir()] == ["app.db"]


def test_git_a_store_whose_log_only_has_a_second_name(trip, tmp_path):  # noqa: F811
    """LevelDB: a program holds the lock of the folder, not one on the log it has open. The database has never
    left its place, so it is not at work with the version from before."""
    root, old = tmp_path / "proj", tmp_path / "old"
    for folder in (root / "db", old / "db"):
        folder.mkdir(parents=True)
    names = [b"db/CURRENT", b"db/MANIFEST-000001", b"db/000003.log"]
    for name, text in zip(names, ("MANIFEST-000001\n", "tables", "log"), strict=True):
        (root / os.fsdecode(name)).write_text(text)
    os.link(root / "db/000003.log", old / "db/000003.log")
    group = companions.groups(root, names)
    look = root, old, {b"db/000003.log"}, {}, group
    assert gitapply._still_used(*look) == set()
    os.rename(root / "db/CURRENT", old / "db/CURRENT")
    assert gitapply._still_used(*look) == set(group.values())


def test_an_empty_database_made_and_closed_while_the_log_arrives(tmp_path, monkeypatch):
    """A program looked for its database in that moment. The step sees the empty file before it moves the database
    there, and goes on."""
    (tmp_path / "new").mkdir()
    names = ["app.db", "app.db-wal"]
    for name in names:
        (tmp_path / "new" / name).write_bytes(b"SQLite format 3\0" + name.encode())
    parts = [exchange.Part(n.encode(), os.fsencode(tmp_path / n), os.fsencode(tmp_path / "new" / n)) for n in names]
    link = exchange._link

    def looked(src: bytes, dst: bytes) -> bool:
        if dst.endswith(b"app.db-wal"):
            (tmp_path / "app.db").touch()
        return link(src, dst)

    monkeypatch.setattr(exchange, "_link", looked)
    exchange.put(parts)
    assert [(tmp_path / n).read_bytes()[16:] for n in names] == [n.encode() for n in names]
    assert not list((tmp_path / "new").iterdir())


@pytest.mark.parametrize("stays", [True, False])
def test_an_empty_database_a_program_has_open_is_not_moved(tmp_path, monkeypatch, stays):
    """Not for a moment either: the step could die in it, and then the program has a file nobody finds."""
    place, slot = tmp_path / "app.db", tmp_path / "slot.db"
    slot.write_bytes(b"SQLite format 3\0")
    place.touch()
    moved, rename = [], os.rename
    monkeypatch.setattr(os, "rename", lambda *a: (moved.append(a), rename(*a)))
    with open(place, "ab") if stays else open(slot, "rb"):
        part = exchange.Part(b"app.db", os.fsencode(place), os.fsencode(slot))
        assert exchange.clear(part) != stays and place.exists() == stays and bool(moved) != stays


def test_the_names_of_many_backups(tmp_path):
    """One look at each, not at all the others as well: 30 000 files took 20 seconds."""
    rels = [b"d%d/f%d.js" % (n % 60, n) for n in range(30_000)] + [b"d/a.db", b"d/A.db", b"d/a.db-wal"]
    group, before = companions.groups(tmp_path, rels), time.process_time()
    names = filetree._slot_names(sorted(rels), group)
    assert time.process_time() - before < 5
    assert len({name.lower() for name in names.values()}) == len(rels)
