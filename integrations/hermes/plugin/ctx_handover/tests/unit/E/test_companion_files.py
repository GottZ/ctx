"""What lies beside a file here and belongs to it: a database and the log its program keeps next to it (0.1.12).

The log is ignored almost everywhere, so it does not travel and the other machine never sees it. A return that puts
another version of the database beside it, or takes the database away, destroys what was written last or the whole
database. Before a return replaces, removes or adds a file it therefore looks at the disk for such a partner that did
not come from the other machine, and the project goes to a new folder. The databases here are real ones.
"""

from __future__ import annotations

import contextlib
import os
import shutil
import sqlite3
from pathlib import Path

import pytest

from ctx_handover.engine import companions, filetree
from ctx_handover.engine.errors import ConflictError, HandoverError
from ctx_handover.engine.model import DestMode, ItemKind, TargetDecision
from ctx_handover.engine.paths import PlatformRules
from ctx_handover.tests.fakes.repo_builder import RepoBuilder, tree_digest
from ctx_handover.tests.unit.E._support import make_cfg
from ctx_handover.tests.unit.E.test_held_back_returns import _with_rules
from ctx_handover.tests.unit.E.test_return_keeps import Trip, _assess, _item, _resumed, trip  # noqa: F401 (fixture)

NO_CASE = PlatformRules(windows=False, case_insensitive=True)
IGNORED = "*-wal\n*-shm\n*-journal\n*.wal\n*.log\n"
KINDS = pytest.mark.parametrize("kind", [ItemKind.FILE_TREE, ItemKind.GIT_REPO], ids=["folder", "repo"])


@pytest.fixture
def programs():
    """Connections that stay open until the test is over, as those of a running program."""
    opened: list[sqlite3.Connection] = []
    yield opened
    for con in opened:
        con.close()


def _connect(path: Path, journal: str) -> sqlite3.Connection:
    path.parent.mkdir(parents=True, exist_ok=True)
    con = sqlite3.connect(path, isolation_level=None)
    con.execute(f"pragma journal_mode={journal}")
    con.execute("pragma wal_autocheckpoint=0")
    con.execute("create table if not exists t(id integer primary key, text)")
    return con


def _add(con: sqlite3.Connection, first: int, count: int, text: str) -> None:
    con.execute("begin")
    con.executemany(
        "insert into t values(?, ?)", [(n, f"{text} {n} " + "x" * 200) for n in range(first, first + count)]
    )
    con.execute("commit")


def _with_log(path: Path, text: str = "here") -> sqlite3.Connection:
    """400 rows in the database, 200 more in its write-ahead log only; the program has it open."""
    con = _connect(path, "wal")
    _add(con, 0, 400, text)
    con.execute("pragma wal_checkpoint(truncate)")
    _add(con, 400, 200, text)
    assert Path(f"{path}-wal").stat().st_size > 0
    return con


def _in_a_transaction(path: Path) -> sqlite3.Connection:
    """600 rows and a transaction that has written to the database already: the journal has what was there before."""
    con = _connect(path, "delete")
    _add(con, 0, 600, "here")
    con.execute("pragma cache_size=5")
    con.execute("begin immediate")
    con.execute("update t set text = 'half done'")
    assert Path(f"{path}-journal").read_bytes()[:1] == b"\xd9"
    return con


def _begun(path: Path, journal: str = "delete") -> sqlite3.Connection:
    """600 rows and a transaction that has written nothing to the database yet. SQLite puts the magic number into the
    journal only when it syncs it: until then it begins with zeros, as one does that is over."""
    con = _connect(path, journal)
    if not con.execute("select count(*) from t").fetchone()[0]:
        _add(con, 0, 600, "here")
    con.execute("begin immediate")
    con.execute("update t set text = 'typed' where id = 1")
    head = Path(f"{path}-journal").read_bytes()[:28]
    assert head[:12] == bytes(12) and head.strip(b"\0")
    return con


def _edit(path: Path) -> None:
    """The program there: other rows, the database closed again."""
    con = sqlite3.connect(path, isolation_level=None)
    con.execute("delete from t where id % 3 = 0")
    con.execute("create table there(id integer primary key, text)")
    con.executemany("insert into there values(?, ?)", [(n, "there " + "y" * 300) for n in range(500)])
    con.execute("vacuum")
    con.close()
    assert not Path(f"{path}-wal").exists()


def _anew(path: Path) -> None:
    path.unlink()
    con = _connect(path, "delete")
    _add(con, 0, 900, "there")
    con.close()


ACTS = {"edited": _edit, "written anew": _anew, "deleted": Path.unlink, "unchanged": None}


