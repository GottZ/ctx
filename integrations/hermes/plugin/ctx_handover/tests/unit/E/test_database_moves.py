"""A program opens a database, or the plugin dies, between any two moves of a return (0.1.13).

A database and its log are two files, so there is always a moment between them. Whatever happens in it: what lies at the
place can be read, what a program was told is saved is there, and the version from before is either at the place or in
the files the message names. The databases and the programs here are real ones; the program is a process of its own that
opens the database, writes and closes it.
"""

from __future__ import annotations

import errno
import os
import re
import shutil
import sqlite3
import subprocess
import sys
from collections.abc import Sequence
from pathlib import Path

import pytest

from ctx_handover.engine import companions, exchange, gitapply
from ctx_handover.engine.errors import ConflictError, HandoverError
from ctx_handover.engine.model import ItemKind
from ctx_handover.tests.fakes.repo_builder import RepoBuilder
from ctx_handover.tests.unit.E.test_companion_files import (
    KINDS,
    _anew,
    _connect,
    _left_by_a_crash,
    _Program,
    _rows,
    _when,
)
from ctx_handover.tests.unit.E.test_return_keeps import Trip, _resumed, trip  # noqa: F401 (fixture)

_WRITER = """
import sqlite3, sys
con = sqlite3.connect("file:" + sys.argv[1] + "?mode=" + sys.argv[2], uri=True, isolation_level=None, timeout=0)
try:
    con.execute("create table if not exists t(id integer primary key, text)")
    if sys.argv[4] == "much":
        con.execute("begin")
        con.execute("delete from t where id % 3 = 0 and id < 5000")
        con.execute("create table much" + sys.argv[3] + " as select id, text || text || text as more from t")
        con.execute("commit")
    con.execute("insert into t values(?, 'typed')", (int(sys.argv[3]),))
    print("saved")
except sqlite3.Error as exc:
    print("told", exc)
con.close()
"""


class _Dies(BaseException):
    """The process is gone: nothing runs after it."""


class _Between:
    """``act()`` before every move, or before number ``at`` of them only."""

    MOVES = ("rename", "replace", "link", "unlink", "rmdir")

    def __init__(self, monkeypatch, act, at: int | None = None):
        self.at, self.act, self.count, self.busy = at, act, 0, False
        self.patch = monkeypatch
        for name in self.MOVES:
            monkeypatch.setattr(os, name, self._watched(getattr(os, name)))

    def _watched(self, run):
        def call(*args, **kw):
            if not self.busy and "app.db" in "".join(os.fsdecode(a) for a in args if isinstance(a, (str, bytes, Path))):
                self.count += 1
                if self.count == self.at:
                    self.busy = True
                    try:
                        self.act()
                    finally:
                        self.busy = False
            return run(*args, **kw)

        return call


def _write(path: Path, number: int, mode: str, much: str) -> bool:
    argv = [sys.executable, "-c", _WRITER, str(path), mode, str(number), much]
    return subprocess.run(argv, capture_output=True, text=True).stdout.startswith("saved")  # noqa: S603 - argv list


def _numbers(path: Path, tmp: Path) -> set[int]:
    return {n for n, text in _rows(path, tmp) if text == "typed"}


def _read(path: Path, tmp: Path) -> set | None:
    if not path.exists():
        return None
    try:
        return _rows(path, tmp)
    except sqlite3.OperationalError as exc:
        if "no such table" in str(exc):  # a program has just made it
            return set()
        raise


