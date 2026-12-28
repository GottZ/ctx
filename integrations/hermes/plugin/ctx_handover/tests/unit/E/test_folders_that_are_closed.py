"""A folder that Hermes may not use, or a file it cannot read, keeps a step from going on: the step says which one it is
and what to do. That holds for a repository in a new folder, for a step that puts its files there or drops them, and for
a folder that is open again by then. Nothing is lost, and the next try ends as if nothing had been in the way."""

import dataclasses
import errno
import os
import shutil
from pathlib import Path

import pytest

from ctx_handover.engine import companions, exchange, filetree, materialize
from ctx_handover.engine.errors import ConflictError, HandoverError
from ctx_handover.engine.ignore import IgnoreMatcher
from ctx_handover.engine.model import ItemKind
from ctx_handover.tests.fakes.git_fake import RecordingJournal
from ctx_handover.tests.unit.E._support import build_mixed, pack
from ctx_handover.tests.unit.E.test_another_kind import _Kinds, no_fork
from ctx_handover.tests.unit.E.test_copies_of_the_step import DB, NONE, STORE, TWO
from ctx_handover.tests.unit.E.test_database_moves import DISKS, FOLDER
from ctx_handover.tests.unit.E.test_materialize import _decision, _item
from ctx_handover.tests.unit.E.test_names_of_the_step import _run
from ctx_handover.tests.unit.E.test_programs_that_stay import _dies
from ctx_handover.tests.unit.E.test_return_keeps import _resumed, trip  # noqa: F401 (fixture)
from ctx_handover.tests.unit.E.test_what_a_file_holds import ONE, _back, _came, _files, _other, _shut
from ctx_handover.tests.unit.E.test_what_stops_the_undo import _closed, _state

pytestmark = pytest.mark.filterwarnings("ignore:.*use of fork:DeprecationWarning")

NAMED = "the handover cannot read or change what is in {} (Hermes has to be able to read, write and enter that folder:"
AGAIN = " could not be read or changed (Permission denied), and by now nothing shows why (try again; when that does not"


def _refused(name: Path, second: Path | None = None) -> PermissionError:
    also = () if second is None else (None, str(second))
    return PermissionError(errno.EACCES, "Permission denied", str(name), *also)


def _fixed(patch, folder: Path) -> None:
    """What is in ``folder`` can be read, and not changed, by root neither."""

    def asks(real):
        def change(*args, **kwargs):
            names = [Path(os.fsdecode(name)) for name in args[:2] if isinstance(name, (str, bytes, os.PathLike))]
            if any(name.parent == folder for name in names):
                raise _refused(*names)
            return real(*args, **kwargs)

        return change

    def access(path, mode, *args, _real=os.access, **kwargs):
        return not mode & os.W_OK if Path(os.fsdecode(path)) == folder else _real(path, mode, *args, **kwargs)

    for name in ("rename", "replace", "link", "unlink", "mkdir", "rmdir"):
        patch.setattr(os, name, asks(getattr(os, name)))
    patch.setattr(os, "access", access)


def _closed_once(patch, name: Path) -> None:
    """Hermes may not ask for ``name`` when it does so for the first time."""
    look, asked = os.lstat, []

    def refused_once(path, *args, **kwargs):
        if Path(os.fsdecode(path)) == name and not asked:
            asked.append(path)
            raise _refused(name)
        return look(path, *args, **kwargs)

    patch.setattr(os, "lstat", refused_once)


# -- a project in a new folder ------------------------------------------------------------------------------------


@pytest.fixture(params=["a repository", "a folder", "a single file"])
def new(request, git, user_home, tmp_path, staging, cfg, store, handover_root):
    """One that is about to go to a new place: its transaction, that place, and a file that shows it is there."""
    dest = handover_root / "m" / "came"
    dest.parent.mkdir()
    if request.param == "a repository":
        kind, here, shows = ItemKind.GIT_REPO, build_mixed(user_home / "src").root, dest / ".git" / "HEAD"
        packed = pack(git, here, staging, cfg, store)[1]
    elif request.param == "a folder":
        kind, here, shows = ItemKind.FILE_TREE, user_home / "notes", dest / "n.md"
        here.mkdir()
        (here / "n.md").write_text("came\n")
        entries, _ = filetree.scan(here, IgnoreMatcher.for_tree(here, ()), cfg)
        packed = {"kind": "file_tree", "manifest": filetree.pack_tree(entries, here, store, cfg=cfg)}
    else:
        kind, here, shows = ItemKind.EXTRA_FILE, user_home / "todo.txt", dest
        here.write_text("came\n")
        packed = filetree.pack_file(here, store, cfg=cfg)
    txn = materialize.WorkspaceTxn(
        "01JOB000000000000000CLOSED", tmp_path / "txn", git, store, RecordingJournal(), cfg=cfg
    )
    txn.prepare_item(_item(kind, here), _decision("w0", dest), {**packed, "item_id": "w0"})
    return txn, dest, shows


