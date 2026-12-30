"""What has one of the names of ``exchange`` beside a database is the step's only when nothing had it before the step
began. A file somebody has under such a name stops the step before anything moves and is never touched; what the step
gave a second name is found again whatever became of the folder, and is gone when the step has ended."""

import os
import shutil
from functools import partial
from pathlib import Path

import pytest

from ctx_handover.engine import companions, exchange, filetree, gitapply, materialize
from ctx_handover.engine.errors import ConflictError
from ctx_handover.tests.unit.E import test_programs_that_stay
from ctx_handover.tests.unit.E.test_another_kind import _Kinds, _put, no_fork
from ctx_handover.tests.unit.E.test_database_moves import DISKS, FOLDER, REPO, _outcome
from ctx_handover.tests.unit.E.test_programs_that_stay import _dies
from ctx_handover.tests.unit.E.test_return_keeps import _resumed, tree_digest, trip  # noqa: F401 (fixture)

pytestmark = pytest.mark.filterwarnings("ignore:.*use of fork:DeprecationWarning")
HERE, THERE = {"up/data/app.db": "db, log", "up/k": "k\n"}, {"up/data/app.db": "db, log", "up/k": "there\n"}
CASES = pytest.mark.parametrize(("kind", "tracked"), [(FOLDER, False), (REPO, False), (REPO, True)], ids=str)
ON = pytest.mark.parametrize("disk", ["one disk", "two disks"])
FULL = test_programs_that_stay.EVERY
MINE = "somebody's own\n"


def _names(root: Path) -> list[str]:
    """What the plugin left in the project."""
    found = [p.relative_to(root) for p in root.rglob(".*ctxh-*")]
    return sorted(str(p) for p in found if ".git" not in p.parts)


def _second(root: Path) -> list[Path]:
    return [root / name for name in _names(root) if exchange.meant(name.encode()) != name.encode()]


def _run(patch_with, disk: str, run) -> str | None:
    with patch_with.context() as patch:
        DISKS.get(disk, lambda patch: None)(patch)
        return _outcome(run)


@CASES
@ON
@pytest.mark.parametrize("end", ["moved", "kept", "copy", "part", "copy.part"])
def test_a_file_of_that_name_stops_the_return(trip, tmp_path, monkeypatch, kind, tracked, disk, end):  # noqa: F811
    name = f"up/data/.app.db.ctxh-{end}"
    t = _Kinds(trip, tmp_path, kind, tracked, {**HERE, name: MINE}, THERE).ready(1)
    before, inode = tree_digest(t.a), (t.a / name).stat().st_ino
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    ready = tree_digest(t.a)
    for _ in range(2):
        told = _run(monkeypatch, disk, forward) or ""
        assert str(t.a / name) in told and "move it away, then try again" in told, told
        assert "failed too" not in told and tree_digest(t.a) == ready and (t.a / name).stat().st_ino == inode
    assert _run(monkeypatch, disk, inverse) is None
    assert tree_digest(t.a) == before and (t.a / name).stat().st_ino == inode


@CASES
@pytest.mark.parametrize("log", ["", "-wal"])
def test_one_that_arrives_stops_it_too(trip, tmp_path, monkeypatch, kind, tracked, log):  # noqa: F811
    """Nothing has the name here yet, and the step itself is going to put it there."""
    name = f"up/data/.app.db{log}.ctxh-moved"
    t = _Kinds(trip, tmp_path, kind, tracked, HERE, {**THERE, name: MINE}).ready(1)
    before = tree_digest(t.a)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    ready = tree_digest(t.a)
    told = _run(monkeypatch, "one disk", forward) or ""
    assert f"{name} on the other machine" in told and str(t.a / name) not in told and tree_digest(t.a) == ready, told
    assert _run(monkeypatch, "one disk", inverse) is None and tree_digest(t.a) == before


