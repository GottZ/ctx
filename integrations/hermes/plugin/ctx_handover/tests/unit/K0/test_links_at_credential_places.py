"""K0: a link at a credential place of the home, or in a store of it, counts by where it leads, for a file and for a
folder, in a project with git and in one without, and for the project folder itself.

``where`` is the project folder; what a form puts there has no name and no content a rule knows.
"""
# ruff: noqa: F811 - ``lay`` is a fixture of another module

from __future__ import annotations

import dataclasses
import os
from collections.abc import Callable
from pathlib import Path

import pytest

from ctx_handover.engine import policy
from ctx_handover.engine.errors import PolicyDenied
from ctx_handover.engine.policy import PolicyConfig, SourceCheckCache, Verdict
from ctx_handover.tests.unit.K0.test_credential_dirs import (  # noqa: F401
    HERMES,
    OK,
    SECRET,
    Lay,
    _opened,
    _second_name,
    _write,
    lay,
)


def _link(at: Path, target: Path | str) -> None:
    at.parent.mkdir(parents=True, exist_ok=True)
    os.symlink(target, at)


def _file(spec: str, *, at: str = "home") -> Callable[[Lay, Path], Path]:
    """The place ``spec`` is a link to a file of the project."""

    def make(lay: Lay, where: Path) -> Path:
        file = _write(where / "kept" / "st.db")
        _link(getattr(lay, at) / spec, file)
        return file

    return make


def _folder(spec: str, *, at: str = "home", below: str = "") -> Callable[[Lay, Path], Path]:
    """The place ``spec`` is a link to a folder of the project; the file lies in it, or below it."""

    def make(lay: Lay, where: Path) -> Path:
        file = _write(where / "kept" / below / "st.db")
        _link(getattr(lay, at) / spec, where / "kept")
        return file

    return make


def _chain(lay: Lay, where: Path) -> Path:
    file = _write(where / "kept" / "st.db")
    _link(lay.home / "l1", file)
    _link(lay.home / "l2", "l1")
    _link(lay.home / ".netrc", "l2")
    return file


def _on_the_way(lay: Lay, where: Path) -> Path:
    """``~/.config/tool`` is a link, and in there the file with the secret name is one."""
    file = _write(where / "kept" / "st.db")
    _link(lay.home / ".config" / "tool", lay.home / "dots" / "tool")
    _link(lay.home / "dots" / "tool" / "credentials.json", file)
    return file


def _from_a_led_folder(lay: Lay, where: Path) -> Path:
    """``~/.ssh/config.d`` leads to a folder beside the project, and a file in there is a link into it."""
    file = _write(where / "kept" / "st.db")
    _link(lay.home / ".ssh" / "config.d", lay.home / "dots" / "ssh")
    _link(lay.home / "dots" / "ssh" / "work", file)
    return file


def _on_the_way_in_hermes(lay: Lay, where: Path) -> Path:
    """``cache`` of the Hermes home is a link: ``cache/bws_cache.json`` is listed, ``cache`` is not."""
    file = _write(where / "bws_cache.json")
    _link(lay.root / "cache", where)
    return file


PROFILE_HOME = ".hermes/profiles/work/home"
FORMS: dict[str, tuple[Callable[[Lay, Path], Path], Verdict]] = {
    "a file at the top of the home": (_file(".netrc"), SECRET),
    "a chain": (_chain, SECRET),
    "a file with a secret name in ~/.config": (_file(".config/rclone.conf"), SECRET),
    "one folder below ~/.config": (_file(".config/tool/credentials.json"), SECRET),
    "a link on the way in ~/.config": (_on_the_way, SECRET),
    "a file in a store": (_file(".config/gh/hosts.yml"), SECRET),
    "a file deep in a store": (_file(".kube/a/b/c"), SECRET),
    "a file in a folder only Hermes lists": (_file(".codex/config.toml"), SECRET),
    "a file in a browser profile": (_file(".mozilla/firefox/key4.db"), SECRET),
    "a folder in a store": (_folder(".ssh/config.d"), SECRET),
    "deep below a folder in a store": (_folder(".ssh/config.d", below="a/b/c"), SECRET),
    "a file in a folder a store leads to": (_from_a_led_folder, SECRET),
    "a file of the Hermes home": (_file("honcho.json", at="profile"), HERMES),
    "a file of the Hermes root": (_file("honcho.json", at="root"), HERMES),
    "a file in a store of Hermes": (_file("pairing/one.json", at="profile"), HERMES),
    "a store of Hermes": (_folder("pairing", at="profile"), HERMES),
    "deep below a store of Hermes": (_folder("pairing", at="profile", below="a/b/c"), HERMES),
    "a link on the way in the Hermes home": (_on_the_way_in_hermes, HERMES),
}


def _changed(file: Path, where: Path, cfg: PolicyConfig) -> Verdict:
    """As a changed file git tracks is asked about."""
    return policy.check_source_file(file, cfg, explicit=True, item_root=where, follow_link=False, proven_only=True)


@pytest.mark.parametrize("outside", [False, True], ids=["in the home", "outside of it"])
@pytest.mark.parametrize("form", FORMS)
def test_what_a_link_at_a_credential_place_leads_to_stays(form, outside, lay):
    """★ In a project, new or changed, when the conversation read it, and when it is opened. What lies beside it, and
    the project folder, travel. ``--include-secret`` releases a file of the home, nothing one of Hermes."""
    make, verdict = FORMS[form]
    where = (lay.home.parent / "disk" if outside else lay.home) / "proj"
    file, beside = make(lay, where), _write(where / "notes" / "a.txt")
    cfg = lay.cfg(credential_dirs=(".codex",))
    wide = dataclasses.replace(cfg, export_roots=(where,))

    def judged(c: PolicyConfig) -> list[Verdict]:
        return [
            policy.check_source_file(file, c, explicit=False, item_root=where),
            _changed(file, where, c),
            policy.check_source_file(file, dataclasses.replace(c, export_roots=(where,)), explicit=True),
        ]

    assert judged(cfg) == [verdict] * 3
    assert _opened(file, wide) == verdict.reason
    assert [_changed(beside, where, cfg), policy.check_source_file(beside, wide, explicit=False)] == [OK, OK]
    assert _opened(beside, wide) is None
    if form != "a link on the way in the Hermes home":
        assert policy.check_source_file(where, cfg, explicit=True, item_root=where) == OK
    lifted = dataclasses.replace(cfg, include_secret=frozenset({str(file)}))
    assert judged(lifted) == [OK if verdict == SECRET else HERMES] * 3