def _rows(path: Path, tmp: Path) -> set:
    """What a program reads when it opens the database after a restart (a copy: the one here stays as it is)."""
    where = tmp / f"read{len(list(tmp.glob('read*')))}"
    where.mkdir()
    for end in ("", "-wal", "-journal"):
        if os.path.lexists(f"{path}{end}"):
            shutil.copy2(f"{path}{end}", where / f"copy.db{end}")
    con = sqlite3.connect(where / "copy.db")
    try:
        assert con.execute("pragma integrity_check").fetchall() == [("ok",)]
        return set(con.execute("select id, text from t"))
    finally:
        con.close()


def _files(folder: Path, texts: dict[str, str]) -> None:
    folder.mkdir(parents=True, exist_ok=True)
    for name, text in texts.items():
        (folder / name).write_text(text)


def _digest(root: Path) -> dict[str, tuple[str, str]]:
    return {os.fsdecode(rel): what for rel, what in tree_digest(root, exclude=(b".git",)).items()}


def _project(make, kind: ItemKind, *, ignored: str = IGNORED) -> Trip:
    """A's folder, not handed over yet: ``w.txt`` and an ignore file (committed in a repository)."""
    t = make(kind)
    t.a.mkdir()
    (t.a / ".gitignore").write_text(ignored)
    (t.a / "w.txt").write_text("one\n")
    if kind is ItemKind.GIT_REPO:
        t.ra = RepoBuilder.init(t.a)
        t.ra.commit_all("one")
    return t


def _stays(t: Trip, name: str) -> None:
    """The copy went to a new folder, A's folder is as it was, and the message names the partner."""
    before = _digest(t.a)
    assert t.back() != t.a, t.warnings
    assert _digest(t.a) == before
    assert any("new folder instead" in w and name in w for w in t.warnings), t.warnings


# -- SQLite -----------------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("there", ACTS)
@pytest.mark.parametrize("tracked", [False, True], ids=["untracked", "tracked"])
@pytest.mark.parametrize("make_db", [_with_log, _in_a_transaction, _begun], ids=["wal", "journal", "journal begun"])
@KINDS
def test_a_database_keeps_every_row_that_was_readable_here(trip, tmp_path, programs, kind, make_db, tracked, there):  # noqa: F811
    if tracked and kind is ItemKind.FILE_TREE:
        pytest.skip("no git, nothing tracked")
    t = _project(trip, kind)
    programs.append(make_db(t.a / "data/app.db"))
    if tracked:
        t.ra.commit_all("the database")
    before = _rows(t.a / "data/app.db", tmp_path)
    assert len(before) == 600
    t.go()
    assert not list(t.b.glob("data/app.db-*")), "the log did not travel"
    (t.b / "w.txt").write_text("edited there\n")
    act = ACTS[there]
    if act is _edit and make_db is _in_a_transaction:
        act = _anew  # what arrived there is half a transaction
    if act is None:
        assert t.back() == t.a, t.warnings
        assert (t.a / "w.txt").read_text() == "edited there\n"
    else:
        act(t.b / "data/app.db")
        _stays(t, f"data/app.db-{'wal' if make_db is _with_log else 'journal'}")
    assert _rows(t.a / "data/app.db", tmp_path) >= before


@pytest.mark.parametrize("there", ["edited", "deleted", "unchanged"])
@pytest.mark.parametrize("tracked", [False, True], ids=["untracked", "tracked"])
def test_a_log_that_was_written_after_the_handover_counts_too(trip, tmp_path, programs, tracked, there):  # noqa: F811
    """git ignores it, so the repository is unchanged as far as git can tell."""
    t = _project(trip, ItemKind.GIT_REPO)
    con = _with_log(t.a / "app.db")
    con.close()
    if tracked:
        t.ra.commit_all("the database")
    t.go()
    programs.append(_connect(t.a / "app.db", "wal"))
    _add(programs[0], 600, 200, "since")
    before = _rows(t.a / "app.db", tmp_path)
    assert len(before) == 800
    (t.b / "w.txt").write_text("edited there\n")
    if ACTS[there] is None:
        assert t.back() == t.a, t.warnings
    else:
        ACTS[there](t.b / "app.db")
        _stays(t, "app.db-wal")
    assert _rows(t.a / "app.db", tmp_path) >= before


def test_an_update_of_a_copy_leaves_its_database_alone_too(trip, tmp_path, programs):  # noqa: F811
    """The clean copy at B gets new commits; the program there has written to the database since."""
    t = _project(trip, ItemKind.GIT_REPO)
    _with_log(t.a / "app.db").close()
    t.ra.commit_all("the database")
    t.go()
    programs.append(_connect(t.b / "app.db", "wal"))
    _add(programs[0], 600, 100, "at B")
    before = _rows(t.b / "app.db", tmp_path)
    _edit(t.a / "app.db")
    t.ra.commit_all("another version")
    pack = t.pack(t.a, basis=t.basis(t.b))
    txn = t.txn()
    decision = TargetDecision("w0", str(t.b), DestMode.UPDATE, "map")
    txn.prepare_item(_item(t.kind, t.a), decision, pack.doc, out_row=t.row_b)
    t.commit(txn)
    assert txn.dests()[0][1] != str(t.b) and any("app.db-wal" in w for w in txn.warnings), txn.warnings
    assert _rows(t.b / "app.db", tmp_path) == before and len(before) == 700


