"""A handover puts a project into a new folder and is taken back afterwards. What somebody did in that folder meanwhile
stays: the whole folder does, at its place, and what is said about it names it. Only a folder that still holds what the
handover put there, by content, goes away again (and says nothing)."""

from __future__ import annotations

import contextlib
import copy
import errno
import hashlib
import json
import os
import shutil
import time
from dataclasses import replace
from pathlib import Path

import pytest

from ctx_handover.engine import filetree, materialize, newfolder
from ctx_handover.engine.ignore import IgnoreMatcher
from ctx_handover.engine.model import ItemKind
from ctx_handover.tests.fakes.git_fake import RecordingJournal
from ctx_handover.tests.fakes.plain_git import run_git

from .test_materialize import _decision, _item, build_mixed, pack

JOB = "01JOB000000000000000NEWDIR"
GIT, FOLDER = "git", "folder"
BOTH = pytest.mark.parametrize("kind", [GIT, FOLDER])


def everything(root: Path) -> dict[str, object]:
    """What ``root`` holds, ``.git`` and empty folders included, by content and permissions."""
    out: dict[str, object] = {}
    for path in sorted(root.rglob("*")):
        st = os.lstat(path)
        if path.is_symlink():
            out[str(path.relative_to(root))] = ("link", os.readlink(path))
        else:
            out[str(path.relative_to(root))] = (st.st_mode, path.read_bytes() if path.is_file() else None)
    return out


class Trip:
    """One project that arrives in the new folder ``dest``."""

    def __init__(self, kind, git, user_home, tmp_path, staging, cfg, store, dest: Path):
        self.git, self.store, self.cfg, self.kind = git, store, cfg, kind
        self.at, self.dest = tmp_path / "txn", dest
        if kind == GIT:
            source, item = build_mixed(user_home / "src").root, ItemKind.GIT_REPO
            packed = pack(git, source, staging, cfg, store)[1]
        else:
            source, item = user_home / "notes", ItemKind.FILE_TREE
            (source / "dir/sub").mkdir(parents=True)
            (source / "empty").mkdir()
            (source / "keep.txt").write_text("a\n")
            (source / "mod.txt").write_text("b2\n")
            (source / "dir/sub/deep.txt").write_text("deep\n")
            (source / "tool.sh").write_text("#!/bin/sh\n")
            (source / "tool.sh").chmod(0o755)
            (source / "link").symlink_to("keep.txt")
            entries, _ = filetree.scan(source, IgnoreMatcher.for_tree(source, ()), cfg)
            packed = {"kind": "file_tree", "manifest": filetree.pack_tree(entries, source, store, cfg=cfg)}
        self.item, self.packed = _item(item, source), {**packed, "item_id": "w0"}
        self._prepare()

    def _prepare(self) -> None:
        self.dest.parent.mkdir(parents=True, exist_ok=True)
        self.told: list[str] = []
        self.txn = materialize.WorkspaceTxn(JOB, self.at, self.git, self.store, RecordingJournal(), cfg=self.cfg)
        self.txn.prepare_item(self.item, _decision("w0", self.dest), self.packed)

    def once_more(self, at: Path, dest: Path) -> Trip:
        """The same project, to another new folder."""
        other = copy.copy(self)
        other.at, other.dest = at, dest
        other._prepare()
        return other

    def again(self) -> None:
        """The process is another one from here."""
        self.told += self.txn.warnings
        self.txn = materialize.WorkspaceTxn.restore(
            self.txn.snapshot(), self.at, self.git, self.store, RecordingJournal(), cfg=self.cfg
        )

    def arrive(self) -> None:
        ((_, forward, _),) = self.txn.commit_steps()
        forward()
        assert self.dest.is_dir()

    def take_back(self, *, anew: bool = False) -> str:
        """Undo and drop; what the user is told."""
        if anew:
            self.again()
        ((_, _, inverse),) = self.txn.commit_steps()
        inverse()
        if anew:
            self.again()
        self.txn.discard()
        self.told += self.txn.warnings
        return "; ".join(self.told)


@pytest.fixture
def trip(git, user_home, tmp_path, staging, cfg, store, handover_root):
    def make(kind: str) -> Trip:
        t = Trip(kind, git, user_home, tmp_path, staging, cfg, store, handover_root / "place/app")
        t.arrive()
        return t

    return make


def _git(dest: Path, *args: str, text: str | None = None) -> None:
    env = {"PATH": os.environ["PATH"], "HOME": str(dest.parent), "GIT_CONFIG_NOSYSTEM": "1"}
    who = ["-c", "user.name=U", "-c", "user.email=u@example.invalid", "-c", "commit.gpgsign=false"]
    run_git([*who, *args], cwd=dest, env=env, check=True, capture_output=True, input=text, text=True)


def _same_size_and_time(dest: Path) -> None:
    st = os.stat(dest / "keep.txt")
    (dest / "keep.txt").write_text("z\n")
    os.utime(dest / "keep.txt", ns=(st.st_atime_ns, st.st_mtime_ns))


def _moved_over(dest: Path) -> None:
    (dest / "new").write_text("Z\n")
    os.replace(dest / "new", dest / "keep.txt")


def _subfolder(dest: Path) -> None:
    (dest / "drafts/two").mkdir(parents=True)
    (dest / "drafts/two/mine.txt").write_text("mine\n")


def _file_for_folder(dest: Path) -> None:
    """With its permissions."""
    empty = dest / "empty"
    empty.mkdir(exist_ok=True)
    mode = empty.stat().st_mode & 0o777
    empty.rmdir()
    empty.touch()
    empty.chmod(mode)


