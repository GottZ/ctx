"""A folder without git that comes back and in which something was held back when it was packed (0.1.11, issue #888).

What the pack left out (``.env``, ``node_modules``, a file over the limit) was not sent to the other machine, so it
says nothing about whether that machine may update the folder: the names go into the recorded state, and what lies there
is no change. In return nothing that arrives ever takes the place of such an entry, or goes into it.
"""

from __future__ import annotations

import dataclasses
import os
import shutil
import unicodedata
from pathlib import Path

import pytest

from ctx_handover.engine import filetree, materialize
from ctx_handover.engine.errors import ConflictError
from ctx_handover.engine.model import DestMode, ItemKind, TargetDecision
from ctx_handover.engine.paths import PlatformRules
from ctx_handover.tests.fakes.repo_builder import RepoBuilder, tree_digest
from ctx_handover.tests.unit.E._support import make_cfg, windows_listings
from ctx_handover.tests.unit.E.test_return_keeps import MINE, Trip, _assess, _item, trip  # noqa: F401 (fixture)

NO_CASE = PlatformRules(windows=False, case_insensitive=True)


def _put(root: Path, rel: str, text: str = MINE) -> Path:
    path = root / rel
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)
    return path


def _start(make, *rels: str, kind: ItemKind = ItemKind.FILE_TREE, prepare=None) -> Trip:
    """A's folder with ``rels`` beside ordinary files, handed over; what A holds back is not at B."""
    t = make(kind)
    t.a.mkdir()
    if kind is ItemKind.GIT_REPO:
        repo = RepoBuilder.init(t.a)
        repo.write("w.txt", "committed\n")
        repo.commit_all("one")
    for rel in ("w.txt", "sub/d.txt", *rels):
        _put(t.a, rel)
    if prepare is not None:
        prepare(t.a)
    t.go(cfg=make_cfg(t.home, t.hermes_home, max_file_bytes=10_000))
    return t


def _digest(root: Path) -> dict[str, tuple[str, str]]:
    return {os.fsdecode(rel): what for rel, what in tree_digest(root, exclude=()).items()}


def _everything(t: Trip, folders: bool = True):
    """B sends all it has, whatever a policy or an ignore rule there would say (other settings, another version).
    ``folders``: False leaves the folders out of the manifest, they only show in the names of the files."""

    def doc(d: dict) -> dict:
        entries = []
        for path in sorted(t.b.rglob("*")):
            rel, st = path.relative_to(t.b).as_posix(), os.lstat(path)
            if path.is_symlink():
                entry = ("symlink", "120000", 0, st.st_mtime_ns, None, os.readlink(path))
            elif path.is_dir():
                if not folders:
                    continue
                entry = ("dir", "040755", 0, st.st_mtime_ns, None, None)
            else:
                entry = ("file", "100644", st.st_size, st.st_mtime_ns, None, None)
            entries.append(filetree.TreeEntry(rel, *entry))
        released = tuple(str(t.b / e.path) for e in entries if e.type == "file")
        cfg = make_cfg(t.home, t.hermes_home, include_secret=released)
        return {**d, "manifest": filetree.pack_tree(entries, t.b, t.store, cfg=cfg)}

    return doc


def _with_rules(t: Trip, rules: PlatformRules) -> Trip:
    real = t.txn

    def txn(n: int | None = None):
        made = real(n)
        made.rules = rules
        return made

    t.txn = txn
    return t


def _stays(t: Trip, name: str, **kw) -> None:
    """The copy goes to a new folder, A's folder stays as it is, and the message names what is in the way."""
    before = _digest(t.a)
    assert t.back(**kw) != t.a
    assert _digest(t.a) == before
    assert any("new folder instead" in w and name in w for w in t.warnings), t.warnings


# -- the table of the issue ----------------------------------------------------------------------------------------

BESIDE = {
    "nothing": None,
    "an ordinary file": "notes.txt",
    "a secret": ".env",
    "a secret in a folder": "sub/.env",
    "a key": "id_rsa",
    "dependencies": "node_modules/x.js",
    "build output": "build/out.bin",
    "a large file": "big.bin",
}