@pytest.mark.parametrize("below", ["", "p", "a/b/p"])
@pytest.mark.parametrize(
    ("link", "verdict"), [(".ssh/x", SECRET), (".config/gh/x/y", SECRET), (".hermes/pairing", HERMES)]
)
def test_a_project_that_lies_where_a_folder_of_a_store_leads(link, verdict, below, lay):
    """★ The project folder is refused itself, so that the plan can ask; so is such a folder the conversation names. A
    folder in a project is not: its files are, one by one, and each can be released."""
    there = lay.home / "src"
    project = there / below
    project.mkdir(parents=True)
    _link(lay.home / link, there)
    cfg = lay.cfg()
    assert policy.check_source_file(project, cfg, explicit=True, item_root=project) == verdict
    assert policy.check_source_file(project, cfg, explicit=False) == verdict
    beside = _write(lay.home / "src-2" / "a.txt")
    assert policy.check_source_file(beside.parent, cfg, explicit=True, item_root=beside.parent) == OK
    assert policy.check_source_file(there, cfg, explicit=False, item_root=lay.home) == OK
    named = dataclasses.replace(cfg, include_secret=frozenset({str(project)}))
    assert policy.check_source_file(project, named, explicit=True, item_root=project) == (
        OK if verdict == SECRET else HERMES
    )
    file = _write(project / "a.txt")
    assert policy.check_source_file(file, named, explicit=False, item_root=project) == verdict


@pytest.mark.parametrize(
    ("link", "target"),
    [
        (".aws", ""),
        (".aws", ".."),
        (".aws", "/"),
        (".ssh/x", ""),
        (".ssh/x", ".."),
        (".ssh/x", "/"),
        (".hermes/profiles/work/home", ""),
        (".hermes/profiles/work/home", ".."),
        (".hermes/profiles/work/home", "/"),
        (".netrc", ".netrc"),
        (".netrc", "gone"),
        (".ssh/x", "gone"),
        (".config/tool", ""),
    ],
)
def test_a_link_to_a_home_or_above_it_or_to_nothing_holds_no_project(link, target, lay):
    """★ Nor does a link in the home that has nothing to do with a credential, although a store leads there."""
    file = _write(lay.project / "a.txt")
    _link(lay.home / "again", file)
    _link(lay.home / "folder", lay.project)
    _link(lay.home / link, lay.home / target)
    cfg = lay.cfg()
    assert lay.in_project(file, cfg) == OK
    assert _changed(file, lay.project, cfg) == OK
    assert policy.check_source_file(file, cfg, explicit=False) == OK
    assert policy.check_source_file(lay.project, cfg, explicit=True, item_root=lay.project) == OK


def test_a_store_of_hermes_that_leads_above_the_hermes_home_holds_no_project(lay):
    """★ The Hermes home lies on another disk, and ``pairing`` leads to that disk."""
    disk = lay.home.parent / "disk"
    root = disk / "hermes"
    file = _write(disk / "proj" / "a.txt")
    _link(root / "pairing", disk)
    cfg = lay.cfg(hermes_home=root, hermes_root=root, plugin_dir=root / "plugin-data")
    assert policy.check_source_file(file, cfg, explicit=False, item_root=file.parent) == OK
    assert policy.check_source_file(file.parent, cfg, explicit=True, item_root=file.parent) == OK


HOMEWARD = ("", "..", "the chain")
TO_A_HOME = [
    (link, to, "secret")
    for link in (".config/gh", ".kube", ".aws", ".gnupg", ".docker", ".azure", ".codex", ".mozilla")
    for to in HOMEWARD
] + [
    (link, to, "hermes")
    for link in (".hermes/pairing", ".hermes/.codex", ".hermes/tool/keys", PROFILE_HOME)
    for to in (*HOMEWARD, ".hermes", ".hermes/profiles/work")
]


def _homeward(lay: Lay, link: str, target: str) -> None:
    if target == "the chain":
        _link(lay.home / "l1", lay.home)
        target = "l1"
    _link(lay.home / link, lay.home / target)


@pytest.mark.parametrize(("link", "target", "reason"), TO_A_HOME)
def test_a_store_that_is_a_link_to_a_home_or_above_it_keeps_its_files(link, target, reason, lay):
    """★ They lie at the top of that home and below it, and their names say nothing. They are not opened, a second name
    of one stays, too, and what a link leads to there; ``--include-secret`` releases one of the home. The home is no
    place for that: a project there, new and changed files in it, and what lies there when it is asked for are allowed
    (``test_a_link_to_a_home_or_above_it_or_to_nothing_holds_no_project``)."""
    top = lay.home if not target.startswith(".hermes") else lay.home / target
    names = ("hosts.yml", "config", "sso/cache/t.json", "sessions/a/b.jsonl", "secring.gpg")
    files = [*(_write(top / name) for name in names), _write(lay.project / "a.txt")]
    other = _write(lay.home.parent / "disk" / "msal.json")
    _link(top / "msal_token_cache.json", other)
    _homeward(lay, link, target)
    verdict = Verdict(False, reason)
    second = [_second_name(f, lay.project / f"{n}.bin") for n, f in enumerate((files[0], files[2], other))]
    single = files[1::2]
    lifted = [str(p) for p in (*files, *second)]
    dirs = (".codex", "tool/keys")
    wide = dataclasses.replace(lay.cfg(credential_dirs=dirs), export_roots=(lay.home, other.parent))
    for cfg, held in ((wide, True), (dataclasses.replace(wide, include_secret=frozenset(lifted)), reason == "hermes")):
        cache = SourceCheckCache()
        if top == lay.home:  # nothing is taken out of a Hermes home anyway
            assert [_opened(p, cfg, cache) for p in files] == [reason if held else None] * len(files)
        else:
            assert _opened(files[-1], cfg, cache) is None
        assert [lay.in_project(p, cfg, cache) for p in second] == [verdict if held else OK] * len(second)
        assert [_changed(p, lay.project, cfg) for p in second] == [verdict if held else OK] * len(second)
        if top == lay.home:
            assert [_changed(p, lay.home, cfg) for p in single] == [OK] * len(single)
            assert {policy.check_source_file(p, cfg, explicit=False, item_root=lay.home) for p in single} == {OK}
    assert _opened(other, wide) == reason
    away = _write(other.parent / "beside.txt")
    assert _opened(away, wide) == (None if target != ".." else reason)