@pytest.mark.parametrize(
    ("kind", "tracked", "ignored"),
    [(FOLDER, False, False), (REPO, False, False), (REPO, True, False), (REPO, False, True)],
)
@ON
@pytest.mark.parametrize("end", ["moved", "kept", "copy", "part"])
def test_one_that_is_made_later_stops_the_undo(trip, tmp_path, monkeypatch, kind, tracked, disk, ignored, end):  # noqa: F811
    t = _Kinds(trip, tmp_path, kind, tracked, HERE, THERE).ready(1)
    before = tree_digest(t.a)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    if ignored:
        (t.a / ".git/info").mkdir(exist_ok=True)
        (t.a / ".git/info/exclude").write_text(".*.ctxh-*\n")
    assert _run(monkeypatch, disk, forward) is None and not _names(t.a)
    mine = t.a / f"up/data/.app.db.ctxh-{end}"
    mine.write_text(MINE)
    after = tree_digest(t.a)
    for _ in range(2):
        told = _run(monkeypatch, disk, inverse) or ""
        assert str(mine) in told and "move it away, then try again" in told and tree_digest(t.a) == after, told
    mine.rename(t.tmp / "away")
    assert _run(monkeypatch, disk, inverse) is None and tree_digest(t.a) == before


def _in_use(patch, take, parts):
    """A program opens the database when it has left its place, and has closed it again when the step has seen that."""
    with patch.context() as inner:
        inner.setattr(companions, "in_hand", lambda *_: True)
        return take(parts)


def _stopped(trip, tmp_path, kind, tracked, disk, step, *, patch_with, there=THERE, busy=False):  # noqa: F811
    """A return stopped before every move of the database in the step, or in its inverse: ``(trip, before, again)``."""
    way, at = _Kinds(trip, tmp_path, kind, tracked, HERE if len(there) > 1 else {"up/data/app.db": "db"}, there), 0
    while True:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        assert txn.dests()[0][1] == str(t.a), txn.warnings
        snap, ((_, forward, inverse),) = txn.snapshot(), txn.commit_steps()
        if step == "back":
            assert _outcome(forward) is None
            snap = txn.snapshot()
        with patch_with.context() as patch:
            if busy:
                patch.setattr(exchange, "take", partial(_in_use, patch, exchange.take))
            if not _dies(patch, disk, inverse if step == "back" else forward, at):
                break
        yield t, way.before, partial(_resumed, t, snap, txn.staging)
        shutil.rmtree(t.tmp)
    assert at > 4


QUICK = [(False, "two disks", "another database"), (True, "one disk", "nothing")]


def _again(monkeypatch, disk: str, resume, then: str) -> tuple[str, list[str]]:
    txn = resume()
    ((_, forward, inverse),) = txn.commit_steps()
    told = _run(monkeypatch, disk, forward if then == "goes on" else inverse)
    return told or "", list(txn.warnings)


@no_fork
@CASES
@ON
@pytest.mark.parametrize("step", ["there", "back"])
@pytest.mark.parametrize("since", ["another database", "nothing"])
def test_nothing_is_left_when_the_folder_is_back(trip, tmp_path, monkeypatch, kind, tracked, disk, step, since):  # noqa: F811
    """Somebody moves the folder away after a stop, and the return is taken back without it. A file the step gave a
    second name there is told of, and gone, or named, when the folder is there again and the return was taken back
    once more. The next return ends at the place."""
    if not FULL and kind is REPO and (tracked, disk, since) not in QUICK:
        pytest.skip("slow, and the same code: CTXH_ALL_MOVES")
    lost = 0
    for t, before, resume in _stopped(trip, tmp_path, kind, tracked, disk, step, patch_with=monkeypatch):
        if not FULL and not _second(t.a):
            continue
        folder, moved = t.a / "up/data", t.tmp / "moved"
        second = _second(folder)
        folder.rename(moved)
        if since == "another database":
            _put(t.a, {"up/data/app.db": "db"})
            made = (folder / "app.db").read_bytes()
        told, warned = _again(monkeypatch, disk, resume, "is taken back")
        if since == "another database":
            assert (folder / "app.db").read_bytes() == made
        if second:
            lost += 1
            assert told or warned, second
        if folder.exists():
            shutil.rmtree(folder)
        folder.parent.mkdir(exist_ok=True)
        moved.rename(folder)
        told, warned = _again(monkeypatch, disk, resume, "is taken back")
        if kind is FOLDER and since == "nothing":  # it was made anew with the files from before, somebody replaced it
            assert all(str(name) in told for name in _second(t.a)), told
            assert all("not in the backup any more" in text for text in warned)  # what had arrived in it is back
            continue
        if told:  # a whole copy of which nobody can say any more where it belongs: the user has to look at it
            copies = _second(t.a)
            assert disk == "two disks" and [str(path) in told for path in copies] == [True], told
            assert "ctxh-copy" in copies[0].name and "move it away, then try again" in told
            copies[0].rename(t.tmp / "away")
            told, warned = _again(monkeypatch, disk, resume, "is taken back")
        assert not told and not warned and not _names(t.a), told
        assert tree_digest(t.a) == before
        (t.b / "w.txt").write_text("three\n")
        txn = t.prepare_back()
        assert txn.dests()[0][1] == str(t.a), txn.warnings
        ((_, forward, _),) = txn.commit_steps()
        assert _run(monkeypatch, disk, forward) is None and (t.a / "w.txt").read_text() == "three\n"
        assert not _names(t.a)
    assert lost


