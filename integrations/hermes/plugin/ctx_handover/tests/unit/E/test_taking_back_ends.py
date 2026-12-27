"""Taking a return back ends when the user has done what the message says, wherever it had stopped: also when a file
with one of the names of ``exchange`` came with the return, or was changed by it. A stop says where the files from
before are. What appears under such a name while the step runs, or after it died, is not replaced and not deleted."""

import itertools
import os
import re
import shutil
from pathlib import Path
from types import SimpleNamespace

import pytest

from ctx_handover.engine import exchange, filetree, gitapply, gitops
from ctx_handover.engine.errors import ConflictError
from ctx_handover.tests.unit.E import test_programs_that_stay
from ctx_handover.tests.unit.E.test_another_kind import _Kinds, _put, no_fork
from ctx_handover.tests.unit.E.test_database_moves import FOLDER, REPO, _other_disk, _outcome
from ctx_handover.tests.unit.E.test_names_of_the_step import CASES, HERE, MINE, ON, THERE, _names, _run, _stopped
from ctx_handover.tests.unit.E.test_programs_that_stay import _dies
from ctx_handover.tests.unit.E.test_return_keeps import _resumed, tree_digest, trip  # noqa: F401 (fixture)

pytestmark = pytest.mark.filterwarnings("ignore:.*use of fork:DeprecationWarning")
FULL = test_programs_that_stay.EVERY
SECOND = [".{}.ctxh-moved", ".{}.ctxh-kept", ".{}.ctxh-copy", ".{}.ctxh-part", ".{}.ctxh-copy.part"]
SECOND += ["..{}.ctxh-copy.ctxh-part", "..{}.ctxh-moved.ctxh-part", "..{}.ctxh-moved.ctxh-moved"]
# the file that moves: here, there; its name sorts before or after the others; a database only when it has arrived
FILES = {"notes.txt": ("one\n", "two\n"), "#n": ("one\n", "two\n"), "store": ("one\n", "db")}
NAMED = re.compile(r"(/\S*ctxh-(?:moved|kept|copy|part)(?:\.ctxh-\w+|\.part)?)(?=:| \(move| has a name)")


def _slow(kind, *others: bool) -> None:
    """A repository runs git for every stop, and what decides is the same code: one case, all with CTXH_ALL_MOVES."""
    if not FULL and kind is REPO and any(others):
        pytest.skip("slow, and the same code: CTXH_ALL_MOVES")


def _follow(t, told: str, away: dict[Path, bytes]) -> None:
    """Move away the file the message names, as it says."""
    assert "move it away, then try again" in told, told
    named = [Path(name) for name in NAMED.findall(told) if t.a in Path(name).parents]
    lies = [path for path in named if os.path.lexists(path)]
    assert lies, f"nothing to move away: {told}"
    for path in lies:
        assert path not in away, f"the same file again: {told}"
        away[path] = path.read_bytes()
        path.rename(t.tmp / f"away{len(away)}")


