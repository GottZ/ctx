"""The plugin dies in the middle of a return. A program opens the database before the next start and stays (0.1.14).

A program that closes the database takes its log away with it, and what it saved is in one file then. One that stays has
it in the log, writes on into the files it has open, and never learns that others have taken their places. Here the
plugin dies for real: a process of its own that ends before one of the calls that move a file, with nothing after it.
"""

from __future__ import annotations

import os
import shutil
import sqlite3
import sys
import time
from pathlib import Path

import pytest

from ctx_handover.engine import companions, exchange, filetree, gitapply
from ctx_handover.tests.unit.E.test_companion_files import KINDS, _connect, _prepare_update, _Program, _rows
from ctx_handover.tests.unit.E.test_database_moves import DISKS, FOLDER, REPO, _Case, _outcome, _read
from ctx_handover.tests.unit.E.test_return_keeps import Trip, _resumed, trip  # noqa: F401 (fixture)

pytestmark = pytest.mark.skipif(sys.platform != "linux", reason="only Linux says who has a file open")

EVERY = bool(os.environ.get("CTXH_ALL_MOVES"))
MOVES = ("rename", "replace", "link", "unlink", "rmdir")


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


@pytest.mark.parametrize("parts", ["both", "deleted"] if EVERY else ["both"])
@pytest.mark.parametrize("since", SINCE)
@pytest.mark.parametrize("then", ["goes on", "is taken back", "had been taken back"])
@pytest.mark.parametrize("disk", ["one disk", *DISKS])
@pytest.mark.parametrize(("kind", "tracked"), CASES, ids=["folder", "repo", "repo-tracked"])
def test_a_program_that_stays(trip, tmp_path, monkeypatch, kind, tracked, disk, then, since, parts):  # noqa: F811
    if not EVERY and kind is REPO and (disk != "one disk" or (tracked, since) == (True, "reads")):
        pytest.skip("the same code as in a folder: CTXH_ALL_MOVES")
    """``had been taken back``: it dies in the inverse of a step that had come to its end."""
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
        finally:
            program.ends()
        done = then == "goes on" and told[0] is None
        assert not any("git read-tree" in (text or "") for text in told), f"{where}: {told}"
        case.holds(t, txn, None if done else " from before ".join(text or "" for text in ("", *told)), saved, where)
        shutil.rmtree(case.here)
    assert at > 3


# -- one place each ---------------------------------------------------------------------------------------------------


def _crashed(case, t: Trip, monkeypatch, *, inverse: bool = False, prepare=Trip.prepare_back):
    """The step (or, after it, its ``inverse``) dies with everything in place but the database."""
    txn = prepare(t)
    ((_, forward, back),) = txn.commit_steps()
    if inverse:
        forward()
    snap, place = txn.snapshot(), exchange.place
    child = os.fork()
    if not child:
        with monkeypatch.context() as patch:
            at = os.fsencode(case.db)
            patch.setattr(exchange, "place", lambda src, dst: os._exit(9) if dst == at else place(src, dst))
            _outcome(back if inverse else forward)
            os._exit(0)
    assert os.waitstatus_to_exitcode(os.waitpid(child, 0)[1]) == 9
    assert Path(f"{case.db}-wal").exists() and not case.db.exists()
    return _resumed(t, snap, txn.staging)


@KINDS
def test_a_database_somebody_put_there_while_an_inverse_was_dead(trip, tmp_path, monkeypatch, kind):  # noqa: F811
    """What had arrived is away then, and the log from before is in its place. A database that is copied there is not
    the one that had arrived."""
    case = _Stays(trip, kind, tmp_path, "both")
    txn = _crashed(case, case.ready(), monkeypatch, inverse=True)
    con = _connect(tmp_path / "other.db", "delete")
    con.execute("insert into t values(1, 'mine')")
    con.close()
    shutil.copy2(tmp_path / "other.db", case.db)
    ((_, _, inverse),) = txn.commit_steps()
    assert "from before" in (_outcome(inverse) or "")
    assert _rows(case.db, tmp_path) == {(1, "mine")} and not Path(f"{case.db}-wal").exists()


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


LEAVING, GONE, KEPT = ".app.db.ctxh-copy", ".app.db.ctxh-moved", ".app.db.ctxh-kept"


@pytest.mark.parametrize(
    ("place", "slot", "then"),
    [
        ({"app.db": "2"}, {LEAVING: "1"}, ("2", None)),
        ({GONE: "1"}, {LEAVING: "1"}, ("1", None)),
        ({GONE: "1", "app.db": "2"}, {LEAVING: "1"}, ("2", "1")),
        ({"app.db": "2"}, {GONE: "1"}, ("2", None)),
        ({LEAVING: "1"}, {GONE: "1"}, (None, "1")),
        ({LEAVING: "1", "app.db": "2"}, {GONE: "1"}, ("2", "1")),
        ({"app.db": "2"}, {KEPT: "1"}, ("2", "1")),
        ({}, {KEPT: "1", "app.db": "1"}, (None, "1")),
        ({LEAVING: "1", ".app.db.ctxh-part": "1"}, {"app.db": "1"}, (None, "1")),
    ],
    ids=[
        "about to leave",
        "leaving",
        "left, its place is taken",
        "arrived, a program wrote to it",
        "about to arrive",
        "about to arrive, its place is taken",
        "one for the program, one for the message",
        "about to be kept",
        "a copy that was not needed",
    ],
)
def test_on_the_way_between_two_disks(tmp_path, place, slot, then):
    """A database is in its slot when it has left its place, and only then: whoever goes on after a crash can tell what
    lies at the place, also when a program has written to it since."""
    for folder, files in (("place", place), ("slot", slot)):
        (tmp_path / folder).mkdir()
        for name, text in files.items():
            (tmp_path / folder / name).write_text(text)
    names = [os.fsencode(tmp_path / folder / "app.db") for folder in ("place", "slot")]
    exchange.tidy([exchange.Part(b"app.db", *names)])
    found = [{p.name: p.read_text() for p in (tmp_path / folder).iterdir()} for folder in ("place", "slot")]
    assert found == [{} if text is None else {"app.db": text} for text in then]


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


def test_the_names_of_many_backups(tmp_path):
    """One look at each, not at all the others as well: 30 000 files took 20 seconds."""
    rels = [b"d%d/f%d.js" % (n % 60, n) for n in range(30_000)] + [b"d/a.db", b"d/A.db", b"d/a.db-wal"]
    group, before = companions.groups(tmp_path, rels), time.process_time()
    names = filetree._slot_names(sorted(rels), group)
    assert time.process_time() - before < 5
    assert len({name.lower() for name in names.values()}) == len(rels)