@no_fork
def test_git_a_step_that_goes_on_says_it_too(trip, tmp_path, monkeypatch):  # noqa: F811
    lost = 0
    for t, _, resume in _stopped(trip, tmp_path, REPO, False, "two disks", "there", patch_with=monkeypatch):
        folder, moved = t.a / "up/data", t.tmp / "moved"
        second = _second(folder)
        folder.rename(moved)
        told, warned = _again(monkeypatch, "two disks", resume, "goes on")
        if second:
            lost += 1
            assert told or any(str(folder) in line and "ctxh-moved" in line for line in warned), second
    assert lost


@CASES
@pytest.mark.parametrize("when", ["before it goes", "after it came", "and goes again"])
def test_one_that_appears_while_the_step_runs(trip, tmp_path, monkeypatch, kind, tracked, when):  # noqa: F811
    """``claim`` had seen none. The step is refused, the file is named and stays."""
    t = _Kinds(trip, tmp_path, kind, tracked, HERE, THERE).ready(1)
    mine, before = t.a / "up/data/.app.db.ctxh-moved", tree_digest(t.a)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    take, put, ready = exchange.take, exchange.put, tree_digest(t.a)

    def for_a_moment(parts):
        mine.write_text(MINE)
        try:
            return take(parts)
        finally:
            mine.unlink()

    if when == "and goes again":
        for run, then in ((forward, ready), (inverse, None)):
            with monkeypatch.context() as patch:
                patch.setattr(exchange, "take", for_a_moment)
                told, now = _outcome(run), tree_digest(t.a)
            assert told is not None and "failed too" not in told and now == (then or now), told
            assert _outcome(forward if run is forward else inverse) is None
        assert tree_digest(t.a) == before
        return
    with monkeypatch.context() as patch:
        if when == "before it goes":
            patch.setattr(exchange, "take", lambda parts: (mine.exists() or mine.write_text(MINE), take(parts))[1])
        else:
            patch.setattr(exchange, "put", lambda parts: (put(parts), mine.exists() or mine.write_text(MINE))[0])
        told = _outcome(forward) or ""
    assert str(mine) in told and mine.read_text() == MINE, told
    mine.unlink()
    assert _outcome(inverse) is None and tree_digest(t.a) == before


def test_git_somebodys_file_when_the_step_died_later(trip, tmp_path, monkeypatch):  # noqa: F811
    """The databases had been moved, and nothing was on record any more. The undo has to move a log all the same: a
    program has made another database beside it."""
    t = _Kinds(trip, tmp_path, REPO, False, HERE, THERE).ready(1)
    txn = t.prepare_back()
    snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()

    def dies(*_a, **_kw):
        os._exit(9)

    child = os.fork()
    if not child:
        monkeypatch.setattr(gitapply, "_still_used", dies)
        forward()
        os._exit(1)
    assert os.waitstatus_to_exitcode(os.waitpid(child, 0)[1]) == 9
    ((where),) = (t.a / ".git").glob("ctxh-step-*")
    assert exchange.claimed(os.fsencode(where / "begun")) == {}
    db, mine = t.a / "up/data/app.db", t.a / "up/data/.app.db-wal.ctxh-moved"
    assert db.with_name("app.db-wal").exists()
    db.unlink()
    db.write_text("made here")
    mine.write_text(MINE)
    told, _ = _again(monkeypatch, "one disk", partial(_resumed, t, snap, txn.staging), "is taken back")
    assert str(mine) in told and mine.read_text() == MINE and db.read_text() == "made here", told


