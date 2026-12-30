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


def test_a_secret_beside_a_store_that_leads_to_the_home_still_stays(lay):
    """★ ``~/.aws`` leads to the home, ``~/.netrc`` into the project: the one says nothing, the other does."""
    file = _write(lay.project / "kept.db")
    _link(lay.home / ".aws", lay.home)
    _link(lay.home / ".netrc", file)
    assert lay.in_project(file, lay.cfg()) == SECRET
    _link(lay.profile / "home", lay.home)  # and what a store of Hermes shows as well is Hermes'
    assert lay.in_project(file, lay.cfg()) == HERMES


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
    """★ With one name and no link that leads to it, as a mount shows it: here the store was renamed after the walk."""
    file, cfg, cache = _write(lay.home / ".aws" / "st.db"), lay.cfg(), SourceCheckCache()
    assert lay.in_project(_write(lay.project / "a.txt"), cfg, cache) == OK
    os.rename(file, lay.project / "b.txt")
    assert os.stat(lay.project / "b.txt").st_nlink == 1
    assert lay.in_project(lay.project / "b.txt", cfg, cache) == SECRET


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
