"""A machine that receives a folder back deletes there only what the sender deleted, and puts only what arrived over a
file (0.1.9).

Every case is a round trip over the entries the orchestration uses (``pack_plan_item``, ``WorkspaceTxn``): A hands its
folder to B, B works on, A receives it back in place. Until 0.1.8 a path that was missing in what B sent counted as
deleted, whatever the reason: too large, held back by the policy, ignored there, no regular file, unreadable.
"""

from __future__ import annotations

import dataclasses
import errno
import os
import shutil
import time
from pathlib import Path

import pytest

from ctx_handover.engine import filetree, gitapply, gitops, gitpack, materialize
from ctx_handover.engine.gitops import GitEnvSpec, GitProbe
from ctx_handover.engine.model import (
    DestMode,
    Include,
    ItemKind,
    ItemRole,
    MapRow,
    Origin,
    PlanItem,
    TargetDecision,
)
from ctx_handover.engine.paths import PlatformRules
from ctx_handover.tests.fakes.git_fake import DirBlockStore
from ctx_handover.tests.fakes.repo_builder import RepoBuilder, tree_digest
from ctx_handover.tests.unit.E._support import env_facts, make_cfg

KEY = "-----BEGIN PRIVATE KEY-----\nMIIEfake\n-----END PRIVATE KEY-----\n"
MINE = "only here\n"
ENV = ".env"


def _item(kind: ItemKind, source: Path) -> PlanItem:
    return PlanItem(
        item_id="w0",
        kind=kind,
        source_path=str(source),
        role=ItemRole.PRIMARY,
        origin=Origin.CWD,
        include=Include.YES,
        reasons=("cwd",),
        size_estimate=1000,
    )


def _source(repo: Path) -> GitEnvSpec:
    return GitEnvSpec(profile="source", ceiling=repo.parent)


class Trip:
    """A's folder ``self.a``, its copy at B ``self.b``, and the way back."""

    def __init__(self, git, tmp_path: Path, home: Path, hermes_home: Path, root: Path, kind: ItemKind):
        self.git, self.tmp, self.home, self.hermes_home, self.kind = git, tmp_path, home, hermes_home, kind
        self.cfg = make_cfg(home, hermes_home)
        self.store = DirBlockStore(tmp_path / "trip-store")
        self.root = root
        self.a = home / "proj"
        self.b = root / "proj"
        self.jobs = 0
        self.row: MapRow | None = None
        self.in_row: MapRow | None = None
        self.warnings: list[str] = []
        self.skipped: list = []
        self.events: list[tuple[str, str, dict]] = []
        self.since: float | None = None

    def pack(self, src: Path, *, basis=(), cfg=None) -> materialize.PackedItem:
        self.jobs += 1
        return materialize.pack_plan_item(
            _item(self.kind, src),
            git=self.git,
            store=self.store,
            cfg=cfg or self.cfg,
            workdir=self.tmp / f"pack{self.jobs}",
            created_at=1_762_646_400.0,
            basis_candidates=basis,
            since=self.since,
        )

    def txn(self, n: int | None = None) -> materialize.WorkspaceTxn:
        return materialize.WorkspaceTxn(
            f"01JOBRETURN0000000000{(n or self.jobs):05d}",
            self.tmp / f"staging{n or self.jobs}",
            self.git,
            self.store,
            lambda *e: self.events.append(e),
            cfg=self.cfg,
            workspace_root=str(self.root),
        )

    def go(self, *, cfg=None, rules=None) -> materialize.PackedItem:
        """``rules``: B's machine (what names it takes)."""
        out = self.pack(self.a, cfg=cfg)
        txn = self.txn()
        txn.rules = rules or txn.rules
        txn.prepare_item(
            _item(self.kind, self.a), TargetDecision("w0", str(self.b), DestMode.FRESH, "workspace-root"), out.doc
        )
        self.commit(txn)
        self.warnings = list(txn.warnings)
        self.row = MapRow(str(self.a), "peer", str(self.b), "out", state=out.state)
        self.row_b = MapRow(str(self.b), "peer", str(self.a), "in", state=txn.map_states()["w0"])
        return out

    @staticmethod
    def commit(txn) -> None:
        for _name, forward, _inverse in txn.commit_steps():
            forward()

    def basis(self, repo: Path) -> tuple[str, ...]:
        return GitProbe(self.git).ref_tips(str(repo)) if self.kind is ItemKind.GIT_REPO else ()

    def prepare_back(self, *, cfg=None, doc=None) -> materialize.WorkspaceTxn:
        """B packs, A prepares; ``doc`` changes the pack item (an older sender)."""
        back = self.pack(self.b, basis=self.basis(self.a), cfg=cfg)
        self.doc = doc(back.doc) if doc is not None else back.doc
        txn = self.txn()
        txn.prepare_item(
            _item(self.kind, self.b),
            TargetDecision("w0", str(self.a), DestMode.RETURN, "return-mapping"),
            self.doc,
            out_row=self.row,
            in_row=self.in_row,
        )
        self.row_b_out = MapRow(str(self.b), "peer", str(self.a), "out", state=back.state)
        return txn

    def back(self, *, cfg=None, doc=None) -> Path:
        """The whole way back; returns where it landed (``self.a`` when in place)."""
        txn = self.prepare_back(cfg=cfg, doc=doc)
        self.commit(txn)
        self.landed(txn)
        return Path(txn.dests()[0][1])

    def forth(self, *, cfg=None) -> Path:
        """A hands the folder over once more, and B gets it back in the place it handed it away from."""
        out = self.pack(self.a, basis=self.basis(self.b), cfg=cfg)
        txn = self.txn()
        decision = TargetDecision("w0", str(self.b), DestMode.RETURN, "return-mapping")
        txn.prepare_item(
            _item(self.kind, self.a), decision, out.doc, out_row=self.row_b_out, in_row=getattr(self, "row_b", None)
        )
        self.commit(txn)
        self.warnings = list(txn.warnings)
        self.row = MapRow(str(self.a), "peer", str(self.b), "out", state=out.state)
        self.row_b = MapRow(str(self.b), "peer", str(self.a), "in", state=txn.map_states()["w0"])
        return Path(txn.dests()[0][1])

    def landed(self, txn) -> None:
        self.warnings, self.skipped = list(txn.warnings), list(txn.skipped)
        self.in_row = MapRow(str(self.a), "peer", str(self.b), "in", state=txn.map_states()["w0"])

    def named(self, name: str) -> bool:
        return any("kept here" in w and name in w for w in self.warnings)


@pytest.fixture
def trip(git, tmp_path, user_home, hermes_home, handover_root):
    def make(kind: ItemKind) -> Trip:
        return Trip(git, tmp_path, user_home, hermes_home, handover_root, kind)

    return make


@pytest.fixture
def folder(trip) -> Trip:
    t = trip(ItemKind.FILE_TREE)
    (t.a / "sub").mkdir(parents=True)
    for rel in ("w.txt", "u.txt", "gone.txt", "sub/d.txt"):
        (t.a / rel).write_text(MINE)
    t.go()
    return t


@pytest.fixture
def repo(trip) -> Trip:
    """A's repository: ``w.txt`` tracked and edited, ``s.txt`` staged and edited once more, ``u.txt``, ``gone.txt`` and
    ``sub/d.txt`` untracked, ``clean.txt`` tracked and unchanged."""
    t = trip(ItemKind.GIT_REPO)
    r = t.ra = RepoBuilder.init(t.a)
    for rel in ("w.txt", "s.txt", "clean.txt"):
        r.write(rel, "committed\n")
    r.commit_all("one")
    r.write("s.txt", "staged here\n")
    r.add("s.txt")
    r.write("new.txt", "staged new\n")
    r.add("new.txt")
    for rel in ("w.txt", "s.txt", "new.txt", "u.txt", "gone.txt", "sub/d.txt"):
        r.write(rel, MINE)
    t.go()
    t.rb = RepoBuilder(t.b)
    return t


def _grown(t: Trip, *rels: str):
    """B's files grow over its size limit."""
    for rel in rels:
        (t.b / rel).write_text(MINE + "x" * 3_000_000)
    return make_cfg(t.home, t.hermes_home, max_file_bytes=2_000_000)


# -- the nearest case: a secret released on the way there and not on the way back -------------------------------


@pytest.mark.parametrize("kind", ["folder", "repo"])
@pytest.mark.parametrize("name", [".env", ".env-prod", ".sqlite_history"])
def test_a_secret_released_on_the_way_there_survives_the_way_back(kind, name, request):
    """``/handover to laptop --include-secret .env``, then back without the option: the laptop holds the file back, and
    A's own copy was deleted. The same for a name that only the newer version holds back (0.1.8: ``.env-prod``)."""
    t = request.getfixturevalue(kind)
    (t.a / name).write_text("TOKEN=only here\n")
    shutil.rmtree(t.b)
    t.go(cfg=make_cfg(t.home, t.hermes_home, include_secret=(str(t.a / name),)))
    assert (t.b / name).read_text() == "TOKEN=only here\n", "it went along"
    (t.b / "w.txt").write_text("edited there\n")
    assert t.back() == t.a
    assert (t.a / name).read_text() == "TOKEN=only here\n"
    assert (t.a / "w.txt").read_text() == "edited there\n"
    assert t.named(name)


# -- what never arrived there --------------------------------------------------------------------------------------

NO_CASE = PlatformRules(windows=False, case_insensitive=True)
WINDOWS = PlatformRules(windows=True, case_insensitive=True)
UMLAUT = "\u00c3\u0084nderung.txt"
"""An umlaut read as Latin-1 once: no machine takes U+0084."""
THERE = {
    "control": (UMLAUT, None),
    "windows": ("a:b.txt", PlatformRules(windows=True, case_insensitive=True)),
    "case": ("Foo.txt", PlatformRules(windows=False, case_insensitive=True)),
}


@pytest.mark.parametrize("older", [False, True])
@pytest.mark.parametrize("commits", [0, 1])
@pytest.mark.parametrize("kind", [ItemKind.FILE_TREE, ItemKind.GIT_REPO], ids=["folder", "repo"])
@pytest.mark.parametrize("case", THERE)
def test_what_the_other_machine_never_had_is_not_deleted(trip, case, kind, commits, older):
    """One name B does not take: it leaves the file out, or does not check the repository out at all, or has one file
    for two names. What does not come back from there was not deleted there."""
    name, rules = THERE[case]
    names = [name, "ok.txt", "sub/deep.txt", *(["foo.txt"] if case == "case" else [])]
    t = trip(kind)
    (t.a / "sub").mkdir(parents=True)
    if kind is ItemKind.GIT_REPO:
        t.ra = RepoBuilder.init(t.a)
        for rel in names if commits else ():
            t.ra.write(rel, f"{rel} committed\n")
        if commits:
            t.ra.commit_all("one")
    for rel in names:
        (t.a / rel).write_text(f"{rel} of today\n")
    before = tree_digest(t.a)
    t.go(rules=rules)
    if kind is ItemKind.FILE_TREE:
        assert any("not put here" in w for w in t.warnings), "the way there says so already"
    where = t.back(doc=_older if older else None)
    assert tree_digest(t.a) == before
    if kind is ItemKind.FILE_TREE:
        assert where == t.a and any("may not have been accepted there" in w for w in t.warnings), t.warnings
    elif case != "case":
        assert where != t.a


def _merged(b: Path) -> None:
    """What a file system without upper and lower case makes of ``Docs/`` and ``docs/``."""
    if (b / "docs").is_dir():
        os.rename(b / "docs/b.txt", b / "Docs/b.txt")
        (b / "docs").rmdir()


def _decomposed(b: Path) -> None:
    """What HFS+ makes of a name (another Unicode form)."""
    os.rename(b / "\u00fcbung.txt", b / "u\u0308bung.txt")


BESIDE = {  # what A has, B's rules, what B's file system does with it, what does not come back under its name
    "file-folder": (("Build/x.txt", "build"), NO_CASE, None, {"build"}),
    "file-empty-folder": (("Build/", "build"), NO_CASE, None, {"build"}),
    "deep": (("src/Lib/a.py", "src/lib"), NO_CASE, None, {"src/lib"}),
    "folder-folder": (("Docs/a.txt", "docs/b.txt"), NO_CASE, _merged, {"docs/b.txt"}),
    "unicode": (("\u00fcbung.txt",), NO_CASE, _decomposed, {"\u00fcbung.txt"}),
    "too-long": (("d" * 150 + "/" + "e" * 150 + ".txt",), WINDOWS, None, {"d" * 150 + "/" + "e" * 150 + ".txt"}),
    "link-chain": (("ok.txt", "con -> ok.txt", "latest -> con"), WINDOWS, None, {"con", "latest"}),
}


