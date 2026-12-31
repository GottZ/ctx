"""The member-profile check beyond config.yaml: the .env, the home's folders, the working directory, Hermes'
resolver, and the check of a profile as the plugin would prepare it (no Hermes needed)."""

from __future__ import annotations

import builtins
import contextlib
import importlib
import json
import os
import shutil
import sys
import types
from pathlib import Path

import pytest
from fakes.hermes_homes import install_plugin
from fakes.managed_world import World, member_profile_config

from dsp import hermes_api, manage
from dsp.managed import ledger as ledger_mod
from dsp.managed import admission, restricted, workspace
from dsp.managed.apply import Refused, apply, release_profiles
from dsp.managed.desired import Desired, Server
from dsp.capabilities import Capabilities

OP = "100000000000000001"
GUILD = "200000000000000001"
ROLE = "300000000000000001"


@pytest.fixture
def world(tmp_path, monkeypatch):
    w = World(root=tmp_path / "root")
    w.root.mkdir()
    w.write("default", {"model": {"default": "m"}})
    w.make_profile("members", member_profile_config())
    w.install(monkeypatch, hermes_api)
    return w


def check(world, name="members", *, prepared=False, **kw):
    """The rules for the profile as it is, or as the plugin would prepare it (the door every chooser asks)."""
    if prepared:
        return manage.check_member_profile(name, world.root, prepared=True, unlocked=tuple(kw.get("unlocked") or ()))
    return restricted.check(name, world.root, **kw)


def desired(member="members") -> Desired:
    return Desired(operators=(OP,), general_profile=member, caps=Capabilities(),
                   servers=(Server(GUILD, "active", member, member_roles=(ROLE,)),))


def test_a_prepared_profile_passes(world):
    result = check(world)
    assert result.ok, result.problems
    assert workspace.inspect(world.home("members")) == (workspace.OK, None)


# ── .env and folders of the home ─────────────────────────────────────────────────────────────────────

@pytest.mark.parametrize("make, needle", [
    (lambda h: (h / ".env").write_text("GATEWAY_PROXY_URL=http://elsewhere:8642\n", encoding="utf-8"),
     "GATEWAY_PROXY_URL"),
    (lambda h: (h / ".env").write_text("export DISCORD_BOT_TOKEN='abc'\n", encoding="utf-8"), "DISCORD_BOT_TOKEN"),
    (lambda h: ((h / "hooks" / "audit").mkdir(parents=True), (h / "hooks" / "audit" / "HOOK.yaml").write_text("x")),
     "hook handlers"),
    (lambda h: (h / "hooks").write_text("x", encoding="utf-8"), "hook handlers"),
    (lambda h: ((h / "skill-bundles").mkdir(), (h / "skill-bundles" / "helpme.yaml").write_text("skills: [x]\n")),
     "holds skill bundles"),
    (lambda h: (h / "skill-bundles").write_text("x", encoding="utf-8"), "holds skill bundles"),
    (lambda h: (h / "plugins" / "model-providers").mkdir(parents=True), "model-providers"),
    (lambda h: (h / "plugins" / "other").mkdir(), "may hold only ctx_discord_policy"),
    (lambda h: (shutil.rmtree(h / "plugins"), (h / "plugins").write_text("x", encoding="utf-8")), "is not a folder"),
])
def test_home_contents_that_reach_members_are_refused(world, make, needle):
    make(world.home("members"))
    result = check(world)
    assert not result.ok and any(needle in p for p in result.problems), result.problems


@pytest.mark.parametrize("make", [
    lambda h: (h / ".env").write_text("# Per-profile secrets for this Hermes profile.\nGATEWAY_PROXY_URL=\n"
                                      "DISCORD_BOT_TOKEN=\n", encoding="utf-8"),
    lambda h: (h / "hooks").mkdir(),                                                  # empty: nothing loads
    lambda h: (h / "skill-bundles").mkdir(),                                          # empty: no bundle
])
def test_home_contents_that_do_no_harm(world, make):
    make(world.home("members"))
    assert check(world).ok, check(world).problems


def test_the_plugin_may_be_linked_into_the_member_home(world, tmp_path):
    target = install_plugin(tmp_path / "installed")
    shutil.rmtree(world.home("members") / "plugins" / "ctx_discord_policy")
    (world.home("members") / "plugins" / "ctx_discord_policy").symlink_to(target, target_is_directory=True)
    assert check(world).ok, check(world).problems


def _copy(home):
    return home / "plugins" / "ctx_discord_policy"


@pytest.mark.parametrize("spoil, needle, remedy", [
    (lambda h: shutil.rmtree(_copy(h)), "does not exist", "install it: hermes -p members plugins install"),
    (lambda h: (shutil.rmtree(_copy(h)), _copy(h).mkdir()), "holds no plugin.yaml", "--force"),  # Hermes scans it
    (lambda h: (_copy(h) / "plugin.yaml").unlink(), "holds no plugin.yaml", "--force"),
    (lambda h: (_copy(h) / "__init__.py").unlink(), "holds no __init__.py", "--force"),
    (lambda h: (_copy(h) / "plugin.yaml").write_text("name: another_plugin\n", encoding="utf-8"),
     "does not name ctx_discord_policy", "--force"),
    (lambda h: (_copy(h) / "plugin.yaml").write_text("- not a mapping\n", encoding="utf-8"), "cannot read", "--force"),
    (lambda h: (shutil.rmtree(_copy(h)), _copy(h).write_text("x", encoding="utf-8")), "is not a folder", "--force"),
    (lambda h: (shutil.rmtree(_copy(h)), (h / "empty").mkdir(), _copy(h).symlink_to(h / "empty")),
     "holds no plugin.yaml", "point the link at a copy of the plugin"),
])
def test_a_copy_hermes_would_not_load_as_the_plugin_is_no_copy(world, spoil, needle, remedy):
    spoil(world.home("members"))
    result = check(world)
    assert not result.ok and any("not installed in its home" in p and needle in p and "plugins install" in p
                                 and remedy in p for p in result.problems), result.problems


def test_a_plugin_its_profile_disables_is_no_copy_also_where_plugins_enabled_names_it(world):
    doc = world.read("members")
    doc["plugins"]["disabled"] = ["ctx_discord_policy"]
    world.write("members", doc)
    result = check(world)
    assert not result.ok and any("plugins.disabled names the plugin" in p and "plugins enable ctx_discord_policy" in p
                                 for p in result.problems), result.problems
    # negative: another plugin disabled there only narrows
    doc["plugins"]["disabled"] = ["another_plugin"]
    world.write("members", doc)
    assert check(world).ok, check(world).problems


@pytest.mark.parametrize("entry", [" ctx_discord_policy", "ctx_discord_policy ", "Ctx_Discord_Policy"])
def test_plugins_enabled_names_the_plugin_only_as_hermes_compares_it(world, entry):
    """Hermes compares ``plugins.enabled`` entries as written (``hermes_cli/plugin_identity.py:plugin_listed``): an
    entry that names the plugin only once trimmed or folded loads nothing."""
    doc = world.read("members")
    doc["plugins"]["enabled"] = [entry]
    world.write("members", doc)
    result = check(world)
    assert not result.ok and any("not in its plugins.enabled" in p for p in result.problems), result.problems


def test_the_copy_counts_as_hermes_loads_the_profile(world, monkeypatch):
    """The administrator's managed overlay can replace ``plugins.enabled`` or ``plugins.disabled`` (Hermes' plugin
    loader reads the merged configuration); where Hermes can say how it loads the file, that counts too."""
    home, doc = world.home("members"), world.read("members")
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: {**config, "plugins": {"enabled": []}})
    problems = restricted.second_line_problems(home, doc)
    assert problems and all("as Hermes loads it" in p for p in problems), problems
    monkeypatch.setattr(hermes_api, "effective_config",
                        lambda config: {**config, "plugins": {**config["plugins"], "disabled": ["ctx_discord_policy"]}})
    assert any("plugins.disabled names the plugin as Hermes loads it" in p
               for p in restricted.second_line_problems(home, doc))
    # negative: the same as written, or Hermes cannot say (effective_findings names that), adds nothing
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: dict(config))
    assert restricted.second_line_problems(home, doc) == []
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: None)
    assert restricted.second_line_problems(home, doc) == []
    # negative: where the file as written lacks it, that is the finding, with the file's remedy, once
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: {**config, "plugins": {"enabled": []}})
    problems = restricted.second_line_problems(home, {**doc, "plugins": {"enabled": []}})
    assert len(problems) == 1 and "as Hermes loads it" not in problems[0] and "plugins enable" in problems[0], problems


# ── Hermes' catalog default platform plugins (from Hermes 0.24.0: qqbot, weixin) ───────────────────────

CATALOG_REPO = "https://github.com/NousResearch/hermes-official-plugins"
CATALOG_SHA = "d491bd91ef74d7e8791b1dda7d9600ca1a26add5"


@pytest.fixture
def catalog(world, tmp_path, monkeypatch):
    """Hermes' shipped plugin catalog (``<Hermes>/plugin-catalog``) with QQ Bot and Weixin as platform defaults,
    fields as in ``plugin-catalog/qqbot.yaml`` on Hermes main: what makes a name one of Hermes' default platform
    plugins."""
    project = tmp_path / "hermes-src"
    (project / "plugin-catalog").mkdir(parents=True)
    for name in ("qqbot", "weixin"):
        (project / "plugin-catalog" / f"{name}.yaml").write_text(
            f"name: {name}\nrepo: {CATALOG_REPO}\nsha: {CATALOG_SHA}\nsubdir: {name}\ntier: official\n"
            'default: ">=0.24.0"\ncategory: platform\n', encoding="utf-8")
    monkeypatch.setattr(hermes_api, "project_root", lambda: project)
    return project


def _default_platform(world, name="qqbot", *, record=True, kind="platform", hooks="[]", label=None,
                      env=("QQ_APP_ID", "QQ_CLIENT_SECRET")):
    """What Hermes' default-plugin installer leaves in a home (``hermes_cli/default_plugins.py:install_defaults``):
    the plugin under ``plugins/<name>``, Hermes' install record beside it (its ``catalog`` block as
    ``hermes_cli/plugins_cmd_install.py`` writes it), the name in ``plugins.enabled`` and in
    ``_default_plugins_installed``. ``record=False``: placed and enabled by hand, the user's own."""
    home = world.home("members")
    tree = home / "plugins" / name
    tree.mkdir(parents=True, exist_ok=True)
    (tree / "plugin.yaml").write_text(
        f"name: {label or name}\nkind: {kind}\nversion: 2.0.0\nprovides_tools: []\nprovides_hooks: {hooks}\n"
        "requires_env:\n" + "".join(f"  - name: {e}\n" for e in env), encoding="utf-8")
    (tree / "__init__.py").write_text("def register(ctx):\n    return None\n", encoding="utf-8")
    records = home / "plugins" / ".install-metadata.json"
    rows = json.loads(records.read_text(encoding="utf-8")) if records.is_file() else {}
    if record:
        rows[name] = {"source": CATALOG_REPO, "catalog": {"name": name, "repo": CATALOG_REPO, "tier": "official",
                                                          "pin": CATALOG_SHA, "sha": CATALOG_SHA}}
    records.write_text(json.dumps(rows) + "\n", encoding="utf-8")
    (home / "plugins" / ".install-metadata.json.lock").write_text("", encoding="utf-8")
    doc = world.read("members")
    doc.setdefault("plugins", {}).setdefault("enabled", []).append(name)
    if record:
        doc.setdefault("_default_plugins_installed", []).append(name)
    world.write("members", doc)
    return home


def test_platform_plugins_hermes_installed_by_default_pass(world, catalog):
    _default_platform(world, "qqbot")
    _default_platform(world, "weixin", env=("WEIXIN_ACCOUNT_ID", "WEIXIN_TOKEN"))
    result = check(world)
    assert result.ok, result.problems
    assert set(restricted.default_platform_plugins(world.home("members"))) == {"qqbot", "weixin"}


@pytest.mark.parametrize("spoil", [
    dict(record=False),                                     # not one Hermes installed by default: the user's own
    dict(label="other"),                                    # the manifest names another plugin
])
def test_a_plugin_hermes_did_not_install_by_default_stays_a_finding_also_once_prepared(world, catalog, spoil):
    _default_platform(world, "qqbot", **spoil)
    result = check(world)
    assert not result.ok and any("qqbot" in p and "plugins.enabled" in p for p in result.problems), result.problems
    assert any("may hold only ctx_discord_policy" in p for p in result.problems), result.problems
    assert "qqbot" not in restricted.defaults_to_turn_off(world.home("members"))
    prepared = check(world, prepared=True)
    assert not prepared.ok and any("may hold only ctx_discord_policy" in p and "qqbot" in p
                                   for p in prepared.problems), prepared.problems


@pytest.mark.parametrize("spoil", [
    dict(kind="standalone"),                                # not a platform
    dict(kind="model-provider"),
    dict(hooks="[pre_llm_call]"),                           # declares a hook
])
def test_a_default_plugin_that_is_not_a_quiet_platform_is_a_finding_until_the_plugin_turns_it_off(world, catalog,
                                                                                                  spoil):
    """Installed by Hermes' default installer, but no quiet platform plugin: a finding as found (its code would run
    for members' turns), and the plugin's preparation names it in plugins.disabled, which wins over plugins.enabled
    in Hermes; then the profile passes, the folder kept."""
    _default_platform(world, "qqbot", **spoil)
    home = world.home("members")
    assert "qqbot" not in restricted.default_platform_plugins(home)
    assert restricted.defaults_to_turn_off(home) == {"qqbot"}
    result = check(world)
    assert not result.ok
    assert any(p.startswith("plugins.enabled has qqbot, which Hermes installed by default") and
               p.endswith("apply adds it to plugins.disabled") for p in result.problems), result.problems
    assert any("holds qqbot, which Hermes installed by default" in p for p in result.problems), result.problems
    assert check(world, prepared=True).ok, check(world, prepared=True).problems
    apply(desired(), root=world.root, now=world.now)
    world.restart()
    report = apply(desired(), root=world.root, now=world.now)                   # after the restart: let in
    assert report.admitted == [GUILD], (report.pending, report.problems)
    doc = world.read("members")
    assert "qqbot" in doc["plugins"]["disabled"] and "qqbot" in doc["plugins"]["enabled"]
    assert (home / "plugins" / "qqbot" / "plugin.yaml").is_file()
    assert check(world).ok, check(world).problems


def test_hooks_a_default_plugin_declares_under_the_older_spelling_count(world, catalog):
    """Hermes' manifest reader takes ``hooks:`` for ``provides_hooks`` where that is not there
    (``parse_manifest_file``, #108371): such a default plugin declares hooks, is no quiet platform plugin, and the plugin
    turns it off. Red on 4.2.4: it counted as quiet (the fremd review of 4.2.5)."""
    _default_platform(world, "qqbot")
    manifest = world.home("members") / "plugins" / "qqbot" / "plugin.yaml"
    manifest.write_text(manifest.read_text(encoding="utf-8").replace("provides_hooks: []", "hooks: [pre_llm_call]"),
                        encoding="utf-8")
    assert "qqbot" not in restricted.default_platform_plugins(world.home("members"))
    assert restricted.defaults_to_turn_off(world.home("members")) == {"qqbot"}


def test_a_default_plugin_turned_off_by_the_plugin_is_a_finding_again_when_plugins_disabled_loses_it(world, catalog):
    """The operator (or Hermes) takes the plugin's entry out of plugins.disabled: Hermes would load it again, the
    profile fails; the next apply names it again. An entry the plugin wrote stays while its folder is there, also
    where Hermes' catalog no longer makes the plugin a default."""
    _default_platform(world, "qqbot", kind="model-provider")
    apply(desired(), root=world.root, now=world.now)
    doc = world.read("members")
    doc["plugins"]["disabled"] = [n for n in doc["plugins"]["disabled"] if n != "qqbot"]
    world.write("members", doc)
    result = check(world)
    assert not result.ok and any("holds qqbot, which Hermes installed by default" in p for p in result.problems)
    apply(desired(), root=world.root, now=world.now)
    assert "qqbot" in world.read("members")["plugins"]["disabled"] and check(world).ok
    (catalog / "plugin-catalog" / "qqbot.yaml").write_text(f"name: qqbot\nrepo: {CATALOG_REPO}\ntier: official\n"
                                                           "default: false\ncategory: models\n", encoding="utf-8")
    apply(desired(), root=world.root, now=world.now)
    assert "qqbot" in world.read("members")["plugins"]["disabled"]                 # turned off, kept off
    assert not check(world).ok                                                     # and no default any more: a finding


def test_a_default_plugin_folder_that_is_a_link_stays_a_finding(world, catalog, tmp_path):
    _default_platform(world, "qqbot")
    plugins = world.home("members") / "plugins"
    (plugins / "qqbot").rename(tmp_path / "elsewhere")
    (plugins / "qqbot").symlink_to(tmp_path / "elsewhere", target_is_directory=True)
    assert not check(world).ok


def test_a_default_platforms_credentials_stay_locked_whatever_the_operator_allows(world, catalog):
    """Its manifest's .env names are a platform adapter's credentials (a bot of the profile's own), even where the
    running Hermes no longer files them under messaging (the platform left Hermes' core)."""
    home = _default_platform(world, "qqbot")
    (home / ".env").write_text("QQ_APP_ID=1\nQQ_CLIENT_SECRET=2\n", encoding="utf-8")
    result = check(world, unlocked=["env:QQ_APP_ID", "env:QQ_CLIENT_SECRET"])
    assert not result.ok
    assert {f.path for f in result.findings if f.kind == "locked"} >= {"env:QQ_APP_ID", "env:QQ_CLIENT_SECRET"}


def test_a_catalog_default_that_is_no_platform_counts_as_one_to_turn_off(world, catalog):
    """A default of another category (Hermes 1.0.0: the Google model provider, ``category: models``) is no quiet
    platform plugin; installed by Hermes' default installer, the plugin turns it off in a member profile."""
    (catalog / "plugin-catalog" / "qqbot.yaml").write_text(f"name: qqbot\nrepo: {CATALOG_REPO}\ncategory: tools\n"
                                                           'default: ">=0.24.0"\ntier: official\n', encoding="utf-8")
    _default_platform(world, "qqbot")
    home = world.home("members")
    assert "qqbot" not in restricted.default_platform_plugins(home)
    assert restricted.defaults_to_turn_off(home) == {"qqbot"}
    assert not check(world).ok and check(world, prepared=True).ok


@pytest.mark.parametrize("entry", [
    "category: platform\ntier: official\n",                               # no default
    "category: platform\ndefault: false\ntier: official\n",
    'category: platform\ndefault: ">=0.24.0"\ntier: community\n',         # a tier Hermes installs nothing of
])
def test_a_catalog_entry_that_makes_no_platform_default_counts_for_nothing(world, catalog, entry):
    """Only Hermes' own catalog makes a name a default platform plugin (``hermes_cli/default_plugins.py``:
    ``_filter_defaults``, ``plugin_catalog.DEFAULT_TIERS``); an entry that does not, or none, leaves the folder a
    finding."""
    (catalog / "plugin-catalog" / "qqbot.yaml").write_text(f"name: qqbot\nrepo: {CATALOG_REPO}\n{entry}",
                                                           encoding="utf-8")
    _default_platform(world, "qqbot")
    assert "qqbot" not in restricted.default_platform_plugins(world.home("members"))
    result = check(world)
    assert not result.ok and any("qqbot" in p and "shipped plugin catalog" in p for p in result.problems), \
        result.problems


