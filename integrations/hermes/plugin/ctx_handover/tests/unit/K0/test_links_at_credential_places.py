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
    ("link", "reason"), [(".aws", "secret"), (".hermes/pairing", "hermes"), (PROFILE_HOME, "hermes")]
)
def test_a_store_that_is_a_link_to_the_root_keeps_a_file_with_two_names(link, reason, lay):
    """★ It could be one of the many the walk did not come to. One with a single name in a project is not asked."""
    two = _second_name(_write(lay.home / "d.txt"), lay.project / "d.txt")
    _link(lay.home / link, "/")
    cfg, cache = lay.cfg(), SourceCheckCache()
    assert lay.in_project(two, cfg, cache) == Verdict(False, reason)
    assert _opened(two, cfg, cache) == reason
    assert lay.in_project(_write(lay.project / "a.txt"), cfg, cache) == OK


@pytest.mark.parametrize(
    ("link", "target"),
    [(".ssh/x", to) for to in ("", "..", "/")]
    + [(".codex", "/")]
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


def test_a_large_home_behind_a_link_takes_nothing_from_the_rest(lay, monkeypatch):
    """★ ``~/.kube`` leads to a home with more entries than a walk reads. What a link deep in another store leads to is
    known all the same. A file with two names could be one of those it did not come to, and stays. ``~/.codex``, that
    only Hermes lists, leads to a home, too, and has a bound of its own."""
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
    _link(lay.home / ".codex", lay.home)
    assert _opened(single, cfg) == "secret"


@pytest.mark.parametrize("link", [".kube", ".codex"])
def test_large_stores_take_nothing_from_a_home_behind_a_link(link, lay, monkeypatch):
    """★ ``~/.aws`` and a folder ``~/.ssh/x`` leads to hold more entries than a walk reads: the home is read still."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 300)
    for n in range(400):
        _write(lay.home / ".aws" / f"{n}.txt")
        _write(lay.home.parent / "disk" / f"{n}.txt")
    _link(lay.home / ".ssh" / "x", lay.home.parent / "disk")
    _link(lay.home / link, lay.home)
    file = _write(lay.home / "hosts.yml")
    assert _opened(file, lay.cfg(credential_dirs=(".codex",))) == "secret"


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
