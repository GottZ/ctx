"""An undo takes back what the step has put there and can show to be that. A file that is only like it stays, and is
named: the user can have brought the same files here from the other machine, over those the step had prepared, before
the return began or after it was stopped; and the file system gives the inode of a file that is gone to the next one."""

import dataclasses
import os
import shutil
from pathlib import Path

import pytest

from ctx_handover.engine import companions, exchange, filetree
from ctx_handover.engine.errors import ConflictError
from ctx_handover.tests.unit.E import test_programs_that_stay
from ctx_handover.tests.unit.E.test_another_kind import _Kinds, no_fork
from ctx_handover.tests.unit.E.test_copies_of_the_step import DB, LOG, NONE, TWO, _again, _reused
from ctx_handover.tests.unit.E.test_database_moves import DISKS, FOLDER
from ctx_handover.tests.unit.E.test_names_of_the_step import _run
from ctx_handover.tests.unit.E.test_programs_that_stay import _dies
from ctx_handover.tests.unit.E.test_return_keeps import _resumed, tree_digest, trip  # noqa: F401 (fixture)

pytestmark = pytest.mark.filterwarnings("ignore:.*use of fork:DeprecationWarning")
ONE = "one disk"
HERE, THERE = {"d/f": "here\n"}, {"d/f": "there\n", "d/new.txt": "new\n", "d/x.db": "db, log"}
NEW = ["d/new.txt", "d/x.db", "d/x.db-wal"]


def _mirror(source: Path, target: Path, *, delete: bool = True) -> list[Path]:
    """``rsync -a``, with ``--delete``: what differs in its size or its time is made anew. Returns the new files."""
    made = []
    for path in sorted(target.rglob("*"), reverse=True) if delete else ():
        if not os.path.lexists(source / path.relative_to(target)):
            path.rmdir() if path.is_dir() and not path.is_symlink() else path.unlink()
    for path in sorted(source.rglob("*")):
        at = target / path.relative_to(source)
        if path.is_dir():
            at.mkdir(exist_ok=True)
        elif not at.exists() or companions.stamp(at)[:2] != companions.stamp(path)[:2]:
            shutil.copy2(path, at.with_name("rsync"))
            os.replace(at.with_name("rsync"), at)
            made.append(at)
    return made


def _again_until_it_ends(monkeypatch, disk: str, t, snap: dict, staging: Path, look=lambda: None) -> list[Path]:
    """The undo, again after each file that it names was moved away. Returns those. ``look``: after each try."""
    away: list[Path] = []
    while told := _again(monkeypatch, disk, t, snap, staging):
        ((_, _, inverse),) = _resumed(t, snap, staging).commit_steps()
        with pytest.raises(ConflictError) as err, monkeypatch.context() as patch:
            DISKS.get(disk, lambda patch: None)(patch)
            inverse()
        named = Path(err.value.details["path"])
        assert str(named) in told and "it stays" in told and len(away) < 5
        look()
        os.rename(named, t.tmp / f"away{len(away)}")
        away.append(named)
    return away


@no_fork
@pytest.mark.parametrize("here", [{DB: "db"}, {DB: "db, log"}, {}], ids=["a database", "with a log", "nothing"])
@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_a_project_that_was_copied_as_a_whole(trip, tmp_path, monkeypatch, disk, here):  # noqa: F811
    """After a stop at any move every file and every folder is another one. The undo asks for one file after the other,
    and ends. The database from before never lies beside the log that came with the other one."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at, ended, asked = _Kinds(trip, tmp_path, FOLDER, False, here, {DB: "db, log"}), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        came, was = (t.b / LOG).read_bytes(), (t.a / DB).read_bytes() if here else None
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, disk, forward, at)
        os.rename(t.a, t.tmp / "copied")
        shutil.copytree(t.tmp / "copied", t.a, symlinks=True)

        def look(t=t, was=was, came=came) -> None:
            if was and (t.a / DB).exists() and (t.a / DB).read_bytes() == was and (t.a / LOG).exists():
                assert (t.a / LOG).read_bytes() != came

        snap = txn.snapshot()
        away = _again_until_it_ends(monkeypatch, disk, t, snap, txn.staging, look)
        look()
        asked += len(away)
        left = {name for name in tree_digest(t.a) if b".ctxh-" not in name} - way.before.keys()
        assert left <= ({b"d", DB.encode(), LOG.encode()} if not here else set()), (at, away)
        assert {name: tree_digest(t.a)[name] for name in way.before} == way.before, (at, away)
        shutil.rmtree(t.tmp)
    assert at > 5 and asked > 5


def test_the_undo_asks_only_for_what_is_in_its_way(trip, tmp_path, monkeypatch):  # noqa: F811
    """First for what lies at the place of a file from before, then for the log beside which the database from before
    cannot go back, and never for another new file."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db"}, {DB: "db, log", "d/new.txt": "new\n"}).ready(1)
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None
    os.rename(t.a, t.tmp / "copied")
    shutil.copytree(t.tmp / "copied", t.a, symlinks=True)
    db, log, new = t.a / DB, t.a / LOG, t.a / "d/new.txt"
    told = _run(monkeypatch, ONE, inverse) or ""
    assert f"{db} was changed after" in told and "move" not in told
    assert f"{log}, {new} hold what came" in told and "they stay (delete them if" in told
    db.unlink()
    (t.a / "w.txt").unlink()
    told = _run(monkeypatch, ONE, inverse) or ""
    asks, says = told.index(f"{log} holds what came"), told.index(f"{new} holds what came")
    assert "it stays (move it away, then try again), and the file from before is" in told[asks:says], told
    assert "it stays (delete it if you do not want it)" in told[says:] and "nothing lies" not in told, told
    assert not db.exists()
    log.unlink()
    assert _run(monkeypatch, ONE, inverse) is None and db.exists() and new.exists()