@pytest.mark.parametrize(
    ("link", "reason"),
    [(".aws", "secret"), (".codex", "secret"), (".hermes/pairing", "hermes"), (PROFILE_HOME, "hermes")],
)
def test_a_store_that_is_a_link_to_the_root_keeps_what_the_plugin_opens(link, reason, lay):
    """★ It could be one of the many the walk did not come to, with a second name, too. One with a single name in a git
    project is not asked."""
    one, two = _write(lay.home / "notes" / "b.txt"), _second_name(_write(lay.home / "d.txt"), lay.project / "d.txt")
    _link(lay.home / link, "/")
    cfg, cache = lay.cfg(credential_dirs=(".codex",)), SourceCheckCache()
    assert lay.in_project(two, cfg, cache) == Verdict(False, reason)
    assert [_opened(p, cfg, cache) for p in (one, two)] == [reason] * 2
    assert lay.in_project(_write(lay.project / "a.txt"), cfg, cache) == OK


@pytest.mark.parametrize(
    ("link", "target"),
    [(".ssh/x", to) for to in ("", "..", "/")]
    + [(link, to) for link in (".hermes/pairing", PROFILE_HOME) for to in (".hermes", ".hermes/profiles/work")],
)
def test_a_link_to_a_home_in_a_store_or_to_a_hermes_home_holds_no_ordinary_file(link, target, lay):
    """★ When a file is opened, in a project and beside it, and under a second name. What is a credential for itself
    stays: a file in ``~/.ssh`` and one in a store of Hermes, by a second name, and what ``~/.netrc`` leads to."""
    ordinary = [_write(lay.project / "a.txt"), _write(lay.home / "notes" / "b.txt"), _write(lay.home / "c.txt")]
    ordinary.append(_second_name(_write(lay.home / "d.txt"), lay.project / "d.txt"))
    key, of_hermes = _write(lay.home / ".ssh" / "st.db"), _write(lay.root / "vault" / "st.db")
    held = {
        _second_name(key, lay.project / "k.txt"): "secret",
        _second_name(of_hermes, lay.project / "h.txt"): "hermes",
    }
    held[_write(lay.project / "net.txt")] = "secret"
    _link(lay.home / ".netrc", lay.project / "net.txt")
    _link(lay.home / link, lay.home / target)
    cfg = lay.cfg(credential_dirs=(".codex",))
    cache = SourceCheckCache()
    assert [_opened(p, cfg, cache) for p in ordinary] == [None] * 4
    assert [lay.in_project(p, cfg, cache) for p in ordinary[::3]] == [OK, OK]
    assert {p: _opened(p, cfg, cache) for p in held} == held
    assert {p: lay.in_project(p, cfg, cache).reason for p in held} == held


def test_a_key_of_the_home_is_of_hermes_where_its_store_leads_there(lay):
    """★ ``home`` of a profile is a link to the home: a second name of ``~/.ssh/k`` is Hermes' then, never released,
    also when ``~/.kube`` leads there, too."""
    alias = _second_name(_write(lay.home / ".ssh" / "k"), lay.project / "a.txt")
    assert lay.in_project(alias, lay.cfg()) == SECRET
    for link in (PROFILE_HOME, ".kube"):
        _link(lay.home / link, lay.home)
        for include in ([], [str(alias)]):
            assert lay.in_project(alias, lay.cfg(include_secret=include)) == HERMES


def test_a_secret_in_a_home_a_store_of_hermes_leads_to_is_of_hermes(lay):
    """★ Where a link in ``~/.ssh`` leads, and ``~/.netrc``: the reason is Hermes' at once, not only when the user has
    released the file."""
    folder, file = _write(lay.home / "dots" / "ssh" / "st.db"), _write(lay.project / "net.db")
    _link(lay.home / ".ssh" / "config.d", folder.parent)
    _link(lay.home / ".netrc", file)
    assert [lay.in_project(file, lay.cfg()), policy.check_source_file(folder, lay.cfg(), explicit=False)] == [
        SECRET
    ] * 2
    _link(lay.home / PROFILE_HOME, lay.home)
    for include in ([], [str(folder), str(file)]):
        cfg = lay.cfg(include_secret=include)
        assert lay.in_project(file, cfg) == HERMES
        assert policy.check_source_file(folder, cfg, explicit=False) == HERMES
        assert [_opened(p, cfg) for p in (folder, file)] == ["hermes"] * 2


