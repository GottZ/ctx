"""What lies beside a file here and belongs to it: a database and the log its program keeps next to it (0.1.12).

The log is ignored almost everywhere, so it does not travel and the other machine never sees it. A return that puts
another version of the database beside it, or takes the database away, destroys what was written last or the whole
database. Before a return replaces, removes or adds a file it therefore looks at the disk for such a partner that did
not come from the other machine, and the project goes to a new folder. The databases here are real ones.
"""

from __future__ import annotations

import contextlib
import errno
import os
import re
import shutil
import signal
import sqlite3
import stat
import subprocess
import sys
from pathlib import Path

import pytest

from ctx_handover.engine import companions, exchange, filetree, gitapply, gitpack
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
def test_a_database_whose_log_is_too_large_there_travels_without_it(trip, kind):  # noqa: F811
    """No other version of the log arrives, and none is here."""
    t = _project(trip, kind, ignored="nothing\n")
    _files(t.a, {"sales.duckdb": "one\n"})
    t.go()
    _files(t.b, {"sales.duckdb": "two\n", "sales.duckdb.wal": "of two\n" * 90_000})
    t.cfg = make_cfg(t.home, t.hermes_home, max_file_bytes=500_000)
    assert t.back() == t.a, t.warnings
    assert (t.a / "sales.duckdb").read_text() == "two\n" and not (t.a / "sales.duckdb.wal").exists()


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