def _steps(txn, was: dict | None = None):
    now = materialize.WorkspaceTxn.restore(
        was or txn.snapshot(), txn.staging, txn.git, txn.store, txn.journal, cfg=txn.cfg
    )
    ((_, forward, inverse),) = now.commit_steps()
    return now, forward, inverse


@pytest.mark.parametrize("noted", [True, False])
@pytest.mark.parametrize(("above", "close"), [(1, _closed), (2, _closed), (1, _fixed)])
@pytest.mark.parametrize("new", ["a repository", "a folder"], indirect=True)
def test_a_project_in_a_new_folder_nobody_can_take_back_is_named(new, monkeypatch, above, close, noted):
    """It does not stay there without a word, a repository neither. Not ``noted``: Hermes was stopped before it could
    write down that the project is there."""
    txn, dest, shows = new
    was = None if noted else txn.snapshot()
    _steps(txn)[1]()
    came, folder = shows.read_bytes(), dest.parents[above - 1]
    for _ in range(2):
        with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
            close(patch, folder)
            _steps(txn, was)[2]()
        assert err.value.message.startswith(NAMED.format(folder)), err.value.message
        assert err.value.details["path"] == str(folder) and err.value.details["needs_attention"] is True
        assert shows.read_bytes() == came
    now, _, inverse = _steps(txn, was)
    inverse()
    assert not dest.exists() and now.warnings == []
    now.discard()
    assert [*dest.parent.iterdir()] == []


@pytest.mark.parametrize("new", ["a repository", "a folder"], indirect=True)
def test_a_project_nobody_can_get_to_any_more_is_named(new, monkeypatch):
    """The plugin has just seen that the name the project had is free. Then the folder is closed."""
    txn, dest, shows = new
    _steps(txn)[1]()
    look = companions.stamp
    with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
        patch.setattr(companions, "stamp", lambda path: (look(path), _closed(patch, dest.parent))[0])
        _steps(txn)[2]()
    assert err.value.message.startswith(NAMED.format(dest.parent)) and shows.exists(), err.value.message
    _steps(txn)[2]()
    assert not dest.exists()


@pytest.mark.parametrize("new", ["a repository", "a folder"], indirect=True)
def test_the_folder_that_is_named_is_the_one_the_project_went_to(new, monkeypatch):
    """Wherever the step says that it put it."""
    txn, dest, _ = new
    now, forward, inverse = _steps(txn)
    forward()
    (item,) = now.items
    item.final = dest.parent.parent / "other" / "came"
    item.final.parent.mkdir()
    os.rename(dest, item.final)
    with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
        _fixed(patch, item.final.parent)
        inverse()
    assert err.value.message.startswith(NAMED.format(item.final.parent)), err.value.message
    inverse()
    assert not item.final.exists()


@pytest.mark.parametrize("new", ["a repository", "a folder"], indirect=True)
def test_a_project_in_a_folder_that_is_open_again_by_then_is_named_too(new, monkeypatch):
    """The first look finds nothing, and that is not the answer: the project is there."""
    txn, dest, shows = new
    _steps(txn)[1]()
    with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
        _closed_once(patch, dest)
        _steps(txn)[2]()
    assert err.value.message.startswith(f"{dest}{AGAIN}") and err.value.details["needs_attention"] is True
    assert shows.exists()
    _steps(txn)[2]()
    assert not dest.exists()


@pytest.mark.parametrize("new", ["a single file"], indirect=True)
def test_a_file_that_is_there_already_in_a_folder_closed_by_then_is_not_gone(new, monkeypatch):
    """Hermes was stopped before it could write that down. Its second name is gone, and then the folder is closed."""
    txn, dest, shows = new
    was = txn.snapshot()
    _steps(txn)[1]()
    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        _closed_once(patch, dest)
        _steps(txn, was)[1]()
    assert err.value.message.startswith(f"{dest}{AGAIN}"), err.value.message
    _steps(txn, was)[1]()
    assert shows.exists()


