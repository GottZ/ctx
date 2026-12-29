"""An undo that cannot go on says which file or folder it is and what to do, and one that can go on drops nothing that
somebody has changed: what it has taken from its place is read once more before it counts as what came."""

import errno
import os
import shutil
from pathlib import Path

import pytest

from ctx_handover.engine import companions, exchange, filetree, materialize, newfolder
from ctx_handover.engine.errors import ConflictError, HandoverError, NotFound
from ctx_handover.engine.ignore import IgnoreMatcher
from ctx_handover.engine.model import ItemKind
from ctx_handover.tests.fakes.git_fake import RecordingJournal
from ctx_handover.tests.unit.E import test_programs_that_stay
from ctx_handover.tests.unit.E.test_another_kind import _Kinds, no_fork
from ctx_handover.tests.unit.E.test_copies_of_the_step import DB, LOG, NONE, TWO, _again
from ctx_handover.tests.unit.E.test_database_moves import DISKS, FOLDER
from ctx_handover.tests.unit.E.test_materialize import _decision, _item
from ctx_handover.tests.unit.E.test_names_of_the_step import _run
from ctx_handover.tests.unit.E.test_programs_that_stay import _dies
from ctx_handover.tests.unit.E.test_return_keeps import _resumed, trip  # noqa: F401 (fixture)
from ctx_handover.tests.unit.E.test_what_a_file_holds import (
    NEW,
    NEW_LOG,
    ONE,
    _asks_for,
    _back,
    _came,
    _files,
    _other,
    _shut,
    _write,
)

pytestmark = pytest.mark.filterwarnings("ignore:.*use of fork:DeprecationWarning")


def _state(txn) -> dict:
    (state,) = [item["state"] for item in txn.snapshot()["items"]]
    return state


# -- a log from here that goes along ------------------------------------------------------------------------------


@no_fork
@pytest.mark.parametrize("then", ["made readable", "moved away"])
@pytest.mark.parametrize("stopped", ["on the way", "taking it back"])
def test_a_log_that_waits_in_the_project_and_cannot_be_read(trip, tmp_path, monkeypatch, stopped, then):  # noqa: F811
    """It was the same on both sides and goes along with its database. The step stopped while the log waited beside its
    place, under a name of the step, and the backups are on another disk: it would have to be copied. Everything else
    goes back, the message names the log and what to do, and the undo ends when that is done."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at, ended, found = (
        _Kinds(trip, tmp_path, FOLDER, False, {"d/f": "here\n", DB: "db, log"}, {"d/f": "there\n"}),
        0,
        False,
        0,
    )
    while not ended:
        at += 1
        t = way.ready(at)
        db, log = t.a / DB, t.a / LOG
        _other(t.b / DB)
        was = log.read_bytes()
        txn = t.prepare_back()
        ((_, forward, inverse),) = txn.commit_steps()
        if stopped == "taking it back":
            assert _run(monkeypatch, TWO, forward) is None
        with monkeypatch.context() as patch:
            ended = not _dies(patch, TWO, forward if stopped == "on the way" else inverse, at)
        ((final, waits, _),) = _state(txn)["held"]
        names = [log, Path(waits)]
        assert Path(final) == log
        if Path(waits).exists():
            told, _ = _back(monkeypatch, TWO, t, txn, *names)
            if told is None:
                assert _files(t) == way.before, at
                shutil.rmtree(t.tmp)
                continue
            found += 1
            for _ in range(2):  # and it does not matter how often
                path = Path(_asks_for(monkeypatch, TWO, t, txn, *names))
                told, _ = _back(monkeypatch, TWO, t, txn, *names)
                assert path in names and path.read_bytes() == was, (at, told)
                assert told.startswith(f"{path} cannot be read (make it readable, then try again), and the file"), told
                assert (t.a / "d/f").read_text() == "here\n" and db.exists(), (at, told)
            if then == "made readable":
                assert _back(monkeypatch, TWO, t, txn) == (None, "") and _files(t) == way.before, at
            else:
                for n in range(2):
                    os.rename(path, t.tmp / f"moved{n}")
                    rest = [name for name in names if name.exists()]
                    if (told := _back(monkeypatch, TWO, t, txn, *rest)[0]) is None:
                        break
                    path = Path(_asks_for(monkeypatch, TWO, t, txn, *rest))
                    assert path in rest, (at, told)
                assert told is None and (t.tmp / "moved0").read_bytes() == was, (at, told)
                left = {name: what for name, what in way.before.items() if name != LOG.encode()}
                assert {name: _files(t).get(name) for name in left} == left, at
        shutil.rmtree(t.tmp)
    assert found


@pytest.mark.parametrize("name", ["d/f", DB, LOG, "d/y.db"])
def test_a_backup_that_cannot_be_read_is_named(trip, tmp_path, monkeypatch, name):  # noqa: F811
    """On another disk, where it has another name while it is copied. The file from before stays there."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, TWO)
    slot = Path(dict(_state(txn)["backups"])[str(t.a / name)])
    leaves, data = Path(os.fsdecode(exchange._near(os.fsencode(slot)))), slot.read_bytes()
    for _ in range(2):
        told, _ = _back(monkeypatch, TWO, t, txn, slot, leaves)
        assert told is not None and slot.read_bytes() == data, told
        assert told.startswith(f"{slot} cannot be read (make it readable, then try again), and the file"), told
        assert _asks_for(monkeypatch, TWO, t, txn, slot, leaves) == str(slot)[:300]
    assert _back(monkeypatch, TWO, t, txn) == (None, "") and _files(t) == before