@pytest.mark.parametrize("kind", [ItemKind.FILE_TREE, ItemKind.GIT_REPO], ids=["folder", "repo"])
@pytest.mark.parametrize("beside", BESIDE)
def test_a_project_comes_back_to_its_place_whatever_was_held_back(trip, kind, beside):  # noqa: F811
    rel = BESIDE[beside]

    def large(root: Path) -> None:
        if rel == "big.bin":
            _put(root, rel, "x" * 20_000)

    t = _start(trip, *([rel] if rel else []), kind=kind, prepare=large)
    before = (t.a / rel).read_text() if rel else ""
    (t.b / "w.txt").write_text("edited there\n")
    assert _assess(t, t.row.state).mode is DestMode.RETURN, "the plan says so before anything moves"
    assert t.back() == t.a, t.warnings
    assert (t.a / "w.txt").read_text() == "edited there\n"
    assert not rel or (t.a / rel).read_text() == before


# -- the name counts, not what became of the entry -------------------------------------------------------------------

HELD = (".env", "sub/.env", "node_modules/x.js")


def _to_folder(a: Path) -> None:
    (a / ".env").unlink()
    _put(a, ".env/one")


def _to_file(a: Path) -> None:
    shutil.rmtree(a / "node_modules")
    _put(a, "node_modules")


def _to_link(a: Path) -> None:
    shutil.rmtree(a / "node_modules")
    os.symlink("/nowhere", a / "node_modules")


SINCE = {
    "edited": lambda a: _put(a, ".env", "NEW=1\n"),
    "a file more in the folder": lambda a: _put(a, "node_modules/y/new.js"),
    "deleted": lambda a: (a / ".env").unlink(),
    "folder deleted": lambda a: shutil.rmtree(a / "node_modules"),
    "a folder now": _to_folder,
    "a file now": _to_file,
    "a link now": _to_link,
}


@pytest.mark.parametrize("since", SINCE)
def test_what_became_of_it_here_does_not_matter(trip, since):  # noqa: F811
    t = _start(trip, *HELD)
    SINCE[since](t.a)
    (t.b / "w.txt").write_text("edited there\n")
    (t.b / "sub" / "d.txt").unlink()
    want = _digest(t.a)
    want.pop("sub/d.txt")
    want["w.txt"] = _digest(t.b)["w.txt"]
    assert t.back() == t.a, t.warnings
    assert _digest(t.a) == want


@pytest.mark.parametrize("new", ["notes.txt", "id_rsa", "sub/.env2/x", "dist/out.js", ".ENV"])
def test_what_was_not_there_when_the_folder_was_packed_is_a_change(trip, new):  # noqa: F811
    t = _start(trip, *HELD)
    _put(t.a, new)
    got = _assess(t, t.row.state)
    assert got.mode is DestMode.FRESH and f"new file {new}" in got.conflict.detail
    (t.b / "w.txt").write_text("edited there\n")
    _stays(t, new)


def test_two_round_trips(trip):  # noqa: F811
    """Each side keeps its own, the project is at its place every time; then the other machine sends once more."""
    t = _start(trip, *HELD)
    for n in range(2):
        _put(t.b, ".env", f"there {n}\n")
        _put(t.b, "node_modules/there.js", f"{n}\n")
        _put(t.b, "w.txt", f"there {n}\n")
        assert t.back() == t.a, t.warnings
        assert (t.a / "w.txt").read_text() == f"there {n}\n" and (t.a / ".env").read_text() != f"there {n}\n"
        _put(t.a, ".env", f"here {n}\n")
        _put(t.a, "w.txt", f"here {n}\n")
        assert t.forth() == t.b, t.warnings
        assert (t.b / "w.txt").read_text() == f"here {n}\n" and (t.b / ".env").read_text() == f"there {n}\n"
    _put(t.b, "w.txt", "there again\n")
    assert t.back() == t.a
    assert sorted(t.in_row.state["tree"]["held"]) == [".env", "node_modules", "sub/.env"]
    _put(t.b, "w.txt", "and once more\n")
    assert _assess(t, None, t.in_row.state).mode is DestMode.UPDATE
    doc = t.pack(t.b).doc
    txn = t.txn()
    decision = TargetDecision("w0", str(t.a), DestMode.UPDATE, "return-mapping")
    txn.prepare_item(_item(t.kind, t.b), decision, doc, out_row=t.in_row)
    t.commit(txn)
    assert txn.dests()[0][1] == str(t.a) and (t.a / "w.txt").read_text() == "and once more\n"
    assert (t.a / ".env").read_text() == "here 1\n" and (t.a / "node_modules/x.js").read_text() == MINE