@no_fork
@CASES
@ON
@pytest.mark.parametrize("then", ["goes on", "is taken back"])
def test_a_stop_while_it_goes_back_to_its_program(trip, tmp_path, monkeypatch, kind, tracked, disk, then):  # noqa: F811
    """A database without a log that the other machine deleted; a program has it open, so it lies at its place again
    when Hermes dies, and nothing in the folder of the step tells of its second name."""
    if not FULL and kind is REPO and (tracked or (disk == "one disk") != (then == "goes on")):
        pytest.skip("slow, and the same code: CTXH_ALL_MOVES")
    stops = partial(_stopped, trip, tmp_path, kind, tracked, disk, "there", patch_with=monkeypatch, busy=True)
    alone = 0
    for t, before, resume in stops(there={"up/data/app.db": ""}):
        slots = [p for where in (*t.a.rglob("ctxh-step-*"), *t.tmp.rglob("tree-backup/*")) for p in where.rglob("*")]
        alone += bool(_names(t.a)) and not [p for p in slots if p.is_file() and p.name != "begun"]
        told, _ = _again(monkeypatch, disk, resume, then)
        assert not told and not _names(t.a), told
        assert then == "goes on" or tree_digest(t.a) == before
        assert (t.a / "up/data/app.db").exists() == (then != "goes on")
    assert alone or kind is FOLDER, "never the moment this is about"


@no_fork
def test_what_a_program_writes_after_it_went_back_stays_the_version_at_the_place(tmp_path, monkeypatch):
    """The copy goes before the second name: the other way round it is taken for a database that has left its place."""
    at = met = 0
    while True:
        at += 1
        base = tmp_path / str(at)
        for name in ("place", "slot"):
            (base / name).mkdir(parents=True)
        db, slot = base / "place/app.db", base / "slot/app.db"
        db.write_text("1")
        part = exchange.Part(b"app.db", os.fsencode(db), os.fsencode(slot))
        with monkeypatch.context() as patch:
            patch.setattr(companions, "in_hand", lambda *_: True)
            if not _dies(patch, "two disks", lambda part=part: exchange.take([part]), at):
                break
        if db.exists():
            with open(db, "a") as fh:
                fh.write(" and more")
            met += 1
            assert exchange.tidy([part]) == [] and db.read_text() == "1 and more" and not slot.exists(), at
    assert met > 4


@pytest.mark.parametrize("disk", ["one disk", *DISKS])
@pytest.mark.parametrize("still", [True, False], ids=["open", "closed"])
@pytest.mark.parametrize("known", [True, False])
def test_what_was_written_while_it_was_copied(tmp_path, monkeypatch, disk, still, known):
    """Another database is at the place by then, so this one cannot go back: the backup gets the file itself."""
    place, slot = tmp_path / "proj/app.db", tmp_path / "tree-backup/s/app.db"
    for path in (place, slot):
        path.parent.mkdir(parents=True)
    place.write_text("before")
    stamp = companions.stamp(place) if known else None
    part = exchange.Part(b"app.db", os.fsencode(place), os.fsencode(slot), stamp)
    with monkeypatch.context() as patch, open(place, "ab", buffering=0) as fh:
        DISKS.get(disk, lambda patch: None)(patch)
        aside = exchange._aside

        def and_another(p):
            way = aside(p)
            fh.write(b", and since")
            if not still:
                fh.close()
            place.write_text("another")
            return way

        patch.setattr(exchange, "_aside", and_another)
        exchange.take([part])
    assert slot.read_text() == "before, and since" and place.read_text() == "another"
    assert not list(tmp_path.rglob(".app.db.*"))


@pytest.mark.parametrize("since", ["before it goes", "while it is copied"])
@pytest.mark.parametrize("end", ["moved", "kept"])
def test_one_that_appears_meanwhile_is_not_replaced(tmp_path, monkeypatch, since, end):
    place, slot = tmp_path / "proj/app.db", tmp_path / "tree-backup/s/app.db"
    for path in (place, slot):
        path.parent.mkdir(parents=True)
    place.write_text("before")
    mine = place.with_name(f".app.db.ctxh-{end}")
    part = exchange.Part(b"app.db", os.fsencode(place), os.fsencode(slot))
    if since == "before it goes":
        mine.write_text(MINE)
    elif end == "kept":
        pytest.skip("the step has given that name itself by then")
    with monkeypatch.context() as patch:
        DISKS["two disks"](patch)
        copy = exchange._copy
        patch.setattr(exchange, "_copy", lambda *a: (copy(*a), mine.write_text(MINE)))
        with pytest.raises(FileExistsError) as told:
            exchange.take([part])
    assert os.fsencode(mine) in map(os.fsencode, filter(None, (told.value.filename, told.value.filename2)))
    assert mine.read_text() == MINE and place.read_text() == "before"
    assert not list(slot.parent.iterdir())


