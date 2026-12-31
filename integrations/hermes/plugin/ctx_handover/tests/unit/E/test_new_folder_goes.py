"""A new folder of a handover that is taken back goes while it holds what the handover put there: also when the project
has an entry with the name the plugin takes for its last look, on a system with another separator (as far as Linux can
show that), and with a snapshot from before the undo."""

from __future__ import annotations

import json
import ntpath
import os
import shutil

import pytest

from ctx_handover.engine import companions, materialize, newfolder
from ctx_handover.engine.errors import ConflictError
from ctx_handover.tests.fakes.git_fake import RecordingJournal

from .test_new_folder_stays import BOTH, FOLDER, GIT, Stop, _git, _list_of, _undone, _write_mine, everything, trip
from .test_what_stops_the_undo import _closed

__all__ = ["trip"]  # the fixture


# ---------------------------------------------------------------------------------------------------------
# An entry of the project's own with the name for the last look
# ---------------------------------------------------------------------------------------------------------

NAME = ".ctxh-gone"


def _folder(at) -> None:
    at.mkdir()
    (at / "z.txt").write_text("z\n")


OWN = {
    "an empty folder": lambda at: at.mkdir(),
    "a folder": _folder,
    "a file": lambda at: at.write_text("own\n"),
    "a link": lambda at: at.symlink_to("keep.txt"),
    "a file, in capitals": lambda at: at.with_name(NAME.upper()).write_text("own\n"),
}


@pytest.fixture
def own(trip, user_home):
    def make(what: str):
        (user_home / "notes").mkdir()
        OWN[what](user_home / "notes" / NAME)
        t = trip(FOLDER)
        assert NAME in {name.lower() for name in os.listdir(t.dest)}
        return t

    return make


@pytest.mark.parametrize("what", OWN)
def test_a_project_with_an_entry_of_that_name_goes(own, what):
    """★ Wherever the process dies. Mutant: always the same name."""
    first, counted = own(what), Stop()
    assert first.once_more(first.at.with_name("whole"), first.dest).take_back() == ""
    _undone(first)
    with pytest.MonkeyPatch.context() as m:
        m.setattr(newfolder, "os", counted)
        first.txn.discard()
    assert os.listdir(first.dest.parent) == [] and first.txn.warnings == []
    for at in range(1, counted.n + 1):
        t = first.once_more(first.at.with_name(f"at{at}"), first.dest)
        t.arrive()
        _undone(t)
        with pytest.MonkeyPatch.context() as m, pytest.raises(KeyboardInterrupt):
            m.setattr(newfolder, "os", Stop(at, die=True))
            t.txn.discard()
        t.again()
        t.txn.discard()
        assert os.listdir(first.dest.parent) == [] and t.txn.warnings == [], at


@pytest.mark.parametrize("what", OWN)
def test_what_is_new_beside_such_an_entry_is_what_the_message_names(own, what):
    """★ And after a process died in the deletion everything of the project is still there, that entry too."""
    t = own(what)
    before = everything(t.dest)
    gone = newfolder.going(_undone(t))
    with pytest.MonkeyPatch.context() as m, pytest.raises(KeyboardInterrupt):
        m.setattr(newfolder, "os", Stop(die=True))
        m.setattr(newfolder, "_delete_all", lambda *_: (_ for _ in ()).throw(KeyboardInterrupt))
        t.txn.discard()
    _write_mine(gone)
    t.again()
    t.txn.discard()
    told = "; ".join(t.txn.warnings)
    after = everything(t.dest)
    assert after.pop("mine.txt")[1] == b"mine\n" and after == before
    assert "mine.txt (new)" in told and "ctxh-gone" not in told.lower(), told


def test_the_name_is_free_on_every_disk():
    """★ Some take ``A`` and ``a`` for the same. Mutant: the names are compared as they are."""
    has = dict.fromkeys([b".CTXH-gone", b".ctxh-gone-2", b"dir", b"dir/.ctxh-gone-3"], ("file", 0, 0, ""))
    assert newfolder.Laid(has).last == b".ctxh-gone-3"
    assert newfolder.Laid({b"dir/.ctxh-gone": ("file", 0, 0, "")}).last == NAME.encode()