class _Case:
    """One return of a project with a database, made anew for every point. ``tracked``: git knows the database, and it
    is as in the last commit."""

    NAME = "app.db"

    def __init__(self, make, kind: ItemKind, tmp: Path, parts: str, tracked: bool = False):
        self.base, self.kind, self.tmp, self.parts, self.made = make(kind), kind, tmp, parts, 0
        self.tracked = tracked

    def ready(self) -> Trip:
        self.made += 1
        self.here = self.tmp / f"r{self.made}"
        home = self.here / "home"
        (home / "hermes-handover").mkdir(parents=True)
        (home / "hh").mkdir()
        t = Trip(self.base.git, self.here, home, home / "hh", home / "hermes-handover", self.kind)
        (t.a / "data").mkdir(parents=True)
        (t.a / ".gitignore").write_text("*-shm\n")
        (t.a / "w.txt").write_text("one\n")
        self.db = t.a / "data" / self.NAME
        if self.kind is ItemKind.GIT_REPO:
            RepoBuilder.init(t.a).commit_all("one")
        if self.parts == "no log":
            con = _connect(self.db, "delete")
            con.executemany("insert into t values(?, ?)", [(n, "here") for n in range(600)])
            con.close()
        elif self.parts != "new":
            _left_by_a_crash(self.db)
        if self.tracked:
            RepoBuilder(t.a).commit_all("two")
        t.go()
        there = t.b / "data" / self.NAME
        if self.parts == "only the log":
            log = there.with_name(f"{self.NAME}-wal")
            log.write_bytes(log.read_bytes() + b"\0" * 100)
        elif self.parts == "deleted":
            shutil.rmtree(there.parent)
        elif self.parts == "only the mode":
            there.chmod(0o755)
        elif self.parts in ("both", "new"):
            there.parent.mkdir(exist_ok=True)
            _left_by_a_crash(there, "there")
        else:
            there.with_name(f"{self.NAME}-wal").unlink(missing_ok=True)
            _anew(there)
        (t.b / "w.txt").write_text("two\n")
        self.before, self.theirs = _read(self.db, self.here) or set(), _read(there, self.here)
        return t

    def holds(self, t: Trip, txn, told: str | None, saved: set[int], where: str) -> None:
        """What must be true at the end, whatever happened."""
        now = _read(self.db, self.here) or set()
        wrote = {n for n, text in now if text == "typed"}
        assert saved <= wrote, f"{where}: a row that was saved is gone ({told})"
        ours = {row for row in now if row[1] != "typed"}
        edited = {row for row in self.before if row[0] % 3}  # the program's own work: ``much``
        w = (t.a / "w.txt").read_text()
        if told is None:
            theirs = self.theirs or set()
            assert w == "two\n" and ours in (theirs, {row for row in theirs if row[0] % 3}), where
            assert self.theirs is not None or saved or not list(t.a.rglob("app.db*")), f"{where}: a part was left"
            return
        assert w == "one\n", where
        if ours in (self.before, edited):
            return
        found = [Path(p) for p in re.findall(r"/[^\s,)]+", told.partition("from before")[2])]
        copies = [_rows(p, self.here) for p in found if p.is_file() and p.read_bytes()[:6] == b"SQLite"]
        assert self.before in copies, f"{where}: the version from before is not where the message says ({told})"


def _outcome(run) -> str | None:
    try:
        run()
    except HandoverError as exc:
        return exc.message
    return None


PARTS = ["both", "only the log", "log dropped", "deleted", "no log", "only the mode"]
FOLDER, REPO = ItemKind.FILE_TREE, ItemKind.GIT_REPO


def _cases(argument: str, quick: Sequence[str]):
    """Every combination for a folder. A repository takes ten times as long and moves its databases with the same code
    (``exchange``): the ones that differ, unless ``CTXH_ALL_MOVES`` is set."""
    some = (("both", "only the log", "deleted"), quick[-1:])
    parts, amounts = (PARTS, quick) if os.environ.get("CTXH_ALL_MOVES") else some
    cases = [(FOLDER, part, amount) for part in PARTS for amount in quick]
    cases += [(REPO, part, amount) for part in parts for amount in amounts]
    names = [f"{'repo' if kind is REPO else 'folder'}-{part}-{amount}" for kind, part, amount in cases]
    return pytest.mark.parametrize(("kind", "parts", argument), cases, ids=names)


@_cases("much", ["a row", "much"])
@pytest.mark.parametrize("step", ["forward", "inverse"])
def test_a_program_between_any_two_moves(trip, tmp_path, monkeypatch, kind, step, much, parts):  # noqa: F811
    case, at, met = _Case(trip, kind, tmp_path, parts), 0, 0
    while True:
        at += 1
        t = case.ready()
        txn = t.prepare_back()
        assert txn.dests()[0][1] == str(t.a), txn.warnings
        ((_, forward, inverse),) = txn.commit_steps()
        if step == "inverse":
            forward()
        saved: set[int] = set()

        def write(saved=saved) -> None:
            saved.update({7000} if _write(case.db, 7000, "rwc", much) else ())

        with monkeypatch.context() as patch:
            moves = _Between(patch, write, at)
            told = _outcome(forward if step == "forward" else inverse)
        if moves.count < at:
            break
        met += bool(saved)
        if step == "inverse" and told is None:
            told = ""
        case.holds(t, txn, told, saved, f"before move {at}")
        shutil.rmtree(case.here)
    assert (met or parts == "deleted") and at > 2  # no folder, no database