@no_fork
@CASES
@ON
@pytest.mark.parametrize("since", ["it comes", "it is changed", "it goes", "it stays"])
def test_taking_back_ends_after_the_advice(trip, tmp_path, monkeypatch, kind, tracked, disk, since):  # noqa: F811
    _slow(kind, tracked, disk == "two disks", since not in ("it comes", "it is changed"))
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    for name, second in itertools.product(FILES, SECOND if FULL else [SECOND[0], SECOND[-1]]):
        if not FULL and kind is REPO and (name != "store" or second != SECOND[0]):
            continue
        reserved = f"d/{second.format(name)}"
        here, there = ({f"d/{name}": text} for text in FILES[name])
        here |= {reserved: MINE} if since != "it comes" else {}
        there |= (
            {reserved: {"it comes": "theirs\n", "it is changed": "theirs\n"}.get(since, "")}
            if since != "it stays"
            else {}
        )
        way, at, ended = _Kinds(trip, tmp_path / f"{name}{SECOND.index(second)}", kind, tracked, here, there), 0, False
        while not ended:
            at += 1
            t = way.ready(at)
            txn = t.prepare_back()
            assert txn.dests()[0][1] == str(t.a), txn.warnings
            snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()
            with monkeypatch.context() as patch:
                ended = not _dies(patch, disk, forward, at)
            if ended:  # and once after all of it
                snap = txn.snapshot()
            away: dict[Path, bytes] = {}
            for _ in range(4):
                ((_, _, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
                told = _run(monkeypatch, disk, inverse)
                if told is None:
                    break
                moved = [
                    p for p in (txn.staging / "tree-backup").glob("*/*") if not exchange.never_whole(os.fsencode(p))
                ]
                assert kind is REPO or not moved or all(str(path) in told for path in moved), told
                _follow(t, told, away)
            assert told is None, told
            for n, path in enumerate(away, 1):
                if away[path] == MINE.encode() and not os.path.lexists(path):  # else it had arrived
                    (t.tmp / f"away{n}").rename(path)
            assert tree_digest(t.a) == way.before, (name, second, at, away)
            assert since in ("it stays", "it goes", "it is changed") or kind is REPO or not away, (
                "it was the step's own"
            )
            assert all(text in (MINE.encode(), b"theirs\n") for text in away.values())
            shutil.rmtree(t.tmp)
        assert at > 1


NOTE = "d/.notes.txt.ctxh-moved"


def _changed(trip, tmp_path):  # noqa: F811
    """A folder without git; the return has changed a file and the one with the name of its second one."""
    here = {"d/notes.txt": "one\n", NOTE: MINE}
    return _Kinds(trip, tmp_path, FOLDER, False, here, {"d/notes.txt": "two\n", NOTE: "theirs\n"})


@no_fork
@ON
@pytest.mark.parametrize("since", ["nothing", "the folder was moved away"])
def test_an_undo_that_dies_is_ended_by_the_next(trip, tmp_path, monkeypatch, disk, since):  # noqa: F811
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at, ended, named = _changed(trip, tmp_path), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        ((_, forward, inverse),) = txn.commit_steps()
        assert _run(monkeypatch, disk, forward) is None
        snap = txn.snapshot()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, disk, inverse, at)
        second = [name for name in _names(t.a) if ".notes.txt.ctxh-moved.ctxh" not in name and name != NOTE]
        second = [name for name in second if exchange.meant(name.encode()) == b"d/notes.txt"]
        if since != "nothing" and not ended:
            (t.a / "d").rename(t.tmp / "moved")
        txn = _resumed(t, snap, txn.staging)
        ((_, _, inverse),) = txn.commit_steps()
        assert _run(monkeypatch, disk, inverse) is None, at
        if since == "nothing":
            assert tree_digest(t.a) == way.before and not txn.warnings, at
        elif second:
            named += 1
            assert any(f"{t.a / 'd'} is another folder" in line for line in txn.warnings), (second, txn.warnings)
        shutil.rmtree(t.tmp)
    assert at > 8 and (named or since == "nothing" or disk == "one disk")  # there the one name it uses is NOTE's


def test_the_version_from_before_goes_back_when_its_name_is_free(trip, tmp_path, monkeypatch):  # noqa: F811
    """The names the undo needs are on record; the file that has one of them itself comes when they are not any more."""
    t = _changed(trip, tmp_path).ready(1)
    before = tree_digest(t.a)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    assert _run(monkeypatch, "one disk", forward) is None
    put, seen, kept = exchange.put, [], t.a / "d/.notes.txt.ctxh-kept"

    def watched(parts):
        put(parts)
        if parts[0].path == b"w.txt":
            return
        ((record,),) = [list(t.tmp.rglob("*.begun"))]
        seen.append(({p.path for p in parts}, set(exchange.claimed(os.fsencode(record)))))
        if len(seen) == 1:
            kept.write_text("since\n")

    with monkeypatch.context() as patch:
        patch.setattr(exchange, "put", watched)
        told = _outcome(inverse) or ""
    assert seen[0][0] == {b"d/notes.txt"} and b"d/notes.txt" in seen[0][1]
    assert len(seen) == 1 and str(kept) in told and f"nothing lies at {t.a / NOTE}" in told and "b0000001" in told, told
    kept.rename(t.tmp / "away")
    with monkeypatch.context() as patch:
        patch.setattr(exchange, "put", watched)
        assert _outcome(inverse) is None and tree_digest(t.a) == before
    assert seen[1:] == [({NOTE.encode()}, {NOTE.encode()})]


@pytest.mark.parametrize("since", ["it was written to", "a program has it open", "written to while the undo looks"])
def test_what_arrived_and_was_changed_is_not_taken_back(trip, tmp_path, monkeypatch, since):  # noqa: F811
    t = _changed(trip, tmp_path).ready(1)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    assert _run(monkeypatch, "one disk", forward) is None
    note, groups = t.a / NOTE, filetree._groups
    if since == "it was written to":
        note.write_text("since\n")
    elif since == "a program has it open":
        monkeypatch.setattr(filetree.companions, "still_open", lambda path: Path(os.fsdecode(path)) == note)
    else:
        monkeypatch.setattr(filetree, "_groups", lambda *a: (note.write_text("since\n"), groups(*a))[1])
    text = "theirs\n" if since == "a program has it open" else "since\n"
    told = _outcome(inverse) or ""
    assert f"{note} has a name the handover needs" in told and note.read_text() == text, told
    assert "the files from before are" in told and "tree-backup" in told, told
    note.rename(t.tmp / "away")
    monkeypatch.setattr(filetree, "_groups", groups)
    assert _outcome(inverse) is None and note.read_text() == MINE and (t.tmp / "away").read_text() == text


@no_fork
@pytest.mark.parametrize("disk", ["one disk", "two disks"])
@pytest.mark.parametrize("then", ["goes on", "is taken back"])
def test_git_a_stop_says_where_the_files_from_before_are(trip, tmp_path, monkeypatch, disk, then):  # noqa: F811
    said = 0
    for t, _, resume in _stopped(trip, tmp_path, REPO, False, disk, "there", patch_with=monkeypatch):
        old = [
            p for p in (t.a / ".git").glob("ctxh-step-*/old/up/data/app.db") if not (t.a / "up/data/app.db").exists()
        ]
        mine = t.a / "up/data/.app.db.ctxh-copy"
        if not old or mine.exists():
            continue
        mine.write_text(MINE)
        ((_, forward, inverse),) = resume().commit_steps()
        told = _run(monkeypatch, disk, forward if then == "goes on" else inverse) or ""
        assert str(mine) in told and "move it away" in told and mine.read_text() == MINE, told
        assert re.search(r"files? from before (is|are) \S*/old/up/data/app\.db", told), told
        assert "the files as they were before are in the git objects in " in told, told
        said += 1
    assert said


def test_where_they_are_is_not_cut_off(tmp_path):
    """It stands at the end, and names are long."""
    undo = ConflictError(f"{'long/' * 400}app.db has the place; the file from before is b0000001", kind="foreign")
    told = gitops.undo_failed(ConflictError("a file appeared", kind="foreign"), undo, path=tmp_path)
    assert "(long/long/" in told.message and "the file from before is b0000001): check that place" in told.message
    assert len(told.details["undo_error"]) == 600
    assert len(gitops.undo_failed(OSError("x" * 9000), undo, path=tmp_path).message) < 3000


def test_git_a_clean_repository_has_them_in_its_commit(tmp_path):
    state = SimpleNamespace(out_state=None, tmp=None, h0="c0ffee", dest=tmp_path)
    with pytest.raises(ConflictError) as raised, gitapply._says_where(state, tmp_path / "step"):
        raise ConflictError("stopped", kind="dirty", needs_attention=True)
    assert raised.value.message == "stopped; the files as they were before are those of commit c0ffee"
    assert raised.value.details == {"kind": "dirty", "needs_attention": True}


@CASES
@ON
@pytest.mark.parametrize("both", [False, True], ids=["there", "here and there"])
def test_a_file_on_the_other_machine_is_to_be_moved_there(trip, tmp_path, monkeypatch, kind, tracked, disk, both):  # noqa: F811
    name = "up/data/.app.db.ctxh-moved"
    here = {**HERE, name: MINE} if both else HERE
    t = _Kinds(trip, tmp_path, kind, tracked, here, {**THERE, name: "theirs\n"}).ready(1)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    ready = tree_digest(t.a)
    told = _run(monkeypatch, disk, forward) or ""
    assert f"{name} on the other machine" in told and "then hand over again" in told, told
    assert (str(t.a / name) in told) == both and ("move both away" if both else "move it away there") in told, told
    assert tree_digest(t.a) == ready and _run(monkeypatch, disk, inverse) is None
    if both:
        return  # git, or the plugin, saw it: the project has changed when it is away (``docs/limits.md``)
    (t.b / name).unlink()
    txn = t.prepare_back()
    assert txn.dests()[0][1] == str(t.a), txn.warnings
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, disk, forward) is None and (t.a / "up/k").read_text() == "there\n"


