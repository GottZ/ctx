"""K0: the credential folders of a home. The plugin's own lists are the least that is protected; what the running Hermes
lists comes on top (``hostcompat.credential_dirs`` → ``PolicyConfig.credential_dirs``), without a change of the plugin.

Real files in tmp; the policy is built the way ``jobs`` builds it, and in the tests that say so with the real Hermes
module behind it, whose list gets an entry nobody has heard of.
"""

from __future__ import annotations

import dataclasses
import os
import sys
from dataclasses import dataclass
from pathlib import Path
from types import ModuleType, SimpleNamespace

import pytest

from ctx_handover.engine import hostcompat, jobs, policy
from ctx_handover.engine.errors import PolicyDenied
from ctx_handover.engine.model import Options
from ctx_handover.engine.policy import PolicyConfig, SourceCheckCache, Verdict
from ctx_handover.tests.conftest import require_upstream

OK = Verdict(True, None)
SECRET = Verdict(False, "secret")
HERMES = Verdict(False, "hermes")
DENIED = Verdict(False, "target_denied")

ROAMING = ("AppData/Roaming/GitHub CLI", "AppData/Roaming/gcloud", "AppData/Roaming/gnupg")
INVENTED = "Some Tool/keys"


@dataclass
class Lay:
    home: Path
    root: Path
    profile: Path
    project: Path

    def cfg(self, **over) -> PolicyConfig:
        kwargs = {
            "home": self.home,
            "hermes_home": self.profile,
            "hermes_root": self.root,
            "plugin_dir": self.profile / "plugin-data" / "ctx_handover",
            "case_insensitive": False,
            "target_os": "linux",
            **over,
        }
        return PolicyConfig.from_options(Options(), **kwargs)

    def in_project(self, path: Path, cfg: PolicyConfig, cache: SourceCheckCache | None = None) -> Verdict:
        return policy.check_source_file(path, cfg, explicit=False, item_root=self.project, cache=cache)


def _write(path: Path, text: str = "nothing a name or a content rule knows\n") -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    return path


def _second_name(target: Path, alias: Path) -> Path:
    os.link(target, alias)
    return alias


@pytest.fixture
def lay(tmp_path) -> Lay:
    home = tmp_path / "u"
    root = home / ".hermes"
    profile = root / "profiles" / "work"
    project = home / "proj"
    for d in (profile, project):
        d.mkdir(parents=True)
    return Lay(home, root, profile, project)


# --------------------------------------------------------------------------------------------------------
# %APPDATA% of the GitHub CLI, gcloud and Gpg4win
# --------------------------------------------------------------------------------------------------------


@pytest.mark.parametrize("folder", ROAMING)
def test_a_roaming_store_is_a_secret_wherever_it_lies(folder, lay):
    """★ Below the home, in a project and as the folder itself, like ``.config/gh`` and its neighbours."""
    cfg = lay.cfg()
    of_home = _write(lay.home / folder / "f")
    of_project = _write(lay.project / folder / "f")
    assert policy.check_source_file(of_home, cfg, explicit=True) == SECRET
    assert policy.check_source_file(of_home.parent, cfg, explicit=True) == SECRET
    assert lay.in_project(of_project, cfg) == SECRET
    assert policy.check_source_file(of_home, lay.cfg(include_secret=[str(of_home)]), explicit=True) == OK


@pytest.mark.parametrize("folder", ROAMING)
@pytest.mark.parametrize("spelling", ["{}/f", "C:/Users/a/{}/f", "C:\\Users\\a\\{}\\f"])
def test_a_roaming_store_in_the_spellings_of_windows(folder, spelling):
    r"""★ With ``/`` and with ``\``, and in any case where the file system knows none."""
    path = spelling.format(folder.replace("/", "\\") if "\\" in spelling else folder)
    for ci in (False, True):
        assert policy.is_denied_name(path, case_insensitive=ci)
    assert policy.is_denied_name(path.lower(), case_insensitive=True)
    assert policy.is_denied_name(path.upper(), case_insensitive=True)
    assert not policy.is_denied_name(path.lower(), case_insensitive=False)


