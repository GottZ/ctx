"""The last name of a file never goes because its place is taken: what lies there can be another one, which a program
made after the folder, or the project, was moved or removed (Hermes had been stopped in the middle of a return)."""

import contextlib
import errno
import os
import shutil
from functools import partial

import pytest

from ctx_handover.engine import exchange, filetree, gitapply
from ctx_handover.engine.errors import ConflictError
from ctx_handover.tests.unit.E import test_programs_that_stay
from ctx_handover.tests.unit.E.test_another_kind import DEEP, _Kinds, _put, _stops, no_fork
from ctx_handover.tests.unit.E.test_database_moves import DISKS, FOLDER, REPO, _outcome
from ctx_handover.tests.unit.E.test_programs_that_stay import _dies, _half_way
from ctx_handover.tests.unit.E.test_return_keeps import _resumed, tree_digest, trip  # noqa: F401 (fixture)

pytestmark = pytest.mark.filterwarnings("ignore:.*use of fork:DeprecationWarning")
NEW = "made since"


def _parts(tmp_path, *names):
    for folder in ("place", "slot"):
        (tmp_path / folder).mkdir()
    return [
        exchange.Part(n.encode(), os.fsencode(tmp_path / "place" / n), os.fsencode(tmp_path / "slot" / n))
        for n in names
    ]


@no_fork
@pytest.mark.parametrize("since", ["another folder", "another database", "nothing"])
@pytest.mark.parametrize("way", ["take", "put", "take, put"])
@pytest.mark.parametrize("disk", ["one disk", *DISKS])
def test_a_stop_before_any_move_and_another_database_there(tmp_path, monkeypatch, disk, way, since):
    """What lay in the folder may have gone with it. Then what the slot has is all there is, and the new one stays.
    ``nothing``: the folder comes back as it was, and it is there once, not twice."""
    at = 0
    while True:
        at += 1
        base = tmp_path / f"s{at}"
        base.mkdir()
        parts = _parts(base, "app.db", "app.db-wal")
        place, slot = base / "place", base / "slot"
        for name in ("app.db", "app.db-wal"):
            ((slot if way == "put" else place) / name).write_text(f"{name} as it was")

        def step(parts=parts) -> None:
            for one in way.split(", "):
                getattr(exchange, one)(parts)

        with monkeypatch.context() as patch:
            if not _dies(patch, disk, step, at):
                break
            DISKS.get(disk, lambda patch: None)(patch)
            whole = {p.read_text() for p in base.rglob("*") if p.is_file() and not p.name.endswith("ctxh-part")}
            before = {text for text in whole if text.startswith("app.db as")}
            if since == "another folder":
                shutil.rmtree(place) if at % 2 else place.rename(base / "moved")
                place.mkdir()
                before = {p.read_text() for p in slot.iterdir() if not p.name.endswith("ctxh-part")} & before
            if since != "nothing":
                (place / "app.db").unlink(missing_ok=True)
                (place / "app.db").write_text(NEW)
                before = {p.read_text() for p in base.rglob("*") if not p.is_dir()} & before
            for _ in range(2):
                left = exchange.tidy(parts) or []
        found = [p for folder in (place, slot) for p in folder.iterdir() if p.read_text() == "app.db as it was"]
        assert {p.read_text() for p in found} == before, f"stopped before move {at}"
        assert since == "nothing" or (place / "app.db").read_text() == NEW
        assert all(p.name == "app.db" or os.fsencode(p) in left for p in found), found
        if since == "nothing":
            assert not left and len({p.stat().st_ino for p in found}) == 1, f"stopped before move {at}: {found}"
        assert {os.fsdecode(name) for name in left} == {str(p) for p in base.rglob("place/.*")}
        shutil.rmtree(base)
    assert at > 4