def _pack(dest: Path, change) -> None:
    """In place, with the size and the time it had."""
    (pack,) = (dest / ".git/objects/pack").glob("*.pack")
    st = pack.stat()
    data = bytearray(pack.read_bytes())
    change(data)
    pack.chmod(0o644)
    pack.write_bytes(data)
    pack.chmod(st.st_mode & 0o777)
    os.utime(pack, ns=(st.st_atime_ns, st.st_mtime_ns))


def _another_pack(data: bytearray) -> None:
    """One that is whole: it ends with its own hash."""
    data[-30] ^= 1
    data[-20:] = hashlib.sha1(data[:-20], usedforsecurity=False).digest()


def _commit(dest: Path) -> None:
    (dest / "keep.txt").write_text("committed\n")
    _git(dest, "add", "keep.txt")
    _git(dest, "commit", "-q", "-m", "mine")


DONE = {
    "a file": (lambda d: (d / "mine.txt").write_text("mine\n"), "mine.txt"),
    "a file in a folder of it": (lambda d: (d / "dir/mine.txt").write_text("mine\n"), "dir/mine.txt"),
    "a changed file": (lambda d: (d / "keep.txt").write_text("changed\n"), "keep.txt"),
    "changed, same size and time": (_same_size_and_time, "keep.txt"),
    "another file moved over it": (_moved_over, "keep.txt"),
    "a deleted file": (lambda d: (d / "keep.txt").unlink(), "keep.txt"),
    "a deleted folder": (lambda d: shutil.rmtree(d / "dir"), "dir"),
    "a folder with a file": (_subfolder, "drafts"),
    "an empty folder": (lambda d: (d / "drafts").mkdir(), "drafts"),
    "a link": (lambda d: (d / "mine").symlink_to("nowhere"), "mine"),
    "a link that leads elsewhere": (
        lambda d: ((d / "link").unlink(), (d / "link").symlink_to("mod.txt")),
        "link",
    ),
    "a file where a folder was": (_file_for_folder, "empty"),
    "a pipe": (lambda d: os.mkfifo(d / "mine"), "mine"),
    "permissions": (lambda d: (d / "keep.txt").chmod(0o700), "keep.txt"),
}
IN_GIT = {
    "a commit": (_commit, "keep.txt"),
    "an ignored file": (lambda d: (d / "mine.log").write_text("mine\n"), "mine.log"),
    "a stash": (lambda d: _git(d, "stash", "push", "-q", "-u"), ".git"),
    "a pack that is damaged": (lambda d: _pack(d, lambda data: data.__setitem__(-30, data[-30] ^ 1)), ".git"),
    "another pack of that name": (lambda d: _pack(d, _another_pack), ".git"),
    "a branch": (lambda d: _git(d, "branch", "mine"), ".git"),
    "a tag": (lambda d: _git(d, "tag", "mine"), ".git"),
    "something staged": (lambda d: _git(d, "rm", "-q", "--cached", "keep.txt"), ".git"),
    "a setting": (lambda d: _git(d, "config", "alias.x", "status"), ".git"),
    "an object nothing names": (lambda d: _git(d, "hash-object", "-w", "--stdin", text="mine\n"), ".git"),
    "a file git is not to look at": (lambda d: _git(d, "update-index", "--assume-unchanged", "keep.txt"), ".git"),
}
CASES = [(k, name) for k in (GIT, FOLDER) for name in DONE] + [(GIT, name) for name in IN_GIT]


@pytest.mark.parametrize("anew", [False, True], ids=["one run", "after a restart"])
@pytest.mark.parametrize(("kind", "did"), CASES)
def test_what_somebody_did_in_the_new_folder_stays(trip, kind, did, anew):
    t = trip(kind)
    act, name = {**DONE, **IN_GIT}[did]
    act(t.dest)
    before = everything(t.dest)
    told = t.take_back(anew=anew)
    assert t.dest.is_dir(), "the folder is gone"
    assert everything(t.dest) == before
    assert os.listdir(t.dest.parent) == ["app"]
    assert f"{t.dest} stays, with everything in it" in told and name in told.replace(str(t.dest), ""), told


@pytest.mark.parametrize("anew", [False, True], ids=["one run", "after a restart"])
@pytest.mark.parametrize("filled", [True, False], ids=["with a file", "empty"])
@pytest.mark.parametrize("number", ["the same inode number", "another one"])
@BOTH
def test_another_folder_of_that_name_stays(trip, kind, number, filled, anew):
    """ext4 gives the number of a folder that was removed to the next one it makes: often, not always."""
    t = trip(kind)
    os.rename(t.dest, t.dest.parent / "elsewhere")
    t.dest.mkdir()
    if filled:
        (t.dest / "mine.txt").write_text("mine\n")
    shutil.rmtree(t.dest.parent / "elsewhere")
    if number == "the same inode number":
        st = os.lstat(t.dest)
        t.txn.items[0] = replace(t.txn.items[0], ident=(st.st_dev, st.st_ino))
    before = everything(t.dest)
    told = t.take_back(anew=anew)
    assert t.dest.is_dir() and everything(t.dest) == before
    assert str(t.dest) in told, told


@pytest.mark.parametrize("anew", [False, True], ids=["one run", "after a restart"])
@BOTH
def test_an_unchanged_new_folder_goes_without_a_word(trip, kind, anew):
    t = trip(kind)
    assert t.take_back(anew=anew) == ""
    assert os.listdir(t.dest.parent) == []