@pytest.mark.parametrize("folder", ROAMING)
def test_a_second_name_of_a_roaming_store_stays_too(folder, lay):
    """★ A hard link in the project: to a file of the home a secret, to one of a Hermes home never to be released."""
    link = _second_name(_write(lay.home / folder / "f"), lay.project / "home.bin")
    assert lay.in_project(link, lay.cfg()) == SECRET
    for n, base in enumerate((lay.profile, lay.root, lay.root / "profiles" / "other")):
        link = _second_name(_write(base / folder / "f"), lay.project / f"hermes{n}.bin")
        assert lay.in_project(link, lay.cfg()) == HERMES, base
        assert lay.in_project(link, lay.cfg(include_secret=[str(link)])) == HERMES, base


@pytest.mark.parametrize("folder", ROAMING)
@pytest.mark.parametrize("ci", [False, True])
def test_nothing_is_written_into_a_roaming_store(folder, ci, lay):
    cfg = lay.cfg(case_insensitive=ci, target_os="windows" if ci else "linux")
    for dest in (lay.home / folder, lay.home / folder / "new"):
        assert policy.check_target_dest(dest, cfg, recorded=True, local_choice=True) == DENIED


# --------------------------------------------------------------------------------------------------------
# What the running Hermes lists
# --------------------------------------------------------------------------------------------------------


def _policy_of_a_job(lay: Lay) -> PolicyConfig:
    """``jobs._policy`` with the real ``hostcompat``: the list comes from the running Hermes."""
    prof = SimpleNamespace(data_dir=lay.profile / "plugin-data" / "ctx_handover")
    hermes = SimpleNamespace(home=str(lay.profile), document_cache=str(lay.profile / "cache" / "documents"))
    return jobs._policy(Options(), prof, hermes)


def test_an_entry_new_in_the_list_of_hermes_is_protected_without_a_change_of_the_plugin(lay, monkeypatch):
    """★ The class: Hermes' list gets an entry the plugin has never heard of, and the policy of the next job holds it,
    below the home and under a second name. Before: allowed, until somebody copied the entry into the plugin."""
    require_upstream()
    import agent.context_references as public

    monkeypatch.setenv("HOME", str(lay.home))
    monkeypatch.setenv("HERMES_HOME", str(lay.profile))
    assert INVENTED not in {*policy.SOURCE_DENY_DIRS, *policy.HERMES_CREDENTIAL_PATHS}
    token = _write(lay.home / INVENTED / "token")
    link = _second_name(token, lay.project / "a.bin")
    of_hermes = _second_name(_write(lay.profile / INVENTED / "token"), lay.project / "b.bin")
    before = _policy_of_a_job(lay)
    assert policy.check_source_file(token, before, explicit=True) == OK
    assert (lay.in_project(link, before), lay.in_project(of_hermes, before)) == (OK, OK)

    monkeypatch.setattr(public, "HOME_CREDENTIAL_DIRS", (*public.HOME_CREDENTIAL_DIRS, INVENTED))
    now = _policy_of_a_job(lay)
    assert policy.check_source_file(token, now, explicit=True) == SECRET
    assert policy.check_source_file(token.parent, now, explicit=True) == SECRET
    assert (lay.in_project(link, now), lay.in_project(of_hermes, now)) == (SECRET, HERMES)
    assert policy.check_target_dest(lay.home / INVENTED / "new", now, recorded=True, local_choice=True) == DENIED


def test_the_list_is_the_one_of_the_running_hermes():
    """The public module still has it, and it is the list Hermes' own guards use."""
    require_upstream()
    from agent.file_safety import HOME_CREDENTIAL_DIRS

    assert hostcompat.credential_dirs() == HOME_CREDENTIAL_DIRS
    assert set(policy._listed_dirs(HOME_CREDENTIAL_DIRS)) == set(HOME_CREDENTIAL_DIRS)