@pytest.mark.parametrize(("link", "reason"), [(".kube", "secret"), (PROFILE_HOME, "hermes")])
@pytest.mark.parametrize(
    "credential", ["a link leads to a large folder", "a folder that cannot be listed", "a link in a store of Hermes"]
)
def test_a_home_behind_a_link_counts_in_the_bound_of_the_places(credential, link, reason, lay, monkeypatch):
    """★ The home and the stores hold more together than a walk reads. A second name, in a project outside the home, of
    a file no walk comes to is held: it could be a credential, and here it is one."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 1000)
    disk = lay.home.parent / "disk"
    for n in range(600):
        _write(disk / "gnupg" / f"{n}.txt")
        _write(lay.home / "notes" / f"{n}.txt")
    _link(lay.home / ".gnupg", disk / "gnupg")
    _link(lay.home / link, lay.home)
    if credential == "a link leads to a large folder":
        for n in range(1100):
            _write(disk / "ssh" / f"{n}.txt")
        file = _write(disk / "ssh" / "work" / "k")
        _link(lay.home / ".ssh" / "config.d", disk / "ssh")
    elif credential == "a link in a store of Hermes":
        file = _write(disk / "tokens" / "k")
        _link(lay.profile / "mcp-tokens" / "x", disk / "tokens")
    else:
        file = _write(lay.home / ".aws" / "k")
    project = disk / "proj"
    project.mkdir()
    alias = _second_name(file, project / "a.txt")
    if credential == "a folder that cannot be listed":
        file.parent.chmod(0o311)
    try:
        verdict = policy.check_source_file(alias, lay.cfg(), explicit=False, item_root=project)
    finally:
        file.parent.chmod(0o755)
    assert verdict == Verdict(False, reason)


def test_a_large_home_behind_a_link_takes_nothing_from_the_rest(lay, monkeypatch):
    """★ ``~/.kube`` leads to a home with more entries than a walk asks. What a link deep in another store leads to is
    known all the same. A file with two names could be one of those it did not come to, and stays, and so does what the
    plugin opens. ``~/.codex``, that only Hermes lists, leads to a home, too."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 500)
    for n in range(300):
        for m in range(5):
            _write(lay.home.parent / f"n{n}" / f"{m}.txt")
    deep = _file(".gnupg/a/b/c")(lay, lay.project)
    two = _second_name(_write(lay.project / "a.txt"), lay.project / "b.txt")
    single = _write(lay.home / "zz" / "t.json")
    cfg = lay.cfg(credential_dirs=(".codex",))
    assert [lay.in_project(p, cfg) for p in (deep, two)] == [SECRET, OK]
    assert _opened(single, cfg) is None
    _link(lay.home / ".kube", lay.home.parent)
    assert [lay.in_project(p, cfg) for p in (deep, two)] == [SECRET, SECRET]
    assert _opened(single, cfg) == "secret"
    (lay.home / ".kube").unlink()
    _link(lay.home / ".codex", lay.home.parent)
    assert [lay.in_project(p, cfg) for p in (deep, two)] == [SECRET, SECRET]
    assert _opened(single, cfg) == "secret"


@pytest.mark.parametrize("link", [".kube", ".codex"])
def test_large_stores_take_nothing_from_a_home_behind_a_link(link, lay, monkeypatch):
    """★ ``~/.aws`` and a folder ``~/.ssh/x`` leads to hold more entries than a walk asks: a file of the home stays
    still."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 300)
    for n in range(400):
        _write(lay.home / ".aws" / f"{n}.txt")
        _write(lay.home.parent / "disk" / f"{n}.txt")
    _link(lay.home / ".ssh" / "x", lay.home.parent / "disk")
    _link(lay.home / link, lay.home)
    file = _write(lay.home / "hosts.yml")
    assert _opened(file, lay.cfg(credential_dirs=(".codex",))) == "secret"


def _tracked(file: Path, where: Path, cfg: PolicyConfig, cache: SourceCheckCache) -> str | None:
    return policy.check_source_file(
        file, cfg, explicit=True, item_root=where, cache=cache, follow_link=False, proven_only=True
    ).reason


@pytest.mark.parametrize("full", ["the home", "the stores", "what a link leads to"])
@pytest.mark.parametrize(("link", "reason"), [(".kube", "secret"), (".codex", "secret"), (PROFILE_HOME, "hermes")])
def test_the_bound_lets_nothing_go_while_a_store_is_a_link_to_the_home(link, reason, full, lay, monkeypatch):
    """★ Whichever part of the credential places uses the bound up, and whatever a file is to them: it stays, and the
    way it would leave by names it. A git project beside the home keeps its ordinary files."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 400)
    disk = lay.home.parent / "disk"
    crowd = {"the home": lay.home / "voll", "the stores": disk / "gnupg" / "many", "what a link leads to": disk / "ssh"}
    for n in range(600):
        _write(crowd[full] / f"{n}.txt")
    _write(disk / "gnupg" / "one.txt")
    _write(disk / "ssh" / "one.txt")
    _link(lay.home / ".gnupg", disk / "gnupg")
    _link(lay.home / ".ssh" / "config.d", disk / "ssh")
    project = disk / "proj"
    by_file, in_folder = _write(project / "l.db"), _write(project / "sub" / "u.db")
    _link(lay.home / ".aws" / "a" / "b" / "c" / "l", by_file)
    _link(lay.home / ".aws" / "a" / "b" / "c" / "d", in_folder.parent)
    behind = disk / "src" / "p"
    behind.mkdir(parents=True)
    _link(lay.home / ".aws" / "a" / "b" / "c" / "work", behind.parent)
    key = _write(lay.home / ".aws" / "a" / "b" / "c" / "k")
    new, changed = _second_name(key, project / "n.db"), _second_name(key, project / "t.db")
    of_home = _second_name(_write(lay.home / "x" / "y" / "z.json"), project / "h.db")
    ordinary = _write(project / "a.txt")
    opened = [_write(lay.home / name) for name in ("sso/cache/t.json", "config", "sessions/a")]
    session = _write(lay.profile / "cache" / "spillover" / "one.txt")
    _link(lay.home / link, lay.home)
    cfg, cache = lay.cfg(credential_dirs=(".codex",)), SourceCheckCache()

    def in_git(file: Path) -> str | None:
        return policy.check_source_file(file, cfg, explicit=False, item_root=project, cache=cache).reason

    held = {p: in_git(p) for p in (by_file, in_folder, new, of_home)}
    assert None not in held.values(), held
    assert None not in {_tracked(p, project, cfg, cache) for p in (by_file, new, changed, of_home)}
    assert policy.check_source_file(behind, cfg, explicit=True, item_root=behind, cache=cache).allowed is False
    assert (in_git(ordinary), policy.check_source_file(project, cfg, explicit=True, item_root=project).reason) == (
        None,
        None,
    )
    for file in opened:
        assert _opened(file, cfg, cache) == reason
        assert policy.check_extra(file, cfg, explicit=False, redact=str, cache=cache).reason == reason
        assert policy.check_source_file(file, cfg, explicit=False, item_root=file.parent, cache=cache, opened=True) == (
            Verdict(False, reason)
        )
    assert policy.check_session_file(session, "spillover", cfg, cache=cache) == Verdict(False, reason)