@pytest.mark.parametrize("name", ["came" * 58, "came" * 62], ids=["232 bytes", "248 bytes"])
@pytest.mark.parametrize("new", ["a repository", "a folder"], indirect=True)
def test_a_name_that_leaves_no_room_for_a_second_one(new, name):
    """The name of the second place is too long for the disk then. Nothing can lie there, and that is no error."""
    txn, dest, _ = new
    here, (item,) = dest.parent, txn.items
    item.dest = here / name
    item.state = dataclasses.replace(item.state, dest=item.dest, fallback=here / f"{name}-handover-20261228-140000")
    was = txn.snapshot()
    _, forward, inverse = _steps(txn)
    forward()
    os.rename(item.dest, here / "moved away")
    for _ in range(2):  # there is nothing to take back
        _steps(txn, was)[2]()
    with pytest.raises(ConflictError, match="the copy the handover had prepared is gone"):
        _steps(txn, was)[1]()
    os.rename(here / "moved away", item.dest)
    inverse()
    assert [path.name for path in here.iterdir()] == [item.state.partial.name]


def test_what_was_prepared_in_a_folder_that_is_open_again_by_then_is_not_gone(new, monkeypatch):
    txn, _, shows = new
    (item,) = txn.items
    prepared = getattr(item.state, "partial", item.state)
    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        _closed_once(patch, prepared)
        _steps(txn)[1]()
    assert err.value.message.startswith(f"{prepared}{AGAIN}"), err.value.message
    _steps(txn)[1]()
    assert shows.exists()


@pytest.mark.parametrize(("close", "stopped"), [(_closed, False), (_fixed, False), (_closed, True)])
def test_a_new_place_in_a_closed_folder_is_named(new, monkeypatch, close, stopped):
    """What was prepared is not gone, and nothing has appeared there. It stays as it is, and can go there after that.
    ``stopped``: it is there, and Hermes was stopped before it could write that down."""
    txn, dest, shows = new
    was, prepared = txn.snapshot(), {path.name for path in dest.parent.iterdir()}
    if stopped:
        _steps(txn)[1]()
    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        close(patch, dest.parent)
        _steps(txn, was)[1]()
    assert err.value.message.startswith(NAMED.format(dest.parent)), err.value.message
    assert err.value.details["reason"] == "permissions" and "needs_attention" not in err.value.details
    assert shows.exists() if stopped else {path.name for path in dest.parent.iterdir()} == prepared
    _steps(txn, was)[1]()
    assert shows.exists() and [path.name for path in dest.parent.iterdir()] == [dest.name]


@pytest.mark.parametrize("new", ["a repository", "a folder"], indirect=True)
def test_a_second_place_in_a_folder_closed_by_then_is_named(new, monkeypatch):
    """Somebody made the first one while the handover was in progress."""
    txn, dest, _ = new
    now, forward, _ = _steps(txn)
    second = now.items[0].state.fallback
    dest.mkdir()
    (dest / "mine").write_text("mine\n")
    rename = os.rename

    def late(src, dst):
        if Path(dst) == second:
            raise _refused(src, dst)
        return rename(src, dst)

    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        patch.setattr(os, "rename", late)
        forward()
    assert err.value.message.startswith(f"{now.items[0].state.partial}{AGAIN}"), err.value.message
    forward()
    assert second.is_dir() and (dest / "mine").read_text() == "mine\n"


@pytest.mark.parametrize("error", [errno.EPERM, errno.EROFS, errno.ENOSPC])
@pytest.mark.parametrize("second", [False, True])
@pytest.mark.parametrize("new", ["a repository", "a folder"], indirect=True)
def test_a_place_the_system_refuses_has_not_appeared(new, monkeypatch, second, error):
    """No permission of a folder is the reason, so the error stays the one of the system. The copy stays private."""
    txn, dest, shows = new
    now, forward, _ = _steps(txn)
    partial, rename = now.items[0].state.partial, os.rename
    refused = now.items[0].state.fallback if second else dest
    if second:
        dest.mkdir()
        (dest / "mine").write_text("mine\n")

    def refuses(src, dst):
        if Path(dst) == refused:
            raise OSError(error, os.strerror(error), str(src), None, str(dst))
        return rename(src, dst)

    with monkeypatch.context() as patch, pytest.raises(OSError, match=os.strerror(error)):
        patch.setattr(os, "rename", refuses)
        forward()
    assert partial.stat().st_mode & 0o777 == 0o700
    forward()
    assert refused.is_dir() and shows.exists() == (not second)


# -- a return that is on its way, or is dropped -------------------------------------------------------------------


def _closes(t, txn, name: str) -> Path:
    folders = {"the project": t.a, "above the project": t.a.parent, "the staging folder": txn.staging}
    return folders.get(name, t.a / name)