@no_fork
@CASES
@ON
@pytest.mark.parametrize("since", ["another database", "a file in the place of the folder", "nothing"])
def test_the_folder_that_was_moved_away_is_named(trip, tmp_path, monkeypatch, kind, tracked, disk, since):  # noqa: F811
    """What the step gave a second name in it may be the only copy of the version from before."""
    _slow(kind, tracked, disk == "one disk", since != "another database")
    lost = 0
    for t, _, resume in _stopped(trip, tmp_path, kind, tracked, disk, "there", patch_with=monkeypatch):
        folder, moved = t.a / "up/data", t.tmp / "moved"
        second = [p.name for p in folder.glob(".app.db.ctxh-*") if p.name.endswith(("moved", "kept"))]
        if not second:
            continue
        folder.rename(moved)
        if since == "another database":
            _put(t.a, {"up/data/app.db": "db, log"})
        elif since != "nothing":
            folder.write_text(MINE)
        txn = resume()
        ((_, _, inverse),) = txn.commit_steps()
        told = "\n".join([_run(monkeypatch, disk, inverse) or "", *txn.warnings])
        if since == "a file in the place of the folder":
            assert "has the place of" in told, told
            continue
        lost += 1
        assert f"{folder} is another folder than when the handover was interrupted" in told, told
        assert ".app.db.ctxh-moved or .app.db.ctxh-kept is a second name" in told, told
    assert lost or since == "a file in the place of the folder"


