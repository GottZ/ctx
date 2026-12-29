"""What a file holds is read at the moment it counts, and never known from before: the same process can have looked at
the same name when something else was in it, with the same size and the same time. And a file that cannot be read is
not known to be the one the step has put there: it stays, is named, and holds up nothing but its own place."""

import ast
import errno
import os
import shutil
from pathlib import Path

import pytest

from ctx_handover.engine import companions, exchange, filetree
from ctx_handover.engine.errors import ConflictError
from ctx_handover.tests.conftest import PLUGIN_ROOT
from ctx_handover.tests.unit.E import test_programs_that_stay
from ctx_handover.tests.unit.E.test_another_kind import _Kinds, no_fork
from ctx_handover.tests.unit.E.test_copies_of_the_step import DB, LOG, NONE, TWO, _again
from ctx_handover.tests.unit.E.test_database_moves import DISKS, FOLDER
from ctx_handover.tests.unit.E.test_names_of_the_step import _run
from ctx_handover.tests.unit.E.test_programs_that_stay import _dies
from ctx_handover.tests.unit.E.test_return_keeps import _resumed, tree_digest, trip  # noqa: F401 (fixture)

pytestmark = pytest.mark.filterwarnings("ignore:.*use of fork:DeprecationWarning")
ONE = "one disk"
NEW, NEW_LOG = "d/x.db", "d/x.db-wal"


def _write(path: Path, data: bytes, like: os.stat_result) -> None:
    path.write_bytes(data)
    os.utime(path, ns=(like.st_mtime_ns,) * 2)


def _other(path: Path) -> bytes:
    """Another file at this place, with the size and the time of the one that was there. Returns what is in it."""
    st, data = path.lstat(), path.read_bytes()
    path.unlink()
    data = data[:-1] + bytes([data[-1] ^ 1])
    _write(path, data, st)
    return data


def _named(told: str) -> Path:
    if told.startswith("another version of "):
        return Path(told.split(", is ")[1].split(" ")[0])
    return Path(told.removeprefix("nothing lies at ").split(" ")[0].rstrip(","))


def _files(t) -> dict:
    return {name: what for name, what in tree_digest(t.a).items() if b".ctxh-" not in name}


def test_two_files_are_compared_anew(tmp_path, monkeypatch):
    one, two = (os.fsencode(tmp_path / name) for name in ("one", "two"))
    for name in (one, two):
        _write(Path(os.fsdecode(name)), b"first\n", tmp_path.stat())
    for data, alike in ((b"first\n", True), (b"other\n", False), (b"first\n", True)):
        _write(tmp_path / "one", data, (tmp_path / "two").stat())
        assert exchange.same(one, two) is alike and exchange.alike(one, two) is alike
    (tmp_path / "one").write_bytes(b"first\n and more")
    assert not exchange.alike(one, two) and not exchange.alike(two, one)
    assert not exchange.alike(one, os.fsencode(tmp_path)) and not exchange.alike(one, one + b"-gone")
    for name, last in (("one", b"1"), ("two", b"2")):
        (tmp_path / name).write_bytes(b"x" * (3 << 20) + last)
    assert not exchange.alike(one, two) and exchange.alike(one, one)
    _shut(monkeypatch, tmp_path / "two")
    assert not exchange.alike(one, two) and not exchange.alike(two, two)


def test_no_module_asks_one_that_remembers():
    """``filecmp`` answers from before while name, size and time are what they were, also with ``shallow=False``."""
    for path in sorted((PLUGIN_ROOT / "engine").glob("*.py")):
        for node in ast.walk(ast.parse(path.read_text(encoding="utf-8"))):
            names = [a.name for a in node.names] if isinstance(node, ast.Import) else [getattr(node, "module", "")]
            assert "filecmp" not in names, path