@pytest.mark.parametrize("what", ["on its way", "dropped"])
@pytest.mark.parametrize("name", ["d", "the project", "above the project", "the staging folder"])
@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_a_return_that_has_not_begun_names_the_folder(trip, tmp_path, monkeypatch, disk, name, what):  # noqa: F811
    """Nothing was moved. It is worth another try, and needs nobody after that."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {"d/f": "here\n", DB: "db, log"}, {"d/f": "there\n", DB: "db"}).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    folder, ready = _closes(t, txn, name), {path.name for path in t.a.rglob("*")}
    for _ in range(2):
        now = _resumed(t, txn.snapshot(), txn.staging)
        ((_, forward, _),) = now.commit_steps()
        with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
            DISKS.get(disk, lambda patch: None)(patch)
            _closed(patch, folder)
            (now.discard if what == "dropped" else forward)()
        assert err.value.message.startswith(NAMED.format(folder)), err.value.message
        assert err.value.details["path"] == str(folder) and "needs_attention" not in err.value.details
        assert err.value.details["reason"] == "permissions"
        assert type(err.value) is HandoverError and err.value.retryable
        assert {path.name for path in t.a.rglob("*")} == ready
    _resumed(t, txn.snapshot(), txn.staging).discard()
    assert _files(t) == before and not [path for path in t.a.rglob("*") if ".ctxh-" in path.name]


def _hidden(patch, folder: Path) -> None:
    """What is in ``folder`` can be used by whoever knows its name, and nobody can ask for the names."""

    def names(path=".", _real=os.listdir):
        if Path(os.fsdecode(path)) == folder:
            raise _refused(folder)
        return _real(path)

    def access(path, mode, *args, _real=os.access, **kwargs):
        return not mode & os.R_OK if Path(os.fsdecode(path)) == folder else _real(path, mode, *args, **kwargs)

    patch.setattr(os, "listdir", names)
    patch.setattr(os, "access", access)


@pytest.mark.parametrize("close", [_fixed, _hidden])
@pytest.mark.parametrize("disk", [ONE, NONE])
def test_the_folder_of_the_backups_is_named_on_the_way(trip, tmp_path, monkeypatch, disk, close):  # noqa: F811
    """It is not in the project, and it is the one that has to be changed."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {"d/f": "here\n"}, {"d/f": "there\n"}).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    folder = Path(_state(txn)["backups"][0][1]).parent
    ((_, forward, _),) = txn.commit_steps()
    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        DISKS.get(disk, lambda patch: None)(patch)
        close(patch, folder)
        forward()
    assert err.value.message.startswith(NAMED.format(folder)), err.value.message
    txn.discard()
    assert _files(t) == before


def test_a_folder_that_cannot_be_changed_is_named_on_the_way(trip, tmp_path, monkeypatch):  # noqa: F811
    """What was moved before that is back, and what the undo had to say of it is said too."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {"a/f": "here\n", "d/f": "here\n"}, {"a/f": "2\n", "d/f": "2\n"}).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    move, aside = filetree._move, t.tmp / "elsewhere"

    def late(src, dst, *args):
        if src == t.a / "d/f":
            if not aside.exists():
                os.rename(t.a / "a", aside)
            raise _refused(src, dst)
        return move(src, dst, *args)

    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        patch.setattr(filetree, "_move", late)
        patch.setattr(os, "access", lambda path, mode, _real=os.access: Path(path) != t.a / "d" and _real(path, mode))
        forward()
    assert err.value.message.startswith(NAMED.format(t.a / "d")), err.value.message
    assert f"; made anew for the files from before, because it was gone: {t.a / 'a'} (" in err.value.message
    assert err.value.details["path"] == str(t.a / "d") and "needs_attention" not in err.value.details
    assert _files(t) == before


@no_fork
@pytest.mark.parametrize(
    ("name", "close"), [("d", _closed), ("the project", _closed), ("the staging folder", _closed), ("d", _fixed)]
)
@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_a_return_that_stopped_is_dropped_when_the_folder_is_open_again(
    trip,  # noqa: F811
    tmp_path,
    monkeypatch,
    disk,
    name,
    close,
):
    """Files from before are among the backups. Dropping it puts them back, and says until then which folder it is and
    where they are. That is left to a person, and does not hold up the handover, when it is while they go back that
    Hermes cannot go on: what is in the folder can be read, and not be changed."""
    way, at, ended, found = _Kinds(trip, tmp_path, FOLDER, False, {"d/f": "here\n"}, {"d/f": "there\n"}), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, disk, forward, at)
        if (backup := Path(_state(txn)["backups"][0][1])).exists():
            found += 1
            with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
                DISKS.get(disk, lambda patch: None)(patch)
                close(patch, _closes(t, txn, name))
                _resumed(t, txn.snapshot(), txn.staging).discard()
            assert err.value.message.startswith(NAMED.format(_closes(t, txn, name))), err.value.message
            assert (", and the file" in err.value.message and str(backup) in err.value.message) or (
                name == "the staging folder"
            )
            person = err.value.details.get("needs_attention") is True
            assert (person, err.value.retryable) == (close is _fixed, close is _closed) and backup.exists()
            _resumed(t, txn.snapshot(), txn.staging).discard()
            assert _files(t) == way.before, at
        shutil.rmtree(t.tmp)
    assert found


@pytest.mark.parametrize("look", ["first", "second"])
def test_a_return_that_stopped_needs_nobody_when_the_folder_is_open_again_by_then(trip, tmp_path, monkeypatch, look):  # noqa: F811
    """While a file from before goes back its folder is closed, and nothing shows that any more. The next try puts the
    file back, so the handover waits for it. ``second``: at first the file had counted as gone. Mutant: the second
    ``_undo_update`` of ``_discard`` without ``undo=undo``."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {"d/f": "here\n"}, {"d/f": "there\n"}).ready(1)
    before, place = _files(t), t.a / "d/f"
    txn = t.prepare_back()
    slot = Path(_state(txn)["backups"][0][1])
    os.rename(place, slot)  # as a step that stopped leaves it

    def closed_once(parts):
        raise _refused(place)

    put_back, calls = filetree._put_back, []

    def seen_as_gone(*args):
        calls.append(args)
        return put_back(*args) if len(calls) > 1 or look == "first" else None

    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        patch.setattr(filetree, "_put_back", seen_as_gone)
        patch.setattr(exchange, "put", closed_once)
        _resumed(t, txn.snapshot(), txn.staging).discard()
    assert err.value.message.startswith(f"{place}{AGAIN}") and str(slot) in err.value.message, err.value.message
    assert "needs_attention" not in err.value.details and err.value.retryable and slot.exists()
    _resumed(t, txn.snapshot(), txn.staging).discard()
    assert _files(t) == before