def test_the_own_list_of_home_folders_is_not_behind_hermes():
    """The least that is protected follows Hermes (drift guard, as for ``HERMES_CREDENTIAL_PATHS``). ``.codex`` is not
    in it on purpose: ``SOURCE_DENY_DIRS`` counts anywhere in a path, and a project may have a folder of that name. The
    one of the home is protected by what the running Hermes lists."""
    require_upstream()
    from agent.file_safety import HOME_CREDENTIAL_DIRS

    assert sorted(set(HOME_CREDENTIAL_DIRS) - set(policy.SOURCE_DENY_DIRS) - {".codex"}) == []


def test_a_listed_folder_counts_below_the_home_only(lay):
    """★ A project with a folder of the same name travels as before; the one of the home does not, however it is
    reached."""
    cfg = lay.cfg(credential_dirs=(".codex",))
    assert lay.in_project(_write(lay.project / ".codex" / "config.toml"), cfg) == OK
    of_home = _write(lay.home / ".codex" / "config.toml")
    assert policy.check_source_file(of_home, cfg, explicit=True) == SECRET
    assert policy.check_source_file(of_home, lay.cfg(), explicit=True) == OK  # the plugin's own lists do not have it
    os.symlink(of_home, lay.project / "link")
    assert policy.check_source_file(lay.project / "link", cfg, explicit=True) == SECRET
    os.symlink(lay.home, lay.home.parent / "other-way")
    through = lay.cfg(home=lay.home.parent / "other-way", credential_dirs=(".codex",))
    assert policy.check_source_file(of_home, through, explicit=True) == SECRET
    assert policy.check_source_file(_write(lay.home / ".codex-notes" / "a.txt"), cfg, explicit=True) == OK
    assert (
        policy.check_source_file(
            of_home, lay.cfg(credential_dirs=[".codex"], include_secret=[str(of_home)]), explicit=True
        )
        == OK
    )


def test_a_listed_folder_that_is_a_link(lay):
    """★ ``~/.codex`` leads to another disk: what is reached by its name stays, also when the home is a link itself."""
    of_disk = _write(lay.home.parent / "disk" / "codex" / "config.toml")
    os.symlink(of_disk.parent, lay.home / ".codex")
    os.symlink(lay.home, lay.home.parent / "other-way")
    for home in (lay.home, lay.home.parent / "other-way"):
        named = home / ".codex" / "config.toml"
        wide = Options(export_roots=(str(of_disk.parent),))
        kwargs = {"home": home, "hermes_home": lay.profile, "hermes_root": lay.root, "plugin_dir": lay.profile / "p"}
        for listed, verdict in (((), OK), ((".codex",), SECRET)):
            cfg = PolicyConfig.from_options(
                wide, case_insensitive=False, target_os="linux", credential_dirs=listed, **kwargs
            )
            for path in (named, of_disk):  # by its name, and by where it lies
                assert policy.check_source_file(path, cfg, explicit=True) == verdict, (home, listed, path)
    lifted = lay.cfg(credential_dirs=(".codex",), include_secret=[str(lay.home / ".codex" / "config.toml")])
    assert policy.check_source_file(lay.home / ".codex" / "config.toml", lifted, explicit=True) != SECRET


@pytest.mark.parametrize("target", ["", ".."])
def test_a_listed_folder_that_leads_to_the_home_holds_nothing_else(target, lay):
    """★ A link of that name to the home, or above it, does not turn everything there into a secret."""
    os.symlink(lay.home / target, lay.home / ".codex")
    cfg = lay.cfg(credential_dirs=(".codex",))
    assert policy.check_source_file(_write(lay.home / "notes" / "a.txt"), cfg, explicit=True) == OK
    assert lay.in_project(_write(lay.project / "a.txt"), cfg) == OK
    assert policy.check_source_file(lay.home / ".codex", cfg, explicit=True) == SECRET