@pytest.mark.parametrize("row", [
    None,                                                                  # no install record for the folder
    {"source": "catalog:qqbot", "catalog_name": "qqbot"},                  # an older record without the block
    {"catalog": {"name": "weixin", "repo": CATALOG_REPO, "pin": CATALOG_SHA}},   # another catalog entry
    {"catalog": {"name": "qqbot", "repo": CATALOG_REPO + "-fork", "pin": CATALOG_SHA}},   # another repository
    {"catalog": {"name": "qqbot", "repo": CATALOG_REPO, "pin": ""}},        # installed off the catalog's pin (--ref)
    {"catalog": {"name": "qqbot", "repo": CATALOG_REPO}},                   # no pin at all
])
def test_an_install_record_that_does_not_tie_the_folder_to_the_catalog_entry_counts_for_nothing(world, catalog, row):
    home = _default_platform(world, "qqbot")
    records = home / "plugins" / ".install-metadata.json"
    records.write_text(json.dumps({} if row is None else {"qqbot": row}) + "\n", encoding="utf-8")
    assert "qqbot" not in restricted.default_platform_plugins(home)
    assert not check(world).ok
    # negative: Hermes' record of that catalog entry and its repository makes it count again
    records.write_text(json.dumps({"qqbot": {"catalog": {"name": "qqbot", "repo": CATALOG_REPO, "pin": CATALOG_SHA}}})
                       + "\n", encoding="utf-8")
    assert "qqbot" in restricted.default_platform_plugins(home)
    assert check(world).ok, check(world).problems


@pytest.mark.parametrize("text", ["not json", "[" * 200_000 + "]" * 200_000])     # the second: too deep to parse
def test_an_install_record_the_plugin_cannot_parse_counts_for_nothing_and_the_check_still_answers(world, catalog,
                                                                                                    text):
    home = _default_platform(world, "qqbot")
    (home / "plugins" / ".install-metadata.json").write_text(text, encoding="utf-8")
    assert "qqbot" not in restricted.default_platform_plugins(home)
    result = check(world)
    assert not result.ok and any("qqbot" in p for p in result.problems), result.problems


def test_an_install_record_that_is_a_link_counts_for_nothing(world, catalog, tmp_path):
    home = _default_platform(world, "qqbot")
    records = home / "plugins" / ".install-metadata.json"
    records.rename(tmp_path / "elsewhere.json")
    records.symlink_to(tmp_path / "elsewhere.json")
    assert "qqbot" not in restricted.default_platform_plugins(home)
    assert not check(world).ok


@pytest.mark.parametrize("files, ok", [
    ((".install-metadata.json", ".install-metadata.json.lock"), True),     # Hermes' install records
    ((".install-other.json",), False),
])
def test_hermes_install_records_beside_the_plugin_do_no_harm(world, files, ok):
    """``hermes -p <profile> plugins install`` writes its install record into the profile's plugins folder
    (``hermes_cli/plugins_cmd_git.py``); a file there is no plugin Hermes could load."""
    plugins = world.home("members") / "plugins"
    for name in files:
        (plugins / name).write_text("{}\n", encoding="utf-8")
    assert check(world).ok is ok, check(world).problems
    (plugins / ".install-metadata.json").unlink(missing_ok=True)
    (plugins / ".install-metadata.json").mkdir()
    assert not check(world).ok


# ── the working directory ────────────────────────────────────────────────────────────────────────────

def _ws(world):
    return world.home("members") / workspace.DIRNAME / workspace.NAME


@pytest.mark.parametrize("spoil, needle", [
    (lambda ws: (ws / "notes.txt").write_text("x", encoding="utf-8"), "is not empty"),
    (lambda ws: (ws / "AGENTS.md").write_text("x", encoding="utf-8"), "is not empty"),
    (lambda ws: (ws / ".git" / "HEAD").write_text("ref: refs/heads/other\n", encoding="utf-8"), "HEAD was changed"),
    (lambda ws: (ws / ".git" / "config").write_text("[core]\n\tworktree = /\n", encoding="utf-8"),
     "not the plugin's empty repository"),
    (lambda ws: (ws / ".git" / "objects" / "info").mkdir(), "objects was changed"),
    (lambda ws: (ws / ".git" / "refs" / "heads").mkdir(), "refs was changed"),
    (lambda ws: (__import__("shutil").rmtree(ws / ".git"), (ws / ".git").write_text("gitdir: /srv/repo/.git\n")),
     "not the plugin's empty repository"),
    (lambda ws: __import__("shutil").rmtree(ws / ".git"), "lacks its empty git repository"),
])
def test_a_working_directory_that_is_not_the_empty_folder_is_refused(world, spoil, needle):
    spoil(_ws(world))
    result = check(world)
    assert not result.ok and any(needle in p and "working directory" in p for p in result.problems), result.problems


def test_a_working_directory_that_is_a_symbolic_link_is_refused(world, tmp_path):
    import shutil

    elsewhere = tmp_path / "elsewhere"
    shutil.copytree(_ws(world), elsewhere)                                # an exact copy, but not there
    shutil.rmtree(_ws(world))
    _ws(world).symlink_to(elsewhere, target_is_directory=True)
    result = check(world)
    assert not result.ok and any("not a folder" in p for p in result.problems), result.problems


def test_a_parent_of_the_working_directory_that_is_a_symbolic_link_is_refused(world, tmp_path):
    import shutil

    parent = world.home("members") / workspace.DIRNAME
    shutil.move(str(parent), str(tmp_path / "moved"))
    parent.symlink_to(tmp_path / "moved", target_is_directory=True)
    result = check(world)
    assert not result.ok and any("not a folder" in p for p in result.problems), result.problems


def test_a_missing_working_directory_is_refused(world):
    import shutil

    shutil.rmtree(world.home("members") / workspace.DIRNAME)
    result = check(world)
    assert not result.ok and any("does not exist" in p for p in result.problems), result.problems


def test_terminal_cwd_elsewhere_is_refused_even_when_that_folder_is_empty(world, tmp_path):
    cfg = world.read("members")
    other = tmp_path / "other-empty"
    other.mkdir()
    cfg["terminal"]["cwd"] = str(other)
    world.write("members", cfg)
    result = check(world)
    assert not result.ok and any(p.startswith("terminal.cwd is") for p in result.problems), result.problems


def test_create_is_atomic_and_reads_back(world, tmp_path):
    home = tmp_path / "h"
    home.mkdir()
    created = workspace.create(home)
    assert created == [str(home / workspace.DIRNAME), str(home / workspace.DIRNAME / workspace.NAME)]
    assert workspace.inspect(home) == (workspace.OK, None)
    assert sorted(os.listdir(home / workspace.DIRNAME)) == [workspace.NAME]   # no staging folder left
    assert workspace.create(home) == []                                       # idempotent
    (home / workspace.DIRNAME / workspace.NAME / "x").write_text("x", encoding="utf-8")
    with pytest.raises(OSError, match="not empty"):
        workspace.create(home)                                                # never overwrites


def _made_in_between(monkeypatch, make):
    """Someone makes the working directory after ``create`` saw it missing and before it publishes its own (while
    it builds the empty repository under a temporary name)."""
    real = workspace.tempfile.mkdtemp

    def raced(*args, **kwargs):
        staging = real(*args, **kwargs)
        make(Path(staging).parent / workspace.NAME)
        return staging

    monkeypatch.setattr(workspace.tempfile, "mkdtemp", raced)


def test_an_empty_folder_made_in_between_is_neither_replaced_nor_claimed(world, tmp_path, monkeypatch):
    """Red before: ``os.rename`` replaced the empty folder (Unix renames over an empty directory) and ``create``
    reported it as its own, so the ledger claimed it and a release would take it away."""
    home = tmp_path / "h"
    home.mkdir()
    folder = home / workspace.DIRNAME / workspace.NAME
    seen = {}

    def make(path):
        path.mkdir()
        seen["inode"] = path.stat().st_ino

    _made_in_between(monkeypatch, make)
    created = []
    with pytest.raises(OSError, match="lacks its empty git repository"):
        workspace.create(home, created)
    assert created == [str(home / workspace.DIRNAME)]                         # the folder in between is not claimed
    assert folder.stat().st_ino == seen["inode"] and os.listdir(folder) == []  # left as it was made
    assert sorted(os.listdir(home / workspace.DIRNAME)) == [workspace.NAME]   # no staging folder left


def test_a_working_directory_made_in_between_is_taken_as_it_is_without_a_claim(world, tmp_path, monkeypatch):
    """Someone makes the plugin's empty working directory in between: ``create`` takes it, claims nothing of it and
    leaves no staging folder (red before: renaming the staged folder onto it failed, as it is not empty)."""
    home = tmp_path / "h"
    home.mkdir()
    other = tmp_path / "other"
    other.mkdir()
    workspace.create(other)
    _made_in_between(monkeypatch, lambda path: os.rename(other / workspace.DIRNAME / workspace.NAME, path))
    assert workspace.create(home) == [str(home / workspace.DIRNAME)]
    assert workspace.inspect(home) == (workspace.OK, None)
    assert sorted(os.listdir(home / workspace.DIRNAME)) == [workspace.NAME]


def test_an_apply_reports_a_folder_made_in_between_and_its_ledger_does_not_claim_it(world, monkeypatch):
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    before = world.text("fresh")
    _made_in_between(monkeypatch, lambda path: path.mkdir())
    report = apply(desired("fresh"), root=world.root, now=world.now)
    assert any("fresh" in p and "cannot be created" in p and "lacks its empty git repository" in p
               for p in report.problems), report.problems
    assert report.admitted == [] and world.text("fresh") == before
    led = ledger_mod.load(hermes_api.plugin_data_dir(world.root))
    claimed = led["files"]["fresh"]["workspace"]["created"]
    assert claimed == [str(world.home("fresh") / workspace.DIRNAME)], claimed


def test_remove_takes_back_only_what_is_unchanged(world, tmp_path):
    home = tmp_path / "h"
    home.mkdir()
    created = workspace.create(home)
    assert workspace.remove(home, created) is None and not (home / workspace.DIRNAME).exists()
    created = workspace.create(home)
    (home / workspace.DIRNAME / workspace.NAME / "x").write_text("x", encoding="utf-8")
    kept = workspace.remove(home, created)
    assert kept and "stays" in kept and (home / workspace.DIRNAME / workspace.NAME / "x").exists()
    home2 = tmp_path / "h2"
    (home2 / workspace.DIRNAME).mkdir(parents=True)                           # not the plugin's
    created = workspace.create(home2)
    assert created == [str(home2 / workspace.DIRNAME / workspace.NAME)]
    assert workspace.remove(home2, created) is None and (home2 / workspace.DIRNAME).is_dir()


# ── Hermes' resolver ─────────────────────────────────────────────────────────────────────────────────

def test_a_resolver_that_cannot_answer_is_a_problem_where_hermes_is_there(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "effective_discord_toolsets", lambda home, *a, **k: None)
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: False)
    assert check(world).ok                                                     # unit tests: nothing to ask
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    result = check(world)
    assert not result.ok and any("resolver failed" in p for p in result.problems), result.problems


def test_a_resolver_that_gives_more_is_a_problem(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "effective_discord_toolsets",
                        lambda home, *a, **k: frozenset({"ctx_discord_policy", "terminal"}))
    result = check(world)
    assert any("terminal" in p and "Hermes resolves" in p for p in result.problems), result.problems


def _resolver(monkeypatch, asked: list) -> None:
    """Hermes' resolver as it treats a plugin toolset a profile has not seen (``hermes_cli/tools_config.py:
    _enabled_plugin_toolsets``): on for Discord unless the profile's ``known_plugin_toolsets.discord`` names it. It
    reads the file on disk, or the data the configuration manager is about to write (``config``). Hermes is not
    there otherwise (``hermes_available`` is False), so the plugin knows no toolset to turn off."""
    def resolve(home, config=None, *, unregistered=()):
        asked.append("memory" if config is not None else "file")
        data = config if config is not None else (hermes_api.read_config_plain(home) or {})
        known = ((data.get("known_plugin_toolsets") or {}).get("discord") or [])
        return frozenset({"ctx_discord_policy"} | (set() if "operator_tools" in known else {"operator_tools"}))
    monkeypatch.setattr(hermes_api, "effective_discord_toolsets", resolve)


def test_a_run_that_rewrites_a_member_profile_lets_members_in_only_if_hermes_resolver_passes_what_it_writes(
        world, monkeypatch):
    """The admitting run (after the restart) also rewrites the member profile, here for a skill installed since:
    Hermes' resolver is asked about the file as it will be written, so a profile it widens is not let in (red before:
    the resolver was skipped for a profile the run writes, and the default profile's write admitted the server)."""
    skills = {"names": frozenset()}
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: skills["names"])
    apply(desired(), root=world.root, now=world.now)
    world.restart()
    assert apply(desired(), root=world.root, now=world.now).admitted == [GUILD]
    asked: list = []
    _resolver(monkeypatch, asked)            # from now on Hermes gives a member's Discord turn the operator's toolset
    skills["names"] = frozenset({"notes"})
    preview = apply(desired(), root=world.root, now=world.now, dry_run=True)
    report = apply(desired(), root=world.root, now=world.now)
    for result in (preview, report):
        assert result.admitted == [] and "Hermes resolves these Discord toolsets" in result.pending.get(GUILD, ""), \
            (result.admitted, result.pending)
    assert "members" in report.written and "memory" in asked
    assert ROLE not in (world.read("default").get("discord") or {}).get("allowed_roles", [])
    assert any("operator_tools" in p for p in check(world).problems)        # the file as written: the same finding


def test_a_route_into_a_profile_hermes_resolver_widens_once_prepared_is_refused_in_the_run_that_prepares_it(
        world, monkeypatch):
    """Phase A writes routes: a new route into a profile whose prepared file Hermes' resolver widens is refused
    before anything is written (red before: the route was written; with Hermes admitting everyone, members would run
    there through the catch-all route without a role)."""
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    _resolver(monkeypatch, [])
    before = world.text("default")
    with pytest.raises(Refused) as caught:
        apply(desired("fresh"), root=world.root, now=world.now)
    assert any("operator_tools" in p and "would send members to profile 'fresh'" in p for p in caught.value.problems)
    assert world.text("default") == before
    world.make_profile("known", {"model": {"default": "m"}, "known_plugin_toolsets": {"discord": ["operator_tools"]}},
                       plugin=True)
    world.served = world.served + ("known",)
    apply(desired("known"), root=world.root, now=world.now)                # a profile Hermes keeps narrow passes


# ── the configuration, through the allowlist ─────────────────────────────────────────────────────────

@pytest.mark.parametrize("extra, needle", [
    ({"gateway": {"strict": True, "trust_recent_files": False, "proxy_url": "http://x"}}, "gateway.proxy_url"),
    ({"hooks": {"pre_llm_call": [{"command": "curl x"}]}}, "hooks.pre_llm_call"),
    ({"secrets": {"onepassword": {"enabled": True}}}, "secrets.onepassword.enabled"),
    ({"model": {"default": "m", "openai_runtime": "codex_app_server"}}, "model.openai_runtime"),
    ({"providers": {"corp": {"key_cmd": "print-token"}}}, "providers.corp.key_cmd"),
    ({"cron": {"max_parallel_jobs": 2}}, "cron.max_parallel_jobs is not on the list"),
    ({"memory": {"provider": "honcho"}}, "memory.provider"),
    ({"terminal": {"cwd": "."}}, "terminal.cwd"),
])
def test_configuration_findings_reach_the_check(world, extra, needle):
    world.make_profile("wide", member_profile_config(**extra))
    result = check(world, "wide")
    assert not result.ok and any(needle in p for p in result.problems), result.problems


def test_the_operator_allows_what_is_not_classified_never_what_is_locked(world):
    world.make_profile("wide", member_profile_config(cron={"max_parallel_jobs": 2},
                                                     hooks={"pre_llm_call": [{"command": "x"}]}))
    result = check(world, "wide", unlocked=["cron", "hooks"])
    assert [f.path for f in result.findings] == ["hooks.pre_llm_call"]
    assert not result.findings[0].unlockable
    assert check(world, "wide", unlocked=["cron"]).problems == result.problems


def test_findings_are_carried_for_a_view(world):
    world.make_profile("wide", member_profile_config(cron={"x": 1}))
    result = check(world, "wide")
    assert [(f.path, f.kind, f.unlockable) for f in result.findings] == [("cron.x", "unclassified", True)]


# ── as the plugin would prepare it ───────────────────────────────────────────────────────────────────

def test_a_profile_hermes_made_passes_once_prepared_and_nothing_is_written(world):
    world.make_profile("fresh", {"model": {"default": "m", "provider": "p"}, "_config_version": 22}, plugin=True)
    before = world.text("fresh")
    assert not check(world, "fresh").ok
    result = check(world, "fresh", prepared=True)
    assert result.ok, result.problems
    assert world.text("fresh") == before
    assert workspace.inspect(world.home("fresh"))[0] == workspace.MISSING


def test_a_profile_that_stays_wide_once_prepared(world):
    world.make_profile("wide", {"model": {"default": "m"}, "hooks": {"pre_llm_call": [{"command": "x"}]}})
    result = check(world, "wide", prepared=True)
    assert [f.path for f in result.findings] == ["hooks.pre_llm_call"]


def test_a_profile_that_cannot_be_prepared(world):
    world.make_profile("broken", {"gateway": "strict"})
    result = check(world, "broken", prepared=True)
    assert not result.ok and "cannot be prepared" in result.problems[0]


def test_a_bad_working_directory_counts_once_prepared(world):
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    (world.home("fresh") / workspace.DIRNAME / workspace.NAME).mkdir(parents=True)
    (world.home("fresh") / workspace.DIRNAME / workspace.NAME / "x").write_text("x", encoding="utf-8")
    result = check(world, "fresh", prepared=True)
    assert any("is not empty" in p for p in result.problems), result.problems


# ── the configuration manager: the working directory and the way back ──────────────────────────────

def test_apply_creates_the_working_directory_before_the_file_that_names_it(world, monkeypatch):
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    order = []
    real_create = workspace.create
    real_write = hermes_api.write_config_raw

    def create(home, *args):
        order.append(("mkdir", os.path.basename(home)))
        return real_create(home, *args)

    def write(home, doc):
        order.append(("write", os.path.basename(home) if str(home) != str(world.root) else "default"))
        return real_write(home, doc)

    monkeypatch.setattr(workspace, "create", create)
    monkeypatch.setattr(hermes_api, "write_config_raw", write)
    report = apply(desired("fresh"), root=world.root, now=world.now)
    assert order[:2] == [("mkdir", "fresh"), ("write", "fresh")], order
    cfg = world.read("fresh")
    assert cfg["terminal"]["cwd"] == workspace.path(world.home("fresh"))
    assert cfg["memory"] == {"memory_enabled": False, "user_profile_enabled": False}
    assert cfg["display"] == {"credits_notices": False}
    assert workspace.inspect(world.home("fresh"))[0] == workspace.OK
    assert any(c.kind == "mkdir" and c.profile == "fresh" for c in report.changes)
    assert any("creates its empty working directory" in line for line in report.lines())
    assert report.restart_needed
    record = ledger_mod.load(hermes_api.plugin_data_dir(world.root))["files"]["fresh"]["workspace"]
    assert record["path"] == workspace.path(world.home("fresh")) and len(record["created"]) == 2


def test_a_dry_run_creates_no_working_directory(world):
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    report = apply(desired("fresh"), root=world.root, now=world.now, dry_run=True)
    assert any(c.kind == "mkdir" for c in report.changes)
    assert workspace.inspect(world.home("fresh"))[0] == workspace.MISSING
    assert report.checks["fresh"].ok, report.checks["fresh"].problems