def test_a_return_that_goes_on_does_not_name_what_goes_back_next(trip, tmp_path, monkeypatch):  # noqa: F811
    """It stopped with a file from before among the backups. When it cannot go on it is dropped, and that file goes
    back: the message would name a place where it is not any more."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {"d/f": "here\n"}, {"d/f": "there\n"}).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    slot = Path(_state(txn)["backups"][0][1])
    os.rename(t.a / "d/f", slot)  # as a step that stopped leaves it
    now = _resumed(t, txn.snapshot(), txn.staging)
    ((_, forward, _),) = now.commit_steps()
    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        _closed(patch, t.a / "d")
        forward()
    assert err.value.message.startswith(NAMED.format(t.a / "d")), err.value.message
    assert str(slot) not in err.value.message and slot.exists()
    now.discard()
    assert _files(t) == before


def test_a_folder_closed_for_a_moment_is_no_other_disk(trip, tmp_path, monkeypatch):  # noqa: F811
    """A database goes to backups on another disk, where a copy of it lies ready. When the plugin may not ask for that
    copy, whenever it is, it does not go on as if there were none."""
    way = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db, log"}, {DB: "db"})
    look, at, more, told = os.lstat, 0, True, []
    while more:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        copies, asked = {exchange._copied(os.fsencode(slot)) for _, slot in _state(txn)["backups"]}, []

        def closed_then(path, *args, _copies=copies, _asked=asked, _at=at, **kwargs):
            if not isinstance(path, int) and os.fsencode(path) in _copies:
                _asked.append(path)
                if len(_asked) == _at:
                    raise _refused(Path(os.fsdecode(path)))
            return look(path, *args, **kwargs)

        try:
            with monkeypatch.context() as patch:
                DISKS[TWO](patch)
                patch.setattr(os, "lstat", closed_then)
                forward()
        except HandoverError as exc:
            told.append(exc.message)
            txn.discard()
            assert _files(t) == way.before, (at, exc.message)
        more = len(asked) >= at
        shutil.rmtree(t.tmp)
    assert any(AGAIN in message for message in told), told


def test_backups_that_cannot_be_got_at_any_more_do_not_count_as_none(trip, tmp_path, monkeypatch):  # noqa: F811
    """What dropping a return looks at last. It does not go on as if there were no files from before."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {"d/f": "here\n"}, {"d/f": "there\n"}).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    slot = Path(_state(txn)["backups"][0][1])
    os.rename(t.a / "d/f", slot)  # as a step that stopped leaves it
    tidy = filetree._tidy
    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        patch.setattr(filetree, "_tidy", lambda state: (tidy(state), _closed(patch, slot.parent, listed=True))[0])
        _resumed(t, txn.snapshot(), txn.staging).discard()
    assert err.value.message.startswith(NAMED.format(slot.parent)), err.value.message
    assert slot.read_text() == "here\n"
    _resumed(t, txn.snapshot(), txn.staging).discard()
    assert _files(t) == before