@_cases("since", ["nobody", "a row", "twice", "much"])
@pytest.mark.parametrize("then", ["goes on", "is taken back"])
def test_the_plugin_dies_between_any_two_moves(trip, tmp_path, monkeypatch, kind, then, since, parts):  # noqa: F811
    case, at = _Case(trip, kind, tmp_path, parts), 0

    def dies() -> None:
        raise _Dies

    while True:
        at += 1
        t = case.ready()
        txn = t.prepare_back()
        snap = txn.snapshot()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            _Between(patch, dies, at)
            try:
                forward()
                break
            except _Dies:
                pass
        saved = {7000} if since != "nobody" and _write(case.db, 7000, "rwc", since) else set()
        if since == "twice":  # the second time without the log the step knows
            saved |= {7001} if _write(case.db, 7001, "rwc", since) else set()
        again = _resumed(t, snap, txn.staging)
        ((_, forward, inverse),) = again.commit_steps()
        told = _outcome(forward if then == "goes on" else inverse)
        if then != "goes on" and told is None:
            told = ""
        case.holds(t, again, told, saved, f"died before move {at}")
        if since == "nobody":  # there is nothing to tell
            assert not told, f"died before move {at}: {told}"
        shutil.rmtree(case.here)
    assert at > 3


# -- disks that make it harder ----------------------------------------------------------------------------------------


def _other_disk(monkeypatch, *names: str) -> None:
    """What lies below a folder called like one of ``names`` is on another disk."""

    def across(run):
        def call(src, dst, *args, **kw):
            here, there = (any(n in os.fsdecode(p) for n in names) for p in (src, dst))
            if here != there:
                raise OSError(errno.EXDEV, "Invalid cross-device link")
            return run(src, dst, *args, **kw)

        return call

    for name in ("rename", "replace", "link"):
        monkeypatch.setattr(os, name, across(getattr(os, name)))


def _no_second_names(monkeypatch) -> None:
    def link(*args, **kw):
        raise OSError(errno.EPERM, "Operation not permitted")

    monkeypatch.setattr(os, "link", link)


DISKS = {
    "two disks": lambda patch: _other_disk(patch, "tree-backup", "ctxh-step"),
    "no second names": _no_second_names,
}


@pytest.mark.parametrize("parts", ["both", "only the log", "deleted"])
@pytest.mark.parametrize("way", ["a program", "dies, goes on", "dies, is taken back"])
@pytest.mark.parametrize("disk", DISKS)
@KINDS
def test_the_same_on_other_disks(trip, tmp_path, monkeypatch, kind, disk, way, parts):  # noqa: F811
    if parts == "deleted" and kind is REPO:
        pytest.skip("the folder is gone with the database")
    if disk == "no second names" and way == "a program":
        pytest.skip("nothing there moves a file to a free name in one step: a file made in that moment is replaced")
    case, at = _Case(trip, kind, tmp_path, parts), 0
    step = 1 if kind is ItemKind.FILE_TREE else 3
    while True:
        at += step
        t = case.ready()
        txn = t.prepare_back()
        snap = txn.snapshot()
        saved: set[int] = set()

        def meets(saved=saved) -> None:
            if way != "a program":
                raise _Dies
            saved.update({7000} if _write(case.db, 7000, "rwc", "a row") else ())

        with monkeypatch.context() as patch:
            DISKS[disk](patch)
            ((_, forward, _),) = txn.commit_steps()
            moves = _Between(patch, meets, at)
            try:
                told = _outcome(forward)
            except _Dies:
                saved |= {7000} if _write(case.db, 7000, "rwc", "a row") else set()
                txn = _resumed(t, snap, txn.staging)
                ((_, forward, inverse),) = txn.commit_steps()
                told = _outcome(forward) if way == "dies, goes on" else _outcome(inverse) or ""
        if moves.count < at:
            break
        case.holds(t, txn, told, saved, f"move {at}")
        assert not [p for end in ("moved", "copy", "*.held") for p in t.a.rglob(f"*.ctxh-{end}*")]
        shutil.rmtree(case.here)
    assert at > 3