# -- a state that does not know the names ------------------------------------------------------------------------


@pytest.mark.parametrize("packed", [True, False], ids=["0.1.10", "0.1.8"])
def test_a_state_without_the_names_behaves_as_before(trip, packed):  # noqa: F811
    t = _start(trip, ".env")
    tree = {"v": 1, "files": t.row.state["tree"]["files"], **({"packed": True} if packed else {})}
    t.row = dataclasses.replace(t.row, state={"tree": tree})
    (t.b / "w.txt").write_text("edited there\n")
    got = _assess(t, t.row.state)
    assert got.mode is DestMode.FRESH
    assert ".env" in got.conflict.detail and "older version of the plugin held back" in got.conflict.detail
    _stays(t, ".env")
    (t.a / ".env").unlink()
    assert t.back() == t.a
    assert t.in_row.state["tree"]["held"] == [], "from now on it is known"


# -- nothing that arrives takes the place of what was held back -----------------------------------------------------


def _file_for_folder(b: Path) -> None:
    shutil.rmtree(b / "sub")
    _put(b, "sub")


def _link_for_folder(b: Path) -> None:
    shutil.rmtree(b / "sub")
    os.symlink("w.txt", b / "sub")


ARRIVES = {
    "its own": (".env", lambda b: _put(b, ".env", "THERE=1\n")),
    "the same content": (".env", lambda b: _put(b, ".env")),
    "a link": (".env", lambda b: os.symlink("w.txt", b / ".env")),
    "a folder for a file": (".env", lambda b: _put(b, ".env/x")),
    "an empty folder for a file": (".env", lambda b: (b / ".env").mkdir()),
    "a file for a folder": ("node_modules", lambda b: _put(b, "node_modules")),
    "a link for a folder": ("node_modules", lambda b: os.symlink("sub", b / "node_modules")),
    "in the folder": ("node_modules", lambda b: _put(b, "node_modules/x.js", "there\n")),
    "a new one in the folder": ("node_modules", lambda b: _put(b, "node_modules/y/new.js")),
    "a folder in the folder": ("node_modules", lambda b: (b / "node_modules/y").mkdir(parents=True)),
    "a file for the folder above": ("sub", _file_for_folder),
    "a link for the folder above": ("sub", _link_for_folder),
    "behind a link": ("data", lambda b: _put(b, "data/x")),
    "a folder for a link": ("data", lambda b: (b / "data").mkdir()),
}


@pytest.mark.parametrize("since", [None, *SINCE])
@pytest.mark.parametrize("arrives", ARRIVES)
def test_nothing_that_arrives_replaces_what_was_held_back(trip, arrives, since):  # noqa: F811
    name, act = ARRIVES[arrives]
    t = _start(trip, *HELD, prepare=lambda a: os.symlink("/nowhere", a / "data"))
    if since is not None:
        SINCE[since](t.a)
    act(t.b)
    (t.b / "w.txt").write_text("edited there\n")
    if arrives == "an empty folder for a file" and since == "a folder now":  # a folder where a folder is: nothing to do
        before = _digest(t.a)
        assert t.back(doc=_everything(t)) == t.a and _digest(t.a) == {**before, "w.txt": _digest(t.b)["w.txt"]}
        return
    if not os.path.lexists(t.a / name):  # its place is free: what arrives has it
        assert t.back(doc=_everything(t)) == t.a, t.warnings
        assert _digest(t.a)["w.txt"] == _digest(t.b)["w.txt"]
        assert {k: v for k, v in _digest(t.a).items() if k.startswith(name)} == {
            k: v for k, v in _digest(t.b).items() if k.startswith(name)
        }
        return
    _stays(t, name, doc=_everything(t))