def test_one_that_somebody_made_there_is_named(trip):
    t = trip(FOLDER)
    (t.dest / NAME).mkdir()
    assert f"{NAME} (new)" in t.take_back() and (t.dest / NAME).is_dir()


class Empty:
    """An empty folder that somebody makes. It is held open, so that nothing else can be taken for it."""

    def __init__(self, at, mode: int = 0o777):
        at.mkdir(mode)
        self.at, self.fd = at, os.open(at, os.O_RDONLY)

    def stays(self) -> bool:
        """Is it still there, whatever its name is now?"""
        links = os.fstat(self.fd).st_nlink
        os.close(self.fd)
        return links > 0


def _each_death(first, *, undo: bool = False, prepared=lambda t: None):
    """The same project once more for each call at which the process has died in ``discard`` (``undo``: or before)."""

    def work(t):
        if undo:
            _undone(t)
        t.txn.discard()

    if not undo:
        _undone(first)
    with pytest.MonkeyPatch.context() as m:
        m.setattr(newfolder, "os", counted := Stop())
        work(first)
    for at in range(1, counted.n + 1, 1 if first.kind == FOLDER or os.environ.get("CTXH_ALL_MOVES") else 7):
        t = first.once_more(first.at.with_name(f"at{at}"), first.dest.parent.with_name(f"at{at}") / "app")
        prepared(t)
        t.arrive()
        if not undo:
            _undone(t)
        with pytest.MonkeyPatch.context() as m, pytest.raises(KeyboardInterrupt):
            m.setattr(newfolder, "os", Stop(at, die=True))
            work(t)
        t.again()
        yield t, at


def _lies(t):
    """Where the new folder is."""
    partial = t.txn.items[0].state.partial
    return next((at for at in (partial, newfolder.going(partial), t.dest) if at.is_dir()), None)


@pytest.mark.parametrize("listed", ["by this version", "by 0.1.22"])
@pytest.mark.parametrize(("what", "name"), [(None, NAME), ("a folder", NAME + "-2")])
def test_an_empty_folder_of_somebodys_with_that_name_stays(trip, own, what, name, listed):
    """★ Wherever the process has died before he makes it. The folder of the plugin's own goes all the same: when
    nobody has made one, nothing stays. Mutants: the name has no mark; the permissions are not asked."""

    def old(t) -> None:
        if listed != "by this version":
            data = json.loads(_list_of(t).read_text())
            _list_of(t).write_text(json.dumps({key: data[key] for key in ("staged", "entries")}))

    made = 0
    for t, at in _each_death(own(what) if what else trip(FOLDER), prepared=old):
        folder = _lies(t)
        mine = Empty(folder / name) if folder and not os.path.lexists(folder / name) else None
        t.txn.discard()
        if mine is None:
            assert os.listdir(t.dest.parent) == [] and t.txn.warnings == [], at
            continue
        made += 1
        assert mine.stays() and (t.dest / name).is_dir(), at
        (told,) = t.txn.warnings
        assert f"{t.dest} stays" in told and f"{name} (new)" in told, at
    assert made


@pytest.mark.parametrize("hidden", ["to be deleted", "being deleted"])
@BOTH
def test_an_empty_folder_of_somebodys_with_a_hidden_name_of_the_new_one_stays(trip, kind, hidden):
    """★ The new folder goes, or stays and is named. Mutants: it counts for the one that was prepared; the new folder
    is renamed over it."""
    made = 0
    for t, at in _each_death(trip(kind), undo=True):
        partial = t.txn.items[0].state.partial
        place = partial if hidden == "to be deleted" else newfolder.going(partial)
        mine = None if place.is_dir() else Empty(place)
        there = everything(t.dest) if t.dest.is_dir() else None
        if there:
            ((_, _, inverse),) = t.txn.commit_steps()
            inverse()
        t.txn.discard()
        told = "; ".join(t.txn.warnings)
        if mine is None:
            assert os.listdir(t.dest.parent) == [] and told == "", at
            continue
        made += 1
        assert mine.stays() and place.is_dir() and str(place) in told, at
        if there and hidden == "to be deleted":
            assert everything(t.dest) == there and f"{t.dest} stays, with everything in it" in told, at
        else:
            assert os.listdir(t.dest.parent) == [place.name], at
    assert made