@no_fork
def test_a_log_that_a_program_began_gets_the_database_from_before_back(trip, tmp_path, monkeypatch):  # noqa: F811
    """Stopped when the database from before was away and nothing of the other one had come. A program that has the old
    one open begins a log at its place: that one is not like the log that comes, and its database returns to it."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at, ended, found = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db"}, {DB: "db, log"}), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        was = (t.a / DB).read_bytes()
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, ONE, forward, at)
        snap = txn.snapshot()
        (state,) = [item["state"] for item in snap["items"]]
        if os.path.exists(dict(state["backups"])[str(t.a / DB)]) and not list((t.a / "d").glob("app.db*")):
            (t.a / LOG).write_text("a program")
            assert _again(monkeypatch, ONE, t, snap, txn.staging) is None, at
            assert (t.a / DB).read_bytes() == was and (t.a / LOG).read_text() == "a program"
            found += 1
        shutil.rmtree(t.tmp)
    assert found


@pytest.mark.parametrize("way", ["mirror", "the folder", "the project"])
@pytest.mark.parametrize("disk", [ONE, NONE])
def test_the_files_the_user_brought_here_instead_stay(trip, tmp_path, monkeypatch, way, disk):  # noqa: F811
    """The return is prepared, nothing has moved, and what it had prepared is gone with the rest of the folder. The
    return stops, and neither that nor its undo takes one of the files, or stays silent about them."""
    t = _Kinds(trip, tmp_path, FOLDER, False, HERE, THERE).ready(1)
    txn = t.prepare_back()
    if way == "mirror":
        _mirror(t.b, t.a)
    else:
        at = Path("d") if way == "the folder" else Path()
        shutil.rmtree(t.a / at)
        shutil.copytree(t.b / at, t.a / at)

    def files() -> dict:
        return {name: what for name, what in tree_digest(t.a).items() if b".ctxh-" not in name}

    theirs = files()
    ((_, forward, inverse),) = txn.commit_steps()
    told = _run(monkeypatch, disk, forward) or ""
    assert "a file at the destination changed" in told and all(str(t.a / name) in told for name in NEW), told
    assert files() == theirs
    for _ in range(2):
        txn.warnings.clear()
        assert _run(monkeypatch, disk, inverse) is None and files() == theirs
    assert not txn.warnings  # the undo has ended, and they are just files of the project
    ((_, _, inverse),) = (again := _resumed(t, txn.snapshot(), txn.staging)).commit_steps()
    assert _run(monkeypatch, disk, inverse) is None and not again.warnings and files() == theirs


@no_fork
@pytest.mark.parametrize("then", ["inverse", "forward"])
@pytest.mark.parametrize("delete", [True, False], ids=["mirror", "copy"])
@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_no_file_of_the_user_goes_after_a_stop(trip, tmp_path, monkeypatch, disk, delete, then):  # noqa: F811
    """Stopped before any of its moves, then the user brings the state of the other machine here himself. The undo, at
    once or after the return went on, takes only what the step had put there before. It ends when the files it names are
    moved away, and what lay here is back then."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at, ended, taken = _Kinds(trip, tmp_path, FOLDER, False, HERE, THERE), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, disk, forward, at)
        there = {name for name in NEW if (t.a / name).exists()}
        made = _mirror(t.b, t.a, delete=delete)
        assert tree_digest(t.a) == tree_digest(t.b) or not delete
        snap = txn.snapshot()
        if then == "forward":
            _again(monkeypatch, disk, t, snap, txn.staging, "forward")
        away = _again_until_it_ends(monkeypatch, disk, t, snap, txn.staging)
        assert all(path.exists() or path in away for path in made), (at, made, away)
        gone = {name for name in NEW if not (t.a / name).exists()}
        assert gone <= there, at
        assert (t.a / "d/x.db").exists() <= (t.a / "d/x.db-wal").exists(), at  # never a database without its log
        for name in ("d/f", "w.txt"):
            if t.a / name in away or t.a / name not in made:
                assert (t.a / name).read_text() == {"d/f": "here\n", "w.txt": "one\n"}[name], (at, name)
        taken += len(gone)
        shutil.rmtree(t.tmp)
    assert at > 8 and taken  # at its end all of them are the step's