@BOTH
def test_a_folder_that_was_only_looked_at_goes(trip, kind):
    """Reading, a time that was set, and ``git status`` (which may write the index anew) are no change."""
    t = trip(kind)
    (t.dest / "keep.txt").read_text()
    os.utime(t.dest / "keep.txt", (1, 1))
    if kind == GIT:
        before = (t.dest / ".git/index").read_bytes()
        _git(t.dest, "status", "--short")
        assert (t.dest / ".git/index").read_bytes() != before
    assert t.take_back() == ""
    assert os.listdir(t.dest.parent) == []


def test_git_is_done_in_the_folder_when_a_commit_returns(trip):
    """``git commit`` starts its maintenance and does not wait for it: that would still change ``.git`` while the tests
    look. Mutant: ``run_git`` without its setting."""
    t = trip(GIT)
    trace = t.dest.parent / "trace"
    (t.dest.parent / ".gitconfig").write_text(f"[trace2]\n\teventTarget = {trace}\n")
    _commit(t.dest)
    events = [json.loads(line) for line in trace.read_text().splitlines()]
    assert any(e["event"] == "start" and "commit" in e["argv"] for e in events)
    assert [e["argv"] for e in events if e["event"] == "child_start" and {"maintenance", "gc"} & {*e["argv"]}] == []


@BOTH
def test_nothing_is_said_when_the_new_folder_is_gone(trip, kind):
    t = trip(kind)
    shutil.rmtree(t.dest)
    assert t.take_back() == ""


@BOTH
def test_a_folder_that_was_moved_stays_where_it_is_now(trip, kind):
    t = trip(kind)
    os.rename(t.dest, t.dest.parent / "elsewhere")
    (t.dest.parent / "elsewhere/mine.txt").write_text("mine\n")
    before = everything(t.dest.parent / "elsewhere")
    t.take_back()
    assert everything(t.dest.parent / "elsewhere") == before
    assert os.listdir(t.dest.parent) == ["elsewhere"]


# ---------------------------------------------------------------------------------------------------------
# Nobody knows what was put there: the list is of an older version, gone, or damaged
# ---------------------------------------------------------------------------------------------------------


def _list_of(t: Trip) -> Path:
    laid = t.txn.items[0].state.laid
    assert isinstance(laid, Path) and laid.is_file() and laid.is_relative_to(t.at)
    return laid


def _of_0121(t: Trip) -> None:
    """The snapshot of a job that 0.1.21 prepared."""
    _list_of(t).unlink()
    snapshot = t.txn.snapshot()
    del snapshot["items"][0]["state"]["laid"]
    t.txn = materialize.WorkspaceTxn.restore(snapshot, t.at, t.git, t.store, RecordingJournal(), cfg=t.cfg)