# -- one place each ---------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("since", ["nobody", "a row", "only open"])
@KINDS
def test_a_step_of_an_older_version_that_died_with_the_log_in_its_hands(trip, tmp_path, kind, since):  # noqa: F811
    """0.1.12 took the log first. What lies at the place then is the database without it: a program may have written to
    it since, and then the log fits nothing any more."""
    if since == "only open" and (sys.platform != "linux" or kind is REPO):
        pytest.skip("only Linux says who has a file open; git puts the log back beside what lies there")
    case = _Case(trip, kind, tmp_path, "both")
    t = case.ready()
    txn = t.prepare_back()
    log, state = Path(f"{case.db}-wal"), txn.items[0].state
    if kind is REPO:
        slot = gitapply._step_dir(t.git, t.a, state) / "old/data/app.db-wal"
        slot.parent.mkdir(parents=True)
    else:
        slot = dict(state.backups)[log]
    os.rename(log, slot)
    program = sqlite3.connect(case.db) if since == "only open" else None
    if since == "a row":
        assert _write(case.db, 7000, "rw", "a row")
    ((_, _, inverse),) = _resumed(t, txn.snapshot(), txn.staging).commit_steps()
    if since == "nobody":
        inverse()
        assert _rows(case.db, tmp_path) == case.before
        return
    with pytest.raises(ConflictError) as stopped:
        inverse()
    assert "app.db" in stopped.value.message and stopped.value.details["needs_attention"]
    if program is not None:
        assert slot.exists() and not log.exists()
        program.close()
    else:
        assert (7000, "typed") in _rows(case.db, tmp_path)