@pytest.mark.parametrize("inode", ["any", "of the deleted one"])
@BOTH
def test_an_empty_folder_made_where_the_deleted_one_was_stays(trip, monkeypatch, kind, inode):
    """★ It can have the inode of that one: ext4 gives it to the next folder, not always at once. Mutant: when it was
    made is not asked."""
    t = trip(kind)
    partial = _undone(t)
    _dies(t, monkeypatch)
    assert os.listdir(t.dest.parent) == []
    mine = Empty(partial)
    if inode != "any":
        if not companions.made(partial):
            pytest.skip("this file system does not say when a folder was made")
        data = json.loads(_list_of(t).read_text())
        data["which"][0] = os.stat(partial).st_ino
        _list_of(t).write_text(json.dumps(data))
    t.again()
    t.txn.discard()
    assert mine.stays() and os.listdir(t.dest.parent) == [partial.name]
    assert f"{partial} stays: it is not the folder any more" in "; ".join(t.txn.warnings)


@BOTH
def test_an_empty_folder_with_the_hidden_name_is_not_taken_for_the_project(trip, kind):
    """★ The process died when the new folder was at its place, before it could say so. Mutant: what has the name counts
    for what was prepared."""
    t = trip(kind)
    before = everything(t.dest)
    snapshot = t.txn.snapshot()
    snapshot["items"][0].update(final=None, committed=False)
    t.txn = materialize.WorkspaceTxn.restore(snapshot, t.at, t.git, t.store, RecordingJournal(), cfg=t.cfg)
    mine = Empty(t.txn.items[0].state.partial)
    t.arrive()
    assert t.txn.dests()[0][1] == str(t.dest) and everything(t.dest) == before
    assert mine.stays() and sorted(os.listdir(t.dest.parent)) == [mine.at.name, "app"]


# ---------------------------------------------------------------------------------------------------------
# Another separator
# ---------------------------------------------------------------------------------------------------------


class Windows:
    """The ``os`` of a system that has another separator and no descriptors of folders."""

    name, sep, path, supports_dir_fd = "nt", "\\", ntpath, frozenset()

    def __getattr__(self, name):
        real = getattr(os, name)
        if name not in Stop.CALLS:
            return real

        def call(*args, **at):
            assert not {way for key, way in at.items() if key.endswith("dir_fd")} - {None}, (name, at)
            return real(*(arg.replace(b"\\", b"/") if isinstance(arg, bytes) else arg for arg in args), **at)

        return call


@pytest.fixture
def windows(monkeypatch):
    monkeypatch.setattr(newfolder, "os", Windows())
    monkeypatch.setattr(newfolder, "_BY_FOLDER", False)


@BOTH
def test_a_folder_that_was_only_looked_at_goes_there_too(windows, trip, kind):
    """★ Mutant: the names with the separator of the system. ``.git/index`` is not known then."""
    t = trip(kind)
    assert not [name for name in json.loads(_list_of(t).read_text())["entries"] if "\\" in name]
    os.utime(t.dest / "keep.txt", (1, 1))
    if kind == GIT:
        before = (t.dest / ".git/index").read_bytes()
        _git(t.dest, "status", "--short")
        assert (t.dest / ".git/index").read_bytes() != before
    assert t.take_back(anew=True) == ""
    assert os.listdir(t.dest.parent) == []


@BOTH
def test_a_list_that_0_1_22_wrote_there(windows, trip, kind):
    t = trip(kind)
    laid = json.loads(_list_of(t).read_text())
    laid["entries"] = {name.replace("/", "\\"): entry for name, entry in laid["entries"].items()}
    _list_of(t).write_text(json.dumps(laid))
    assert t.take_back(anew=True) == ""
    assert os.listdir(t.dest.parent) == []