@pytest.mark.parametrize("wrote", ["the new one", "the old one", "nobody"])
def test_a_copy_that_a_program_did_not_go_on_with(tmp_path, wrote):
    """The database had come from another disk. Two names of one file say that it is this one, whatever a program has
    written to it since; one that went on with the file on the other disk has what the copy does not have."""
    ((part),) = _parts(tmp_path, "app.db")
    place, gone = tmp_path / "place/app.db", tmp_path / "slot/.app.db.ctxh-moved"
    for path in (place, gone):
        path.write_text("1")
        os.utime(path, (1, 1))
    os.link(place, tmp_path / "place/.app.db.ctxh-copy")
    if wrote != "nobody":
        (place if wrote == "the new one" else gone).write_text("22")
    assert not exchange.tidy([part])
    slot = tmp_path / "slot/app.db"
    assert [p.name for p in place.parent.iterdir()] == ["app.db"] and slot.exists() == (wrote == "the old one")
    assert place.read_text() == ("22" if wrote == "the new one" else "1") and not gone.exists()


@pytest.mark.parametrize("since", ["a program wrote to it", "another one", "nothing"])
def test_a_database_about_to_leave_for_another_disk(tmp_path, since):
    """It has two names while it is copied. As long as one of them is its place it has not left."""
    ((part),) = _parts(tmp_path, "app.db")
    place, slot = tmp_path / "place/app.db", tmp_path / "slot/app.db"
    place.write_text("1")
    os.link(place, tmp_path / "place/.app.db.ctxh-kept")
    (tmp_path / "slot/.app.db.ctxh-copy").write_text("1")
    (tmp_path / "slot/.app.db.ctxh-part").touch()
    if since == "another one":
        place.unlink()
    if since != "nothing":
        place.write_text(NEW)
    assert not exchange.tidy([part])
    assert [p.name for p in place.parent.iterdir()] == ["app.db"] and slot.exists() == (since == "another one")
    assert place.read_text() == ("1" if since == "nothing" else NEW) and (not slot.exists() or slot.read_text() == "1")
    assert len(list(slot.parent.iterdir())) == slot.exists()


def test_a_take_that_fails_leaves_no_second_name(tmp_path, monkeypatch):
    for disk in ("one disk", "two disks"):
        base = tmp_path / disk
        base.mkdir()
        parts = _parts(base, "app.db", "app.db-wal")
        for name in ("app.db", "app.db-wal"):
            (base / "place" / name).write_text(name)
        rename, link, copy = os.rename, os.link, shutil.copy2

        def full(src, dst, *, rename=rename, **kw) -> None:
            if os.fsencode(src).endswith(b"/app.db"):
                raise OSError(errno.ENOSPC, "no space left")
            rename(src, dst, **kw)

        def other(src, dst, *, link=link, **kw) -> None:
            if os.path.dirname(os.fsencode(src)) != os.path.dirname(os.fsencode(dst)):
                raise OSError(errno.EXDEV, "another disk")
            link(src, dst, **kw)

        def half(src, dst, *, copy=copy, **kw) -> None:
            copy(src, dst, **kw)
            if os.fsencode(src).endswith(b"/app.db"):
                raise OSError(errno.ENOSPC, "no space left")

        with monkeypatch.context() as patch, pytest.raises(OSError, match="no space left"):
            if disk == "one disk":
                patch.setattr(os, "rename", full)
            else:
                patch.setattr(os, "link", other)
                patch.setattr(shutil, "copy2", half)
            exchange.take(parts)
        assert sorted(p.name for p in base.rglob("*") if p.is_file()) == ["app.db", "app.db-wal"], disk
        assert not list((base / "slot").iterdir())