@pytest.mark.parametrize("text", [b"a\x001e1000", b"a\0", b"a\0one", b"a", b"a\x001\0b"])
def test_a_record_that_is_damaged_is_named(tmp_path, text):
    """★ Each of its numbers. Nobody takes a file for one of the step's then, and the handover ends, marked."""
    root, record = os.fsencode(tmp_path / "proj"), os.fsencode(tmp_path / "begun")
    (tmp_path / "begun").write_bytes(text)
    for ask in (exchange.claimed, lambda r: exchange.release(r, root), lambda r: exchange.elsewhere(r, root)):
        with pytest.raises(ConflictError, match="notes of the handover") as told:
            ask(record)
        assert told.value.details["needs_attention"] is True and str(tmp_path / "begun") in told.value.message
    (tmp_path / "begun").write_bytes(b"")
    assert exchange.claimed(record) == {} and exchange.release(record, root) == []


@no_fork
@pytest.mark.parametrize("kind", [FOLDER, REPO])
def test_a_step_whose_record_is_damaged_says_where_the_files_from_before_are(trip, tmp_path, monkeypatch, kind):  # noqa: F811
    """★ The process dies in the step, and then somebody changes a number in its record. Neither the undo nor the end
    goes on with that: both say which record it is, and where what is from before lies, and need a person. When it is
    as it was, the undo goes on. Mutant: the error of Python, at every try."""
    here = {"d/f": "here\n", "app.db": "db, log", "app.db-wal": "log"}
    there = {"d/f": "there\n", "app.db": "db, other", "app.db-wal": "other"}
    way, at, found = _Kinds(trip, tmp_path, kind, False, here, there), 0, 0
    while found < 2:
        at += 1
        t = way.ready(at)
        before, txn = tree_digest(t.a), t.prepare_back()
        snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()
        with monkeypatch.context() as patch:
            assert _dies(patch, "one disk", forward, at), "no step has both"
        places = [Path(p) for p in (snap["items"][0]["state"].get("record"),) if p]
        records = [p for p in [*places, *(t.a / ".git").glob("ctxh-step-*/begun")] if p.exists() and p.read_bytes()]
        if not records or ((t.a / "d/f").exists() and (t.a / "app.db").exists()):
            shutil.rmtree(t.tmp)
            continue
        (record,) = records
        whole = record.read_bytes()
        record.write_bytes(whole + b"\0another\0" + b"1e1000")
        for end in (lambda txn: txn.commit_steps()[0][2](), *([lambda txn: txn.discard()] if kind is FOLDER else [])):
            with pytest.raises(ConflictError, match="notes of the handover") as told:
                end(_resumed(t, snap, txn.staging))
            assert told.value.details["needs_attention"] is True and str(record) in told.value.message
            assert "from before" in told.value.message or "as they were before" in told.value.message, (
                told.value.message
            )
        record.write_bytes(whole)
        _resumed(t, snap, txn.staging).commit_steps()[0][2]()
        assert tree_digest(t.a) == before
        found += 1


def test_the_record(tmp_path):
    root, record = os.fsencode(tmp_path / "proj"), os.fsencode(tmp_path / "s/begun")
    (tmp_path / "proj/up").mkdir(parents=True)
    (tmp_path / "proj/up/.b.ctxh-kept").write_text(MINE)
    assert exchange.claim(record, root, [b"up/a", b"up/b"]) == os.path.join(root, b"up/.b.ctxh-kept")
    assert exchange.claimed(record) is None and exchange.release(record, root) == []
    assert exchange.claim(record, root, [b"up/a"], [b"up/.a.ctxh-copy"]) == os.path.join(root, b"up/.a.ctxh-copy")
    assert exchange.claim(record, root, [b"up/a", b"gone/c"]) is None
    assert exchange.claimed(record) == {b"up/a": (tmp_path / "proj/up").stat().st_ino, b"gone/c": 0}
    own = tmp_path / "proj/up/.a.ctxh-moved"
    own.write_text("1")
    assert exchange.claim(record, root, [b"up/a"]) is None  # it is the step's
    assert exchange.release(record, root) == [os.fsencode(own)]
    assert list(exchange.claimed(record)) == [b"up/a"] and exchange.elsewhere(record, root) is None
    (tmp_path / "proj/up").rename(tmp_path / "moved")
    assert exchange.release(record, root) == [] and str(tmp_path / "proj/up") in exchange.elsewhere(record, root)
    (tmp_path / "moved").rename(tmp_path / "proj/up")
    own.unlink()
    assert exchange.release(record, root) == [] and exchange.claimed(record) == {}
    assert [path.name for path in (tmp_path / "s").iterdir()] == ["begun"]