@pytest.mark.parametrize("older", [False, True], ids=["B-0.1.9", "B-0.1.8"])
@pytest.mark.parametrize("case", BESIDE)
def test_folder_what_has_no_place_beside_another_name_there_stays(trip, case, older):
    """A name B's file system cannot keep beside another one, or keeps in another form: it is not there because it never
    was, or it is there under the other name. What was really deleted there still goes."""
    rels, rules, disk, lost = BESIDE[case]
    t = trip(ItemKind.FILE_TREE)
    for rel in (*rels, "gone.txt"):
        rel, _, target = rel.partition(" -> ")
        (t.a / rel).parent.mkdir(parents=True, exist_ok=True)
        if rel.endswith("/"):
            (t.a / rel).mkdir()
        elif target:
            os.symlink(target, t.a / rel)
        else:
            (t.a / rel).write_text(f"{rel} of today\n")
    before = tree_digest(t.a)
    t.go(rules=rules)
    if disk is not None:
        disk(t.b)
    assert not any(os.path.lexists(t.b / rel) for rel in lost), "this case has to be one"
    (t.b / "gone.txt").unlink()
    assert t.back(doc=_older if older else None) == t.a
    after = tree_digest(t.a)
    assert {k: v for k, v in after.items() if k in before} == {k: v for k, v in before.items() if k != b"gone.txt"}
    said = "\n".join(t.warnings)
    assert all(rel in said for rel in lost) and "may not have been accepted there" in said and "gone.txt" not in said


def test_folder_a_name_that_only_changed_its_letters_there_is_a_new_name(trip):
    """Nothing else here has that name: the old one was deleted there."""
    t = trip(ItemKind.FILE_TREE)
    t.a.mkdir(parents=True)
    (t.a / "Readme").write_text(MINE)
    (t.a / "sub").mkdir()
    t.go()
    os.rename(t.b / "Readme", t.b / "README")
    assert t.back() == t.a
    assert sorted(p.name for p in t.a.iterdir()) == ["README", "sub"]


@pytest.mark.parametrize("missing", ["build", "Build/x.txt"])
def test_git_a_file_and_a_folder_of_one_name_have_one_place_there(trip, missing):
    """Which of the two is there depends on the order git writes them in; the other one was not deleted."""
    t = trip(ItemKind.GIT_REPO)
    t.ra = RepoBuilder.init(t.a)
    for rel in ("build", "Build/x.txt", "Docs/a.txt", "docs/b.txt"):
        t.ra.write(rel, f"{rel}\n")
    t.ra.commit_all("one")
    t.go(rules=NO_CASE)
    (said,) = t.warnings
    assert "only one file of each pair" in said and "'build'/'Build/x.txt'" in said and "ocs/" not in said
    (t.b / missing).unlink()
    before = tree_digest(t.a)
    assert t.back() != t.a and tree_digest(t.a) == before
    (t.b / missing).parent.mkdir(exist_ok=True)
    (t.b / missing).write_text(f"{missing}\n")
    (t.b / "docs/b.txt").unlink()
    assert t.back() == t.a and not (t.a / "docs/b.txt").exists(), "two folders become one, and no file is lost there"


def test_git_one_file_for_two_names_does_not_replace_either(trip):
    """A file system without upper and lower case holds one of ``Foo.txt`` and ``foo.txt``; git reads it for both."""
    t = trip(ItemKind.GIT_REPO)
    t.ra = RepoBuilder.init(t.a)
    for rel in ("Foo.txt", "foo.txt", "ok.txt"):
        t.ra.write(rel, f"{rel}\n")
    t.ra.commit_all("one")
    t.go()
    (t.b / "Foo.txt").write_text("foo.txt\n")
    before = tree_digest(t.a)
    assert t.back() != t.a
    assert tree_digest(t.a) == before


SENT_BACK = {
    "renamed": lambda b: (b / "Foo.txt").rename(b / "foo.txt"),
    "renamed and edited": lambda b: ((b / "Foo.txt").unlink(), (b / "foo.txt").write_text("edited there\n")),
    "a file for the folder": lambda b: (shutil.rmtree(b / "Pack"), (b / "pack").write_text("edited there\n")),
}


@pytest.mark.parametrize("act", SENT_BACK)
def test_folder_a_file_the_other_machine_had_no_place_for_is_not_replaced(trip, act):
    """There one file has the place of ``Foo.txt`` and ``foo.txt``, and only one of them arrived. What comes back under
    the name of the other one is no newer version of it."""
    t = trip(ItemKind.FILE_TREE)
    (t.a / "Pack").mkdir(parents=True)
    names = {"Foo.txt": "arrived\n", "Pack/x.txt": "arrived\n", "foo.txt": MINE, "pack": MINE}
    for rel, text in names.items():
        (t.a / rel).write_text(text)
    t.go(rules=PlatformRules(windows=False, case_insensitive=True))
    assert sorted(p.relative_to(t.b).as_posix() for p in t.b.rglob("*.txt")) == ["Foo.txt", "Pack/x.txt"]
    SENT_BACK[act](t.b)
    before = tree_digest(t.a, exclude=())
    assert t.back() != t.a
    assert tree_digest(t.a, exclude=()) == before
    assert any("new folder instead" in w and "upper and lower case" in w for w in t.warnings), t.warnings


@pytest.mark.parametrize("other", ["came back", "edited as well", "too large there"])
def test_folder_two_names_that_both_are_there_are_two_files(trip, other):
    t = trip(ItemKind.FILE_TREE)
    t.a.mkdir()
    for rel in ("Foo.txt", "foo.txt"):
        (t.a / rel).write_text(MINE)
    t.go()
    (t.b / "foo.txt").write_text("edited there\n")
    if other == "edited as well":
        (t.b / "Foo.txt").write_text(MINE + "\n")
    if other == "too large there":
        (t.b / "Foo.txt").write_text("x" * 20_000)
        t.cfg = make_cfg(t.home, t.hermes_home, max_file_bytes=10_000)
    assert t.back() == t.a, t.warnings
    assert (t.a / "foo.txt").read_text() == "edited there\n"
    assert (t.a / "Foo.txt").read_text() == (MINE + "\n" if other == "edited as well" else MINE)


def test_folder_a_link_that_did_not_arrive_with_its_target_is_not_replaced(trip):
    """``b`` leads through ``Link``, which had no place there: both links were left out."""
    t = trip(ItemKind.FILE_TREE)
    t.a.mkdir()
    (t.a / "LINK").write_text("arrived\n")
    (t.a / "Link").symlink_to("w.txt")
    (t.a / "b").symlink_to("Link")
    (t.a / "w.txt").write_text(MINE)
    t.go(rules=PlatformRules(windows=False, case_insensitive=True))
    assert not os.path.lexists(t.b / "b") and not os.path.lexists(t.b / "Link")
    (t.b / "b").write_text("made there\n")
    assert t.back() != t.a and os.readlink(t.a / "b") == "Link"


MODES = {
    # here before, executable there now -> here after
    "private": (0o600, None, 0o600),
    "private, made executable": (0o600, 0o755, 0o700),
    "private, not executable any more": (0o700, 0o644, 0o600),
    "for the group": (0o664, None, 0o664),
    "for the group, made executable": (0o640, 0o755, 0o750),
    "read only": (0o444, None, 0o444),
    "ordinary": (0o644, None, 0o644),
    "ordinary, made executable": (0o644, 0o755, 0o755),
}


@pytest.mark.parametrize("tracked", [False, True], ids=["untracked", "tracked"])
@pytest.mark.parametrize("name", MODES)
@pytest.mark.parametrize("kind", [ItemKind.FILE_TREE, ItemKind.GIT_REPO], ids=["folder", "repo"])
def test_a_replaced_file_keeps_its_permissions(trip, kind, name, tracked):
    """A pack says of a file only whether it can be executed; a private file became readable for everybody."""
    if tracked and kind is ItemKind.FILE_TREE:
        pytest.skip("nothing tracked")
    here, there, after = MODES[name]
    t = trip(kind)
    t.a.mkdir()
    for rel in ("w.txt", "gone.txt", "same.txt"):
        (t.a / rel).write_text(MINE)
    if kind is ItemKind.GIT_REPO:
        r = RepoBuilder.init(t.a)
        if tracked:
            r.add_all()
        r.commit("one", allow_empty=True)
    for rel in ("w.txt", "gone.txt", "same.txt"):
        (t.a / rel).chmod(here)
    t.go()
    (t.b / "w.txt").chmod(0o644)
    (t.b / "w.txt").write_text("edited there\n")
    (t.b / "w.txt").chmod(there or (0o755 if here & 0o100 else 0o644))
    (t.b / "gone.txt").unlink()
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    assert txn.dests()[0][1] == str(t.a), txn.warnings
    assert (t.a / "w.txt").read_text() == "edited there\n" and not (t.a / "gone.txt").exists()
    assert oct((t.a / "w.txt").stat().st_mode & 0o7777) == oct(after)
    assert (t.a / "same.txt").stat().st_mode & 0o777 == here
    inverse()
    for rel in ("w.txt", "gone.txt", "same.txt"):
        assert (t.a / rel).read_text() == MINE and (t.a / rel).stat().st_mode & 0o777 == here, rel


@pytest.mark.skipif(not hasattr(os, "geteuid") or os.geteuid() != 0, reason="only root gives files away")
@pytest.mark.parametrize("kind", ["folder", "repo"])
def test_a_replaced_file_keeps_its_owner(kind, request):
    """Hermes runs as root and the file is a service's: private and root's, the service could not read it any more."""
    t = request.getfixturevalue(kind)
    for rel in ("u.txt", "gone.txt"):
        os.chown(t.a / rel, 33, 34)
        (t.a / rel).chmod(0o600)
    (t.b / "u.txt").write_text("edited there\n")
    (t.b / "gone.txt").unlink()
    txn = t.prepare_back()
    txn = _resumed(t, txn.snapshot(), txn.staging)  # the step runs in another process
    ((_, forward, inverse),) = txn.commit_steps()
    for step, text in ((forward, "edited there\n"), (inverse, MINE)):
        step()
        st = (t.a / "u.txt").stat()
        assert (t.a / "u.txt").read_text() == text
        assert (st.st_uid, st.st_gid, st.st_mode & 0o777) == (33, 34, 0o600)
    st = (t.a / "gone.txt").stat()
    assert (st.st_uid, st.st_gid, st.st_mode & 0o777) == (33, 34, 0o600)


def test_folder_no_set_uid_bit_goes_over_to_content_from_elsewhere(folder):
    (folder.a / "w.txt").chmod(0o4755)
    shutil.rmtree(folder.b)
    folder.go()
    (folder.b / "w.txt").write_text("edited there\n")
    assert folder.back() == folder.a
    assert (folder.a / "w.txt").stat().st_mode & 0o7777 == 0o755


def _assess(t: Trip, state: dict | None, came: dict | None = None) -> materialize.Assessment:
    """The decision before anything moves: ``state`` of the ``out`` row, ``came`` of the ``in`` row."""
    info = GitProbe(t.git).info(str(t.a), t.cfg) if t.kind is ItemKind.GIT_REPO else None
    return materialize.assess(
        dataclasses.replace(_item(t.kind, t.b), git=info),
        str(t.a),
        git=t.git,
        probe=GitProbe(t.git),
        out_row=None if state is None else MapRow(str(t.a), "peer", str(t.b), "out", state=state),
        tree_fingerprint=came,
        target_facts=env_facts(t.home, workspace_root=t.root),
        fallback=lambda d: d + "-new",
        tmp=t.tmp / "assess",
        cfg=t.cfg,
        recorded=True,
        local_choice=False,
    )


@pytest.mark.parametrize("kind", ["folder", "repo"])
def test_a_base_nobody_is_sure_of_is_named_before_anything_moves(kind, request):
    """``LocalTarget`` marks a row that may belong to another copy: the plan says that the copy goes elsewhere."""
    t = request.getfixturevalue(kind)
    assert _assess(t, t.row.state).mode is DestMode.RETURN
    got = _assess(t, {**t.row.state, "unsure": "why"})
    assert got.mode is DestMode.FRESH and got.conflict.detail == "why"
    if kind == "folder":
        assert _assess(t, None, t.row.state).mode is DestMode.UPDATE
        assert _assess(t, None, {**t.row.state, "unsure": "why"}).conflict.detail == "why"


@pytest.mark.parametrize("sure", [True, False])
def test_git_an_update_replaces_only_the_copy_it_belongs_to(trip, sure):
    """A repository that came from the other machine and is clean here takes the next handover in place, but not that of
    another clone that has the place of the first one there by now: what that one lacks was not deleted in this one."""
    t = trip(ItemKind.GIT_REPO)
    t.ra = RepoBuilder.init(t.a)
    for name in ("w.txt", "gone.txt"):
        t.ra.write(name, "committed\n")
    t.ra.commit_all("one")
    t.go()
    (t.b / "gone.txt").unlink()
    (t.b / "w.txt").write_text("edited there\n")
    os.utime(t.a / "w.txt", (1, 1))  # touched here, not changed: that ended the handover ("not uptodate")
    came = {**t.row.state} if sure else {**t.row.state, "unsure": "why"}
    planned = _assess(t, None, came)
    assert planned.mode is (DestMode.UPDATE if sure else DestMode.FRESH)
    assert sure or planned.conflict.detail == "why"
    out, txn = t.pack(t.b, basis=t.basis(t.a)), t.txn()
    row = MapRow(str(t.a), "peer", str(t.b), "in", state=came)
    decision = TargetDecision("w0", str(t.a), DestMode.UPDATE, "map")
    txn.prepare_item(_item(t.kind, t.b), decision, out.doc, out_row=row, in_row=row)
    t.commit(txn)
    assert (txn.dests()[0][1] == str(t.a)) is sure and (t.a / "gone.txt").exists() is not sure
    assert (t.a / "w.txt").read_text() == ("edited there\n" if sure else "committed\n")
    assert sure or any("why; the copy went to a new folder" in w for w in txn.warnings)