@no_fork
def test_a_stop_of_the_undo_says_both(trip, tmp_path, monkeypatch):  # noqa: F811
    """What is to be moved away, and what may be in the folder that was moved away before."""
    said = 0
    for t, _, resume in _stopped(trip, tmp_path, FOLDER, False, "two disks", "there", patch_with=monkeypatch):
        folder, mine = t.a / "up/data", t.a / "up/.k.ctxh-moved"
        if not list(folder.glob(".app.db.ctxh-moved")):
            continue
        folder.rename(t.tmp / "moved")
        mine.write_text(MINE)
        ((_, _, inverse),) = resume().commit_steps()
        told = _run(monkeypatch, "two disks", inverse) or ""
        assert f"{mine} has a name the handover needs" in told, told
        assert f"{folder} is another folder than when the handover was interrupted" in told, told
        said += 1
    assert said


@no_fork
def test_git_a_stop_of_the_undo_says_both(trip, tmp_path, monkeypatch):  # noqa: F811
    said = 0
    for t, _, resume in _stopped(trip, tmp_path, REPO, False, "two disks", "there", patch_with=monkeypatch):
        folder = t.a / "up/data"
        if not list(folder.glob(".app.db.ctxh-moved")):
            continue
        folder.rename(t.tmp / "moved")
        folder.mkdir()
        mine = folder / ".app.db.ctxh-copy"
        mine.write_text(MINE)
        ((_, _, inverse),) = resume().commit_steps()
        told = _run(monkeypatch, "two disks", inverse) or ""
        assert str(mine) in told and "move it away, then try again" in told, told
        assert f"{folder} is another folder than when the handover was interrupted" in told, told
        said += 1
    assert said


@pytest.mark.parametrize("tracked", [False, True])
def test_git_an_undo_that_fails_at_once_says_where_they_are(trip, tmp_path, monkeypatch, tracked):  # noqa: F811
    t = _Kinds(trip, tmp_path, REPO, tracked, HERE, THERE).ready(1)
    mine, put = t.a / "up/data/.app.db.ctxh-moved", exchange.put
    ((_, forward, _),) = t.prepare_back().commit_steps()
    monkeypatch.setattr(exchange, "put", lambda parts: (put(parts), mine.exists() or mine.write_text(MINE))[0])
    told = _outcome(forward) or ""
    assert f"is {mine}: move it away, then try again" in told and mine.read_text() == MINE, told
    assert re.search(r"files? from before (is|are) \S*/old/up/data/app\.db", told), told
    assert "the files as they were before are in the git objects in " in told, told


def _parts(folder: Path, *names: str) -> list[exchange.Part]:
    slots = folder / "slots"
    slots.mkdir(exist_ok=True)
    return [exchange.Part(n.encode(), os.fsencode(folder / n), os.fsencode(slots / n)) for n in names]