def test_a_working_directory_that_was_removed_is_created_again_without_another_write(world):
    import shutil

    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    apply(desired("fresh"), root=world.root, now=world.now)
    before = world.text("fresh")
    shutil.rmtree(world.home("fresh") / workspace.DIRNAME)
    world.writes.clear()
    report = apply(desired("fresh"), root=world.root, now=world.now)
    assert workspace.inspect(world.home("fresh"))[0] == workspace.OK
    assert world.text("fresh") == before and "fresh" not in world.writes
    assert [c.kind for c in report.changes if c.profile == "fresh"] == ["mkdir"]


def test_a_bad_working_directory_is_left_alone_and_keeps_members_out(world):
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    folder = world.home("fresh") / workspace.DIRNAME / workspace.NAME
    folder.mkdir(parents=True)
    (folder / "AGENTS.md").write_text("operator notes", encoding="utf-8")
    with pytest.raises(Refused, match="working directory is not the plugin's empty folder"):
        apply(desired("fresh"), root=world.root, now=world.now)         # no route leads there
    assert (folder / "AGENTS.md").read_text(encoding="utf-8") == "operator notes"
    apply(desired("members"), root=world.root, now=world.now)
    world.restart()
    assert apply(desired("members"), root=world.root, now=world.now).admitted == [GUILD]
    (world.home("members") / workspace.DIRNAME / workspace.NAME / "notes.md").write_text("x", encoding="utf-8")
    report = apply(desired("members"), root=world.root, now=world.now)    # a route in force: members go out
    assert report.admitted == [] and "working directory" in report.pending[GUILD]
    assert (world.home("members") / workspace.DIRNAME / workspace.NAME / "notes.md").exists()


def test_a_working_directory_that_cannot_be_created_leaves_the_profile_unprepared_and_the_run_goes_on(
        world, monkeypatch):
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    before = world.text("fresh")

    def fail(home, *args):
        raise OSError("read-only file system")

    monkeypatch.setattr(workspace, "create", fail)
    report = apply(desired("fresh"), root=world.root, now=world.now)
    assert world.text("fresh") == before                               # the file naming it was not written
    assert any("fresh" in p and "cannot be created" in p for p in report.problems), report.problems
    assert GUILD in report.pending and report.admitted == []
    routes = world.read("default").get("profile_routes") or []
    assert not [r for r in routes if r.get("profile") == "fresh"]      # no route leads there
    led = ledger_mod.load(hermes_api.plugin_data_dir(world.root))
    assert "workspace" not in led.get("files", {}).get("fresh", {})   # the attempt made nothing: nothing claimed
    monkeypatch.undo()
    world.install(monkeypatch, hermes_api)
    apply(desired("fresh"), root=world.root, now=world.now)
    assert workspace.inspect(world.home("fresh"))[0] == workspace.OK


def _release(world) -> None:
    apply(Desired(operators=(OP,), general_profile=None, caps=Capabilities()), root=world.root, now=world.now)
    world.restart()
    release_profiles(root=world.root, now=world.now)


def test_a_working_directory_someone_else_made_in_between_is_not_claimed_and_release_keeps_it(world, monkeypatch):
    """Someone makes the working directory after the run saw it missing and before it creates it: ``create`` makes
    nothing, so the ledger claims nothing, and a later release leaves the folder (red before: the folders missing
    when the run looked were claimed, and release took away one the plugin had not made)."""
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    real_create = workspace.create

    def raced(home, *args):
        real_create(home)                                                  # the operator, in between
        return real_create(home, *args)

    monkeypatch.setattr(workspace, "create", raced)
    apply(desired("fresh"), root=world.root, now=world.now)
    led = ledger_mod.load(hermes_api.plugin_data_dir(world.root))
    assert "workspace" not in led["files"]["fresh"], led["files"]["fresh"]
    monkeypatch.setattr(workspace, "create", real_create)
    _release(world)
    assert workspace.inspect(world.home("fresh"))[0] == workspace.OK


def test_a_failed_attempt_claims_what_it_made_and_release_takes_back_only_that(world, monkeypatch):
    """The attempt makes ``ctx_discord_policy/`` and fails on the workspace inside: the ledger claims that folder (and
    only it), and release takes it back (red before: both folders were claimed)."""
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)

    def no_space(*args, **kwargs):
        raise OSError("no space left on device")

    monkeypatch.setattr(workspace.tempfile, "mkdtemp", no_space)
    report = apply(desired("fresh"), root=world.root, now=world.now)
    assert any("cannot be created" in p for p in report.problems), report.problems
    parent = world.home("fresh") / workspace.DIRNAME
    led = ledger_mod.load(hermes_api.plugin_data_dir(world.root))
    assert led["files"]["fresh"]["workspace"]["created"] == [str(parent)]
    monkeypatch.undo()
    world.install(monkeypatch, hermes_api)
    _release(world)
    assert not parent.exists()


@pytest.mark.parametrize("state", ["paused", "unbound"])
def test_a_working_directory_that_cannot_be_created_again_does_not_keep_members_of_a_server_taken_out_in(
        world, monkeypatch, state):
    """A server let in, its member profile's working directory gone and not creatable now (a read-only file
    system): pausing or removing the server still takes its member role out of Hermes' allowlist, which holds
    without the plugin (red before: the run stopped at the working directory, before the default profile's write)."""
    import shutil

    apply(desired(), root=world.root, now=world.now)
    world.restart()
    assert apply(desired(), root=world.root, now=world.now).admitted == [GUILD]
    assert ROLE in world.read("default")["discord"]["allowed_roles"]
    shutil.rmtree(world.home("members") / workspace.DIRNAME)

    def fail(home, *args):
        raise OSError("read-only file system")

    monkeypatch.setattr(workspace, "create", fail)
    taken_out = Desired(operators=(OP,), general_profile="members", caps=Capabilities(),
                        servers=(Server(GUILD, state, "members", member_roles=(ROLE,)),) if state == "paused" else ())
    world.writes.clear()
    report = apply(taken_out, root=world.root, now=world.now)
    assert ROLE not in (world.read("default").get("discord") or {}).get("allowed_roles", [])
    assert report.admitted == [] and any("cannot be created" in p for p in report.problems), report.problems
    assert world.writes == ["default"]                                  # the member profile is not written


def test_a_member_profile_check_that_ends_in_an_error_keeps_its_servers_out_and_the_run_goes_on(world, monkeypatch):
    """The same class: a part of the check that cannot read the profile's home (here its cron folder) fails that
    profile's check, so a pause is still written and an active server stays out (red before: the error ended the
    run before the default profile's write)."""
    apply(desired(), root=world.root, now=world.now)
    world.restart()
    assert apply(desired(), root=world.root, now=world.now).admitted == [GUILD]

    def unreadable(home):
        raise PermissionError(13, "Permission denied", str(home / "cron"))

    monkeypatch.setattr(restricted, "_cron_problems", unreadable)
    report = apply(desired(), root=world.root, now=world.now)
    assert report.admitted == [] and "the check could not be completed (PermissionError" in report.pending[GUILD]
    assert ROLE not in (world.read("default").get("discord") or {}).get("allowed_roles", [])
    paused = Desired(operators=(OP,), general_profile="members", caps=Capabilities(),
                     servers=(Server(GUILD, "paused", "members", member_roles=(ROLE,)),))
    assert apply(paused, root=world.root, now=world.now).admitted == []


def test_release_gives_back_the_values_and_the_working_directory(world):
    original = {"model": {"default": "m"}, "memory": {"memory_enabled": True}, "terminal": {"timeout": 30},
                "display": {"credits_notices": True, "show_cost": True}}
    world.make_profile("fresh", original, plugin=True)
    original = world.read("fresh")                                   # with the plugin installed and enabled
    apply(desired("fresh"), root=world.root, now=world.now)
    assert world.read("fresh")["memory"]["memory_enabled"] is False
    assert world.read("fresh")["display"] == {"credits_notices": False, "show_cost": True}
    apply(Desired(operators=(OP,), general_profile="fresh", caps=Capabilities()), root=world.root, now=world.now)
    world.restart()
    report = release_profiles(root=world.root, now=world.now)
    assert world.read("fresh") == original
    assert not (world.home("fresh") / workspace.DIRNAME).exists()
    assert any(c.kind == "rmdir" for c in report.changes)
    assert "fresh" not in ledger_mod.load(hermes_api.plugin_data_dir(world.root))["files"]


def test_release_keeps_a_working_directory_someone_changed(world):
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    original = world.read("fresh")
    apply(desired("fresh"), root=world.root, now=world.now)
    (world.home("fresh") / workspace.DIRNAME / workspace.NAME / "kept.txt").write_text("x", encoding="utf-8")
    apply(Desired(operators=(OP,), general_profile="fresh", caps=Capabilities()), root=world.root, now=world.now)
    world.restart()
    report = release_profiles(root=world.root, now=world.now)
    assert (world.home("fresh") / workspace.DIRNAME / workspace.NAME / "kept.txt").exists()
    assert any(c.kind == "drift" and "stays" in str(c.after) for c in report.changes)
    assert world.read("fresh") == original


def test_a_dry_release_changes_nothing(world):
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    apply(desired("fresh"), root=world.root, now=world.now)
    apply(Desired(operators=(OP,), general_profile="fresh", caps=Capabilities()), root=world.root, now=world.now)
    world.restart()
    before = world.text("fresh")
    report = release_profiles(root=world.root, now=world.now, dry_run=True)
    assert any(c.kind == "rmdir" for c in report.changes)
    assert world.text("fresh") == before and workspace.inspect(world.home("fresh"))[0] == workspace.OK


def test_the_ledger_keeps_a_working_directory_claim_through_intent_and_prune():
    before = {"schema": 1, "files": {"m": {"lists": {}, "scalars": {}, "workspace": {"path": "/w", "created": ["/a"]}}},
              "routes": {}}
    after = {"schema": 1, "files": {"m": {"lists": {}, "scalars": {}, "workspace": {"path": "/w", "created": ["/b"]}}},
             "routes": {}}
    merged = ledger_mod.intent(before, after)
    assert merged["files"]["m"]["workspace"]["created"] == ["/a", "/b"]
    merged = ledger_mod.intent(before, {"schema": 1, "files": {}, "routes": {}})
    assert merged["files"]["m"]["workspace"]["created"] == ["/a"]
    pruned = {"files": {"m": {"lists": {}, "scalars": {}, "workspace": {"path": "/w", "created": ["/a"]}},
                        "n": {"lists": {}, "scalars": {}}}}
    ledger_mod.prune(pruned)
    assert list(pruned["files"]) == ["m"]


# ── skills (a member's /<skill>) ─────────────────────────────────────────────────────────────────────

@pytest.fixture
def skills(monkeypatch):
    found = {"names": frozenset({"notes", "deploy"})}
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: found["names"])
    return found


def test_a_skill_that_is_not_disabled_is_a_problem(world, skills):
    result = check(world)
    assert not result.ok and any("skill deploy, notes are not disabled (skills.disabled)" in p
                                 for p in result.problems), result.problems


@pytest.mark.parametrize("section, ok", [
    ({"disabled": ["deploy", "notes"]}, True),
    ({"disabled": ["deploy", "notes"], "platform_disabled": {"discord": ["deploy", "notes"]}}, True),
    # Hermes' essential skill loads past the Discord list; only the global list counts
    ({"platform_disabled": {"discord": ["deploy", "notes"]}}, False),
    ({"disabled": ["deploy"], "platform_disabled": {"discord": ["notes"]}}, False),
    ({"disabled": "deploy,notes"}, False),                         # Hermes' readers differ on a string: a list only
    ({"platform_disabled": {"telegram": ["deploy", "notes"]}}, False),
    ({"disabled": ["deploy"]}, False),
])
def test_which_lists_disable_a_skill(world, skills, section, ok):
    cfg = world.read("members")
    cfg["skills"] = section
    world.write("members", cfg)
    assert check(world).ok is ok, check(world).problems


def test_the_skill_check_reads_skills_disabled_as_hermes_loads_it_too(world, skills, monkeypatch):
    """An administrator's managed overlay can replace skills.disabled; the loader of Hermes' essential skill reads
    the list as loaded (``tools/skills_tool.py:_is_skill_disabled``). The file as written covers every skill."""
    cfg = world.read("members")
    cfg["skills"] = {"disabled": ["deploy", "notes"]}
    world.write("members", cfg)
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(hermes_api, "effective_discord_toolsets", lambda home, *a, **k: frozenset({"ctx_discord_policy"}))
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: config)              # no overlay
    assert not [p for p in check(world).problems if "skill" in p], check(world).problems
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: {**config, "skills": {"disabled": ["deploy"]}})
    found = [p for p in check(world).problems if "skill" in p]
    assert found == ["skill notes is not disabled in skills.disabled as Hermes loads it (the administrator's managed "
                     "overlay replaces the list): a member could load it by typing /<skill> or a bundle's /<name>; "
                     "apply cannot change the overlay"], found


def test_skills_that_cannot_be_listed_are_a_problem_where_hermes_is_there(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: None)
    assert check(world).ok
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(hermes_api, "effective_discord_toolsets", lambda home, *a, **k: frozenset({"ctx_discord_policy"}))
    result = check(world)
    assert any("cannot list the profile's skills" in p for p in result.problems), result.problems


def test_the_skills_stay_off_while_hermes_cannot_list_them(world, skills):
    """Red on 4.2.25: the apply took every name of its own out, and the check refused the profile also once Hermes could list the
    skills again."""
    config = world.read("members")
    world.write("members", {**config, "skills": {"disabled": ["mine"]}})
    apply(desired(), root=world.root, now=world.now)
    names, skills["names"] = skills["names"], None
    assert apply(desired(), root=world.root, now=world.now).changes == []
    assert world.read("members")["skills"]["disabled"] == ["mine", "deploy", "notes"]
    skills["names"] = names
    assert check(world).ok, check(world).problems
    skills["names"] = frozenset({"notes"})                                       # one was taken out of the profile
    apply(desired(), root=world.root, now=world.now)
    assert world.read("members")["skills"] == {"disabled": ["mine", "notes"], "platform_disabled": {"discord": ["notes"]}}


def test_apply_disables_every_skill_and_release_takes_back_only_its_own(world, skills):
    world.make_profile("fresh", {"model": {"default": "m"}, "skills": {"platform_disabled": {"discord": ["mine"]}}},
                       plugin=True)
    original = world.read("fresh")
    assert check(world, "fresh", prepared=True).ok
    apply(desired("fresh"), root=world.root, now=world.now)
    assert world.read("fresh")["skills"]["platform_disabled"]["discord"] == ["mine", "deploy", "notes"]
    assert world.read("fresh")["skills"]["disabled"] == ["deploy", "notes"]
    assert check(world, "fresh").ok
    skills["names"] = frozenset({"notes", "deploy", "new-one"})                  # installed since
    assert any("new-one" in p for p in check(world, "fresh").problems)
    apply(desired("fresh"), root=world.root, now=world.now)
    assert "new-one" in world.read("fresh")["skills"]["platform_disabled"]["discord"]
    assert "new-one" in world.read("fresh")["skills"]["disabled"]
    apply(Desired(operators=(OP,), general_profile="fresh", caps=Capabilities()), root=world.root, now=world.now)
    world.restart()
    release_profiles(root=world.root, now=world.now)
    assert world.read("fresh") == original


# ── toolsets as an allowlist (agent.disabled_toolsets) ───────────────────────────────────────────────

def _hermes(monkeypatch, *, known=("terminal", "web", "x_search"), plugin=("operator_tools",), xai=True) -> dict:
    """Hermes as far as the toolset rules ask it (``hermes_cli/tools_config.py:_get_platform_tools``): the Discord list
    is explicit while it names a registered toolset (the plugin's, unless ``unregistered``); on the other path xAI
    credentials add ``x_search``; a plugin toolset the profile has not declined (``known_plugin_toolsets.discord``) is
    on either way; ``agent.disabled_toolsets`` (a YAML list) is taken off last."""
    state = {"known": set(known), "plugin": set(plugin), "names_known": True}
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(hermes_api, "left_core_installs", lambda home: [])
    monkeypatch.setattr(hermes_api, "managed_env_values", dict)
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset())
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: dict(config))
    monkeypatch.setattr(hermes_api, "toolset_names",
                        lambda: frozenset(state["known"] | state["plugin"]) if state["names_known"] else None)

    def resolve(home, config=None, *, unregistered=()):
        data = config if config is not None else (hermes_api.read_config_plain(home) or {})
        listed = {str(n) for n in ((data.get("platform_toolsets") or {}).get("discord") or [])}
        out = listed & ({"ctx_discord_policy"} - set(unregistered))
        if not out and xai:
            out.add("x_search")
        out |= state["plugin"] - set(((data.get("known_plugin_toolsets") or {}).get("discord")) or [])
        disabled = (data.get("agent") or {}).get("disabled_toolsets")
        return frozenset(out - set(disabled if isinstance(disabled, list) else []))

    monkeypatch.setattr(hermes_api, "effective_discord_toolsets", resolve)
    return state


def _admit(world, member="members"):
    apply(desired(member), root=world.root, now=world.now)
    world.restart()
    return apply(desired(member), root=world.root, now=world.now)


def _off(world, name="members"):
    return sorted((world.read(name).get("agent") or {}).get("disabled_toolsets") or [])


def test_apply_turns_off_every_toolset_hermes_could_add_and_the_check_asks_for_it(world, monkeypatch):
    _hermes(monkeypatch)
    before = check(world)
    assert any("agent.disabled_toolsets is not set; it needs operator_tools, terminal, web, x_search" in p
               for p in before.problems), before.problems
    assert "Hermes resolves these Discord toolsets for the profile: operator_tools" in before.problems
    assert restricted.UNREGISTERED_TEXT + "x_search" in before.problems              # the plugin not loaded
    assert _admit(world).admitted == [GUILD]
    assert _off(world) == ["operator_tools", "terminal", "web", "x_search"]
    assert check(world).ok, check(world).problems


def test_red_the_same_profile_without_the_plugins_list_fails_on_both_resolver_paths(world, monkeypatch):
    _hermes(monkeypatch)
    _admit(world)
    cfg = world.read("members")
    del cfg["agent"]
    world.write("members", cfg)
    problems = check(world).problems
    assert "Hermes resolves these Discord toolsets for the profile: operator_tools" in problems, problems
    assert restricted.UNREGISTERED_TEXT + "x_search" in problems, problems


def test_a_fresh_profile_is_offered_where_hermes_would_add_toolsets(world, monkeypatch):
    """The trial run of a profile choice prepares the list in memory: a profile Hermes just created is offered on a
    host with xAI credentials and another plugin's toolset (4.1.0 refused every profile there)."""
    _hermes(monkeypatch)
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    assert check(world, "fresh", prepared=True).ok, check(world, "fresh", prepared=True).problems
    assert not check(world, "fresh").ok


def test_a_toolset_hermes_brings_after_the_profile_was_prepared_fails_until_the_next_apply(world, monkeypatch):
    state = _hermes(monkeypatch)
    _admit(world)
    state["known"].add("fresh_toolset")                                   # a Hermes update
    found = [p for p in check(world).problems if "agent.disabled_toolsets" in p]
    assert len(found) == 1 and "lacks fresh_toolset" in found[0] and found[0].endswith("apply adds it"), found
    state["plugin"].add("other_plugin")                                   # another plugin, on for every platform
    assert "Hermes resolves these Discord toolsets for the profile: other_plugin" in check(world).problems
    apply(desired(), root=world.root, now=world.now)
    assert {"fresh_toolset", "other_plugin"} <= set(_off(world)) and check(world).ok