@pytest.mark.parametrize("error", [errno.EPERM, errno.EACCES])
def test_another_error_while_a_log_that_waits_is_moved_is_still_one(trip, tmp_path, monkeypatch, error):  # noqa: F811
    """It can be read, so to make it readable would not help. When the system says that a permission was missing, that
    can have changed since: the message says so, and names the file."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db, log"}, {}).ready(1)
    _other(t.b / DB)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    move, waits = filetree._move, Path(_state(txn)["held"][0][1])

    def refused(src, dst, *args):
        if src == waits:
            raise PermissionError(error, os.strerror(error), str(dst))
        return move(src, dst, *args)

    assert _run(monkeypatch, TWO, forward) is None
    os.rename(t.a / LOG, waits)  # as a step that stopped leaves it
    (t.a / DB).write_bytes(b"something of mine")
    monkeypatch.setattr(filetree, "_move", refused)
    if error == errno.EPERM:
        with pytest.raises(PermissionError):
            _back(monkeypatch, TWO, t, txn)
    else:
        told, _ = _back(monkeypatch, TWO, t, txn)
        assert (
            told is not None and " could not be read or changed (Permission denied), and by now nothing shows" in told
        )
    monkeypatch.setattr(filetree, "_move", move)
    told, _ = _back(monkeypatch, TWO, t, txn)
    assert told is not None and told.startswith(f"{t.a / DB} was changed"), told


# -- a change while the undo is at work ---------------------------------------------------------------------------


def _changes(patch, path: Path, how: str) -> list[bytes]:
    """Somebody changes ``path`` when the undo has read it and before it takes it away: the size and the time are the
    same after that. Returns what is in it then."""
    take, mine = exchange.take, []

    def late(parts):
        if any(p.place == os.fsencode(path) for p in parts) and path.exists() and not mine:
            data = path.read_bytes()
            data = data[:-1] + bytes([data[-1] ^ 1])
            if how == "written to":
                _write(path, data, path.stat())
            else:
                _other(path)
            mine.append(path.read_bytes())
            assert mine == [data]
        return take(parts)

    patch.setattr(exchange, "take", late)
    return mine


@pytest.mark.parametrize("how", ["written to", "made anew"])
@pytest.mark.parametrize("name", ["d/f", "d/new.txt", DB, LOG, NEW, NEW_LOG, "d/y.db"])
@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_a_change_between_the_look_and_the_move_is_kept(trip, tmp_path, monkeypatch, disk, name, how):  # noqa: F811
    """With the size and the time of the file. What lay here before is back, and the message names the changed one where
    it lies, at every try, until it is out of the way."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, disk)
    with monkeypatch.context() as patch:
        mine = _changes(patch, t.a / name, how)
        told, _ = _back(patch, disk, t, txn)
    for _ in range(2):
        assert mine and told is not None and _files(t) == before, told
        named = _written(told)
        assert mine[0] in {path.read_bytes() for path in named}, told
        told, _ = _back(monkeypatch, disk, t, txn)
    for n, path in enumerate(named):
        os.rename(path, t.tmp / f"moved{n}")
    assert _back(monkeypatch, disk, t, txn) == (None, "") and _files(t) == before


def _written(told: str) -> list[Path]:
    """With the rest of its database."""
    some = told.split("what a program wrote to the version that had arrived is in ")[1].split(" (move ")[0]
    return [Path(name) for name in some.split(", ")]


