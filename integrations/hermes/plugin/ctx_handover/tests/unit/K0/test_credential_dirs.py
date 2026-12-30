"""K0: the credential folders of a home. The plugin's own lists are the least that is protected; what the running Hermes
lists comes on top (``hostcompat.credential_dirs`` → ``PolicyConfig.credential_dirs``), without a change of the plugin.

Real files in tmp; the policy is built the way ``jobs`` builds it, and in the tests that say so with the real Hermes
module behind it, whose list gets an entry nobody has heard of.
"""

from __future__ import annotations

import os
import sys
from dataclasses import dataclass
from pathlib import Path
from types import ModuleType, SimpleNamespace

import pytest

from ctx_handover.engine import hostcompat, jobs, policy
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