@pytest.mark.parametrize("way", ["there", "back"])
@pytest.mark.parametrize("since", ["before the copy", "while it is written"])
@pytest.mark.parametrize("second", [*SECOND[:4], *SECOND[5:7]])
@pytest.mark.parametrize("name", ["app.db", "app.db-wal"])
def test_what_appears_while_a_copy_is_made_stays(tmp_path, monkeypatch, second, since, name, way):
    """On two disks: the file is somebody's, no matter when it got the name. ``back``: another program took the place
    of the next database meanwhile, and the one that had arrived goes to its slot again."""
    parts = _parts(tmp_path, "app.db", "app.db-wal", "b.app.db")
    for p in parts:
        Path(os.fsdecode(p.slot)).write_bytes(p.path * 9)
    mine, write, seen = tmp_path / second.format(name), exchange._write, []
    _other_disk(monkeypatch, "slots")

    def written(src, dst):
        if since == "while it is written" and not seen:
            write(src, dst)
            mine.write_text(MINE)
            seen.append(dst)
        else:
            write(src, dst)

    monkeypatch.setattr(exchange, "_write", written)
    if since == "before the copy":
        mine.write_text(MINE)
    if way == "back":
        monkeypatch.setattr(exchange, "place", _and_then(exchange.place, parts))
    try:
        exchange.put(parts)
    except FileExistsError:
        places = [[Path(os.fsdecode(name)) for name in (p.slot, p.place)] for p in parts]
        there = [{path.read_bytes() for path in both if path.exists()} for both in places]
        assert all(p.path * 9 in found for p, found in zip(parts, there, strict=True)), there
    if mine.name in {os.path.basename(os.fsdecode(dst)) for dst in seen}:
        return  # it was the half copy itself
    assert mine.read_text() == MINE
    assert [n for n in _names(tmp_path) if not n.startswith("slots")] == [mine.name], "only the file of the user"


@pytest.mark.parametrize("second", ["copy", "copy.ctxh-part"])
def test_a_link_does_not_take_the_place_of_one_either(tmp_path, second):
    link, mine = (
        tmp_path / "link",
        tmp_path / (".app.db.ctxh-copy" if second == "copy" else "..app.db.ctxh-copy.ctxh-part"),
    )
    link.symlink_to("somewhere")
    mine.write_text(MINE)
    with pytest.raises(FileExistsError):
        exchange._copy_beside(os.fsencode(link), os.fsencode(tmp_path / "app.db"))
    assert mine.read_text() == MINE and _names(tmp_path) == [mine.name]


LIES = {  # what the step had, what somebody made since: what is left, where it is told of, and what lies there then
    "a copy that arrives": (
        {"slots/.app.db.ctxh-moved": "db", "slots/..app.db.ctxh-moved.ctxh-part": "", ".app.db.ctxh-copy": MINE},
        [".app.db.ctxh-copy"],
        {"slots/app.db": "db", ".app.db.ctxh-copy": MINE},
    ),
    "nothing had begun": (
        {"app.db": "db", ".app.db.ctxh-kept": MINE},
        [".app.db.ctxh-kept"],
        {"app.db": "db", ".app.db.ctxh-kept": MINE},
    ),
    "half a copy of something else": (
        {"app.db": "db", ".app.db.ctxh-part": MINE, "..app.db.ctxh-copy.ctxh-part": "d"},
        [".app.db.ctxh-part"],
        {"app.db": "db", ".app.db.ctxh-part": MINE},
    ),
    "a log that was copied": (
        {"app.db": "db", "app.db-wal": "log", "slots/.app.db-wal.ctxh-part": "l", ".app.db-wal.ctxh-moved": MINE},
        [".app.db-wal.ctxh-moved"],
        {"app.db": "db", "app.db-wal": "log", ".app.db-wal.ctxh-moved": MINE},
    ),
    "it had not left": (
        {"app.db": "db", "slots/.app.db.ctxh-copy": None, ".app.db.ctxh-moved": MINE},
        [".app.db.ctxh-moved"],
        {"app.db": "db", ".app.db.ctxh-moved": MINE},
    ),
    "it had not left, for another disk": (
        {"app.db": "db", ".app.db.ctxh-kept": None, "slots/.app.db.ctxh-part": "", ".app.db.ctxh-moved": MINE},
        [".app.db.ctxh-moved"],
        {"app.db": "db", ".app.db.ctxh-moved": MINE},
    ),
}


@pytest.mark.parametrize("case", LIES)
def test_what_is_known_not_to_be_the_steps_is_told_of(tmp_path, case):
    before, left, after = LIES[case]
    parts = _parts(tmp_path, "app.db", "app.db-wal")
    for name, text in before.items():
        if text is None:
            os.link(tmp_path / "app.db", tmp_path / name)
        else:
            (tmp_path / name).write_text(text)
    assert exchange.tidy(parts, [p.path for p in parts]) == [os.fsencode(tmp_path / name) for name in left]
    files = (path for path in tmp_path.rglob("*") if path.is_file())
    assert {str(path.relative_to(tmp_path)): path.read_text() for path in files} == after