@pytest.mark.parametrize("above", ["dir", "."])
def test_a_link_further_up_does_not_lead_out_there(windows, trip, monkeypatch, above):
    """★ When the deletion comes to a folder, a link has the place of one above it, or of the whole new folder, and
    leads to a copy that holds the same: nobody touches that copy. Mutant: only the last folder of the way is looked
    at."""
    t = trip(FOLDER)
    copied, gone = t.dest.parent.with_name("copied"), newfolder.going(_undone(t))
    whole = above == "."
    real, begun = newfolder._Held.folder, []

    def folder(self, rel, **how):
        if how and rel.endswith(b"sub") and not begun:
            begun.append(rel)
            shutil.copytree(gone / above, copied, symlinks=True, ignore=shutil.ignore_patterns(NAME))
            os.rename(gone if whole else gone / above, copied.with_name("moved"))
            (gone if whole else gone / above).symlink_to(copied)
            begun.append(everything(copied))
        return real(self, rel, **how)

    monkeypatch.setattr(newfolder._Held, "folder", folder)
    t.txn.discard()
    assert begun and everything(copied) == begun[1]
    told = "; ".join(t.txn.warnings)
    assert (gone if whole else t.dest / above).is_symlink() and (str(gone) if whole else f"{t.dest} stays") in told


# ---------------------------------------------------------------------------------------------------------
# Git writes the index anew
# ---------------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("umask", [0o077, 0o002, 0o022])
def test_git_status_of_a_program_with_another_umask_is_no_change(trip, umask):
    """★ Git gives the index the permissions of the one who calls it. Mutant: they have to be those from before."""
    t = trip(GIT)
    index = t.dest / ".git/index"
    os.utime(t.dest / "keep.txt", (1, 1))
    before, was = index.read_bytes(), os.umask(umask)
    try:
        _git(t.dest, "status", "--short")
    finally:
        os.umask(was)
    assert index.read_bytes() != before and index.stat().st_mode & 0o777 == 0o666 & ~umask
    assert t.take_back() == ""
    assert os.listdir(t.dest.parent) == []


def test_other_permissions_of_an_index_nobody_has_written_are_a_change(trip):
    t = trip(GIT)
    (t.dest / ".git/index").chmod(0o640)
    assert f"{t.dest} stays" in t.take_back() and (t.dest / ".git/index").stat().st_mode & 0o777 == 0o640


# ---------------------------------------------------------------------------------------------------------
# The snapshot is from before the undo
# ---------------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("last", ["as it was", "with a file of somebody", "its deletion had begun"])
@BOTH
def test_the_snapshot_is_from_before_the_undo(trip, monkeypatch, kind, last):
    """★ It says that the folder is at its place. Nothing is left under a hidden name, and nothing is lost. Mutant:
    ``discard`` goes by the snapshot alone."""
    t = trip(kind)
    snapshot, before = t.txn.snapshot(), everything(t.dest)
    assert snapshot["items"][0]["committed"] is True
    partial = _undone(t)
    if last == "with a file of somebody":
        _write_mine(partial)
    if last == "its deletion had begun":
        with monkeypatch.context() as m, pytest.raises(KeyboardInterrupt):
            m.setattr(newfolder, "os", Stop(die=True))
            m.setattr(newfolder, "_delete_all", lambda *_: (_ for _ in ()).throw(KeyboardInterrupt))
            t.txn.discard()
        assert os.listdir(t.dest.parent) == [newfolder.going(partial).name]
    t.txn = materialize.WorkspaceTxn.restore(snapshot, t.at, t.git, t.store, RecordingJournal(), cfg=t.cfg)
    t.txn.discard()
    if last == "with a file of somebody":
        after = everything(t.dest)
        assert after.pop("mine.txt")[1] == b"mine\n" and after == before
        assert "mine.txt (new)" in "; ".join(t.txn.warnings)
    assert os.listdir(t.dest.parent) == (["app"] if last == "with a file of somebody" else [])


