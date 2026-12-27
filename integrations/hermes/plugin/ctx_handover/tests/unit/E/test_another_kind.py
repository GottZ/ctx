"""What lies at a path is not of the kind it was: a file, a link or a folder where another one of these was (0.1.16).

The other machine may have made it so, or somebody here after Hermes was stopped in the middle of a return. A return can
be taken back all the same, from wherever it stopped, and says what it could not do.
"""

from __future__ import annotations

import os
import re
import shutil
from functools import partial
from pathlib import Path

import pytest

from ctx_handover.engine import exchange
from ctx_handover.tests.fakes.repo_builder import RepoBuilder, tree_digest
from ctx_handover.tests.unit.E import test_programs_that_stay
from ctx_handover.tests.unit.E.test_companion_files import _left_by_a_crash, _rows
from ctx_handover.tests.unit.E.test_database_moves import FOLDER, REPO, _Case, _Dies, _outcome, _write
from ctx_handover.tests.unit.E.test_programs_that_stay import EVERY, _dies
from ctx_handover.tests.unit.E.test_return_keeps import Trip, _resumed, trip  # noqa: F401 (fixture)

pytestmark = pytest.mark.filterwarnings("ignore:.*use of fork:DeprecationWarning")
no_fork = pytest.mark.skipif(not hasattr(os, "fork"), reason="the plugin dies in a process of its own")


def _away(path: Path) -> None:
    shutil.rmtree(path) if path.is_dir() and not path.is_symlink() else path.unlink(missing_ok=True)


def _put(root: Path, what: dict[str, str]) -> None:
    """``{path: text}``: a file with that text; ``-> x`` makes a link to ``x``, ``= x`` a copy of it with its time,
    ``db`` and ``db, log`` a database."""
    for rel, text in what.items():
        path = root / rel
        _away(path)
        path.parent.mkdir(parents=True, exist_ok=True)
        if text.startswith("-> "):
            path.symlink_to(text[3:])
        elif text.startswith("= "):
            shutil.copy2(root / text[2:], path)
        elif text.startswith("db"):
            _left_by_a_crash(path, str(root))
            if text == "db":
                path.with_name(f"{path.name}-wal").unlink()
        else:
            path.write_text(text)


DB, ALONE = {"data/app.db": "db, log"}, {"data/app.db": "db"}
DEEP = {"up/data/app.db": "db, log", "up/k": "k\n"}
KINDS = {  # how the project travels, does git know what is in it, what lies here, what comes back
    "a file for the folder": (REPO, False, DB, {"data": "there\n"}),
    "a file for the folder of a tracked one": (REPO, True, DB, {"data": "there\n"}),
    "a file for the folder of one without a log": (REPO, False, ALONE, {"data": "there\n"}),
    "a file for a folder above": (REPO, True, {"up/data/app.db": "db, log"}, {"up": "there\n"}),
    "a link for the folder": (REPO, True, {**DB, "other/app.db": "db, log"}, {"data": "-> other"}),
    "a link to an empty file of that name for the folder": (
        REPO,
        True,
        {"data/app.db": "db, log", "other/app.db": ""},
        {"data": "-> other"},
    ),
    "a link to an old copy of the log for the folder": (
        REPO,
        True,
        {"data/app.db": "db, log", "other/app.db": "older\n", "other/app.db-wal": "= data/app.db-wal"},
        {"data": "-> other"},
    ),
    "a link to itself for the folder": (REPO, True, DB, {"data": "-> data"}),
    "a folder for the database": (REPO, False, DB, {"data/app.db": "", "data/app.db/x": "there\n"}),
    "a folder for the log": (REPO, False, DB, {"data/app.db-wal": "", "data/app.db-wal/x": "there\n"}),
    "a folder for a link": (
        REPO,
        False,
        {"other/k": "k\n", "app.db.d": "-> other"},
        {"app.db.d": "", "app.db.d/app.db": "db"},
    ),
    "a link for the database": (FOLDER, False, DB, {"data/app.db": "-> ../w.txt"}),
}


LIKE_THE_FIRST = [
    name for name in KINDS if name.startswith(("a file for the folder of", "a file for a", "a link to itself"))
]


def _saved(t: Trip) -> dict[str, bytes]:
    """What lies in the backups of the job."""
    return {str(p): p.read_bytes() for p in t.tmp.rglob("tree-backup/*/**/*") if not p.is_dir()}


def _but_ours(folder: Path) -> dict:
    """Without what the job has staged beside the files: it may go from wherever it is."""
    return {name: what for name, what in tree_digest(folder).items() if not name.endswith(b".ctxh-000002")}