def test_nothing_goes_into_a_held_back_folder_that_the_manifest_does_not_name(trip):  # noqa: F811
    t = _start(trip, *HELD)
    _put(t.b, "node_modules/y/new.js")
    _stays(t, "node_modules", doc=_everything(t, folders=False))
    shutil.rmtree(t.a / "node_modules")
    before = _digest(t.a)
    txn = t.prepare_back(doc=_everything(t, folders=False))
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    assert txn.dests()[0][1] == str(t.a) and (t.a / "node_modules/y/new.js").read_text() == MINE
    inverse()
    assert _digest(t.a) == before


def test_a_file_that_was_gone_when_the_folder_was_packed_is_a_new_one(trip, monkeypatch):  # noqa: F811
    real = filetree.pack_tree

    def late(entries, root, *args, **kw):
        (Path(root) / "gone.txt").unlink(missing_ok=True)
        return real(entries, root, *args, **kw)

    monkeypatch.setattr(filetree, "pack_tree", late)
    t = _start(trip, ".env", "gone.txt")
    assert t.row.state["tree"]["held"] == [".env"]
    _put(t.a, "gone.txt", "made since\n")
    _stays(t, "new file gone.txt")


def test_a_copy_that_only_arrived_knows_what_is_new_in_it(trip):  # noqa: F811
    t = _start(trip, ".env")
    _put(t.b, ".env")
    t.a, t.b = t.b, t.a
    detail = _assess(t, None, t.row_b.state).conflict.detail
    assert "new file .env" in detail and "older version" not in detail


def _nfd(name: str) -> str:
    return unicodedata.normalize("NFD", name)


@pytest.mark.parametrize(
    ("here", "there"),
    [
        (".env", ".ENV"),
        ("sub/.env", "Sub/.env"),
        ("node_modules/x.js", "Node_Modules/new.js"),
        (".env", ".Env/x"),
        ("\u00fcber/.env", _nfd("\u00fcber/.env")),
        (".env-\u00fc", _nfd(".env-\u00fc")),
    ],
)
@pytest.mark.parametrize("told", [True, False], ids=["by the rules", "by the file system"])
def test_the_same_place_in_other_letters(trip, monkeypatch, here, there, told):  # noqa: F811
    """``told``: this machine knows that it has no upper and lower case. A single disk without them (a USB stick on
    Linux) it does not know; the file system says that both names are one entry."""
    t = _start(trip, here)
    _put(t.b, there, "there\n")
    if told:
        _with_rules(t, NO_CASE)
    else:
        real = os.lstat

        def lstat(p, **kw):
            text = os.fsdecode(p)
            if text.startswith(str(t.a) + "/"):
                rel = text[len(str(t.a)) + 1 :]
                if rel and unicodedata.normalize("NFC", rel).casefold() in same:
                    text = f"{t.a}/{same[unicodedata.normalize('NFC', rel).casefold()]}"
            return real(text, **kw)

        parts = here.split("/")
        ups = ["/".join(parts[:i]) for i in range(1, len(parts) + 1)]
        same = {unicodedata.normalize("NFC", up).casefold(): up for up in ups}
        monkeypatch.setattr(os, "lstat", lstat)
    _stays(t, "node_modules" if here.startswith("node") else here, doc=_everything(t))


def test_a_folder_in_a_folder_that_was_refused_for_its_letters_is_made(trip):  # noqa: F811
    """Of ``New`` and ``new`` this machine takes one name; what lies in the other one arrives all the same."""
    t = _with_rules(_start(trip, ".env"), NO_CASE)
    for rel in ("New/a.txt", "new/deep/b.txt"):
        _put(t.b, rel)
    assert t.back() == t.a, t.warnings
    assert (t.a / "New/a.txt").read_text() == (t.a / "new/deep/b.txt").read_text() == MINE
    shutil.rmtree(t.a / "new")
    shutil.rmtree(t.b)
    _put(t.a, "new")
    t.go()
    (t.b / "new/deep").mkdir(parents=True)
    _stays(t, "new/deep")