def test_git_a_repository_never_checked_out_there_is_not_updated_in_place(trip):
    """Also when somebody checked it out by hand there since: it has the last commit then, not what was uncommitted
    here. This machine knows from the answer of the handover, whatever version the other one runs."""
    t = trip(ItemKind.GIT_REPO)
    RepoBuilder.init(t.a).write("w.txt", MINE)
    out = t.pack(t.a)

    def assess(state: dict) -> materialize.Assessment:
        return _assess(t, state)

    assert assess(out.state).mode is DestMode.RETURN
    assert assess({**out.state, "checked_out": True}).mode is DestMode.RETURN
    bare = assess({**out.state, "checked_out": False})
    assert bare.mode is DestMode.FRESH and bare.conflict.fallback_dest == f"{t.a}-new"


def _bare_there(trip, commits: int) -> Trip:
    """A's repository has a name B does not take, so nothing but its history is there. The row of A does not say so: a
    plugin before 0.1.9 wrote it."""
    t = trip(ItemKind.GIT_REPO)
    t.ra = RepoBuilder.init(t.a)
    names = ("w.txt", "c.txt", UMLAUT)
    for rel in names if commits else ():
        t.ra.write(rel, "committed\n")
    if commits:
        t.ra.commit_all("one")
    for rel in ("w.txt", "new.txt", UMLAUT):
        t.ra.write(rel, MINE)
    t.go()
    assert [p.name for p in t.b.iterdir()] == [".git"] and "checked_out" not in t.row.state
    t.rb = RepoBuilder(t.b)
    return t


@pytest.mark.parametrize("older", [False, True], ids=["B-0.1.9", "B-0.1.8"])
@pytest.mark.parametrize("commits", [0, 1])
@pytest.mark.parametrize("act", ["newfile", "add", "commit", "one-file", "by-hand"])
def test_git_handed_over_by_an_older_version_and_never_checked_out(trip, act, commits, older):
    """Whatever somebody does with the empty folder there, it does not say that anything was deleted. Only the way there
    ran with an older plugin; both machines are updated since (``older``: only this one)."""
    if act in ("one-file", "by-hand") and not commits:
        pytest.skip("nothing there to check out")
    t = _bare_there(trip, commits)
    t.rb.write("agent.txt", "made there\n")
    if act in ("add", "commit"):
        t.rb.add("agent.txt")
    if act == "commit":
        t.rb.commit("agent")
    if act == "one-file":
        t.rb.run("checkout", "HEAD", "--", "w.txt")
    if act == "by-hand":
        t.rb.run("reset", "-q", "--hard")
        t.rb.remove("c.txt")
    before = tree_digest(t.a)
    assert t.back(doc=_older if older else None) != t.a
    assert tree_digest(t.a) == before
    assert any("new folder" in w for w in t.warnings), t.warnings


def test_git_what_was_deleted_goes_where_the_files_did_arrive(trip):
    """The answer of the other machine is the proof: with it a name that is not valid everywhere changes nothing."""
    t = trip(ItemKind.GIT_REPO)
    t.ra = RepoBuilder.init(t.a)
    for rel in ("aux.c", "w.txt", "gone.txt"):
        t.ra.write(rel, "committed\n")
    t.ra.commit_all("one")
    t.go()
    (t.b / "gone.txt").unlink()
    unknown, t.row = t.row, dataclasses.replace(t.row, state={**t.row.state, "checked_out": True})
    assert t.back() == t.a and not (t.a / "gone.txt").exists()
    t.ra.write("gone.txt", "committed\n")
    t.row = unknown
    assert t.back() != t.a and (t.a / "gone.txt").exists(), "nobody knows"


def test_git_checked_out_by_hand_there_is_not_what_was_handed_over(trip):
    """The other machine did not take a name, and somebody checked out what the last commit has. The pack may say that
    the files are there now: what was not committed here never was."""
    t = trip(ItemKind.GIT_REPO)
    t.ra = RepoBuilder.init(t.a)
    for rel in ("a:b.txt", "w.txt"):
        t.ra.write(rel, "committed\n")
    t.ra.commit_all("one")
    t.ra.write("w.txt", MINE)
    t.go(rules=WINDOWS)
    RepoBuilder(t.b).run("reset", "-q", "--hard")
    t.row = dataclasses.replace(t.row, state={**t.row.state, "checked_out": False})
    assert t.back(doc=lambda d: {**d, "checked_out": True}) != t.a
    assert (t.a / "w.txt").read_text() == MINE


def test_git_a_repository_without_its_files_says_so_when_it_moves_on(git, trip):
    """A → B (not checked out) → C → A: A never handed anything to C, and what C has came from an empty folder. A's
    repository is clean, and a commit made at B takes every file away."""
    t = _bare_there(trip, 1)
    t.ra.run("reset", "-q", "--hard")
    t.ra.remove("new.txt")
    t.rb.write("agent.txt", "made there\n")
    t.rb.add("agent.txt")
    t.rb.commit("agent")
    assert t.row_b.state["checked_out"] is False

    def pack(src: Path, said) -> dict:
        t.jobs += 1
        kw = {"workdir": t.tmp / f"on{t.jobs}", "created_at": 1.0, "checked_out": said}
        return materialize.pack_plan_item(_item(t.kind, src), git=git, store=t.store, cfg=t.cfg, **kw).doc

    def put(src: Path, dest: Path, mode: DestMode, doc: dict) -> materialize.WorkspaceTxn:
        txn = t.txn()
        txn.now = lambda n=t.jobs: 1_762_646_400.0 + 60 * n  # a new folder is named after the second
        txn.prepare_item(_item(t.kind, src), TargetDecision("w0", str(dest), mode, "x"), doc)
        t.commit(txn)
        return txn

    c = t.b.parent / "c"
    on = put(t.b, c, DestMode.FRESH, pack(t.b, t.row_b.state["checked_out"]))
    assert on.map_states()["w0"]["checked_out"] is False, "C knows it from B"
    before = tree_digest(t.a)
    back = put(c, t.a, DestMode.UPDATE, pack(c, False))
    assert back.dests()[0][1] != str(t.a) and tree_digest(t.a) == before
    # an older plugin at B or C says nothing: the name is what is left to go by
    silent = put(c, t.a, DestMode.UPDATE, pack(c, None))
    assert silent.dests()[0][1] != str(t.a) and tree_digest(t.a) == before
    # what the pack says counts, whatever the names are
    t.ra.run("mv", UMLAUT, "fine.txt")
    t.ra.commit("renamed here")
    clone = RepoBuilder(shutil.copytree(t.a, t.tmp / "clone"))
    clone.rm("w.txt")
    clone.commit("gone")
    before = tree_digest(t.a)
    for said, stays in ((False, True), (True, False)):
        where = put(clone.root, t.a, DestMode.UPDATE, pack(clone.root, said)).dests()[0][1]
        assert (where != str(t.a)) is stays and (tree_digest(t.a) == before) is stays


def test_what_an_older_row_leaves_open_is_read_from_its_handover():
    """The answer the receiving machine gave is in the ledger of every version, with the hold of the session."""
    state = {"head": "", "index_tree": "1" * 40, "worktree_tree": "1" * 40}
    row = MapRow("/here", "peer", "/there", "out", state=state)

    def said(mode: str, dest: str = "/there", state: dict | None = None) -> dict:
        ack = {"dests": [["w1", "/elsewhere", "no_checkout"], ["w0", dest, mode]]}
        return materialize.older_out_state(dataclasses.replace(row, state=state or row.state), ack, 1000.0)

    assert said("no_checkout") == {"checked_out": False}
    assert said("fresh") == said("return") == {"checked_out": True}
    assert said("fresh", dest="/other") == {} and materialize.older_out_state(row, None, None) == {}
    assert said("fresh", state={**state, "checked_out": False}) == {}, "a row of 0.1.9 speaks for itself"
    come = dataclasses.replace(row, direction="in", local_path="/there")
    assert materialize.older_in_state(come, {"dests": [["w0", "/there", "no_checkout"]]}) is False
    assert materialize.older_in_state(come, {"dests": [["w0", "/there", "fresh"]]}) is None
    assert materialize.older_in_state(come, None) is None


def test_folder_an_older_version_did_not_see_what_was_saved_while_it_packed(folder):
    """Its row was read from the disk after packing: it holds a file that was saved in between as it was afterwards, and
    what travelled is the version before. Nobody can tell, so the copy goes to a new folder."""
    files = folder.row.state["tree"]["files"]
    saved = max(f[2] for f in files.values()) / 1e9

    def older(held_since: float | None) -> dict:
        row = dataclasses.replace(folder.row, state={"tree": {"v": 1, "files": files}})
        return materialize.older_out_state(row, None, held_since)

    unsure = {"unsure": materialize._SAVED_WHILE_PACKED}
    assert older(saved + 60) == {}, "nothing was saved after the session was locked"
    assert older(saved - 60) == older(None) == unsure
    assert older(saved + 1) == unsure, "file times are not that exact everywhere"
    assert materialize.older_out_state(folder.row, None, saved - 60) == {}, "0.1.9 records what it packed"
    # put there meanwhile with an older time of its own (``mv``, ``cp -p``): the row and the disk show that time
    files = {key: [kind, size, 10**18, sha] for key, (kind, size, _, sha) in files.items()}
    assert older(saved - 60) == unsure and older(saved + 60) == {}
    files = folder.row.state["tree"]["files"]
    (folder.b / "gone.txt").unlink()
    before = tree_digest(folder.a)
    folder.row = dataclasses.replace(folder.row, state={**folder.row.state, **older(saved - 60)})
    assert folder.back() != folder.a and tree_digest(folder.a) == before


def test_folder_a_name_that_reads_like_an_encoded_one_is_a_name(folder):
    """``b64:`` stands for a name that is no UTF-8 text in a fingerprint. A file can be called so: that ended the
    handover, or named another file (``b64:bi50eHQ=`` is ``n.txt``)."""
    raw = os.fsdecode(b"caf\xe9.txt")
    names = ["b64:notes", "b64:bi50eHQ=", "b64:gIA=", raw]
    keys = [filetree.fp_key(os.fsencode(n)) for n in names]
    assert keys[:3] == names[:3] and keys[3].startswith("b64:")
    assert [filetree._key_bytes(k) for k in (*keys[:2], keys[3])] == [os.fsencode(n) for n in (*names[:2], raw)]
    for name in (*names, "n.txt"):
        (folder.a / name).write_text(MINE)
        assert filetree.touched_ns(folder.a, filetree.fp_key(os.fsencode(name))) == (folder.a / name).stat().st_ctime_ns
    row = dataclasses.replace(folder.row, state={"tree": {"v": 1, "files": {k: ["file", 1, 0, "x"] for k in keys}}})
    row = dataclasses.replace(row, local_path=str(folder.a))
    now = time.time()
    assert materialize.older_out_state(row, None, now + 60) == {}
    assert materialize.older_out_state(row, None, now - 60) == {"unsure": materialize._SAVED_WHILE_PACKED}


def test_folder_a_missing_name_that_reads_like_an_encoded_one_is_kept_and_named(trip):
    """Windows takes no colon: such a file may never have arrived. The way back failed on it."""
    t = trip(ItemKind.FILE_TREE)
    t.a.mkdir()
    names = ["b64:bi50eHQ=", "b64:notes", "n.txt", "w.txt"]
    for name in names:
        (t.a / name).write_text(MINE)
    t.go()
    for name in names[:2]:
        (t.b / name).unlink()
    assert t.back() == t.a
    assert sorted(p.name for p in t.a.iterdir()) == names and t.named(names[0]) and t.named(names[1])


@pytest.mark.parametrize("known", [True, False], ids=["it was checked out", "nobody knows"])
@pytest.mark.parametrize("files", ["deleted", "kept"])
def test_git_everything_taken_out_of_the_index_there_is_somebodys_work(trip, files, known):
    """An empty index beside a commit with files is what a repository looks like that was never checked out, unless the
    other machine said that it was."""
    t = trip(ItemKind.GIT_REPO)
    t.ra = RepoBuilder.init(t.a)
    for name in ("w.txt", "x.txt"):
        t.ra.write(name, MINE)
    t.ra.commit_all("one")
    t.go()
    rb = RepoBuilder(t.b)
    rb.run("rm", "-q", "-r", "--cached", ".")
    if files == "deleted":
        for name in ("w.txt", "x.txt"):
            (t.b / name).unlink()
    assert "checked_out" not in t.row.state
    if not known:
        assert t.back() != t.a and {p.name for p in t.a.iterdir()} == {".git", "w.txt", "x.txt"}
        return
    t.row = dataclasses.replace(t.row, state={**t.row.state, "checked_out": True})
    assert t.back() == t.a
    assert sorted(p.name for p in t.a.iterdir() if p.name != ".git") == (
        [] if files == "deleted" else ["w.txt", "x.txt"]
    )
    assert RepoBuilder(t.a).run("ls-files").stdout == b""