def test_a_link_in_a_listed_folder_stays_by_its_name(lay):
    """★ In the spelling of the home the policy has, and in the resolved one, also when the folder is a link itself."""
    os.symlink(_write(lay.home / "notes" / "a.txt"), _write(lay.home / "store" / "x").parent / "link")
    os.symlink(lay.home / "store", lay.home / ".codex")
    other = lay.home.parent / "other-way"
    os.symlink(lay.home, other)
    for home, base in ((lay.home, lay.home), (other, other), (other, lay.home)):
        cfg = lay.cfg(home=home, credential_dirs=(".codex",))
        assert policy.check_source_file(base / ".codex" / "link", cfg, explicit=True) == SECRET, (home, base)


@dataclass
class Led:
    """A folder of ``SOURCE_DENY_DIRS`` below the home that links lead into ``project``: ``file`` lies there, by its
    realpath."""

    project: Path
    file: Path


def _led(lay: Lay, form: str) -> Led:
    dots = (lay.home.parent / "disk" if form == "outside the home" else lay.home) / "dots"
    if form == "a link on the way":
        store, links = dots / "config" / "gh", [(lay.home / ".config", dots / "config")]
    elif form == "a chain of links":
        store = dots / "aws"
        links = [(lay.home / "l1", store), (lay.home / "l2", lay.home / "l1"), (lay.home / ".aws", lay.home / "l2")]
    else:
        store = dots if form == "the project itself" else dots / "aws"
        links = [(lay.home / ".aws", store)]
    file = _write(store / "st.db")
    for link, target in links:
        os.symlink(target, link)
    return Led(dots, file)


LED_FORMS = ("the folder itself", "a link on the way", "a chain of links", "outside the home", "the project itself")


@pytest.mark.parametrize("form", LED_FORMS)
def test_a_folder_of_the_own_list_stays_by_where_a_link_leads_it(form, lay):
    """★ ``~/.aws`` is a link into a project: what lies there stays like what is reached by its name, as a file of that
    project, as one the conversation read, and when it is opened. The rest of the project travels, unless the link leads
    to the project itself; ``--include-secret`` releases one file."""
    led = _led(lay, form)
    beside = _write(led.project / "notes" / "a.txt")
    cfg = lay.cfg()
    wide = dataclasses.replace(cfg, export_roots=(led.project,))

    def in_it(path: Path, c: PolicyConfig) -> Verdict:
        return policy.check_source_file(path, c, explicit=False, item_root=led.project)

    assert in_it(led.file, cfg) == SECRET
    assert in_it(led.file.parent, cfg) == SECRET
    assert policy.check_source_file(led.file, wide, explicit=True) == SECRET
    with pytest.raises(PolicyDenied) as refused:
        policy.open_source_file(led.file, cfg, item_root=led.project)
    assert refused.value.details["reason"] == "secret"
    whole = form == "the project itself"
    assert in_it(led.project, cfg) == (SECRET if whole else OK)
    assert in_it(beside, cfg) == (SECRET if whole else OK)
    assert lay.in_project(_write(lay.project / "a.txt"), cfg) == OK
    lifted = dataclasses.replace(cfg, include_secret=frozenset({str(led.file)}))
    assert in_it(led.file, lifted) == OK
    assert in_it(_write(led.file.parent / "other.db"), lifted) == SECRET


@pytest.mark.parametrize("spec", policy.SOURCE_DENY_DIRS)
def test_every_folder_of_the_own_list_counts_by_where_a_link_leads_it(spec, lay):
    """★ In both spellings of a home that is a link itself, and with the case rule of the file system."""
    file = _write(lay.home / "store" / "st.db")
    (lay.home / spec).parent.mkdir(parents=True, exist_ok=True)
    os.symlink(file.parent, lay.home / spec)
    other = lay.home.parent / "other-way"
    os.symlink(lay.home, other)
    for home in (lay.home, other):
        assert policy.check_source_file(file, lay.cfg(home=home), explicit=False) == SECRET, home
    shouted = _write(lay.home / "STORE" / "st.db")
    assert policy.check_source_file(shouted, lay.cfg(), explicit=False) == OK
    assert policy.check_source_file(shouted, lay.cfg(case_insensitive=True), explicit=False) == SECRET