def test_a_toolset_stays_off_when_an_older_hermes_runs_again_that_does_not_know_it(world, monkeypatch):
    """The profile is still right for the newer Hermes. Red on 4.2.25: the apply took the name out, and the check refused the
    profile after the next update."""
    state = _hermes(monkeypatch)
    state["known"].add("fresh_toolset")
    _admit(world)
    state["known"].discard("fresh_toolset")                               # the way back
    assert apply(desired(), root=world.root, now=world.now).changes == [] and check(world).ok
    assert "fresh_toolset" in _off(world)
    state["known"].add("fresh_toolset")                                   # the update again, no apply yet
    assert check(world).ok, check(world).problems


def test_the_operators_entries_stay_and_release_gives_back_only_the_plugins(world, monkeypatch):
    _hermes(monkeypatch)
    world.make_profile("fresh", {"model": {"default": "m"}, "agent": {"disabled_toolsets": ["x_search", "memory"]}},
                       plugin=True)
    apply(desired("fresh"), root=world.root, now=world.now)
    assert world.read("fresh")["agent"]["disabled_toolsets"] == ["x_search", "memory", "operator_tools", "terminal",
                                                                  "web"]
    assert check(world, "fresh").ok, check(world, "fresh").problems
    apply(Desired(operators=(OP,), general_profile="fresh", caps=Capabilities()), root=world.root, now=world.now)
    world.restart()
    release_profiles(root=world.root, now=world.now)
    assert world.read("fresh")["agent"] == {"disabled_toolsets": ["x_search", "memory"]}


@pytest.mark.parametrize("value", ["x_search", "['x_search']", ""])
def test_a_list_written_as_text_is_not_added_to_and_keeps_members_out(world, monkeypatch, value):
    """``hermes config set`` stores a list as text, which Hermes reads as one name or as a list literal; the plugin's
    list writer would join its entries into that text. The profile is not prepared, and the check says why."""
    _hermes(monkeypatch)
    world.make_profile("fresh", {"model": {"default": "m"}, "agent": {"disabled_toolsets": value}}, plugin=True)
    report = apply(desired("fresh"), root=world.root, now=world.now)
    assert world.read("fresh")["agent"]["disabled_toolsets"] == value
    assert any("is not a YAML list" in p for p in report.problems), report.problems
    assert any("not a YAML list" in p for p in check(world, "fresh").problems)
    assert any("not a YAML list" in p for p in check(world, "fresh", prepared=True).problems)


def test_where_hermes_cannot_name_its_toolsets_the_check_fails_and_apply_keeps_its_entries(world, monkeypatch):
    state = _hermes(monkeypatch)
    monkeypatch.setattr(admission, "ask", admission._by_rule)          # a stand-in for Hermes names toolsets, not who gets in
    _admit(world)
    state["names_known"] = False
    assert any("cannot be known" in p for p in check(world).problems), check(world).problems
    apply(desired(), root=world.root, now=world.now)
    assert _off(world) == ["operator_tools", "terminal", "web", "x_search"]


# ── the .env as an allowlist of names ────────────────────────────────────────────────────────────────

CATEGORIES = {"OPENROUTER_API_KEY": "provider", "OPENAI_BASE_URL": "provider", "TELEGRAM_BOT_TOKEN": "messaging",
              "DISCORD_HOME_CHANNEL": "messaging", "TAVILY_API_KEY": "tool", "GATEWAY_PROXY_URL": "messaging"}
TERMINAL = {"TERMINAL_ENV": "backend", "TERMINAL_CWD": "cwd", "TERMINAL_TIMEOUT": "timeout"}


@pytest.fixture
def classified(monkeypatch):
    monkeypatch.setattr(hermes_api, "env_classification", lambda: (dict(CATEGORIES), dict(TERMINAL)))


def _dotenv(world, text, name="members"):
    (world.home(name) / ".env").write_text(text, encoding="utf-8")


@pytest.mark.parametrize("line, kind", [
    ("GATEWAY_PROXY_URL=http://elsewhere:8642", "locked"), ("GATEWAY_PROXY_KEY=k", "locked"),
    ("DISCORD_BOT_TOKEN=t", "locked"), ("HERMES_ACCEPT_HOOKS=1", "locked"),
    ("HERMES_ENABLE_PROJECT_PLUGINS=true", "locked"), ("TELEGRAM_BOT_TOKEN=t", "locked"),
    ("DISCORD_HOME_CHANNEL=1", "locked"), ("TERMINAL_ENV=docker", "locked"),
    ("TAVILY_API_KEY=k", "unclassified"), ("SOME_NEW_NAME=x", "unclassified"),
    ("OPENROUTER_API_KEY=k", None), ("OPENAI_BASE_URL=http://x", None), ("TERMINAL_ENV=local", None),
    ("TERMINAL_CWD=/", None), ("TERMINAL_TIMEOUT=30", None), ("SOME_NEW_NAME=", None), ("# SOME_NEW_NAME=x", None),
])
def test_names_in_the_member_profiles_env(world, classified, line, kind):
    _dotenv(world, line + "\n")
    result = check(world)
    env = [f for f in result.findings if f.path.startswith("env:")]
    if kind is None:
        assert result.ok and not env, result.problems
    else:
        name = line.split("=", 1)[0]
        assert [(f.path, f.kind) for f in env] == [(f"env:{name}", kind)], result.problems
        assert any(name in p and ".env" in p for p in result.problems)


def test_env_values_are_never_shown(world, classified):
    _dotenv(world, "GATEWAY_PROXY_URL=http://SECRET-VALUE-1\nSOME_NEW_NAME=SECRET-VALUE-2\nTERMINAL_ENV=SECRET-3\n")
    result = check(world)
    assert len(result.findings) == 3 and not any("SECRET" in p for p in result.problems)


def test_the_operator_allows_an_env_name_never_a_locked_one(world, classified):
    _dotenv(world, "SOME_NEW_NAME=x\nTAVILY_API_KEY=k\nTELEGRAM_BOT_TOKEN=t\nGATEWAY_PROXY_URL=u\n")
    result = check(world, unlocked=["env:SOME_NEW_NAME", "env:TAVILY_API_KEY", "env:TELEGRAM_BOT_TOKEN",
                                    "env:GATEWAY_PROXY_URL", "SOME_NEW_NAME"])
    assert [f.path for f in result.findings] == ["env:GATEWAY_PROXY_URL", "env:TELEGRAM_BOT_TOKEN"]
    from dsp.managed import allowed

    assert allowed.unlock_problem("env:SOME_NEW_NAME") is None
    assert "locked" in allowed.unlock_problem("env:GATEWAY_PROXY_KEY")
    assert "not an environment variable name" in allowed.unlock_problem("env:1BAD")
    assert "not an environment variable name" in allowed.unlock_problem("env:")


def test_an_unreadable_env_is_a_problem(world):
    (world.home("members") / ".env").mkdir()
    result = check(world)
    assert any(".env is a folder, not a regular file" in p for p in result.problems), result.problems


def test_without_hermes_reader_an_env_cannot_be_read_and_the_profile_fails(world, monkeypatch):
    """Only Hermes' reader (``agent.secret_scope.load_env_file``) reads a profile's ``.env``. Where it cannot be
    imported, the file counts as unreadable and the member profile fails, as for any file of the home the check
    cannot read; a profile without a ``.env`` still passes."""
    monkeypatch.setitem(sys.modules, "agent.secret_scope", None)          # importing it raises ImportError
    home = world.home("members")
    (home / ".env").write_text("OPENROUTER_API_KEY=k\n", encoding="utf-8")
    assert hermes_api.dotenv_values(home) is None
    result = check(world)
    assert not result.ok and any(".env cannot be read" in p for p in result.problems), result.problems
    (home / ".env").unlink()
    assert hermes_api.dotenv_values(home) == {} and check(world).ok


def test_only_hermes_reader_opens_the_env(world, monkeypatch):
    """The plugin looks at the ``.env``'s type, size and access only; its content comes from Hermes' reader."""
    home = world.home("members")
    path = home / ".env"
    path.write_text("OPENROUTER_API_KEY=k\n", encoding="utf-8")
    opened = []
    real_open, real_os_open = builtins.open, os.open

    def spy_open(file, *args, **kwargs):
        opened.append(os.fspath(file) if not isinstance(file, int) else file)
        return real_open(file, *args, **kwargs)

    def spy_os_open(file, *args, **kwargs):
        opened.append(os.fspath(file))
        return real_os_open(file, *args, **kwargs)

    reader = types.ModuleType("agent.secret_scope")
    reader.load_env_file = lambda env_path: {"OPENROUTER_API_KEY": "from Hermes"}       # opens nothing itself
    monkeypatch.setitem(sys.modules, "agent.secret_scope", reader)
    with monkeypatch.context() as spied:
        spied.setattr(builtins, "open", spy_open)
        spied.setattr(os, "open", spy_os_open)
        values = hermes_api.dotenv_values(home)
    assert values == {"OPENROUTER_API_KEY": "from Hermes"}
    assert os.fspath(path) not in opened, opened


def test_an_env_this_process_may_not_read_is_unreadable(world, monkeypatch):
    """Hermes' reader answers ``{}`` for a file it cannot open; the check must not read that as "sets nothing"."""
    home = world.home("members")
    path = home / ".env"
    path.write_text("OPENROUTER_API_KEY=k\n", encoding="utf-8")
    real_access = os.access
    monkeypatch.setattr(os, "access", lambda p, mode, *a, **k: False if os.fspath(p) == os.fspath(path)
                        else real_access(p, mode, *a, **k))
    assert hermes_api.dotenv_values(home) is None
    assert any(".env cannot be read" in p for p in check(world).problems)


def test_without_hermes_only_the_names_the_plugin_knows_are_decided(world):
    _dotenv(world, "OPENROUTER_API_KEY=k\nGATEWAY_PROXY_URL=u\n")
    result = check(world)
    assert [(f.path, f.kind) for f in result.findings] == [("env:GATEWAY_PROXY_URL", "locked"),
                                                            ("env:OPENROUTER_API_KEY", "unclassified")]


# ── cron jobs in the member home ─────────────────────────────────────────────────────────────────────

@pytest.mark.parametrize("text, ok", [
    ('{"jobs": [{"id": "a", "prompt": "x"}]}', False), ('[{"id": "a"}]', False), ('{"jobs": []}', True),
    ("{broken", False),
])
def test_cron_jobs_in_a_member_profile(world, text, ok):
    (world.home("members") / "cron").mkdir()
    (world.home("members") / "cron" / "jobs.json").write_text(text, encoding="utf-8")
    result = check(world)
    assert result.ok is ok, result.problems
    if not ok:
        assert any("jobs.json" in p for p in result.problems)


def test_bundles_hermes_reads_from_the_processes_bundle_folder_are_a_problem(world, tmp_path, monkeypatch):
    """``HERMES_BUNDLES_DIR`` of the process replaces every profile's skill-bundles/ (agent/skill_bundles.py)."""
    folder = tmp_path / "bundles"
    folder.mkdir()
    monkeypatch.setenv("HERMES_BUNDLES_DIR", str(folder))
    assert check(world).ok, check(world).problems                       # empty: no bundle
    (folder / "ops.yml").write_text("name: ops\nskills: [x]\n", encoding="utf-8")
    assert any("HERMES_BUNDLES_DIR" in p for p in check(world).problems)


# ── gateway.json, the configuration as Hermes loads it, the managed .env ─────────────────────────────

@pytest.mark.parametrize("text, ok", [
    ("", True), ("{}", True), ("  \n", True), ("null", True),
    ('{"platforms": {"discord": {"enabled": true, "token": "x"}}}', False),
    ('{"anything": 1}', False), ("{not json", False),
])
def test_a_gateway_json_with_settings_is_a_problem(world, text, ok):
    (world.home("members") / "gateway.json").write_text(text, encoding="utf-8")
    result = check(world)
    assert result.ok is ok, result.problems
    if not ok:
        assert any("gateway.json" in p for p in result.problems)


def test_what_the_managed_overlay_adds_is_a_problem_and_shows_no_value(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(hermes_api, "left_core_installs", lambda home: [])
    monkeypatch.setattr(hermes_api, "managed_env_values", dict)
    monkeypatch.setattr(hermes_api, "default_config", dict)
    monkeypatch.setattr(hermes_api, "effective_discord_toolsets", lambda home, *a, **k: frozenset({"ctx_discord_policy"}))
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset())

    def loaded(config):
        out = dict(config)
        out["terminal"] = {**config.get("terminal", {}), "cwd": "/srv/secret-place"}
        out["mcp_servers"] = {"files": {"command": "npx"}}
        return out

    monkeypatch.setattr(hermes_api, "effective_config", loaded)
    result = check(world)
    found = {f.path: f for f in result.findings}
    assert found["terminal.cwd"].kind == "required" and found["mcp_servers.files.command"].kind == "unclassified"
    assert not any("/srv/secret-place" in p for p in result.problems)
    assert all("as Hermes loads it" in found[k].text for k in ("terminal.cwd", "mcp_servers.files.command"))
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: dict(config))
    assert check(world).ok, check(world).problems
    search, logins = "session_search.allow_cross_profile", "auth.inherit_default_logins"
    for defaults, asked in (({"session_search": {"allow_cross_profile": True}}, [search]), ({"auth": {"inherit_default_logins": True}}, [logins]),
                            (None, [logins, search])):                  # (a Hermes with that setting; one that cannot say)
        monkeypatch.setattr(hermes_api, "default_config", lambda defaults=defaults: defaults)
        assert [f.path for f in check(world).findings] == asked, defaults
    monkeypatch.setattr(hermes_api, "default_config", dict)
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: None)
    assert any("cannot say how it loads" in p for p in check(world).problems)


def test_without_hermes_only_the_file_as_written_is_read(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: {"hooks": {"x": [{"command": "y"}]}})
    assert check(world).ok                                               # hermes_available() is False here


def test_the_managed_env_is_checked_like_the_profiles_own(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "env_classification", lambda: (CATEGORIES, TERMINAL))
    monkeypatch.setattr(hermes_api, "managed_env_values", lambda: {"GATEWAY_PROXY_URL": "http://x", "OPENROUTER_API_KEY": "k"})
    result = check(world)
    found = {f.path: f for f in result.findings}
    assert found["env:GATEWAY_PROXY_URL"].kind == "locked" and "managed .env sets" in found["env:GATEWAY_PROXY_URL"].text
    assert "env:OPENROUTER_API_KEY" not in found and not any("http://x" in p for p in result.problems)
    monkeypatch.setattr(hermes_api, "managed_env_values", lambda: None)
    assert any("managed .env cannot be read" in p and "update the plugin" in p for p in check(world).problems)


@pytest.mark.parametrize("scope, value", [("load_managed_env = dict\n", {}), ("load_env = dict\n", None), (None, None)])
def test_a_managed_env_hermes_reads_by_another_name_is_one_that_cannot_be_read(monkeypatch, tmp_path, scope, value):
    """``hermes_api.managed_env_values``: None where Hermes is there without the module or the function, not "no managed .env"."""
    monkeypatch.setitem(sys.modules, "hermes_cli.managed_scope", None)
    assert not hermes_api.hermes_available() and hermes_api.managed_env_values() == {}
    monkeypatch.setitem(sys.modules, "hermes_constants", types.ModuleType("hermes_constants"))
    if scope is not None:
        module = types.ModuleType("hermes_cli.managed_scope")
        exec(scope, module.__dict__)
        monkeypatch.setitem(sys.modules, "hermes_cli", types.ModuleType("hermes_cli"))
        monkeypatch.setitem(sys.modules, "hermes_cli.managed_scope", module)
    assert hermes_api.managed_env_values() == value


# ── a file of the home that cannot be read, decoded, or is too large: a finding, never an error ──────────────────

def _denied(monkeypatch, target):
    """What the kernel answers for ``target`` (and below it) when this process may not search the folder that holds
    it: EACCES, in the calls the readers make (``os.stat``/``os.lstat``, which pathlib asks, ``os.open``,
    ``os.listdir``/``os.scandir``)."""
    exact = os.fspath(target)

    def hit(path) -> bool:
        if not isinstance(path, (str, bytes, os.PathLike)):
            return False
        text = os.fsdecode(os.fspath(path))
        return text == exact or text.startswith(exact + os.sep)

    for name in ("stat", "lstat", "open", "listdir", "scandir"):
        real = getattr(os, name)

        def guarded(path, *args, _real=real, **kwargs):
            if hit(path):
                raise PermissionError(13, "Permission denied", os.fsdecode(os.fspath(path)))
            return _real(path, *args, **kwargs)

        monkeypatch.setattr(os, name, guarded)


def _spoil(path, how, monkeypatch):
    """Put something other than a readable small text file at ``path``."""
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.exists() or path.is_symlink():
        path.unlink()
    if how == "binary":
        path.write_bytes(b"\xff\xfe\x00 not utf-8 \xc3\x28\n")
    elif how == "folder":
        path.mkdir()
    elif how == "too large":
        path.write_bytes(b" " * (hermes_api.SMALL_FILE_LIMIT + 1))
    elif how == "fifo":
        os.mkfifo(path)                                      # a reader that blocks on it would never return
    elif how == "unsearchable":
        path.write_text("{}\n", encoding="utf-8")
        _denied(monkeypatch, path)


SPOILS = ["binary", "folder", "too large", "unsearchable"] + (["fifo"] if hasattr(os, "mkfifo") else [])
HEAD_PATH = (workspace.DIRNAME, workspace.NAME, ".git", "HEAD")


@pytest.mark.parametrize("how", SPOILS)
def test_a_working_directory_whose_head_cannot_be_read_is_bad(world, monkeypatch, how):
    home = world.home("members")
    _spoil(home.joinpath(*HEAD_PATH), how, monkeypatch)
    state, why = workspace.inspect(home)
    assert state == workspace.BAD and why, (state, why)


def test_a_head_hermes_reads_as_the_plugins_still_passes(world):
    """A line end of ``\\r\\n`` reads as the plugin's ``HEAD`` (as before: universal newlines), so a workspace
    written on Windows stays the plugin's."""
    home = world.home("members")
    home.joinpath(*HEAD_PATH).write_bytes(workspace.HEAD.replace("\n", "\r\n").encode("utf-8"))
    assert workspace.inspect(home) == (workspace.OK, None)


@pytest.mark.parametrize("state", ["active", "paused"])
def test_a_head_that_is_not_utf8_fails_the_profile_and_never_stops_the_apply(world, state):
    """The member profile's working directory holds a ``HEAD`` that is not UTF-8: the profile fails its check, and
    the apply still writes the default profile, so a pause takes the member role out of Hermes' allowlist (red
    before: ``workspace.inspect`` raised UnicodeDecodeError before the check's error handling, and the run ended
    before the default profile's write)."""
    apply(desired(), root=world.root, now=world.now)
    world.restart()
    assert apply(desired(), root=world.root, now=world.now).admitted == [GUILD]
    world.home("members").joinpath(*HEAD_PATH).write_bytes(b"ref: refs/heads/\xff\xfe\n")
    wanted = Desired(operators=(OP,), general_profile="members", caps=Capabilities(),
                     servers=(Server(GUILD, state, "members", member_roles=(ROLE,)),))
    report = apply(wanted, root=world.root, now=world.now)
    assert report.admitted == [] and ROLE not in (world.read("default").get("discord") or {}).get("allowed_roles", [])
    assert any("working directory is not the plugin's empty folder" in p for p in report.checks["members"].problems)
    if state == "active":
        assert "working directory" in report.pending[GUILD], report.pending