@pytest.mark.parametrize("by", ["file", "link", "files", "gone"])
def test_git_a_submodule_with_work_in_it_is_not_removed(trip, by):
    """Its folder arrives empty there. Whatever takes its place there says nothing about what lies in it here."""
    t = trip(ItemKind.GIT_REPO)
    t.ra = RepoBuilder.init(t.a)
    t.ra.write("w.txt", MINE)
    inner = RepoBuilder.init(t.a / "sub")
    inner.write("in.txt", "one\n")
    inner.commit_all("inner")
    t.ra.add("sub", "w.txt")
    t.ra.commit("sub")
    inner.write("in.txt", "uncommitted in the submodule\n")
    inner.write("new.txt", "untracked\n")
    t.go()
    (t.b / "sub").rmdir()
    if by == "file":
        (t.b / "sub").write_text("a file\n")
    elif by == "link":
        os.symlink("w.txt", t.b / "sub")
    elif by == "files":
        (t.b / "sub").mkdir()
        (t.b / "sub" / "z.txt").write_text("z\n")
    before = tree_digest(t.a / "sub", exclude=())
    where = t.back()
    assert (where == t.a) == (by in ("files", "gone"))
    assert {k: v for k, v in tree_digest(t.a / "sub", exclude=()).items() if k != b"z.txt"} == before


def test_folder_a_file_saved_while_the_folder_is_packed_is_not_replaced(folder, monkeypatch):
    """What travelled is the version before: the folder is not as it was handed over, so the copy goes elsewhere."""
    from ctx_handover.engine import filetree

    real = filetree.pack_tree

    def pack(*a, **kw):
        manifest = real(*a, **kw)
        (folder.a / "w.txt").write_text("saved while it was packed\n")
        return manifest

    shutil.rmtree(folder.b)
    with monkeypatch.context() as m:
        m.setattr(filetree, "pack_tree", pack)
        folder.go()
    assert folder.back() != folder.a
    assert (folder.a / "w.txt").read_text() == "saved while it was packed\n"


# -- a folder without git ---------------------------------------------------------------------------------------


def test_folder_a_file_that_grew_over_the_limit_stays(folder):
    cfg = _grown(folder, "u.txt", "sub/d.txt")
    (folder.b / "gone.txt").unlink()
    (folder.b / "w.txt").write_text("edited there\n")
    assert folder.back(cfg=cfg) == folder.a
    assert (folder.a / "u.txt").read_text() == MINE and (folder.a / "sub/d.txt").read_text() == MINE
    assert (folder.a / "w.txt").read_text() == "edited there\n"
    assert not (folder.a / "gone.txt").exists(), "what the other machine deleted goes"
    assert folder.named("u.txt") and folder.named("sub/d.txt") and not folder.named("gone.txt")


def test_folder_a_held_back_secret_and_an_ignored_file_stay(folder):
    (folder.b / "u.txt").write_text(KEY)
    (folder.b / ".gitignore").write_text("w.txt\nsub/\n")
    assert folder.back() == folder.a
    for rel in ("u.txt", "w.txt", "sub/d.txt"):
        assert (folder.a / rel).read_text() == MINE, rel
        assert folder.named(rel), rel


def test_folder_no_regular_file_there_leaves_the_file_here(folder):
    (folder.b / "u.txt").unlink()
    os.mkfifo(folder.b / "u.txt")
    assert folder.back() == folder.a
    assert (folder.a / "u.txt").read_text() == MINE


def test_folder_a_file_that_vanishes_while_it_is_packed_stays(folder, monkeypatch):
    from ctx_handover.engine import filetree

    real = filetree.pack_tree

    def late(*a, **kw):
        (folder.b / "u.txt").unlink()
        return real(*a, **kw)

    monkeypatch.setattr(filetree, "pack_tree", late)
    assert folder.back() == folder.a
    assert (folder.a / "u.txt").read_text() == MINE


def test_folder_the_kept_file_belongs_to_the_next_update(folder):
    """The kept file is part of what lies here: the next delivery into the folder still finds it unchanged, keeps it
    again, and removes it once the other machine really deleted it."""
    cfg = _grown(folder, "u.txt")
    assert folder.back(cfg=cfg) == folder.a
    folder.row = folder.in_row
    assert folder.back(cfg=cfg) == folder.a, folder.warnings
    assert (folder.a / "u.txt").read_text() == MINE and folder.named("u.txt")
    folder.row = folder.in_row
    (folder.b / "u.txt").unlink()
    assert folder.back(cfg=cfg) == folder.a
    assert not (folder.a / "u.txt").exists()


# -- git ----------------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("why", ["size", "key", "ignored", "user-ignore", "nested"])
def test_git_an_untracked_file_the_other_machine_still_has_stays(repo, why, user_home):
    cfg = None
    if why == "size":
        cfg = _grown(repo, "u.txt")
    elif why == "key":
        repo.rb.write("u.txt", KEY)
    elif why == "ignored":
        repo.rb.write(".gitignore", "u.txt\nsub/\n")
    elif why == "user-ignore":  # nothing in the project says so
        (repo.b / ".git/info").mkdir(exist_ok=True)
        (repo.b / ".git/info/exclude").write_text("u.txt\nd.txt\n")
    else:
        RepoBuilder.init(repo.b / "sub").commit("inner", allow_empty=True)
    repo.rb.remove("gone.txt")
    assert repo.back(cfg=cfg) == repo.a
    assert repo.ra.path("u.txt").read_text() == MINE and repo.ra.path("sub/d.txt").read_text() == MINE
    assert not repo.ra.path("gone.txt").exists(), "what the other machine deleted goes"
    kept = {"size": ["u.txt"], "key": ["u.txt"], "nested": ["sub/d.txt"]}.get(why, ["u.txt", "sub/d.txt"])
    assert all(repo.named(rel) for rel in kept) and not repo.named("gone.txt"), repo.warnings


def test_git_uncommitted_changes_of_a_held_back_tracked_file_stay(repo):
    repo.rb.write("w.txt", KEY)
    assert repo.back() == repo.a
    assert repo.ra.path("w.txt").read_text() == MINE
    assert repo.named("w.txt")


@pytest.mark.parametrize(
    "there", ["edited", "gone", "a link", "a pipe", "an empty folder", "ignored files", "a secret"]
)
@pytest.mark.parametrize("mark", ["--assume-unchanged", "--skip-worktree"])
def test_git_changes_the_other_machine_hides_from_git_do_not_undo_the_ones_here(repo, mark, there):
    """git packs the index's version of such a file, whatever is in its place: the one from before A's own changes."""
    repo.rb.run("update-index", mark, "w.txt", "clean.txt")
    repo.rb.path("w.txt").unlink()
    if there == "edited":
        repo.rb.write("w.txt", "hidden there\n")
    elif there == "a link":
        repo.rb.path("w.txt").symlink_to("clean.txt")
    elif there == "a pipe":
        os.mkfifo(repo.rb.path("w.txt"))
    elif there == "an empty folder":
        repo.rb.path("w.txt").mkdir()
    elif there == "ignored files":
        repo.rb.write("w.txt/cache/x", "x\n")
        repo.rb.write(".gitignore", "cache/\n")
    elif there == "a secret":
        repo.rb.write("w.txt/.env", "TOKEN=x\n")
    assert repo.back() == repo.a
    assert repo.ra.path("w.txt").read_text() == MINE
    assert repo.named("w.txt") and not repo.named("clean.txt")
    assert "clean.txt" not in {entry["path"] for entry in repo.doc["skipped"]}


def test_git_a_folder_in_place_of_a_file_hidden_from_git_arrives(repo):
    """Of this one git packs a file, so the index's version is out of the pack: what the other machine did."""
    repo.rb.run("update-index", "--skip-worktree", "w.txt")
    repo.rb.path("w.txt").unlink()
    repo.rb.write("w.txt/inner.txt", "there\n")
    assert repo.back() == repo.a
    assert repo.ra.path("w.txt/inner.txt").read_text() == "there\n" and not repo.named("w.txt")


def test_git_a_submodule_hidden_from_git_is_no_file(trip):
    """Its folder is empty there anyway (``_scan_tracked``: git packs its commit)."""
    t = trip(ItemKind.GIT_REPO)
    r = RepoBuilder.init(t.a)
    inner = RepoBuilder.init(t.a / "sub")
    inner.write("in.txt", "one\n")
    inner.commit_all("inner")
    r.add("sub")
    r.commit("one")
    t.go()
    RepoBuilder(t.b).run("update-index", "--assume-unchanged", "sub")
    assert t.back() == t.a
    assert t.doc["skipped"] == [] and (t.a / "sub/in.txt").read_text() == "one\n"


def test_git_the_staged_commit_of_a_submodule_hidden_from_git_arrives(trip):
    """Also when its folder is gone: git packs the commit in the index, whatever lies there."""
    t = trip(ItemKind.GIT_REPO)
    r = RepoBuilder.init(t.a)
    r.write("w.txt", "x\n")
    r.commit_all("one")
    old = r.out("rev-parse", "HEAD").strip()
    r.run("update-index", "--add", "--cacheinfo", f"160000,{old},sub")
    r.commit("two")
    new = r.out("rev-parse", "HEAD").strip()
    t.go()
    far = RepoBuilder(t.b)
    far.run("update-index", "--cacheinfo", f"160000,{new},sub")
    far.run("update-index", "--assume-unchanged", "sub")
    shutil.rmtree(t.b / "sub", ignore_errors=True)
    assert t.back() == t.a and t.doc["skipped"] == []
    assert r.out("rev-parse", ":sub").strip() == new


def test_no_folder_above_takes_a_path_of_any_depth(tmp_path):
    (tmp_path / "a").mkdir()
    (tmp_path / "l").symlink_to("a")
    deep = b"/a" * 1500
    assert not gitops.no_folder_above(tmp_path, b"a" + deep, {})
    assert gitops.no_folder_above(tmp_path, b"l" + deep, {})


@pytest.mark.parametrize("mine", [False, True])
@pytest.mark.parametrize("behind", ["nothing", "another file"])
@pytest.mark.parametrize("name", ["conf/l.txt", "conf/deep/l.txt"])
def test_git_a_link_in_place_of_the_folder_of_a_file_hidden_from_git_arrives(trip, name, behind, mine):
    """git packs the link, so the index's version is out of the pack, and refuses to be told of a path behind it."""
    t = trip(ItemKind.GIT_REPO)
    r = RepoBuilder.init(t.a)
    r.write(name, "committed\n")
    r.write("other/o.txt", "o\n")
    r.commit_all("one")
    if mine:
        r.write(name, MINE)
    t.go()
    far = RepoBuilder(t.b)
    far.run("update-index", "--skip-worktree", name)
    shutil.rmtree(t.b / "conf")
    far.path("conf").symlink_to("other")
    if behind == "another file":
        far.write("other/" + name.removeprefix("conf/"), "there\n")
    landed = t.back()
    assert os.readlink(landed / "conf") == "other"
    assert (landed == t.a) == (not mine) and (not mine or r.path(name).read_text() == MINE)


@pytest.mark.parametrize("behind", ["nothing", "another file", "a file in its place"])
@pytest.mark.parametrize("why", ["ignored", "held back"])
def test_git_a_link_that_stays_there_does_not_undo_the_file_hidden_from_git_behind_it(trip, why, behind):
    """The link has the place of the file's folder. It is not in the pack, so the index's version of the file is."""
    t = trip(ItemKind.GIT_REPO)
    r = RepoBuilder.init(t.a)
    folder = "conf" if why == "ignored" else "id_rsa"
    r.write(folder + "/deep/l.txt", "committed\n")
    r.write("other/o.txt", "o\n")
    r.commit_all("one")
    r.write(folder + "/deep/l.txt", MINE)
    t.go()
    far = RepoBuilder(t.b)
    far.run("update-index", "--skip-worktree", folder + "/deep/l.txt")
    if why == "ignored":
        far.write(".git/info/exclude", "/conf\n")
    shutil.rmtree(t.b / folder)
    if behind == "a file in its place":
        far.write(folder, KEY)
    else:
        far.path(folder).symlink_to("other")
    if behind == "another file":
        far.write("other/deep/l.txt", "there\n")
    assert t.back() == t.a
    assert r.path(folder + "/deep/l.txt").read_text() == MINE and t.named(folder + "/deep/l.txt")