@pytest.mark.parametrize("tries", [1, 9])
def test_what_was_among_the_backups_is_not_dropped_with_them(trip, tmp_path, monkeypatch, tries):  # noqa: F811
    """Nobody could look at them for a moment while they were put back, and they counted as gone. They go back before
    anything is dropped. When that does not help (``tries``), the message says where they are, and a person has to look.
    """
    t = _Kinds(trip, tmp_path, FOLDER, False, {"d/f": "here\n"}, {"d/f": "there\n"}).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    slot = Path(_state(txn)["backups"][0][1])
    os.rename(t.a / "d/f", slot)  # as a step that stopped leaves it
    put_back, lexists, count = filetree._put_back, os.path.lexists, []

    def blind(state, still=()):
        count.append(slot)
        with monkeypatch.context() as patch:
            if len(count) <= tries:
                patch.setattr(os.path, "lexists", lambda path: Path(os.fsdecode(path)) != slot and lexists(path))
            return put_back(state, still)

    now = _resumed(t, txn.snapshot(), txn.staging)
    with monkeypatch.context() as patch:
        patch.setattr(filetree, "_put_back", blind)
        if tries == 1:
            now.discard()
        else:
            with pytest.raises(ConflictError) as err:
                now.discard()
            assert err.value.message == f"not everything from before is back: the file from before is {slot}"
            assert err.value.details["needs_attention"] is True and slot.read_text() == "here\n"
    if tries > 1:
        now.discard()
    assert _files(t) == before


def test_a_log_whose_waiting_name_would_be_too_long_does_not_hold_up_the_rest(trip, tmp_path):  # noqa: F811
    """The step gives a log from here such a name. It cannot, and says so: that is no reason why nothing goes back, or
    why nothing is ever dropped."""
    db = "d/" + "n" * 234 + ".db"
    t = _Kinds(trip, tmp_path, FOLDER, False, {db: "db, log"}, {}).ready(1)
    _other(t.b / db)
    before = _files(t)
    txn = t.prepare_back()
    ((_, waits, _),) = _state(txn)["held"]
    assert len(os.path.basename(waits)) > 255
    ((_, forward, _),) = _resumed(t, txn.snapshot(), txn.staging).commit_steps()
    with pytest.raises(OSError, match="File name too long"):
        forward()
    assert {name: what for name, what in _files(t).items() if name in before} == before
    _resumed(t, txn.snapshot(), txn.staging).discard()
    assert _files(t) == before and not [path for path in t.a.rglob("*") if ".ctxh-" in path.name]


@pytest.mark.parametrize("error", [errno.EACCES, errno.EIO, errno.ESTALE])
def test_a_disk_that_does_not_answer_has_not_said_no(trip, tmp_path, monkeypatch, error):  # noqa: F811
    """A file from before is among the backups, and nobody can ask for it. It is not dropped with them."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {"d/f": "here\n"}, {"d/f": "there\n"}).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    slot = Path(_state(txn)["backups"][0][1])
    os.rename(t.a / "d/f", slot)  # as a step that stopped leaves it
    look = os.lstat

    def refuses(path, *args, **kwargs):
        if Path(os.fsdecode(path)) == slot:
            raise OSError(error, os.strerror(error), os.fsdecode(path))
        return look(path, *args, **kwargs)

    with monkeypatch.context() as patch, pytest.raises((HandoverError, OSError)):
        patch.setattr(os, "lstat", refuses)
        _resumed(t, txn.snapshot(), txn.staging).discard()
    assert slot.read_text() == "here\n"
    _resumed(t, txn.snapshot(), txn.staging).discard()
    assert _files(t) == before


def test_what_a_step_wrote_down_and_cannot_be_got_at_is_named(new, monkeypatch):
    """Its own notes, in the staging folder: nobody can say then what is left to drop."""
    txn, dest, _ = new
    folder, now = txn.staging / materialize.STEP_DIR, _steps(txn)[0]
    with monkeypatch.context() as patch, pytest.raises(HandoverError) as err:
        _closed(patch, folder)
        now.discard()
    assert err.value.message.startswith(NAMED.format(folder)), err.value.message
    assert "needs_attention" not in err.value.details and any(folder.iterdir())
    now.discard()
    assert [*dest.parent.iterdir()] == [] and not folder.exists()


# -- open again by then -------------------------------------------------------------------------------------------


@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_a_folder_that_is_open_again_by_then_is_worth_another_try(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    """Nothing shows any more what it was. The message names the file, and the next try ends."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, disk)
    put, place = exchange.put, t.a / "d/f"
    ((_, _, inverse),) = _resumed(t, txn.snapshot(), txn.staging).commit_steps()

    def closed_once(parts):
        raise _refused(place)

    with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
        DISKS.get(disk, lambda patch: None)(patch)
        patch.setattr(exchange, "put", closed_once)
        inverse()
    assert exchange.put is put and err.value.message.startswith(f"{place}{AGAIN}"), err.value.message
    assert ", and the files from before are " in err.value.message
    assert err.value.details["path"] == str(place) and err.value.details["needs_attention"] is True
    assert _back(monkeypatch, disk, t, txn) == (None, "") and _files(t) == before