@BOTH
def test_a_folder_that_was_put_back_is_named_when_the_note_about_it_is_damaged(trip, kind):
    """★ A process that died had put it back, and had written down what to say of it. Mutant: nobody says anything."""
    t = trip(kind)
    os.rename(_undone(t), t.dest)
    t.txn._steps.put("stays:w0", {"told": "it stays"})
    record = t.txn._steps._path("stays:w0")
    record.write_text(record.read_text().replace('"it stays"', "1e1000"))
    t.again()
    with pytest.raises(ConflictError, match="malformed workspace step record"):
        t.txn.discard()
    assert f"{t.dest} stays" in "; ".join(t.txn.warnings) and (t.dest / "keep.txt").exists()


@BOTH
def test_a_project_at_its_place_is_not_dropped(trip, monkeypatch, kind):
    """Its step stands. The same when nobody can look whether it has been put aside."""
    t = trip(kind)
    before = everything(t.dest)

    def shut(path):
        raise PermissionError(13, "Permission denied", str(path))

    with monkeypatch.context() as m:
        m.setattr(materialize.companions, "there", shut)
        t.txn.discard()
    assert everything(t.dest) == before and t.txn.warnings == []
    t.txn.discard()
    assert everything(t.dest) == before and t.txn.warnings == []


# ---------------------------------------------------------------------------------------------------------
# What stays under a hidden name is named
# ---------------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("landed", [False, True], ids=["only prepared", "taken back"])
@BOTH
def test_a_folder_under_its_hidden_name_is_named(trip, kind, landed):
    """★ ``aside`` says where it is, whether its deletion had begun or not, and not twice."""
    t = trip(kind)
    if not landed:
        t = t.once_more(t.at.with_name("second"), t.dest.with_name("other"))
    partial = _undone(t) if landed else t.txn.items[0].state.partial
    for at in (partial, newfolder.going(partial)):
        if at != partial:
            os.rename(partial, at)
        (told,) = t.txn.aside()
        assert f"{t.dest} is in {at} (delete it" in told
        assert "until the handover has ended" in t.txn.aside(waits=True)[0]
        assert t.txn.aside(f"nobody could delete {at}") == []
    shutil.rmtree(at)
    assert t.txn.aside() == []


@BOTH
def test_what_was_only_prepared_and_cannot_be_deleted_is_named(trip, monkeypatch, kind):
    """★ It stayed without a word. Mutant: ``discard`` does not ask ``aside``."""
    first = trip(kind)
    t = first.once_more(first.at.with_name("second"), first.dest.with_name("other"))
    partial = t.txn.items[0].state.partial
    with monkeypatch.context() as m:
        m.setattr(shutil, "rmtree", lambda *_, **__: None)
        t.txn.discard()
    assert partial.is_dir() and [f"is in {partial} (delete it" in told for told in t.txn.warnings] == [True]


@BOTH
def test_what_was_only_prepared_and_nobody_can_look_at_is_named(trip, monkeypatch, kind):
    """The folder it is in may not be entered by now."""
    first = trip(kind)
    t = first.once_more(first.at.with_name("second"), first.dest.with_name("other"))
    partial = t.txn.items[0].state.partial

    def shut(path):
        raise PermissionError(13, "Permission denied", str(path))

    with monkeypatch.context() as m:
        m.setattr(shutil, "rmtree", lambda *_, **__: None)
        m.setattr(materialize.companions, "there", shut)
        t.txn.discard()
    assert [f"can still be in {partial} (delete it" in told for told in t.txn.warnings] == [True]


def _dies(t, monkeypatch, meanwhile=lambda m: None) -> None:
    """``discard``, and the process is killed when all is said of the new folder, before the handover has ended."""

    def die(*_):
        raise KeyboardInterrupt

    with monkeypatch.context() as m, pytest.raises(KeyboardInterrupt):
        m.setattr(materialize.WorkspaceTxn, "_drop_recorded", die)
        meanwhile(m)
        t.txn.discard()