def test_what_a_store_of_hermes_leads_to_is_of_hermes_past_the_bound(lay, monkeypatch):
    """★ ``pairing`` of the Hermes home is a link to the home, which is large: a file that a link in ``~/.ssh`` leads to
    is a secret of the home, and one of Hermes, so ``--include-secret`` does not release it."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 200)
    for n in range(300):
        _write(lay.home / "voll" / f"{n}.txt")
    file = _write(lay.home / "x" / "y" / "z" / "t.db")
    _link(lay.home / ".ssh" / "x" / "l", file)
    assert _opened(file, lay.cfg(include_secret=[str(file)])) is None
    _link(lay.profile / "pairing", lay.home)
    cfg = lay.cfg(include_secret=[str(file)])
    assert policy.check_source_file(file, cfg, explicit=False, item_root=file.parent) == HERMES


@pytest.mark.parametrize("where", ["a browser profile", "deeper than eight levels", "a folder a link leads to"])
def test_a_link_is_seen_however_much_lies_before_it(where, lay, monkeypatch):
    """★ No bound ends the search for links in the credential folders: a file, a folder and a project they lead to stay.
    The files beside such a link are not asked for what they are."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 100)
    if where == "a browser profile":
        crowd = at = lay.home / ".mozilla" / "firefox" / "p"
    elif where == "deeper than eight levels":
        at = lay.home.joinpath(".gnupg", *"abcdefghijk")
        crowd = at.parent
    else:
        crowd = at = lay.home.parent / "disk"
        _link(lay.home / ".ssh" / "config.d", crowd)
    for n in range(300):
        _write(crowd / f"{n}.txt")
    file, below = _write(lay.project / "l.db"), _write(lay.project / "sub" / "u.db")
    _link(at / "zz" / "file", file)
    _link(at / "zz" / "folder", below.parent)
    behind = lay.home / "src" / "p"
    behind.mkdir(parents=True)
    _link(at / "zz" / "work", behind.parent)
    cfg, cache = lay.cfg(), SourceCheckCache()
    assert [lay.in_project(p, cfg, cache) for p in (file, below)] == [SECRET] * 2
    assert policy.check_source_file(behind, cfg, explicit=True, item_root=behind, cache=cache) == SECRET
    assert lay.in_project(_write(lay.project / "a.txt"), cfg, cache) == OK


def test_a_long_look_at_the_credential_places_says_that_it_goes_on(lay, monkeypatch):
    """★ Nothing in the first second, then the number of folders read so far, once a second, until it ends. Nobody who
    does not ask is told. A cancel ends it."""
    for n in range(20):
        _write(lay.home / ".ssh" / f"d{n}" / "k")
    clock = iter(range(0, 1000))
    told: list[int] = []
    file = _write(lay.project / "a.txt")
    monkeypatch.setattr(policy.time, "monotonic", lambda: next(clock) / 4)
    with policy.telling(told.append):
        assert lay.in_project(file, lay.cfg()) == OK
    assert told == list(range(4, told[-1] + 1, 4)), "a quarter of a second passes for each folder"
    assert told[-1] >= 20
    with pytest.raises(ZeroDivisionError), policy.telling(lambda n: n / 0):
        lay.in_project(file, lay.cfg())
    told.clear()
    assert lay.in_project(file, lay.cfg()) == OK
    assert told == []


def test_links_that_lead_round_end(lay, monkeypatch):
    """★ Two folders outside that lead to each other, to folders in themselves and to a store, more of them than the
    bound: each is read once past it, and what a link beside them leads to is known."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 50)
    a, b = lay.home.parent / "disk" / "a", lay.home.parent / "disk" / "b"
    for n in range(100):
        _write(a / f"d{n}" / "k")
        _link(a / f"l{n}", a / f"d{n}")
    file = _write(lay.project / "l.db")
    _link(a / "zz", b)
    _link(b / "back", a)
    _link(b / "self", b)
    _link(b / "store", lay.home / ".ssh")
    _link(b / "x" / "l", file)
    _link(lay.home / ".ssh" / "x", a)
    read: list[Path] = []
    listed = policy._IdentityWalk._list
    monkeypatch.setattr(policy._IdentityWalk, "_list", lambda w, job, q: read.append(job.path) or listed(w, job, q))
    assert lay.in_project(file, lay.cfg()) == SECRET
    assert len(read) < 400, len(read)


def test_a_link_far_down_is_seen_and_one_that_leads_up_ends(lay):
    """★ Two hundred folders deep, beside links to folders above it: the walk ends, and what lies there is known."""
    at = lay.home / ".gnupg"
    for _ in range(200):
        at = at / "d"
        _link(at / "up", at.parent)
    file = _write(lay.project / "l.db")
    _link(at / "l", file)
    cfg, cache = lay.cfg(), SourceCheckCache()
    assert lay.in_project(file, cfg, cache) == SECRET
    assert lay.in_project(_write(lay.project / "a.txt"), cfg, cache) == OK


def test_a_junction_that_leads_up_ends(lay, monkeypatch):
    """★ A listing of Windows calls a junction a folder and no link. (A stand-in: this has not run on Windows.)"""
    real = os.scandir

    class Entry:
        def __init__(self, entry: os.DirEntry) -> None:
            self.name, self.path, self.stat, self._entry = entry.name, entry.path, entry.stat, entry

        def is_junction(self) -> bool:
            return self._entry.is_symlink()

        def is_symlink(self) -> bool:
            return False

        def is_dir(self, *, follow_symlinks: bool = True) -> bool:
            return self._entry.is_dir(follow_symlinks=follow_symlinks or self.is_junction())

    class Listing:
        def __init__(self, path) -> None:
            self._it = real(path)

        def __enter__(self):
            return map(Entry, self._it)

        def __exit__(self, *exc) -> None:
            self._it.close()

    folder = _write(lay.home.parent / "disk" / "st.db").parent
    for at in (".ssh", ".hermes/pairing"):
        _write(lay.home / at / "a" / "k")
        _link(lay.home / at / "a" / "up", lay.home / at)
    _link(lay.home / ".ssh" / "a" / "b" / "to", folder)
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 300)
    monkeypatch.setattr(policy.os, "scandir", Listing)
    walk = policy._credential_identities(lay.cfg(), os.path.realpath)
    assert walk.led[tuple(folder.parts)] == "secret"
    assert walk.unknown == "hermes", "what lies more than eight levels down is not compared"


@pytest.mark.parametrize("change", ["a folder goes", "a folder becomes a link", "a link comes"])
def test_the_places_may_change_while_they_are_read(change, lay, monkeypatch):
    """★ The walk goes on past what is gone. A link that comes after its folder was read is known to the next look, and
    to the one when the file is opened."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 50)
    store, file = lay.home / ".ssh", _write(lay.project / "l.db")
    for n in range(80):
        _write(store / "a" / f"{n}.txt")
    _write(store / "a" / "deep" / "k")
    _link(store / "z" / "l", file)
    listed, done = policy._IdentityWalk._list, []

    def change_it(walk, job, queue):
        listed(walk, job, queue)
        if job.path == store / "a" and not done:
            done.append(1)
            if change == "a link comes":
                _link(store / "a" / "new", lay.project / "b.db")
                return
            (store / "a" / "deep" / "k").unlink()
            (store / "a" / "deep").rmdir()
            if change == "a folder becomes a link":
                _link(store / "a" / "deep", lay.home)

    monkeypatch.setattr(policy._IdentityWalk, "_list", change_it)
    late, cfg, cache = _write(lay.project / "b.db"), lay.cfg(), SourceCheckCache()
    assert lay.in_project(file, cfg, cache) == SECRET
    assert done and lay.in_project(late, cfg, cache) == OK
    if change == "a link comes":
        assert (lay.in_project(late, cfg), _opened(late, cfg)) == (SECRET, "secret")