def test_what_took_a_free_place_is_an_ordinary_file_from_then_on(trip):  # noqa: F811
    t = _start(trip, *HELD)
    shutil.rmtree(t.a / "node_modules")
    (t.a / ".env").unlink()
    _put(t.b, "node_modules/x.js", "there\n")
    _put(t.b, ".env", "there\n")
    assert t.back(doc=_everything(t)) == t.a
    assert t.in_row.state["tree"]["held"] == ["sub/.env"]
    assert _assess(t, None, t.in_row.state).mode is DestMode.UPDATE
    _put(t.a, "node_modules/y.js")
    assert "new file node_modules/y.js" in _assess(t, None, t.in_row.state).conflict.detail
    (t.a / "node_modules/y.js").unlink()
    _put(t.a, ".env", "edited here\n")
    assert "changed file .env" in _assess(t, None, t.in_row.state).conflict.detail


def test_a_file_made_in_the_free_place_while_the_copy_is_written_stays(trip, monkeypatch):  # noqa: F811
    t = _start(trip, ".env", "z/id_rsa")
    (t.a / "z/id_rsa").unlink()
    _put(t.b, "z/id_rsa", "there\n")
    _put(t.b, "w.txt", "edited there\n")
    real = filetree._write_file

    def write(*args):
        if t.a in args[2].parents and not (t.a / "z/id_rsa").exists():
            _put(t.a, "z/id_rsa", "made in that moment\n")
        return real(*args)

    monkeypatch.setattr(filetree, "_write_file", write)
    assert t.back(doc=_everything(t)) != t.a
    assert (t.a / "z/id_rsa").read_text() == "made in that moment\n" and (t.a / "w.txt").read_text() == MINE
    assert not [p for p in t.a.rglob("*") if ".ctxh-" in p.name]


def _edit(path: Path) -> None:
    path.write_text("typed in that moment\n")


def _save(path: Path) -> None:
    other = path.with_name("other")
    other.write_text("typed in that moment\n")
    os.replace(other, path)


def _folder(path: Path) -> None:
    path.unlink()
    _put(path, "x", "typed in that moment\n")


@pytest.mark.parametrize("there", ["edited", "deleted"])
@pytest.mark.parametrize("now", [_edit, _save, _folder])
def test_a_file_changed_while_the_copy_is_written_stays(trip, monkeypatch, there, now):  # noqa: F811
    """It was compared with the recorded state before; what is there when its turn comes is another version."""
    t = _start(trip, ".env", "a.txt")
    _put(t.b, "a.txt", "edited there\n")
    if there == "edited":
        _put(t.b, "w.txt", "edited there\n")
    else:
        (t.b / "w.txt").unlink()
    real, done = filetree._write_file, []

    def write(*args):
        if not done and t.a in args[2].parents:
            done.append(1)
            now(t.a / "w.txt")
        return real(*args)

    monkeypatch.setattr(filetree, "_write_file", write)
    assert t.back() != t.a
    mine = t.a / "w.txt/x" if now is _folder else t.a / "w.txt"
    assert mine.read_text() == "typed in that moment\n" and (t.a / "a.txt").read_text() == MINE


@pytest.mark.parametrize("held", [(), (".env",)], ids=["nothing held back", "a secret"])
@pytest.mark.parametrize("there", ["edited", "deleted", "new", "same"])
def test_a_return_where_a_listing_has_no_file_numbers(trip, monkeypatch, there, held):  # noqa: F811
    """Windows: what is compared with the recorded state is known by its number all the same."""
    t = _start(trip, *held)
    if there in ("edited", "new"):
        _put(t.b, "w.txt" if there == "edited" else "new.txt", "there\n")
    elif there == "deleted":
        (t.b / "w.txt").unlink()
    windows_listings(monkeypatch)
    assert t.back() == t.a, t.warnings
    assert {p.name: p.read_text() for p in t.a.iterdir() if p.is_file()} == {
        **dict.fromkeys(held, MINE),
        **({} if there == "deleted" else {"w.txt": "there\n" if there == "edited" else MINE}),
        **({"new.txt": "there\n"} if there == "new" else {}),
    }