def test_tidy_leaves_alone_what_nobody_wrote_down(tmp_path):
    """One disk, one database: the same names, with a record that does not have it and a slot that shows nothing."""
    for name in ("place", "slot"):
        (tmp_path / name).mkdir()
    (tmp_path / "place/app.db").write_text("1")
    part = exchange.Part(b"app.db", os.fsencode(tmp_path / "place/app.db"), os.fsencode(tmp_path / "slot/app.db"))
    mine = [tmp_path / f"place/.app.db.ctxh-{end}" for end in ("moved", "copy", "kept", "part", "copy.part")]
    mine.append(tmp_path / "place/..app.db.ctxh-moved.ctxh-part")
    for path in mine:
        shutil.copy2(tmp_path / "place/app.db", path)
    assert exchange.tidy([part], [b"other"]) == [] and all(path.read_text() == "1" for path in mine)
    exchange.tidy([part], [b"app.db"])
    assert not any(path.exists() for path in mine) and (tmp_path / "place/app.db").read_text() == "1"


def test_tidy_keeps_the_version_that_is_nowhere_else(tmp_path):
    """The database was replaced while it was copied, and the new one has left its place: the old one is not that."""
    for name in ("place", "slot"):
        (tmp_path / name).mkdir()
    near, kept = tmp_path / "place/.app.db.ctxh-moved", tmp_path / "place/.app.db.ctxh-kept"
    near.write_text("the new one")
    kept.write_text("the old one")
    part = exchange.Part(b"app.db", os.fsencode(tmp_path / "place/app.db"), os.fsencode(tmp_path / "slot/app.db"))
    assert exchange.tidy([part], [b"app.db"]) == [os.fsencode(kept)]
    assert kept.read_text() == "the old one" and (tmp_path / "place/app.db").read_text() == "the new one"


def test_git_leaves_a_database_of_that_name_to_git(tmp_path):
    for name in ("app.db", ".app.db.ctxh-moved"):
        (tmp_path / name).write_bytes(b"SQLite format 3\0")
    entry = (b"100644", b"1" * 40)
    changes = {name: gitapply._Change(b"M", entry, entry) for name in (b"app.db", b".app.db.ctxh-moved")}
    assert gitapply._movable(tmp_path, changes, companions.groups(tmp_path, changes)) == {b"app.db"}


@no_fork
def test_a_snapshot_of_an_older_version_has_no_record(trip, tmp_path, monkeypatch):  # noqa: F811
    """0.1.17 died with a file in its hands: what has such a name counts as the step's, as it did there."""
    for t, before, resume in _stopped(trip, tmp_path, FOLDER, False, "two disks", "there", patch_with=monkeypatch):
        txn = resume()
        item = txn.items[0]
        state = filetree.state_to_dict(item.state)
        Path(filetree.state_from_dict(state).record).unlink(missing_ok=True)
        assert state.pop("record")
        item.state = filetree.state_from_dict(state)
        assert item.state.record is None
        ((_, _, inverse),) = txn.commit_steps()
        assert _run(monkeypatch, "two disks", inverse) is None
        assert tree_digest(t.a) == before