def _left_by_a_crash(path: Path, text: str = "here") -> None:
    """The database and its log as a program leaves them that was killed."""
    path.unlink(missing_ok=True)
    con, aside = _with_log(path, text), path.parent.parent / "aside"
    aside.mkdir(exist_ok=True)
    for end in ("", "-wal"):
        shutil.copy2(f"{path}{end}", aside)
    con.close()
    for end in ("", "-wal"):
        shutil.copy2(aside / f"{path.name}{end}", f"{path}{end}")
    shutil.rmtree(aside)


@pytest.mark.parametrize("there", ["changed", "deleted"])
@KINDS
def test_both_parts_travel_and_come_back_together(trip, tmp_path, kind, there):  # noqa: F811
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    for path in t.b.glob("app.db*"):
        path.unlink()
    if there == "changed":
        _left_by_a_crash(t.b / "app.db", "there")
    assert t.back() == t.a, t.warnings
    if there == "changed":
        assert _rows(t.a / "app.db", tmp_path) == _rows(t.b / "app.db", tmp_path) and (t.a / "app.db-wal").exists()
    else:
        assert not list(t.a.glob("app.db*"))


@KINDS
def test_a_part_the_other_machine_has_and_did_not_send(trip, kind):  # noqa: F811
    """The log grew over the limit there: it stays here as it is, so its database has to stay as well."""
    t = _project(trip, kind, ignored="nothing\n")
    _files(t.a, {"sales.duckdb": "one\n", "sales.duckdb.wal": "of one\n"})
    t.go()
    _files(t.b, {"sales.duckdb": "two\n", "sales.duckdb.wal": "of two\n" * 90_000})
    t.cfg = make_cfg(t.home, t.hermes_home, max_file_bytes=500_000)
    _stays(t, "'sales.duckdb.wal' of this machine")


@KINDS
def test_a_log_that_arrives_does_not_go_beside_a_database_of_this_machine(trip, tmp_path, kind):  # noqa: F811
    t = _project(trip, kind, ignored="*.db\n")
    _with_log(t.a / "app.db").close()
    before = _rows(t.a / "app.db", tmp_path)
    t.go()
    _with_log(t.b / "app.db").close()
    (t.b / "app.db-wal").write_bytes(b"\x37\x7f\x06\x82" + b"\1" * 5000)
    _stays(t, "app.db")
    assert _rows(t.a / "app.db", tmp_path) == before


def test_git_a_log_with_changes_git_is_told_not_to_look_at(trip, tmp_path):  # noqa: F811
    t = _project(trip, ItemKind.GIT_REPO, ignored="*-shm\n")
    _with_log(t.a / "app.db").close()
    (t.a / "app.db-wal").write_bytes(b"")
    t.ra.commit_all("both")
    t.ra.run("update-index", "--assume-unchanged", "app.db-wal")
    con = _connect(t.a / "app.db", "wal")
    _add(con, 600, 100, "hidden")
    before = _rows(t.a / "app.db", tmp_path)
    t.go()
    _edit(t.b / "app.db")
    (t.b / "app.db-wal").write_bytes(b"")
    _stays(t, "app.db-wal")
    assert _rows(t.a / "app.db", tmp_path) == before and len(before) == 700
    con.close()


@pytest.mark.parametrize("journal", ["truncate", "persist"])
@KINDS
def test_a_journal_with_nothing_in_it_is_in_nobodys_way(trip, tmp_path, kind, journal):  # noqa: F811
    """These modes leave the journal beside the database for good."""
    t = _project(trip, kind)
    con = _connect(t.a / "app.db", journal)
    _add(con, 0, 600, "here")
    con.close()
    left = (t.a / "app.db-journal").read_bytes()
    assert left == b"" if journal == "truncate" else left.strip(b"\0") and not left[:28].strip(b"\0")
    t.go()
    _edit(t.b / "app.db")
    assert t.back() == t.a, t.warnings
    assert _rows(t.a / "app.db", tmp_path) == _rows(t.b / "app.db", tmp_path)
    assert (t.a / "app.db-journal").read_bytes() == left


@pytest.mark.parametrize("parts", ["the journal stays here", "both travel"])
@pytest.mark.parametrize("journal", ["delete", "persist", "truncate"])
@KINDS
def test_a_program_in_the_middle_of_a_transaction_can_finish_it(trip, tmp_path, programs, kind, journal, parts):  # noqa: F811
    """What it has written is in its journal and in its memory only. Whatever took the place of the database would be
    written to, or would lose what the program says it has saved, also when the other machine had the journal too."""
    t = _project(trip, kind, ignored=IGNORED if parts == "the journal stays here" else "nothing\n")
    programs.append(_begun(t.a / "app.db", journal))
    t.go()
    _edit(t.b / "app.db")
    _stays(t, "app.db-journal")
    programs[0].execute("pragma cache_size=5")
    programs[0].execute("update t set text = text || ' and more'")  # more than it keeps in memory
    programs[0].execute("commit")
    rows = dict(_rows(t.a / "app.db", tmp_path))
    assert len(rows) == 600 and rows[1] == "typed and more"
    assert all(text.endswith(" and more") for text in rows.values())