def test_the_reason_of_hermes_wins_over_a_doubt(lay, monkeypatch):
    """★ ``~/.kube`` leads to the home, which was not read to its end, so every file here is in doubt. One that lies
    where a store of Hermes leads is Hermes' at once, though the walk did not ask it either: when git tracks it, with a
    second name, and as a session file."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 200)
    kept, session = lay.home.parent / "disk" / "kept", _write(lay.profile / "cache" / "spillover" / "one.txt")
    for n in range(300):
        _write(kept / "many" / f"{n}.txt")
    file = _write(kept / "x" / "y" / "l.db")
    _second_name(file, file.parent / "again.db")
    _link(lay.profile / "pairing", kept)
    _link(lay.profile / "vault", lay.profile / "cache")
    _link(lay.home / ".kube", lay.home)
    cfg, cache = lay.cfg(), SourceCheckCache()
    walk = cache._bind(cfg)._identities()
    assert walk.opened == "secret"
    assert not {(os.stat(p).st_dev, os.stat(p).st_ino) for p in (file, session)} & walk.found.keys()
    assert _tracked(file, kept, cfg, cache) == "hermes"
    assert policy.check_source_file(file, cfg, explicit=False, item_root=kept, cache=cache, opened=True) == HERMES
    assert policy.check_session_file(session, "spillover", cfg, cache=cache) == HERMES


def test_what_is_found_past_the_bound_takes_nothing_from_the_folders_hermes_lists(lay, monkeypatch):
    """★ ``~/.gnupg`` uses the bound up, and a link in a browser profile, past it, leads to a large folder. The folders
    that only Hermes lists are asked before that one: a changed file git tracks that is a second name of a file there
    is known, and stays."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 300)
    for n in range(400):
        _write(lay.home / ".gnupg" / "many" / f"{n}.txt")
        _write(lay.home.parent / "disk" / "large" / f"{n}.txt")
    _link(lay.home / ".mozilla" / "p" / "l", lay.home.parent / "disk" / "large")
    alias = _second_name(_write(lay.home / ".codex" / "k"), lay.project / "t.db")
    cfg = lay.cfg(credential_dirs=(".codex",))
    assert _tracked(alias, lay.project, cfg, SourceCheckCache()) == "secret"


def test_the_places_the_bound_did_not_come_to_say_whose_they_are(lay, monkeypatch):
    """★ The top of the home alone uses the bound up. A folder of Hermes still waits to be read, an empty one: a file
    with a second name could have been Hermes' until then, and nothing releases it."""
    (lay.profile / "pairing").mkdir(parents=True)
    alias = _second_name(_write(lay.home.parent / "o.txt"), lay.project / "a.txt")
    assert lay.in_project(alias, lay.cfg()) == OK
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 2 * len(policy.HERMES_CREDENTIAL_PATHS) + 40)
    for n in range(200):
        _write(lay.home / f"{n}.txt")
    assert lay.in_project(alias, lay.cfg(include_secret=[str(alias)])) == HERMES


@pytest.mark.parametrize("spec", [".netrc", ".config/gh/hosts.yml", ".ssh/config.d/k"])
def test_a_secret_is_released_by_the_name_of_its_link(spec, lay):
    """★ ``--include-secret ~/.netrc`` means the file ``~/.netrc`` leads to, and nothing beside it. For one of Hermes'
    links it releases nothing, and a link that leads elsewhere by then releases nothing either."""
    file, beside = _write(lay.project / "kept" / "k"), _write(lay.project / "kept" / "b")
    if spec.endswith("/k"):
        _link(lay.home / ".ssh" / "config.d", file.parent)
    else:
        _link(lay.home / spec, file)
        _link(lay.home / ".ssh" / "b", beside)
    assert lay.in_project(file, lay.cfg()) == SECRET
    cfg = lay.cfg(include_secret=[f"~/{spec}"])
    assert [lay.in_project(p, cfg) for p in (file, beside)] == [OK, SECRET]
    assert _opened(file, cfg) is None
    _link(lay.profile / "honcho.json", file)
    assert lay.in_project(file, lay.cfg(include_secret=[f"~/{spec}"])) == HERMES


@pytest.mark.parametrize(("link", "reason"), [(".kube", "secret"), (PROFILE_HOME, "hermes")])
def test_a_session_file_in_a_home_a_store_leads_to_is_not_opened(link, reason, lay):
    """★ The Hermes home lies in it, and Hermes' folder of session files in that."""
    file = _write(lay.profile / "cache" / "spillover" / "one.txt")

    def opened(cfg: PolicyConfig) -> str | None:
        try:
            os.close(policy.open_source_file(file, cfg, explicit=True, session_file_kind="spillover"))
        except PolicyDenied as exc:
            return exc.details["reason"]
        return None

    assert opened(lay.cfg()) is None
    _link(lay.home / link, lay.home)
    assert opened(lay.cfg()) == reason
    assert opened(lay.cfg(include_secret=[str(file)])) == (None if reason == "secret" else reason)