@pytest.mark.parametrize("gone", ["w.txt", "new.txt"])
def test_a_staged_file_somebody_removed_is_not_taken_for_one_in_its_place(trip, gone):  # noqa: F811
    """A tidy-up tool between PREPARE and the last step: the file here would be gone, and the new one too."""
    t = _start(trip, ".env")
    _put(t.b, "w.txt", "edited there\n")
    _put(t.b, "new.txt")
    before = _digest(t.a)
    txn = t.prepare_back()
    (staged,) = [p for p in t.a.rglob(f".{gone}.ctxh-*")]
    staged.unlink()
    with pytest.raises(ConflictError, match="changed while"):
        t.commit(txn)
    txn.discard()
    assert _digest(t.a) == before


def test_what_was_typed_into_a_new_file_survives_the_way_back_from_a_crash(trip, monkeypatch):  # noqa: F811
    """The step died between putting the file in place and removing its staged name: both are one file."""
    t = _start(trip, ".env")
    _put(t.b, "new.txt", "there\n")
    txn = t.prepare_back()
    snap = txn.snapshot()
    (staged,) = [p for p in t.a.rglob(".new.txt.ctxh-*")]
    os.link(staged, t.a / "new.txt")
    _edit(t.a / "new.txt")
    again = materialize.WorkspaceTxn.restore(snap, txn.staging, t.git, t.store, lambda *e: None, cfg=t.cfg)
    ((_, _forward, inverse),) = again.commit_steps()
    inverse()
    again.discard()
    assert (t.a / "new.txt").read_text() == "typed in that moment\n"


@pytest.mark.parametrize(
    ("held", "sent", "act"),
    [
        ("app.db-wal", "app.db", "edited"),
        ("app.db-journal", "app.db", "deleted"),
        ("app.db", "app.db-wal", "deleted"),
        ("app.db-wal", "app.db", None),
        ("x.duckdb.wal", "x.duckdb", "edited"),
        ("x.duckdb", "x.duckdb.wal", "deleted"),
    ],
)
def test_half_a_database_is_not_replaced(trip, held, sent, act):  # noqa: F811
    """What was written last may be in the part that was held back; beside another version of the other it is lost."""
    t = _start(trip, sent, held, prepare=lambda a: _put(a, ".handoverignore", f"/{held}\n"))
    _put(t.b, "w.txt", "edited there\n")
    if act == "edited":
        _put(t.b, sent, "edited there\n")
    elif act == "deleted":
        (t.b / sent).unlink()
    if act is None:
        assert t.back() == t.a, t.warnings
    else:
        _stays(t, held)


@pytest.mark.parametrize("told", [True, False], ids=["by the rules", "a disk nobody knows"])
@pytest.mark.parametrize(
    ("held", "sent", "back"),
    [
        ("app.db-wal", "app.db", "App.db"),
        ("app.db", "app.db-journal", "APP.DB-JOURNAL"),
        ("X.duckdb.WAL", "x.duckdb", "x.duckdb"),
        ("\u00fc.db-wal", "\u00fc.db", _nfd("\u00fc.db")),
    ],
)
def test_half_a_database_in_other_letters(trip, held, sent, back, told):  # noqa: F811
    t = _start(trip, sent, held, prepare=lambda a: _put(a, ".handoverignore", f"/{held}\n"))
    (t.b / sent).rename(t.b / back)
    _put(t.b, back, "edited there\n")
    _stays(_with_rules(t, NO_CASE) if told else t, held)