def _stopped(trip, tmp_path, monkeypatch, kind, disk, step):  # noqa: F811
    """A return with a database, stopped before every move of the step, or of its inverse: ``(trip, before, resume, the
    bytes of the database)``."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at = _Kinds(trip, tmp_path, kind, False, DEEP, DEEP), 0
    while True:
        at += 1
        t = way.ready(at)
        was, txn = (t.a / "up/data/app.db").read_bytes(), t.prepare_back()
        assert txn.dests()[0][1] == str(t.a), txn.warnings
        snap, ((_, forward, inverse),) = txn.snapshot(), txn.commit_steps()
        if step == "back":
            forward()
            snap = txn.snapshot()
        with monkeypatch.context() as patch:
            if not _dies(patch, disk, inverse if step == "back" else forward, at):
                break
        yield t, way.before, partial(_resumed, t, snap, txn.staging), was
        shutil.rmtree(t.tmp)
    assert at > 4


@no_fork
@pytest.mark.parametrize("step", ["there", "back"])
@pytest.mark.parametrize("disk", ["one disk", "two disks"])
@pytest.mark.parametrize("what", ["the project", "a folder", "a folder that was removed"])
def test_folder_another_database_where_it_was(trip, tmp_path, monkeypatch, what, disk, step):  # noqa: F811
    """A program makes a new database of that name at the old place. The one from before is in the backup or where the
    folder is now, and it is there again when the folder is."""
    for t, before, resume, old in _stopped(trip, tmp_path, monkeypatch, FOLDER, disk, step):
        was, moved = t.a if what == "the project" else t.a / "up/data", t.tmp / "moved"
        was.rename(moved)
        saved = [p for p in t.tmp.rglob("tree-backup/*/*") if p.is_file() and not p.name.endswith("ctxh-part")]
        if what == "a folder that was removed":
            shutil.rmtree(moved)
            saved = [p for p in saved if p.read_bytes() == old]
        _put(t.a, {"up/data/app.db": "db"})
        made = (t.a / "up/data/app.db").read_bytes()
        for _ in range(2):
            with monkeypatch.context() as patch:
                DISKS.get(disk, lambda patch: None)(patch)
                ((_, _, inverse),) = resume().commit_steps()
                told = _outcome(inverse) or ""
            assert (t.a / "up/data/app.db").read_bytes() == made
            if what == "the project":
                assert not (t.a / "w.txt").exists() and (not saved or "another folder" in told), told
        if what == "a folder that was removed":
            lies = [p for p in t.tmp.rglob("tree-backup/*/*") if p.is_file() and p.read_bytes() == old]
            assert bool(lies) == bool(saved) and all(str(p) in told for p in lies), told
            continue
        shutil.rmtree(was)
        moved.rename(was)
        with monkeypatch.context() as patch:
            DISKS.get(disk, lambda patch: None)(patch)
            assert _outcome(inverse) is None
        assert tree_digest(t.a) == before


@no_fork
def test_folder_a_project_that_was_copied_back_is_the_same(trip, tmp_path, monkeypatch):  # noqa: F811
    for t, before, resume in _stops(trip, tmp_path, monkeypatch, {"k": "k\n"}, {"k": "there\n", "new": "new\n"}):
        t.a.rename(t.tmp / "moved")
        shutil.copytree(t.tmp / "moved", t.a, symlinks=True)
        ((_, _, inverse),) = resume().commit_steps()
        told = _outcome(inverse) or ""
        assert "another folder" not in told and (tree_digest(t.a) == before or "from before" in told), told


def test_folder_whose_files_somebody_removed_is_the_same(trip, tmp_path):  # noqa: F811
    t = _Kinds(trip, tmp_path, FOLDER, False, {"k": "k\n"}, {"k": "there\n"}).ready(1)
    before = tree_digest(t.a)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    for name in ("k", "w.txt"):
        (t.a / name).unlink()
    assert _outcome(inverse) is None and tree_digest(t.a) == before


def test_what_belongs_to_nothing_is_named(tmp_path):
    """It had arrived from another disk, and somebody has put another one in its place: nobody can say of which slot
    it was, so nothing goes on, and the message says where it is."""
    final, slot = tmp_path / "app.db", tmp_path / "backup/b0000001"
    state, left = _half_way(final, slot), tmp_path / ".app.db.ctxh-copy"
    (slot.parent / ".b0000001.ctxh-moved").unlink()
    final.write_text(NEW)
    for step in (filetree.commit, filetree.rollback, filetree.discard):
        with pytest.raises(ConflictError, match="move it away, then try again") as told:
            step(state)
        assert str(left) in str(told.value) and told.value.details["needs_attention"]
        assert final.read_text() == NEW and left.read_text() == "here"
    final.unlink()  # nothing else is left to do
    left.rename(slot.parent / ".b0000001.ctxh-moved")
    slot.write_text("other")
    with pytest.raises(ConflictError, match="move it away, then try again"):
        filetree.commit(state)
    (slot.parent / ".b0000001.ctxh-moved").rename(left)
    final.write_text(NEW)
    where = tmp_path / "step"
    (where / "old").mkdir(parents=True)
    (where / "old/.app.db.ctxh-part").touch()
    with pytest.raises(ConflictError, match="another version of") as told:
        gitapply._tidy(tmp_path, where)
    assert str(left) in str(told.value) and left.read_text() == "here"


def test_git_a_database_half_way_to_a_folder_that_is_a_link(tmp_path):
    """It is new here, so nothing else tells that its folder has gone."""
    where, repo = tmp_path / "step", tmp_path / "repo"
    for folder in (where / "new/up", repo, tmp_path / "elsewhere"):
        folder.mkdir(parents=True)
    (where / "new/up/.app.db.ctxh-moved").write_text("1")
    (tmp_path / "elsewhere/.app.db.ctxh-copy").write_text("1")
    (repo / "up").symlink_to(tmp_path / "elsewhere")
    before = tree_digest(tmp_path)
    with pytest.raises(ConflictError, match=r"up in .* has the place of the folder up/app.db was in"):
        gitapply._tidy(repo, where)
    assert tree_digest(tmp_path) == before


@pytest.mark.parametrize("folder", ["slot", "place"])
def test_a_slot_that_has_another_file_keeps_it(tmp_path, folder):
    ((part),) = _parts(tmp_path, "app.db")
    for name, text in (("place/app.db", NEW), ("slot/app.db", "other"), (f"{folder}/.app.db.ctxh-moved", "it")):
        (tmp_path / name).write_text(text)
    if folder == "place":
        (tmp_path / "slot/.app.db.ctxh-part").touch()
    assert [os.path.basename(name) for name in exchange.tidy([part])] == [b".app.db.ctxh-moved"]
    assert (tmp_path / "slot/app.db").read_text() == "other" and (tmp_path / "place/app.db").read_text() == NEW


def _placed_once(place, src: bytes, dst: bytes) -> None:
    if dst.endswith(b"/repo/b.app.db"):
        raise FileExistsError(errno.EEXIST, "a file appeared", os.fsdecode(dst))
    place(src, dst)


@no_fork
@pytest.mark.parametrize("way", ["take", "put", "put, and back"])
def test_git_finds_every_name_in_the_work_tree(tmp_path, monkeypatch, way):
    """It looks for them by what lies in the folder of the step: no move leaves one here and nothing there."""
    at = 0
    while True:
        at += 1
        repo, where = tmp_path / f"r{at}/repo", tmp_path / f"r{at}/ctxh-step-1"
        for folder in (repo, where / "old"):
            folder.mkdir(parents=True)
        ((repo if way == "take" else where / "old") / "app.db").write_text("1")
        parts = [exchange.Part(b"app.db", os.fsencode(repo / "app.db"), os.fsencode(where / "old/app.db"))]

        def step(parts=parts) -> None:
            with contextlib.suppress(FileExistsError):
                exchange.take(parts) if way == "take" else exchange.put(parts)

        with monkeypatch.context() as patch:
            if way == "put, and back":  # with another database of the set, whose place is taken
                (where / "old/b.app.db").write_text("2")
                parts.append(
                    exchange.Part(b"b.app.db", os.fsencode(repo / "b.app.db"), os.fsencode(where / "old/b.app.db"))
                )
                patch.setattr(exchange, "place", partial(_placed_once, exchange.place))
            if not _dies(patch, "two disks", step, at):
                break
            (where / "old/b.app.db").unlink(missing_ok=True)
        gitapply._tidy(repo, where)
        assert [p.name for p in tmp_path.glob(f"r{at}/**/*app.db*")] == ["app.db"], f"stopped before move {at}"
    assert at > 4


def test_folder_a_snapshot_without_the_folder(trip, tmp_path):  # noqa: F811
    """0.1.16 did not note which folder it was: nobody can say, and the files go where they were."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {"k": "k\n"}, {"k": "there\n"}).ready(1)
    txn = t.prepare_back()
    state = filetree.state_to_dict(txn.items[0].state)
    assert state.pop("folder") == t.a.stat().st_ino and filetree.state_from_dict(state).folder == 0