@pytest.mark.parametrize("tracked", ["in the last commit", "only staged", "a folder by then"])
@pytest.mark.parametrize("by", ["link", "file"])
def test_git_a_secret_whose_folder_is_back_before_git_reads_it_stays_there(trip, monkeypatch, by, tracked):
    """When the paths to leave out are written a link or a file has its place, and git finds the folder."""
    t = trip(ItemKind.GIT_REPO)
    r = RepoBuilder.init(t.a)
    r.write("o.txt", "o\n")
    if tracked != "only staged":
        r.write("conf/.env", "A=committed\n")
    r.commit_all("one")
    t.go()
    far = RepoBuilder(t.b)
    far.write("conf/.env", "A=staged there\n")
    far.add("conf/.env")
    far.write("conf/.env", "TOKEN=edited there\n")
    oids = {far.out("rev-parse", ":conf/.env").strip(), far.out("hash-object", "conf/.env").strip()}
    if tracked == "a folder by then":
        far.path("conf/.env").unlink()
        far.write("conf/.env/t.txt", "TOKEN=edited there\n")
    far.path("conf").rename(t.b.parent / "aside")
    if by == "link":
        far.path("conf").symlink_to("nowhere")
    else:
        far.write("conf", "a file\n")
    run = gitops.Git.run
    back = []

    def swapped(self, args, **kw):
        if args[0] == "add" and kw["cwd"] == t.b and not back:
            far.path("conf").unlink()
            (t.b.parent / "aside").rename(t.b / "conf")
            back.append(True)
        return run(self, args, **kw)

    monkeypatch.setattr(gitops.Git, "run", swapped)
    landed = t.back()
    assert back and "TOKEN" not in "".join(p.read_text() for p in (landed / "conf").rglob("*") if p.is_file())
    there = RepoBuilder(landed).out("cat-file", "--batch-all-objects", "--batch-check=%(objectname)").split()
    assert len(oids) == 2 and not oids & set(there)


@pytest.mark.parametrize("link", ["travels", "is ignored"])
def test_git_a_tracked_secret_behind_a_link_there_stays_there(trip, link):
    """git refuses to be told of a path behind a link. What was staged of the file does not leave either."""
    t = trip(ItemKind.GIT_REPO)
    r = RepoBuilder.init(t.a)
    r.write("conf/.env", "A=committed\n")
    r.write("other/o.txt", "o\n")
    r.commit_all("one")
    t.go()
    far = RepoBuilder(t.b)
    far.write("conf/.env", "TOKEN=staged there\n")
    far.add("conf/.env")
    oid = far.out("rev-parse", ":conf/.env").strip()
    shutil.rmtree(t.b / "conf")
    far.path("conf").symlink_to("other")
    if link == "is ignored":
        far.write(".git/info/exclude", "/conf\n")
    assert t.back() == t.a
    assert (os.path.islink(t.a / "conf")) == (link == "travels")
    known = r.out("cat-file", "--batch-all-objects", "--batch-check=%(objectname)").split()
    assert oid and oid not in known and r.out("rev-parse", "HEAD:conf/.env").strip() in known


@pytest.mark.parametrize("filemode", ["true", "false"])
def test_git_an_executable_bit_the_other_machine_hides_from_git_stays_here(trip, filemode):
    """No commit has it. A repository that is told not to look at that bit has no change in it."""
    t = trip(ItemKind.GIT_REPO)
    r = RepoBuilder.init(t.a)
    r.write("run.sh", "x\n")
    r.write("w.txt", "x\n")
    r.commit_all("one")
    r.path("run.sh").chmod(0o755)
    t.go()
    far = RepoBuilder(t.b)
    assert far.path("run.sh").stat().st_mode & 0o100
    far.run("config", "core.fileMode", filemode)
    far.run("update-index", "--skip-worktree", "run.sh")
    assert t.back() == t.a
    named = "run.sh" in {entry["path"] for entry in t.doc["skipped"]}
    assert named == (filemode == "true") and (not named or r.path("run.sh").stat().st_mode & 0o100)


@pytest.mark.parametrize("there", ["left alone", "another target", "a file with the old target", "gone"])
@pytest.mark.parametrize("mark", ["--assume-unchanged", "--skip-worktree"])
def test_git_a_link_the_other_machine_hides_from_git_does_not_undo_the_one_here(trip, mark, there):
    """A gave a tracked link another target. No commit has it, so the index there does not either."""
    t = trip(ItemKind.GIT_REPO)
    r = RepoBuilder.init(t.a)
    for rel in ("one.txt", "two.txt", "three.txt"):
        r.write(rel, "x\n")
    for link in ("mine", "clean"):
        r.path(link).symlink_to("one.txt")
    r.commit_all("one")
    r.path("mine").unlink()
    r.path("mine").symlink_to("two.txt")
    t.go()
    far = RepoBuilder(t.b)
    far.run("update-index", mark, "mine", "clean")
    if there != "left alone":
        far.path("mine").unlink()
    if there == "another target":
        far.path("mine").symlink_to("three.txt")
    elif there == "a file with the old target":
        far.path("mine").write_text("one.txt")
    assert t.back() == t.a
    assert os.readlink(r.path("mine")) == "two.txt"
    assert t.named("mine") and "clean" not in {entry["path"] for entry in t.doc["skipped"]}


def test_git_a_sparse_checkout_there_leaves_nothing_out(repo):
    """git marks the files outside of it and takes them away itself. One somebody marked and deleted is named there
    too."""
    repo.rb.write("far/x.txt", "x\n")
    repo.rb.add("far/x.txt")
    repo.rb.run("commit", "-qm", "two", "far/x.txt", identity=True)
    repo.rb.run("sparse-checkout", "set", "sub")
    assert not repo.rb.path("far/x.txt").exists()
    repo.rb.run("update-index", "--assume-unchanged", "w.txt")
    repo.rb.path("w.txt").unlink()
    assert repo.back() == repo.a
    assert repo.ra.path("far/x.txt").read_text() == "x\n" and repo.ra.path("w.txt").read_text() == MINE
    assert repo.named("w.txt") and "far/x.txt" not in {entry["path"] for entry in repo.doc["skipped"]}


def test_git_a_folder_nobody_can_read_in_a_sparse_checkout_there_is_named(repo, monkeypatch):
    """git takes files away in a sparse checkout, and then nothing is there. A folder that cannot be read is no such
    case: what is in it may have changed."""
    repo.rb.run("sparse-checkout", "set", "sub")
    repo.rb.run("update-index", "--skip-worktree", "w.txt")
    lstat = os.lstat

    def refused(path, **kw):
        if os.fsdecode(path) == str(repo.b / "w.txt"):
            raise PermissionError(errno.EACCES, "Permission denied", os.fsdecode(path))
        return lstat(path, **kw)

    with monkeypatch.context() as patch:
        patch.setattr(gitpack.os, "lstat", refused)
        assert gitpack._unwatched_changes(repo.git, repo.b, {b"w.txt": b"S"}, (), _source(repo.b), lambda: False)
    repo.rb.path("w.txt").unlink()
    assert not gitpack._unwatched_changes(repo.git, repo.b, {b"w.txt": b"S"}, (), _source(repo.b), lambda: False)


def test_git_staged_content_of_a_held_back_file_stays_staged(repo):
    for rel in ("s.txt", "new.txt"):
        repo.rb.write(rel, KEY)
    assert repo.back() == repo.a
    assert repo.ra.path("s.txt").read_text() == MINE and repo.ra.path("new.txt").read_text() == MINE
    assert repo.ra.out("show", ":s.txt") == "staged here"
    assert repo.ra.out("show", ":new.txt") == "staged new"


def test_git_a_change_the_other_machine_committed_arrives_although_the_file_is_held_back(repo):
    """Its last commit is what arrived; keeping the old file would undo that commit in the folder."""
    repo.rb.write("clean.txt", "committed there\n")
    repo.rb.run("commit", "-qm", "two", "clean.txt", identity=True)
    repo.rb.run("commit", "-qm", "three", "w.txt", identity=True)
    for rel in ("w.txt", "clean.txt"):
        repo.rb.write(rel, KEY)
    assert repo.back() == repo.a
    assert repo.ra.path("clean.txt").read_text() == "committed there\n"
    assert repo.ra.path("w.txt").read_text() == MINE, "what was uncommitted here is in the commit"


@pytest.mark.parametrize("staged_only", [False, True])
def test_git_a_commit_of_a_part_does_not_replace_the_whole(repo, staged_only):
    """B commits one of two changes A had not committed (or what A had staged) and holds the rest back: A alone has it
    all."""
    if staged_only:
        repo.rb.commit("what was staged")
        repo.rb.write("s.txt", KEY)
    else:
        repo.rb.write("w.txt", "one of two\n")
        repo.rb.run("commit", "-qm", "a part", "w.txt", identity=True)
        repo.rb.write("w.txt", KEY)
    before = _view(repo.ra)
    assert repo.back() != repo.a
    assert _view(repo.ra) == before


@pytest.mark.parametrize("older", [False, True])
@pytest.mark.parametrize("untracked", [False, True])
def test_git_what_the_other_machine_stashed_and_held_back_stays(repo, untracked, older):
    """``git stash`` with a secret in it does not travel, and what it took out of the work tree is nowhere in the pack.
    An older sender does not say which files that is about."""
    repo.rb.write("clean.txt" if not untracked else "key.txt", KEY)
    repo.rb.stash("wip", untracked=untracked)
    assert repo.back(doc=_older if older else None) == repo.a
    for rel in ("w.txt", "s.txt", "new.txt", "u.txt", "gone.txt", "sub/d.txt"):
        assert repo.ra.path(rel).read_text() == MINE, rel
        assert repo.named(rel) or (not untracked and rel in ("u.txt", "gone.txt", "sub/d.txt")), rel
    assert repo.ra.out("show", ":s.txt") == "staged here" and repo.ra.out("show", ":new.txt") == "staged new"


def test_git_a_file_taken_out_of_the_repository_but_kept_there_stays(repo):
    """``git rm --cached`` and an ignore rule: the other machine still works with the file."""
    repo.rb.run("rm", "-q", "--cached", "clean.txt")
    repo.rb.write(".gitignore", "clean.txt\n")
    repo.rb.add(".gitignore")
    repo.rb.commit("clean.txt is local")
    assert repo.back() == repo.a
    assert repo.ra.path("clean.txt").read_text() == "committed\n"
    assert b"clean.txt" not in repo.ra.index_entries(), "it left the repository"


def test_git_what_the_other_machine_deleted_goes(repo):
    repo.rb.rm("clean.txt")
    repo.rb.run("commit", "-qm", "gone", "clean.txt", identity=True)
    for rel in ("w.txt", "u.txt", "sub/d.txt"):
        repo.rb.remove(rel)
    assert repo.back() == repo.a
    for rel in ("clean.txt", "w.txt", "u.txt", "sub/d.txt"):
        assert not repo.ra.path(rel).exists(), rel
    assert repo.ra.path("gone.txt").read_text() == MINE
    assert not repo.named("")


def test_git_what_this_machine_held_back_stays_staged(repo):
    """A file A itself did not send (its name is denied): the return leaves its content and what is staged of it."""
    repo.ra.write(".env", "TOKEN=1\n")
    repo.ra.run("add", "-f", ".env")
    repo.ra.write(".env", "TOKEN=2\n")
    shutil.rmtree(repo.b)
    repo.go()
    repo.rb.write("w.txt", "edited there\n")
    assert repo.back() == repo.a
    assert repo.ra.path(ENV).read_text() == "TOKEN=2\n"
    assert repo.ra.out("show", ":.env") == "TOKEN=1"


def test_git_undoing_a_return_leaves_everything_as_it_was(repo):
    repo.rb.write("w.txt", KEY)
    repo.rb.write("s.txt", KEY)
    repo.rb.write("clean.txt", "edited there\n")
    repo.rb.remove("gone.txt")
    before = (repo.ra.worktree_digest(), repo.ra.index_entries(), repo.ra.refs(), repo.ra.status())
    txn = repo.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    assert repo.ra.path("clean.txt").read_text() == "edited there\n" and not repo.ra.path("gone.txt").exists()
    inverse()
    assert (repo.ra.worktree_digest(), repo.ra.index_entries(), repo.ra.refs(), repo.ra.status()) == before


# -- git update (the other direction: a clean copy receives) -------------------------------------------------------


def test_git_update_keeps_a_file_that_left_the_repository_only(repo):
    """Update mode: the copy at B is clean, A takes a file out of the repository and keeps it, ignored."""
    repo.ra.run("reset", "-q", "--hard")
    for rel in ("u.txt", "gone.txt", "sub/d.txt"):
        repo.ra.path(rel).unlink(missing_ok=True)
    shutil.rmtree(repo.b)
    repo.go()
    repo.ra.run("rm", "-q", "--cached", "clean.txt")
    repo.ra.write(".gitignore", "clean.txt\n")
    repo.ra.add(".gitignore")
    repo.ra.commit("clean.txt is local")
    repo.ra.rm("w.txt")
    repo.ra.commit("w.txt is gone")
    pack = repo.pack(repo.a, basis=repo.basis(repo.b))
    txn = repo.txn()
    decision = TargetDecision("w0", str(repo.b), DestMode.UPDATE, "map")
    txn.prepare_item(_item(repo.kind, repo.a), decision, pack.doc, out_row=repo.row_b)
    repo.commit(txn)
    assert Path(txn.dests()[0][1]) == repo.b, txn.warnings
    assert repo.b.joinpath("clean.txt").read_text() == "committed\n"
    assert not repo.b.joinpath("w.txt").exists()