@pytest.mark.parametrize("target", ["", "..", "/", ".aws", "gone"])
def test_a_link_of_the_own_list_that_leads_nowhere_of_its_own_holds_nothing_else(target, lay):
    """★ To the home, above it, to the root, to itself, to nothing: what lies in the home and in a project travels."""
    os.symlink(lay.home / target, lay.home / ".aws")
    cfg = lay.cfg()
    assert policy.check_source_file(_write(lay.home / "notes" / "a.txt"), cfg, explicit=False) == OK
    assert lay.in_project(_write(lay.project / "a.txt"), cfg) == OK
    assert policy.check_source_file(lay.project, cfg, explicit=True, item_root=lay.project) == OK


def _opened(path: Path, cfg: PolicyConfig, cache: SourceCheckCache | None = None) -> str | None:
    """Why the policy does not open ``path``, None when it does."""
    try:
        os.close(policy.open_source_file(path, cfg, explicit=True, cache=cache))
    except PolicyDenied as exc:
        return exc.details["reason"]
    return None


@pytest.mark.parametrize("inner", [".ssh/config.d", ".config/gcloud/a/b", ".mozilla/x"])
def test_a_folder_in_a_store_that_is_a_link_belongs_to_it(inner, lay):
    """★ What the link leads to is not opened, nor what a link in there leads to; ``--include-secret`` releases one."""
    file, further = _write(lay.home / "Store" / "k" / "st.db"), _write(lay.home / "more" / "st.db")
    (lay.home / inner).parent.mkdir(parents=True)
    os.symlink(file.parent, lay.home / inner)
    os.symlink(further.parent, file.parent / "l")
    beside = _write(lay.home / "Store" / "a.txt")
    cfg = lay.cfg()
    assert [_opened(p, cfg) for p in (file, further, beside)] == ["secret", "secret", None]
    assert _opened(file, dataclasses.replace(cfg, include_secret=frozenset({str(file)}))) is None
    shouted = _write(lay.home / "STORE" / "K" / "st.db")
    assert (_opened(shouted, cfg), _opened(shouted, lay.cfg(case_insensitive=True))) == (None, "secret")


@pytest.mark.parametrize(
    ("link", "target"),
    [
        (".ssh/x", ""),
        (".ssh/x", ".."),
        (".ssh/x", "gone"),
        (".aws", "/"),
        (".config/x", "notes"),
        (".codex/skills/x", "notes"),
        (".hermes/profiles/work/home/x", "notes"),
    ],
)
def test_a_link_that_leads_to_no_part_of_a_store_holds_nothing(link, target, lay):
    """★ To the home, above it, to nothing; a store that leads to the root; a link in no store of the plugin's own list
    (a folder in ``~/.codex`` that leads to a project says nothing about that project)."""
    file = _write(lay.home / "notes" / "a.txt")
    os.symlink(lay.home / "notes", lay.home / "again")
    (lay.home / link).parent.mkdir(parents=True, exist_ok=True)
    os.symlink(lay.home / target, lay.home / link)
    assert _opened(file, lay.cfg(credential_dirs=(".codex",))) is None