@pytest.mark.parametrize("made", [True, False], ids=["", "nobody knows when it was made"])
@pytest.mark.parametrize("name", ["d/new.txt", "d/f"])
@pytest.mark.parametrize("what", ["a link", "another byte", "the same"])
def test_the_next_file_with_that_inode_is_not_the_one_of_the_step(trip, tmp_path, monkeypatch, what, name, made):  # noqa: F811
    """The user has removed the file that came and made one of his own; it has the inode, the size and the time. Where
    the file system says when a file was made even the same content does not make it the one of the step."""
    t = _Kinds(trip, tmp_path, FOLDER, False, HERE, THERE).ready(1)
    if what == "the same" and not (made and companions.made(t.a)):
        pytest.skip("nobody can tell the two apart")
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None
    file = t.a / name
    text, at = file.read_bytes(), file.stat().st_mtime_ns
    os.rename(file, tmp_path / "removed")
    if what == "a link":
        file.symlink_to("mine")
    else:
        file.write_bytes(text if what == "the same" else b"T" + text[1:])
        os.utime(file, ns=(at, at))
    snap = _reused(txn.snapshot(), file, "staged", made=made)
    if name in HERE:
        assert _again_until_it_ends(monkeypatch, ONE, t, snap, txn.staging) == [file]
        assert file.read_text() == HERE[name]
        file = t.tmp / "away0"
    else:
        assert _again(monkeypatch, ONE, t, snap, txn.staging) is None
    mine = b"T" + text[1:] if what == "another byte" else text
    assert os.readlink(file) == "mine" if what == "a link" else file.read_bytes() == mine


@pytest.mark.parametrize("made", [True, False])
def test_the_undo_says_which_files_it_leaves(trip, tmp_path, monkeypatch, made):  # noqa: F811
    """A new file that holds what came, and one whose version from before somebody has deleted."""
    t = _Kinds(trip, tmp_path, FOLDER, False, HERE, THERE).ready(1)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None
    shutil.copy2(t.a / "d/new.txt", tmp_path / "copy")
    os.replace(tmp_path / "copy", t.a / "d/new.txt")
    if made:
        shutil.copy2(t.a / "d/x.db", tmp_path / "copy")
        os.replace(tmp_path / "copy", t.a / "d/x.db")
    snap = txn.snapshot()
    (state,) = [item["state"] for item in snap["items"]]
    for final, slot in state["backups"] if made else state["backups"][:1]:
        assert os.path.exists(final)
        os.unlink(slot)
    ((_, _, inverse),) = (again := _resumed(t, snap, txn.staging)).commit_steps()
    assert _run(monkeypatch, ONE, inverse) is None
    (told,) = again.warnings
    new, kept = told.split("; ")
    assert str(t.a / "d/new.txt") in new and ("they stay" if made else "it stays") in new
    assert "not in the backup any more" in kept and ("stay as they" if made else "stays as it") in kept
    assert (str(t.a / "d/x.db-wal") in new) == made and kept.count(str(t.a)) == 1 + made
    assert (t.a / "d/new.txt").exists() and (t.a / "d/x.db-wal").exists() == made