def test_git_update_does_not_replace_a_change_hidden_from_git(repo):
    repo.ra.run("reset", "-q", "--hard")
    for rel in ("u.txt", "gone.txt", "sub/d.txt"):
        repo.ra.path(rel).unlink(missing_ok=True)
    shutil.rmtree(repo.b)
    repo.go()
    repo.rb.run("update-index", "--assume-unchanged", "clean.txt")
    repo.rb.write("clean.txt", "hidden there\n")
    repo.ra.write("clean.txt", "two\n")
    repo.ra.add("clean.txt")
    repo.ra.commit("two")
    pack = repo.pack(repo.a, basis=repo.basis(repo.b))
    txn = repo.txn()
    decision = TargetDecision("w0", str(repo.b), DestMode.UPDATE, "map")
    txn.prepare_item(_item(repo.kind, repo.a), decision, pack.doc, out_row=repo.row_b)
    repo.commit(txn)
    assert Path(txn.dests()[0][1]) != repo.b
    assert repo.b.joinpath("clean.txt").read_text() == "hidden there\n"


# -- an older sender (its pack has no ``left`` list) ---------------------------------------------------------------


def _older(doc: dict) -> dict:
    return {k: v for k, v in doc.items() if k not in ("left", "checked_out")}


def test_folder_from_an_older_sender_its_lists_say_what_it_kept(folder):
    cfg = _grown(folder, "u.txt")
    (folder.b / ".gitignore").write_text("w.txt\n")
    (folder.b / "gone.txt").unlink()
    assert folder.back(cfg=cfg, doc=_older) == folder.a
    assert (folder.a / "u.txt").read_text() == MINE and (folder.a / "w.txt").read_text() == MINE
    assert not (folder.a / "gone.txt").exists(), "both lists are whole, so it is gone there"


@pytest.mark.parametrize("lists", ["cut", "missing", "unreadable", "too long"])
def test_folder_an_uncertain_list_deletes_nothing(folder, lists):
    (folder.b / "gone.txt").unlink()

    def doc(d: dict) -> dict:
        if lists == "cut":  # an older sender lists at most DOC_LIST_CAP names
            return {**_older(d), "skipped": [{"path": f"n{i}", "why": "ignored"} for i in range(gitops.DOC_LIST_CAP)]}
        if lists == "missing":
            return {k: v for k, v in _older(d).items() if k not in ("excluded", "skipped")}
        if lists == "too long":  # the sender's list was larger than a receiver reads
            return {**d, "left": None}
        return {**d, "left": "0" * 64}

    assert folder.back(doc=doc) == folder.a
    assert (folder.a / "gone.txt").read_text() == MINE
    assert any("did not say that it deleted it" in w and "gone.txt" in w for w in folder.warnings)


def test_folder_a_file_that_is_not_accepted_here_is_not_deleted_for_it(folder, monkeypatch):
    """The sender sent it, this machine refuses the entry: that says nothing about the file that lies here."""
    from ctx_handover.engine import filetree
    from ctx_handover.engine.policy import Verdict

    real = filetree.check_tree_entry
    doc = folder.pack(folder.b).doc
    monkeypatch.setattr(
        filetree, "check_tree_entry", lambda e: Verdict(False, "special") if e["path"] == "u.txt" else real(e)
    )
    assert folder.back(doc=lambda _: doc) == folder.a
    assert (folder.a / "u.txt").read_text() == MINE
    assert any("u.txt (not accepted here)" in w for w in folder.warnings)


def test_git_from_an_older_sender_only_git_itself_proves_a_deletion(repo):
    """Its lists do not name what git ignores there. A file git tracked there and found gone, and one a commit took
    away that has no changes here, are deleted; an untracked file stays and is named."""
    repo.rb.write(".gitignore", "u.txt\n")
    repo.rb.remove("gone.txt")
    repo.rb.remove("w.txt")
    repo.rb.rm("clean.txt")
    repo.rb.run("commit", "-qm", "gone", "clean.txt", identity=True)
    repo.rb.write("sub/d.txt", KEY)
    assert repo.back(doc=_older) == repo.a
    for rel in ("u.txt", "gone.txt", "sub/d.txt"):
        assert repo.ra.path(rel).read_text() == MINE, rel
        assert repo.named(rel), rel
    assert not repo.ra.path("w.txt").exists() and not repo.ra.path("clean.txt").exists()


# -- what cannot be decided goes to a new folder ----------------------------------------------------------------------


def test_git_a_link_in_place_of_a_folder_with_uncommitted_files_is_a_conflict(repo, tmp_path):
    """The other machine moved the folder elsewhere and linked it: its files are still there for it."""
    (repo.b / "sub").rename(tmp_path / "elsewhere")
    repo.rb.symlink("sub", str(tmp_path / "elsewhere"))
    assert repo.back() != repo.a
    assert repo.ra.path("sub/d.txt").read_text() == MINE


def test_folder_a_file_in_place_of_a_folder_goes_to_a_new_folder(folder):
    shutil.rmtree(folder.b / "sub")
    (folder.b / "sub").write_text("a file now\n")
    assert folder.back() != folder.a
    assert (folder.a / "sub/d.txt").read_text() == MINE


@pytest.mark.parametrize("hidden", [False, True])
def test_git_own_changes_of_a_file_this_machine_held_back_are_never_replaced(repo, hidden):
    """``.env`` is tracked, A changed it and did not send that; B commits a change to it. A's is nowhere else. Also when
    A's git is told not to look at the file."""
    repo.ra.write(".env", "TOKEN=old\n")
    repo.ra.run("add", "-f", ".env")
    repo.ra.commit("env")
    repo.ra.write(".env", "TOKEN=only here\n")
    if hidden:
        repo.ra.run("update-index", "--skip-worktree", ".env")
    shutil.rmtree(repo.b)
    repo.go()
    repo.rb.write(".env", "TOKEN=there\n")
    repo.rb.run("add", "-f", ".env")
    repo.rb.commit("env there")
    assert repo.back() != repo.a
    assert repo.ra.path(ENV).read_text() == "TOKEN=only here\n"
    assert repo.ra.path("w.txt").read_text() == MINE


def test_git_a_stash_from_before_the_folder_came_says_nothing(repo):
    """B's old stash entry has a secret and touches a file both work on. It took nothing of what A has."""
    repo.rb.write("key.txt", KEY)
    repo.rb.run("stash", "push", "-q", "-u", "-m", "old", "--", "key.txt", "w.txt", identity=True)
    stashed = int(repo.rb.out("log", "-1", "--format=%ct", "refs/stash"))
    repo.rb.write("w.txt", "new work there\n")
    repo.since = stashed + 1.5
    assert repo.back() == repo.a, repo.warnings
    assert repo.ra.path("w.txt").read_text() == "new work there\n" and not repo.named("w.txt")
    repo.since = stashed + 0.5
    left = gitops.read_left(repo.store, repo.pack(repo.b).doc)
    assert left.stashed == {b"key.txt", b"w.txt"}, "one from the second the folder came in is not older"
    repo.rb.run("checkout", "refs/stash", "--", "w.txt")
    left = gitops.read_left(repo.store, repo.pack(repo.b).doc)
    assert left.stashed == {b"key.txt"}, "taken out and put back again"


def test_git_an_older_sender_with_a_held_back_stash_says_what_it_replaced(repo):
    repo.rb.write("key.txt", KEY)
    repo.rb.stash("wip", untracked=True)
    repo.rb.write("w.txt", "new work there\n")
    assert repo.back(doc=_older) == repo.a
    assert repo.ra.path("w.txt").read_text() == "new work there\n"
    assert [w.partition("held back: ")[2] for w in repo.warnings if "replaced here" in w] == ["w.txt"], repo.warnings
    assert repo.ra.path("s.txt").read_text() == MINE and repo.named("s.txt")


def test_git_an_older_sender_with_a_stash_says_it_also_when_nothing_is_kept(repo):
    repo.ra.run("reset", "-q", "--hard")
    for rel in ("u.txt", "gone.txt", "sub/d.txt"):
        repo.ra.path(rel).unlink(missing_ok=True)
    repo.ra.write("w.txt", MINE)
    shutil.rmtree(repo.b)
    repo.go()
    repo.rb.write("key.txt", KEY)
    repo.rb.stash("wip", untracked=True)
    repo.rb.write("w.txt", "new work there\n")
    assert repo.back(doc=_older) == repo.a
    assert any("replaced here" in w and "w.txt" in w for w in repo.warnings), repo.warnings


def test_git_a_file_in_place_of_a_folder_whose_files_lie_in_a_held_back_stash_is_a_conflict(repo):
    repo.rb.write("key.txt", KEY)
    repo.rb.stash("wip", untracked=True)
    if (repo.b / "sub").is_dir():
        (repo.b / "sub").rmdir()
    repo.rb.write("sub", "a file now\n")
    assert repo.back() != repo.a
    assert repo.ra.path("sub/d.txt").read_text() == MINE


def test_git_a_branch_that_went_apart_is_not_put_under_the_other_machines_files(repo):
    """B is on ``other``, and A has commits of its own on that branch: its files would show as changes of A's."""
    repo.ra.run("branch", "other")
    shutil.rmtree(repo.b)
    repo.go()
    tree = repo.ra.out("rev-parse", "HEAD^{tree}")
    mine = repo.ra.run("commit-tree", "-p", "HEAD", "-m", "mine", tree, identity=True).stdout.decode().strip()
    repo.ra.run("update-ref", "refs/heads/other", mine)
    repo.rb.run("checkout", "-q", "other")
    repo.rb.write("clean.txt", "there\n")
    repo.rb.run("commit", "-qm", "there", "clean.txt", identity=True)
    before = _view(repo.ra)
    assert repo.back() != repo.a
    assert _view(repo.ra) == before


def test_git_a_version_sent_beside_a_held_back_stash_does_not_replace_uncommitted_changes(repo):
    """B stashes A's changes with a secret among them, then works on: what it sends is not built on them."""
    repo.rb.write("key.txt", KEY)
    repo.rb.stash("wip", untracked=True)
    repo.rb.write("w.txt", "new work there\n")
    assert repo.back() != repo.a
    assert repo.ra.path("w.txt").read_text() == MINE


def test_git_a_change_hidden_from_git_after_the_handover_is_never_replaced(repo):
    repo.ra.run("update-index", "--skip-worktree", "clean.txt")
    repo.ra.write("clean.txt", "hidden here\n")
    repo.rb.write("clean.txt", "edited there\n")
    assert repo.back() != repo.a
    assert repo.ra.path("clean.txt").read_text() == "hidden here\n"


def test_folder_a_folder_in_place_of_a_file_goes_to_a_new_folder(folder):
    (folder.b / "u.txt").unlink()
    (folder.b / "u.txt").mkdir()
    (folder.b / "u.txt" / "in.txt").write_text("in\n")
    assert folder.back() != folder.a
    assert (folder.a / "u.txt").read_text() == MINE


# -- the way there again: this machine's own version of a file it held back -------------------------------------------


def test_git_the_next_handover_with_a_held_back_change_of_a_tracked_file_lands_in_place(repo):
    repo.rb.write("w.txt", KEY)
    for n in range(2):
        assert repo.back() == repo.a and repo.ra.path("w.txt").read_text() == MINE
        repo.ra.write("clean.txt", f"edited here {n}\n")
        assert repo.forth() == repo.b, repo.warnings
        assert repo.rb.path("w.txt").read_text() == KEY
        assert repo.rb.path("clean.txt").read_text() == f"edited here {n}\n"
        assert any("w.txt" in w and "as this machine has it" in w for w in repo.warnings), repo.warnings
    repo.back()
    repo.ra.write("w.txt", "changed at both\n")
    assert repo.forth() != repo.b, "two versions of one file"
    assert repo.rb.path("w.txt").read_text() == KEY


def test_git_an_executable_bit_that_differs_is_named(repo):
    (repo.b / ".git/info").mkdir(exist_ok=True)
    (repo.b / ".git/info/exclude").write_text("u.txt\n")
    assert repo.back() == repo.a
    os.chmod(repo.a / "u.txt", 0o755)  # noqa: S103 - executable test fixture
    assert repo.forth() != repo.b, "changed at A, and B's own file is in the way"


@pytest.mark.parametrize("why", ["size", "key", "ignored", "ignored-same"])
def test_git_the_next_handover_still_lands_in_place(repo, why):
    """B held ``u.txt`` back, so A kept the version from before and sends it again. B's own is the newer one: it stays,
    and the repository is not put into a new folder for it."""
    cfg = None
    if why == "size":
        cfg = _grown(repo, "u.txt")
    elif why == "key":
        repo.rb.write("u.txt", KEY)
    else:
        (repo.b / ".git/info").mkdir(exist_ok=True)
        (repo.b / ".git/info/exclude").write_text("u.txt\n")
        repo.rb.write("u.txt", MINE if why == "ignored-same" else "newer there\n")
    own = repo.rb.path("u.txt").read_text()
    for n in range(2):
        assert repo.back(cfg=cfg) == repo.a
        repo.ra.write("clean.txt", f"edited here {n}\n")
        assert repo.forth() == repo.b, repo.warnings
        assert repo.rb.path("u.txt").read_text() == own
        assert repo.rb.path("clean.txt").read_text() == f"edited here {n}\n"
        assert any("u.txt" in w for w in repo.warnings) == (why != "ignored-same"), repo.warnings
    if why != "ignored-same":
        repo.back(cfg=cfg)
        repo.ra.write("u.txt", "changed at both\n")
        assert repo.forth() != repo.b, "two versions of one file"
        assert repo.rb.path("u.txt").read_text() == own