def test_the_folders_links_in_a_store_lead_to_are_read_last_and_once(lay, monkeypatch):
    """★ A large one, and links that lead round in a ring, take nothing from what is read of the places themselves, and
    hold back no file nothing is known of."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 200)
    for n in range(400):
        _write(lay.home / "big" / f"{n}.txt", str(n))
    deep = _write(lay.home / ".aws" / "a" / "b" / "c" / "st.db")
    listed = _write(lay.home / ".codex" / "a" / "b" / "c" / "d" / "st.db")
    (lay.home / ".ssh").mkdir()
    for name in ("r1", "r2", "r3"):
        os.symlink(lay.home / ".ssh", lay.home / ".ssh" / name)
    ordinary = _second_name(_write(lay.project / "a.txt"), lay.project / "b.txt")
    of_a_tool = _second_name(_write(lay.home / ".config" / "tool" / "a.txt"), lay.project / "e.txt")
    second, of_listed = _second_name(deep, lay.project / "c.txt"), _second_name(listed, lay.project / "d.txt")
    cfg = lay.cfg(credential_dirs=(".codex",))
    assert [lay.in_project(p, cfg) for p in (ordinary, of_a_tool, second, of_listed)] == [OK, OK, SECRET, SECRET]
    os.symlink(lay.home / "big", lay.home / ".ssh" / "big")
    assert [lay.in_project(p, cfg) for p in (ordinary, second)] == [OK, SECRET]
    # half of the files there cannot be read by then: what lies there stays by its place, one with two names there too
    for n in range(400):
        _second_name(lay.home / "big" / f"{n}.txt", lay.home / "big" / f"again-{n}.txt")
    cache = SourceCheckCache()
    assert {_opened(p, cfg, cache) for p in (lay.home / "big").iterdir()} == {"secret"}
    assert _opened(lay.project / "a.txt", cfg, cache) is None


def test_a_folder_a_link_in_a_store_leads_to_holds_also_when_it_cannot_be_listed(lay):
    """★ It can be passed but not read: its files are known by their place only."""
    file = _write(lay.home / "store" / "k" / "st.db")
    (lay.home / ".ssh").mkdir()
    os.symlink(file.parent, lay.home / ".ssh" / "config.d")
    file.parent.chmod(0o311)
    try:
        if os.access(file.parent, os.R_OK):
            pytest.skip("this account reads every folder")
        assert _opened(file, lay.cfg()) == "secret"
    finally:
        file.parent.chmod(0o755)


def test_where_the_folders_of_the_home_lead_is_asked_once_in_a_scan(lay, monkeypatch):
    """Only of those that are links, each of them once; the others cost no resolution."""
    (lay.home / ".config" / "gh").mkdir(parents=True)
    held = [_write(lay.project / name / "st.db") for name in ("one", "two", "three")]
    for file, folder in zip(held, (".aws", ".kube", ".mozilla"), strict=True):
        os.symlink(file.parent, lay.home / folder)
    files = [_write(lay.project / f"{n}.txt") for n in range(20)]
    asked: list[str] = []
    real = os.path.realpath
    monkeypatch.setattr(policy.os.path, "realpath", lambda p, **kw: asked.append(os.fspath(p)) or real(p, **kw))
    cfg, cache = lay.cfg(), SourceCheckCache()
    assert {lay.in_project(f, cfg, cache) for f in files} == {OK}
    assert [lay.in_project(f, cfg, cache) for f in held] == [SECRET] * 3
    specs = {str(lay.home / spec) for spec in policy.SOURCE_DENY_DIRS}
    assert sorted(p for p in asked if p in specs) == [str(lay.home / name) for name in (".aws", ".kube", ".mozilla")]


def test_a_junction_counts_like_a_link(lay, monkeypatch):
    """★ Windows says of a junction that it is a folder with a reparse tag, and resolves it."""
    file = _write(lay.home / "store" / "st.db")
    (lay.home / ".aws").mkdir()
    junction, real, lstat = str(lay.home / ".aws"), os.path.realpath, os.lstat

    def seen(path, **kw):
        st = lstat(path, **kw)
        if os.fspath(path) == junction:
            return SimpleNamespace(st_mode=st.st_mode, st_reparse_tag=0xA0000003)
        return st

    monkeypatch.setattr(policy.os, "lstat", seen)
    resolved = {junction: str(file.parent)}
    monkeypatch.setattr(policy.os.path, "realpath", lambda p, **kw: resolved.get(os.fspath(p)) or real(p, **kw))
    assert policy.check_source_file(file, lay.cfg(), explicit=False) == SECRET


def test_a_listed_folder_folds_case_where_the_file_system_does(lay):
    other = _write(lay.home / "SOME TOOL" / "Keys" / "token")
    assert policy.check_source_file(other, lay.cfg(credential_dirs=(INVENTED,)), explicit=True) == OK
    folding = lay.cfg(credential_dirs=("Some Tool\\keys",), case_insensitive=True)
    assert policy.check_source_file(other, folding, explicit=True) == SECRET
    assert policy.check_target_dest(other.parent / "x", folding, recorded=True, local_choice=True) == DENIED


def test_a_project_folder_on_the_way_to_a_listed_one_is_no_destination(lay):
    cfg = lay.cfg(credential_dirs=("work/tool/keys",))
    for rel, verdict in (("work", DENIED), ("work/tool", DENIED), ("work/tool/keys/a", DENIED), ("work/tools", OK)):
        assert policy.check_target_dest(lay.home / rel, cfg, recorded=True, local_choice=True) == verdict, rel


def test_a_session_folder_that_a_link_leads_into_a_listed_folder(lay):
    """A folder of session files that lies in a credential folder by a link: its files stay, as with ``~/.aws``."""
    away = lay.home / INVENTED / "cache" / "spillover"
    out = _write(away / "out-1.txt")
    (lay.profile / "cache").mkdir()
    os.symlink(away, lay.profile / "cache" / "spillover")
    named = lay.profile / "cache" / "spillover" / out.name
    assert policy.check_session_file(named, "spillover", lay.cfg()) == OK
    assert policy.check_session_file(named, "spillover", lay.cfg(credential_dirs=(INVENTED,))) == SECRET


def test_a_large_listed_folder_holds_no_other_file_back(lay, monkeypatch):
    """★ What comes with Hermes' list is read with a bound of its own: a linked file nothing is known of travels as
    before when that bound ends the walk, and the plugin's own places are read first."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 200)
    for n in range(300):
        _write(lay.home / ".codex" / "sessions" / f"{n:03}.jsonl")
    key = _second_name(_write(lay.home / ".aws" / "sso.bin"), lay.project / "aws.bin")
    top = _second_name(_write(lay.home / ".codex" / "config.toml"), lay.project / "codex.bin")
    plain = _second_name(_write(lay.home / "store" / "x"), lay.project / "plain.bin")
    cfg = lay.cfg(credential_dirs=(".codex",))
    cache = SourceCheckCache()
    assert lay.in_project(plain, cfg, cache) == lay.in_project(plain, lay.cfg()) == OK
    assert lay.in_project(key, cfg, cache) == SECRET
    assert lay.in_project(top, cfg, cache) == SECRET