@pytest.mark.parametrize("act", ["changed", "deleted"])
@pytest.mark.parametrize("name", ["app.db-journal", "app.db-shm"])
@KINDS
def test_a_file_a_program_works_with_is_not_replaced_on_its_own(trip, programs, kind, name, act):  # noqa: F811
    """All of it travelled, and the other machine changed only what is beside the database."""
    t = _project(trip, kind, ignored="nothing\n")
    programs.append((_begun if name == "app.db-journal" else _with_log)(t.a / "app.db"))
    t.go()
    (t.b / name).unlink()
    if act == "changed":
        (t.b / name).write_bytes(b"there")
    _stays(t, f"'{name}', and a program on this machine is at work with it")


@pytest.mark.parametrize("here", ["a journal that is over", "an index without its log", "a log without its index"])
@KINDS
def test_such_a_file_nobody_works_with_comes_back_in_place(trip, kind, here):  # noqa: F811
    t = _project(trip, kind, ignored="nothing\n")
    _files(t.a, {"other.db": "one\n", "other.db-wal": "one\n"})
    name = "app.db-journal" if here == "a journal that is over" else "app.db-shm"
    if here == "a log without its index":
        _left_by_a_crash(t.a / "app.db")
    else:
        _connect(t.a / "app.db", "delete").close()
        (t.a / name).write_bytes(b"\0" * 4096)
    t.go()
    (t.b / name).write_bytes(b"\0" * 28 + b"there")
    assert t.back() == t.a, t.warnings
    assert (t.a / name).read_bytes() == b"\0" * 28 + b"there"


@KINDS
def test_an_empty_write_ahead_log_may_be_in_use(trip, tmp_path, programs, kind):  # noqa: F811
    """With ``locking_mode=exclusive`` SQLite keeps the index of the log in memory: an empty ``-wal`` and no ``-shm`` is
    all there is to see of a program in the middle of a transaction."""
    t = _project(trip, kind)
    _with_log(t.a / "app.db").close()
    t.go()
    _edit(t.b / "app.db")
    con = sqlite3.connect(t.a / "app.db", isolation_level=None)
    programs.append(con)
    con.execute("pragma locking_mode=exclusive")
    con.execute("begin immediate")
    con.execute("insert into t values(5000, 'typed')")
    assert (t.a / "app.db-wal").stat().st_size == 0 and not (t.a / "app.db-shm").exists()
    _stays(t, "app.db-wal")
    con.execute("commit")
    assert len(_rows(t.a / "app.db", tmp_path)) == 601


@KINDS
def test_a_journal_nobody_can_read_counts(trip, monkeypatch, kind):  # noqa: F811
    t = _project(trip, kind)
    _files(t.a, {"app.db": "one\n", "app.db-journal": ""})
    t.go()
    (t.b / "app.db").write_text("two\n")
    _unreadable(monkeypatch, "app.db-journal")
    _stays(t, "app.db-journal")


def _unreadable(monkeypatch, *names: str) -> None:
    """For ``companions`` only, and for root as well."""

    def locked(path, *args, **kwargs):
        if os.path.basename(os.fsdecode(path)) in names:
            raise PermissionError(13, "Permission denied", path)
        return open(path, *args, **kwargs)

    monkeypatch.setattr(companions, "open", locked, raising=False)


@pytest.mark.parametrize("ci", [True, False], ids=["by the rules", "a disk nobody knows"])
@KINDS
def test_the_partner_in_other_letters(trip, kind, ci):  # noqa: F811
    t = _project(trip, kind)
    _files(t.a, {"app.db": "one\n", "App.DB-wal": "only here\n"})
    t.go()
    (t.b / "app.db").write_text("two\n")
    _stays(_with_rules(t, NO_CASE) if ci else t, "App.DB-wal")


@pytest.mark.parametrize("tracked", [False, True], ids=["untracked", "tracked"])
@KINDS
def test_a_database_sent_in_the_middle_of_a_transaction_replaces_nothing(trip, tmp_path, programs, kind, tracked):  # noqa: F811
    """What arrives cannot be read without the journal that stayed there."""
    if tracked and kind is ItemKind.FILE_TREE:
        pytest.skip("no git, nothing tracked")
    t = _project(trip, kind)
    _with_log(t.a / "data/app.db").close()
    if tracked:
        t.ra.commit_all("the database")
    before = _rows(t.a / "data/app.db", tmp_path)
    t.go()
    (t.b / "data/app.db").unlink()
    programs.append(_in_a_transaction(t.b / "data/app.db"))
    assert t.back() != t.a
    assert any("'data/app.db' half written" in w for w in t.warnings), t.warnings
    assert _rows(t.a / "data/app.db", tmp_path) == before
    programs[0].execute("rollback")