@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_the_place_of_a_database_is_not_empty_while_the_undo_reads(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    """A program that finds none there makes one."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, disk)
    db, looks, read = t.a / DB, [], filetree.sha256_file

    def look(path):
        looks.append(db.exists())
        return read(path)

    monkeypatch.setattr(filetree, "sha256_file", look)
    assert _run(monkeypatch, disk, _resumed(t, txn.snapshot(), txn.staging).commit_steps()[0][2]) is None
    assert _files(t) == before and len(looks) >= 2 * len(_state(txn)["staged"]) and all(looks)


@pytest.mark.parametrize("name", ["d/f", "d/new.txt"])
def test_a_change_is_named_when_another_file_has_its_place(trip, tmp_path, monkeypatch, name):  # noqa: F811
    """While it was away somebody else has made one there. Both stay."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, ONE)
    path = t.a / name
    with monkeypatch.context() as patch:
        mine = _changes(patch, path, "written to")
        take = exchange.take

        def taken(parts):
            busy = take(parts)
            if any(p.place == os.fsencode(path) for p in parts):
                path.write_text("of another program\n")
            return busy

        patch.setattr(exchange, "take", taken)
        told, _ = _back(patch, ONE, t, txn)
    assert told is not None and path.read_text() == "of another program\n", told
    (staged,) = _written(told)
    assert staged.read_bytes() == mine[0] and (f"(move that and {path} away" in told) == (name == "d/f"), told
    for n, one in enumerate((path, staged)):
        os.rename(one, t.tmp / f"moved{n}")
    assert _back(monkeypatch, ONE, t, txn) == (None, "") and _files(t) == before


@no_fork
@pytest.mark.parametrize("name", ["d/f", "d/new.txt", DB])
def test_a_change_before_a_try_that_died_is_named_by_the_next(trip, tmp_path, monkeypatch, name):  # noqa: F811
    """The try had taken the changed file from its place and died before it could look at it again. It lies under its
    staged name then, with the size and the time of what came, and does not go with the staged files."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    at, ended, found = 0, False, 0
    while not ended:
        at += 1
        t, txn, before = _came(trip, tmp_path / f"w{at}", monkeypatch, ONE)
        path = t.a / name
        data = path.read_bytes()
        mine = data[:-1] + bytes([data[-1] ^ 1])
        staged = next(Path(temp) for temp, final in _state(txn)["staged"] if Path(final) == path)
        with monkeypatch.context() as patch:
            _changes(patch, path, "written to")
            ended = not _dies(patch, ONE, _resumed(t, txn.snapshot(), txn.staging).commit_steps()[0][2], at)
        if staged.exists() and not path.exists() and staged.read_bytes() == mine:
            found += 1
            told, _ = _back(monkeypatch, ONE, t, txn)
            assert told is not None and "a program wrote to the version that had arrived is in " in told, (at, told)
            named = _written(told)
            assert named[0] == staged and staged.read_bytes() == mine, (at, told)
            for n, one in enumerate(named):  # with its log
                os.rename(one, t.tmp / f"moved{n}")
            assert _back(monkeypatch, ONE, t, txn) == (None, "") and _files(t) == before, at
        shutil.rmtree(t.tmp)
    assert found


@pytest.mark.parametrize("then", ["made readable", "moved away"])
@pytest.mark.parametrize("name", ["d/f", DB])
def test_what_was_taken_away_and_cannot_be_read_is_never_dropped(trip, tmp_path, monkeypatch, name, then):  # noqa: F811
    """Somebody took the permissions away in that moment. Nothing shows that he has not changed the file too, however
    often the undo asks."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, ONE)
    staged = next(Path(temp) for temp, final in _state(txn)["staged"] if Path(final) == t.a / name)
    data = (t.a / name).read_bytes()
    for _ in range(3):
        told, _ = _back(monkeypatch, ONE, t, txn, staged)
        assert told is not None and told.startswith(f"{staged} cannot be read, so nothing shows that it is still"), told
        assert "(make it readable or move it away, then try again)" in told and "wrote to" not in told, told
        assert (", and so does " in told) == (name == DB) and staged.read_bytes() == data, told
        assert _files(t) == before
    if then == "moved away":
        os.rename(staged, t.tmp / "moved")
    assert _back(monkeypatch, ONE, t, txn) == (None, "") and _files(t) == before and not staged.exists()


def test_a_changed_file_and_one_that_cannot_be_read_are_both_named(trip, tmp_path, monkeypatch):  # noqa: F811
    """In one message: who moves the first away knows of the other one."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, ONE)
    staged = {os.path.relpath(final, t.a): Path(temp) for temp, final in _state(txn)["staged"]}
    with monkeypatch.context() as patch:
        mine = _changes(patch, t.a / "d/f", "written to")
        told, _ = _back(patch, ONE, t, txn, staged["d/new.txt"])
    assert told is not None and _written(told) == [staged["d/f"]] and staged["d/f"].read_bytes() == mine[0], told
    assert f"{staged['d/new.txt']} cannot be read, so nothing shows that it is still what came with the" in told, told
    os.rename(staged["d/f"], t.tmp / "moved")
    assert _back(monkeypatch, ONE, t, txn) == (None, "") and _files(t) == before


# -- a file that cannot be read, and no backup --------------------------------------------------------------------


@pytest.mark.parametrize("name", ["d/f", DB])
def test_the_warning_says_that_the_file_from_before_is_gone(trip, tmp_path, monkeypatch, name):  # noqa: F811
    """What came cannot be read, and somebody has deleted the backup. The undo ends."""
    t, txn, _ = _came(trip, tmp_path, monkeypatch, ONE)
    path, slots = t.a / name, dict(_state(txn)["backups"])
    for one in (name, name + "-wal"):
        if str(t.a / one) in slots:
            os.unlink(slots[str(t.a / one)])
    told, warned = _back(monkeypatch, ONE, t, txn, path)
    assert told is None and path.exists(), told
    assert f"{path} cannot be read" in warned, warned
    assert f"(delete it if you do not want it); the backup of what {path} was before is gone" in warned, warned


def test_the_message_says_that_the_file_from_before_is_gone(trip, tmp_path, monkeypatch):  # noqa: F811
    """Only the database has no backup any more: its log has one, so the undo stops, and says of both what it is."""
    t, txn, _ = _came(trip, tmp_path, monkeypatch, ONE)
    db, slots = t.a / DB, dict(_state(txn)["backups"])
    os.unlink(slots[str(db)])
    told, _ = _back(monkeypatch, ONE, t, txn, db)
    assert told is not None and told.startswith(f"{db} cannot be read, so nothing shows that it is still"), told
    assert f"try again); the backup of what {db} was before is gone, and the file from before is" in told, told
    assert str(slots[str(t.a / LOG)]) in told, told


def test_the_message_says_so_of_a_file_that_does_not_stop_the_undo(trip, tmp_path, monkeypatch):  # noqa: F811
    t, txn, _ = _came(trip, tmp_path, monkeypatch, ONE)
    path, other = t.a / "d/f", t.a / DB
    os.unlink(dict(_state(txn)["backups"])[str(path)])
    other.write_bytes(b"something of mine")
    told, _ = _back(monkeypatch, ONE, t, txn, path)
    assert told is not None and told.startswith(f"{other} was changed after the handover had put it there"), told
    assert f"(delete it if you do not want it); the backup of what {path} was before is gone" in told, told


@pytest.mark.parametrize("name", [DB, "d/new.txt"])
def test_nothing_is_said_of_a_backup_that_is_there(trip, tmp_path, monkeypatch, name):  # noqa: F811
    """Or of one that never was."""
    t, txn, _ = _came(trip, tmp_path, monkeypatch, ONE)
    told, warned = _back(monkeypatch, ONE, t, txn, t.a / name)
    assert (told is None) == (name != DB) and f"{t.a / name} cannot be read" in f"{told}{warned}", told
    assert " is gone" not in f"{told}{warned}" and " are gone" not in f"{told}{warned}", (told, warned)


def test_more_than_one_without_a_backup():
    one, two, new = (Path(name) for name in ("/p/a", "/p/b", "/p/c"))
    told = filetree._cannot_read({one, two, new}, bare={one, two})
    assert told.startswith("/p/a, /p/b, /p/c cannot be read, so nothing shows that they are still what came"), told
    assert told.endswith("them); the backups of what /p/a, /p/b were before are gone"), told


# -- a folder the plugin may not enter ----------------------------------------------------------------------------


def _closed(patch, folder: Path, *, listed: bool = False) -> None:
    """Nothing in ``folder`` can be reached, by root neither. ``listed``: what is in it can still be asked."""

    def asks(real):
        def look(path=".", *args, **kwargs):
            if not isinstance(path, int) and folder in Path(os.fsdecode(path)).parents:
                raise PermissionError(13, "Permission denied", os.fsdecode(path))
            return real(path, *args, **kwargs)

        return look

    def access(path, mode, *args, _real=os.access, **kwargs):
        return not mode if Path(os.fsdecode(path)) == folder else _real(path, mode, *args, **kwargs)

    def names(path=".", _real=os.listdir):
        if folder in (Path(os.fsdecode(path)), *Path(os.fsdecode(path)).parents):
            raise PermissionError(13, "Permission denied", os.fsdecode(path))
        return _real(path)

    for name in ("lstat", "stat", "rename", "replace", "link", "unlink", "mkdir"):
        patch.setattr(os, name, asks(getattr(os, name)))
    patch.setattr(os, "access", access)
    if not listed:
        patch.setattr(os, "listdir", names)


@pytest.mark.parametrize(
    "name", ["d", "the project", "above the project", "the backups", "the staging folder", "above it"]
)
@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_a_folder_the_plugin_may_not_enter_is_named(trip, tmp_path, monkeypatch, disk, name):  # noqa: F811
    t, txn, before = _came(trip, tmp_path, monkeypatch, disk)
    folder, came, now = t.a / name, _files(t), _resumed(t, txn.snapshot(), txn.staging)
    folder = {
        "the project": t.a,
        "above the project": t.a.parent,
        "the backups": txn.staging / "tree-backup",
        "the staging folder": txn.staging,
        "above it": txn.staging.parent,
    }.get(name, folder)
    ((_, _, inverse),) = now.commit_steps()
    text = f"the handover cannot read or change what is in {folder} (Hermes has to be able to read, write and enter"
    for _ in range(2):
        with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
            _closed(patch, folder)
            inverse()
        assert err.value.message.startswith(text) and "correct its permissions, then try again)" in err.value.message
        assert err.value.details["path"] == str(folder) and err.value.details["needs_attention"] is True
        assert _files(t) == came
    assert _back(monkeypatch, disk, t, txn) == (None, "") and _files(t) == before


def _at_the_end(patch, late) -> None:
    """The files from before are back, and what the step had made for itself is about to go: ``late`` comes first."""
    discard = filetree.discard

    def drop(state):
        late()
        return discard(state)

    patch.setattr(filetree, "discard", drop)


@pytest.mark.parametrize("name", ["d", "the project", "the backups"])
@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_a_folder_that_is_closed_when_all_is_back_is_named(trip, tmp_path, monkeypatch, disk, name):  # noqa: F811
    """At the last moment: only the names the handover had made for itself are still to go."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, disk)
    folder = {"the project": t.a, "the backups": txn.staging / "tree-backup"}.get(name, t.a / name)
    if name == "the backups":
        folder = max(path for path in folder.rglob("*") if path.is_dir())
    for _ in range(2):
        ((_, _, inverse),) = _resumed(t, txn.snapshot(), txn.staging).commit_steps()
        with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
            DISKS.get(disk, lambda patch: None)(patch)
            _at_the_end(patch, lambda patch=patch: _closed(patch, folder))
            inverse()
        told = err.value.message
        assert _files(t) == before and err.value.details["needs_attention"] is True
        assert told.startswith(f"the handover cannot read or change what is in {folder} (Hermes has to be able"), told
        assert told.endswith("correct its permissions, then try again)"), told
    assert _back(monkeypatch, disk, t, txn) == (None, "") and _files(t) == before
    assert not [path for path in t.a.rglob("*") if ".ctxh-" in path.name]


@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_a_backup_that_cannot_be_got_at_any_more_does_not_count_as_none(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    """What came has left its place by then. The undo does not say that all is as before."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, disk)
    (folder,) = {Path(slot).parent for _, slot in _state(txn)["backups"]}
    ((_, _, inverse),) = _resumed(t, txn.snapshot(), txn.staging).commit_steps()
    put = exchange.put
    with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
        DISKS.get(disk, lambda patch: None)(patch)
        patch.setattr(exchange, "put", lambda parts: (_closed(patch, folder, listed=True), put(parts))[1])
        inverse()
    assert err.value.details["path"] == str(folder) and err.value.details["needs_attention"] is True
    assert ", and the files from before are " in err.value.message and _files(t) != before
    assert _back(monkeypatch, disk, t, txn) == (None, "") and _files(t) == before


def test_nothing_lies_there_is_only_said_where_the_plugin_can_look(tmp_path, monkeypatch):
    """``_kept_out`` names the folder then."""
    (tmp_path / "d").mkdir()
    with monkeypatch.context() as patch, pytest.raises(PermissionError):
        _closed(patch, tmp_path / "d")
        filetree._what_stays(tmp_path / "d/f", arrived=False)
    assert filetree._what_stays(tmp_path / "d/f", arrived=False) == f"nothing lies at {tmp_path / 'd/f'}"


def test_what_was_made_anew_is_named_with_the_folder_that_is_closed(trip, tmp_path, monkeypatch):  # noqa: F811
    """The next try finds that folder there, and has nothing to say of it."""
    t, txn, _ = _came(trip, tmp_path, monkeypatch, ONE)
    os.rename(t.a / "d", t.tmp / "elsewhere")
    with monkeypatch.context() as patch:
        _at_the_end(patch, lambda: _closed(patch, t.a))
        told, _ = _back(patch, ONE, t, txn)
    assert told is not None and told.startswith(f"the handover cannot read or change what is in {t.a} ("), told
    assert f"; made anew for the files from before, because it was gone: {t.a / 'd'} (" in told, told
    assert _back(monkeypatch, ONE, t, txn)[0] is None


@pytest.mark.parametrize("names", [["d/f"], ["d/f", "d/new.txt"], ["d/f", "a copy"]])
def test_what_the_handover_made_for_itself_and_cannot_delete_is_named(trip, tmp_path, monkeypatch, names):  # noqa: F811
    """Its folder may be read and not changed. Everything is as before, so nothing has to stop. ``a copy``: somebody
    has put one of a new file in its place, and that is named too."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, ONE)
    also, new = "", t.a / "d/new.txt"
    if "a copy" in names:
        shutil.copy2(new, t.tmp / "copy")
        os.replace(t.tmp / "copy", new)
        before = before | {b"d/new.txt": _files(t)[b"d/new.txt"]}
        also = f"{new} holds what came with the return, but nothing shows that the handover put it there: it stays "
        also += "(delete it if you do not want it)"
    stay = sorted(temp for temp, final in _state(txn)["staged"] if os.path.relpath(final, t.a) in names)
    unlink = os.unlink

    def refuses(path, *args, **kwargs):
        if os.fsdecode(path) in stay:
            raise PermissionError(13, "Permission denied", os.fsdecode(path))
        return unlink(path, *args, **kwargs)

    with monkeypatch.context() as patch:
        _at_the_end(patch, lambda: patch.setattr(os, "unlink", refuses))
        stopped, warned = _back(patch, ONE, t, txn)
    what, it = ("a copy", "it") if len(stay) == 1 else ("copies", "them")
    told = f"{', '.join(stay)} could not be deleted: {what} the handover had made for itself (delete {it})"
    assert stopped is None and warned == "; ".join(filter(None, [also, told])) and all(map(os.path.exists, stay))
    assert _files(t) == before
    assert _back(monkeypatch, ONE, t, txn) == (None, "") and not any(map(os.path.exists, stay))


def test_a_return_that_has_not_begun_needs_nobody_when_a_folder_is_closed(trip, tmp_path, monkeypatch):  # noqa: F811
    """The project is not gone. Nothing was moved yet, so there is nothing to look after."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {"d/f": "here\n"}, {"d/f": "there\n"}).ready(1)
    before = _files(t)
    ((_, forward, _),) = t.prepare_back().commit_steps()
    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        _closed(patch, t.a.parent)
        forward()
    assert err.value.details["path"] == str(t.a.parent) and "needs_attention" not in err.value.details
    assert " is gone" not in err.value.message and _files(t) == before


@pytest.mark.parametrize("mode", ["not entered", "not entered any more", "not changed"])
def test_a_new_folder_whose_parent_is_closed_is_named(monkeypatch, handover_root, mode):
    """The handover put the whole project there, and cannot take it back."""
    dest, partial = handover_root / "new", handover_root / ".ctxh-partial"
    dest.mkdir()
    state = filetree.TreeApplyState(
        dest=dest,
        mode=filetree.DestMode.FRESH,
        partial=partial,
        staged=(),
        backups=(),
        removed=(),
        laid=newfolder.lay(dest),
    )
    with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
        if mode == "not entered":
            _closed(patch, dest.parent)
        elif mode == "not entered any more":  # the plugin has just seen that the name it had is free
            look = companions.stamp
            patch.setattr(companions, "stamp", lambda path: (look(path), _closed(patch, dest.parent))[0])
        else:
            refused = PermissionError(13, "Permission denied", str(dest), None, str(partial))
            patch.setattr(os, "rename", lambda *_: (_ for _ in ()).throw(refused))
            patch.setattr(os, "access", lambda path, asked: not (Path(path) == dest.parent and asked & os.W_OK))
        filetree.rollback(state)
    assert err.value.details["path"] == str(dest.parent) and err.value.details["needs_attention"] is True
    filetree.rollback(state)
    assert partial.is_dir() and not dest.exists()


@pytest.mark.parametrize("there", ["nothing", "a link to it"])
def test_a_new_folder_somebody_has_moved_away_stays_there(handover_root, there):
    """An older version prepared it and did not note which folder it is. A link of somebody is not that folder."""
    dest, partial, elsewhere = (handover_root / name for name in ("new", ".ctxh-partial", "elsewhere"))
    elsewhere.mkdir()
    if there == "a link to it":
        dest.symlink_to(elsewhere)
    filetree.rollback(
        filetree.TreeApplyState(
            dest=dest, mode=filetree.DestMode.FRESH, partial=partial, staged=(), backups=(), removed=()
        )
    )
    assert elsewhere.is_dir() and dest.is_symlink() == (there == "a link to it") and not os.path.lexists(partial)


@pytest.mark.parametrize("above", [1, 2])
def test_a_project_in_a_new_folder_nobody_can_get_to_is_named(
    git, user_home, tmp_path, cfg, store, handover_root, monkeypatch, above
):
    """Nothing shows whether it is still there. It does not stay without a word."""
    here = user_home / "notes"
    here.mkdir()
    (here / "n.md").write_text("came\n")
    entries, _ = filetree.scan(here, IgnoreMatcher.for_tree(here, ()), cfg)
    packed = {"item_id": "x1", "kind": "file_tree", "manifest": filetree.pack_tree(entries, here, store, cfg=cfg)}
    dest = handover_root / "m" / "notes"
    dest.parent.mkdir()
    job = "01JOB0000000000000000FRESH"
    txn = materialize.WorkspaceTxn(job, tmp_path / "txn", git, store, RecordingJournal(), cfg=cfg)
    txn.prepare_item(_item(ItemKind.FILE_TREE, here, item_id="x1"), _decision("x1", dest), packed)
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    folder = dest.parents[above - 1]
    for _ in range(2):
        with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
            _closed(patch, folder)
            inverse()
        assert err.value.message.startswith(f"the handover cannot read or change what is in {folder} (Hermes has to be")
        assert err.value.details["needs_attention"] is True and (dest / "n.md").read_text() == "came\n"
    inverse()
    assert not dest.exists() and txn.warnings == []
    inverse()
    txn.discard()
    assert [*handover_root.iterdir()] == [dest.parent] and [*dest.parent.iterdir()] == []


# -- a single file beside the project ------------------------------------------------------------------------------


CHANGED = "{} was changed or replaced after the handover had put it there: it stays (delete it if you do not want it)"


@pytest.fixture
def single(git, user_home, tmp_path, cfg, store, handover_root):
    """One that came with a handover: its place, and what puts it there and takes it back."""
    (user_home / "todo.txt").write_text("came\n")
    packed = {"item_id": "e1", **filetree.pack_file(user_home / "todo.txt", store, cfg=cfg)}
    txn = materialize.WorkspaceTxn("01JOB000000000000000SINGLE", tmp_path / "txn", git, store, RecordingJournal())
    txn.cfg, dest = cfg, handover_root / "todo.txt"
    txn.prepare_item(_item(ItemKind.EXTRA_FILE, user_home / "todo.txt", item_id="e1"), _decision("e1", dest), packed)
    ((_, forward, inverse),) = txn.commit_steps()
    return txn, dest, forward, inverse


@pytest.mark.parametrize("how", ["written to", "same size and time", "made anew", "a copy of it"])
def test_a_single_file_somebody_has_changed_stays(single, how):
    """The handover failed later, and is taken back. ext4 gives a new file the inode of the one that is gone."""
    txn, dest, forward, inverse = single
    forward()
    assert dest.read_text() == "came\n"
    inode = dest.stat().st_ino
    if how == "written to":
        dest.write_text("mine, and longer\n")
    elif how == "same size and time":
        _write(dest, b"mine\n", dest.stat())
    elif how == "made anew":
        _other(dest)
    else:
        shutil.copy2(dest, dest.with_name("copy"))
        os.replace(dest.with_name("copy"), dest)
    mine = dest.read_bytes()
    assert how != "a copy of it" or dest.stat().st_ino != inode
    inverse()
    txn.discard()
    assert dest.read_bytes() == mine and [*dest.parent.iterdir()] == [dest]
    assert txn.warnings == [CHANGED.format(dest)]


def test_a_single_file_is_taken_back(single):
    """Also when the step died while the file had both names, and when it is taken back twice."""
    txn, dest, forward, inverse = single
    os.link(txn.items[0].state, dest)
    inverse()
    assert not dest.exists() and txn.items[0].state.exists()
    forward()
    assert dest.read_text() == "came\n" and not txn.items[0].state.exists()
    inverse()
    inverse()
    txn.discard()
    assert [*dest.parent.iterdir()] == [] and txn.warnings == []


def test_a_single_file_somebody_has_deleted_is_not_named(single):
    txn, dest, forward, inverse = single
    forward()
    dest.unlink()
    inverse()
    txn.discard()
    assert [*dest.parent.iterdir()] == [] and txn.warnings == []


@pytest.mark.parametrize("mine", [None, "mine\n"])
def test_a_single_file_of_a_step_that_did_not_note_which_one_it_is(single, mine):
    """An older version prepared it. What holds what came goes; nobody knows whether another one was ever the step's."""
    txn, dest, forward, inverse = single
    forward()
    txn.items[0].ident = None
    if mine is not None:
        dest.write_text(mine)
    inverse()
    assert txn.items[0].state.exists() == (mine is None) and txn.warnings == []
    txn.discard()
    assert [path.read_text() for path in dest.parent.iterdir()] == ([mine] if mine is not None else [])


def test_a_single_file_replaced_after_a_try_that_died_is_named(single):
    """It had both names then. The step was done, so it did get there."""
    txn, dest, forward, inverse = single
    forward()
    os.link(dest, txn.items[0].state)
    (dest.parent / "mine").write_text("mine\n")
    os.replace(dest.parent / "mine", dest)
    inverse()
    txn.discard()
    assert dest.read_text() == "mine\n" and [*dest.parent.iterdir()] == [dest]
    assert txn.warnings == [CHANGED.format(dest)]


@pytest.mark.parametrize("what", ["the file", "what came"])
def test_a_single_file_of_which_nobody_can_say_what_is_in_it_stays(single, monkeypatch, what):
    txn, dest, forward, inverse = single
    forward()
    with monkeypatch.context() as patch:
        if what == "the file":
            _shut(patch, dest)
            patch.setattr(materialize, "sha256_file", filetree.sha256_file)
        else:
            patch.setattr(materialize, "object_manifest", lambda *_: (_ for _ in ()).throw(NotFound("gone")))
        inverse()
    txn.discard()
    assert dest.read_text() == "came\n" and [*dest.parent.iterdir()] == [dest]
    why = f"Hermes cannot read it, or not change what is in {dest.parent} (Permission denied)"
    if what == "what came":
        why = "what came is not there any more to compare it with"
    told = f"the handover could not take {dest} back, because {why}: it stays (delete it if you do not want it)"
    assert txn.warnings == [told]


def test_a_single_file_written_to_while_it_is_read_stays(single, monkeypatch):
    txn, dest, forward, inverse = single
    forward()
    read = materialize.sha256_file

    def late(path):
        what = read(path)
        dest.write_text("mine\n")
        return what

    monkeypatch.setattr(materialize, "sha256_file", late)
    inverse()
    txn.discard()
    assert dest.read_text() == "mine\n" and txn.warnings == [CHANGED.format(dest)]


@pytest.mark.parametrize("when", ["before", "after"])
def test_a_single_file_replaced_just_before_it_is_taken_stays(single, monkeypatch, when):
    """What was read is not what lies there by then. ``when``: it got its second name."""
    txn, dest, forward, inverse = single
    forward()
    link = os.link

    def late(src, dst, **kw):
        if when == "after":
            link(src, dst, **kw)
        (dest.parent / "mine").write_text("mine\n")
        os.replace(dest.parent / "mine", dest)
        if when == "before":
            link(src, dst, **kw)

    with monkeypatch.context() as patch:
        patch.setattr(os, "link", late)
        inverse()
    for n in range(1, 4):
        assert dest.read_text() == "mine\n" and txn.warnings == [CHANGED.format(dest)] * n
        inverse()
    txn.discard()
    assert dest.read_text() == "mine\n" and [*dest.parent.iterdir()] == [dest]


@pytest.mark.parametrize("mode", ["not entered", "not changed"])
def test_a_single_file_in_a_folder_hermes_may_not_use_stays(single, monkeypatch, mode):
    """Its folder, or one above it."""
    txn, dest, forward, inverse = single
    forward()
    for n in range(2):
        with monkeypatch.context() as patch:
            if mode == "not entered":
                _closed(patch, dest.parent)
            else:
                patch.setattr(os, "link", lambda *_, **__: (_ for _ in ()).throw(PermissionError(13, "no", str(dest))))
            inverse()
        assert dest.exists() and len(txn.warnings) == n + 1
        assert txn.warnings[n].startswith(f"the handover could not take {dest} back, because Hermes cannot read it")
        assert txn.warnings[n].endswith("): it stays (delete it if you do not want it)")
    inverse()
    txn.discard()
    assert [*dest.parent.iterdir()] == []


def test_nothing_is_said_of_a_file_that_is_not_the_one_of_the_step(single):
    """The step never got so far: somebody else had made one there."""
    txn, dest, _, inverse = single
    dest.write_text("mine\n")
    inverse()
    txn.discard()
    assert dest.read_text() == "mine\n" and txn.warnings == []


# -- what 0.1.20 does and no test said ----------------------------------------------------------------------------


@pytest.mark.parametrize("links", ["one", "the other", "both"])
def test_a_link_is_not_a_file_like_it(tmp_path, links):
    """The size of a link is the length of what it says."""
    one, two = tmp_path / "one", tmp_path / "two"
    for path, other, link in ((one, "aa", links != "the other"), (two, "bb", links != "one")):
        path.symlink_to(other) if link else path.write_text(other)
        os.utime(path, ns=(10**18,) * 2, follow_symlinks=False)
    assert companions.stamp(one)[:2] == companions.stamp(two)[:2]
    assert not exchange.same(one, two) and not exchange.same(two, one)
    if links == "both":
        two.unlink()
        two.symlink_to("aa")
        os.utime(two, ns=(10**18,) * 2, follow_symlinks=False)
        assert exchange.same(one, two)


def test_a_changed_database_of_which_nobody_noted_what_was_in_it(trip, tmp_path, monkeypatch):  # noqa: F811
    """Only its log came back changed. Its stamp is all there is to know it by, and that is another one."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db, log"}, {LOG: "there\n"}).ready(1)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None
    db, log, snap = t.a / DB, t.a / LOG, txn.snapshot()
    (state,) = [item["state"] for item in snap["items"]]
    assert [Path(final) for final, *_ in state["partners"]] == [db] and state["fingerprint"]["files"].pop(DB)
    log.unlink()
    mine = db.read_bytes() + b"more"
    db.write_bytes(mine)
    told = _again(monkeypatch, ONE, t, snap, txn.staging)
    assert told is not None and f"(it belongs to {db} as that was before: " in told, told
    assert not log.exists() and db.read_bytes() == mine


def test_a_log_that_came_stays_beside_the_database_somebody_put_back(trip, tmp_path, monkeypatch):  # noqa: F811
    """Only the log came. The database was the same on both sides, and he has put a copy of it in its place: that one
    may have come with the same log from the other machine."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db, log"}, {LOG: "there\n"}).ready(1)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None
    db, log = t.a / DB, t.a / LOG
    shutil.copy2(db, t.tmp / "copy")
    os.replace(t.tmp / "copy", db)
    told, warned = _back(monkeypatch, ONE, t, txn)
    assert log.exists() and log.read_text() == "there\n", (told, warned)
    assert str(log) in f"{told}{warned}", (told, warned)