def test_the_listed_folders_have_a_bound_of_their_own(lay, monkeypatch):
    """★ The own places use up nearly all of the first bound; a listed folder that fits into its own is known whole."""
    monkeypatch.setattr(policy, "LINKED_SCAN_MAX", 200)
    links = []
    for n in range(120):
        file = _write(lay.home / INVENTED / f"{n:03}.bin")
        links.append(_second_name(file, lay.project / f"{n:03}.bin"))
    cfg, cache = lay.cfg(credential_dirs=(INVENTED,)), SourceCheckCache()
    assert {lay.in_project(link, cfg, cache) for link in links} == {SECRET}


# --------------------------------------------------------------------------------------------------------
# A list that is none
# --------------------------------------------------------------------------------------------------------


@pytest.mark.parametrize(
    "listed",
    [None, "Some Tool/keys", b"x", 7, object(), {"a": 1}, (), [], iter(("a",))],
    ids=["none", "text", "bytes", "number", "object", "dict", "empty", "empty-list", "iterator"],
)
def test_a_list_that_is_none_leaves_the_own_lists(listed, lay):
    """★ Nothing is protected less, and nothing raises."""
    cfg = lay.cfg(credential_dirs=listed)
    assert cfg.credential_dirs == ()
    assert cfg == lay.cfg()
    assert policy.check_source_file(_write(lay.home / ".ssh" / "f"), cfg, explicit=True) == SECRET