def test_git_a_released_secret_travels_again_and_again(repo):
    (repo.a / ".env").write_text("TOKEN=1\n")
    released = make_cfg(repo.home, repo.hermes_home, include_secret=(str(repo.a / ".env"),))
    shutil.rmtree(repo.b)
    repo.go(cfg=released)
    for _ in range(2):
        assert repo.back() == repo.a
        assert repo.forth(cfg=released) == repo.b, repo.warnings


# -- a step that stopped in the middle ----------------------------------------------------------------------------

STEPS = ("read-tree", "update-index", "update-ref", "symbolic-ref")


class _Dies(BaseException):
    pass


def _dies_at(monkeypatch, repo: Path, nth: int, steps=STEPS) -> list[int]:
    """The nth git command of the step that changes the repository never runs: the process died before it."""
    real, seen = gitops.Git.run, [0]

    def run(self, args, **kw):
        if args and args[0] in steps and kw.get("cwd") == repo and "GIT_INDEX_FILE" not in (kw.get("env_extra") or {}):
            seen[0] += 1
            if seen[0] == nth:
                raise _Dies
        return real(self, args, **kw)

    monkeypatch.setattr(gitops.Git, "run", run)
    return seen


def _resumed(t: Trip, snap: dict, staging: Path) -> materialize.WorkspaceTxn:
    return materialize.WorkspaceTxn.restore(
        snap, staging, t.git, t.store, lambda *e: None, cfg=t.cfg, workspace_root=str(t.root)
    )


def _view(r: RepoBuilder) -> tuple:
    return r.worktree_digest(), r.index_entries(), r.refs(), r.status(), r.stash_list()


def _busy_return(t: Trip) -> None:
    """A return trip with one of everything: held back, ignored, staged, private, deleted, changed, new, stashed."""
    t.ra.write(".env", "TOKEN=old\n")
    t.ra.run("add", "-f", ".env")
    t.ra.commit("env")
    t.ra.write(".env", "TOKEN=staged here\n")
    t.ra.run("add", "-f", ".env")
    t.ra.write(".env", "TOKEN=only here\n")
    shutil.rmtree(t.b)
    t.go()
    t.rb.write("clean.txt", "stash me\n")
    t.rb.stash("there", paths=["clean.txt"])
    t.rb.write("clean.txt", "committed there\n")
    t.rb.run("commit", "-qm", "there", "clean.txt", identity=True)
    t.rb.write("clean.txt", "edited there\n")
    t.rb.write("w.txt", KEY)
    t.rb.write("s.txt", KEY)
    t.rb.write(".gitignore", "u.txt\n")
    t.rb.remove("gone.txt")
    t.rb.write("added/there.txt", "new\n")


@pytest.mark.parametrize("nth", range(1, 11))
def test_git_return_that_died_anywhere_is_repeated_and_loses_nothing(repo, monkeypatch, nth, tmp_path):
    _busy_return(repo)
    txn = repo.prepare_back()
    snap = txn.snapshot()
    before = _view(repo.ra)
    shutil.copytree(repo.a, tmp_path / "copy", symlinks=True)
    with monkeypatch.context() as m:
        _dies_at(m, repo.a, nth)
        with pytest.raises(_Dies):
            repo.commit(txn)
    again = _resumed(repo, snap, txn.staging)
    repo.commit(again)
    assert again.dests()[0][1] == str(repo.a)
    for rel in ("u.txt", "w.txt", "s.txt", "sub/d.txt"):
        assert repo.ra.path(rel).read_text() == MINE, rel
    assert repo.ra.path(ENV).read_text() == "TOKEN=only here\n"
    assert repo.ra.out("show", ":.env") == "TOKEN=staged here"
    assert repo.ra.out("show", ":s.txt") == "staged here"
    assert repo.ra.path("clean.txt").read_text() == "edited there\n" and not repo.ra.path("gone.txt").exists()
    assert repo.ra.head() == repo.rb.head() and len(repo.ra.stash_list()) == 1
    ((_, _forward, inverse),) = again.commit_steps()
    inverse()
    assert _view(repo.ra) == before


def test_git_a_step_that_died_at_its_end_gives_the_permissions_back(repo, monkeypatch):
    """Everything was done but the permissions; the next run finds the repository as the step leaves it."""
    (repo.a / "u.txt").chmod(0o600)
    (repo.b / "u.txt").write_text("edited there\n")
    txn = repo.prepare_back()
    snap = txn.snapshot()

    def dies(*args, **kw):
        raise _Dies

    with monkeypatch.context() as m:
        m.setattr(gitapply, "_set_modes", dies)
        with pytest.raises(_Dies):
            repo.commit(txn)
    assert (repo.a / "u.txt").read_text() == "edited there\n"
    repo.commit(_resumed(repo, snap, txn.staging))
    assert (repo.a / "u.txt").stat().st_mode & 0o777 == 0o600


def test_git_the_last_step_of_that_table_is_the_last_one(repo, monkeypatch):
    _busy_return(repo)
    txn = repo.prepare_back()
    seen = _dies_at(monkeypatch, repo.a, 0)
    repo.commit(txn)
    assert seen == [10], "test_git_return_that_died_anywhere_is_repeated_and_loses_nothing covers every step"


@pytest.mark.parametrize("object_format", ["sha1", "sha256"])
@pytest.mark.parametrize("commits", [0, 1])
def test_git_what_only_this_machine_knew_survives_an_interruption(trip, monkeypatch, commits, object_format):
    """Nothing of what is uncommitted here comes back, so no object of it is in the repository: the tree the step had
    read into the index when it died names files only its own folder holds. Also without a commit and with SHA-256."""
    t = trip(ItemKind.GIT_REPO)
    t.ra = RepoBuilder.init(t.a, object_format=object_format)
    if commits:
        t.ra.write("w.txt", "committed\n")
        t.ra.commit_all("one")
    t.ra.write("s.txt", "staged here\n")
    t.ra.add("s.txt")
    for rel in ("w.txt", "s.txt", "u.txt", "gone.txt"):
        t.ra.write(rel, f"{rel} only here\n")
    t.go()
    rb = RepoBuilder(t.b)
    for rel in ("w.txt", "s.txt"):
        rb.write(rel, KEY)
    rb.write(".gitignore", "u.txt\n")
    rb.remove("gone.txt")
    before = t.ra.worktree_digest()
    txn = t.prepare_back()
    snap = txn.snapshot()
    with monkeypatch.context() as m:
        _dies_at(m, t.a, 5)
        with pytest.raises(_Dies):
            t.commit(txn)
    again = _resumed(t, snap, txn.staging)
    t.commit(again)
    assert again.dests()[0][1] == str(t.a)
    assert not t.ra.path("gone.txt").exists() and t.ra.path(".gitignore").exists()
    for rel in ("w.txt", "s.txt", "u.txt"):
        assert t.ra.path(rel).read_text() == f"{rel} only here\n"
    assert t.ra.out("show", ":s.txt") == "staged here"
    ((_, _forward, inverse),) = again.commit_steps()
    inverse()
    assert t.ra.worktree_digest() == before


@pytest.mark.parametrize("committed", [False, True])
def test_git_a_refused_return_changes_nothing(repo, committed, user_home):
    """A's tracked file is a second name of a credential file and was held back; B changes it. The in-place way back
    cannot take that: whatever ends it, A's file keeps its content (until 0.1.8 the return failed and reset it)."""
    key = user_home / ".ssh" / "config"
    key.parent.mkdir(mode=0o700)
    key.write_text("work of today\n")
    repo.ra.remove("w.txt")
    os.link(key, repo.ra.path("w.txt"))
    shutil.rmtree(repo.b)
    repo.go()
    assert repo.rb.path("w.txt").read_text() == "committed\n", "it was held back"
    repo.rb.write("w.txt", "edited there\n")
    if committed:
        repo.rb.add("w.txt")
        repo.rb.commit("there")
    before = _view(repo.ra)
    assert repo.back() != repo.a
    assert _view(repo.ra) == before and repo.ra.path("w.txt").read_text() == "work of today\n"


@pytest.mark.parametrize("uncommitted", [False, True])
@pytest.mark.parametrize("nth", [5, 99])
def test_git_a_file_changed_after_the_interruption_is_not_overwritten(repo, monkeypatch, nth, uncommitted):
    repo.rb.write("clean.txt", "edited there\n")
    repo.rb.write("w.txt", "edited there too\n")
    repo.rb.remove("gone.txt")
    txn = repo.prepare_back()
    snap = txn.snapshot()
    with monkeypatch.context() as m:
        _dies_at(m, repo.a, nth)
        try:
            repo.commit(txn)
        except _Dies:
            pass
    repo.ra.write("clean.txt", "typed here since\n")
    if uncommitted:
        repo.ra.write("gone.txt", "written again since\n")
    with pytest.raises(gitops.ConflictError, match="is as it was" if uncommitted else "changed while") as got:
        repo.commit(_resumed(repo, snap, txn.staging))
    assert repo.ra.path("clean.txt").read_text() == "typed here since\n"
    assert repo.ra.path("gone.txt").read_text() == ("written again since\n" if uncommitted else MINE)
    if uncommitted:  # its version from before was not committed: the staging has it, and stays
        assert got.value.details["needs_attention"] is True and got.value.details["count"] == 1
        assert Path(got.value.message.rpartition(" is ")[2]).read_text() == MINE
        assert "before" in {p.parent.name for p in materialize.only_copies(txn.staging)}
    else:
        assert "needs_attention" not in got.value.details
    assert repo.ra.path("w.txt").read_text() == MINE, "the rest is as it was"


@pytest.mark.parametrize("nth", [1, 4, 6, 7])
def test_git_a_merge_begun_since_an_interruption_keeps_the_staging(repo, monkeypatch, nth):
    """Nothing can be undone while git merges, and the uncommitted files of this machine lie in the staging only."""
    repo.rb.write("w.txt", "edited there\n")
    repo.rb.write("u.txt", "edited there\n")
    txn = repo.prepare_back()
    snap = txn.snapshot()
    with monkeypatch.context() as m:
        _dies_at(m, repo.a, nth)
        with pytest.raises(_Dies):
            repo.commit(txn)
    merging = repo.a / ".git" / "MERGE_HEAD"
    merging.write_text(repo.ra.head() + "\n")
    again = _resumed(repo, snap, txn.staging)
    with pytest.raises(gitops.ConflictError) as got:
        repo.commit(again)
    if repo.ra.path("w.txt").read_text() == MINE:  # it had not changed a file yet
        return
    assert nth > 1 and got.value.details["needs_attention"] is True
    with pytest.raises(gitops.ConflictError) as kept:
        again.discard()
    assert kept.value.details["needs_attention"] is True and txn.staging.exists()
    assert [p.name for p in materialize.only_copies(txn.staging)] == ["out-objects"]
    merging.unlink()
    command = got.value.message.rpartition("then run: ")[2]
    name, _, args = command.partition(" git -C ")
    var, _, where = name.partition("=")
    dest, _, tree = args.partition(" checkout ")
    repo.ra.run("checkout", tree.partition(" ")[0], "--", ".", env_extra={var: where})
    assert dest == str(repo.a)
    for rel in ("w.txt", "u.txt", "s.txt", "new.txt"):
        assert repo.ra.path(rel).read_text() == MINE, rel


@pytest.mark.parametrize("since", ["created", "edited", "removed"])
def test_folder_a_resumed_step_that_refuses_puts_everything_back_first(folder, monkeypatch, since):
    """The step died with a file in its backup, and somebody made, edited or deleted another one that is on the list.
    The backup was the only copy, and the staging goes when the job ends."""
    from ctx_handover.engine import filetree

    (folder.b / "gone.txt").unlink()
    for rel in ("u.txt", "w.txt", "new.txt"):
        (folder.b / rel).write_text("edited there\n")
    txn = folder.prepare_back()
    snap = txn.snapshot()
    real = filetree._move

    def move(*args):
        real(*args)
        raise _Dies

    with monkeypatch.context() as m:
        m.setattr(filetree, "_move", move)
        with pytest.raises(_Dies):
            folder.commit(txn)
    away = [rel for rel in ("gone.txt", "u.txt", "w.txt") if not (folder.a / rel).exists()]
    assert len(away) == 1
    other = next(rel for rel in ("w.txt", "u.txt") if rel not in away)
    if since == "created":
        (folder.a / "new.txt").write_text("typed here\n")
    elif since == "edited":
        (folder.a / other).write_text("typed here\n")
    else:
        (folder.a / other).unlink()
    again = _resumed(folder, snap, txn.staging)
    with pytest.raises(gitops.ConflictError) as got:
        folder.commit(again)
    assert "needs_attention" not in got.value.details
    assert (folder.a / away[0]).read_text() == MINE, "undone by the step itself, not by the clean-up"
    again.discard()
    shutil.rmtree(txn.staging)
    assert (folder.a / away[0]).read_text() == MINE
    texts = {(folder.a / rel).read_text() for rel in ("new.txt", other) if (folder.a / rel).exists()}
    assert since == "removed" or "typed here\n" in texts