@no_fork
@pytest.mark.parametrize("disk", DISKS)
def test_an_empty_mark_is_not_the_file_from_before(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    """The project is gone after a stop: the message names the files from before, no mark and no half of a copy."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    marks = 0
    for t, _, resume in _stopped(trip, tmp_path, FOLDER, False, disk, "there", patch_with=monkeypatch):
        marks += bool(list(t.tmp.rglob("tree-backup/*/.*.ctxh-part")))
        t.a.rename(t.tmp / "moved")
        told, _ = _again(monkeypatch, disk, resume, "is taken back")
        assert ".ctxh-part" not in told, told
        lies = [p for p in t.tmp.rglob("tree-backup/*/*") if p.is_file() and not p.name.endswith("part")]
        assert ("from before" in told) == bool(lies) and all(str(p) in told for p in lies), told
        assert not [p for p in materialize.only_copies(resume().staging) if p.name.endswith("ctxh-part")]
    assert marks


@pytest.mark.parametrize("lies", ["the one that arrived", "another one", "nothing"])
def test_the_message_says_what_became_of_the_file(tmp_path, lies):
    """Only a second name is left over: nothing was changed, and nothing says so. Then something was."""
    final, slot = tmp_path / "proj/app.db", tmp_path / "tree-backup/w0/b0000001"
    for path in (final, slot):
        path.parent.mkdir(parents=True)
    temp = final.with_name(".app.db.ctxh-000000")
    temp.write_text("there")
    st = temp.stat()
    slot.write_text("before")
    if lies != "nothing":
        final.write_text("another")
    if lies == "the one that arrived":
        temp.unlink()
    state = filetree.TreeApplyState(
        dest=final.parent,
        mode=filetree.DestMode.UPDATE,
        partial=None,
        staged=((temp, final),),
        backups=((final, slot),),
        removed=(),
        expect=((final, 6, 1, 1),),
        staged_meta=((st.st_ino, 5, st.st_mtime_ns, "x"),),
    )
    says = filetree._what_stays(final, arrived=not temp.exists())
    assert ("changed after the handover had put it there" in says) == (lies == "the one that arrived")
    assert ("nothing lies at" in says) == (lies == "nothing")
    if lies == "another one":
        told = _outcome(partial(filetree.rollback, state)) or ""
        assert "is not the file the handover knows; it stays" in told and str(slot) in told, told
        assert final.read_text() == "another" and slot.read_text() == "before"


def _left_over(tmp_path, *, arrived: bool) -> tuple[filetree.TreeApplyState, Path, Path]:
    """A step whose database lies at its place, and another version beside it that nobody can place."""
    final, slot = tmp_path / "proj/app.db", tmp_path / "tree-backup/w0/b0000001"
    for path in (final, slot):
        path.parent.mkdir(parents=True)
    final.write_text("1")
    left = final.with_name(".app.db.ctxh-moved")
    left.write_text("another version")
    if arrived:
        slot.write_text("before")
    record = slot.parent.with_name(".w0.begun")
    exchange._write_down(os.fsencode(record), {b"app.db": final.parent.stat().st_ino})
    size, mtime, ino = filetree._stamp(final)
    state = filetree.TreeApplyState(
        dest=final.parent,
        mode=filetree.DestMode.UPDATE,
        partial=None,
        staged=((final.with_name(".app.db.ctxh-000000"), final),) if arrived else (),
        backups=((final, slot),),
        removed=() if arrived else (final,),
        expect=((final, 6, 1, 1),) if arrived else ((final, size, mtime, ino),),
        staged_meta=((ino, size, mtime, filetree.sha256_file(final)),) if arrived else (),
        record=record,
    )
    return state, final, left


@pytest.mark.parametrize("arrived", [False, True])
def test_the_message_of_a_second_name_alone(tmp_path, arrived):
    state, final, left = _left_over(tmp_path, arrived=arrived)
    told = _outcome(partial(filetree.rollback, state)) or ""
    assert str(left) in told and "had put it there" not in told and "it stays" not in told, told
    assert final.read_text() == "1" and left.read_text() == "another version"
    left.unlink()
    assert _outcome(partial(filetree.rollback, state)) is None
    assert final.read_text() == ("before" if arrived else "1") and not state.record.exists()


def test_the_record_alone_tells_that_a_step_has_begun(tmp_path):
    """Nothing is in the backup, and the project was moved with a second name in it."""
    state, final, _ = _left_over(tmp_path, arrived=False)
    final.parent.rename(tmp_path / "moved")
    told = _outcome(partial(filetree.rollback, state)) or ""
    assert "is gone (if it was moved or renamed, move it back" in told and "from before" not in told, told
    assert state.record.exists()