def _alone(path: Path, tmp: Path) -> bool:
    """Can the database be read without its log?"""
    try:
        return bool(_rows(Path(shutil.copy2(path, tmp / "alone.db")), tmp))
    except (sqlite3.DatabaseError, AssertionError):
        return False


@pytest.mark.parametrize("copied", ["a part", "nothing", "all"])
@KINDS
def test_a_write_ahead_log_that_stayed_there(trip, tmp_path, programs, kind, copied):  # noqa: F811
    """A checkpoint stops where a reader stands: the database there is made of two versions then, and only its log puts
    it right. When nothing or all of the log is in the database, that is a version of its own."""
    t = _project(trip, kind)
    _with_log(t.a / "app.db").close()
    before = _rows(t.a / "app.db", tmp_path)
    t.go()
    there = _connect(t.b / "app.db", "wal")
    programs.append(there)
    if copied == "nothing":  # of the log as it is now
        _add(there, 900, 5, "there")
        there.execute("pragma wal_checkpoint(truncate)")
    n, half = 1000, False
    for start in range(0, 500, 9):
        reader = sqlite3.connect(t.b / "app.db", isolation_level=None)
        programs.append(reader)
        there.execute("delete from t where id between ? and ?", (start, start + 90))
        if copied == "a part":
            reader.execute("begin")
            reader.execute("select count(*) from t").fetchone()
        n += 40
        _add(there, n, 5, "there")
        if copied != "nothing":
            there.execute("pragma wal_checkpoint(passive)")
        half = not _alone(t.b / "app.db", tmp_path)
        if half or copied != "a part":
            break
        reader.execute("commit")
    assert half is (copied == "a part") and (t.b / "app.db-wal").stat().st_size
    if copied == "a part":
        assert t.back() != t.a
        assert any("'app.db' half written" in w for w in t.warnings), t.warnings
        assert _rows(t.a / "app.db", tmp_path) == before
    else:
        (t.b / "w.txt").write_text("edited there\n")
        assert t.back() == t.a, t.warnings
        assert _alone(t.a / "app.db", tmp_path)


@pytest.mark.parametrize("index", ["gone", "zeros", "too short", "not readable"])
@KINDS
def test_a_log_that_stayed_there_and_nothing_says_how_far_it_was_copied(trip, monkeypatch, kind, index):  # noqa: F811
    """The index does not outlast a power failure, and a program can do without it: then the database that arrived may
    be half written."""
    t = _project(trip, kind)
    _files(t.a, {"app.db": "one\n"})
    t.go()
    _files(t.b, {"app.db": "two\n", "app.db-wal": "copied back in part?\n"})
    if index != "gone":
        (t.b / "app.db-shm").write_bytes(b"\0" * (32768 if index == "zeros" else 40))
    if index == "not readable":
        _unreadable(monkeypatch, "app.db-shm")
    assert t.back() != t.a
    assert any("'app.db' half written" in w and "'app.db-wal'" in w for w in t.warnings), t.warnings
    assert (t.a / "app.db").read_text() == "one\n"


@pytest.mark.parametrize("log", ["app.db-wal", "app.db-journal"])
@KINDS
def test_a_log_that_stayed_there_and_cannot_be_read(trip, monkeypatch, kind, log):  # noqa: F811
    t = _project(trip, kind)
    _files(t.a, {"app.db": "one\n"})
    t.go()
    _files(t.b, {"app.db": "two\n", log: "of another user\n"})
    _unreadable(monkeypatch, log)
    assert t.back() != t.a
    assert any("'app.db' half written" in w for w in t.warnings), t.warnings


def test_the_log_that_stayed_there_in_other_letters():
    """Windows and macOS: the program named the database in other letters than the disk, and its log follows it."""
    left = {b"data/APP.DB-wal": companions.UNFINISHED, b"data/other.db-wal": "ignored"}
    companions.refuse_unfinished([b"data/other.db", b"App.db"], left, "/x", kind="dirty")
    with pytest.raises(ConflictError, match=r"'data/App\.db' half written.*'data/APP\.DB-wal'"):
        companions.refuse_unfinished([b"data/other.db", b"data/App.db"], left, "/x", kind="dirty")