def test_a_step_that_died_before_it_moved_anything(trip, tmp_path, monkeypatch):  # noqa: F811
    """The log has a second name then, and nothing else was done: a program that has written since is in nobody's
    way when the return is taken back."""
    case = _Case(trip, FOLDER, tmp_path, "both")
    t = case.ready()
    txn = t.prepare_back()
    snap = txn.snapshot()

    def dies(*args) -> None:
        raise _Dies

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(exchange, "_aside", dies)
        patch.setattr(exchange, "_back", dies)  # nor does it clean up
        t.commit(txn)
    slot = dict(txn.items[0].state.backups)[Path(f"{case.db}-wal")]
    assert slot.stat().st_ino == Path(f"{case.db}-wal").stat().st_ino
    with open(f"{case.db}-wal", "ab") as fh:
        fh.write(b"\0" * 100)
    ((_, _, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    inverse()
    assert _rows(case.db, tmp_path) == case.before and not slot.exists()


@pytest.mark.parametrize("then", ["goes on", "is taken back"])
@KINDS
def test_a_database_somebody_put_beside_the_log_that_had_arrived(trip, tmp_path, monkeypatch, kind, then):  # noqa: F811
    """The step died with the log in its place and the database still to come. A database that is copied there then was
    never opened beside that log: no program has removed it."""
    case = _Case(trip, kind, tmp_path, "both")
    t = case.ready()
    txn = t.prepare_back()
    snap, look = txn.snapshot(), exchange.place

    def dies(src: bytes, dst: bytes) -> None:
        if dst == os.fsencode(case.db):
            raise _Dies
        look(src, dst)

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(exchange, "place", dies)
        t.commit(txn)
    assert Path(f"{case.db}-wal").exists() and not case.db.exists()
    con = _connect(tmp_path / "other.db", "delete")
    con.execute("insert into t values(1, 'mine')")
    con.close()
    shutil.copy2(tmp_path / "other.db", case.db)
    ((_, forward, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    with pytest.raises(ConflictError):
        forward() if then == "goes on" else inverse()
    assert _rows(case.db, tmp_path) == {(1, "mine")} and not Path(f"{case.db}-wal").exists()


@pytest.mark.parametrize("then", ["goes on", "is taken back"])
@KINDS
def test_a_program_that_was_killed_while_the_database_had_two_names(trip, tmp_path, monkeypatch, kind, then):  # noqa: F811
    """The step died right after the database was in its place. What the program wrote is in the log only, and that has
    two names as well: it is the program's now."""
    case = _Case(trip, kind, tmp_path, "both")
    t = case.ready()
    txn = t.prepare_back()
    snap, link = txn.snapshot(), exchange._link

    def dies(src: bytes, dst: bytes) -> bool:
        done = link(src, dst)
        if dst == os.fsencode(case.db):
            raise _Dies
        return done

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(exchange, "_link", dies)
        t.commit(txn)
    typed = "insert into t values(7000, 'typed')"
    _Program(case.db, "pragma locking_mode=exclusive", "pragma wal_autocheckpoint=0", typed).dies()
    now = _rows(case.db, tmp_path)
    assert (7000, "typed") in now
    ((_, forward, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    told = _outcome(forward if then == "goes on" else inverse)
    assert _rows(case.db, tmp_path) == now == case.theirs | {(7000, "typed")}
    assert (then == "goes on" and told is None) or "from before" in told


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says who has a file open")
@KINDS
def test_an_empty_database_made_after_the_step_had_died(trip, tmp_path, monkeypatch, kind):  # noqa: F811
    """A program looked for its database, found none and ended."""
    case = _Case(trip, kind, tmp_path, "both")
    t = case.ready()
    txn = t.prepare_back()
    snap = txn.snapshot()

    def dies(*args) -> None:
        raise _Dies

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(exchange, "put", dies)
        t.commit(txn)
    case.db.touch()
    ((_, forward, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    if kind is REPO:  # takes back what it had done, and starts again
        forward()
        assert _rows(case.db, tmp_path) == case.theirs and not list(t.a.glob(".git/ctxh-*"))
        return
    inverse()
    assert _rows(case.db, tmp_path) == case.before and (t.a / "w.txt").read_text() == "one\n"


def test_git_an_inverse_that_dies_twice(trip, tmp_path, monkeypatch):  # noqa: F811
    """The second time while it looks at what the first one had in its hands."""
    case, t = _repo(trip, tmp_path, "both")
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    snap, take = txn.snapshot(), exchange.take

    def dies(*args) -> None:
        take(*args) if len(args[0]) > 1 else None
        raise _Dies

    for where, name in ((exchange, "take"), (gitapply, "_alike")):
        with monkeypatch.context() as patch, pytest.raises(_Dies):
            patch.setattr(where, name, dies if name == "take" else lambda *a: dies([]))
            inverse()
        ((_, _, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    inverse()
    assert _rows(case.db, tmp_path) == case.before and (t.a / "w.txt").read_text() == "one\n"


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says who has a file open")
def test_git_an_inverse_with_nothing_left_to_do_touches_no_database(trip, tmp_path):  # noqa: F811
    """It had been over when the process died, and a program has opened the database since."""
    case, t = _repo(trip, tmp_path, "both")
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    snap = txn.snapshot()
    inverse()
    program = _Program(case.db, "select count(*) from t")
    ((_, _, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    _outcome(inverse)
    assert program.says("insert into t values(7001, 'typed')") == "done"
    program.ends()
    assert _rows(case.db, tmp_path) == case.before | {(7001, "typed")}


@pytest.mark.parametrize("disk", ["one disk", "two disks"])
@pytest.mark.parametrize("name", ["app.db", "App.db"])
def test_a_database_that_appears_in_the_very_moment(tmp_path, monkeypatch, name, disk):
    """After the last look and before the move: it stays, and what was to go there stays where it was."""
    folder, new = tmp_path / "f", tmp_path / ("ctxh-step" if disk == "two disks" else "new")
    for one in (folder, new):
        one.mkdir()
    DISKS.get(disk, lambda patch: None)(monkeypatch)
    names = ["app.db", "App.db", "app.db-wal"]
    for one in names:
        (new / one).write_text(f"{one} that arrived\n")
    parts = [exchange.Part(n.encode(), os.fsencode(folder / n), os.fsencode(new / n)) for n in names]
    link = exchange._link

    def appears(src: bytes, dst: bytes) -> bool:
        if dst == os.fsencode(folder / name):
            (folder / name).write_text("made here\n")
        return link(src, dst)

    monkeypatch.setattr(exchange, "_link", appears)
    with pytest.raises(FileExistsError):
        exchange.put(parts)
    assert (folder / name).read_text() == "made here\n" and len(list(folder.iterdir())) == 1
    assert {p.name: p.read_text() for p in new.iterdir()} == {n: f"{n} that arrived\n" for n in names}


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says who has a file open")
@KINDS
def test_an_empty_file_a_program_is_about_to_fill(trip, tmp_path, monkeypatch, kind):  # noqa: F811
    """It is no database yet, and has no log. What arrives in its place has one."""
    t = trip(kind)
    t.a.mkdir()
    (t.a / ".gitignore").write_text("*-shm\n")
    (t.a / "app.db").touch()
    if kind is REPO:
        RepoBuilder.init(t.a).commit_all("one")
    t.go()
    (t.b / "app.db").unlink()
    _left_by_a_crash(t.b / "app.db", "there")
    txn, opened = t.prepare_back(), []
    _when(monkeypatch, t, "looked", lambda: opened.append(_Program(t.a / "app.db")))
    with pytest.raises(ConflictError, match="at work with it"):
        t.commit(txn)
    monkeypatch.undo()
    assert opened[0].says("create table t(id, text)") == "done"
    opened[0].ends()
    assert _rows(t.a / "app.db", tmp_path) == set()


@pytest.mark.parametrize("way", ["inverse", "forward"])
def test_git_a_program_that_writes_twice_after_a_step_that_moved_nothing(trip, tmp_path, monkeypatch, way):  # noqa: F811
    """The log had a second name when the process died, no more. The program takes the log away and begins another one:
    what has the second name fits nothing any more."""
    case, t = _repo(trip, tmp_path, "both")
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    if way == "inverse":
        forward()
    snap = txn.snapshot()

    def dies(*args) -> None:
        raise _Dies

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(exchange, "_aside", dies)
        inverse() if way == "inverse" else forward()
    assert _write(case.db, 7000, "rw", "a row")
    keep = "pragma locking_mode=exclusive", "pragma wal_autocheckpoint=0"
    _Program(case.db, *keep, "insert into t values(7001, 'typed')").dies()
    now = _rows(case.db, tmp_path)
    assert {(7000, "typed"), (7001, "typed")} < now
    ((_, forward, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    with pytest.raises(HandoverError):
        inverse() if way == "inverse" else forward()
    assert _rows(case.db, tmp_path) == now


def test_two_files_of_one_size_and_time_are_not_one(tmp_path):
    for name, text in (("a", "one"), ("b", "two"), ("c", "one")):
        (tmp_path / name).write_text(text)
        os.utime(tmp_path / name, ns=(10**18, 10**18))
    os.link(tmp_path / "b", tmp_path / "d")
    assert exchange.same(tmp_path / "b", tmp_path / "d") and exchange.same(tmp_path / "a", tmp_path / "c")
    assert not exchange.same(tmp_path / "a", tmp_path / "b") and not exchange.same(tmp_path / "a", tmp_path / "e")


@KINDS
def test_a_file_that_is_no_database_is_replaced_while_a_program_has_it_open(trip, tmp_path, kind):  # noqa: F811
    t = trip(kind)
    t.a.mkdir()
    (t.a / "notes.txt").write_text("one\n")
    if kind is REPO:
        RepoBuilder.init(t.a).commit_all("one")
    t.go()
    (t.b / "notes.txt").write_text("two\n")
    with open(t.a / "notes.txt", "a"):
        assert t.back() == t.a, t.warnings
    assert (t.a / "notes.txt").read_text() == "two\n"


def _repo(make, tmp: Path, parts: str) -> tuple[_Case, Trip]:
    case = _Case(make, ItemKind.GIT_REPO, tmp, parts)
    return case, case.ready()


def test_git_a_folder_the_other_machine_deleted_is_gone(trip, tmp_path):  # noqa: F811
    """git takes a folder away with the last file in it. So does the step that takes the database out of it itself."""
    case, t = _repo(trip, tmp_path, "deleted")
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    assert not (t.a / "data").exists()
    inverse()
    assert _rows(case.db, tmp_path) == case.before


@pytest.mark.parametrize("flag", ["--skip-worktree", "--assume-unchanged"])
def test_git_a_step_that_died_with_a_database_git_does_not_look_at(trip, tmp_path, monkeypatch, flag):  # noqa: F811
    """For git nothing has changed then, but the version from here lies in the folder of the step only."""
    t = trip(ItemKind.GIT_REPO)
    t.a.mkdir()
    (t.a / "w.txt").write_text("one\n")
    con = _connect(t.a / "app.db", "delete")
    con.execute("insert into t values(1, 'here')")
    con.close()
    t.ra = RepoBuilder.init(t.a)
    t.ra.commit_all("one")
    t.go()
    t.ra.run("update-index", flag, "app.db")
    _anew(t.b / "app.db")
    (t.b / "w.txt").write_text("two\n")
    txn = t.prepare_back()
    assert txn.dests()[0][1] == str(t.a), txn.warnings
    snap, put = txn.snapshot(), exchange.put

    def dies(*args) -> None:
        put(*args)
        raise _Dies

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(exchange, "put", dies)
        t.commit(txn)
    (old,) = t.a.glob(".git/ctxh-step-*/old/app.db")
    assert _rows(old, tmp_path) == {(1, "here")}
    t.commit(_resumed(t, snap, txn.staging))
    assert _rows(t.a / "app.db", tmp_path) == _rows(t.b / "app.db", tmp_path)
    assert (t.a / "w.txt").read_text() == "two\n" and not list(t.a.glob(".git/ctxh-*"))


@pytest.mark.parametrize(("left", "name"), [("old", "app.db"), ("old", ".app.db.ctxh-moved"), ("new", "app.db")])
def test_git_what_a_step_left_behind_is_not_thrown_away(trip, tmp_path, left, name):  # noqa: F811
    """``old`` holds files of this machine, and nothing says any more what became of them. The rest is a copy."""
    case, t = _repo(trip, tmp_path, "both")
    txn = t.prepare_back()
    git_dir = t.a / ".git"
    step = gitapply._step_dir(t.git, t.a, txn.items[0].state)
    assert step.parent == git_dir
    (step / left).mkdir(parents=True)
    (step / left / name).write_text("mine\n")
    if left == "old":
        with pytest.raises(ConflictError) as stopped:
            t.commit(txn)
        assert stopped.value.details["needs_attention"] and (step / left / name).read_text() == "mine\n"
        assert _rows(case.db, tmp_path) == case.before
    else:
        t.commit(txn)
        assert _rows(case.db, tmp_path) == case.theirs and not step.exists()


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says who has a file open")
@pytest.mark.parametrize("since", ["writes later", "wrote and closed it", "nobody"])
def test_git_a_program_that_writes_to_what_an_inverse_had_taken_away(trip, tmp_path, monkeypatch, since):  # noqa: F811
    """The process died while a return was taken back, with the version that had arrived in its hands."""
    case, t = _repo(trip, tmp_path, "no log")
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    snap = txn.snapshot()
    open_it = sqlite3.connect(case.db, isolation_level=None) if since != "nobody" else None
    take, in_hand = exchange.take, companions.in_hand

    def dies(*args) -> None:
        take(*args)
        raise _Dies

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(companions, "in_hand", lambda *a: False)  # it died before it could ask
        patch.setattr(exchange, "take", dies)
        inverse()
    (gone,) = t.a.glob(".git/ctxh-step-*/gone/data/app.db")
    if open_it is not None:
        if since == "wrote and closed it":
            open_it.close()
            with sqlite3.connect(gone) as other:
                other.execute("insert into t values(7000, 'typed')")
            other.close()
        else:
            assert in_hand(b"data/app.db", os.fsencode(case.db), os.fsencode(gone), False)
    ((_, _, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    if open_it is None:
        inverse()
        assert _rows(case.db, tmp_path) == case.before
        return
    with pytest.raises(ConflictError, match=r"app\.db"):
        inverse()
    if since == "writes later":
        open_it.execute("insert into t values(7000, 'typed')")
        open_it.close()
    assert _rows(case.db, tmp_path) == case.theirs | {(7000, "typed")}
    assert (t.a / "w.txt").read_text() == "one\n"