@pytest.mark.parametrize("then", ["closed", "open again", "a file", "a link to nothing"])
def test_a_folder_that_is_there_is_not_taken_for_a_file(tmp_path, monkeypatch, then):
    """The plugin makes sure of its folders. One is there, and is closed before Python has looked what it is."""
    folder = tmp_path / "f"
    if then == "a link to nothing":
        folder.symlink_to(tmp_path / "nothing")
    else:
        folder.write_text("mine") if then == "a file" else folder.mkdir()
    monkeypatch.setattr(os.path, "isdir", lambda path: False)
    if then == "closed":
        _closed(monkeypatch, tmp_path)
    if then == "open again":
        companions.make_folders(folder)
    else:
        with pytest.raises(PermissionError if then == "closed" else FileExistsError):
            companions.make_folders(folder)


@pytest.mark.parametrize("error", [errno.EPERM, None])
def test_another_error_of_the_system_is_still_one(tmp_path, error):
    """No permission of a file or a folder is the reason (a file that nobody may change), or nothing says of what."""
    told = PermissionError(error, "Operation not permitted", str(tmp_path / "f")) if error else PermissionError("no")
    with pytest.raises(PermissionError) as err, filetree.kept_out(tmp_path):
        raise told
    assert err.value is told


# -- which one it is ----------------------------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("names", "closed", "unreadable", "told"),
    [
        # nobody gets any further than a folder that cannot be entered
        (["p/ro/sub/f"], {"p/ro/sub": 0, "p": 5}, [], ["p/ro/sub"]),
        (["p/ro/sub/f"], {"p/ro/sub": 6}, ["p/ro/sub/f"], ["p/ro/sub"]),
        (["p/ro/sub/f"], {".": 6}, [], ["."]),
        (["p/ro/sub/f"], {".": 4}, [], ["."]),
        # the file, not a folder above it that has nothing to do with it
        (["p/ro/sub/f"], {"p/ro": 5}, ["p/ro/sub/f"], ["p/ro/sub/f"]),
        (["p/ro/sub/f"], {"p": 5, "p/ro": 5}, ["p/ro/sub/f"], ["p/ro/sub/f"]),
        # both can be the reason: then nobody has to come twice
        (["p/ro/sub/f"], {"p/ro/sub": 5}, ["p/ro/sub/f"], ["p/ro/sub/f", "p/ro/sub"]),
        # the folder it is in, or the folder itself, and only then one above it
        (["p/ro/sub/f"], {"p/ro/sub": 5, "p": 5}, [], ["p/ro/sub"]),
        (["p/ro/sub"], {"p/ro/sub": 3, "p/ro": 5}, [], ["p/ro/sub"]),
        (["p/ro/sub/f"], {"p/ro": 5, "p": 5}, [], ["p"]),
        # a move does not read the file
        (["b/f", "p/ro/sub/f"], {"p/ro/sub": 5}, ["b/f"], ["p/ro/sub"]),
        (["b/f", "p/ro/sub/f"], {"b": 5, "p/ro/sub": 5}, [], ["b", "p/ro/sub"]),
        (["b/f", "p/ro/sub/f"], {"p/ro/sub": 6, "b": 5}, [], ["p/ro/sub"]),
        (["b/f", "p/ro/sub/f"], {"p/ro": 5}, ["b/f"], ["p/ro"]),
        (["b/f", "p/ro/sub/f"], {}, ["b/f"], ["b/f"]),
        # what is not of the project or of the backups has only to be entered
        (["other/f"], {"other": 5}, ["other/f"], []),
        (["p/ro/sub/f"], {}, [], []),
    ],
)
def test_the_message_names_what_has_to_be_changed(tmp_path, monkeypatch, names, closed, unreadable, told):
    """``closed``: the permissions Hermes has there, as in ``chmod``."""
    for name in ("p/ro/sub/f", "b/f", "other/f"):
        (tmp_path / name).parent.mkdir(parents=True, exist_ok=True)
        (tmp_path / name).write_text("x")
    state = filetree.TreeApplyState(
        tmp_path / "p", filetree.DestMode.UPDATE, None, (), (), (), record=tmp_path / "b" / "record"
    )
    has = {tmp_path / name: mode for name, mode in closed.items()}
    dark = {os.fsencode(tmp_path / name) for name in unreadable}
    monkeypatch.setattr(os, "access", lambda path, asked: not asked & ~has.get(Path(path), 7))
    monkeypatch.setattr(companions, "unreadable", lambda path: path in dark)
    with pytest.raises(HandoverError) as err, filetree._kept_out(state, undo=None):
        raise _refused(*(tmp_path / name for name in names))
    want = [
        NAMED.format(tmp_path / name) if (tmp_path / name).is_dir() else f"{tmp_path / name} cannot be read (make it"
        for name in told
    ]
    want = want or f"{tmp_path / names[0]}{AGAIN}".split(", and ")
    parts = err.value.message.split(", and ")
    assert len(parts) == len(want) and all(map(str.startswith, parts, want)), err.value.message
    assert err.value.details["path"] == str(tmp_path / (told or names)[0])