def test_a_database_that_cannot_go_back_to_its_program_stays_in_its_slot(tmp_path, monkeypatch):
    parts, mine = _parts(tmp_path, "app.db"), tmp_path / ".app.db.ctxh-copy"
    (tmp_path / "slots/app.db").write_text("db")
    mine.write_text(MINE)
    _other_disk(monkeypatch, "slots")
    exchange.keep(parts)
    assert mine.read_text() == MINE and not (tmp_path / "app.db").exists()
    assert [(path.name, path.read_text()) for path in (tmp_path / "slots").iterdir()] == [("app.db", "db")]


def _and_then(place, parts):
    """Another program makes the other database when this one has arrived."""

    def call(src, dst):
        place(src, dst)
        if dst == parts[0].place:
            Path(os.fsdecode(parts[2].place)).write_text("another one")

    return call


@no_fork
@CASES
@ON
@pytest.mark.parametrize("then", ["goes on", "is taken back"])
def test_what_somebody_makes_after_a_stop(trip, tmp_path, monkeypatch, kind, tracked, disk, then):  # noqa: F811
    """The record says that the step may have files of these names, and it is not the step's all the same: the undo
    stops and names it, whatever it is; nothing somebody wrote is gone when it says that it is done."""
    _slow(kind, tracked, disk == "one disk", then == "goes on")
    names = [second.format(name) for name in ("app.db", "app.db-wal") for second in SECOND[:-1]]
    for name in names if FULL or kind is FOLDER else [names[0], names[3]]:
        for t, _, resume in _stopped(
            trip, tmp_path / str(names.index(name)), kind, tracked, disk, "there", patch_with=monkeypatch
        ):
            mine = t.a / "up/data" / name
            if os.path.lexists(mine) or not mine.parent.is_dir():
                continue
            mine.write_text(MINE)
            ((_, forward, inverse),) = resume().commit_steps()
            told = _run(monkeypatch, disk, forward if then == "goes on" else inverse)
            left = [
                p for p in t.tmp.rglob("*") if p.is_file() and not p.is_symlink() and p.read_bytes() == MINE.encode()
            ]
            assert left, (name, told)
            assert told or left == [mine], (name, left)


def test_half_a_copy_is_what_the_whole_one_begins_with(tmp_path):
    part, whole = tmp_path / "part", tmp_path / "whole"
    whole.write_bytes(b"0123456789")
    for text, same in ((b"", True), (b"0123", True), (b"0123456789", True), (b"0123x", False), (b"01234567890", False)):
        part.write_bytes(text)
        assert exchange._begins_as(os.fsencode(part), os.fsencode(whole)) is same, text
    assert not exchange._begins_as(os.fsencode(whole), os.fsencode(tmp_path / "gone"))
    link = tmp_path / "link"
    link.symlink_to("0123")
    part.unlink()
    part.symlink_to("0123")
    assert exchange._begins_as(os.fsencode(part), os.fsencode(link))
    assert not exchange._begins_as(os.fsencode(part), os.fsencode(whole))


def test_the_record_is_on_the_disk_before_anything_moves(tmp_path, monkeypatch):
    """A power failure: what was not synced is not there afterwards."""
    synced, fsync, replace = [], os.fsync, os.replace
    monkeypatch.setattr(os, "fsync", lambda fd: (synced.append(os.readlink(f"/proc/self/fd/{fd}")), fsync(fd))[1])
    monkeypatch.setattr(os, "replace", lambda a, b: (synced.append("named"), replace(a, b))[1])
    record = tmp_path / "step/begun"
    (tmp_path / "p").mkdir()
    assert exchange.claim(os.fsencode(record), os.fsencode(tmp_path / "p"), [b"app.db"]) is None
    assert synced == [f"{record}.new", "named", str(record.parent), str(tmp_path)]


def test_how_far_a_name_stands_for_another(tmp_path):
    names = ["app.db", ".app.db.ctxh-moved", "..app.db.ctxh-copy.ctxh-part", ".x", "x.ctxh-moved"]
    assert [filetree._second(tmp_path / name) for name in names] == [0, 12, 22, 0, 0]