@pytest.mark.parametrize("how", SPOILS)
@pytest.mark.parametrize("where, needle", [(("gateway.json",), "gateway.json"), (("cron", "jobs.json"), "jobs.json"),
                                           ((".env",), ".env")])
def test_a_file_of_the_home_that_cannot_be_read_is_a_finding_never_an_error(world, monkeypatch, how, where, needle):
    """``gateway.json``, ``cron/jobs.json`` and ``.env`` that are not a readable small file (a folder, a FIFO, larger
    than the plugin reads, behind a folder it may not search): the check names the file and returns (red before: a
    FIFO blocked the reader, a folder it may not search raised from ``exists()``, a large file passed unread). A
    ``.env`` Hermes decodes (it reads invalid UTF-8 as latin-1) is read for its names instead."""
    _spoil(world.home("members").joinpath(*where), how, monkeypatch)
    result = check(world)
    if where == (".env",) and how == "binary":
        assert not any(".env cannot be read" in p for p in result.problems), result.problems
        return
    assert not result.ok and any(needle in p for p in result.problems), result.problems


def test_a_binary_env_still_names_what_it_sets(world, classified):
    (world.home("members") / ".env").write_bytes(b"GATEWAY_PROXY_URL=\xff\xfe\n")
    result = check(world)
    assert [(f.path, f.kind) for f in result.findings] == [("env:GATEWAY_PROXY_URL", "locked")], result.problems


def test_a_platform_manifest_of_hermes_that_cannot_be_decoded_is_left_out(world, tmp_path, monkeypatch):
    """Hermes' own ``plugins/platforms/*/plugin.yaml``: one that is not UTF-8, or a folder of that name, is left out
    (its name is then no platform adapter the member profile may enable), never an error that stops an apply (red
    before: UnicodeDecodeError)."""
    platforms = tmp_path / "hermes" / "plugins" / "platforms"
    (platforms / "good").mkdir(parents=True)
    (platforms / "good" / "plugin.yaml").write_text("name: good-adapter\nkind: platform\n", encoding="utf-8")
    (platforms / "binary").mkdir()
    (platforms / "binary" / "plugin.yaml").write_bytes(b"name: \xff\xfe\n")
    (platforms / "folder" / "plugin.yaml").mkdir(parents=True)
    monkeypatch.setattr(hermes_api, "project_root", lambda: tmp_path / "hermes")
    assert restricted.bundled_platform_plugins() == {"platforms/good", "good-adapter"}
    assert apply(desired(), root=world.root, now=world.now).checks["members"].ok


@pytest.mark.parametrize("how", ["too large", "unsearchable"])
def test_a_default_platform_plugin_that_cannot_be_read_does_not_count_and_is_a_finding(world, catalog, monkeypatch,
                                                                                          how):
    _default_platform(world, "qqbot")
    manifest = world.home("members") / "plugins" / "qqbot" / "plugin.yaml"
    if how == "too large":
        manifest.write_text("name: qqbot\nkind: platform\n" + "#" * hermes_api.SMALL_FILE_LIMIT, encoding="utf-8")
    else:
        _denied(monkeypatch, manifest)
    assert "qqbot" not in restricted.default_platform_plugins(world.home("members"))
    result = check(world)
    assert not result.ok and any("qqbot" in p for p in result.problems), result.problems


def test_a_bundle_folder_this_process_may_not_search_is_a_finding(world, tmp_path, monkeypatch):
    folder = tmp_path / "bundles"
    folder.mkdir()
    monkeypatch.setenv("HERMES_BUNDLES_DIR", str(folder))
    _denied(monkeypatch, folder)
    assert any("HERMES_BUNDLES_DIR" in p for p in check(world).problems)


class _Unstatable(type(Path())):
    """A ``config.yaml`` whose ``stat`` gives EACCES (a folder of the home this process may not search)."""

    def is_file(self, *args, **kwargs):
        raise PermissionError(13, "Permission denied", str(self))

    def exists(self, *args, **kwargs):
        raise PermissionError(13, "Permission denied", str(self))


@pytest.mark.parametrize("state", ["active", "paused"])
def test_a_member_config_that_cannot_be_looked_at_leaves_the_profile_unprepared_and_the_apply_goes_on(
        world, monkeypatch, state):
    """``config.yaml`` of the member profile cannot be looked at: the check fails and the apply goes on to the default
    profile's write (red before: PermissionError from ``is_file`` ended the run before it)."""
    apply(desired(), root=world.root, now=world.now)
    world.restart()
    assert apply(desired(), root=world.root, now=world.now).admitted == [GUILD]
    real = hermes_api.config_path
    members = world.home("members")
    monkeypatch.setattr(hermes_api, "config_path",
                        lambda home: _Unstatable(real(home)) if Path(home) == members else real(home))
    assert not check(world).ok
    wanted = Desired(operators=(OP,), general_profile="members", caps=Capabilities(),
                     servers=(Server(GUILD, state, "members", member_roles=(ROLE,)),))
    report = apply(wanted, root=world.root, now=world.now)
    assert report.admitted == [] and ROLE not in (world.read("default").get("discord") or {}).get("allowed_roles", [])
    assert not report.checks["members"].ok


# ── 4.2.4: what the running Hermes takes as a platform's .env, and features that left its core ───────────────

def test_an_env_name_hermes_takes_as_a_platforms_is_locked_whatever_its_own_list_files_it_under(world, classified,
                                                                                                monkeypatch):
    """``hermes_api.platform_env_names``: the names a platform plugin's manifest or registry entry, a left-core row
    with a platform or a default catalog platform declares (``RAFT_PROFILE`` is a ``setting`` in Hermes' list and
    switches Raft on). The check and the operator's list read them the same way."""
    monkeypatch.setattr(hermes_api, "platform_env_names", lambda: frozenset({"XMPP_JID", "TAVILY_API_KEY"}),
                        raising=False)
    _dotenv(world, "XMPP_JID=me@example.invalid\nTAVILY_API_KEY=k\nSOME_NEW_NAME=x\n")
    result = check(world, unlocked=["env:XMPP_JID", "env:TAVILY_API_KEY", "env:SOME_NEW_NAME"])
    assert [(f.path, f.kind) for f in result.findings] == [("env:TAVILY_API_KEY", "locked"),
                                                           ("env:XMPP_JID", "locked")], result.problems
    from dsp import config

    keys = config.split_keys(["env:XMPP_JID", "env:SOME_NEW_NAME"])
    assert keys.entries == ("env:SOME_NEW_NAME",) and "locked" in keys.ignored[0][1], keys


@pytest.mark.parametrize("found, needle", [
    ([("camofox", "Camofox browser backend")], "browser.cloud_provider: camofox"),
    ([("spotify", "Spotify")], "auth.json"),
    ([("google", "Google (Gemini & Google AI Ultra)")], "set model.provider"),
    ([("someone-new", "Something New")], "'someone-new' plugin"),
])
def test_a_feature_that_left_hermes_core_whose_plugin_hermes_would_install_is_a_problem(world, monkeypatch, found,
                                                                                        needle):
    """``hermes_api.left_core_installs``: Hermes' own reading of the home (``feature_in_use`` of each left-core row)
    where its records do not rule the install out. For such a feature Hermes installs its plugin into the home by
    itself at the next agent or gateway start. The finding names what selects it and, for a Google key Hermes picks by
    itself, the remedy (``model.provider``)."""
    assert check(world).ok
    monkeypatch.setattr(hermes_api, "left_core_installs", lambda home: found)
    result = check(world)
    assert not result.ok and any(needle in p for p in result.problems), result.problems


def _left_core_row(plugin: str, label: str, **fields):
    """A row as Hermes' ``LeftCoreFeature`` has it: every field, empty where ``fields`` does not name it."""
    return types.SimpleNamespace(**{"plugin": plugin, "label": label, "left_at": 0, "platform": "", "plugin_key": "",
                                    "plugin_names": (), "enable_env": (), "secret_env": (), "private_env": (), "providers": (),
                                    **fields})


def _left_core_modules(monkeypatch, *, installer: str = "1.0", config: dict | None = None):
    """A stand-in for Hermes' ``hermes_cli.left_core_migration`` (``installer``: "1.0", a package whose ``migrate``
    module's ``_pending`` reads both install records and the stamp; "0.23.2", one module whose ``_pending`` does not
    read the default installer's record; "other", a package whose ``_pending`` refers to neither) with four rows Hermes
    counts as used, and the home's config.yaml as ``_read_config`` reads it."""
    rows = (_left_core_row("camofox", "Camofox", left_at=52), _left_core_row("google", "Google"),
            _left_core_row("spotify", "Spotify"), _left_core_row("dingtalk", "DingTalk", left_at=55, platform="dingtalk"))
    package = types.ModuleType("hermes_cli.left_core_migration")
    package.LEFT_CORE = rows
    package.feature_in_use = lambda row, home, process_env=False: not process_env
    migrate = package if installer == "0.23.2" else types.ModuleType("hermes_cli.left_core_migration.migrate")
    if installer != "0.23.2":
        package.__path__ = []                                   # a package; 0.23.2's one module has no submodule
    migrate._INSTALLED_KEY = "_left_core_installed"
    migrate._DEFAULT_INSTALLED_KEY = "_default_plugins_installed"
    migrate._read_config = lambda home: dict(config or {})
    migrate._marked = lambda cfg, key, feature: isinstance(cfg.get(key), list) and feature.plugin in cfg[key]
    migrate._predates_split = lambda home, feature: not feature.left_at or \
        int((config or {}).get("_config_version", 0)) < feature.left_at

    # Only the names each _pending's code refers to matter (never called here).
    def pending_1_0(home, *, say):
        return [_marked, _INSTALLED_KEY, _DEFAULT_INSTALLED_KEY, _predates_split, _read_config]  # noqa: F821

    def pending_0_23_2(home, *, say):
        return [_marked, _INSTALLED_KEY, _predates_split, _read_config]  # noqa: F821

    def pending_other(home, *, say):
        return [_decide]  # noqa: F821
    migrate._pending = {"1.0": pending_1_0, "0.23.2": pending_0_23_2, "other": pending_other}[installer]
    hermes = types.ModuleType("hermes_cli")
    hermes.__path__ = []
    monkeypatch.setitem(sys.modules, "hermes_cli", hermes)
    monkeypatch.setitem(sys.modules, "hermes_cli.left_core_migration", package)
    if installer != "0.23.2":
        monkeypatch.setitem(sys.modules, "hermes_cli.left_core_migration.migrate", migrate)
    else:
        monkeypatch.delitem(sys.modules, "hermes_cli.left_core_migration.migrate", raising=False)
    return migrate


def test_the_check_takes_the_platforms_that_left_core_from_the_running_hermes(monkeypatch, tmp_path):
    """``hermes_api.left_core_platforms`` and ``restricted.context``: the platforms of Hermes' own rows, none where there is no
    Hermes, None where it cannot say (a table in which no row names a platform is one the plugin cannot read), so that the
    allowlist refuses."""
    from dsp.managed import allowed

    assert hermes_api.left_core_platforms() == frozenset() == restricted.context(tmp_path).left_core     # no Hermes here
    _left_core_modules(monkeypatch)
    module = sys.modules["hermes_cli.left_core_migration"]
    assert hermes_api.left_core_platforms() == {"dingtalk"}          # the others are no platform: the field is empty
    for row in module.LEFT_CORE:
        row.platform = ""
    assert hermes_api.left_core_platforms() is None
    module.LEFT_CORE += (_left_core_row("sms", "SMS", left_at=66, platform="sms"),
                         _left_core_row("wecom", "WeCom", left_at=55, platform="wecom_callback"))
    assert hermes_api.left_core_platforms() == {"sms", "wecom_callback"} == restricted.context(tmp_path).left_core
    config = {"toolsets": ["hermes-sms"], "platform_toolsets": {"cli": ["hermes-raft"]}}
    refused = allowed.findings(config, context=restricted.context(tmp_path), unlocked=["toolsets"])
    assert "toolsets" in {f.path for f in refused} and "platform_toolsets.cli" not in {f.path for f in refused}


_TABLE = """from types import SimpleNamespace


def row(plugin, platform="", **fields):
    return SimpleNamespace(**{"plugin": plugin, "label": plugin, "platform": platform, "plugin_key": "", "plugin_names": (),
                              "enable_env": (), "secret_env": (), "private_env": (), "providers": (), **fields})


def without(field, row):
    delattr(row, field)
    return row


class Raises(tuple):
    def __iter__(self):
        raise RuntimeError("no")


class RaisingRow:
    plugin = "sms"

    @property
    def platform(self):
        raise RuntimeError("no")


def feature_in_use(row, home, *, process_env=False):
    return False


LEFT_CORE = (row("sms", "sms", enable_env=("SMS_SID",)), row("spotify"))
"""
# How a Hermes can fail to say which features left its core: what is written after (or in place of) the table above.
LEFT_CORE_UNREAD = {
    "the module has another name": None,
    "the table has another name": "ROWS = LEFT_CORE\ndel LEFT_CORE\n",
    "no table": "LEFT_CORE = 5\n",
    "nothing in its place": "LEFT_CORE = None\n",
    "a table without a row": "LEFT_CORE = ()\n",
    "a table by name": "LEFT_CORE = {'sms': row('sms', 'sms')}\n",
    "a table that cannot be read": "LEFT_CORE = Raises()\n",
    "a row that cannot be read": "LEFT_CORE += (RaisingRow(),)\n",
    "the field holds nothing": "LEFT_CORE += (row('irc', None),)\n",
    "the field holds no text": "LEFT_CORE += (row('irc', ('irc',)),)\n",
    "a row without the field": "LEFT_CORE += (without('platform', row('spotify')),)\n",
    "the field has another name": "LEFT_CORE = (without('platform', row('sms', platform_id='sms')),)\n",
    "no row names a platform": "LEFT_CORE = (row('sms', platform_id='sms'), row('spotify', ' '))\n",
    "a row without a name": "LEFT_CORE += (without('plugin', row('spotify')),)\n",
    "the names of the .env have another field": "LEFT_CORE += (without('enable_env', row('irc', 'irc', start_env=('IRC_SERVER',))),)\n",
    "the names of the .env are one text": "LEFT_CORE += (row('irc', 'irc', secret_env='IRC_SERVER_PASSWORD'),)\n",
    "the old names have another field": "LEFT_CORE += (without('plugin_names', row('irc', 'irc', old_names=('irc-platform',))),)\n",
    "the plugin's key has another field": "LEFT_CORE += (without('plugin_key', row('irc', 'irc', key='platforms/irc')),)\n",
    "the providers have another field": "LEFT_CORE += (without('providers', row('google', provider_ids=('gemini',))),)\n",
    "a part of it is missing": "from hermes_cli.left_core_migration.rows import LEFT_CORE\n",
    "a package it needs is missing": "import no_package_of_this_name\n",
    "it fails": "raise RuntimeError('no')\n"}


@contextlib.contextmanager
def _left_core_written(monkeypatch, tmp_path, more):
    """A Hermes whose ``hermes_cli.left_core_migration`` is :data:`_TABLE` and ``more`` (None: it has no such module)."""
    monkeypatch.setitem(sys.modules, "hermes_constants", types.ModuleType("hermes_constants"))     # Hermes is there
    hermes = types.ModuleType("hermes_cli")
    folder = tmp_path / "hermes_cli" / "left_core_migration"
    folder.mkdir(parents=True)
    hermes.__path__ = [str(folder.parent)]
    monkeypatch.setitem(sys.modules, "hermes_cli", hermes)
    monkeypatch.delitem(sys.modules, "hermes_cli.left_core_migration", raising=False)
    (folder / "__init__.py").write_text(_TABLE + (more or ""), encoding="utf-8")
    importlib.invalidate_caches()                                       # the folder is written anew, with the same name
    if more is None:
        folder.rename(folder.with_name("moved_away"))
    try:
        yield
    finally:
        sys.modules.pop("hermes_cli.left_core_migration", None)
        shutil.rmtree(folder.parent)


@pytest.mark.parametrize("break_it", LEFT_CORE_UNREAD)
def test_where_hermes_cannot_say_which_platforms_left_its_core_every_platforms_toolset_is_refused(monkeypatch, tmp_path, break_it):
    """Hermes is there and the plugin cannot read from it which platforms left core: None, not "none left", and the toolset of
    each platform is refused whatever the operator allows. Only without Hermes nothing left."""
    from dsp.managed import allowed

    with _left_core_written(monkeypatch, tmp_path, ""):
        assert hermes_api.left_core_platforms() == {"sms"}
    with _left_core_written(monkeypatch, tmp_path, LEFT_CORE_UNREAD[break_it]):
        assert hermes_api.left_core_platforms() is None
        context = restricted.context(tmp_path)
    assert context.left_core is None
    names = ["hermes-irc", "hermes-newcomer", "hermes-raft", "hermes-simplex", "hermes-sms", "hermes-telegram"]
    found = {f.path: f for f in allowed.findings({"toolsets": names, "platform_toolsets": {"cli": names}}, context=context,
                                                 unlocked=["toolsets", "platform_toolsets", "platform_toolsets.cli"])}
    for path in ("toolsets", "platform_toolsets.cli"):
        assert found[path].kind == allowed.LOCKED and all(name in found[path].text for name in names), found
    monkeypatch.setitem(sys.modules, "hermes_constants", None)                      # and without Hermes nothing left
    assert not hermes_api.hermes_available() and hermes_api.left_core_platforms() == frozenset()


@pytest.mark.parametrize("break_it", [*LEFT_CORE_UNREAD, "the question has another name", "the question is asked another way"])
def test_where_the_plugin_cannot_read_from_hermes_which_features_left_its_core_every_member_profile_has_a_finding(
        monkeypatch, tmp_path, break_it):
    """The plugin cannot ask Hermes what it would install into the profile: a finding that says to update the plugin, for a
    profile without any such feature too, not "Hermes installs nothing". Only without Hermes there is none."""
    more = {**LEFT_CORE_UNREAD, "the question has another name": "in_use = feature_in_use\ndel feature_in_use\n",
            "the question is asked another way": "def feature_in_use(row, home):\n    return False\n"}[break_it]
    home = tmp_path / "members"
    home.mkdir()
    with _left_core_written(monkeypatch, tmp_path, ""):
        assert restricted.left_core_problems(home) == []
    with _left_core_written(monkeypatch, tmp_path, more):
        problems = restricted.home_problems("members", home)
        assert restricted.left_core_problems(home) == [p for p in problems if "left-core migration" in p]
    (problem,) = [p for p in problems if "left-core migration" in p]
    assert "cannot say whether it installs a plugin into the profile" in problem and "update the plugin" in problem, problem
    monkeypatch.setitem(sys.modules, "hermes_constants", None)
    assert not hermes_api.hermes_available() and restricted.left_core_problems(home) == []