def test_a_store_that_leads_above_the_hermes_home_alone_counts(lay):
    """★ ``~/.aws`` leads to the disk the Hermes home lies on: what is there stays, under a second name, too."""
    disk = lay.home.parent / "disk"
    root = disk / "hermes"
    file = _write(disk / "aws.db")
    root.mkdir()
    _link(lay.home / ".aws", disk)
    cfg = lay.cfg(hermes_home=root, hermes_root=root, plugin_dir=root / "plugin-data")
    assert policy.check_source_file(file, cfg, explicit=False, item_root=disk) == SECRET
    assert lay.in_project(_second_name(file, lay.project / "a.txt"), cfg) == SECRET


def test_the_reason_of_hermes_wins(lay):
    """★ In both orders, for a file and for a folder: what Hermes keeps there is never released."""
    file = _write(lay.project / "kept" / "st.db")
    _link(lay.home / ".netrc", file)
    _link(lay.home / ".ssh" / "x", file.parent)
    assert lay.in_project(file, lay.cfg()) == SECRET
    _link(lay.profile / "honcho.json", file)
    assert lay.in_project(file, lay.cfg()) == HERMES
    (lay.profile / "honcho.json").unlink()
    _link(lay.profile / "pairing", file.parent)
    assert lay.in_project(file, lay.cfg()) == HERMES
    assert lay.in_project(file, lay.cfg(include_secret=[str(file)])) == HERMES
    below = file.parent / "below"
    below.mkdir()
    _link(lay.home / ".ssh" / "y", below)
    for folder in (file.parent, below):
        assert policy.check_source_file(folder, lay.cfg(), explicit=True, item_root=folder) == HERMES


def test_a_folder_two_stores_lead_to_is_read_for_both(lay):
    """★ ``pairing`` of the Hermes home and ``~/.ssh/x`` lead to it: what a link in there leads to is a secret still."""
    folder, file = lay.home / "disk" / "kept", _write(lay.project / "a.txt")
    folder.mkdir(parents=True)
    _link(lay.profile / "pairing", folder)
    _link(lay.home / ".ssh" / "x", folder)
    _link(folder / "sub", file.parent)
    assert lay.in_project(file, lay.cfg()) == SECRET


def test_a_credential_found_by_its_identity_stays_in_a_project(lay):
    """★ With one name and no link that leads to it, as a mount shows it: here it was renamed after the walk. One of
    Hermes is Hermes' also where a link of the home leads."""
    of_home, of_hermes = _write(lay.home / ".aws" / "st.db"), _write(lay.profile / "vault" / "st.db")
    kept = _write(lay.project / "kept.db")
    _link(lay.home / ".netrc", kept)
    cfg, cache = lay.cfg(), SourceCheckCache()
    assert lay.in_project(kept, cfg, cache) == SECRET
    os.rename(of_home, lay.project / "b.txt")
    os.rename(of_hermes, kept)
    assert [os.stat(p).st_nlink for p in (lay.project / "b.txt", kept)] == [1, 1]
    assert [lay.in_project(p, cfg, cache) for p in (lay.project / "b.txt", kept)] == [SECRET, HERMES]


@pytest.mark.parametrize(
    ("links", "verdict"),
    [
        ((".netrc",), SECRET),
        ((".netrc", "l1", "l2"), SECRET),
        ((".config/gh/hosts.yml", "l1"), SECRET),
        ((".hermes/honcho.json",), HERMES),
        ((".hermes/pairing/one.json", "l1"), HERMES),
    ],
)
def test_a_file_saved_anew_where_a_link_leads_stays_as_well(links, verdict, lay):
    """★ An editor writes another file in its place while a scan runs: the place says it, not the inode."""
    file, cfg, cache = _write(lay.project / "kept.db"), lay.cfg(), SourceCheckCache()
    for link, target in zip(links, (*(lay.home / name for name in links[1:]), file), strict=True):
        _link(lay.home / link, target)
    assert lay.in_project(file, cfg, cache) == verdict
    _write(lay.project / "new.db").replace(file)
    assert lay.in_project(file, cfg, cache) == verdict


def test_the_case_of_the_file_system_counts(lay):
    file, shouted = _write(lay.project / "kept.db"), _write(lay.project / "KEPT.DB")
    _link(lay.home / ".netrc", file)
    assert lay.in_project(shouted, lay.cfg()) == OK
    assert lay.in_project(shouted, lay.cfg(case_insensitive=True)) == SECRET


def test_a_scan_looks_at_the_credential_places_once(lay, monkeypatch):
    """★ Not once for each file."""
    walks = []
    real = policy._credential_identities
    monkeypatch.setattr(policy, "_credential_identities", lambda *a: walks.append(1) or real(*a))
    _link(lay.home / ".netrc", _write(lay.project / "kept.db"))
    cfg, cache = lay.cfg(), SourceCheckCache()
    files = [_write(lay.project / f"d{n % 7}" / f"{n}.txt") for n in range(60)]
    assert {lay.in_project(f, cfg, cache) for f in files} == {OK}
    assert lay.in_project(lay.project / "kept.db", cfg, cache) == SECRET
    assert len(walks) == 1


def test_a_large_folder_behind_a_link_in_config_takes_nothing_from_the_rest(lay, monkeypatch):
    """★ ``~/.config/big`` leads to a folder with more entries than a walk reads: it is read last."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 200)
    for n in range(400):
        _write(lay.home / "big" / f"{n}.txt", str(n))
    _link(lay.home / ".config" / "big", lay.home / "big")
    listed = _write(lay.home / ".codex" / "a" / "b" / "c" / "st.db")
    ordinary = _second_name(_write(lay.project / "a.txt"), lay.project / "b.txt")
    second = _second_name(listed, lay.project / "c.txt")
    cfg = lay.cfg(credential_dirs=(".codex",))
    assert [lay.in_project(p, cfg) for p in (ordinary, second)] == [OK, SECRET]
    # and the other way round: a large folder in a store leaves the names in a folder ~/.config leads to a bound
    _link(lay.home / ".ssh" / "big", lay.home / "big")
    (lay.home / ".config" / "big").unlink()
    assert lay.in_project(_on_the_way(lay, lay.project), cfg) == SECRET


# --------------------------------------------------------------------------------------------------------
# Folders that links in a store lead to, when a file there is opened
# --------------------------------------------------------------------------------------------------------


@pytest.fixture
def led(lay) -> Path:
    """``~/.ssh/config.d`` leads to this folder."""
    folder = lay.home / "disk" / "ssh"
    folder.mkdir(parents=True)
    _link(lay.home / ".ssh" / "config.d", folder)
    return folder


def test_a_file_deep_in_such_a_folder_is_not_opened(lay, led, monkeypatch):
    """★ Below any number of folders, and when the walk had no entry left for it."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 200)
    deep = _write(led / "a" / "b" / "c" / "st.db")
    for n in range(250):
        _write(led / f"{n}.txt")
    assert _opened(deep, lay.cfg()) == "secret"