LEFT = re.compile(r"b\d+|\.b\d+\.ctxh-copy")  # a database that has left its place, or was about to


class _Kinds:
    """One return, made anew for every point at which it stops."""

    def __init__(self, make, tmp: Path, kind, tracked: bool, here: dict[str, str], there: dict[str, str]):
        self.git, self.tmp, self.kind, self.tracked, self.here, self.there = (
            make(kind).git,
            tmp,
            kind,
            tracked,
            here,
            there,
        )

    def ready(self, at: int) -> Trip:
        base = self.tmp / f"r{at}"
        home = base / "home"
        for folder in ("hermes-handover", "hh", "proj"):
            (home / folder).mkdir(parents=True)
        t = Trip(self.git, base, home, home / "hh", home / "hermes-handover", self.kind)
        (t.a / "w.txt").write_text("one\n")
        if self.kind is REPO and not self.tracked:
            RepoBuilder.init(t.a).commit_all("one")
        _put(t.a, self.here)
        if self.kind is REPO and self.tracked:
            RepoBuilder.init(t.a).commit_all("one")
        t.go()
        for rel in self.there:
            _away(t.b / rel)
        _put(t.b, {rel: text for rel, text in self.there.items() if text})
        (t.b / "w.txt").write_text("two\n")
        self.before = tree_digest(t.a)
        return t