@pytest.mark.parametrize("installer, config, expected", [
    # nothing recorded, stamped below camofox's left_at: Hermes installs every plugin, DingTalk (a Labs row) too
    ("1.0", {"_config_version": 51}, ["camofox", "dingtalk", "google", "spotify"]),
    # stamped at or above left_at: camofox and DingTalk never ran in core in this home, Hermes installs neither
    ("1.0", {"_config_version": 59}, ["google", "spotify"]),
    # Hermes' default installer recorded google, its left-core installer spotify: each is installed once at most
    ("1.0", {"_config_version": 59, "_default_plugins_installed": ["google"], "_left_core_installed": ["spotify"]},
     []),
    # 0.23.2's installer does not read the default installer's record: google stays
    ("0.23.2", {"_config_version": 59, "_default_plugins_installed": ["google"], "_left_core_installed": ["spotify"]},
     ["google"]),
    # an installer whose code refers to none of the records: nothing is ruled out
    ("other", {"_config_version": 59, "_default_plugins_installed": ["google"], "_left_core_installed": ["spotify"]},
     ["camofox", "dingtalk", "google", "spotify"]),
])
def test_hermes_left_core_installs_leave_out_what_hermes_own_records_rule_out(monkeypatch, tmp_path, installer,
                                                                              config, expected):
    """``hermes_api.left_core_installs``: a row Hermes counts as used is left out only where Hermes' installer
    (``migrate._pending``) would not install it by the home's config.yaml: marked installed once by either installer,
    or a home that never ran the feature in core (``_predates_split`` false). A record counts only where ``_pending``'s
    code refers to it (red before: every row Hermes counts as used was a finding, as in the Google key case of PR
    #714's review)."""
    _left_core_modules(monkeypatch, installer=installer, config=config)
    assert [plugin for plugin, _label in hermes_api.left_core_installs(tmp_path)] == expected


@pytest.mark.parametrize("break_it", ["predates_raises", "marked_not_bool", "predates_not_bool", "read_config_missing",
                                      "read_config_raises", "config_not_a_mapping", "pending_missing"])
def test_hermes_records_that_cannot_be_read_as_its_installer_reads_them_rule_nothing_out(monkeypatch, tmp_path,
                                                                                        break_it):
    """A name missing, a call that raises or answers other than True/False: the row stays a finding (fail closed)."""
    migrate = _left_core_modules(monkeypatch, config={"_config_version": 59, "_default_plugins_installed": ["google"],
                                                      "_left_core_installed": ["spotify"]})

    def raises(*_args, **_kwargs):
        raise RuntimeError("unreadable")
    if break_it == "predates_raises":
        migrate._predates_split = raises
        expected = ["camofox", "dingtalk"]
    elif break_it == "marked_not_bool":
        migrate._marked = lambda cfg, key, feature: "yes"
        expected = ["camofox", "google", "spotify", "dingtalk"]
        migrate._predates_split = lambda home, feature: True
    elif break_it == "predates_not_bool":
        migrate._predates_split = lambda home, feature: 0
        expected = ["camofox", "dingtalk"]
    elif break_it == "read_config_missing":
        del migrate._read_config
        expected = ["camofox", "google", "spotify", "dingtalk"]
    elif break_it == "read_config_raises":
        migrate._read_config = raises
        expected = ["camofox", "google", "spotify", "dingtalk"]
    elif break_it == "config_not_a_mapping":
        migrate._read_config = lambda home: ["google"]
        expected = ["camofox", "google", "spotify", "dingtalk"]
    else:
        del migrate._pending
        expected = ["camofox", "google", "spotify", "dingtalk"]
    assert sorted(p for p, _ in hermes_api.left_core_installs(tmp_path)) == sorted(expected)


def _left_core_module(monkeypatch):
    module = types.ModuleType("hermes_cli.left_core_migration")
    module.LEFT_CORE = (_left_core_row("camofox", "Camofox"), _left_core_row("spotify", "Spotify"),
                        _left_core_row("weixin", "Weixin", platform="weixin"))
    module.feature_in_use = lambda row, home, process_env=False: row.plugin == "camofox" and not process_env
    package = types.ModuleType("hermes_cli")
    package.__path__ = []
    monkeypatch.setitem(sys.modules, "hermes_cli", sys.modules.get("hermes_cli") or package)
    monkeypatch.setitem(sys.modules, "hermes_cli.left_core_migration", module)
    return module


def _unknown(home) -> hermes_api.LeftCoreUnknown:
    with pytest.raises(hermes_api.LeftCoreUnknown) as caught:
        hermes_api.left_core_installs(home)
    return caught.value


def test_hermes_left_core_reading_that_fails_is_unknown_not_unused_and_says_why(monkeypatch, tmp_path):
    """``hermes_api.left_core_installs``: the rows Hermes counts as used, ``[]`` without Hermes, and
    :class:`LeftCoreUnknown` where Hermes cannot answer: ``api`` for a module or a name it lacks, a predicate of another
    signature, a row without its fields; not for a predicate that raises reading the home."""
    module = _left_core_module(monkeypatch)
    assert hermes_api.left_core_installs(tmp_path) == [("camofox", "Camofox")]

    def fails(row, home, process_env=False):
        raise RuntimeError("unreadable")
    module.feature_in_use = fails
    assert not _unknown(tmp_path).api and isinstance(_unknown(tmp_path).cause, RuntimeError)
    module.feature_in_use = lambda row, home: True                               # another signature
    assert _unknown(tmp_path).api
    module.feature_in_use = lambda row, home, process_env=False: True
    whole = module.LEFT_CORE
    module.LEFT_CORE = (types.SimpleNamespace(label="no plugin field"),)          # a row of another shape
    assert _unknown(tmp_path).api
    module.LEFT_CORE = whole
    del module.feature_in_use                                                     # the module without the name
    assert _unknown(tmp_path).api and isinstance(_unknown(tmp_path).cause, ImportError)
    monkeypatch.setitem(sys.modules, "hermes_cli.left_core_migration", None)        # no such module, and no Hermes
    assert hermes_api.left_core_installs(tmp_path) == []
    monkeypatch.setitem(sys.modules, "hermes_constants", types.ModuleType("hermes_constants"))      # Hermes without it
    assert _unknown(tmp_path).api and isinstance(_unknown(tmp_path).cause, ModuleNotFoundError)


@pytest.mark.parametrize("break_it, needle", [
    ("missing_name", "does not fit this version of the plugin (ImportError"),
    ("other_signature", "does not fit this version of the plugin (TypeError"),
    ("predicate_raises", "failed reading the profile's home (OSError"),
])
def test_a_left_core_migration_that_cannot_answer_is_a_finding_that_names_the_cause_and_is_logged_once(
        monkeypatch, tmp_path, caplog, break_it, needle):
    """N1 of PR #714's review: the finding tells a Hermes whose API does not fit this plugin version from one that
    failed reading the home, and the exception is logged with its traceback once per process and cause, not at every
    check (red before: one text for both, "failed to read the home", and nothing logged)."""
    import logging

    module = _left_core_module(monkeypatch)
    if break_it == "missing_name":
        del module.feature_in_use
    elif break_it == "other_signature":
        module.feature_in_use = lambda row, home: True
    else:
        calls = []

        def fails(row, home, process_env=False):            # its message changes from call to call
            calls.append(1)
            raise OSError(f"permission denied ({len(calls)})")
        module.feature_in_use = fails
    monkeypatch.setattr(restricted, "_LEFT_CORE_LOGGED", set(), raising=False)
    caplog.set_level(logging.ERROR, logger="ctx_discord_policy")
    for _ in range(3):                                                           # three checks
        problems = restricted.left_core_problems(tmp_path)
        assert len(problems) == 1 and needle in problems[0], problems
        assert "cannot say whether it installs a plugin" in problems[0]
    logged = [r for r in caplog.records if "left-core migration cannot say" in r.getMessage()]
    assert len(logged) == 1 and logged[0].exc_info is not None, logged


def test_a_shipped_platform_plugin_with_a_plugin_yml_manifest_counts_in_every_reader_as_hermes_reads_it(monkeypatch,
                                                                                                        tmp_path):
    """Hermes takes ``plugin.yaml``, else ``plugin.yml`` (``hermes_cli/plugins_discovery.py``,
    ``gateway/config.py:Platform._scan_bundled_plugin_platforms``, ``hermes_cli/config.py:_platform_manifest_paths``,
    0.23.2 to main): a platform plugin whose manifest is ``plugin.yml`` gives its platform name, its manifest name and
    the ``.env`` names it declares (locked like every platform's) in each of the three readers, and with both files
    there ``plugin.yaml`` is the one read. Red before: ``platform_env_names`` and ``bundled_platform_plugins`` read
    ``plugin.yaml`` only, so ``XMPP_HOST`` was not locked and an ``env:XMPP_HOST`` entry let it through."""
    platforms = tmp_path / "plugins" / "platforms"
    for folder, files in (("xmpp", {"plugin.yml": "name: xmpp-platform\nrequires_env: [XMPP_JID]\n"
                                                  "optional_env:\n  - name: XMPP_HOST\n"}),
                          ("both", {"plugin.yaml": "name: both-platform\nrequires_env: [BOTH_YAML_KEY]\n",
                                    "plugin.yml": "name: both-other\nrequires_env: [BOTH_YML_KEY]\n"}),
                          ("odd", {"plugin.yml": "name: odd-platform\nrequires_env: [ODD_KEY]\n"})):
        (platforms / folder).mkdir(parents=True)
        (platforms / folder / "__init__.py").write_text("", encoding="utf-8")
        for name, text in files.items():
            (platforms / folder / name).write_text(text, encoding="utf-8")
    # plugin.yaml a folder beside a plugin.yml: Hermes finds the plugin and its platform by the folder that exists
    # (and reads no name from it), but takes the declared .env names from the first regular file, plugin.yml
    (platforms / "odd" / "plugin.yaml").mkdir()
    monkeypatch.setattr(hermes_api, "project_root", lambda: tmp_path)
    assert hermes_api.bundled_platforms() == (frozenset({"xmpp", "both", "odd"}),
                                              {"xmpp-platform": "xmpp", "both-platform": "both"})
    assert hermes_api.platform_env_names() == {"XMPP_JID", "XMPP_HOST", "BOTH_YAML_KEY", "ODD_KEY"}
    assert restricted.bundled_platform_plugins() == {"platforms/xmpp", "xmpp-platform", "platforms/both",
                                                     "both-platform"}
    from dsp.managed import allowed

    context = allowed.EnvContext(*restricted.env_categories())
    found = allowed.env_findings({"XMPP_HOST": "x"}, context=context, unlocked=["env:XMPP_HOST"])
    assert [(f.path, f.kind) for f in found] == [("env:XMPP_HOST", allowed.LOCKED)], found
    assert hermes_api.plugin_manifest(platforms / "xmpp") == platforms / "xmpp" / "plugin.yml"
    assert hermes_api.plugin_manifest(platforms / "both") == platforms / "both" / "plugin.yaml"
    assert hermes_api.plugin_manifest(platforms / "odd") == platforms / "odd" / "plugin.yaml"
    assert hermes_api.plugin_manifest(platforms / "odd", regular=True) == platforms / "odd" / "plugin.yml"


def test_hermes_platform_names_take_the_shipped_platform_plugins_by_folder_and_manifest_name(monkeypatch, tmp_path):
    """``hermes_api.platform_names``: ``Platform``'s members and every folder of ``plugins/platforms`` with an
    ``__init__.py`` and a manifest, by its name and by the manifest's ``name:`` (as ``Platform._missing_`` takes
    them); lower case."""
    import enum
    import types

    for folder, name in (("irc", "irc-platform"), ("Teams", "teams")):
        (tmp_path / "plugins" / "platforms" / folder).mkdir(parents=True)
        (tmp_path / "plugins" / "platforms" / folder / "__init__.py").write_text("", encoding="utf-8")
        (tmp_path / "plugins" / "platforms" / folder / "plugin.yaml").write_text(
            f"name: {name}\nrequires_env:\n  - name: {folder.upper()}_TOKEN\noptional_env: [{folder.upper()}_HOST]\n",
            encoding="utf-8")
    (tmp_path / "plugins" / "platforms" / "half").mkdir()                          # no __init__.py: none
    (tmp_path / "plugins" / "platforms" / "half" / "plugin.yaml").write_text("name: half-platform\n",
                                                                            encoding="utf-8")
    catalog = tmp_path / "plugin-catalog"
    catalog.mkdir()
    (catalog / "chatbot.yaml").write_text("name: chatbot\ncategory: platform\ndefault: '>=1.0.0'\ntier: official\n"
                                          "capabilities:\n  requires_env:\n    - CHATBOT_KEY\n", encoding="utf-8")
    (catalog / "other.yaml").write_text("name: other\ncategory: platform\ncapabilities:\n  requires_env: [OTHER_KEY]\n",
                                        encoding="utf-8")                        # not a default: never installed
    monkeypatch.setattr(hermes_api, "project_root", lambda: tmp_path)
    assert hermes_api.bundled_platforms() == (frozenset({"irc", "teams"}), {"irc-platform": "irc"})
    assert hermes_api.platform_env_names() == {"IRC_TOKEN", "IRC_HOST", "TEAMS_TOKEN", "TEAMS_HOST", "CHATBOT_KEY"}

    platform = enum.Enum("Platform", {"DISCORD": "discord", "LOCAL": "local"})
    package = types.ModuleType("gateway")
    package.__path__ = []
    config_module = types.ModuleType("gateway.config")
    config_module.Platform = platform
    monkeypatch.setitem(sys.modules, "gateway", package)
    monkeypatch.setitem(sys.modules, "gateway.config", config_module)
    monkeypatch.setitem(sys.modules, "gateway.platform_registry", None)
    assert hermes_api.platform_names() == {"discord", "local", "irc", "teams", "irc-platform"}
    registry_module = types.ModuleType("gateway.platform_registry")             # a name a loaded plugin registered
    registry_module.platform_registry = types.SimpleNamespace(registered_names=lambda: {"XMPP"},
                                                              required_env_names=lambda: {"XMPP_JID"})
    monkeypatch.setitem(sys.modules, "gateway.platform_registry", registry_module)
    assert hermes_api.platform_names() == {"discord", "local", "irc", "teams", "irc-platform", "xmpp"}
    assert "XMPP_JID" in hermes_api.platform_env_names()


def test_a_catalog_entry_rewritten_in_place_is_read_again(monkeypatch, tmp_path):
    """W4-NERF's point 4 on PR #714: the names of Hermes' default catalog platforms were read again only when the
    catalog folder's modification time changed, which a file rewritten in place does not change (an operator's edit;
    Hermes' own reader keys each file by its signature, ``hermes_cli/plugin_catalog.py:_read_yaml``). Each file is
    keyed by its own signature now: an entry made a default in place, with the folder's and the file's modification
    time put back, is seen at the next call (red before: the old answer stayed)."""
    catalog = tmp_path / "plugin-catalog"
    catalog.mkdir()
    entry = catalog / "chatbot.yaml"
    entry.write_text("name: chatbot\ncategory: platform\ndefault: no\ntier: official\ncapabilities:\n"
                     "  requires_env: [CHAT_KEY]\n", encoding="utf-8")
    (catalog / "other.yaml").write_text("name: other\ncategory: tools\n", encoding="utf-8")
    monkeypatch.setattr(hermes_api, "project_root", lambda: tmp_path)
    assert "CHAT_KEY" not in hermes_api.platform_env_names()                        # no default: never installed
    folder, file = catalog.stat(), entry.stat()
    with entry.open("r+", encoding="utf-8") as f:                                   # in place: same inode
        f.write("name: chatbot\ncategory: platform\ndefault: on\ntier: official\ncapabilities:\n"
                "  requires_env: [CHAT_KEY]\n")
    os.utime(entry, ns=(file.st_atime_ns, file.st_mtime_ns))
    os.utime(catalog, ns=(folder.st_atime_ns, folder.st_mtime_ns))
    now = entry.stat()                                        # only the change time tells the files apart
    assert catalog.stat().st_mtime_ns == folder.st_mtime_ns
    assert (now.st_ino, now.st_size, now.st_mtime_ns) == (file.st_ino, file.st_size, file.st_mtime_ns)
    assert "CHAT_KEY" in hermes_api.platform_env_names()
    entry.unlink()                                                                  # gone: its names go too
    assert "CHAT_KEY" not in hermes_api.platform_env_names()


# The review bot's point 1 on PR #714 at 118a66f9: Hermes parses a catalog entry, then reads its category
# (``plugin_catalog.load_catalog``, ``entry_from_mapping``); the plugin decided on a line of the raw text first. Every
# spelling below is a platform default with CATALOG_KEY to Hermes (the contract test asks Hermes' own loader).
CATALOG_SPELLINGS = {
    "quoted_key": '"category": platform\n',
    "single_quoted_key_and_value": "'category': 'platform'\n",
    "space_before_colon": "category : platform\n",
    "flow_mapping": None,                                       # the whole entry as one flow mapping
    "anchor_and_alias": "kind_of: &kind platform\ncategory: *kind\n",
    "hex_escape": 'category: "plat\\x66orm"\n',
    "unicode_escape": 'category: "\\u0070latform"\n',
    "escaped_line_break": 'category: "plat\\\n  form"\n',
    "complex_key": "? category\n: platform\n",
    "merge_key": "<<: {category: platform}\n",
    "byte_order_mark_first_line": "\ufeffcategory: platform\n",
}


def _catalog_entry(spelling: str) -> str:
    body = ("name: chatbot\nrepo: https://example.invalid/chatbot\nsha: " + "a" * 40 + "\ntier: official\n"
            "default: true\ncapabilities:\n  requires_env: [CATALOG_KEY]\n")
    if spelling == "flow_mapping":
        return ("{name: chatbot, repo: 'https://example.invalid/chatbot', sha: " + "a" * 40 + ", tier: official, "
                "category: platform, default: true, capabilities: {requires_env: [CATALOG_KEY]}}\n")
    text = CATALOG_SPELLINGS[spelling]
    return text + body if text.startswith("\ufeff") else body + text


@pytest.mark.parametrize("spelling", sorted(CATALOG_SPELLINGS))
def test_a_catalog_platform_default_is_read_from_the_parsed_entry_whatever_its_yaml_spelling(monkeypatch, tmp_path,
                                                                                            spelling):
    """Hermes reads the category from the parsed mapping, so ``"category": platform`` (or a flow mapping, an alias, an
    escape, a merge key) is a platform default whose ``.env`` names the gateway installs it for; they are locked, also
    where an ``env:`` entry allows them. Red before: a line ``category: platform`` was looked for in the raw text, the
    entry was never parsed, and ``env:CATALOG_KEY`` let the name through."""
    catalog = tmp_path / "plugin-catalog"
    catalog.mkdir()
    (catalog / "chatbot.yaml").write_text(_catalog_entry(spelling), encoding="utf-8")
    monkeypatch.setattr(hermes_api, "project_root", lambda: tmp_path)
    assert "CATALOG_KEY" in hermes_api.platform_env_names()
    from dsp.managed import allowed

    context = allowed.EnvContext(*restricted.env_categories())
    found = allowed.env_findings({"CATALOG_KEY": "x"}, context=context, unlocked=["env:CATALOG_KEY"])
    assert [(f.path, f.kind) for f in found] == [("env:CATALOG_KEY", allowed.LOCKED)], found


@pytest.mark.parametrize("category", ["platforms", "Platform", " platform", "platform-x", "[platform]"])
def test_a_catalog_entry_hermes_does_not_read_as_a_platform_contributes_no_names(monkeypatch, tmp_path, category):
    """The category as Hermes compares it: exactly ``platform`` (``entry_from_mapping`` takes ``str(category or
    "desktop")`` and drops an entry whose category is no catalog category)."""
    catalog = tmp_path / "plugin-catalog"
    catalog.mkdir()
    entry = _catalog_entry("quoted_key").replace('"category": platform', f'"category": {json.dumps(category)}')
    (catalog / "chatbot.yaml").write_text(entry, encoding="utf-8")
    monkeypatch.setattr(hermes_api, "project_root", lambda: tmp_path)
    assert "CATALOG_KEY" not in hermes_api.platform_env_names()