@no_fork
@pytest.mark.parametrize("disk", ["one disk", "two disks"])
def test_folder_the_log_does_not_go_to_another_database(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    """The version of the other machine had arrived, and the second names of its log were there still."""
    named = 0
    for t, _, resume, _ in _stopped(trip, tmp_path, monkeypatch, FOLDER, disk, "there"):
        db = t.a / "up/data/app.db"
        waits = [p for p in db.parent.glob(".app.db-wal.ctxh-0*") if p.exists()]
        arrived = db.exists() and not list(db.parent.glob(".app.db.ctxh-0*"))
        if waits and arrived:
            named += 1
            log = waits[0].read_bytes()
            db.rename(db.with_name("kept"))
            db.write_text(NEW)
            ((_, forward, _),) = resume().commit_steps()
            assert "changed" in (_outcome(forward) or "") and db.read_text() == NEW
            assert any(p.read_bytes() == log for p in db.parent.iterdir())
    assert named


@no_fork
@pytest.mark.parametrize("then", ["goes on", "is taken back"])
def test_git_nothing_is_finished_behind_a_link(trip, tmp_path, monkeypatch, then):  # noqa: F811
    """The folder was moved, with the database half way out of it, and a link to it has its place."""
    named = 0
    for t, before, resume, _ in _stopped(trip, tmp_path, monkeypatch, REPO, "one disk", "there"):
        moved = t.tmp / "moved"
        half = list((t.a / "up/data").glob(".*.ctxh-*"))
        (t.a / "up/data").rename(moved)
        (t.a / "up/data").symlink_to(moved)
        lies = tree_digest(moved)
        ((_, forward, inverse),) = resume().commit_steps()
        for step in (forward if then == "goes on" else inverse, inverse) if half else ():
            told = _outcome(step) or ""
            assert "move it away" in told and "up/data" in told, told
            assert tree_digest(moved) == lies
            named += 1
        (t.a / "up/data").unlink()
        moved.rename(t.a / "up/data")
        if half:
            assert _outcome(inverse) is None and tree_digest(t.a) == before
    assert named


@pytest.mark.parametrize("then", ["goes on", "is taken back"])
def test_git_the_project_was_moved(trip, tmp_path, then):  # noqa: F811
    t = _Kinds(trip, tmp_path, REPO, False, DEEP, DEEP).ready(1)
    txn = t.prepare_back()
    snap, ((_, forward, _),) = txn.snapshot(), txn.commit_steps()
    before = tree_digest(t.a)
    forward()
    t.a.rename(t.tmp / "moved")
    ((_, forward, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    for step in (forward if then == "goes on" else inverse, inverse):
        told = _outcome(step) or ""
        assert f"{t.a} is gone (if it was moved" in told and not t.a.exists(), told
    (t.tmp / "moved").rename(t.a)
    assert _outcome(inverse) is None and tree_digest(t.a) == before