@KINDS
def test_a_program_that_has_both_parts_open_goes_on_with_them(trip, tmp_path, programs, kind):  # noqa: F811
    """Nothing is ignored and all of it travelled, so nothing here is unknown there. But the program here would go on
    writing into the files that were replaced."""
    t = _project(trip, kind, ignored="nothing\n")
    programs.append(_with_log(t.a / "app.db"))
    t.go()
    for path in t.b.glob("app.db*"):
        path.unlink()
    _left_by_a_crash(t.b / "app.db", "there")
    before = _digest(t.a)
    assert t.back() != t.a
    assert _digest(t.a) == before and any("app.db-shm" in w for w in t.warnings), t.warnings
    _add(programs[0], 5000, 50, "typed since")
    assert len(_rows(t.a / "app.db", tmp_path)) == 650


def test_git_a_database_outside_of_a_sparse_checkout_stays(trip, tmp_path, programs):  # noqa: F811
    """The step took it off the disk although nobody had touched it there, and left its log behind."""
    t = _project(trip, ItemKind.GIT_REPO)
    _with_log(t.a / "big/app.db").close()
    t.ra.commit_all("two")
    t.ra.run("config", "core.sparseCheckout", "true")
    (t.a / ".git/info").mkdir(exist_ok=True)
    (t.a / ".git/info/sparse-checkout").write_text("/*\n!/big/\n")
    programs.append(_connect(t.a / "big/app.db", "wal"))
    _add(programs[0], 600, 100, "only here")
    before = _rows(t.a / "big/app.db", tmp_path)
    t.go()
    (t.b / "w.txt").write_text("edited there\n")
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    assert txn.dests()[0][1] == str(t.a), txn.warnings
    assert (t.a / "w.txt").read_text() == "edited there\n"
    assert _rows(t.a / "big/app.db", tmp_path) == before and len(before) == 700
    inverse()
    assert _rows(t.a / "big/app.db", tmp_path) == before and (t.a / "w.txt").read_text() == "one\n"


# -- other programs ---------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("end", [".wal", ".wal.checkpoint", ".wal.recovery"])
@KINDS
def test_duckdb(trip, kind, end):  # noqa: F811
    t = _project(trip, kind, ignored="*.wal*\n")
    (t.a / "sales.duckdb").write_text("one\n")
    (t.a / f"sales.duckdb{end}").write_text("only here\n")
    t.go()
    (t.b / "sales.duckdb").write_text("two\n")
    _stays(t, f"sales.duckdb{end}")


@pytest.mark.parametrize("current", ["MANIFEST-000004\n", "not readable", "release 4\n", None, "marker"])
@pytest.mark.parametrize("act", ["written", "a table deleted"])
@KINDS
def test_a_folder_that_is_a_database(trip, monkeypatch, kind, act, current):  # noqa: F811
    """LevelDB, RocksDB, Pebble: the log is ``000003.log``, and ``*.log`` is ignored in many projects. Files that only
    look like it belong to nothing."""
    t = _project(trip, kind)
    store = t.a / "cache/store"
    store.mkdir(parents=True)
    names = ["MANIFEST-000004", "000005.ldb", "000003.log", "LOG", "readme.txt"]
    for name in names:
        (store / name).write_text(f"{name} here\n")
    if current == "marker":
        (store / "marker.manifest.000001.MANIFEST-000004").write_text("")
    elif current is not None:
        (store / "CURRENT").write_text(current)
    t.go()
    assert not (t.b / "cache/store/000003.log").exists() and (t.b / "cache/store/LOG").exists()
    (t.b / "cache/store/readme.txt").write_text("edited there\n")
    if act == "written":
        (t.b / "cache/store/MANIFEST-000004").write_text("two\n")
    else:
        (t.b / "cache/store/000005.ldb").unlink()
    if current == "not readable":
        _unreadable(monkeypatch, "CURRENT")
    if current in ("MANIFEST-000004\n", "marker", "not readable"):
        _stays(t, "cache/store/000003.log")
    else:
        assert t.back() == t.a, t.warnings


@KINDS
def test_a_database_folder_whose_log_is_not_touched(trip, kind):  # noqa: F811
    t = _project(trip, kind)
    (t.a / "CURRENT").write_text("MANIFEST-000004\n")
    (t.a / "000003.log").write_text("only here\n")
    (t.a / "LOG").write_text("one\n")
    t.go()
    (t.b / "LOG").write_text("two\n")
    assert t.back() == t.a, t.warnings


@KINDS
def test_a_folder_or_a_pipe_with_such_a_name_is_no_partner(trip, kind):  # noqa: F811
    t = _project(trip, kind)
    (t.a / "app.db").write_text("one\n")
    (t.a / "app.db-wal").mkdir()
    (t.a / "app.db-wal/x").write_text("only here\n")
    t.go()
    (t.b / "app.db").write_text("two\n")
    assert t.back() == t.a, t.warnings
    assert (t.a / "app.db").read_text() == "two\n" and (t.a / "app.db-wal/x").read_text() == "only here\n"


# -- between the look and the step, and on the way back ---------------------------------------------------------------