def test_a_return_that_died_while_it_wrote_leaves_nothing_behind(trip, monkeypatch):  # noqa: F811
    """The first run made the folder that had been deleted here; the second one finds something in the place of what was
    held back and goes elsewhere. The staged files of the first run go."""

    class Dies(BaseException):
        pass

    t = _start(trip, "node_modules/x.js")
    shutil.rmtree(t.a / "node_modules")
    _put(t.b, "node_modules/x.js", "there\n")
    real, unlink = filetree._write_file, os.unlink

    def write(*args):
        real(*args)
        raise Dies

    monkeypatch.setattr(filetree, "_write_file", write)
    monkeypatch.setattr(os, "unlink", lambda *a, **kw: None)  # nothing cleans up after a process that died
    with pytest.raises(Dies):
        t.prepare_back(doc=_everything(t))
    monkeypatch.setattr(filetree, "_write_file", real)
    monkeypatch.setattr(os, "unlink", unlink)
    assert [p for p in t.a.rglob("*") if ".ctxh-" in p.name]
    t.jobs -= 1  # the same job again
    assert t.back(doc=_everything(t)) != t.a
    assert not [p for p in t.a.rglob("*") if ".ctxh-" in p.name] and (t.a / "w.txt").read_text() == MINE


def test_a_held_back_file_with_the_name_of_a_staged_one_is_not_removed(trip):  # noqa: F811
    t = _trip_with_staged_name(trip)
    name = f".w.txt.ctxh-{t.txn(t.jobs + 1).job6}"
    (t.b / "w.txt").write_text("edited there\n")
    assert t.back() != t.a
    assert (t.a / name).read_text() == MINE and (t.a / "w.txt").read_text() == MINE


def _trip_with_staged_name(make) -> Trip:
    def staged(root: Path) -> None:
        _put(root, ".handoverignore", "*.ctxh-*\n")
        _put(root, f".w.txt.ctxh-{make(ItemKind.FILE_TREE).txn(2).job6}")

    return _start(make, prepare=staged)


def test_undoing_a_return_leaves_everything_as_it_was(trip):  # noqa: F811
    t = _start(trip, *HELD)
    (t.b / "w.txt").write_text("edited there\n")
    (t.b / "sub/d.txt").unlink()
    _put(t.b, "new/file.txt")
    before = _digest(t.a)
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    assert txn.dests()[0][1] == str(t.a) and (t.a / ".env").read_text() == MINE
    inverse()
    assert _digest(t.a) == before


def test_a_folder_that_cannot_be_read_is_held_back_like_the_others(trip, monkeypatch):  # noqa: F811
    """It is sent as an empty folder and comes back as one; nothing below it is known, nothing goes there."""
    real = os.scandir

    def scandir(p):
        if os.fsencode(p).endswith(b"/home/proj/closed") or os.fsencode(p) == os.fsencode(str(t.a / "closed")):
            raise PermissionError(13, "Permission denied")
        return real(p)

    t = trip(ItemKind.FILE_TREE)
    monkeypatch.setattr(os, "scandir", scandir)
    for rel in ("w.txt", "gone.txt", "closed/x"):
        _put(t.a, rel)
    t.go()
    assert (t.b / "closed").is_dir() and not (t.b / "closed/x").exists()
    (t.b / "gone.txt").unlink()
    (t.b / "w.txt").write_text("edited there\n")
    assert t.back() == t.a, t.warnings
    assert (t.a / "closed/x").read_text() == MINE and not (t.a / "gone.txt").exists()
    _put(t.b, "closed/new")
    t.row = t.in_row
    assert t.back(doc=_everything(t)) != t.a and any("'closed' was held back here" in w for w in t.warnings)
    assert sorted(p.name for p in t.a.iterdir()) == ["closed", "w.txt"] and not (t.a / "closed/new").exists()


def test_a_list_too_long_to_send_is_not_recorded(trip, monkeypatch):  # noqa: F811
    """Then nobody knows what was held back, and the state says so (as before)."""
    monkeypatch.setattr(materialize, "put_left", lambda store, names: None)
    t = _start(trip, ".env")
    assert "held" not in t.row.state["tree"]
    assert _assess(t, t.row.state).mode is DestMode.FRESH