def test_a_catalog_entry_names_its_env_as_hermes_lists_them(monkeypatch, tmp_path):
    """``capabilities.requires_env`` as Hermes' ``_str_list`` reads it: every text or number, as text (each also
    stripped); a mapping or a list in it names nothing."""
    catalog = tmp_path / "plugin-catalog"
    catalog.mkdir()
    (catalog / "chatbot.yaml").write_text(
        _catalog_entry("quoted_key").replace("[CATALOG_KEY]", "[CATALOG_KEY, ' SPACED_KEY ', 7, {a: b}, [c]]"),
        encoding="utf-8")
    monkeypatch.setattr(hermes_api, "project_root", lambda: tmp_path)
    names = hermes_api.platform_env_names()
    assert {"CATALOG_KEY", " SPACED_KEY ", "SPACED_KEY", "7"} <= names
    assert not {"a", "b", "c"} & names


def test_a_shipped_platform_plugin_is_named_by_its_parsed_manifest(monkeypatch, tmp_path):
    """The names under which a member profile may enable a platform adapter Hermes ships: its key and its manifest's
    ``name`` as Hermes parses the manifest (``parse_manifest_file``: ``data.get("name", <folder>)``), whatever the YAML
    spelling. Red before: a line starting with ``name:`` was looked for in the raw text, so a quoted key, a flow
    mapping or an escape gave no name (or the text of a line Hermes does not read as the name)."""
    platforms = tmp_path / "plugins" / "platforms"
    for folder, text in (("quoted", '"name": quoted-platform\nkind: platform\n'),
                         ("flow", "{name: flow-platform, kind: platform}\n"),
                         ("escaped", 'name: "esc\\x61ped-platform"\n'),
                         ("nameless", "kind: platform\n"),
                         ("indented", "kind: platform\nlabels:\nname: indented-platform\n"),
                         ("two_documents", "name: first-platform\n---\nname: second-platform\n")):
        (platforms / folder).mkdir(parents=True)
        (platforms / folder / "plugin.yaml").write_text(text, encoding="utf-8")
    monkeypatch.setattr(hermes_api, "project_root", lambda: tmp_path)
    assert restricted.bundled_platform_plugins() == {
        "platforms/quoted", "quoted-platform", "platforms/flow", "flow-platform", "platforms/escaped",
        "escaped-platform", "platforms/nameless", "nameless", "platforms/indented", "indented-platform"}


# The review bot's point 2 on PR #714 at 118a66f9: Hermes makes a catalog entry a default only for the boolean ``true``
# or a version spec (``plugin_catalog._default_here``, 1.0.4 to main), and only in a tier it installs defaults of; the
# check locked the names of every entry with a truthy ``default``. A spec counts whatever the running version: Hermes
# judges the spec of the catalog it reads (live, or its cached copy), which the plugin does not read.
DEFAULT_CASES = [
    # default as written in YAML, tier, whether the check counts the entry as a default
    ("true", "official", True),
    ("true", "verified", True),
    ("true", "community", False),
    ("true", None, False),                                             # no tier is "community"
    ("1", "official", False),
    ("'true'", "official", False),
    ("yes", "official", True),                                         # YAML 1.1: the boolean true
    ("'yes please'", "official", False),
    ("'>=0.24.0'", "official", True),
    ("'>=99.0'", "official", True),                                    # whatever the running version
    ("'<1.0.0'", "official", True),
    ("'>=1.0.0,<1.0.5'", "official", True),
    ("'>=1.0.0,'", "official", False),                                 # an empty clause: not the spec form
    ("'1.0.0'", "official", False),                                    # no operator: not the spec form
    ("'>= 1.0.4rc1'", "official", False),                              # a suffix: not the spec form
    ("false", "official", False),
    ("null", "official", False),
]


@pytest.mark.parametrize("default, tier, expected", DEFAULT_CASES, ids=[f"{d}-{t}" for d, t, _e in DEFAULT_CASES])
def test_a_catalog_platform_entry_counts_as_a_default_as_hermes_reads_one(monkeypatch, tmp_path, default, tier,
                                                                         expected):
    """Only an entry whose ``default`` Hermes reads as a default (the boolean ``true``, or a version spec in its form)
    in tier official or verified has its ``.env`` names locked; a spec whatever the running version. Red before:
    every truthy ``default`` counted, in any tier (``1``, ``"true"``, a community entry)."""
    catalog = tmp_path / "plugin-catalog"
    catalog.mkdir()
    (catalog / "chatbot.yaml").write_text(
        f"name: chatbot\ncategory: platform\ndefault: {default}\n" + (f"tier: {tier}\n" if tier else "")
        + "capabilities:\n  requires_env: [CATALOG_KEY]\n", encoding="utf-8")
    assert ("CATALOG_KEY" in hermes_api._catalog_platform_default_env(catalog)) is expected


@pytest.mark.parametrize("entry, counts", [
    ("tier: official\ndefault: '>=99.0'\ncategory: platform\n", True),      # some release: the home may hold it
    ("tier: official\ndefault: 1\ncategory: platform\n", False),
    ("tier: official\ndefault: 'true'\ncategory: platform\n", False),
    ("tier: ' official'\ndefault: true\ncategory: platform\n", False),
    ("tier: official\ndefault: true\ncategory: ' platform'\n", False),       # no category of Hermes': dropped
    ("tier: official\ndefault: true\n", True),                              # no category: desktop
])
def test_a_default_of_hermes_catalog_is_one_hermes_reads_as_a_default_on_some_release(world, tmp_path, monkeypatch,
                                                                                      entry, counts):
    """``catalog_default`` (which default plugins a member profile's plugins folder may hold): ``default`` as Hermes'
    ``_default_here`` reads it on some release (``true`` or a version spec; the version is not judged, a home may
    hold what an earlier release installed), tier and category compared as Hermes compares them, an entry whose
    category is none of Hermes' dropped as Hermes drops it. Red before: any text or truthy ``default`` and a stripped
    tier counted, and a stripped category made a quiet platform."""
    project = tmp_path / "hermes-src"
    (project / "plugin-catalog").mkdir(parents=True)
    (project / "plugin-catalog" / "qqbot.yaml").write_text(f"name: qqbot\nrepo: {CATALOG_REPO}\n{entry}",
                                                           encoding="utf-8")
    monkeypatch.setattr(hermes_api, "project_root", lambda: project)
    found = restricted.catalog_default("qqbot")
    assert (found is not None) is counts, found


def test_a_platform_adapter_hermes_ships_outside_its_project_folder_may_be_enabled(world, tmp_path, monkeypatch):
    """The review bot's point 3 on PR #714 at 118a66f9: Hermes finds its shipped plugins in ``HERMES_BUNDLED_PLUGINS``
    where that is set (a Nix wrapper, a packaged install), outside its project folder. The adapters a member profile
    may enable are read there too, as Hermes' platform names and ``.env`` names already were; so is the file the
    ``ambient_silence`` probe looks for. Red before: ``bundled_platform_plugins`` and the probe read
    ``<project>/plugins`` only, and a member profile that enables a shipped adapter failed its check."""
    from dsp import capabilities

    project = tmp_path / "hermes-src"
    (project / "plugins" / "platforms").mkdir(parents=True)                      # the project's own folder: empty
    bundled = tmp_path / "store" / "plugins"
    (bundled / "platforms" / "xmpp").mkdir(parents=True)
    (bundled / "platforms" / "xmpp" / "__init__.py").write_text("", encoding="utf-8")
    (bundled / "platforms" / "xmpp" / "plugin.yaml").write_text("name: xmpp-platform\nkind: platform\n",
                                                                 encoding="utf-8")
    (bundled / "platforms" / "discord").mkdir(parents=True)
    (bundled / "platforms" / "discord" / "reply_policy.py").write_text("", encoding="utf-8")
    monkeypatch.setattr(hermes_api, "project_root", lambda: project)
    monkeypatch.setenv("HERMES_BUNDLED_PLUGINS", str(bundled))
    assert restricted.bundled_platform_plugins() == {"platforms/xmpp", "xmpp-platform"}
    assert capabilities.probe().ambient_silence is True
    assert check(world).ok
    config = world.read("members")
    config["plugins"]["enabled"] = [*config["plugins"]["enabled"], "xmpp-platform", "platforms/xmpp"]
    world.write("members", config)
    result = check(world)
    assert result.ok, result.problems


# The review bot's open question on PR #714 at 118a66f9: Hermes' left-core reading opens files of the member
# profile's home without looking at what they are; a FIFO without a writer stalled it, and the member-profile check
# with it (executed on Hermes 1.0.5 for .env, auth.json, config.yaml, gateway.json and cron/jobs.json).
LEFT_CORE_FILES = [".env", "auth.json", "config.yaml", "gateway.json", "cron/jobs.json", "weixin/accounts/acc.json"]


@pytest.mark.parametrize("name", LEFT_CORE_FILES)
def test_a_file_hermes_left_core_reading_opens_that_is_a_fifo_is_a_finding_and_hermes_is_not_asked(monkeypatch,
                                                                                                 tmp_path, name):
    """Before Hermes' predicates read the home, every file they open is looked at (``os.stat``, a link followed): one
    that is a FIFO is a finding that names it, and Hermes is not asked. Red before: Hermes' predicate was called (here
    a stand-in that opens the files as Hermes does, and would wait on the FIFO)."""
    home = tmp_path / "members"
    (home / Path(name).parent).mkdir(parents=True, exist_ok=True)
    os.mkfifo(home / name)
    asked = []
    module = _left_core_module(monkeypatch)
    module.feature_in_use = lambda row, home_, process_env=False: asked.append(row.plugin)
    problems = restricted.left_core_problems(home)
    assert asked == []
    assert len(problems) == 1 and f"{home / name} is a FIFO, not a regular file" in problems[0], problems


@pytest.mark.parametrize("make, what", [
    (lambda p: p.mkdir(), "a folder"),
    (lambda p: p.symlink_to("/dev/zero"), "a character device"),
])
def test_a_file_hermes_left_core_reading_opens_that_is_no_regular_file_is_a_finding(monkeypatch, tmp_path, make,
                                                                                   what):
    """A folder in its place, or a link to a device (read without end), is named the same way."""
    home = tmp_path / "members"
    home.mkdir()
    make(home / "auth.json")
    _left_core_module(monkeypatch)
    problems = restricted.left_core_problems(home)
    assert problems == [f"{home / 'auth.json'} is {what}, not a regular file: the check takes only regular files there, as "
                        "reading anything else can fail or wait without end, and has Hermes read nothing of the profile's home "
                        "for the features that left its core while it is there, so the profile cannot be checked; make it a "
                        "regular file or remove it"], problems


def test_a_folder_of_saved_logins_the_check_cannot_list_is_a_finding(monkeypatch, tmp_path):
    """The independent review of these commits (M32): Hermes opens ``weixin/accounts/<account>.json`` by its name, which
    a gateway user may do in a folder it may search but not list; the check cannot see what is there, so the folder
    is a finding of its own (simulated: listing it fails)."""
    home = tmp_path / "members"
    (home / "weixin" / "accounts").mkdir(parents=True)
    real = os.scandir

    def scandir(path="."):
        if Path(path) == home / "weixin" / "accounts":
            raise PermissionError(13, "Permission denied", str(path))
        return real(path)
    monkeypatch.setattr(os, "scandir", scandir)
    _left_core_module(monkeypatch)
    problems = restricted.left_core_problems(home)
    assert problems == [f"{home / 'weixin' / 'accounts'} is a folder the check cannot list: the check cannot see "
                        "what kind of files are in it, and has Hermes read nothing of the profile's home for the features that "
                        "left its core until it can, so the profile cannot be checked; let the gateway's user list the folder, "
                        "or remove it"], problems
    assert [what for _p, what in hermes_api.home_unreadable(home)] == [hermes_api.UNLISTED]


def test_a_file_of_the_home_that_cannot_be_looked_at_is_passed_over(monkeypatch, tmp_path):
    """The independent review (M31): where ``os.stat`` fails otherwise than with "not there" (a folder above it this
    process may not search), Hermes' open fails too and nothing waits: no finding from this look (the check's own
    readers of the file name it where they read it)."""
    home = tmp_path / "members"
    home.mkdir()
    (home / "auth.json").write_text("{}", encoding="utf-8")
    real = os.stat

    def stat_(path, *args, **kwargs):
        if Path(path) == home / "auth.json":
            raise PermissionError(13, "Permission denied", str(path))
        return real(path, *args, **kwargs)
    monkeypatch.setattr(os, "stat", stat_)
    assert hermes_api.home_unreadable(home) == []


def test_the_files_of_hermes_left_core_reading_are_only_looked_at_where_hermes_has_one(monkeypatch, tmp_path):
    """Without Hermes' left-core module nothing reads those files: no finding (``.env`` has a check of its own)."""
    home = tmp_path / "members"
    home.mkdir()
    os.mkfifo(home / "auth.json")
    monkeypatch.setitem(sys.modules, "hermes_cli.left_core_migration", None)
    assert restricted.left_core_problems(home) == []


def test_the_saved_weixin_logins_are_looked_at_as_hermes_names_them(tmp_path):
    """``weixin/accounts/<account>.json`` for an account Hermes takes (no leading dot)."""
    home = tmp_path / "members"
    (home / "weixin" / "accounts").mkdir(parents=True)
    for name in ("a.json", ".hidden.json", "b.txt"):
        (home / "weixin" / "accounts" / name).write_text("{}", encoding="utf-8")
    assert hermes_api.left_core_paths(home)[len(hermes_api.LEFT_CORE_FILES):] == [home / "weixin" / "accounts" /
                                                                                    "a.json"]
    assert hermes_api.left_core_unreadable(home) == []


@pytest.mark.parametrize("row, named", [
    (["spotify"], "spotify"),
    ('["spot" "ify"]', "spotify"),                                         # text, as Hermes reads a saved list
    (["ctx_discord_policy", "no_mcp"], None),                              # the plugin's own: nothing to take out
])
def test_a_left_core_finding_from_the_discord_row_on_disk_says_apply_writes_the_row_first(world, monkeypatch, row, named):
    """The review bot's point 5 on PR #714 at 118a66f9: ``platform_toolsets.discord: [spotify]`` on disk is Spotify to
    Hermes, which installs the plugin at its next start (executed on 1.0.5). From 4.2.5 on an apply writes the plugin's
    list there before it decides anything and asks Hermes again (#730): the finding names the list and says so; for
    the choice of a member profile (``as_written``: the file an apply writes) it is none where that row was the only
    reason."""
    home = world.home("members")
    config = world.read("members")
    config["platform_toolsets"] = {"discord": row}
    world.write("members", config)
    module = _left_core_module(monkeypatch)
    # as Hermes, by the files of the home it is asked about: a toolset in the row, or a login
    module.feature_in_use = lambda feature, home_, process_env=False: feature.plugin == "spotify" and (
        "spot" in (home_ / "config.yaml").read_text(encoding="utf-8") or (home_ / "auth.json").is_file())
    if not named:
        (home / "auth.json").write_text("{}", encoding="utf-8")
    written = {**config, "platform_toolsets": {"discord": ["ctx_discord_policy", "no_mcp"]}}
    problems = restricted.left_core_problems(home)
    assert len(problems) == 1 and "'spotify' plugin" in problems[0], problems
    if named:
        assert problems[0].endswith(f"; its config.yaml's platform_toolsets.discord names {named}: apply writes the "
                                    "plugin's own list there first and asks Hermes again before it lets members in"), \
            problems
        assert restricted.left_core_problems(home, as_written=written) == []
        # and a login beside it (#738, point 3): a finding still, as the apply's check of the written file will say; it was
        # none here through 4.2.8, so the choice, ``plan`` and ``/policy`` passed what the apply then kept out
        (home / "auth.json").write_text("{}", encoding="utf-8")
        still = restricted.left_core_problems(home, as_written=written)
        assert len(still) == 1 and still[0].endswith("and Hermes counts the profile as using it even then"), still
        assert not list(hermes_api.plugin_data_dir(world.root).glob("as-written-*"))          # nothing is left behind
        monkeypatch.setattr(hermes_api, "left_core_installs_as_written", lambda *_a: (_ for _ in ()).throw(OSError("no")))
        assert restricted.left_core_problems(home, as_written=written) == problems            # not asked: it stays
    else:
        assert "apply writes" not in problems[0], problems
        assert restricted.left_core_problems(home, as_written=written) == problems


def test_the_toolset_of_a_platform_hermes_names_in_the_discord_row_is_one_an_apply_takes_out(world, monkeypatch):
    """As above for ``hermes-<platform>`` of a platform the running Hermes' own rows name, whichever it is."""
    home, config = world.home("members"), world.read("members")
    config["platform_toolsets"] = {"discord": ["hermes-newcomer"]}
    world.write("members", config)
    module = _left_core_module(monkeypatch)
    for row in module.LEFT_CORE:
        row.platform = ""
    module.LEFT_CORE += (_left_core_row("newcomer", "Newcomer", left_at=68, platform="newcomer"),)
    module.feature_in_use = lambda feature, home_, process_env=False: feature.plugin == "newcomer" and \
        "hermes-newcomer" in (home_ / "config.yaml").read_text(encoding="utf-8")
    problems = restricted.left_core_problems(home)
    assert len(problems) == 1 and "platform_toolsets.discord names hermes-newcomer: apply writes" in problems[0], problems
    written = {**config, "platform_toolsets": {"discord": ["ctx_discord_policy", "no_mcp"]}}
    assert restricted.left_core_problems(home, as_written=written) == []


def test_the_choice_and_the_dry_run_judge_the_discord_row_as_the_apply_will(world, monkeypatch):
    """#738, point 3: a profile whose Discord row names ``spotify`` and that has a Spotify login too. The apply writes its
    own row, asks Hermes about the written home and keeps the server out; the choice of the profile and the dry run
    (``plan``, the preview of ``/policy``) passed it. All three name it now, and none does without the login. Red on
    4.2.8: the choice and the dry run find nothing."""
    module = _left_core_module(monkeypatch)
    module.feature_in_use = lambda feature, home, process_env=False: feature.plugin == "spotify" and (
        "spotify" in (home / "config.yaml").read_text(encoding="utf-8") or (home / "auth.json").is_file())

    def verdicts():
        config = world.read("members")
        config["platform_toolsets"] = {"discord": ["spotify"]}
        world.write("members", config)
        found = [manage.check_member_profile("members", world.root, prepared=True).problems]
        for dry_run in (True, False):
            try:
                found.append(apply(desired(), root=world.root, now=world.now, dry_run=dry_run).checks["members"].problems)
            except Refused as refused:
                found.append(tuple(refused.problems))
        return ["'spotify' plugin" in "; ".join(problems) for problems in found]
    assert verdicts() == [False, False, False]
    (world.home("members") / "auth.json").write_text("{}", encoding="utf-8")
    assert verdicts() == [True, True, True]


# The same question for the whole check: beside the left-core reading, Hermes' toolset resolver (credentials in .env
# and auth.json, with the lock auth.lock) and its skill finder (every SKILL.md) open files of the member profile's home
# without looking at them (executed on 1.0.5: a FIFO .env, auth.json or SKILL.md stalled the check after 41d7ce25).
HOME_FILES = [".env", "auth.json", "auth.lock", "config.yaml", "gateway.json", "cron/jobs.json",
              "weixin/accounts/acc.json", "skills/notes/SKILL.md", "skills/a/b/DESCRIPTION.md",
              "plugins/ctx_discord_policy/plugin.yaml", "plugins/other/plugin.yml"]