@KINDS
def test_a_program_that_opens_the_database_while_the_copy_is_made(trip, tmp_path, programs, monkeypatch, kind):  # noqa: F811
    t = _project(trip, kind)
    _with_log(t.a / "app.db").close()
    t.go()
    _edit(t.b / "app.db")
    txn = t.prepare_back()
    programs.append(_connect(t.a / "app.db", "wal"))
    _add(programs[0], 600, 100, "since")
    before = _rows(t.a / "app.db", tmp_path)
    run = t.git.run
    monkeypatch.setattr(filetree, "_move", lambda *a, **k: pytest.fail("nothing is touched"))
    monkeypatch.setattr(
        t.git, "run", lambda a, **k: pytest.fail("nor here") if a[:2] == ["read-tree", "-u"] else run(a, **k)
    )
    with pytest.raises(ConflictError, match=r"app\.db-wal"):
        t.commit(txn)
    monkeypatch.undo()
    txn.discard()
    assert _rows(t.a / "app.db", tmp_path) == before and len(before) == 700


@pytest.mark.parametrize("parts", ["the log stays here", "both travel"])
@KINDS
def test_a_program_that_writes_while_the_files_are_moved(trip, tmp_path, programs, monkeypatch, kind, parts):  # noqa: F811
    """Between the last look and the step: what is written then belongs to the version that lay here, so that one comes
    back."""
    t = _project(trip, kind, ignored=IGNORED if parts == "the log stays here" else "*-shm\n")
    _with_log(t.a / "app.db").close()
    t.go()
    _edit(t.b / "app.db")
    (t.b / "w.txt").write_text("edited there\n")
    txn = t.prepare_back()

    def write() -> None:
        if not programs:
            programs.append(_connect(t.a / "app.db", "wal"))
            _add(programs[0], 5000, 50, "typed")

    move, run = filetree._move, t.git.run
    monkeypatch.setattr(filetree, "_move", lambda *a, **k: (write(), move(*a, **k))[1])
    monkeypatch.setattr(
        t.git, "run", lambda a, **k: (write() if a[:3] == ["read-tree", "-u", "-m"] else 0, run(a, **k))[1]
    )
    with pytest.raises(ConflictError):
        t.commit(txn)
    monkeypatch.undo()
    txn.discard()
    assert programs and {n for n, _ in _rows(t.a / "app.db", tmp_path)} >= {0, 599, 5000, 5049}
    assert (t.a / "w.txt").read_text() == "one\n"


@pytest.mark.parametrize("ended", [False, True], ids=["not over", "over while the plugin looks"])
@pytest.mark.parametrize("when", ["before the last step", "before the way back"])
@KINDS
def test_a_transaction_that_begins_after_the_look(trip, tmp_path, programs, monkeypatch, kind, when, ended):  # noqa: F811
    t = _project(trip, kind)
    con = _connect(t.a / "app.db", "delete")
    _add(con, 0, 600, "here")
    con.close()
    t.go()
    _edit(t.b / "app.db")
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    if when == "before the way back":
        forward()
        assert txn.dests()[0][1] == str(t.a), txn.warnings
    programs.append(_begun(t.a / "app.db"))
    beside = companions.beside

    def look(*args):
        found = list(beside(*args))
        if programs[0].in_transaction:
            programs[0].execute("commit")
        return found

    if ended:
        monkeypatch.setattr(companions, "beside", look)
    with pytest.raises(ConflictError, match=r"app\.db"):
        (inverse if when == "before the way back" else forward)()
    monkeypatch.undo()
    if not ended:
        programs[0].execute("commit")
    assert (1, "typed") in _rows(t.a / "app.db", tmp_path)


@pytest.mark.parametrize("since", [False, True], ids=["unchanged", "written to"])
@KINDS
def test_a_partner_that_stays_has_to_be_the_same_at_the_last_step(trip, tmp_path, kind, since):  # noqa: F811
    """Both parts travelled, the other machine changed one of them only. The step runs in another process."""
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    (t.b / "app.db").write_bytes((t.b / "app.db").read_bytes() + b"\0" * 4096)
    before = _digest(t.a)
    txn = t.prepare_back()
    again = _resumed(t, txn.snapshot(), txn.staging)
    if not since:
        t.commit(again)
        assert again.dests()[0][1] == str(t.a), again.warnings
        assert (t.a / "app.db").read_bytes() == (t.b / "app.db").read_bytes()
        return
    with open(t.a / "app.db-wal", "ab") as fh:
        fh.write(b"written since")
    with pytest.raises(ConflictError):
        t.commit(again)
    again.discard()
    now = _digest(t.a)
    assert now.pop("app.db-wal") != before.pop("app.db-wal") and now == before