@pytest.mark.parametrize(
    "entry",
    [
        None,
        7,
        b".tool",
        "",
        "/",
        "/etc",
        "//host/share",
        "\\\\host\\share",
        "C:/Users/a/.tool",
        "C:.tool",
        ".",
        "..",
        "../.tool",
        ".tool/..",
        ".tool/../..",
        "a//b",
        "a/./b",
        " ",
        "a/ ",
        "a\x00b",
        "a\nb",
        "a\ud800",
        "~",
        "~/",
        "~\\",
        "~//.tool",
        "~/..",
        "~/C:/x",
    ],
    ids=repr,
)
def test_an_entry_that_names_no_folder_below_a_home_is_left_out(entry, lay):
    """★ It would hold nothing, or the whole home; the entries beside it and the own lists hold."""
    cfg = lay.cfg(credential_dirs=[entry, INVENTED])
    assert cfg.credential_dirs == (INVENTED,)
    assert policy.check_source_file(_write(lay.home / "notes" / "a.txt"), cfg, explicit=True) == OK
    assert policy.check_source_file(_write(lay.home / INVENTED / "f"), cfg, explicit=True) == SECRET
    assert policy.check_source_file(_write(lay.home / ".ssh" / "f"), cfg, explicit=True) == SECRET


def test_entries_in_another_form_count():
    assert policy._listed_dirs(["b/c/", "a\\d", ".x", ".x"]) == (".x", "a/d", "b/c")


@pytest.mark.parametrize("entry", ["~/.some-tool/keys", "~\\.some-tool\\keys", "~/.some-tool/keys/"])
def test_an_entry_that_begins_with_the_home_is_the_folder_below_it(entry, lay):
    """★ In the home and in a Hermes home, and as a destination; a folder named ``~`` in the home is none of it."""
    cfg = lay.cfg(credential_dirs=(entry,))
    assert cfg.credential_dirs == (".some-tool/keys",)
    assert policy.check_source_file(_write(lay.home / ".some-tool" / "keys" / "f"), cfg, explicit=True) == SECRET
    link = _second_name(_write(lay.profile / ".some-tool" / "keys" / "f"), lay.project / "a.bin")
    assert lay.in_project(link, cfg) == HERMES
    assert policy.check_target_dest(lay.home / ".some-tool" / "keys", cfg, recorded=True, local_choice=True) == DENIED
    assert policy.check_source_file(_write(lay.home / "~" / ".some-tool" / "keys" / "f"), cfg, explicit=True) == OK


def _raising(name: str):
    raise RuntimeError(name)


@pytest.mark.parametrize(
    "module", [None, ModuleType("agent.context_references"), "raises"], ids=["gone", "bare", "raises"]
)
def test_a_hermes_without_the_list(module, monkeypatch, lay):
    """★ The module or the name is gone, or the import ends with an error of its own: the plugin's own lists hold."""
    require_upstream()
    if module == "raises":
        module = ModuleType("agent.context_references")
        module.__getattr__ = _raising
    monkeypatch.setitem(sys.modules, "agent.context_references", module)
    monkeypatch.setenv("HOME", str(lay.home))
    monkeypatch.setenv("HERMES_HOME", str(lay.profile))
    assert hostcompat.credential_dirs() == ()
    cfg = _policy_of_a_job(lay)
    assert cfg.credential_dirs == ()
    for folder in ROAMING:
        assert policy.check_source_file(_write(lay.home / folder / "f"), cfg, explicit=True) == SECRET