@no_fork
def test_a_database_somebody_brought_here_is_not_the_one_of_the_step(trip, tmp_path, monkeypatch):  # noqa: F811
    """The step had written down where it was going to put it, and stopped. He has copied the same file from the other
    machine, with its time. A log can get there as a copy of the step, a database cannot."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    way, at, ended, found = _Kinds(trip, tmp_path, FOLDER, False, {}, {DB: "db, log"}), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, ONE, forward, at)
        db, state = t.a / DB, _state(txn)
        staged = next(Path(temp) for temp, final in state["staged"] if Path(final) == db)
        if (
            staged.exists()
            and not db.exists()
            and DB.encode() in (exchange.claimed(os.fsencode(state["record"])) or ())
        ):
            shutil.copy2(t.b / DB, db)
            was, inode = db.read_bytes(), db.stat().st_ino
            told, warned = _back(monkeypatch, ONE, t, txn)
            assert db.exists() and (db.read_bytes(), db.stat().st_ino) == (was, inode), (at, told, warned)
            assert told is None and str(db) in warned, (at, told, warned)
            found += 1
        shutil.rmtree(t.tmp)
    assert found


def test_a_step_that_did_not_note_what_it_staged_is_taken_back(trip, tmp_path, monkeypatch):  # noqa: F811
    """A snapshot from before the plugin wrote that down."""
    here, there = {"d/f": "here\n"}, {"d/f": "there\n", "d/new.txt": "new\n"}
    t = _Kinds(trip, tmp_path, FOLDER, False, here, there).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None and _files(t) != before
    snap = txn.snapshot()
    (state,) = [item["state"] for item in snap["items"]]
    state["staged_meta"], state["made"] = [], []
    assert _again(monkeypatch, ONE, t, snap, txn.staging) is None and _files(t) == before


@pytest.mark.parametrize("name", ["d/new.txt", NEW])
def test_a_return_goes_on_when_somebody_has_replaced_what_had_arrived(trip, tmp_path, monkeypatch, name):  # noqa: F811
    """It was stopped after that file had its place. What he has made of it is his, and holds up nothing."""
    t, txn, _ = _came(trip, tmp_path, monkeypatch, ONE)
    path = t.a / name
    (t.tmp / "mine").write_bytes(path.read_bytes() + b"mine")
    os.replace(t.tmp / "mine", path)
    was, now = path.read_bytes(), _files(t)
    ((_, forward, _),) = _resumed(t, txn.snapshot(), txn.staging).commit_steps()
    assert _run(monkeypatch, ONE, forward) is None and path.read_bytes() == was and _files(t) == now