@pytest.mark.parametrize("tracked", [False, True], ids=["untracked", "tracked"])
@pytest.mark.parametrize("new", [False, True], ids=["replaced", "new"])
@KINDS
def test_undoing_a_return_leaves_a_database_that_was_written_to_since(trip, tmp_path, programs, kind, new, tracked):  # noqa: F811
    """The step is over, another one of the handover fails, and a program has the database open by then: putting the old
    version beside its log, or removing it, would destroy what was just written."""
    if tracked and (new or kind is ItemKind.FILE_TREE):
        pytest.skip("nothing tracked")
    t = _project(trip, kind)
    if not new:
        _with_log(t.a / "app.db").close()
    if tracked:
        t.ra.commit_all("the database")
    t.go()
    if new:
        _with_log(t.b / "app.db").close()
    else:
        _edit(t.b / "app.db")
    (t.b / "w.txt").write_text("edited there\n")
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    assert txn.dests()[0][1] == str(t.a), txn.warnings
    programs.append(_connect(t.a / "app.db", "wal"))
    _add(programs[0], 5000, 50, "typed since")
    now = _rows(t.a / "app.db", tmp_path)
    if new or tracked:  # nothing of before to come back for, or git has it
        inverse()
    else:
        with pytest.raises(ConflictError, match=r"app\.db") as stopped:
            inverse()
        assert stopped.value.details["needs_attention"]
    assert _rows(t.a / "app.db", tmp_path) == now and {n for n, _ in now} >= {5000, 5049}
    assert (t.a / "w.txt").read_text() == "one\n", "everything else is as it was"


@KINDS
def test_undoing_a_return_with_the_log_untouched_puts_the_database_back(trip, tmp_path, kind):  # noqa: F811
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    _left_by_a_crash(t.b / "app.db", "there")
    before = _digest(t.a)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    inverse()
    assert _digest(t.a) == before


@pytest.mark.parametrize("parts", ["both replaced", "only the log replaced"])
@KINDS
def test_a_log_does_not_come_back_beside_a_database_changed_since(trip, tmp_path, kind, parts):  # noqa: F811
    """The step is over and the program has closed the database again: its log is gone, and the one from before
    belongs to the version from before."""
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    if parts == "both replaced":
        _left_by_a_crash(t.b / "app.db", "there")
    else:
        (t.b / "app.db-wal").write_bytes((t.b / "app.db-wal").read_bytes() + b"\0" * 100)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    con = _connect(t.a / "app.db", "wal")
    _add(con, 5000, 50, "typed since")
    con.close()
    now = _rows(t.a / "app.db", tmp_path)
    assert len(now) == 650 and not (t.a / "app.db-wal").exists()
    if kind is ItemKind.GIT_REPO:
        with pytest.raises(HandoverError):  # git does not merge over a changed file; the next try passes over it
            inverse()
    with pytest.raises(ConflictError) as stopped:
        inverse()
    assert stopped.value.details["needs_attention"]
    assert _rows(t.a / "app.db", tmp_path) == now


@KINDS
def test_undoing_a_return_leaves_a_whole_folder_that_is_a_database(trip, kind):  # noqa: F811
    """LevelDB: a program opened what arrived. It wrote a new list of its tables, and those are all needed."""
    t = _project(trip, kind)
    store = {"CURRENT": "MANIFEST-000004\n", "MANIFEST-000004": "4", "000005.ldb": "5", "000006.ldb": "6"}
    _files(t.a / "store", store)
    t.go()
    (t.b / "store/000005.ldb").unlink()
    (t.b / "store/MANIFEST-000004").unlink()
    there = {"CURRENT": "MANIFEST-000007\n", "MANIFEST-000007": "7", "000008.ldb": "8", "000006.ldb": "6 there"}
    _files(t.b / "store", there)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    since = {"CURRENT": "MANIFEST-000009\n", "MANIFEST-000009": "9", "000010.log": "typed since"}
    _files(t.a / "store", since)
    (t.a / "store/MANIFEST-000007").unlink()
    if kind is ItemKind.GIT_REPO:
        with contextlib.suppress(HandoverError):
            inverse()
    with pytest.raises(ConflictError):
        inverse()
    now = {path.name: path.read_text() for path in (t.a / "store").iterdir()}
    assert {**now, "000006.ldb": "6 there", "000008.ldb": "8", **since} == now
    assert "000005.ldb" not in now and "MANIFEST-000004" not in now


# -- a single file beside the project ---------------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("here", "arrives", "taken"),
    [
        ("notes.db", "notes.db-wal", True),
        ("notes.db-journal", "notes.db", True),
        ("notes.db", "other.db-wal", False),
        ("CURRENT", "000003.log", True),
    ],
)
def test_a_single_file_does_not_go_beside_its_partner(trip, here, arrives, taken):  # noqa: F811
    t = trip(ItemKind.EXTRA_FILE)
    (t.home / here).write_text("MANIFEST-000004\n")
    t.a = t.home / arrives
    found = _assess(t, None)
    assert found.mode is DestMode.FRESH and (found.conflict is not None) is taken
    assert not taken or here in found.conflict.detail