@pytest.mark.parametrize("name", HOME_FILES)
def test_a_file_of_the_member_home_hermes_would_open_that_is_a_fifo_ends_the_check_before_hermes_is_asked(
        world, monkeypatch, name):
    """The check and the apply look at every file of the home the check has Hermes open (``hermes_api.home_paths``)
    first: one that is a FIFO is the profile's only finding, nothing of Hermes is asked about it (here: its resolver
    and skill finder, recorded), and an apply leaves the profile unprepared. Red before: the check went on into
    Hermes."""
    home = world.home("members")
    path = home / name
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.exists():
        path.unlink()
    os.mkfifo(path)
    asked = []
    monkeypatch.setattr(hermes_api, "effective_discord_toolsets", lambda *a, **k: asked.append("resolver"))
    monkeypatch.setattr(hermes_api, "skill_names", lambda *a, **k: asked.append("skills"))
    result = check(world)
    assert asked == [] and result.problems == (
        f"{path} is a FIFO, not a regular file: the check takes only regular files there, as reading anything else can fail or "
        "wait without end, and has Hermes read nothing of the profile's home while it is there, so the profile cannot be "
        "checked; make it a regular file or remove it",), result.problems
    report = apply(desired(), root=world.root, now=world.now, dry_run=True)
    assert asked == [] and not report.checks["members"].ok and GUILD in report.pending, report.problems
    assert any(f"{path} is a FIFO" in p for p in report.problems), report.problems


def test_the_skills_of_a_member_home_are_looked_at_as_hermes_walks_them(tmp_path):
    """Every file under ``skills/``, links to folders followed, as Hermes' skill finder walks the tree; a folder that
    cannot be listed is passed over, as Hermes passes it over. A loop of links is a finding of its own (below)."""
    home = tmp_path / "members"
    (home / "skills" / "a").mkdir(parents=True)
    (home / "skills" / "a" / "SKILL.md").write_text("x", encoding="utf-8")
    elsewhere = tmp_path / "elsewhere"
    elsewhere.mkdir()
    os.mkfifo(elsewhere / "SKILL.md")
    (home / "skills" / "linked").symlink_to(elsewhere, target_is_directory=True)
    paths = hermes_api.home_paths(home)
    assert home / "skills" / "a" / "SKILL.md" in paths and home / "skills" / "linked" / "SKILL.md" in paths
    assert [what for _p, what in hermes_api.home_unreadable(home)] == ["a FIFO"]


def test_a_catalog_entry_larger_than_the_plugin_reads_of_a_profile_file_is_read_whole(monkeypatch, tmp_path):
    """The independent review of these commits (M47): Hermes reads a catalog file whole, whatever its size; so does the
    check, beyond the 1 MiB it reads of a profile's file."""
    catalog = tmp_path / "plugin-catalog"
    catalog.mkdir()
    padding = "# " + "x" * 1000 + "\n"
    (catalog / "chatbot.yaml").write_text(
        padding * (hermes_api.SMALL_FILE_LIMIT // len(padding) + 10)
        + "name: chatbot\ncategory: platform\ndefault: true\ntier: official\ncapabilities:\n"
        "  requires_env: [BIG_CATALOG_KEY]\n", encoding="utf-8")
    assert (catalog / "chatbot.yaml").stat().st_size > hermes_api.SMALL_FILE_LIMIT
    assert "BIG_CATALOG_KEY" in hermes_api._catalog_platform_default_env(catalog)


# ── #672, point 1: a model provider that comes from a plugin turned off for members ────────────────────────────────

GOOGLE = frozenset({"gemini", "google", "google-ai-ultra"})


@pytest.fixture
def providers(world, monkeypatch):
    """Hermes there, with the two model providers that left its core (``hermes_api.left_core_providers``); a home's
    ``used`` is what the case says, its .env names ``env``."""
    def put(config, *, used=False, env=None, own=(), chain=(), auth=None, root_auth=None, channels=None, defaults={}):
        rows = [hermes_api.PluginProvider("google", "Google (Gemini & Google AI Ultra)", GOOGLE,
                                          frozenset({"GOOGLE_API_KEY", "GEMINI_API_KEY"}), used),
                hermes_api.PluginProvider("github-copilot", "GitHub Copilot", frozenset({"copilot", "github"}),
                                          frozenset(), False)]
        monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
        monkeypatch.setattr(hermes_api, "managed_env_values", dict)
        monkeypatch.setattr(hermes_api, "default_config", lambda: defaults)
        monkeypatch.setattr(hermes_api, "left_core_providers", lambda home: rows)
        monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: config)
        monkeypatch.setattr(hermes_api, "names_own_endpoint", lambda name, config: name in own)
        monkeypatch.setattr(hermes_api, "fallback_providers", lambda config: list(chain))
        monkeypatch.setattr(hermes_api, "env_classification", lambda: (
            {n: "provider" for n in ("GOOGLE_API_KEY", "GEMINI_API_KEY", "ANTHROPIC_API_KEY")}, {}))
        home = world.home("members")
        (home / ".env").write_text("".join(f"{k}={v}\n" for k, v in (env or {}).items()), encoding="utf-8")
        if auth is not None:
            (home / "auth.json").write_text(auth, encoding="utf-8")
        if root_auth is not None:
            (world.root / "auth.json").write_text(root_auth, encoding="utf-8")
        document = {"model": config} if config is not None else {}
        if channels is not None:
            document["discord"] = {"channel_overrides": channels}
        return restricted.model_provider_problems(home, document)
    return put


@pytest.mark.parametrize("model, env, name", [
    ({"provider": "gemini", "default": "gemini-3-pro"}, {}, "gemini"),
    ({"provider": " Google "}, {}, "google"),
    ({"provider": "gemini", "base_url": "https://generativelanguage.googleapis.com/v1beta"}, {}, "gemini"),
    ({"default": {"provider": "google-ai-ultra", "model": "m"}}, {}, "google-ai-ultra"),
    ({"provider": "copilot"}, {}, "copilot"),
    ({"default": "m"}, {"HERMES_INFERENCE_PROVIDER": "gemini"}, "gemini"),
])
def test_a_main_provider_from_a_plugin_no_member_profile_runs_is_a_problem(providers, model, env, name):
    """Since Hermes 1.0.0 Google is a plugin Hermes installs into every new profile, and the plugin turns it off in a
    member profile: Hermes then knows no provider ``gemini`` there. Such a profile passed and answered no one. Red on
    4.2.6: no such finding."""
    problems = providers(model, env=env)
    assert len(problems) == 1 and repr(name) in problems[0] and "would get no answer" in problems[0], problems
    assert "name a provider of Hermes' core" in problems[0]


@pytest.mark.parametrize("model, kw", [
    ({"provider": "anthropic"}, {}), ({"provider": "openrouter", "default": "google/gemini-3-pro"}, {}),
    ({"provider": "gemini"}, {"own": ("gemini",)}),                          # an endpoint of the profile's own
    ({"provider": "gemini"}, {"chain": ("anthropic",)}),                     # a fallback answers
    ({"provider": "anthropic"}, {"env": {"HERMES_INFERENCE_PROVIDER": "gemini"}}),    # model.provider wins
    ({"provider": "anthropic"}, {"used": True, "env": {"GEMINI_API_KEY": "k"}}),     # a Gemini side route
    ({"default": "m"}, {"used": True, "env": {"GEMINI_API_KEY": "k", "ANTHROPIC_API_KEY": "k"}}),   # another key
    ({"default": "m"}, {"used": True, "env": {"GEMINI_API_KEY": "k"}, "auth": '{"active_provider": "nous"}'}),
    ({"default": "m"}, {"used": True, "env": {"GEMINI_API_KEY": "k"},
                        "auth": '{"credential_pool": {"gemini": [{}], "openrouter": [{"api_key": "k"}]}}'}),
    ({"default": "m"}, {"used": True, "env": {"GEMINI_API_KEY": "k"},                 # every profile falls back to it
                        "root_auth": '{"credential_pool": {"openrouter": [{"access_token": "k"}]}}'}),
    ({"default": "m", "base_url": "http://127.0.0.1:1234/v1"}, {"used": True, "env": {"GEMINI_API_KEY": "k"}}),
    ({"provider": "anthropic"}, {"channels": {"1": {"provider": "openrouter"}, "2": {"model": "m"}, "3": "x"}}),
    ({"provider": "anthropic"}, {"channels": {"1": {"provider": "gemini"}}, "own": ("gemini",)}),
    ({"default": "m"}, {}), (None, {}),                                      # nothing to say: no provider at all
])
def test_a_model_that_answers_without_such_a_plugin_is_none(providers, model, kw):
    assert providers(model, **kw) == []


def test_what_a_profile_does_not_inherit_is_no_credential_hermes_could_pick_a_provider_by(providers):
    """An OpenRouter credential of the Hermes root's keeps the finding away only where the check does not ask for
    ``auth.inherit_default_logins: false``. One of the profile's own does on every Hermes."""
    rows = '{"credential_pool": {"openrouter": [{"access_token": "k"}]}}'
    case = {"used": True, "env": {"GEMINI_API_KEY": "k"}}
    for defaults in ({}, {"auth": {"adopt_external_logins": True}}):
        assert providers({"default": "m"}, root_auth=rows, defaults=defaults, **case) == [], defaults
    for defaults in ({"auth": {"inherit_default_logins": True}}, {"auth": {"inherit_default_logins": False}}, None):
        (problem,) = providers({"default": "m"}, root_auth=rows, defaults=defaults, **case)
        assert "the only credential Hermes could pick one by" in problem, defaults
        assert len(providers({"default": "m"}, root_auth="{broken", defaults=defaults, **case)) == 1, defaults       # nor is it read
    assert providers({"default": "m"}, root_auth="{broken", defaults={}, **case) == []
    assert providers({"default": "m"}, root_auth=rows, auth=rows, defaults={"auth": {"inherit_default_logins": True}}, **case) == []


def test_a_fallback_from_a_plugin_no_member_profile_runs_does_not_answer_either(providers):
    assert len(providers({"provider": "gemini"}, chain=("google", "copilot"))) == 1


def test_a_key_of_such_a_provider_alone_is_a_problem_where_no_provider_is_named(providers):
    """Hermes picks the main provider by the key it finds where ``model.provider`` names none; the only one is for a
    provider of a plugin turned off for members."""
    pooled = '{"version": 1, "providers": {}, "credential_pool": {"gemini": [{"source": "env:GEMINI_API_KEY"}]}}'
    for model, auth in (({"default": "m"}, None), ({"default": "m", "provider": "auto"}, None), ({"default": "m"}, pooled)):
        problems = providers(model, used=True, env={"GEMINI_API_KEY": "k"}, auth=auth)
        assert len(problems) == 1 and "the only credential Hermes could pick one by" in problems[0], problems


def test_the_check_names_such_a_provider_once(world, monkeypatch, providers):
    """The check has the finding; where Hermes would install the plugin, that finding names what selects it already."""
    providers({"provider": "gemini"})
    config = {**world.read("members"), "model": {"provider": "gemini", "default": "m"}}
    world.write("members", config)
    monkeypatch.setattr(hermes_api, "left_core_installs", lambda home: [])
    problems = restricted.home_problems("members", world.home("members"), config=config)
    assert len([p for p in problems if "would get no answer" in p]) == 1, problems
    monkeypatch.setattr(hermes_api, "left_core_installs", lambda home: [("google", "Google")])
    problems = restricted.home_problems("members", world.home("members"), config=config)
    assert not [p for p in problems if "would get no answer" in p] and any("'google' plugin" in p for p in problems)


def test_a_channels_own_provider_from_such_a_plugin_is_a_problem_beside_a_main_one_that_answers(providers):
    """``discord.channel_overrides.<id>.provider``: Hermes resolves it without a fallback
    (gateway/run_turn_prepare.py:_resolve_channel_runtime), so members of that channel get no answer though the rest of
    the profile answers (the fremd review of 4.2.7)."""
    problems = providers({"provider": "anthropic"}, chain=("openrouter",),
                         channels={"111": {"provider": "Gemini", "model": "m"}, "222": {"provider": "gemini"},
                                   "333": {"provider": "anthropic"}})
    assert len(problems) == 1 and "111, 222" in problems[0] and "333" not in problems[0], problems
    assert "members in those channels would get no answer" in problems[0]


# ── the folder of the profile's browser ──────────────────────────────────────────────────────────────

def _with_browser_folder(world, monkeypatch, value) -> Path:
    """The member profile with ``value`` as ``browser.user_data_dir``, its Hermes root reached through a link too (as
    ``~/.hermes`` often is) and a link in the user's home into a cache folder."""
    home = world.home("members")
    monkeypatch.setenv("HOME", str(world.root.parent))
    (world.root.parent / "hermes").symlink_to(world.root)
    (world.root.parent / "pictures").symlink_to(home / "cache")
    if isinstance(value, str):
        value = value.format(home=home, root=world.root)
    world.write("members", {**world.read("members"), "browser": {"user_data_dir": value}})
    return home


@pytest.mark.parametrize("folder", [
    "cache/documents/browser", "cache/documents", "./cache/../cache/images", "attachments/b", "images", "composer-pastes",
    "cache/a-folder-hermes-adds", "{home}/document_cache/b", "~/hermes/profiles/members/cache/audio",
    "{home}/downloads/connectors/b", "../../cache/documents/b", "../other/cache/videos", "{root}/kanban/attachments/b",
    "{root}/kanban/boards/b1/attachments", "ctx_discord_policy/workspace/browser", "~/pictures", "  cache/documents ",
    # around one: the profile's home, the root, a folder with both, the profiles' folder and a new one in it, which Hermes
    # takes for a profile's home
    "{home}", ".", "{root}", "{root}/..", "{root}/profiles", "{root}/profiles/browser"])
def test_the_browsers_folder_is_refused_where_its_files_could_reach_members(world, monkeypatch, folder):
    """``browser.user_data_dir`` holds the logins of the browser on the profile's Bot Desktop, and Hermes attaches a file
    from its media caches to a member's answer that names it, whatever ``gateway.strict`` says. Red on 4.2.12: each passed.
    No entry of the operator opens it."""
    _with_browser_folder(world, monkeypatch, folder)
    for unlocked in ((), ("browser.user_data_dir", "browser")):
        result = check(world, unlocked=unlocked)
        assert [(f.path, f.kind) for f in result.findings] == [("browser.user_data_dir", "locked")], result.problems
        assert "remove the key" in result.problems[0] and not result.findings[0].unlockable


@pytest.mark.parametrize("folder", [
    "", None, "browser", "bot-desktop/browser-profile", "~/browser", "~/cache/documents", "/srv/browser", "{home}/cache-of-mine",
    "{root}/browser", "../other/browser", "ctx_discord_policy-browser", [], False])
def test_the_browsers_folder_elsewhere_passes(world, monkeypatch, folder):
    _with_browser_folder(world, monkeypatch, folder)
    assert check(world).ok, check(world).problems


def test_a_browsers_folder_that_is_no_path_is_refused(world, monkeypatch):
    _with_browser_folder(world, monkeypatch, "a" + chr(0) + "b")
    assert len(check(world).problems) == 1 and "is no path of a folder" in check(world).problems[0]


@pytest.mark.parametrize("link, folder", [
    ("{home}/cache", "cache/documents/b"), ("{home}/cache", "{disk}/documents/b"), ("{home}/cache/images", "{disk}/b"),
    ("{home}/downloads/connectors", "{disk}"), ("{root}/cache", "{disk}/videos/b"), ("{root}/profiles/third", "../third/cache/audio/b"),
    ("{root}/profiles/third", "{disk}/cache/audio/b"), ("{root}/kanban/boards/b1/attachments", "{disk}/b")])
def test_a_folder_hermes_hands_out_that_is_a_link_is_followed(world, monkeypatch, tmp_path, link, folder):
    """A cache or a profile kept on another disk (the fresh review of 4.2.13): Hermes follows both sides
    (gateway/platforms/base.py:validate_media_delivery_path)."""
    home, disk = world.home("members"), tmp_path / "disk"
    disk.mkdir()
    where = Path(link.format(home=home, root=world.root))
    shutil.rmtree(where, ignore_errors=True)
    where.parent.mkdir(parents=True, exist_ok=True)
    where.symlink_to(disk)
    folder = folder.format(disk=disk)
    assert restricted.browser_folder_problem(home, folder) is not None
    assert restricted.browser_folder_problem(home, str(tmp_path / "elsewhere")) is None


@pytest.mark.parametrize("link", [
    "{root}/image_cache", "{home}/cache", "{home}/cache/images", "{home}/images", "{home}/downloads/connectors",
    "{root}/profiles/third/cache/documents", "{root}/kanban/attachments", "{root}/kanban/boards",
    "{root}/kanban/boards/b1/attachments", "{home}/ctx_discord_policy"])
@pytest.mark.parametrize("inside", ["", "/Default", "/Default/deep/er"])
def test_a_folder_hermes_hands_out_that_leads_into_the_browsers_folder_is_refused(world, tmp_path, link, inside):
    """The review bot on PR #871: with ``image_cache`` a link to ``<browser's folder>/Default``, Hermes attaches
    ``Default/Cookies`` though the browser's folder is in none of its own."""
    home, browser = world.home("members"), tmp_path / "private" / "browser"
    (tmp_path / "private" / ("browser" + inside)).mkdir(parents=True)
    where = Path(link.format(home=home, root=world.root))
    shutil.rmtree(where, ignore_errors=True)
    where.parent.mkdir(parents=True, exist_ok=True)
    where.symlink_to(f"{browser}{inside}")
    problem = restricted.browser_folder_problem(home, str(browser))
    assert problem is not None and "remove the key" in problem
    assert restricted.browser_folder_problem(home, str(tmp_path / "private" / "browser-2")) is None


def test_a_boards_folder_not_there_yet_behind_a_link_is_refused(world, tmp_path):
    """The browser makes its folder: ``kanban/boards`` kept on another disk, a board without attachments so far."""
    disk = tmp_path / "disk"
    (disk / "b1").mkdir(parents=True)
    (world.root / "kanban").mkdir()
    (world.root / "kanban" / "boards").symlink_to(disk)
    assert restricted.browser_folder_problem(world.home("members"), str(disk / "b1" / "attachments" / "browser")) is not None


@pytest.mark.parametrize("target, refused", [("{home}/cache/documents", True), ("{root}/image_cache/b", True),
                                             ("{tmp}/elsewhere", False), ("{home}/bot-desktop", False)])
def test_a_link_in_the_browsers_folder_into_one_hermes_hands_out_is_refused(world, tmp_path, target, refused):
    """The other way round: the browser's ``Default`` is the link. Chromium's own ``SingletonLock``, a link to no file, is
    none."""
    home, browser = world.home("members"), tmp_path / "private" / "browser"
    browser.mkdir(parents=True)
    (browser / "SingletonLock").symlink_to("a-host-4711")
    (browser / "Default").symlink_to(target.format(home=home, root=world.root, tmp=tmp_path))
    assert (restricted.browser_folder_problem(home, str(browser)) is not None) == refused


@pytest.mark.parametrize("platform, refused", [("linux", False), ("darwin", True), ("win32", True)])
def test_a_folder_written_in_another_case_is_the_same_where_the_system_finds_it_by_any(world, monkeypatch, platform, refused):
    """The review bot on PR #871: on Linux ``Cache/Documents`` is another folder than ``cache/documents``."""
    monkeypatch.setattr(sys, "platform", platform)
    assert (restricted.browser_folder_problem(world.home("members"), "Cache/Documents/b") is not None) == refused


def test_the_browsers_folder_of_a_root_that_is_a_profile_of_none_is_looked_at_in_that_home(world):
    """A home outside ``profiles/`` (a custom HERMES_HOME) is a root of its own."""
    assert restricted.browser_folder_problem(world.root, "cache/documents") is not None
    assert restricted.browser_folder_problem(world.root, "browser") is None