@no_fork
@pytest.mark.parametrize("stopped", ["on the way", "at the end", "taking it back", "taking it back, in git"])
@pytest.mark.parametrize("case", KINDS)
def test_a_return_can_always_be_taken_back(trip, tmp_path, monkeypatch, case, stopped):  # noqa: F811
    """Twice: what the first attempt leaves has to be as good a start. ``in git``: nothing had changed yet, but the next
    attempt cannot know it."""
    if not EVERY and case in LIKE_THE_FIRST and stopped in ("on the way", "taking it back"):
        pytest.skip("CTXH_ALL_MOVES")
    way, at = _Kinds(trip, tmp_path, *KINDS[case]), 0
    while True:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        assert txn.dests()[0][1] == str(t.a), txn.warnings
        snap, ((_, step, inverse),) = txn.snapshot(), txn.commit_steps()
        if stopped != "on the way":
            step()
            assert (t.a / "w.txt").read_text() == "two\n"
            step, snap = inverse, txn.snapshot()
        if stopped in ("on the way", "taking it back"):
            with monkeypatch.context() as patch:
                if not _dies(patch, "one disk", step, at):
                    break
        elif stopped != "at the end":
            txn._steps.put("c1:w0:inverse", {})
        for _ in range(2):
            ((_, _, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
            assert _outcome(inverse) is None, f"stopped before move {at}"
            assert tree_digest(t.a) == way.before, f"stopped before move {at}"
        shutil.rmtree(t.tmp)
        if stopped in ("at the end", "taking it back, in git"):
            break


@pytest.mark.parametrize("since", ["edited", "added", "added below"])
@pytest.mark.parametrize("attempt", ["the first", "after one that died"])
def test_git_what_somebody_put_into_a_folder_that_had_arrived(trip, tmp_path, since, attempt):  # noqa: F811
    """The folder has the place of a file, and only what the step has put into it goes with it."""
    way = _Kinds(
        trip, tmp_path, REPO, False, {"notes": "here\n"}, {"notes": "", "notes/x": "there\n", "notes/y/z": "z\n"}
    )
    t = way.ready(1)
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    mine = t.a / {"edited": "notes/x", "added": "notes/mine", "added below": "notes/y/mine"}[since]
    mine.write_text("mine\n")
    if attempt != "the first":
        txn._steps.put("c1:w0:inverse", {})
    told = _outcome(inverse) or ""
    assert mine.read_text() == "mine\n" and (t.a / "w.txt").read_text() == "one\n"
    assert "notes" in told and next(t.tmp.rglob("before/notes")).read_text() == "here\n", told


@no_fork
@pytest.mark.parametrize("then", ["goes on", "is taken back"])
def test_folder_a_store_that_arrives_where_none_was(trip, tmp_path, monkeypatch, then):  # noqa: F811
    """A LevelDB is known by its ``CURRENT``, and that is among what arrives. The step puts it there last, whether it
    begins or goes on."""
    files = {"CURRENT": "MANIFEST-000002\n", "MANIFEST-000002": "m\n", "000003.log": "l\n", "000005.ldb": "t\n"}
    way, at = _Kinds(trip, tmp_path, FOLDER, False, {}, {f"app.db.d/{name}": text for name, text in files.items()}), 0
    while True:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()
        with monkeypatch.context() as patch:
            if not _dies(patch, "one disk", forward, at):
                break
        there = {path.name for path in t.a.glob("app.db.d/[!.]*")}
        assert "CURRENT" not in there or there == files.keys(), f"stopped before move {at}"
        ((_, forward, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
        assert _outcome(forward if then == "goes on" else inverse) is None, f"stopped before move {at}"
        assert tree_digest(t.a) == (tree_digest(t.b) if then == "goes on" else way.before), f"stopped before move {at}"
        shutil.rmtree(t.tmp)
    assert at > 4


ARRIVES = {
    "a file here": {"data": "here\n"},
    "a link here": {"other/k": "k\n", "data": "-> other"},
    "a database here": {"data": "db, log"},
}


@pytest.mark.parametrize("tracked", [False, True])
@pytest.mark.parametrize("case", ARRIVES)
def test_git_a_database_does_not_arrive_where_its_folder_is_none(trip, tmp_path, case, tracked):  # noqa: F811
    """git would take away what lies there later than the plugin puts the database in its place. A link would lead it
    into another folder."""
    way = _Kinds(trip, tmp_path, REPO, tracked, ARRIVES[case], {"data": "", "data-wal": "", "data/app.db": "db, log"})
    t = way.ready(1)
    where = t.back()
    assert where != t.a and "the folder of a database on the other machine" in " ".join(t.warnings), t.warnings
    assert tree_digest(t.a) == way.before and _rows(where / "data/app.db", tmp_path)


@pytest.mark.parametrize("since", ["a file", "a link that leads nowhere", "a link to itself", "nothing"])
@pytest.mark.parametrize("then", ["goes on", "is taken back"])
@pytest.mark.parametrize("used", [False, True])
def test_folder_what_somebody_put_in_the_place_of_one(trip, tmp_path, monkeypatch, since, then, used):  # noqa: F811
    """The version from before is in its backup when Hermes is stopped. Nothing can go back into a file; the message
    says what to move away, and then it can. A folder that is gone is made anew. ``used``: a program went on with the
    version from before."""
    case = _Case(trip, FOLDER, tmp_path, "both")
    t = case.ready()
    before, txn = tree_digest(t.a / "data"), t.prepare_back()
    snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()

    def dies(parts) -> None:
        raise _Dies

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(exchange, "put", dies)
        forward()
    shutil.rmtree(t.a / "data")
    if used:
        os.utime(dict(txn.items[0].state.backups)[case.db], (1, 1))
    if since != "nothing":
        _put(t.a, {"data": {"a file": "mine\n", "a link to itself": "-> data"}.get(since, "-> nowhere")})
    ((_, forward, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    told = [_outcome(forward if then == "goes on" else inverse), _outcome(inverse)]
    if since != "nothing":
        assert all("move it away" in text and "from before" in text for text in told), told
        (t.a / "data").unlink()
        assert _outcome(inverse) is None
    assert tree_digest(t.a / "data") == before and (t.a / "w.txt").read_text() == "one\n"


@pytest.mark.parametrize("what", ["a folder", "a link", "a text"])
def test_git_what_somebody_put_in_the_place_of_a_tracked_database(trip, tmp_path, what):  # noqa: F811
    """It stays, and nobody sees from it that a database was there. The message names the version from before, with its
    log."""
    case = _Case(trip, REPO, tmp_path, "both", tracked=True)
    t = case.ready()
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    case.db.unlink()
    Path(f"{case.db}-wal").unlink()
    mine = {"a folder": {"data/app.db/mine": "mine\n"}, "a link": {"data/app.db": "-> ../w.txt"}}
    _put(t.a, mine.get(what, {"data/app.db": "mine\n"}))
    kept = {k: v for k, v in tree_digest(t.a / "data").items() if k.startswith(b"app.db")}
    told = _outcome(inverse) or ""
    assert "before/data/app.db" in told and "before/data/app.db-wal" in told, told
    (saved,) = (p for p in case.here.rglob("before/data/app.db"))
    assert _rows(saved, tmp_path) == case.before and kept.items() <= tree_digest(t.a / "data").items()


def test_folder_a_folder_somebody_put_in_the_place_of_a_log(trip, tmp_path):  # noqa: F811
    """The log is the same on both sides, so the step has nothing to do with it but to take it along."""
    way = _Kinds(trip, tmp_path, FOLDER, False, DB, {"data/app.db": "-> ../w.txt"})
    t = way.ready(1)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    (t.a / "data/app.db-wal").unlink()
    _put(t.a, {"data/app.db-wal/mine": "mine\n"})
    for _ in range(2):
        assert "from before" in (_outcome(inverse) or "")
        assert (t.a / "data/app.db-wal/mine").read_text() == "mine\n"


@pytest.mark.parametrize("then", ["goes on", "is taken back"])
def test_folder_nothing_is_made_anew_behind_a_link(trip, tmp_path, monkeypatch, then):  # noqa: F811
    """Somebody has put a link in the place of a folder above, and what it leads to has no such folder in it."""
    way = _Kinds(trip, tmp_path, FOLDER, False, {"up/data/app.db": "db, log"}, {"up/data/app.db": "db, log"})
    t = way.ready(1)
    txn = t.prepare_back()
    snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()

    def dies(parts) -> None:
        raise _Dies

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(exchange, "put", dies)
        forward()
    elsewhere = t.tmp / "elsewhere"
    elsewhere.mkdir()
    shutil.rmtree(t.a / "up")
    (t.a / "up").symlink_to(elsewhere)
    ((_, forward, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    for step in (forward if then == "goes on" else inverse, inverse):
        assert "move it away" in (_outcome(step) or "") and not list(elsewhere.iterdir())
    (t.a / "up").unlink()
    assert _outcome(inverse) is None and tree_digest(t.a) == way.before


def _stops(trip, tmp_path, monkeypatch, here, there):  # noqa: F811
    """A return into a folder without git, stopped before every move: ``(trip, before, resume)``."""
    way, at = _Kinds(trip, tmp_path, FOLDER, False, here, there), 0
    while True:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        assert txn.dests()[0][1] == str(t.a), txn.warnings
        snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()
        with monkeypatch.context() as patch:
            patch.setattr(test_programs_that_stay, "EVERY", True)  # the other files too
            if not _dies(patch, "one disk", forward, at):
                break
        yield t, way.before, partial(_resumed, t, snap, txn.staging)
        shutil.rmtree(t.tmp)
    assert at > 4


@no_fork
@pytest.mark.parametrize("then", ["goes on", "is taken back"])
@pytest.mark.parametrize("since", ["nothing", "a file", "a link to where it is"])
def test_folder_the_project_was_moved(trip, tmp_path, monkeypatch, since, then):  # noqa: F811
    """Nothing is made anew where the project was. What is in the backup stays there, the message says where it is and
    what to do, and when the project lies there again everything comes back."""
    named = 0
    for t, before, resume in _stops(trip, tmp_path, monkeypatch, DEEP, DEEP):
        moved = t.tmp / "moved"
        t.a.rename(moved)
        if since != "nothing":
            _put(t.a.parent, {t.a.name: "mine\n" if since == "a file" else f"-> {moved}"})
        ((_, forward, inverse),) = resume().commit_steps()
        lies, saved = _but_ours(moved), _saved(t)
        for step in (forward if then == "goes on" else inverse, inverse):
            told = _outcome(step) or ""
            assert ("from before" in told and str(t.a) in told) if saved else step is inverse or told, told
            assert since == "nothing" or not saved or "move it away" in told, told
            assert _but_ours(moved) == lies and _saved(t) == saved
            assert not t.a.is_dir() or t.a.is_symlink()
        named += bool(saved)
        t.a.unlink(missing_ok=True)
        moved.rename(t.a)
        assert _outcome(inverse) is None and tree_digest(t.a) == before and not _saved(t)
    assert named > 5


@no_fork
@pytest.mark.parametrize("then", ["goes on", "is taken back"])
@pytest.mark.parametrize("since", ["an empty file", "a folder", "a folder above", "it was moved there"])
@pytest.mark.parametrize("log", ["comes too", "is none", "stays"])
def test_folder_nothing_goes_through_a_link(trip, tmp_path, monkeypatch, log, since, then):  # noqa: F811
    """Somebody has put a link to a folder that is there in the place of one. What is behind it stays as it is."""
    here = {**DEEP, "up/data/app.db": "db"} if log == "is none" else DEEP
    there = {**here, "up/data/app.db": "-> ../k"} if log == "stays" else here
    for t, before, resume in _stops(trip, tmp_path, monkeypatch, here, there):
        elsewhere, name = t.tmp / "elsewhere", "up" if since == "a folder above" else "up/data"
        if since == "it was moved there":
            (t.a / name).rename(elsewhere)
        else:
            shutil.rmtree(t.a / name)
            below = "data/" if name == "up" else ""
            _put(elsewhere, {f"{below}app.db": "" if since == "an empty file" else "theirs\n", f"{below}k": "k\n"})
        (t.a / name).symlink_to(elsewhere)
        ((_, forward, inverse),) = resume().commit_steps()
        theirs, saved = _but_ours(elsewhere), _saved(t)
        for step in (forward if then == "goes on" else inverse, inverse):
            told = _outcome(step) or ""
            assert _but_ours(elsewhere) == theirs, told
            assert ("move it away" in told and "from before" in told) or not _saved(t), told
        (t.a / name).unlink()
        if since == "it was moved there":
            elsewhere.rename(t.a / name)
            assert _outcome(inverse) is None and tree_digest(t.a) == before
        elif any(LEFT.fullmatch(os.path.basename(path)) and what[:6] == b"SQLite" for path, what in saved.items()):
            assert _outcome(inverse) is None and before[b"up/data/app.db"] == tree_digest(t.a)[b"up/data/app.db"]


@no_fork
def test_folder_what_arrived_in_a_folder_that_was_moved(trip, tmp_path, monkeypatch):  # noqa: F811
    """No version from before is missing, but a file of the other machine lies in the folder, behind a link now."""
    named = 0
    for t, before, resume in _stops(trip, tmp_path, monkeypatch, {"up/k": "k\n"}, {"up/new": "new\n"}):
        elsewhere = t.tmp / "elsewhere"
        (t.a / "up").rename(elsewhere)
        (t.a / "up").symlink_to(elsewhere)
        ((_, _, inverse),) = resume().commit_steps()
        came, told = (elsewhere / "new").exists(), _outcome(inverse) or ""
        assert (elsewhere / "new").exists() == came == ("move it away" in told), told
        named += came
        (t.a / "up").unlink()
        elsewhere.rename(t.a / "up")
        assert _outcome(inverse) is None and tree_digest(t.a) == before
    assert named


@pytest.mark.parametrize("then", ["goes on", "is taken back"])
def test_folder_a_folder_in_it_was_moved(trip, tmp_path, monkeypatch, then):  # noqa: F811
    """It is made anew for the files from before, and somebody is told where."""
    way = _Kinds(trip, tmp_path, FOLDER, False, DEEP, DEEP)
    t = way.ready(1)
    txn = t.prepare_back()
    snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()

    def dies(parts) -> None:
        raise _Dies

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(exchange, "put", dies)
        forward()
    (t.a / "up").rename(t.a / "moved")
    txn = _resumed(t, snap, txn.staging)
    ((_, forward, inverse),) = txn.commit_steps()
    told = _outcome(forward) if then == "goes on" else _outcome(inverse) or " ".join(txn.warnings)
    assert f"made anew for the files from before, because it was gone: {t.a / 'up'} (" in told, told
    assert "failed too" not in told and way.before[b"up/data/app.db"] == tree_digest(t.a)[b"up/data/app.db"]


def test_folder_an_empty_folder_behind_a_link_stays(trip, tmp_path):  # noqa: F811
    """The step had made one of that name, with nothing in it. Somebody has put a link in the place of the folder."""
    way = _Kinds(trip, tmp_path, FOLDER, False, {"up/k": "k\n"}, {})
    t = way.ready(1)
    (t.b / "up/none").mkdir()
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    assert (t.a / "up/none").is_dir()
    shutil.rmtree(t.a / "up")
    (t.tmp / "elsewhere/none").mkdir(parents=True)
    (t.a / "up").symlink_to(t.tmp / "elsewhere")
    assert _outcome(inverse) is None and (t.tmp / "elsewhere/none").is_dir()


def test_folder_a_program_closed_what_had_arrived_before_the_step_goes_on(trip, tmp_path, monkeypatch):  # noqa: F811
    """The step died with everything in its place, before the second name of the log went. The program has copied the
    log into the database and removed it. The step does not go on over that, and does not put the log back either."""
    case = _Case(trip, FOLDER, tmp_path, "both")
    t = case.ready()
    txn = t.prepare_back()
    snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()
    unlink = os.unlink

    def dies(name, **kw) -> None:
        if os.fsdecode(name).endswith("-wal.ctxh-000002"):
            raise _Dies
        unlink(name, **kw)

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(os, "unlink", dies)
        forward()
    assert case.db.exists() and _write(case.db, 7000, "rw", "a row") and not Path(f"{case.db}-wal").exists()
    ((_, forward, _),) = _resumed(t, snap, txn.staging).commit_steps()
    case.holds(t, txn, _outcome(forward) or "", {7000}, "a program wrote")
    assert _rows(case.db, tmp_path) == case.theirs | {(7000, "typed")} and not Path(f"{case.db}-wal").exists()