def test_a_change_while_a_database_goes_to_another_disk_goes_with_it(tmp_path, monkeypatch):
    """After it was copied and before the copy counts, with the same size and the same time."""
    DISKS[TWO](monkeypatch)
    slot = tmp_path / "tree-backup" / "b1"
    slot.parent.mkdir()
    place = tmp_path / "app.db"
    place.write_bytes(b"first\n")
    asked = companions.in_hand

    def change(path, at, now, log):
        _write(Path(os.fsdecode(now)), b"other\n", os.stat(now))
        return asked(path, at, now, log)

    monkeypatch.setattr(companions, "in_hand", change)
    part = exchange.Part(b"app.db", os.fsencode(place), os.fsencode(slot), companions.stamp(place))
    assert exchange.take([part]) is None
    assert slot.read_bytes() == b"other\n" and not [*tmp_path.glob("*app.db*")] and len([*slot.parent.iterdir()]) == 1


@no_fork
@pytest.mark.parametrize("disk", [ONE, TWO])
def test_a_database_of_the_user_and_its_log_outlast_every_try(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    """The undo died before any of its moves, and the user has made both anew, with the size and the time of what lay
    there. The tries after that are of one process. He does what each message says: nothing of his goes, no message
    names a file that is the one from before, and the undo ends."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    here = {DB: "db, log"}
    way, at, ended, hers = _Kinds(trip, tmp_path, FOLDER, False, here, here), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        was = (t.a / DB).read_bytes()
        txn = t.prepare_back()
        ((_, forward, inverse),) = txn.commit_steps()
        assert _run(monkeypatch, disk, forward) is None
        with monkeypatch.context() as patch:
            ended = not _dies(patch, disk, inverse, at)
        snap = txn.snapshot()
        mine = {_other(t.a / name) for name in (DB, LOG) if (t.a / name).exists()}
        hers += len(mine) == 2
        for tries in range(8):
            if (told := _again(monkeypatch, disk, t, snap, txn.staging)) is None:
                break
            named = _named(told)
            if os.path.lexists(named):
                assert named != t.a / DB or named.read_bytes() != was, (at, told)
            else:  # the log from before fits nothing that is there any more
                assert "it belongs to" in told, (at, told)
                named = Path(told.split("the file from before is ")[1].split(" (")[0])
            os.rename(named, t.tmp / f"away{tries}")
        else:
            raise AssertionError((at, told))
        there = {p.read_bytes() for p in (*t.tmp.glob("away*"), t.a / DB, t.a / LOG) if p.exists()}
        assert mine <= there, at
        shutil.rmtree(t.tmp)
    assert at > 5 and hers > 5


@no_fork
@pytest.mark.parametrize("unreadable", [False, True], ids=["changed", "cannot be read"])
def test_the_log_from_before_does_not_go_to_a_database_somebody_changed(trip, tmp_path, monkeypatch, unreadable):  # noqa: F811
    """The undo died when the database from before was at its place and its log not yet. The user has changed the one,
    with its size, its time and its inode as they were, and removed the other. One that is only not readable is still
    the one from before."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    here = {DB: "db, log"}
    way, at, ended, found = _Kinds(trip, tmp_path, FOLDER, False, here, here), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        db, log, was = t.a / DB, t.a / LOG, (t.a / DB).read_bytes()
        txn = t.prepare_back()
        ((_, forward, inverse),) = txn.commit_steps()
        assert _run(monkeypatch, ONE, forward) is None
        with monkeypatch.context() as patch:
            ended = not _dies(patch, ONE, inverse, at)
        (state,) = [item["state"] for item in txn.snapshot()["items"]]
        slots = {Path(final): Path(slot) for final, slot in state["backups"]}
        if db.exists() and db.read_bytes() == was and not slots[db].exists() and slots[log].exists():
            log.unlink(missing_ok=True)
            if unreadable:
                assert _back(monkeypatch, ONE, t, txn, db) == (None, "") and _files(t) == way.before, at
            else:
                _write(db, was[:-1] + bytes([was[-1] ^ 1]), db.stat())
                mine = db.read_bytes()
                told, _ = _back(monkeypatch, ONE, t, txn)
                assert told is not None and f"(it belongs to {db} as that was before: " in told, (at, told)
                assert not log.exists() and str(slots[log]) in told, (at, told)
                os.rename(slots[log], t.tmp / "moved")
                assert _back(monkeypatch, ONE, t, txn) == (None, "") and db.read_bytes() == mine, at
                assert not log.exists(), at
            found += 1
        shutil.rmtree(t.tmp)
    assert found


def test_a_database_of_which_nobody_noted_what_was_in_it_is_known_by_its_stamp(trip, tmp_path, monkeypatch):  # noqa: F811
    """Only its log came back changed. The log from before goes back beside it."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db, log"}, {LOG: "there\n"}).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None and _files(t) != before
    snap = txn.snapshot()
    (state,) = [item["state"] for item in snap["items"]]
    assert [Path(final) for final, *_ in state["partners"]] == [t.a / DB] and state["fingerprint"]["files"].pop(DB)
    assert _again(monkeypatch, ONE, t, snap, txn.staging) is None and _files(t) == before


@pytest.mark.parametrize("asked", [True, False], ids=["both moved", "only the database"])
@pytest.mark.parametrize("arrived", [True, False], ids=["it came", "it was away"])
def test_the_message_names_the_log_beside_the_database(trip, tmp_path, monkeypatch, asked, arrived):  # noqa: F811
    """With only the database away, the log looks like one a program has begun with the version from before
    (``_of_before``). That one lies beside it then, and the message names the log, that has to go."""
    here = {DB: "db, log"}
    t = _Kinds(trip, tmp_path, FOLDER, False, here, here).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None
    db, log = t.a / DB, t.a / LOG
    if arrived:
        db.write_bytes(db.read_bytes() + b"more")
        log.write_bytes(b"mine")
    else:
        _other(db)
        _other(log)
    told = _run(monkeypatch, ONE, inverse) or ""
    assert told.startswith(f"{db} was changed after" if arrived else f"{db} "), told
    assert f"it stays, with {log} beside it (move both away, then try again), and the files from before are" in told
    os.rename(db, t.tmp / "mine.db")
    if not asked:
        told = _run(monkeypatch, ONE, inverse) or ""
        assert told.startswith(f"{log} is not the file") or told.startswith(f"{log} was changed after"), told
        assert "beside it" not in told and "move both" not in told, told
        assert db.exists()
    os.rename(log, t.tmp / "mine.db-wal")
    assert _run(monkeypatch, ONE, inverse) is None and _files(t) == before


def test_a_file_that_a_program_is_at_work_with_is_not_beside_itself(tmp_path):
    """A rollback journal is its own partner (``companions.beside``)."""
    log = tmp_path / "app.db-journal"
    log.write_text("mine")
    assert filetree._what_stays(log, log, arrived=False) == f"{log} is not the file the handover knows; it stays"


def _shut(patch, *paths: Path) -> None:
    """These cannot be read, by root neither."""

    def asks(real):
        def look(path, *args, **kwargs):
            if Path(os.fsdecode(path)) in paths:
                raise PermissionError(13, "Permission denied", os.fsdecode(path))
            return real(path, *args, **kwargs)

        return look

    patch.setattr(filetree, "sha256_file", asks(filetree.sha256_file))
    patch.setattr(exchange.shutil, "copy2", asks(shutil.copy2))
    for module in (exchange, companions):
        patch.setattr(module, "open", asks(open), raising=False)


BEFORE = {"d/f": "here\n", DB: "db, log", "d/y.db": "db"}
CAME = {"d/f": "there\n", DB: "db, log", "d/y.db": "db, log", "d/new.txt": "new\n", NEW: "db, log"}


def _came(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    t = _Kinds(trip, tmp_path, FOLDER, False, BEFORE, CAME).ready(1)
    before = _files(t)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, disk, forward) is None
    return t, txn, before


def _back(monkeypatch, disk, t, txn, *shut: Path) -> tuple[str | None, str]:
    """One try to take it back: what stops it, and what it warns of."""
    now = _resumed(t, txn.snapshot(), txn.staging)
    ((_, _, inverse),) = now.commit_steps()
    with monkeypatch.context() as patch:
        _shut(patch, *shut)
        return _run(patch, disk, inverse), "; ".join(now.warnings)


def _asks_for(monkeypatch, disk, t, txn, *shut: Path) -> str:
    """The same of a try that stops: the file it names in ``details``."""
    ((_, _, inverse),) = _resumed(t, txn.snapshot(), txn.staging).commit_steps()
    with monkeypatch.context() as patch, pytest.raises(ConflictError) as err:
        DISKS.get(disk, lambda patch: None)(patch)
        _shut(patch, *shut)
        inverse()
    assert err.value.details["needs_attention"] is True
    return err.value.details["path"]


@pytest.mark.parametrize("then", ["made readable", "moved away"])
@pytest.mark.parametrize("name", ["d/f", DB, LOG, "d/y.db", "d/y.db-wal"])
@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_one_that_cannot_be_read_holds_up_its_own_place(trip, tmp_path, monkeypatch, disk, name, then):  # noqa: F811
    """It arrived in the place of another one, or belongs to a database that did. The rest goes back."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, disk)
    path = t.a / name
    data = path.read_bytes()
    for _ in range(2):
        assert _asks_for(monkeypatch, disk, t, txn, path) == str(path)[:300]
        told, _ = _back(monkeypatch, disk, t, txn, path)
        assert told is not None and told.startswith(f"{path} cannot be read, so nothing shows that it is still"), told
        assert "it stays" in told and "(make it readable or move it away, then try again)" in told, told
        assert " from before " in told and path.read_bytes() == data, told
        own = {f.encode() for f in (name, name.removesuffix("-wal"), name.removesuffix("-wal") + "-wal")}
        now = _files(t)
        assert {f: now.get(f) for f in before.keys() - own} == {f: before[f] for f in before.keys() - own}, told
        assert not {b"d/new.txt", NEW.encode(), NEW_LOG.encode()} & now.keys()
    if then == "moved away":
        os.rename(path, t.tmp / "moved")
        assert (t.tmp / "moved").read_bytes() == data
    told, warned = _back(monkeypatch, disk, t, txn)
    if disk == NONE and then == "moved away" and name in (DB, "d/y.db"):  # its log is a copy, and alone shows nothing
        assert told is not None and _named(told) == t.a / f"{name}-wal" and "it stays" in told, told
        os.rename(_named(told), t.tmp / "moved-wal")
        told, warned = _back(monkeypatch, disk, t, txn)
    assert told is None and not warned and _files(t) == before, told


@pytest.mark.parametrize("disk", [ONE, NONE])
def test_a_log_from_here_that_goes_along_and_cannot_be_read(trip, tmp_path, monkeypatch, disk):  # noqa: F811
    """It was the same on both sides. Nothing shows that it still is. With its database away nobody asks any more, but
    without second names it would have to be copied. To move the log away would not help."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {DB: "db, log"}, {}).ready(1)
    db, log, before = t.a / DB, t.a / LOG, _files(t)
    _other(t.b / DB)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, disk, forward) is None and db.read_bytes() == (t.b / DB).read_bytes()
    data = log.read_bytes()
    for at in range(2 if disk == ONE else 4):
        if at > 1 and db.exists():
            os.rename(db, t.tmp / f"away{at}")
        told, _ = _back(monkeypatch, disk, t, txn, log)
        assert told is not None and told.startswith(f"{log} cannot be read (make it readable, then try again)"), told
        assert _asks_for(monkeypatch, disk, t, txn, log) == str(log)[:300]
        assert log.read_bytes() == data
    if disk == ONE:
        os.rename(db, t.tmp / "away")
    assert _back(monkeypatch, disk, t, txn, *([log] if disk == ONE else [])) == (None, "") and _files(t) == before


def test_another_error_of_the_disk_is_still_one(trip, tmp_path, monkeypatch):  # noqa: F811
    t, txn, _ = _came(trip, tmp_path, monkeypatch, ONE)

    def take(parts):
        raise PermissionError(errno.EPERM, "Operation not permitted", str(t.a / DB))

    monkeypatch.setattr(exchange, "take", take)
    with pytest.raises(PermissionError):
        _back(monkeypatch, ONE, t, txn)


@pytest.mark.parametrize("name", ["d/new.txt", NEW, NEW_LOG])
@pytest.mark.parametrize("disk", [ONE, NONE, TWO])
def test_a_new_one_that_cannot_be_read_stays_and_is_named(trip, tmp_path, monkeypatch, disk, name):  # noqa: F811
    """There is nothing to put back in its place, so the undo ends. A database and its log stay together."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, disk)
    path, rest = t.a / name, {NEW: NEW_LOG, NEW_LOG: NEW}.get(name)
    stay = {f.encode() for f in (name, rest) if f}
    was = {f: what for f, what in _files(t).items() if f in stay}
    told, warned = _back(monkeypatch, disk, t, txn, path)
    assert told is None and _files(t) == before | was, told
    also = f", and so does {t.a / rest}" if rest else ""
    assert (
        f"{path} cannot be read, so nothing shows that it is still what came with the return: it stays{also} "
        "(delete it if you do not want it)"
    ) in warned, warned


@no_fork
@pytest.mark.parametrize("what", ["the log", "a database of the user"])
def test_stopped_when_the_log_was_there_and_its_database_was_not(trip, tmp_path, monkeypatch, what):  # noqa: F811
    """On a disk without second names. ``the log`` cannot be read: only its staged name beside it and the list of
    places show whose that copy is, and the undo ends both. That it can be read again would not be enough, so the
    message does not say so. Or the user puts his copy of the database there, and that one cannot be read: the log
    stays."""
    monkeypatch.setattr(test_programs_that_stay, "EVERY", True)
    here = {DB: "db, log"}
    way, at, ended, found = _Kinds(trip, tmp_path, FOLDER, False, here, here), 0, False, 0
    while not ended:
        at += 1
        t = way.ready(at)
        txn = t.prepare_back()
        ((_, forward, _),) = txn.commit_steps()
        with monkeypatch.context() as patch:
            ended = not _dies(patch, NONE, forward, at)
        db, log = t.a / DB, t.a / LOG
        came = (t.b / LOG).read_bytes()
        if log.exists() and not db.exists() and log.read_bytes() == came:
            if user := what != "the log":
                shutil.copy2(t.b / DB, db)
            told, _ = _back(monkeypatch, NONE, t, txn, db if user else log)
            assert told is not None and told.startswith(f"{db if user else log} cannot be read"), (at, told)
            assert "it stays (move it away, then try again)" in told and log.read_bytes() == came, (at, told)
            for _ in range(2):  # his copy, then the log
                if db.exists() or log.exists():
                    os.rename(db if db.exists() else log, t.tmp / "moved")
            assert _back(monkeypatch, NONE, t, txn) == (None, "") and _files(t) == way.before, at
            found += 1
        shutil.rmtree(t.tmp)
    assert found


def test_one_that_cannot_be_read_and_has_no_backup_stays_and_is_named(trip, tmp_path, monkeypatch):  # noqa: F811
    t, txn, _ = _came(trip, tmp_path, monkeypatch, ONE)
    path = t.a / "d/f"
    (state,) = [item["state"] for item in txn.snapshot()["items"]]
    os.unlink(dict(state["backups"])[str(path)])
    told, warned = _back(monkeypatch, ONE, t, txn, path)
    assert told is None and path.read_text() == "there\n" and f"{path} cannot be read" in warned, warned


@pytest.mark.parametrize("what", ["cannot be read", "a link"])
def test_what_somebody_puts_there_is_told_apart(trip, tmp_path, monkeypatch, what):  # noqa: F811
    """A link is not a file that cannot be read."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, ONE)
    path = t.a / "d/f"
    path.unlink()
    if what == "a link":
        (t.tmp / "mine").write_text("mine\n")
        path.symlink_to(t.tmp / "mine")
        told, _ = _back(monkeypatch, ONE, t, txn)
        assert told is not None and told.startswith(f"{path} was changed after the handover had put it there"), told
    else:
        path.write_text("something of mine\n")
        told, _ = _back(monkeypatch, ONE, t, txn, path)
        text = f"{path} cannot be read; it stays (move it away, then try again), and the file from before is"
        assert told is not None and told.startswith(text), told
    path.unlink()
    assert _back(monkeypatch, ONE, t, txn) == (None, "") and _files(t) == before


def test_one_that_cannot_be_read_is_not_in_the_project_any_more(trip, tmp_path, monkeypatch):  # noqa: F811
    """Its folder was moved, and a link has the place of that one: the message asks for that, as for any other file."""
    t = _Kinds(trip, tmp_path, FOLDER, False, {}, {"e/new.txt": "new\n"}).ready(1)
    txn = t.prepare_back()
    ((_, forward, _),) = txn.commit_steps()
    assert _run(monkeypatch, ONE, forward) is None
    os.rename(t.a / "e", t.tmp / "moved")
    (t.a / "e").symlink_to(t.tmp / "moved")
    told, _ = _back(monkeypatch, ONE, t, txn, t.a / "e/new.txt")
    assert told is not None and f"{t.a / 'e'} has the place of a folder (move it away, then try again)" in told, told
    assert (t.tmp / "moved/new.txt").read_text() == "new\n"


def test_a_new_one_that_cannot_be_read_does_not_hold_up_another(trip, tmp_path, monkeypatch):  # noqa: F811
    """The undo stops at a file somebody has changed: it asks for that one only, and names the other."""
    t, txn, _ = _came(trip, tmp_path, monkeypatch, ONE)
    path, new = t.a / "d/f", t.a / "d/new.txt"
    path.write_text("something of mine\n")
    told, _ = _back(monkeypatch, ONE, t, txn, new)
    assert told is not None and told.startswith(f"{path} was changed after the handover had put it there"), told
    assert f"{new} cannot be read" in told and "it stays (delete it if you do not want it)" in told, told


@pytest.mark.parametrize("name", [NEW, DB])
@pytest.mark.parametrize("disk", [ONE, NONE])
def test_a_log_stays_beside_a_database_of_the_user_that_cannot_be_read(
    trip,  # noqa: F811
    tmp_path,
    monkeypatch,
    disk,
    name,
):
    """He has put a copy in the place of the one that came. Whether it is like that one nobody can say, and it may need
    the log."""
    t, txn, before = _came(trip, tmp_path, monkeypatch, disk)
    db, log = t.a / name, t.a / f"{name}-wal"
    was = log.read_bytes()
    shutil.copy2(db, t.tmp / "copy")
    os.replace(t.tmp / "copy", db)
    told, warned = _back(monkeypatch, disk, t, txn, db)
    assert db.exists() and log.read_bytes() == was and str(db) in f"{told}{warned}", told
    assert (told is None and str(log) in warned and before.items() <= _files(t).items()) or name == DB, warned


@pytest.mark.parametrize("name", ["whole", "place", "half"])
def test_half_a_copy_beside_a_file_that_cannot_be_read_stays(tmp_path, monkeypatch, name):
    """Nothing shows what it is the beginning of."""
    place, slot = tmp_path / "app.db", tmp_path / "slot"
    half = tmp_path / ".app.db.ctxh-part"
    (slot if name == "whole" else place).write_bytes(b"a database\n")
    half.write_bytes(b"a data")
    part = exchange.Part(b"app.db", os.fsencode(place), os.fsencode(slot))
    shut = {"whole": slot, "place": place, "half": half}[name]
    with monkeypatch.context() as patch:
        _shut(patch, shut)
        assert exchange.tidy([part]) == [os.fsencode(half)] and half.exists()
    assert exchange.tidy([part]) == [] and not half.exists()