@pytest.mark.parametrize("last", ["taken back", "its deletion had begun", "put back"])
@BOTH
def test_nobody_can_look_where_it_is(trip, monkeypatch, kind, last):
    """★ The folder it is in may not be entered: the message names every place where it can be, wherever a process that
    died has left it. Later it can be entered again, and what is said then is what is so. Mutants: the message has one
    name only; it is written down for the next try, over what the process that died had said."""
    t = trip(kind)
    partial = _undone(t)
    gone = newfolder.going(partial)
    if last == "its deletion had begun":
        with monkeypatch.context() as m, pytest.raises(KeyboardInterrupt):
            m.setattr(newfolder, "_delete_all", lambda *_: (_ for _ in ()).throw(KeyboardInterrupt))
            t.txn.discard()
    if last == "put back":
        _write_mine(partial)
        _dies(t, monkeypatch)
    at = {"taken back": partial, "its deletion had begun": gone, "put back": t.dest}[last]
    assert os.listdir(t.dest.parent) == [at.name]
    before = everything(at)
    t.again()
    where = f"the new folder {t.dest} can still be in {partial} or in {gone}, or be back at its place or beside it"
    with monkeypatch.context() as m:
        _closed(m, t.dest.parent)
        assert t.txn.aside() == [f"what the handover had prepared for {where} (delete it if you do not want it)"]
        assert t.txn.aside(waits=True) == [f"until the handover has ended, what it had prepared for {where}"]
    _dies(t, monkeypatch, lambda m: _closed(m, t.dest.parent))
    assert [where in told for told in t.txn.warnings] == [True] and everything(at) == before
    t.again()
    t.txn.discard()
    if last == "put back":
        assert everything(at) == before
        (told,) = t.txn.warnings
        assert f"{t.dest} stays, with everything in it" in told and "mine.txt (new)" in told
    else:
        assert os.listdir(t.dest.parent) == [] and t.txn.warnings == []


@pytest.mark.parametrize("last", ["it could not be deleted", "it could not go back", "it went back"])
@BOTH
def test_what_is_gone_by_the_next_try_is_not_named(trip, monkeypatch, kind, last):
    """★ A process that died had written down where the folder was. By the next try it can be deleted, or somebody has
    done that. Mutant: the note is told without a look at that place."""
    t = trip(kind)
    partial = _undone(t)
    unlink = os.unlink

    def refuse(*args, **_):
        raise PermissionError(13, "Permission denied", str(args[0]))

    def only_here(path, **where):
        refuse(path) if where else unlink(path)

    if last != "it could not be deleted":
        _write_mine(partial)
    _dies(
        t,
        monkeypatch,
        {
            "it could not be deleted": lambda m: m.setattr(newfolder.os, "unlink", only_here),
            "it could not go back": lambda m: m.setattr(newfolder.os, "rename", refuse),
            "it went back": lambda m: None,
        }[last],
    )
    at = {"it could not be deleted": newfolder.going(partial), "it could not go back": partial, "it went back": t.dest}
    assert os.listdir(t.dest.parent) == [at[last].name] and str(at[last]) in "; ".join(t.txn.warnings)
    if last != "it could not be deleted":
        shutil.rmtree(at[last])
    t.again()
    t.txn.discard()
    assert os.listdir(t.dest.parent) == [] and t.txn.warnings == []


@pytest.mark.parametrize("landed", [False, True], ids=["only prepared", "taken back"])
@BOTH
def test_the_folder_above_is_closed_while_nobody_finds_it(trip, monkeypatch, kind, landed):
    """★ It is not under its first name, and then nobody can look any more: that name is not told. Mutant: what the
    first look has shown is forgotten."""
    t = trip(kind)
    if not landed:
        t = t.once_more(t.at.with_name("second"), t.dest.with_name("other"))
    partial = _undone(t) if landed else t.txn.items[0].state.partial
    shutil.rmtree(partial)
    there = materialize.companions.there

    def then_shut(path):
        if path == newfolder.going(partial):
            raise PermissionError(13, "Permission denied", str(path))
        return there(path)

    with monkeypatch.context() as m:
        m.setattr(materialize.companions, "there", then_shut)
        assert t.txn.aside() == t.txn.aside(waits=True) == []