def test_a_backup_that_cannot_be_read_is_named_before_its_folder(trip, tmp_path, monkeypatch):  # noqa: F811
    """The folder of all backups may be read only: that is not why the undo stops."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, TWO)
    slot = Path(dict(_state(txn)["backups"])[str(t.a / "d/f")])
    leaves = Path(os.fsdecode(exchange._near(os.fsencode(slot))))
    ((_, _, inverse),) = _resumed(t, txn.snapshot(), txn.staging).commit_steps()
    with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
        DISKS[TWO](patch)
        _shut(patch, slot, leaves)
        above, real = slot.parent.parent, os.access
        patch.setattr(
            os, "access", lambda path, mode: not (Path(path) == above and mode & os.W_OK) and real(path, mode)
        )
        inverse()
    assert err.value.message.startswith(f"{slot} cannot be read (make it readable, then try again), and the file")
    assert _back(monkeypatch, TWO, t, txn) == (None, "") and _files(t) == before


# -- gaps of the tests before -------------------------------------------------------------------------------------


@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_each_of_the_backups_counts_and_not_only_the_first(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    """A LevelDB has a folder of its own among them. It cannot be entered any more when the undo comes to it, and the
    undo does not end as if there had been nothing in it."""
    there = {name: "2" + text for name, text in STORE.items() if not name.endswith("CURRENT")} | {"a.txt": "2\n"}
    t = _Kinds(trip, tmp_path, FOLDER, False, {"a.txt": "here\n", **STORE}, there).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, disk, forward) is None
    slots = [Path(slot) for _, slot in _state(txn)["backups"]]
    folder = next(slot.parent for slot in slots if slot.parent != slots[0].parent)
    (item,) = _resumed(t, txn.snapshot(), txn.staging).items
    put, came = exchange.put, _files(t)
    with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
        DISKS.get(disk, lambda patch: None)(patch)
        patch.setattr(exchange, "put", lambda parts: (_closed(patch, folder, listed=True), put(parts))[1])
        filetree._undo_update(item.state)
    assert err.value.details["path"] == str(folder) and err.value.details["needs_attention"] is True
    assert _files(t) not in (before, came)
    assert _back(monkeypatch, disk, t, txn) == (None, "") and _files(t) == before


@pytest.mark.parametrize("error", [errno.EACCES, errno.EROFS, errno.EBUSY])
def test_whatever_keeps_the_handover_from_deleting_its_copy_it_is_named(
    trip,  # noqa: F811
    tmp_path,
    monkeypatch,
    error,
):
    """Everything is as before, so the undo has ended, whatever the system says."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, ONE)
    (stay,) = (temp for temp, final in _state(txn)["staged"] if final == str(t.a / "d/f"))
    discard, unlink = filetree.discard, os.unlink

    def refuses(path, *args, **kwargs):
        if os.fsdecode(path) == stay:
            raise OSError(error, os.strerror(error), os.fsdecode(path))
        return unlink(path, *args, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(filetree, "discard", lambda state: (patch.setattr(os, "unlink", refuses), discard(state))[1])
        stopped, warned = _back(patch, ONE, t, txn)
    assert stopped is None and warned == (
        f"{stay} could not be deleted: a copy the handover had made for itself (delete it)"
    )
    assert _files(t) == before and _back(monkeypatch, ONE, t, txn) == (None, "") and not os.path.exists(stay)