def test_the_place_a_path_leads_to_counts_not_its_name(lay, led):
    """★ The conversation names the file through another link to the folder above it. The second file comes after the
    walk, which knows nothing of it but the place."""
    _link(lay.home / "other", led.parent)
    cfg, cache = lay.cfg(), SourceCheckCache()
    for name in ("one.db", "two.db"):
        _write(led / name)
        named = lay.home / "other" / "ssh" / name
        assert _opened(named, cfg, cache) == "secret"
        assert policy.check_source_file(named, cfg, explicit=False, cache=cache) == SECRET


def test_the_whole_of_such_a_folder_is_read(lay, led):
    """★ A second name, in a project, of a file three folders below it."""
    alias = _second_name(_write(led / "a" / "b" / "st.db"), lay.project / "a.txt")
    assert lay.in_project(alias, lay.cfg()) == SECRET


@pytest.mark.parametrize(("place", "reason"), [(".ssh/spill", "secret"), (".hermes/pairing", "hermes")])
def test_a_session_file_in_such_a_folder_is_not_opened(place, reason, lay):
    """★ Hermes' own folder of session files was moved to where a link in a store leads. The second file comes after the
    walk, which knows nothing of it but the place."""
    moved = lay.home / "disk" / "spillover"
    _write(moved / "one.txt")
    area = lay.profile / "cache" / "spillover"
    _link(area, moved)

    def opened(name: str, cfg: PolicyConfig, cache: SourceCheckCache) -> str | None:
        try:
            fd = policy.open_source_file(area / name, cfg, explicit=True, session_file_kind="spillover", cache=cache)
        except PolicyDenied as exc:
            return exc.details["reason"]
        os.close(fd)
        return None

    assert opened("one.txt", lay.cfg(), SourceCheckCache()) is None
    _link(lay.home / place, moved)
    cfg, cache = lay.cfg(), SourceCheckCache()
    assert opened("one.txt", cfg, cache) == reason
    _write(moved / "two.txt")
    assert opened("two.txt", cfg, cache) == reason
    lifted = lay.cfg(include_secret=[str(moved / "one.txt")])
    assert opened("one.txt", lifted, SourceCheckCache()) == (None if reason == "secret" else reason)


def test_a_home_that_is_a_store_of_hermes_itself_is_read(lay):
    """★ ``$HOME`` is ``home`` of the Hermes home, and no link leads there: a second name of a file in it is Hermes'."""
    home = lay.profile / "home"
    link = _second_name(_write(home / "notes" / "a.txt"), lay.project / "a.txt")
    assert lay.in_project(link, lay.cfg(home=home)) == HERMES


# --------------------------------------------------------------------------------------------------------
# Stores of a Hermes home, however many files they hold
# --------------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("store", ["Some Tool/keys", "SOME TOOL/KEYS", "pairing"])
@pytest.mark.parametrize("home", ["the active home", "the root", "another profile"])
def test_a_session_folder_that_a_link_leads_into_a_store_of_hermes(home, store, lay, monkeypatch):
    """★ The folder on the running Hermes' list counts in a Hermes home like the plugin's own ones: before it is asked
    whether the file is one of a session, and for a file the bounded walk did not come to. Nothing releases it."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 200)
    base = {"the active home": lay.profile, "the root": lay.root, "another profile": lay.root / "profiles" / "b"}[home]
    away = base / store / "cache" / "spillover"
    for n in range(300):
        _write(away / f"{n:03}.txt")
    area = lay.profile / "cache" / "spillover"
    _link(area, away)
    released = [str(p) for n in range(300) for p in (away / f"{n:03}.txt", area / f"{n:03}.txt")]
    for cfg in (
        lay.cfg(credential_dirs=("Some Tool/keys",)),
        lay.cfg(credential_dirs=("Some Tool/keys",), include_secret=released),
    ):
        cache = SourceCheckCache()
        judged = set()
        for n in range(300):
            named = area / f"{n:03}.txt"
            judged.add(policy.check_session_file(named, "spillover", cfg, cache=cache))
            with pytest.raises(PolicyDenied) as refused:
                policy.open_source_file(named, cfg, explicit=True, session_file_kind="spillover", cache=cache)
            judged.add(Verdict(False, refused.value.details["reason"]))
        assert judged == {HERMES}
    assert policy.is_hermes_protected(area / "000.txt", lay.cfg(credential_dirs=("Some Tool/keys",)))
    dest = away / "new.txt"
    cfg = lay.cfg(credential_dirs=("Some Tool/keys",))
    assert not policy.check_target_dest(
        dest, cfg, recorded=True, local_choice=True, hermes_file_kind="spillover"
    ).allowed


@pytest.mark.parametrize("store", ["Some Tool/keys", "pairing"])
def test_a_store_of_a_profile_that_is_a_link_stays_whatever_it_holds(store, lay, monkeypatch):
    """★ ``profiles/b`` leads to another disk, where the store does not lie in the Hermes home by its path."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 300)
    away = lay.home.parent / "disk" / "b"
    files = [_write(away / store / f"{n:03}.txt") for n in range(400)]
    beside = _write(away / "notes" / "a.txt")
    _link(lay.root / "profiles" / "b", away)
    cfg, cache = lay.cfg(credential_dirs=("Some Tool/keys",)), SourceCheckCache()
    in_it = {policy.check_source_file(p, cfg, explicit=False, item_root=away, cache=cache) for p in files}
    assert in_it == {HERMES}
    assert policy.check_source_file(beside, cfg, explicit=False, item_root=away, cache=cache) == OK