def _cut(t: Trip) -> None:
    data = _list_of(t).read_bytes()
    _list_of(t).write_bytes(data[: len(data) // 2])


def _one_short(t: Trip) -> None:
    data = json.loads(_list_of(t).read_text())
    del data["entries"]["keep.txt"]
    _list_of(t).write_text(json.dumps(data))


def _shut(t: Trip) -> None:
    laid = _list_of(t)
    laid.unlink()
    laid.mkdir()


def _with(change):
    """The list with something else in it. ``change`` gets what json reads of it, and may put a ``Raw`` there."""

    class Raw(str):
        """Goes into the file as it is."""

    def do(t: Trip) -> None:
        data = json.loads(_list_of(t).read_text())
        entry = next(e for name, e in data["entries"].items() if name == "keep.txt")
        change(data, entry, Raw)
        raws: list[str] = []

        def plain(value):
            if isinstance(value, Raw):
                raws.append(str(value))
                return f"@@{len(raws) - 1}@@"
            if isinstance(value, dict):
                return {key: plain(v) for key, v in value.items()}
            return [plain(v) for v in value] if isinstance(value, list) else value

        text = json.dumps(plain(data))
        for n, raw in enumerate(raws):
            text = text.replace(f'"@@{n}@@"', raw)
        _list_of(t).write_text(text)

    return do


LOST = {
    "prepared by 0.1.21": _of_0121,
    "gone": lambda t: _list_of(t).unlink(),
    "not to be read": _shut,
    "empty": lambda t: _list_of(t).write_bytes(b""),
    "cut off": _cut,
    "nested too deep": lambda t: _list_of(t).write_text("[" * 200_000),
    "of another form": lambda t: _list_of(t).write_text("[1]"),
    "one name short": _one_short,
}
DAMAGED = {
    "a size that is too large": _with(lambda data, entry, raw: entry.__setitem__(2, raw("1e1000"))),
    "a size that is no number": _with(lambda data, entry, raw: entry.__setitem__(2, raw("NaN"))),
    "a size that is a text": _with(lambda data, entry, raw: entry.__setitem__(2, "2")),
    "permissions that are too large": _with(lambda data, entry, raw: entry.__setitem__(1, raw("-1e1000"))),
    "no such hash": _with(lambda data, entry, raw: entry.__setitem__(3, "nohash:00")),
    "a hash without a length": _with(lambda data, entry, raw: entry.__setitem__(3, "shake_128:00")),
    "no hash": _with(lambda data, entry, raw: entry.__setitem__(3, 5)),
    "no such kind": _with(lambda data, entry, raw: entry.__setitem__(0, "door")),
    "one field more": _with(lambda data, entry, raw: entry.append(1)),
    "a name with a null byte": _with(lambda data, entry, raw: data["entries"].update({"a\0b/c": entry})),
    "a name outside": _with(lambda data, entry, raw: data["entries"].update({"../c": entry})),
    "another index": _with(lambda data, entry, raw: data.update(staged=raw("1e1000"))),
    "a mark that is no text": _with(lambda data, entry, raw: data.update(mark=5)),
    "a mark that leads elsewhere": _with(lambda data, entry, raw: data.update(mark="/../dir")),
    "a mark that is too short": _with(lambda data, entry, raw: data.update(mark="a" * 15)),
    "a mark that is too long": _with(lambda data, entry, raw: data.update(mark="a" * 17)),
    "a mark that is no name of a file": _with(lambda data, entry, raw: data.update(mark="a" * 256)),
    "another folder": _with(lambda data, entry, raw: data.update(which=[1, raw("1e1000")])),
    "half a folder": _with(lambda data, entry, raw: data.update(which=[1])),
}
"""Each number and each field of the list. Nobody writes that but by hand."""
LOST |= DAMAGED


@pytest.mark.parametrize("anew", [False, True], ids=["one run", "after a restart"])
@pytest.mark.parametrize("lost", LOST)
@BOTH
def test_a_folder_nobody_has_a_list_of_stays(trip, monkeypatch, kind, lost, anew):
    """★ It is never moved nor deleted, and the user is told. Mutant: ``undo`` takes ``laid`` None for unchanged."""
    t = trip(kind)
    LOST[lost](t)
    before = everything(t.dest)
    moves = []
    with monkeypatch.context() as m:
        m.setattr(newfolder.os, "rename", lambda *names: moves.append(names))
        told = t.take_back(anew=anew)
    assert moves == []
    assert t.dest.is_dir() and everything(t.dest) == before
    assert os.listdir(t.dest.parent) == ["app"]
    assert str(t.dest) in told, told


@pytest.mark.parametrize("lost", ["prepared by 0.1.21", "gone", "cut off", *DAMAGED])
@BOTH
def test_the_list_is_lost_after_the_folder_had_left_its_place(trip, kind, lost):
    """★ The undo has moved it into the workspace, and nobody knows any more what is in it: it goes back. Mutants: a
    number, a hash or a name that nobody can use ends the undo with the error of Python, at every try."""
    t = trip(kind)
    before = everything(t.dest)
    ((_, _, inverse),) = t.txn.commit_steps()
    inverse()
    assert not t.dest.exists()
    LOST[lost](t)
    t.again()
    t.txn.discard()
    assert t.dest.is_dir() and everything(t.dest) == before
    assert os.listdir(t.dest.parent) == ["app"]
    assert str(t.dest) in "; ".join([*t.told, *t.txn.warnings])


@BOTH
def test_the_list_is_lost_after_the_deletion_had_begun(trip, monkeypatch, kind):
    """The rest goes back to its place too: somebody can have put something in it."""
    t = trip(kind)
    ((_, _, inverse),) = t.txn.commit_steps()
    inverse()
    t.again()
    with monkeypatch.context() as m:
        m.setattr(newfolder, "_delete", lambda *_: (_ for _ in ()).throw(KeyboardInterrupt))
        with pytest.raises(KeyboardInterrupt):
            t.txn.discard()
    LOST["gone"](t)
    t.again()
    t.txn.discard()
    assert os.listdir(t.dest.parent) == ["app"]
    assert str(t.dest) in "; ".join([*t.told, *t.txn.warnings])


@pytest.mark.parametrize("lost", ["prepared by 0.1.21", "gone"])
@BOTH
def test_a_copy_that_never_was_at_its_place_is_dropped(
    git, user_home, tmp_path, staging, cfg, store, handover_root, kind, lost
):
    """Nobody was ever told of it, and it has only what came: as before, with a list or without."""
    t = Trip(kind, git, user_home, tmp_path, staging, cfg, store, handover_root / "place/app")
    LOST[lost](t)
    t.again()
    t.txn.discard()
    assert [*t.told, *t.txn.warnings] == []
    assert os.listdir(t.dest.parent) == []


class Stop:
    """Counts what the undo and the deletion of a new folder ask of the system. Before the ``at``-th call somebody does
    something (``act``), or the process dies (``die``), or both."""

    CALLS = ("rename", "unlink", "rmdir", "listdir", "lstat", "open", "readlink", "access", "mkdir", "link")

    def __init__(self, at: int = 0, act=None, die: bool = False):
        self.n, self.at, self.act, self.die = 0, at, act, die

    def __getattr__(self, name):
        real = getattr(os, name)
        if name not in self.CALLS:
            return real

        def call(*args, **kwargs):
            self.n += 1
            if self.n == self.at:
                if self.act is not None:
                    self.act()
                if self.die:
                    raise KeyboardInterrupt
            return real(*args, **kwargs)

        return call


def _where(t: Trip) -> Path | None:
    """The folder of the handover, at its place or in the workspace: a program that is in it stays in it."""
    partial = t.txn.items[0].state.partial
    return next((at for at in (t.dest, partial, newfolder.going(partial)) if at.is_dir()), None)


def _in_it(act):
    def do(t: Trip) -> None:
        if (at := _where(t)) is not None:
            act(at)

    return do


def _at_its_place(t: Trip) -> None:
    t.dest.mkdir(parents=True, exist_ok=True)
    (t.dest / "mine.txt").write_text("mine\n")


def _anew(t: Trip) -> None:
    if t.dest.is_dir():
        shutil.rmtree(t.dest)
    _at_its_place(t)


def _write_mine(at: Path) -> None:
    (at / "mine.txt").write_text("mine\n")


def _change_one(at: Path) -> None:
    """In place, with the size and the time it had."""
    for path in sorted(p for p in at.rglob("*.txt") if p.is_file() and not p.is_symlink()):
        st = path.stat()
        path.write_bytes(b"mine\n" if st.st_size == 5 else b"m" * st.st_size)
        os.utime(path, ns=(st.st_atime_ns, st.st_mtime_ns))
        return


def _delete_one(at: Path) -> None:
    for path in sorted(at.rglob("*.txt"))[:1]:
        path.unlink()


MEANWHILE = {
    "a file": _in_it(_write_mine),
    "a file at its place": _at_its_place,
    "a changed file": _in_it(_change_one),
    "a deleted file": _in_it(_delete_one),
    "a folder with a file": _in_it(_subfolder),
    "another folder": _anew,
}


ELSEWHERE = {"a file at its place", "another folder"}  # when the new folder has left, that is one of somebody's own


def _mine(top: Path) -> list[bytes]:
    """The files somebody wrote, wherever they are."""
    found = [p.read_bytes() for p in top.rglob("*") if p.is_file() and not p.is_symlink() and ".git" not in p.parts]
    return [held for held in found if held and (held == b"mine\n" or set(held) == {ord("m")})]


def _end(t: Trip) -> str:
    """Undo and drop until it ends, a new process each time one has died."""
    for _ in range(3):
        try:
            return t.take_back(anew=True)
        except KeyboardInterrupt:
            continue
    raise AssertionError("no end")


def test_a_changed_folder_is_not_moved_at_all(trip, monkeypatch):
    """A program that works in it by its path never misses it. Mutant: only the look after the move."""
    t = trip(FOLDER)
    _write_mine(t.dest)
    moves = []
    with monkeypatch.context() as m:
        m.setattr(newfolder.os, "rename", lambda *names: moves.append(names))
        t.take_back()
    assert moves == []


@pytest.mark.parametrize("did", ["a file", "a changed file", "a deleted file", "a folder with a file"])
@BOTH
def test_what_is_put_there_between_the_look_and_the_move(trip, monkeypatch, kind, did):
    """★ The undo looks once more when the folder has moved, and puts it back itself: when another step needs a person,
    nothing is dropped after it. Mutants: no second look in ``undo``; it takes what it has seen for good."""
    t = trip(kind)
    rename, left = os.rename, []

    def late(a, b):
        if Path(a) == t.dest:
            MEANWHILE[did](t)
            left.append(everything(t.dest))
        rename(a, b)

    ((_, _, inverse),) = t.txn.commit_steps()
    with monkeypatch.context() as m:
        m.setattr(newfolder.os, "rename", late)
        inverse()
    assert os.listdir(t.dest.parent) == ["app"]
    assert left == [everything(t.dest)]
    assert f"{t.dest} stays, with everything in it" in "; ".join(t.txn.warnings)


@pytest.mark.parametrize("did", ["a file", "a changed file", "a deleted file", "a folder with a file"])
@BOTH
def test_what_is_done_to_it_in_the_workspace(trip, kind, did):
    """★ Until the next start, for example. The whole folder goes back. Mutant: no look in ``_drop``."""
    t = trip(kind)
    ((_, _, inverse),) = t.txn.commit_steps()
    inverse()
    partial = t.txn.items[0].state.partial
    assert os.listdir(t.dest.parent) == [partial.name]
    MEANWHILE[did](t)
    before = everything(partial)
    t.again()
    t.txn.discard()
    assert os.listdir(t.dest.parent) == ["app"]
    assert everything(t.dest) == before
    assert f"{t.dest} stays, with everything in it" in "; ".join(t.txn.warnings)


@pytest.mark.parametrize("taken", [1, 2, 3])
def test_its_place_is_taken(trip, taken):
    """It goes beside it, under a name that is free, and the message says where. Nothing that lies there is touched."""
    t = trip(FOLDER)
    ((_, _, inverse),) = t.txn.commit_steps()
    inverse()
    state = t.txn.items[0].state
    _write_mine(state.partial)
    before = everything(state.partial)
    others = [t.dest, state.fallback, t.dest.with_name("app-handover-2")][:taken]
    for other in others:
        other.mkdir()  # an empty folder is somebody's too
    t.again()
    t.txn.discard()
    (at,) = {t.dest.parent / name for name in os.listdir(t.dest.parent)} - set(others)
    assert everything(at) == before and not any(os.listdir(other) for other in others)
    assert f"{t.dest} stays (it is {at} now)" in "; ".join(t.txn.warnings)


def _undone(t: Trip) -> Path:
    """Taken back, not deleted yet; where the folder is."""
    ((_, _, inverse),) = t.txn.commit_steps()
    inverse()
    return t.txn.items[0].state.partial


@pytest.mark.parametrize("where", ["dir", "dir/sub"])
@BOTH
def test_a_link_in_the_place_of_a_folder_does_not_lead_the_deletion_out(trip, monkeypatch, kind, where):
    """★ Before each call of the deletion somebody moves a folder of the project away and puts a link there, to a copy
    of his own that holds the same: nobody touches that copy, and what he has moved away loses one file at most, the
    one that is deleted in that moment. Mutants: links are followed; nobody asks whether the folder is still there."""
    first, swaps, losses = trip(kind), 0, 0
    counted = Stop()
    _undone(first)
    with monkeypatch.context() as m:
        m.setattr(newfolder, "os", counted)
        first.txn.discard()
    every = 1 if kind == FOLDER or os.environ.get("CTXH_ALL_MOVES") else 7
    for at in range(1, counted.n + 1, every):
        t = first.once_more(first.at.with_name(f"at{at}"), first.dest.parent.with_name(f"at{at}") / "app")
        t.arrive()
        copied = t.dest.parent.with_name(f"copied{at}")
        shutil.copytree(t.dest / where, copied, symlinks=True)
        his, moved = (everything(copied), copied.stat().st_mtime_ns), []
        gone = newfolder.going(_undone(t))

        def swap(gone=gone, copied=copied, moved=moved) -> None:
            if (gone / where).is_dir():
                away = copied.with_name(f"moved-{copied.name}")
                os.rename(gone / where, away)
                (gone / where).symlink_to(copied)
                moved.append((away, everything(away)))

        with monkeypatch.context() as m:
            m.setattr(newfolder, "os", Stop(at, swap))
            t.txn.discard()
        assert (everything(copied), copied.stat().st_mtime_ns) == his, at
        losses += sum(bool(before.items() - everything(away).items()) for away, before in moved)
        assert not moved or ((t.dest / where).is_symlink() and "(changed)" in "; ".join(t.txn.warnings)), at
        assert not [name for name in os.listdir(t.dest.parent) if ".ctxh" in name], at
        swaps += len(moved)
    assert swaps > 3 and losses <= len([p for p in (first.dest.parent.with_name("copied1")).rglob("*") if p.is_file()])


@pytest.mark.parametrize("moves", [True, False], ids=["under its last name", "where it was"])
@BOTH
def test_what_cannot_be_deleted_is_named_and_nobody_else_deletes_it(trip, monkeypatch, kind, moves):
    """★ Mutants: the record of the workspace folder is left, and ``discard`` deletes it without a look; no message."""
    t = trip(kind)
    partial = _undone(t)
    unlink, rename = os.unlink, os.rename

    def refuse(path, **where):
        raise PermissionError(errno.EACCES, "Permission denied", os.fsdecode(path))

    def only_files(a, b, **where):
        rename(a, b, **where) if moves or where else refuse(a)

    with monkeypatch.context() as m:
        m.setattr(newfolder.os, "rename", only_files)
        m.setattr(newfolder.os, "unlink", lambda path, **where: refuse(path) if where else unlink(path))
        t.txn.discard()
    at = newfolder.going(partial) if moves else partial
    assert (at / "keep.txt").is_file() and (at / "dir/sub/deep.txt").is_file()
    assert f"is in {at} now and could not be deleted" in "; ".join(t.txn.warnings)


def test_the_folder_for_the_last_look_is_there_already(trip, monkeypatch):
    """Nobody makes one of that name by chance. What is in it is not touched all the same."""
    t = trip(FOLDER)
    gone, mkdir = newfolder.going(_undone(t)), os.mkdir

    def late(name, *args, **where):
        with contextlib.suppress(FileExistsError):
            mkdir(gone / os.fsdecode(name))
            _write_mine(gone / os.fsdecode(name))
        mkdir(name, *args, **where)

    with monkeypatch.context() as m:
        m.setattr(newfolder.os, "mkdir", late)
        t.txn.discard()
    assert _mine(t.dest.parent) == [b"mine\n"] and f"{t.dest} stays" in "; ".join(t.txn.warnings)


@pytest.mark.parametrize("links", [True, False], ids=["a file can have two names", "it cannot"])
def test_a_file_made_anew_during_the_last_look_is_not_overwritten(trip, monkeypatch, links):
    """★ The file was changed right before the last look, and somebody has made another one of that name when it gets
    its name back: both stay. Mutant: it is renamed over the new one."""
    t = trip(FOLDER)
    gone, link, rename = newfolder.going(_undone(t)), os.link, os.rename

    def changed(a, b, **where):
        if a == b"keep.txt":
            (gone / "keep.txt").write_text("first\n")
        rename(a, b, **where)

    def anew(a, b, **where):
        if not (gone / "keep.txt").exists():
            _write_mine(gone)
            os.replace(gone / "mine.txt", gone / "keep.txt")
        if not links:
            raise PermissionError(errno.EPERM, "Operation not permitted")
        link(a, b, **where)

    with monkeypatch.context() as m:
        m.setattr(newfolder.os, "rename", changed)
        m.setattr(newfolder.os, "link", anew)
        t.txn.discard()
    assert (t.dest / "keep.txt").read_text() == "mine\n" and (t.dest / "keep.txt-2").read_text() == "first\n"
    assert "keep.txt (changed)" in "; ".join(t.txn.warnings)


@BOTH
def test_the_project_is_moved_while_it_is_taken_back(trip, monkeypatch, kind):
    """★ Before each call somebody moves the whole project away and puts a link to it in its place. Both stay, and the
    place is named. Mutants: what was moved is not looked at; the link is not put back."""
    first = trip(kind)
    with monkeypatch.context() as m:
        m.setattr(newfolder, "os", counted := Stop())
        _undone(first)
    moved = carried = 0
    for at in range(1, counted.n + 1, 1 if kind == FOLDER or os.environ.get("CTXH_ALL_MOVES") else 7):
        t = first.once_more(first.at.with_name(f"at{at}"), first.dest.parent.with_name(f"at{at}") / "app")
        t.arrive()
        away = t.dest.parent.with_name(f"away{at}")
        before = everything(t.dest)

        link: list[int] = []

        def move(t=t, away=away, link=link) -> None:
            if t.dest.is_dir():
                os.rename(t.dest, away)
                t.dest.symlink_to(away)
                time.sleep(0.01)  # the clock of a file system is coarse
                link.append(os.lstat(t.dest).st_ctime_ns)

        with monkeypatch.context() as m:
            m.setattr(newfolder, "os", Stop(at, move))
            _undone(t)
        t.again()
        t.txn.discard()
        if away.exists():
            moved += 1
            carried += os.lstat(t.dest).st_ctime_ns != link[0]
            assert everything(away) == before and t.dest.is_symlink(), at
            assert os.listdir(t.dest.parent) == ["app"] and f"{t.dest} stays" in "; ".join(t.told), at
    assert moved and carried <= 1, "the link was moved, and put back, only when it came in the very moment of the move"


def test_a_link_in_its_place_is_named(trip):
    t = trip(FOLDER)
    state = t.txn.items[0].state
    os.rename(t.dest, t.dest.with_name("away"))
    t.dest.symlink_to(t.dest.with_name("away"))
    assert f"{t.dest} stays" in (newfolder.undo(state, newfolder.read(state.laid)) or "")
    t.dest.unlink()
    assert newfolder.undo(state, newfolder.read(state.laid)) is None


@BOTH
def test_a_copy_that_never_was_at_its_place_is_dropped_at_the_second_try(
    git, user_home, tmp_path, staging, cfg, store, handover_root, monkeypatch, kind
):
    """As before: it was closed for a moment. Mutant: no copy is dropped by its record any more."""
    t = Trip(kind, git, user_home, tmp_path, staging, cfg, store, handover_root / "place/app")
    rmtree, calls = shutil.rmtree, []
    monkeypatch.setattr(shutil, "rmtree", lambda *a, **k: calls.append(a) if not calls else rmtree(*a, **k))
    t.txn.discard()
    assert calls == [(t.txn.items[0].state.partial,)] and os.listdir(t.dest.parent) == []


@BOTH
def test_a_folder_that_could_not_go_back_is_not_forgotten(trip, monkeypatch, kind):
    """★ Something came in the moment of the move, and the folder could not go back then. ``discard`` puts it back.
    Mutant: ``final`` is taken out of the item whenever something was told."""
    t = trip(kind)
    rename = os.rename

    def once(a, b, **where):
        if Path(os.fsdecode(a)) != t.dest:
            raise PermissionError(errno.EACCES, "Permission denied", os.fsdecode(a))
        rename(a, b, **where)
        _write_mine(Path(b))

    ((_, _, inverse),) = t.txn.commit_steps()
    with monkeypatch.context() as m:
        m.setattr(newfolder.os, "rename", once)
        inverse()
    assert not t.dest.exists()
    t.again()
    t.txn.discard()
    assert (t.dest / "mine.txt").exists() and os.listdir(t.dest.parent) == ["app"]


@BOTH
def test_the_snapshot_is_older_than_the_step(trip, kind):
    """It does not say that the folder was at its place; the undo has found it there."""
    t = trip(kind)
    snapshot = t.txn.snapshot()
    snapshot["items"][0].update(final=None, committed=False)
    t.txn = materialize.WorkspaceTxn.restore(snapshot, t.at, t.git, t.store, RecordingJournal(), cfg=t.cfg)
    ((_, _, inverse),) = t.txn.commit_steps()
    inverse()
    _write_mine(t.txn.items[0].state.partial)
    t.again()
    t.txn.discard()
    assert os.listdir(t.dest.parent) == ["app"] and (t.dest / "mine.txt").exists()


@BOTH
def test_nobody_can_look_whether_it_is_there(trip, monkeypatch, kind):
    """The folder it lies in is closed by now: the handover ends, and says where it can be."""
    t = trip(kind)
    ((_, _, inverse),) = t.txn.commit_steps()
    inverse()
    partial = t.txn.items[0].state.partial
    before = everything(partial)

    def shut(path, **_):
        raise PermissionError(errno.EACCES, "Permission denied", str(path))

    with monkeypatch.context() as m:
        m.setattr(newfolder.companions, "there", shut)
        t.txn.discard()
    assert everything(partial) == before
    (told,) = t.txn.warnings
    assert f"{t.dest} can still be in {partial} or in {newfolder.going(partial)}, or be back at its place" in told


@BOTH
def test_what_stays_at_its_place_is_named_once(trip, monkeypatch, kind):
    """``discard`` does not look for it, also when nobody can look by then. Mutant: ``final`` stays in the item."""
    t = trip(kind)
    _write_mine(t.dest)
    ((_, _, inverse),) = t.txn.commit_steps()
    inverse()
    t.again()

    def shut(path, **_):
        raise PermissionError(errno.EACCES, "Permission denied", str(path))

    with monkeypatch.context() as m:
        m.setattr(newfolder.companions, "there", shut)
        t.txn.discard()
    assert (t.dest / "mine.txt").exists()
    assert "; ".join([*t.told, *t.txn.warnings]).count(f"{t.dest} stays") == 1


@BOTH
def test_the_system_refuses_one_call_of_the_deletion(
    git, user_home, tmp_path, staging, cfg, store, handover_root, monkeypatch, kind
):
    """Each of them once. The folder goes all the same, or goes back as it was, and nothing is left beside it."""
    first = Trip(kind, git, user_home, tmp_path / "0", staging, cfg, store, handover_root / "0/app")
    first.arrive()
    ((_, _, inverse),) = first.txn.commit_steps()
    inverse()
    monkeypatch.setattr(Stop, "CALLS", tuple(name for name in Stop.CALLS if name != "access"))  # that one answers
    with monkeypatch.context() as m:
        m.setattr(newfolder, "os", count := Stop())
        first.txn.discard()

    def refuse():
        raise PermissionError(errno.EACCES, "Permission denied")

    ends = set()
    for at in range(1, count.n + 1, 1 if kind == FOLDER else 7):
        t = first.once_more(tmp_path / str(at), handover_root / f"{at}/app")
        t.arrive()
        before = everything(t.dest)
        ((_, _, inverse),) = t.txn.commit_steps()
        inverse()
        with monkeypatch.context() as m:
            m.setattr(newfolder, "os", Stop(at, refuse))
            t.txn.discard()
        told = "; ".join(t.txn.warnings)
        left = os.listdir(t.dest.parent)
        assert left == ([t.dest.name] if told else []), (at, left, told)
        assert not told or (everything(t.dest) == before and "nothing shows whether" in told), (at, told)
        ends.add(bool(told))
    assert ends == {True, False}


@BOTH
def test_it_cannot_go_back(trip, monkeypatch, kind):
    """The system refuses every place: it stays where it is, the message says where, the handover ends. Mutant: the
    record of the workspace folder is left, and ``discard`` takes it for something to delete."""
    t = trip(kind)
    ((_, _, inverse),) = t.txn.commit_steps()
    inverse()
    partial = t.txn.items[0].state.partial
    _write_mine(partial)
    before = everything(partial)
    t.again()

    def full(*_):
        raise OSError(errno.ENOSPC, "No space left on device")

    with monkeypatch.context() as m:
        m.setattr(newfolder.os, "rename", full)
        t.txn.discard()
    assert everything(partial) == before
    assert f"{t.dest} stays (it is {partial} now)" in "; ".join(t.txn.warnings)


@pytest.mark.parametrize("die", [False, True], ids=["it goes on", "the process dies"])
@pytest.mark.parametrize("did", MEANWHILE)
@BOTH
def test_somebody_works_in_it_while_it_is_taken_back(
    git, user_home, tmp_path, staging, cfg, store, handover_root, monkeypatch, kind, did, die
):
    """★ Before each call the undo and the deletion make: nothing somebody wrote is lost, it ends, and what stays is
    named. Mutants: without the second look (``undo``, ``drop``), without the stamp in ``_delete``, ``shutil.rmtree``
    instead of it, ``going`` left out."""
    first = Trip(kind, git, user_home, tmp_path / "0", staging, cfg, store, handover_root / "0/app")
    first.arrive()
    count = Stop()
    with monkeypatch.context() as m:
        m.setattr(newfolder, "os", count)
        assert _end(first) == ""
    every = 3 if kind == FOLDER else 41
    if os.environ.get("CTXH_ALL_MOVES") or (kind == FOLDER and did == "a changed file"):
        every = 1  # the last file is read, and then deleted: one call of many
    lost, quiet, left = [], [], []
    for at in range(1 + len(did) % every, count.n + 1, every):
        t = first.once_more(tmp_path / str(at), handover_root / f"{at}/app")
        t.arrive()
        wrote: list[int] = []

        def act(t=t, wrote=wrote) -> None:
            before = len(_mine(t.dest.parent))
            MEANWHILE[did](t)
            wrote.append(len(_mine(t.dest.parent)) - before)

        with monkeypatch.context() as m:
            m.setattr(newfolder, "os", Stop(at, act, die))
            told = _end(t)
        assert wrote, at
        there = sorted(os.listdir(t.dest.parent))
        if len(_mine(t.dest.parent)) < wrote[0]:
            lost.append((at, there, told))
        if any(str(t.dest.parent / name) not in told for name in there) and did not in ELSEWHERE:
            quiet.append((at, there, told))
        if any(".ctxh" in p.name for p in t.dest.parent.rglob("*")):
            left.append((at, there, told))
    assert (lost, quiet, left) == ([], [], [])


def test_the_list_is_there_whole_or_not_at_all(tmp_path, monkeypatch):
    """A process that dies while it writes the list leaves none. Mutant: written in place."""
    (tmp_path / "f").write_text("x")
    laid = newfolder.lay(tmp_path)
    monkeypatch.setattr(newfolder.os, "fsync", lambda _: (_ for _ in ()).throw(KeyboardInterrupt))
    with pytest.raises(KeyboardInterrupt):
        newfolder.write(tmp_path / "s/list", laid)
    assert newfolder.read(tmp_path / "s/list") is None and not (tmp_path / "s/list").exists()


def test_names_that_are_no_text_are_in_the_list(tmp_path):
    root = tmp_path / "r"
    root.mkdir()
    for name in (b"n\xe4me", b"b64:abc", b"new\nline"):
        (root / os.fsdecode(name)).write_text("x")
    laid = newfolder.lay(root)
    assert newfolder.read(newfolder.write(tmp_path / "list", laid)) == laid
    assert newfolder.from_dict(json.loads(json.dumps(newfolder.to_dict(laid)))) == laid
    odd = tmp_path / os.fsdecode(b"l\xefst")
    assert newfolder.from_dict(json.loads(json.dumps(newfolder.to_dict(odd)))) == odd