def test_the_undo_says_nothing_of_what_the_user_has_changed_himself(trip, tmp_path, monkeypatch):  # noqa: F811
    """Not of a new file that holds something else by now. One that holds what came is named also when the undo stops,
    and when it lay there before the return began; and the one at which the undo stops only for that."""
    t = _Kinds(trip, tmp_path / "1", FOLDER, False, HERE, THERE).ready(1)
    ((_, forward, inverse),) = (txn := t.prepare_back()).commit_steps()
    shutil.copy2(t.b / "d/new.txt", t.a / "d/new.txt")
    told = _run(monkeypatch, ONE, forward) or ""
    assert "a file appeared" in told and f"{t.a / 'd/new.txt'} holds what came" in told and told.count("holds") == 1
    assert _run(monkeypatch, ONE, inverse) is None and len(txn.warnings) == 1
    t = _Kinds(trip, tmp_path / "2", FOLDER, False, HERE, THERE).ready(1)
    ((_, forward, inverse),) = (txn := t.prepare_back()).commit_steps()
    assert _run(monkeypatch, ONE, forward) is None
    (t.tmp / "copy").write_text("mine")
    os.replace(t.tmp / "copy", t.a / "d/new.txt")
    for name in ("d/f", "d/x.db", "d/x.db-wal"):
        shutil.copy2(t.a / name, t.tmp / "copy")
        os.replace(t.tmp / "copy", t.a / name)
    told = _run(monkeypatch, ONE, inverse) or ""
    assert f"{t.a / 'd/f'} was changed after" in told and "new.txt" not in told
    assert f"{t.a / 'd/x.db'}, {t.a / 'd/x.db-wal'} hold what came" in told and told.count(str(t.a / "d/f")) == 1
    os.unlink(t.a / "d/f")
    assert _run(monkeypatch, ONE, inverse) is None and (t.a / "d/f").read_text() == "here\n"
    assert (t.a / "d/new.txt").read_text() == "mine" and "new.txt" not in "".join(txn.warnings)