def _tracked(make, tmp: Path) -> tuple[Trip, set]:
    """git tracks the database and its log, and both are as in the last commit. The rows that can be read."""
    t = _project(make, ItemKind.GIT_REPO, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.ra.commit_all("both")
    return t, _rows(t.a / "app.db", tmp)


def _write_there(b: Path, tmp: Path, there: str) -> None:
    db, log = b / "app.db", b / "app.db-wal"
    was = db.read_bytes(), log.read_bytes()
    if there == "both deleted":
        db.unlink()
        log.unlink()
    elif there == "the log was copied into it":
        with contextlib.closing(sqlite3.connect(db)) as con:
            con.execute("insert into t values(5000, 'there')")
            con.commit()
        log.unlink(missing_ok=True)
    else:
        _left_by_a_crash(db, "there")
        if there == "only the database":
            log.write_bytes(was[1])
        elif there == "only the log":
            db.write_bytes(was[0])


BOTH = ["both", "both deleted", "the log was copied into it"]


@pytest.mark.parametrize("sender", ["0.1.16", "older"])
@pytest.mark.parametrize(
    ("marked", "there"),
    [("app.db", "only the database"), ("app.db-wal", "only the log")]
    + [(name, act) for name in ("app.db", "app.db-wal") for act in BOTH],
)
def test_git_a_database_and_its_log_travel_together_or_not_at_all(trip, tmp_path, monkeypatch, marked, there, sender):  # noqa: F811
    """git is told not to look at one of them there. That one would arrive as the last commit has it, beside the other
    one as it is now: a third database, which nobody ever had."""
    t, before = _tracked(trip, tmp_path)
    t.go()
    RepoBuilder(t.b).run("update-index", "--skip-worktree", marked)
    _write_there(t.b, tmp_path, there)
    (t.b / "w.txt").write_text("two\n")
    if sender == "older":
        monkeypatch.setattr(gitpack, "_with_a_part_that_stays", lambda *a: {})
    where = t.back()
    assert _rows(t.a / "app.db", tmp_path) == before
    if sender == "older" and there in BOTH:
        assert where != t.a and re.search("the two make one database|half written", " ".join(t.warnings)), t.warnings
        return
    assert where == t.a, t.warnings
    assert (t.a / "w.txt").read_text() == "two\n" and t.ra.out("status", "--porcelain") == "M w.txt"
    if sender != "older":
        named = {entry["path"]: entry["why"] for entry in t.doc["skipped"]}
        assert named.pop(marked) == "unwatched" and set(named.values()) <= {"partner"}
        assert there not in BOTH or named.keys() | {marked} == {"app.db", "app.db-wal"}


def test_git_one_of_the_two_that_is_held_back_only_at_the_second_look(trip, tmp_path, monkeypatch):  # noqa: F811
    """git has read both by then. What it read of them is left out again, of both."""
    t, before = _tracked(trip, tmp_path)
    _left_by_a_crash(t.a / "app.db", "now")
    compute = gitpack.compute_state

    def then_somebody_marks_it(*args, **kw):
        state = compute(*args, **kw)
        t.ra.run("update-index", "--skip-worktree", "app.db")
        return state

    monkeypatch.setattr(gitpack, "compute_state", then_somebody_marks_it)
    out = t.go()
    assert _rows(t.b / "app.db", tmp_path) == before
    assert {e["path"]: e["why"] for e in out.doc["skipped"]} == {"app.db": "unwatched", "app.db-wal": "partner"}


def test_git_a_new_copy_gets_no_mixture_either(trip, tmp_path):  # noqa: F811
    t, before = _tracked(trip, tmp_path)
    t.ra.run("update-index", "--assume-unchanged", "app.db")
    _left_by_a_crash(t.a / "app.db", "later")
    t.go()
    assert _rows(t.b / "app.db", tmp_path) == before


@pytest.mark.parametrize("sender", ["0.1.16", "older"])
def test_git_both_as_a_commit_there_has_them_come_back_in_place(trip, tmp_path, monkeypatch, sender):  # noqa: F811
    """What is held back there changed after that commit, and the log did not: the two belong together."""
    t, _ = _tracked(trip, tmp_path)
    t.go()
    b = RepoBuilder(t.b)
    _left_by_a_crash(t.b / "app.db", "committed there")
    b.commit_all("there")
    committed = _rows(t.b / "app.db", tmp_path)
    b.run("update-index", "--skip-worktree", "app.db")
    (t.b / "app.db").chmod(0o755)
    if sender == "older":
        monkeypatch.setattr(gitpack, "_with_a_part_that_stays", lambda *a: {})
    assert t.back() == t.a, t.warnings
    assert _rows(t.a / "app.db", tmp_path) == committed


@pytest.mark.parametrize(("name", "log"), [("vault.kdbx", "vault.kdbx-journal"), ("big.db", "big.db-wal")])
def test_git_a_log_does_not_travel_without_its_database(trip, name, log):  # noqa: F811
    """The database is held back for its name or its size, and git tracks neither. The other one is not alone: a file
    that only begins like it."""
    t = _project(trip, ItemKind.GIT_REPO, ignored="nothing\n")
    _files(t.a, {name: "x" * 600_000, log: "what was written last\n", f"{name}.txt": "a text\n"})
    t.go(cfg=make_cfg(t.home, t.hermes_home, max_file_bytes=500_000))
    assert not (t.b / name).exists() and not (t.b / log).exists() and (t.b / f"{name}.txt").exists()
    _files(t.b, {"w.txt": "two\n"})
    assert t.back() == t.a and (t.a / log).read_text() == "what was written last\n"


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

    move, exchange = filetree._move, gitapply._exchange
    monkeypatch.setattr(filetree, "_move", lambda *a, **k: (write(), move(*a, **k))[1])
    monkeypatch.setattr(gitapply, "_exchange", lambda *a, **k: (write(), exchange(*a, **k))[1])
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
    with pytest.raises(ConflictError, match=r"app\.db") as stopped:
        (inverse if when == "before the way back" else forward)()
    monkeypatch.undo()
    assert ("needs_attention" in stopped.value.details) is (when == "before the way back")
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
    if new:  # nothing of before to come back for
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


# -- which version a log belongs to -----------------------------------------------------------------------------------

_PROGRAM = """
import sqlite3, sys
con = sqlite3.connect(sys.argv[1], isolation_level=None, timeout=0)
print("open", flush=True)
for line in sys.stdin:
    try:
        con.execute(line)
        print("done", flush=True)
    except sqlite3.Error as exc:
        print("told", exc, flush=True)
con.close()
"""


class _Program:
    """A program of its own with the database open: only then do its locks tell something."""

    def __init__(self, path: Path, *lines: str):
        self.run = subprocess.Popen(  # noqa: S603 - argv list
            [sys.executable, "-c", _PROGRAM, str(path)], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True
        )
        assert self.run.stdout.readline() == "open\n"
        for line in lines:
            assert self.says(line) == "done"

    def says(self, line: str) -> str:
        self.run.stdin.write(line + "\n")
        self.run.stdin.flush()
        return self.run.stdout.readline().strip()

    def ends(self) -> None:
        if self.run.poll() is None:
            self.run.stdin.close()
            self.run.wait()
        self.run.stdout.close()

    def dies(self) -> None:
        self.run.kill()
        self.run.wait()


@pytest.fixture
def started():
    """Such programs, ended with the test."""
    running: list[_Program] = []
    yield running
    for program in running:
        program.ends()


@pytest.fixture(params=["locks", "no locks"])
def locks(request, monkeypatch):
    """``no locks``: a system that does not say which locks other programs hold (Windows, macOS)."""
    if request.param == "no locks":
        monkeypatch.setattr(companions, "locked", lambda *a, **k: False)
        monkeypatch.setattr(companions, "still_open", lambda *a, **k: False)
    elif sys.platform != "linux":
        pytest.skip("only Linux says it")
    return request.param == "locks"


@contextlib.contextmanager
def _lock_holder(path: Path):
    lock = "import fcntl, sys; f = open(sys.argv[1], 'r+'); fcntl.lockf(f, fcntl.LOCK_EX); print(flush=True); "
    argv = [sys.executable, "-c", lock + "sys.stdin.read()", str(path)]
    with subprocess.Popen(argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE) as holder:  # noqa: S603 - argv list
        holder.stdout.readline()
        yield
        holder.stdin.close()


WAL = ("pragma journal_mode=wal", "pragma wal_autocheckpoint=0")
TYPED = "insert into t values(5000, 'typed')"


def _closed_db(path: Path, journal: str = "wal") -> None:
    con = _connect(path, journal)
    _add(con, 0, 600, "here")
    con.close()


def _replaced(make, kind: ItemKind, *, ignored: str = IGNORED, journal: str = "wal") -> Trip:
    """A closed database here, another version of it on the way back."""
    t = _project(make, kind, ignored=ignored)
    _closed_db(t.a / "app.db", journal)
    t.go()
    _edit(t.b / "app.db")
    (t.b / "w.txt").write_text("edited there\n")
    return t


def _copied(make, kind: ItemKind) -> Trip:
    """The copy of a project (``t.a``), about to be updated from where it came from (``t.b``)."""
    t = _project(make, kind)
    _closed_db(t.a / "app.db")
    if kind is ItemKind.GIT_REPO:
        t.ra.run("add", "-f", "app.db")
        t.ra.commit("the database")
    t.go()
    t.a, t.b, t.row_b = t.b, t.a, t.row_b
    _edit(t.b / "app.db")
    (t.b / "w.txt").write_text("edited there\n")
    if kind is ItemKind.GIT_REPO:
        t.ra.commit_all("edited")
    return t


def _prepare_update(t: Trip):
    pack = t.pack(t.b, basis=t.basis(t.a))
    txn = t.txn()
    decision = TargetDecision("w0", str(t.a), DestMode.UPDATE, "map")
    txn.prepare_item(_item(t.kind, t.b), decision, pack.doc, out_row=t.row_b)
    return txn


def _when(monkeypatch, t: Trip, point: str, act, *, name: str = "app.db") -> None:
    """``act()`` once, at that point of the step: ``looked``: before the first database is moved; ``between``: the old
    files are away, the new ones not there yet; ``there``: the database that arrived has just been put in place, and the
    step is not over."""
    done: list[bool] = []

    def once() -> None:
        if not done:
            done.append(True)
            act()

    def before(run):
        return lambda *a, **k: (once(), run(*a, **k))[1]

    def after(run):
        def call(*a, **k):
            found = run(*a, **k)
            if (t.a / name).exists():
                once()
            return found

        return call

    if point == "looked":
        monkeypatch.setattr(exchange, "take", before(exchange.take))
    elif point == "between":  # both ask for a log then
        real = companions.strangers

        def strangers(root, paths, known, away=companions._NOTHING, *more):
            if away:
                once()
            return real(root, paths, known, away, *more)

        monkeypatch.setattr(companions, "strangers", strangers)
    else:
        monkeypatch.setattr(exchange, "put", after(exchange.put))


@pytest.mark.parametrize("journal", ["wal", "delete"])
@pytest.mark.parametrize("end", ["goes on", "killed"])
@pytest.mark.parametrize("parts", ["ignored", "travels"])
@KINDS
def test_a_program_that_opens_what_arrived_before_the_step_is_over(
    trip,  # noqa: F811
    tmp_path,
    started,
    monkeypatch,
    locks,
    kind,
    parts,
    end,
    journal,
):
    """The database that arrived is in its place, the step is not over yet, and a program opens it and writes. The log
    belongs to that version: it stays with it, and the version from before does not come back beside it."""
    t = _replaced(trip, kind, ignored=IGNORED if parts == "ignored" else "nothing\n", journal=journal)
    theirs = _rows(t.b / "app.db", tmp_path)
    txn = t.prepare_back()

    def write() -> None:
        begin = (*WAL, "begin immediate") if journal == "wal" else ("begin immediate",)
        started.append(_Program(t.a / "app.db", *begin, TYPED))
        if journal == "wal":
            assert started[-1].says("commit") == "done"
        if end == "killed":
            started[-1].dies()

    _when(monkeypatch, t, "there", write)
    t.commit(txn)
    monkeypatch.undo()
    assert started and txn.dests()[0][1] == str(t.a), txn.warnings
    if end == "goes on" and journal == "delete":
        assert started[-1].says("commit") == "done"
    typed = {(5000, "typed")} if end == "goes on" or journal == "wal" else set()
    assert _rows(t.a / "app.db", tmp_path) == theirs | typed
    assert (t.a / "w.txt").read_text() == "edited there\n" and not list(t.a.glob(".git/ctxh-*"))


OPENED = ["before the plan", "after the plan", "at the last step"]


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says who has a file open")
@pytest.mark.parametrize("mode", ["return", "update"])
@pytest.mark.parametrize("journal", ["wal", "delete"])
@pytest.mark.parametrize("when", OPENED)
@KINDS
def test_a_program_that_has_the_database_open_and_has_not_read_it(
    trip,  # noqa: F811
    tmp_path,
    started,
    monkeypatch,
    kind,
    when,
    journal,
    mode,
):
    """It holds no lock, and nothing lies beside the database. When it reads for the first time, maybe long after the
    return, it looks for the log by its name: that log would belong to the old version and lie beside the new one."""
    t = _replaced(trip, kind, journal=journal) if mode == "return" else _copied(trip, kind)
    before = _rows(t.a / "app.db", tmp_path)
    file = (t.a / "app.db").stat().st_ino
    if when == OPENED[0]:
        started.append(_Program(t.a / "app.db"))
        txn = t.prepare_back() if mode == "return" else _prepare_update(t)
        assert txn.dests()[0][1] != str(t.a) and any("at work with it" in w for w in txn.warnings), txn.warnings
        t.commit(txn)
    else:
        txn = t.prepare_back() if mode == "return" else _prepare_update(t)
        if when == OPENED[1]:
            started.append(_Program(t.a / "app.db"))
        else:
            _when(monkeypatch, t, "looked", lambda: started.append(_Program(t.a / "app.db")))
        with pytest.raises(ConflictError, match="at work with it") as stopped:
            t.commit(txn)
        monkeypatch.undo()
        assert "needs_attention" not in stopped.value.details
        txn.discard()
    if journal == "wal":
        assert started[0].says(TYPED) == "done"
    else:
        for line in ("begin", TYPED, "commit"):
            assert started[0].says(line) == "done"
    started[0].ends()
    assert _rows(t.a / "app.db", tmp_path) == before | {(5000, "typed")}
    assert (t.a / "w.txt").read_text() == "one\n" and (t.a / "app.db").stat().st_ino == file
    assert not list(t.a.glob(".git/ctxh-*")) and not list(t.a.glob(".*ctxh*"))


@pytest.mark.parametrize("parts", ["ignored", "travels"])
@pytest.mark.parametrize("ended", [False, True], ids=["goes on", "closed again"])
@KINDS
def test_a_program_that_opens_what_arrived_while_the_return_is_taken_back(
    trip,  # noqa: F811
    tmp_path,
    started,
    monkeypatch,
    kind,
    ended,
    parts,
):
    """The other direction: the inverse has looked, and then a program opens the version it is about to take away."""
    t = _replaced(trip, kind, ignored=IGNORED if parts == "ignored" else "nothing\n")
    theirs = _rows(t.b / "app.db", tmp_path)
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()

    def write() -> None:
        started.append(_Program(t.a / "app.db", *WAL, TYPED))
        if ended:
            started[0].ends()

    look, moves = filetree._opened, gitapply._exchange

    def looks(*args):
        found = look(*args)
        if not started:
            write()
        return found

    monkeypatch.setattr(filetree, "_opened", looks)
    monkeypatch.setattr(gitapply, "_exchange", lambda *a: (started or write(), moves(*a))[1])
    with pytest.raises(ConflictError, match=r"app\.db") as stopped:
        inverse()
    monkeypatch.undo()
    assert stopped.value.details["needs_attention"]
    assert _rows(t.a / "app.db", tmp_path) == theirs | {(5000, "typed")}
    assert (t.a / "w.txt").read_text() == "one\n", "everything else is as it was"


@pytest.mark.parametrize("names", ["CURRENT", "marker.manifest.000001.MANIFEST-000004"])
@KINDS
def test_a_folder_that_is_a_database_is_written_to_after_the_look(trip, monkeypatch, kind, names):  # noqa: F811
    """What tells that the folder is one is away itself when the step looks again."""
    t = _project(trip, kind)
    _files(t.a / "store", {names: "MANIFEST-000004\n", "MANIFEST-000004": "4", "000005.ldb": "5"})
    t.go()
    (t.b / "store" / names).unlink()
    (t.b / "store/MANIFEST-000004").unlink()
    _files(t.b / "store", {names.replace("004", "007"): "MANIFEST-000007\n", "MANIFEST-000007": "7"})
    txn, before = t.prepare_back(), {p.name: p.read_text() for p in (t.a / "store").iterdir() if p.name[0] != "."}
    typed = {"000008.log": "typed here"}
    _when(monkeypatch, t, "looked", lambda: _files(t.a / "store", typed))
    with pytest.raises(ConflictError, match=r"000008\.log"):
        t.commit(txn)
    monkeypatch.undo()
    txn.discard()
    assert {p.name: p.read_text() for p in (t.a / "store").iterdir()} == before | typed


@pytest.mark.parametrize("parts", ["both replaced", "only the log replaced", "only the database replaced", "deleted"])
@KINDS
def test_nobody_ever_finds_a_database_without_its_log(trip, monkeypatch, kind, parts):  # noqa: F811
    """After every single move, forward and back: the database lies there with its log, or it does not lie there."""
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    if parts == "deleted":
        (t.b / "app.db").unlink()
        (t.b / "app.db-wal").unlink()
    elif parts == "only the database replaced":
        con = _connect(t.b / "other.db", "wal")
        con.close()
        os.replace(t.b / "other.db", t.b / "app.db")
    elif parts == "both replaced":
        _left_by_a_crash(t.b / "app.db", "there")
    else:
        (t.b / "app.db-wal").write_bytes((t.b / "app.db-wal").read_bytes() + b"\0" * 100)
    whole = {
        tuple((root / f"app.db{end}").read_bytes() for end in ("", "-wal") if (root / f"app.db{end}").exists())
        for root in (t.a, t.b)
    }
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    seen: list[tuple[bytes, ...]] = []

    def watched(run):
        def call(*args, **kw):
            found = run(*args, **kw)
            if (t.a / "app.db").exists():
                files = [t.a / f"app.db{end}" for end in ("", "-wal")]
                seen.append(tuple(f.read_bytes() for f in files if f.exists()))
            else:
                seen.append(())
            return found

        return call

    for name in ("rename", "replace", "link", "unlink"):
        monkeypatch.setattr(os, name, watched(getattr(os, name)))
    for step in (forward, inverse):
        seen.clear()
        step()
        assert () in seen and set(seen) <= whole | {()}


DUCKDB = b"checksumDUCK" + bytes(4000)


@pytest.mark.parametrize("how", ["writes to it", "holds a lock on it"])
@KINDS
def test_a_program_at_work_with_the_old_file_itself(trip, monkeypatch, kind, how):  # noqa: F811
    """It keeps no log beside the file. The database is known by its first bytes."""
    if sys.platform != "linux" and how != "writes to it":
        pytest.skip("only Linux says which locks other programs hold")
    t = _project(trip, kind)
    (t.a / "sales.db").write_bytes(DUCKDB)
    t.go()
    (t.b / "sales.db").write_bytes(DUCKDB + b"there")
    txn = t.prepare_back()
    with contextlib.ExitStack() as opened:
        if how == "writes to it":
            monkeypatch.setattr(companions, "still_open", lambda *a: False)  # a system that does not say it
            old = opened.enter_context(open(t.a / "sales.db", "ab", buffering=0))
            _when(monkeypatch, t, "there", lambda: old.write(b"typed"), name="sales.db")
        else:
            _when(monkeypatch, t, "looked", lambda: opened.enter_context(_lock_holder(t.a / "sales.db")))
        with pytest.raises(ConflictError, match=r"sales\.db"):
            t.commit(txn)
        monkeypatch.undo()
    txn.discard()
    assert (t.a / "sales.db").read_bytes() == DUCKDB + (b"typed" if how == "writes to it" else b"")


@KINDS
def test_a_program_that_was_killed_with_the_new_file_open(trip, monkeypatch, kind):  # noqa: F811
    """A database that is known by its first bytes only, and nobody has it open any more: its log stays with it."""
    t = _project(trip, kind)
    (t.a / "sales.db").write_bytes(DUCKDB)
    t.go()
    (t.b / "sales.db").write_bytes(DUCKDB + b"there")
    txn = t.prepare_back()
    _when(monkeypatch, t, "there", lambda: (t.a / "sales.db.wal").write_bytes(b"typed"), name="sales.db")
    t.commit(txn)
    assert (t.a / "sales.db").read_bytes() == DUCKDB + b"there" and (t.a / "sales.db.wal").read_bytes() == b"typed"


@pytest.mark.parametrize("parts", ["both replaced", "only the log replaced"])
@KINDS
def test_undoing_a_return_when_a_program_reads_what_arrived(trip, tmp_path, started, kind, parts):  # noqa: F811
    """It has written nothing, so every file is still the one that arrived. Only the index beside them is new."""
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    if parts == "both replaced":
        _left_by_a_crash(t.b / "app.db", "there")
    else:
        (t.b / "app.db-wal").write_bytes((t.b / "app.db-wal").read_bytes() + b"\0" * 100)
    (t.b / "w.txt").write_text("edited there\n")
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    started.append(_Program(t.a / "app.db", "select count(*) from t"))
    now = _rows(t.a / "app.db", tmp_path)
    with pytest.raises(ConflictError, match=r"app\.db"):
        inverse()
    assert started[0].says(TYPED) == "done"
    assert _rows(t.a / "app.db", tmp_path) == now | {(5000, "typed")}
    assert (t.a / "w.txt").read_text() == "one\n"


class _Dies(BaseException):
    """The process is gone: nothing runs after it."""


@pytest.mark.parametrize("since", ["goes on", "killed"])
@pytest.mark.parametrize("when", ["before the new files", "after them", "at the end"])
@KINDS
def test_the_last_look_is_made_up_for_after_a_crash(trip, tmp_path, started, monkeypatch, kind, when, since):  # noqa: F811
    """The process died between moving the files and looking, and a program had written to the old version by then."""
    if since == "killed" and when != "before the new files":
        pytest.skip("nothing says any more which version the log belongs to")
    if sys.platform != "linux" and when != "before the new files":
        pytest.skip("only Linux says which version is open")
    t = _replaced(trip, kind)
    before = _rows(t.a / "app.db", tmp_path)
    txn = t.prepare_back()
    snap = txn.snapshot()
    started.append(_Program(t.a / "app.db"))
    monkeypatch.setattr(companions, "still_open", lambda *a: False)  # the step had not asked yet

    def write() -> None:
        for line in (*WAL, TYPED):
            assert started[0].says(line) == "done"

    def dies(*args, **kw) -> None:
        if when != "before the new files":
            write()
        raise _Dies

    if when == "before the new files":
        _when(monkeypatch, t, "looked", write)
    if when != "at the end":
        _when(monkeypatch, t, "between" if when == "before the new files" else "there", dies)
    elif kind is ItemKind.GIT_REPO:
        monkeypatch.setattr(gitapply, "_set_modes", dies)
    else:
        looks = iter([lambda *a: None, dies])
        monkeypatch.setattr(filetree, "_refuse_of_before", lambda *a: next(looks)(*a))
    with pytest.raises(_Dies):
        t.commit(txn)
    monkeypatch.undo()
    if since == "killed":
        started[0].dies()
    again = _resumed(t, snap, txn.staging)
    with pytest.raises(ConflictError, match=r"app\.db"):
        t.commit(again)
        t.commit(_resumed(t, snap, txn.staging))
    again.discard()
    if since == "goes on":
        started[0].ends()
    assert _rows(t.a / "app.db", tmp_path) == before | {(5000, "typed")}
    assert (t.a / "w.txt").read_text() == "one\n"


@pytest.mark.parametrize("parts", ["both replaced", "only the log replaced"])
@KINDS
def test_the_log_from_before_does_not_come_back_after_a_crash_either(trip, tmp_path, monkeypatch, kind, parts):  # noqa: F811
    """The files had been moved when the process died. A program opened what lies there, wrote and closed it: its log is
    gone. Then the handover is taken back."""
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    if parts == "both replaced":
        _left_by_a_crash(t.b / "app.db", "there")
    else:
        (t.b / "app.db-wal").write_bytes((t.b / "app.db-wal").read_bytes() + b"\0" * 100)
    txn = t.prepare_back()
    snap = txn.snapshot()

    def dies() -> None:
        raise _Dies

    _when(monkeypatch, t, "there", dies)
    with pytest.raises(_Dies):
        t.commit(txn)
    monkeypatch.undo()
    con = _connect(t.a / "app.db", "wal")
    _add(con, 5000, 50, "typed since")
    con.close()
    now = _rows(t.a / "app.db", tmp_path)
    assert len(now) == 650
    ((_, _forward, inverse),) = _resumed(t, snap, txn.staging).commit_steps()
    with pytest.raises(ConflictError, match=r"app\.db"):
        inverse()
    assert _rows(t.a / "app.db", tmp_path) == now


@KINDS
def test_undoing_a_return_leaves_a_database_that_was_made_anew(trip, tmp_path, kind):  # noqa: F811
    """The other machine deleted it, and somebody made a new one of that name after the return."""
    t = _project(trip, kind)
    _closed_db(t.a / "app.db")
    t.go()
    (t.b / "app.db").unlink()
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    con = _connect(t.a / "app.db", "wal")
    _add(con, 0, 3, "made since")
    con.close()
    now = _rows(t.a / "app.db", tmp_path)
    with pytest.raises(ConflictError, match=r"app\.db") as stopped:
        inverse()
    assert stopped.value.details["needs_attention"] and _rows(t.a / "app.db", tmp_path) == now


@pytest.mark.parametrize("end", ["edited", "closed"])
@KINDS
def test_a_part_that_changes_while_the_return_is_taken_back(trip, tmp_path, monkeypatch, kind, end):  # noqa: F811
    """Both parts arrived. After the look a program writes to the log only, or closes the database: then the log is
    gone. The database is one thing with it and stays."""
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    _left_by_a_crash(t.b / "app.db", "there")
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    con, done = sqlite3.connect(t.a / "app.db", isolation_level=None), []

    def write() -> None:
        if not done:
            done.append(True)
            if end == "closed":
                con.execute(TYPED)
                con.close()
            else:
                with open(t.a / "app.db-wal", "ab") as fh:
                    fh.write(b"\0" * 100)

    take = exchange.take
    monkeypatch.setattr(exchange, "take", lambda *a: (write(), take(*a))[1])
    with pytest.raises(ConflictError, match=r"app\.db"):
        inverse()
    monkeypatch.undo()
    con.close()
    theirs = {(n, f"there {n} " + "x" * 200) for n in range(600)}
    assert done and _rows(t.a / "app.db", tmp_path) == theirs | ({(5000, "typed")} if end == "closed" else set())


@KINDS
def test_a_program_that_wrote_after_the_comparison_and_closed_the_database(trip, tmp_path, monkeypatch, kind):  # noqa: F811
    """No log, no lock: only the file is another one than the one the step compared."""
    t = _replaced(trip, kind, journal="delete")
    before = _rows(t.a / "app.db", tmp_path)
    txn = t.prepare_back()

    def write() -> None:
        con = sqlite3.connect(t.a / "app.db", isolation_level=None)
        con.execute(TYPED)
        con.close()

    take = exchange.take
    monkeypatch.setattr(exchange, "take", lambda *a: (write(), monkeypatch.undo(), take(*a))[2])
    with pytest.raises(ConflictError):
        t.commit(txn)
    txn.discard()
    assert _rows(t.a / "app.db", tmp_path) == before | {(5000, "typed")}


@pytest.mark.parametrize("parts", ["both replaced", "only the database replaced"])
@KINDS
def test_a_program_that_wrote_to_the_log_after_the_comparison_and_was_killed(trip, tmp_path, monkeypatch, kind, parts):  # noqa: F811
    """With ``locking_mode=exclusive`` it leaves no index beside the log: only the log is another one than before."""
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    if parts == "both replaced":
        _left_by_a_crash(t.b / "app.db", "there")
    else:
        os.utime(t.b / "app.db")
        with open(t.b / "app.db", "r+b") as fh:
            fh.seek(60)  # the user version
            fh.write(b"\0\0\0\7")
    before = _rows(t.a / "app.db", tmp_path)
    txn = t.prepare_back()
    assert txn.dests()[0][1] == str(t.a), txn.warnings

    def write() -> None:
        run = _Program(t.a / "app.db", "pragma locking_mode=exclusive", "pragma wal_autocheckpoint=0", TYPED)
        run.dies()
        assert not (t.a / "app.db-shm").exists()

    _when(monkeypatch, t, "looked", write)
    with pytest.raises(ConflictError):
        t.commit(txn)
    monkeypatch.undo()
    txn.discard()
    assert _rows(t.a / "app.db", tmp_path) == before | {(5000, "typed")}


@KINDS
def test_a_database_a_program_made_in_between(trip, tmp_path, programs, monkeypatch, kind):  # noqa: F811
    """It found none and made one, with a log of its own. That one stays, and the message says where the version from
    before is."""
    t = _replaced(trip, kind)
    before = _rows(t.a / "app.db", tmp_path)
    txn = t.prepare_back()

    def make() -> None:
        programs.append(_connect(t.a / "app.db", "wal"))
        _add(programs[0], 0, 3, "made since")

    _when(monkeypatch, t, "between", make)
    with pytest.raises(ConflictError) as stopped:
        t.commit(txn)
    monkeypatch.undo()
    assert stopped.value.details["needs_attention"]
    where = re.search(r"file from before is ([^)]+)", str(stopped.value)).group(1)
    assert _rows(Path(where), tmp_path) == before
    assert len(_rows(t.a / "app.db", tmp_path)) == 3 and (t.a / "w.txt").read_text() == "one\n"


@KINDS
def test_a_file_that_appears_where_the_log_that_comes_back_goes(trip, monkeypatch, kind):  # noqa: F811
    t = _project(trip, kind, ignored="*-shm\n")
    _closed_db(t.a / "app.db")
    t.go()
    _left_by_a_crash(t.b / "app.db", "there")
    before = (t.a / "app.db").read_bytes()
    txn = t.prepare_back()
    stamps, opened, made = companions.stamps, filetree._opened, []

    def make() -> None:
        if not made:
            made.append((t.a / "app.db-wal").write_text("made here\n"))

    monkeypatch.setattr(filetree, "_opened", lambda *a: (opened(*a), make())[0])
    monkeypatch.setattr(gitapply, "_movable", lambda *a, real=gitapply._movable: (make(), real(*a))[1])
    with pytest.raises(HandoverError):
        t.commit(txn)
    monkeypatch.undo()
    assert made and stamps(t.a, [b"app.db"])
    assert (t.a / "app.db-wal").read_text() == "made here\n" and (t.a / "app.db").read_bytes() == before


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says who has a file open")
@pytest.mark.parametrize("still", [False, True], ids=["and closed", "and has it open"])
@KINDS
def test_an_empty_database_a_program_made_in_between(trip, tmp_path, started, monkeypatch, kind, still):  # noqa: F811
    """A program that makes its database when there is none, in the moment there is none. While it has the file open it
    may be about to write, and SQLite removes a log it finds beside an empty database."""
    t = _replaced(trip, kind)
    before = _rows(t.a / "app.db", tmp_path)
    txn = t.prepare_back()
    if not still:
        _when(monkeypatch, t, "between", (t.a / "app.db").touch)
        t.commit(txn)
        assert _rows(t.a / "app.db", tmp_path) == _rows(t.b / "app.db", tmp_path)
        assert (t.a / "w.txt").read_text() == "edited there\n"
        return
    _when(monkeypatch, t, "between", lambda: started.append(_Program(t.a / "app.db")))
    with pytest.raises(ConflictError) as stopped:
        t.commit(txn)
    monkeypatch.undo()
    assert stopped.value.details["needs_attention"] and (t.a / "w.txt").read_text() == "one\n"
    where = re.search(r"from before (?:is|are) ([^),]+)", str(stopped.value)).group(1)
    assert _rows(Path(where), tmp_path) == before
    assert started[0].says("create table n(x)") == "done"


@pytest.mark.parametrize("opened", [False, True], ids=["nobody", "a program opens it"])
def test_git_a_repository_on_another_disk_than_its_folder(trip, tmp_path, started, monkeypatch, opened):  # noqa: F811
    """The files cannot be moved into the folder of the repository: git replaces them, as before."""
    if opened and sys.platform != "linux":
        pytest.skip("only Linux says which version is open")
    t = _replaced(trip, ItemKind.GIT_REPO)
    txn, rename = t.prepare_back(), os.rename

    def across(src, dst, **kw):
        if b"ctxh-step" in os.fsencode(dst):
            raise OSError(errno.EXDEV, "Invalid cross-device link")
        rename(src, dst, **kw)

    look = gitapply._opened

    def looks(*args):
        if opened and not started:
            started.append(_Program(t.a / "app.db", *WAL, TYPED))
        return look(*args)

    monkeypatch.setattr(os, "rename", across)
    monkeypatch.setattr(gitapply, "_opened", looks)
    t.commit(txn)
    typed = {(5000, "typed")} if opened else set()
    assert _rows(t.a / "app.db", tmp_path) == _rows(t.b / "app.db", tmp_path) | typed
    if opened:
        return
    ((_, _forward, inverse),) = txn.commit_steps()
    inverse()
    assert len(_rows(t.a / "app.db", tmp_path)) == 600 and (t.a / "w.txt").read_text() == "one\n"


# -- a program that shows only in its locks ---------------------------------------------------------------------------


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says which locks other programs hold")
@pytest.mark.parametrize("journal", ["delete", "persist", "truncate", "wal"])
@pytest.mark.parametrize("parts", ["ignored", "travels"])
@KINDS
def test_a_program_that_keeps_the_database_to_itself(trip, tmp_path, started, kind, parts, journal):  # noqa: F811
    """``locking_mode=exclusive``, between two transactions: the journal it leaves looks like one that is over, the
    program goes on in it, and it is told that its next transaction was saved."""
    t = _project(trip, kind, ignored=IGNORED if parts == "ignored" else "nothing\n")
    _closed_db(t.a / "app.db", "delete")
    mode = ("pragma locking_mode=exclusive", f"pragma journal_mode={journal}")
    started.append(_Program(t.a / "app.db", *mode, "insert into t values(4999, 'first')"))
    t.go()
    _anew(t.b / "app.db") if journal != "wal" else (t.b / "app.db").write_bytes(b"there")
    assert t.back() != t.a
    assert any("'app.db" in w for w in t.warnings), t.warnings
    assert started[0].says(TYPED) == "done"
    started[0].ends()
    assert _rows(t.a / "app.db", tmp_path) >= {(4999, "first"), (5000, "typed")}


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says which locks other programs hold")
@pytest.mark.parametrize("since", [False, True], ids=["all along", "since the plan"])
@pytest.mark.parametrize("name", ["sales.duckdb", "store/LOCK"])
@KINDS
def test_a_lock_on_the_file_or_on_the_folder_that_is_the_database(trip, kind, name, since):  # noqa: F811
    """DuckDB locks its file as long as it is open, LevelDB and RocksDB the ``LOCK`` in theirs."""
    t = _project(trip, kind, ignored="nothing\n")
    texts = {"CURRENT": "MANIFEST-000004\n", "MANIFEST-000004": "4", "000005.ldb": "5", "LOCK": ""}
    _files(t.a / "store", texts)
    (t.a / "sales.duckdb").write_text("here\n")
    t.go()
    _files(t.b / "store", {"CURRENT": "MANIFEST-000006\n", "MANIFEST-000006": "6"})
    (t.b / "store/MANIFEST-000004").unlink()
    (t.b / "sales.duckdb").write_text("there\n")
    before = _digest(t.a)
    txn = t.prepare_back() if since else None
    with _lock_holder(t.a / name):
        if since:
            with pytest.raises(ConflictError, match="at work with it"):
                t.commit(txn)
            txn.discard()
        else:
            assert t.back() != t.a and any("at work with it" in w for w in t.warnings), t.warnings
        assert _digest(t.a) == before
    assert t.back() == t.a, t.warnings


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says who has a file open")
@KINDS
def test_a_log_that_goes_from_a_database_a_program_has_open(trip, tmp_path, started, kind):  # noqa: F811
    """It has not read anything yet: then it would not find what was written last."""
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    (t.b / "app.db-wal").unlink()
    _anew(t.b / "app.db")
    started.append(_Program(t.a / "app.db"))
    assert t.back() != t.a and any("at work with it" in w for w in t.warnings), t.warnings
    assert started[0].says(TYPED) == "done"
    assert len(_rows(t.a / "app.db", tmp_path)) == 601


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says who has a file open")
@pytest.mark.parametrize("since", [False, True], ids=["all along", "since the plan"])
@KINDS
def test_a_journal_that_arrives_for_a_database_a_program_has_open(trip, tmp_path, started, kind, since):  # noqa: F811
    """The program does nothing at the moment and holds no lock. It would find the journal of the other version by its
    name, roll it back into its own file and take it away from the one it belongs to."""
    t = _project(trip, kind, ignored="nothing\n")
    _closed_db(t.a / "app.db", "delete")
    t.go()
    (t.b / "app.db").unlink()
    con = _in_a_transaction(t.b / "app.db")
    for end in ("", "-journal"):
        shutil.copy2(t.b / f"app.db{end}", tmp_path / f"left{end}")
    con.close()
    for end in ("", "-journal"):
        shutil.copy2(tmp_path / f"left{end}", t.b / f"app.db{end}")
    before = _digest(t.a)
    txn = t.prepare_back() if since else None
    started.append(_Program(t.a / "app.db", "select count(*) from t"))
    if since:
        with pytest.raises(ConflictError, match="at work with it"):
            t.commit(txn)
        txn.discard()
    else:
        assert t.back() != t.a and any("at work with it" in w for w in t.warnings), t.warnings
    assert _digest(t.a) == before
    assert started[0].says(TYPED) == "done"
    started[0].ends()
    assert (5000, "typed") in _rows(t.a / "app.db", tmp_path)
    assert t.back() != t.a, "it changed since"


@KINDS
def test_a_program_that_can_only_read_is_in_nobodys_way(trip, tmp_path, kind):  # noqa: F811
    t = _replaced(trip, kind, journal="delete")
    with open(t.a / "app.db", "rb"):
        assert t.back() == t.a, t.warnings
    assert _rows(t.a / "app.db", tmp_path) == _rows(t.b / "app.db", tmp_path)


@KINDS
def test_a_journal_that_travelled_and_came_back_unchanged(trip, tmp_path, programs, monkeypatch, kind):  # noqa: F811
    """A program is in the middle of a transaction. The other machine has its journal too and left it alone, so what
    comes back changes only the database. Without the locks: the journal alone says it."""
    monkeypatch.setattr(companions, "locked", lambda *a, **k: False)
    t = _project(trip, kind, ignored="nothing\n")
    programs.append(_begun(t.a / "app.db"))
    t.go()
    other = tmp_path / "other.db"
    con = _connect(other, "delete")
    _add(con, 0, 900, "there")
    con.close()
    (t.b / "app.db").write_bytes(other.read_bytes())
    _stays(t, "app.db-journal")
    programs[0].execute("commit")
    assert (1, "typed") in _rows(t.a / "app.db", tmp_path)


@pytest.mark.parametrize("name", ["dev-journal", "-journal", "app.db-shm"])
@KINDS
def test_a_file_that_is_only_called_like_one(trip, kind, name):  # noqa: F811
    """No database lies beside it."""
    t = _project(trip, kind, ignored="nothing\n")
    (t.a / name).write_text("notes\n")
    (t.a / "dev").mkdir()
    t.go()
    (t.b / name).write_text("more notes\n")
    assert t.back() == t.a, t.warnings
    assert (t.a / name).read_text() == "more notes\n"


@pytest.mark.skipif(not hasattr(os, "mkfifo"), reason="no pipes")
@pytest.mark.parametrize("end", ["-shm", "-wal", "-journal"])
@pytest.mark.parametrize("what", ["pipe", "link"])
@KINDS
def test_what_lies_beside_a_database_is_read_only_when_it_is_a_file(trip, tmp_path, monkeypatch, kind, end, what):  # noqa: F811
    """A pipe would keep the plugin waiting for good, a link leads to files the handover has nothing to do with."""
    t = _project(trip, kind)
    _files(t.a, {"app.db": "x\n", "app.db-wal": "x\n"})
    path, outside = t.a / f"app.db{end}", tmp_path / "outside"
    path.unlink(missing_ok=True)
    outside.write_text("private\n")
    path.symlink_to(outside) if what == "link" else os.mkfifo(path)
    seen, real = [], os.open

    def opens(target, flags, *args, **kw):
        fd = real(target, flags | os.O_NONBLOCK, *args, **kw)
        if stat.S_ISFIFO(os.fstat(fd).st_mode) or os.path.samestat(os.fstat(fd), outside.stat()):
            seen.append((os.fsdecode(target), flags))
        return fd

    monkeypatch.setattr(companions.os, "open", opens)
    names = {f"app.db{e}".encode(): "ignored" for e in ("-wal", "-shm", "-journal")}
    waits = signal.signal(signal.SIGALRM, lambda *_: pytest.fail("it waits for the other end of a pipe"))
    signal.alarm(20)
    try:
        companions.mark_unfinished(t.a, names)
        list(companions.beside(t.a, [b"app.db"]))
        list(companions.at_work(t.a, [b"app.db", *names]))
    finally:
        signal.alarm(0)
        signal.signal(signal.SIGALRM, waits)
    assert all(flags & os.O_NONBLOCK for _, flags in seen) and (what == "pipe" or not seen)
    assert companions._begins(os.fsencode(path), 1) is None


@pytest.mark.skipif(os.name == "nt", reason="no permissions")
@pytest.mark.parametrize("swapped", ["the file", "the file after a look at it", "a folder above it"])
def test_git_permissions_go_to_the_file_and_to_nothing_a_link_leads_to(trip, tmp_path, monkeypatch, swapped):  # noqa: F811
    t = _project(trip, ItemKind.GIT_REPO)
    _files(t.a / "d", {"private.txt": "one\n"})
    (t.a / "d/private.txt").chmod(0o600)
    t.go()
    (t.b / "d/private.txt").write_text("edited there\n")
    txn = t.prepare_back()
    _files(tmp_path / "outside", {"private.txt": "of somebody else\n"})
    (tmp_path / "outside/private.txt").chmod(0o644)
    real, lstat = gitapply._set_modes, os.lstat

    def swap() -> None:
        gone = t.a / ("d" if swapped == "a folder above it" else "d/private.txt")
        gone.rename(tmp_path / "gone")
        gone.symlink_to(tmp_path / ("outside" if swapped == "a folder above it" else "outside/private.txt"))

    def between(path, *args, **kw):  # after a look at the path, if there is one
        found = lstat(path, *args, **kw)
        if os.fsencode(path).endswith(b"private.txt") and not (tmp_path / "gone").exists():
            swap()
        return found

    def modes(*args, **kw):
        if swapped == "the file after a look at it":
            monkeypatch.setattr(os, "lstat", between)
        else:
            swap()
        real(*args, **kw)
        monkeypatch.setattr(os, "lstat", lstat)

    monkeypatch.setattr(gitapply, "_set_modes", modes)
    t.commit(txn)
    assert (tmp_path / "outside/private.txt").stat().st_mode & 0o777 == 0o644


@pytest.mark.skipif(os.name == "nt", reason="no permissions")
def test_git_permissions_somebody_chose_after_a_crash_stay(trip, monkeypatch):  # noqa: F811
    t = _project(trip, ItemKind.GIT_REPO)
    _files(t.a, {"shared.txt": "one\n", "private.txt": "one\n"})
    (t.a / "shared.txt").chmod(0o664 if 0o777 & ~gitapply._umask() != 0o775 else 0o640)
    (t.a / "private.txt").chmod(0o600)
    t.go()
    _files(t.b, {"shared.txt": "two\n", "private.txt": "two\n"})
    txn = t.prepare_back()
    snap = txn.snapshot()

    def dies(*args, **kw):
        raise _Dies

    monkeypatch.setattr(gitapply, "_set_modes", dies)
    with pytest.raises(_Dies):
        t.commit(txn)
    monkeypatch.undo()
    (t.a / "shared.txt").chmod(0o400)
    t.commit(_resumed(t, snap, txn.staging))
    assert (t.a / "shared.txt").stat().st_mode & 0o777 == 0o400
    assert (t.a / "private.txt").stat().st_mode & 0o777 == 0o600


@pytest.mark.skipif(sys.platform != "linux", reason="only Linux says which version is open")
@KINDS
def test_a_program_that_reads_the_old_version_without_its_log(trip, tmp_path, started, monkeypatch, kind):  # noqa: F811
    """The step died before it could ask who has the old version open. The program goes on with that one, without what
    was only in the log, and begins another log. The old one fits nothing there any more: it stays beside a copy of its
    database."""
    t = _project(trip, kind, ignored="*-shm\n")
    _left_by_a_crash(t.a / "app.db")
    t.go()
    (t.b / "app.db-wal").unlink()
    _anew(t.b / "app.db")
    before = _rows(t.a / "app.db", tmp_path)
    txn = t.prepare_back()
    snap, said = txn.snapshot(), []
    started.append(_Program(t.a / "app.db"))

    def dies() -> None:
        said.append(started[0].says(TYPED))
        raise _Dies

    with monkeypatch.context() as patch, pytest.raises(_Dies):
        patch.setattr(companions, "still_open", lambda *a: False)
        _when(patch, t, "there", dies)
        t.commit(txn)
    assert said == ["done"]
    with pytest.raises(ConflictError) as stopped:
        t.commit(_resumed(t, snap, txn.staging))
    assert started[0].says("insert into t values(5001, 'and more')") == "done"
    started[0].ends()
    assert _rows(t.a / "app.db", tmp_path) >= {(5000, "typed"), (5001, "and more")}
    named = [Path(p) for p in re.findall(r"/[^\s,)]+", str(stopped.value).partition("from before")[2])]
    (where,) = [p for p in named if companions.is_database(p)]
    assert len(named) == 2 and _rows(where, tmp_path) == before and (t.a / "w.txt").read_text() == "one\n"


def test_what_a_program_made_under_the_name_of_a_log_stays(tmp_path):
    """Between the look and the removal. The one the name is taken from has another one."""
    folder = tmp_path / "f"
    folder.mkdir()
    log, other = folder / "app.db-wal", folder / "backup"
    log.write_text("made since\n")
    other.write_text("ours\n")
    exchange.leave(os.fsencode(log), os.fsencode(other))
    assert log.read_text() == "made since\n" and len(list(folder.iterdir())) == 2
    log.unlink()
    os.link(other, log)
    exchange.leave(os.fsencode(log), os.fsencode(other))
    assert not log.exists() and other.read_text() == "ours\n"


def test_the_parts_of_a_database_move_before_what_is_opened_first(tmp_path):
    """And they leave after it: ``exchange``."""
    last = [b"d/app.db", b"s/CURRENT", b"w.txt"]
    first = [b"d/app.db-wal", b"s/MANIFEST-000004", b"s/000005.ldb", b"x.duckdb.wal"]
    assert sorted(last + first, key=companions.order) == first + last


def test_a_new_file_in_a_database_folder_concerns_all_of_its_files(tmp_path):
    _files(tmp_path / "s", {"CURRENT": "MANIFEST-000004\n", "MANIFEST-000004": "4", "000005.ldb": "5"})
    asked = [b"s/000005.ldb", b"s/CURRENT", b"w.txt"]
    known = companions.stamps(tmp_path, asked)
    assert companions.strangers(tmp_path, asked, known) == {}
    _files(tmp_path / "s", {"000008.log": "8"})
    assert companions.strangers(tmp_path, asked, known) == dict.fromkeys(asked[:2], b"s/000008.log")


@KINDS
def test_files_that_are_only_called_like_a_database_are_not_one_thing(trip, kind):  # noqa: F811
    """``1.log`` beside ``2.log``: one was changed after the return, which is taken back; the other one goes back."""
    t = _project(trip, kind, ignored="nothing\n")
    _files(t.a, {"1.log": "one\n", "2.log": "one\n", "x.db": "text\n", "x.db-wal": "text\n"})
    t.go()
    _files(t.b, {"1.log": "two\n", "2.log": "two\n"})
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    (t.a / "1.log").write_text("edited since\n")
    with pytest.raises(HandoverError):
        inverse()
    if kind is ItemKind.GIT_REPO:  # git does not merge over a changed file; the next try passes over it
        with pytest.raises(ConflictError, match=r"1\.log"):
            inverse()
    assert (t.a / "1.log").read_text() == "edited since\n" and (t.a / "2.log").read_text() == "one\n"


@pytest.mark.parametrize("name", ["new.txt", "w.txt"])
def test_a_file_that_had_two_names_when_the_process_died(trip, monkeypatch, name):  # noqa: F811
    """It was linked into its place, and its staged name was still there. Then the return is taken back."""
    t = _project(trip, ItemKind.FILE_TREE)
    t.go()
    _files(t.b, {"new.txt": "new\n", "w.txt": "edited there\n"})
    before, txn = _digest(t.a), t.prepare_back()
    snap, swap = txn.snapshot(), filetree._swap_in

    def dies(temp: Path, final: Path) -> None:
        if final.name == name:
            os.link(temp, final)
            raise _Dies
        swap(temp, final)

    monkeypatch.setattr(filetree, "_swap_in", dies)
    with pytest.raises(_Dies):
        t.commit(txn)
    monkeypatch.undo()
    again = _resumed(t, snap, txn.staging)
    ((_, _forward, inverse),) = again.commit_steps()
    inverse()
    assert _digest(t.a) == before


def test_an_emptied_file_is_an_edit(trip):  # noqa: F811
    t = _project(trip, ItemKind.FILE_TREE)
    t.go()
    (t.b / "w.txt").write_text("edited there\n")
    ((_, forward, inverse),) = t.prepare_back().commit_steps()
    forward()
    (t.a / "w.txt").write_text("")
    with pytest.raises(ConflictError, match=r"w\.txt"):
        inverse()
    assert (t.a / "w.txt").read_text() == ""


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