def test_folder_the_staging_is_not_given_up_while_it_has_the_only_copy(folder, monkeypatch):
    """The job ends without another try of the step: what lies in a backup goes back, or the staging stays."""
    from ctx_handover.engine import filetree

    (folder.b / "w.txt").write_text("edited there\n")
    txn = folder.prepare_back()
    snap = txn.snapshot()
    with monkeypatch.context() as m:
        m.setattr(filetree, "_swap_in", lambda *a: (_ for _ in ()).throw(_Dies()))
        with pytest.raises(_Dies):
            folder.commit(txn)
    (folder.a / "w.txt").write_text("typed here since\n")
    with pytest.raises(gitops.ConflictError) as got:
        _resumed(folder, snap, txn.staging).discard()
    assert got.value.details["needs_attention"] is True
    (kept,) = materialize.only_copies(txn.staging)
    assert kept.read_text() == MINE and materialize.backup_origins(snap)[str(kept)] == str(folder.a / "w.txt")
    (folder.a / "w.txt").unlink()
    _resumed(folder, snap, txn.staging).discard()
    assert (folder.a / "w.txt").read_text() == MINE and materialize.only_copies(txn.staging) == []


def test_git_a_half_written_file_is_no_change_of_the_user(repo, monkeypatch):
    """git was killed while it wrote the file: the beginning of what it was writing gives way."""
    big = "a line of the other machine\n" * 5000
    repo.rb.write("w.txt", big)
    txn = repo.prepare_back()
    snap = txn.snapshot()
    with monkeypatch.context() as m:
        _dies_at(m, repo.a, 4)
        with pytest.raises(_Dies):
            repo.commit(txn)
    repo.ra.write("w.txt", big[:70_000])
    repo.commit(_resumed(repo, snap, txn.staging))
    assert repo.ra.path("w.txt").read_text() == big


def test_git_the_inverse_drops_only_its_own_stash_entries(repo):
    repo.rb.write("clean.txt", "stash me\n")
    repo.rb.stash("there", paths=["clean.txt"])
    txn = repo.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    assert [m for _, m in repo.ra.stash_list()] == ["On main: there"]
    repo.ra.run("stash", "push", "-q", "-m", "mine since", "--", "w.txt", identity=True)
    repo.ra.write("w.txt", MINE)
    inverse()
    assert [m for _, m in repo.ra.stash_list()] == ["On main: mine since"]


@pytest.mark.parametrize("nth", [4, 6, 8, 99])
@pytest.mark.parametrize("detached", [False, True])
def test_git_a_commit_made_since_an_interruption_stays_where_it_is(repo, monkeypatch, nth, detached):
    """Also when the other machine committed nothing, so no branch was to move, and with a detached HEAD."""
    if detached:
        repo.ra.run("checkout", "-q", "--detach")
        shutil.rmtree(repo.b)
        repo.go()
    repo.rb.write("w.txt", "edited there\n")
    txn = repo.prepare_back()
    snap = txn.snapshot()
    with monkeypatch.context() as m:
        _dies_at(m, repo.a, nth)
        try:
            repo.commit(txn)
        except _Dies:
            pass
    repo.ra.write("mine.txt", "committed since\n")
    repo.ra.add("mine.txt")
    mine = repo.ra.commit("mine since")
    before = _view(repo.ra)
    with pytest.raises(gitops.ConflictError) as got:
        repo.commit(_resumed(repo, snap, txn.staging))
    assert got.value.details["needs_attention"] is True
    assert repo.ra.head() == mine and _view(repo.ra) == before


@pytest.mark.parametrize("undo", [False, True])
def test_git_the_repository_is_whole_when_the_staging_is_gone(repo, undo):
    """git remembers the tree an index was read from; one that lies in the staging only breaks ``git gc`` later."""
    repo.rb.write("s.txt", KEY)
    repo.rb.write("new.txt", KEY)
    txn = repo.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    if undo:
        inverse()
    shutil.rmtree(txn.staging)
    repo.ra.run("fsck", "--no-dangling")
    repo.ra.run("gc", "-q", "--prune=now")
    assert repo.ra.out("show", ":new.txt") == "staged new"


def test_git_the_inverse_leaves_a_commit_made_since(repo):
    repo.rb.commit("there", allow_empty=True)
    txn = repo.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    mine = repo.ra.commit("mine since", allow_empty=True)
    with pytest.raises(gitops.ConflictError) as got:
        inverse()
    assert got.value.details["needs_attention"] is True
    assert repo.ra.head() == mine


def test_folder_the_inverse_does_not_replace_a_file_changed_since(folder):
    (folder.b / "w.txt").write_text("edited there\n")
    (folder.b / "u.txt").write_text("edited there\n")
    (folder.b / "gone.txt").unlink()
    txn = folder.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    (folder.a / "w.txt").write_text("typed here since\n")
    (folder.a / "gone.txt").write_text("written again\n")
    with pytest.raises(gitops.ConflictError) as got:
        inverse()
    assert got.value.details["needs_attention"] is True and got.value.details["count"] == 2
    assert (folder.a / "w.txt").read_text() == "typed here since\n"
    assert (folder.a / "gone.txt").read_text() == "written again\n"
    assert (folder.a / "u.txt").read_text() == MINE, "the rest is as it was"


def test_folder_a_file_written_while_the_step_waits_is_not_overwritten(folder, monkeypatch):
    """The process died between moving the old file aside and putting the new one there; somebody wrote one since."""
    from ctx_handover.engine import filetree

    (folder.b / "w.txt").write_text("edited there\n")
    txn = folder.prepare_back()
    snap = txn.snapshot()
    with monkeypatch.context() as m:
        m.setattr(filetree, "_swap_in", lambda *a: (_ for _ in ()).throw(_Dies()))
        with pytest.raises(_Dies):
            folder.commit(txn)
    assert not (folder.a / "w.txt").exists()
    (folder.a / "w.txt").write_text("typed here since\n")
    with pytest.raises(gitops.ConflictError):
        folder.commit(_resumed(folder, snap, txn.staging))
    assert (folder.a / "w.txt").read_text() == "typed here since\n"


def _file_system(monkeypatch, kind: str) -> None:
    """``apart``: the staging lies on another file system than the folder, ``os.replace`` between them fails.
    ``no inodes``: a renamed file gets a new inode number."""
    from ctx_handover.engine import filetree

    real = os.replace

    def replace(src, dst, **kw):
        if ("tree-backup" in str(src)) != ("tree-backup" in str(dst)):
            if kind == "apart":
                raise OSError(errno.EXDEV, "Invalid cross-device link")
            if kind == "no inodes":
                st = os.lstat(src)
                Path(dst).unlink(missing_ok=True)
                shutil.copy2(src, dst, follow_symlinks=False)
                os.utime(dst, ns=(st.st_atime_ns, st.st_mtime_ns), follow_symlinks=False)
                os.unlink(src)
                return None
        return real(src, dst, **kw)

    monkeypatch.setattr(filetree.os, "replace", replace)


@pytest.mark.parametrize("disk", ["one", "apart", "no inodes"])
def test_folder_files_and_links_are_replaced_and_deleted_and_come_back(trip, monkeypatch, disk):
    t = trip(ItemKind.FILE_TREE)
    t.a.mkdir()
    for rel in ("changed.txt", "deleted.txt", "v1", "v2"):
        (t.a / rel).write_text(f"{rel}\n")
    os.symlink("v1", t.a / "current")
    os.symlink("v1", t.a / "old")
    t.go()
    (t.b / "changed.txt").write_text("edited there\n")
    (t.b / "deleted.txt").unlink()
    (t.b / "old").unlink()
    (t.b / "current").unlink()
    os.symlink("v2", t.b / "current")
    _file_system(monkeypatch, disk)
    before = tree_digest(t.a, exclude=())
    txn = t.prepare_back()
    ((_, forward, inverse),) = txn.commit_steps()
    forward()
    assert txn.dests()[0][1] == str(t.a)
    assert os.readlink(t.a / "current") == "v2" and (t.a / "changed.txt").read_text() == "edited there\n"
    assert not (t.a / "deleted.txt").exists() and not os.path.lexists(t.a / "old")
    inverse()
    assert tree_digest(t.a, exclude=()) == before


@pytest.mark.parametrize("disk", ["one", "apart"])
def test_folder_a_file_written_to_until_it_is_moved_aside_is_not_lost(folder, monkeypatch, disk):
    """Somebody saves the file between the last look at it and the move."""
    from ctx_handover.engine import filetree

    (folder.b / "w.txt").write_text("edited there\n")
    _file_system(monkeypatch, disk)
    txn = folder.prepare_back()
    real, done = filetree._move, []

    def move(src, dst, *args):
        if not done:
            done.append(1)
            Path(src).write_text("typed in that moment\n")
        return real(src, dst, *args)

    monkeypatch.setattr(filetree, "_move", move)
    with pytest.raises(gitops.ConflictError, match="changed while"):
        folder.commit(txn)
    assert (folder.a / "w.txt").read_text() == "typed in that moment\n"


@pytest.mark.parametrize("kind", ["folder", "repo"])
@pytest.mark.parametrize("began", [False, True])
def test_a_return_an_older_version_prepared_is_not_finished(kind, began, request, monkeypatch):
    """The plugin was updated between PREPARE and commit: that PREPARE took every missing file for deleted."""
    from ctx_handover.engine import filetree

    t = request.getfixturevalue(kind)
    (t.b / "gone.txt").unlink()
    (t.b / "w.txt").write_text("edited there\n")
    txn = t.prepare_back()
    snap = txn.snapshot()
    del snap["items"][0]["state"]["proven"]
    if began:
        with monkeypatch.context() as m:
            _dies_at(m, t.a, 5)
            m.setattr(filetree, "_swap_in", lambda *a: (_ for _ in ()).throw(_Dies()))
            with pytest.raises(_Dies):
                t.commit(txn)
    with pytest.raises(gitops.ConflictError, match="hand over again"):
        t.commit(_resumed(t, snap, txn.staging))
    assert (t.a / "gone.txt").read_text() == MINE and (t.a / "w.txt").read_text() == MINE


# -- what the sender lists ----------------------------------------------------------------------------------------


def test_the_list_names_everything_that_is_there_and_was_not_sent(repo):
    """Ignored folders as one entry, everything else by itself; nothing that was sent and nothing that is gone."""
    rb = repo.rb
    rb.write(".gitignore", "build/\n*.log\n")
    rb.write("build/a/b.o", "x")
    rb.write("logs/one.log", "x")
    rb.write("logs/deep/two.log", "x")
    rb.write("sub/three.log", "x")
    rb.write("key.pem", KEY)
    rb.write(b"n\xe4.log", b"x")
    os.mkfifo(rb.path("pipe"))
    RepoBuilder.init(rb.path("inner")).commit("inner", allow_empty=True)
    rb.remove("gone.txt")
    left = gitops.read_left(repo.store, repo.pack(repo.b).doc)
    assert left.complete
    assert left.names == {
        b"build": "ignored",
        b"logs/one.log": "ignored",
        b"logs/deep/two.log": "ignored",
        b"sub/three.log": "ignored",
        b"n\xe4.log": "ignored",
        b"key.pem": "secret",
        b"pipe": "special",
        b"inner": "nested_repo",
    }
    assert left.why(b"build/a/b.o") == "ignored" and left.why(b"gone.txt") is None and left.why(b"w.txt") is None


def test_a_name_in_another_unicode_form_is_the_same_name():
    left = gitops.LeftOut({"u\u0308ber/a.txt".encode(): "size"}, True)
    assert left.why("\u00fcber/a.txt".encode()) == "size" and left.why(b"uber/a.txt") is None


def test_git_a_pipe_in_place_of_a_tracked_file_is_left_out(repo):
    """``git add`` fails on it: the handover ended with an internal error."""
    repo.rb.remove("w.txt")
    os.mkfifo(repo.rb.path("w.txt"))
    assert repo.back() == repo.a
    assert repo.ra.path("w.txt").read_text() == MINE and repo.named("w.txt")


def test_a_folder_that_cannot_be_read_is_on_the_list(repo, monkeypatch):
    """git passes over it with a line on stderr and says nothing in its answer."""
    real = os.scandir

    def scandir(path):
        if os.fsencode(path).endswith(b"/sub"):
            raise PermissionError(13, "Permission denied")
        return real(path)

    monkeypatch.setattr(os, "scandir", scandir)
    names: dict[bytes, str] = {}
    gitops.add_unsent(repo.b, {b"w.txt"}, names)
    assert names[b"sub"] == "unreadable" and names[b"u.txt"] == "changed" and b"w.txt" not in names


def test_kept_files_are_named_in_lines_the_report_shows_whole():
    kept = [(f"folder/file-{i:04d}.txt", None if i % 2 else "size") for i in range(2 * gitops.DOC_LIST_CAP + 4)]
    lines = gitops.kept_warnings("/x", kept)
    assert all(len(line) < 600 for line in lines)
    text = "\n".join(lines)
    assert "file-0000.txt (too large)" in text and "file-0001.txt" in text
    assert text.count("and 2 more") == 2