@no_fork
@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_a_return_that_0_1_19_prepared_is_taken_back(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    """It did not note what the files from here hold, nor when the staged ones were made."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at, ended = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db, log"}, {DB: "db, log"}), 0, False
    while not ended:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, disk, forward, at)
        snap = txn.snapshot()
        (state,) = [item["state"] for item in snap["items"]]
        state.pop("contents"), state.pop("made")
        assert _again(monkeypatch, disk, t, snap, txn.staging) is None and tree_digest(t.a) == way.before, at
        shutil.rmtree(t.tmp)
    assert at > 5


def test_a_log_of_which_nobody_knows_what_was_in_it_counts_by_its_stamp(trip, tmp_path, monkeypatch):  # noqa: F811
    """Only its database is replaced, and it made way for that."""
    way = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db, log"}, {})
    t = way.ready(1)
    with open(t.b / DB, "ab") as fh:
        fh.write(b"there")
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None and (t.a / DB).read_bytes().endswith(b"there")
    snap = txn.snapshot()
    (state,) = [item["state"] for item in snap["items"]]
    assert state["held"] and state["fingerprint"]["files"].pop(LOG)
    assert _again(monkeypatch, ONE, t, snap, txn.staging) is None and tree_digest(t.a) == way.before


def test_a_return_that_was_taken_back_does_not_begin_again_over_the_files_of_the_user(trip, tmp_path, monkeypatch):  # noqa: F811
    t = _Kinds(trip, tmp_path, FOLDER, False, {}, {"d/new.txt": "new\n"}).ready(1)
    (t.b / "w.txt").unlink()
    shutil.copy2(t.a / "w.txt", t.b / "w.txt")
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    assert _run(monkeypatch, ONE, forward) is None and _run(monkeypatch, ONE, inverse) is None
    shutil.copytree(t.b / "d", t.a / "d")
    assert "a file appeared" in (_run(monkeypatch, ONE, forward) or "") and (t.a / "d/new.txt").exists()


def test_a_return_does_not_go_on_over_a_file_with_the_inode_of_the_one_before(trip, tmp_path, monkeypatch):  # noqa: F811
    """Everything has arrived, and then somebody has made a file of his own there: that is not what came."""
    t = _Kinds(trip, tmp_path, FOLDER, False, HERE, THERE).ready(1)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None
    (t.a / "d/f").unlink()
    (t.a / "d/f").write_text("mine\n")
    snap = _reused(txn.snapshot(), t.a / "d/f", "before")
    told = _again(monkeypatch, ONE, t, snap, txn.staging, "forward") or ""
    assert "a file at the destination changed" in told and (t.a / "d/f").read_text() == "mine\n", told


@no_fork
@pytest.mark.parametrize("changed", [True, False])
def test_a_file_that_was_changed_beside_its_copy_is_not_removed(trip, tmp_path, monkeypatch, changed):  # noqa: F811
    """Two disks, stopped when the copy was made and the file had not gone yet. Its size and its time are the same. When
    nobody has changed it the return goes on."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at, ended, found = _Kinds(trip, tmp_path, FOLDER, False, HERE, THERE), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, TWO, forward, at)
        snap, file = txn.snapshot(), t.a / "d/f"
        (state,) = [item["state"] for item in snap["items"]]
        if file.exists() and file.read_text() == "here\n" and os.path.exists(dict(state["backups"])[str(file)]):
            found += 1
            since = file.stat().st_mtime_ns
            if not changed:
                assert _again(monkeypatch, TWO, t, snap, txn.staging, "forward") is None
                assert file.read_text() == "there\n"
                shutil.rmtree(t.tmp)
                continue
            file.write_text("mine\n")
            os.utime(file, ns=(since, since))
            assert "it stays" in (_again(monkeypatch, TWO, t, snap, txn.staging, "forward") or "")
            assert file.read_text() == "mine\n"
            assert _again_until_it_ends(monkeypatch, TWO, t, snap, txn.staging) == [file]
            assert file.read_text() == "here\n"
        shutil.rmtree(t.tmp)
    assert found


@no_fork
def test_the_log_is_not_for_the_next_database_with_that_inode(trip, tmp_path, monkeypatch):  # noqa: F811
    """Stopped when the database had arrived, and its log still had its other name. Somebody makes another database
    there: the return does not go on as if that one had come with the log."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at, ended, found = _Kinds(trip, tmp_path, FOLDER, False, {}, {DB: "db, log"}), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, ONE, forward, at)
        snap = txn.snapshot()
        (state,) = [item["state"] for item in snap["items"]]
        temps = {final: temp for temp, final in state["staged"]}
        db, log = t.a / DB, t.a / LOG
        if companions.made(t.a) and not os.path.exists(temps[str(db)]) and os.path.exists(temps[str(log)]):
            os.rename(db, t.tmp / "theirs")
            db.write_text("mine")
            snap = _reused(snap, db, "staged")
            told = _again(monkeypatch, ONE, t, snap, txn.staging, "forward") or ""
            assert "a file at the destination changed" in told and db.read_text() == "mine", told
            found += 1
        shutil.rmtree(t.tmp)
    assert found or not companions.made(tmp_path)


def test_a_link_that_leads_nowhere_keeps_its_place(tmp_path, monkeypatch):
    """No file can have a second name: the look before the rename sees the link, not what it leads to."""
    DISKS[NONE](monkeypatch)
    (tmp_path / "staged").write_text("there")
    (tmp_path / "at").symlink_to("nowhere")
    with pytest.raises(ConflictError, match="a file appeared"):
        filetree._swap_in(tmp_path / "staged", tmp_path / "at")
    assert os.readlink(tmp_path / "at") == "nowhere" and (tmp_path / "staged").read_text() == "there"


@pytest.mark.parametrize("when", ["before", "in between"])
def test_the_undo_looks_into_the_log_before_and_after_it_takes_the_database(trip, tmp_path, monkeypatch, when):  # noqa: F811
    """A log with the size, the time and the inode of the one that came, and something else in it. The database is not
    taken from beside it, not for a moment. And when it is made while that one is away, the one from before, for which
    it is not, does not come to lie beside it."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db"}, {DB: "db, log"}).ready(1)
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None
    db, log, looks, taken = t.a / DB, t.a / LOG, [], []
    text, since = log.read_bytes(), log.stat().st_mtime_ns

    def write() -> None:
        log.write_bytes(b"mine" + text[4:])
        os.utime(log, ns=(since, since))

    opened, take = filetree._opened, exchange.take

    def look(state, *args):
        looks.append(args)
        if when == "in between" and len(looks) == 2:
            assert not db.exists() and not log.exists()
            write()
            meta = [log.stat().st_ino if final == log else m[0] for (_, final), m in _staged(state)]
            rows = tuple((ino, *m[1:]) for ino, (_, m) in zip(meta, _staged(state), strict=True))
            state = dataclasses.replace(state, staged_meta=rows, made=())
        return opened(state, *args)

    if when == "before":
        write()
    monkeypatch.setattr(filetree, "_opened", look)
    monkeypatch.setattr(exchange, "take", lambda parts: (taken.extend(p.path for p in parts), take(parts))[1])
    told = _run(monkeypatch, ONE, inverse) or ""
    assert log.read_bytes() == b"mine" + text[4:]
    if when == "before":
        assert f"{db} was changed" in told and db.exists() and os.fsencode(DB) not in taken
    else:
        assert f"nothing lies at {db}" in told and not db.exists() and os.fsencode(DB) in taken


def _staged(state) -> list:
    return list(zip(state.staged, state.staged_meta, strict=True))
