"""What else a member profile can switch on, through Hermes' own code (4.2.4).

* A platform block of the member profile, by any key Hermes reads as one: ``gateway.<key>`` in another case or by a
  bundled plugin's manifest name, and credentials in a top-level block that a platform plugin's ``is_connected``
  accepts without ``enabled`` or a token. Read through ``gateway.config.load_gateway_config`` inside Hermes' runtime
  scope of the member profile, the loader a multiplexing gateway runs for every served profile
  (``gateway/run_adapters.py:_load_secondary_profile_config``).
* A feature that left Hermes' core (``hermes_cli/left_core_migration``): for a home Hermes counts as using one
  (``feature_in_use``), it installs the feature's catalog plugin into the home by itself at the next agent or gateway
  start. Each trigger is shown with Hermes' own predicate, then refused by the check.
* ``.env`` names that switch a platform on through the member profile's secret scope.

The red half of each test shows the gap on Hermes; the check then reports it, whatever the operator allows.
"""

from __future__ import annotations

import contextlib
import copy
import importlib
import json
import os
import shutil
import stat
import sys
import threading
import time
from pathlib import Path

import pytest

from contract.test_member_profile import (_edit_member_config, _fake_llm, _member_dotenv, _member_plain, _member_source,
                                          _session_agent, _session_store, _session_turn, _test_home, _turn_tools)
from contract.test_without_plugin import _forget_plugin_modules, build_world, event_for, install_in, message


def _check(w, unlocked=()):
    from dsp.managed import restricted

    try:
        return restricted.check("members", w.root, unlocked=list(unlocked))
    finally:
        _forget_plugin_modules()


def _home(w) -> Path:
    return w.root / "profiles" / "members"


def _enabled_platforms(w, mid: int) -> set[str]:
    """The platforms Hermes' gateway loader enables for the member profile, in that profile's runtime scope (its .env
    bound as the secret scope). The loader bridges settings into the process environment: restored afterwards."""
    from gateway.config import load_gateway_config
    from gateway.run import _profile_runtime_scope

    before = dict(os.environ)
    event = event_for(w, message(w, w.d.member, w.d.channel, mid, "hello"))
    try:
        with _profile_runtime_scope(w.runner._resolve_profile_home_for_source(event.source)):
            config = load_gateway_config()
        return {p.value for p, c in config.platforms.items() if c.enabled}
    finally:
        for key in [k for k in os.environ if k not in before]:
            del os.environ[key]
        os.environ.update(before)


# ── platform blocks by any key Hermes reads ─────────────────────────────────────────────────────────────

PLATFORM_BLOCKS = [
    # Platform(key) compares stripped and lower case: gateway.Discord is Discord's block
    ("gateway_key_in_another_case", {"gateway": {"Discord": {"enabled": True}}}, "discord",
     ["gateway.Discord", "gateway"], {"gateway.Discord.enabled"}),
    # credentials alone: Teams' is_connected accepts them, the plugin-enable pass switches Teams on
    ("credentials_in_a_top_level_block", {"teams": {"client_id": "a", "client_secret": "b", "tenant_id": "c"}},
     "teams", ["teams"], {"teams.client_id", "teams.client_secret", "teams.tenant_id"}),
]


@pytest.mark.parametrize("change, platform, unlocked, paths", [c[1:] for c in PLATFORM_BLOCKS],
                         ids=[c[0] for c in PLATFORM_BLOCKS])
def test_red_a_platform_block_switches_a_bot_on_by_any_key_hermes_reads_and_the_check_refuses_it(
        hermes, tmp_path, monkeypatch, change, platform, unlocked, paths):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    assert platform not in _enabled_platforms(w, 430)

    def edit(doc):
        for key, value in change.items():
            if isinstance(doc.get(key), dict) and isinstance(value, dict):
                doc[key].update(value)
            else:
                doc[key] = value
    _edit_member_config(w, edit)
    assert platform in _enabled_platforms(w, 431)                       # the gap: a bot of the member profile's own
    result = _check(w, unlocked)
    assert {(f.path, f.kind) for f in result.findings} == {(p, "locked") for p in paths}, result.problems


def test_red_a_platform_block_by_any_manifest_name_of_the_running_hermes_is_refused(hermes, tmp_path, monkeypatch):
    """A bundled platform plugin's manifest name names its directory's platform (``Platform._missing_``: ``Irc-Platform`` is
    IRC): for every one the running Hermes ships, ``gateway.<manifest name>`` in another case switches the platform on, and
    the check refuses it. The manifest name of a platform that left core (``retired_platform_keys``) switches none on
    without its plugin, and is refused all the same."""
    from gateway.config import Platform

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    shipped = dict(Platform._scan_bundled_plugin_platforms()[1])
    try:
        from hermes_cli.left_core_migration import retired_platform_keys
        left = {key: value for key, value in retired_platform_keys().items() if key.endswith("-platform")}
    except ImportError:
        left = {}
    assert shipped and "irc-platform" in {**shipped, **left} and not set(shipped) & set(left)
    before = _enabled_platforms(w, 432)
    own = dict(_member_plain(w)["gateway"])                             # what the plugin prepares there stays
    paths = {}
    for number, (key, platform) in enumerate(sorted({**shipped, **left}.items())):
        paths[f"gateway.{key.title()}.enabled"] = key
        _edit_member_config(w, lambda doc: doc.update(gateway={**own, key.title(): {"enabled": True}}))
        on = _enabled_platforms(w, 7000 + number) - before
        assert on == ({platform} - before if key in shipped else set()), (key, on)   # the gap: a bot of the profile's own
    _edit_member_config(w, lambda doc: doc.update(gateway={**own, **{key.title(): {"enabled": True} for key in paths.values()}}))
    result = _check(w, ["gateway", *(f"gateway.{key.title()}" for key in paths.values())])
    assert {(f.path, f.kind) for f in result.findings} == {(path, "locked") for path in paths}, result.problems
    hermes.write_report("manifest-names", {"shipped": sorted(shipped), "left_core": sorted(left)})


# ── top-level blocks under a key Hermes does not read ─────────────────────────────────────────────────────
# Hermes reads a top-level platform block only under the platform's own key, exactly as written
# (gateway/config_loader.py:platform_section, yaml_cfg.get(name); _merge_yaml_platform_blocks bridges a bundled
# platform's block by its folder name, exactly). The check lets such a block through except for its enabled, token and
# api_key (_UNKNOWN_HEAD_RULES), and a manifest name is a platform head of its own (locked as a whole). These cases pin
# that Hermes switches nothing on from them: red here is a gap, and the block is then to be locked.

TEAMS_CREDENTIALS = {"client_id": "a", "client_secret": "b", "tenant_id": "c"}


def _enabled_alone(home: Path) -> set[str]:
    """The platforms Hermes' gateway loader enables for a run of Hermes in this profile alone (its home bound as
    Hermes' home, ``load_gateway_config``). The loader bridges settings into the process environment: restored."""
    from gateway.config import load_gateway_config
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    before = dict(os.environ)
    token = set_hermes_home_override(str(home))
    try:
        return {p.value for p, c in load_gateway_config().platforms.items() if c.enabled}
    finally:
        reset_hermes_home_override(token)
        for key in [k for k in os.environ if k not in before]:
            del os.environ[key]
        os.environ.update(before)


def _blocks(home: Path):
    """The platforms Hermes' one reader of a saved platform block outside the gateway finds a block for
    (``gateway.config_loader.platform_blocks``: cron, the left-core migration); None where this Hermes has no such
    reader (0.23.2)."""
    try:
        from gateway.config_loader import platform_blocks
    except ImportError:
        return None
    return set(platform_blocks(home))


TOP_LEVEL_SPELLINGS = [
    # key, block, platform, whether the check lets the block through with the operator's entry for the key
    ("teams_capitalised", "Teams", TEAMS_CREDENTIALS, "teams", True),
    ("teams_upper_case", "TEAMS", TEAMS_CREDENTIALS, "teams", True),
    ("teams_with_spaces", " teams ", TEAMS_CREDENTIALS, "teams", False),
    ("teams_by_manifest_name", "teams-platform", TEAMS_CREDENTIALS, "teams", False),
    ("teams_by_manifest_name_capitalised", "Teams-Platform", TEAMS_CREDENTIALS, "teams", True),
    ("discord_capitalised", "Discord", {"enabled": True, "token": "t"}, "discord", False),
    ("discord_with_spaces", " discord ", {"enabled": True, "token": "t"}, "discord", False),
]


@pytest.mark.parametrize("key, block, platform, passes", [c[1:] for c in TOP_LEVEL_SPELLINGS],
                         ids=[c[0] for c in TOP_LEVEL_SPELLINGS])
def test_a_top_level_block_under_another_spelling_switches_no_platform_on(hermes, tmp_path, monkeypatch, key, block,
                                                                         platform, passes):
    """W4-NERF's question on PR #714: ``Teams: {client_id, client_secret, tenant_id}`` with the operator's entry
    ``Teams`` passes the check, ``teams:`` is locked. Hermes switches no platform on from such a block, in the routed
    scope of the member profile (the loader a multiplexing gateway runs for it) and in a run of Hermes in the profile
    alone, and finds no block for the platform in it; the same block under the platform's own key does (the control)."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = _home(w)
    if platform not in hermes_api_platform_names():
        pytest.skip(f"this Hermes takes no platform {platform}")
    routed, alone, blocks = _enabled_platforms(w, 440), _enabled_alone(home), _blocks(home)
    assert platform not in routed | alone
    _edit_member_config(w, lambda doc: doc.update({key: dict(block)}))
    assert platform not in _enabled_platforms(w, 441)                   # not in the member profile's routed scope
    assert platform not in _enabled_alone(home)                         # nor in a run of the profile alone
    assert _blocks(home) == blocks, (_blocks(home), blocks)               # nor a block Hermes' reader finds
    result = _check(w, [key])
    found = {(f.path, f.kind) for f in result.findings}
    if passes:
        assert not {f for f in found if f[0] == key or f[0].startswith(key + ".")}, result.problems
    _edit_member_config(w, lambda doc: (doc.pop(key, None), doc.update({platform: dict(block)})))
    on = _enabled_platforms(w, 442) | _enabled_alone(home)
    if platform == "teams" or platform in on:                           # the control: the platform's own key reads it
        assert platform in on and (blocks is None or platform in _blocks(home)), (on, _blocks(home))
    slug = "".join(c if c.isalnum() else "_" for c in key)
    hermes.write_report(f"top-level-{slug}", {"key": key, "routed": sorted(routed), "control_enabled": sorted(on)})


def hermes_api_platform_names() -> frozenset:
    from dsp import hermes_api

    try:
        return hermes_api.platform_names()
    finally:
        _forget_plugin_modules()


def test_no_top_level_block_under_another_spelling_of_any_platform_name_is_read(hermes, tmp_path, monkeypatch):
    """The class: for every name Hermes takes as a platform (and every manifest name), a top-level block under that
    name in another case or with spaces, holding a switch, a token and credentials, switches nothing on in either
    loader and is no block Hermes' reader finds."""
    from gateway.config import Platform

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = _home(w)
    names = set(hermes_api_platform_names())
    aliases = set(Platform._scan_bundled_plugin_platforms()[1])
    spellings = {s for n in names | aliases for s in (n.title(), n.upper(), f" {n} ", f"{n} ") if s != n} - names
    blocks = {"enabled": True, "token": "t", "api_key": "k", **TEAMS_CREDENTIALS}
    routed, alone, found = _enabled_platforms(w, 443), _enabled_alone(home), _blocks(home)
    _edit_member_config(w, lambda doc: doc.update({s: dict(blocks) for s in sorted(spellings)}))
    assert _enabled_platforms(w, 444) == routed
    assert _enabled_alone(home) == alone
    assert _blocks(home) == found, (_blocks(home), found)
    hermes.write_report("top-level-spellings", {"spellings": len(spellings), "names": len(names)})


def test_red_the_microsoft_graph_webhook_switch_in_the_member_env_turns_the_platform_on_and_is_locked(
        hermes, tmp_path, monkeypatch):
    """``MSGRAPH_WEBHOOK_ENABLED`` is read through the profile's secret scope (``gateway/config_env.py:_msgraph_webhook``,
    ``gateway.config._getenv``); Hermes' own list of .env names does not classify it."""
    monkeypatch.delenv("MSGRAPH_WEBHOOK_ENABLED", raising=False)
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    try:
        from gateway.config_env import _msgraph_webhook  # noqa: F401
    except ImportError:                                  # an older Hermes: the switch is read elsewhere or not at all
        pytest.skip("this Hermes has no gateway/config_env.py")
    _member_dotenv(w, "MSGRAPH_WEBHOOK_ENABLED=true\n")
    assert "msgraph_webhook" in _enabled_platforms(w, 432)
    result = _check(w, ["env:MSGRAPH_WEBHOOK_ENABLED"])
    assert [(f.path, f.kind) for f in result.findings] == [("env:MSGRAPH_WEBHOOK_ENABLED", "locked")], result.problems


# ── features that left Hermes' core ─────────────────────────────────────────────────────────────────────

def _rows():
    """Hermes' left-core rows by plugin; {} only for a Hermes without the module (any other failure is red)."""
    try:
        from hermes_cli.left_core_migration import LEFT_CORE
    except ModuleNotFoundError as exc:
        if exc.name != "hermes_cli.left_core_migration":
            raise
        return {}
    return {row.plugin: row for row in LEFT_CORE}


def _in_use(home: Path) -> set[str]:
    from hermes_cli.left_core_migration import feature_in_use

    return {plugin for plugin, row in _rows().items() if feature_in_use(row, home, process_env=False)}


def test_a_member_profile_as_the_plugin_prepares_it_uses_no_feature_that_left_hermes_core(hermes, tmp_path,
                                                                                          monkeypatch):
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    if not _rows():
        pytest.skip("this Hermes moves no feature out of its core")
    assert _in_use(_home(w)) == set()
    assert _check(w).ok


def _camofox_selected(w):
    _edit_member_config(w, lambda doc: doc.setdefault("browser", {}).update(cloud_provider="camofox"))


def _camofox_address(w):
    _member_dotenv(w, "CAMOFOX_URL=http://127.0.0.1:9377\n")


def _spotify_toolset(w):
    _edit_member_config(w, lambda doc: doc.setdefault("platform_toolsets", {}).update(telegram=["spotify"]))


def _homeassistant_toolset(w):
    _edit_member_config(w, lambda doc: doc.update(toolsets=["hermes-homeassistant"]))


def _homeassistant_token(w):
    _member_dotenv(w, "HASS_TOKEN=t\n")


def _qqbot_credentials(w):
    _member_dotenv(w, "QQ_APP_ID=a\nQQ_CLIENT_SECRET=b\n")


def _import_sources(w):
    (_home(w) / "import-sync.json").write_text("{}", encoding="utf-8")


def _spotify_login(w):
    (_home(w) / "auth.json").write_text(json.dumps({"providers": {"spotify": {"access_token": "x"}}}),
                                        encoding="utf-8")


def _copilot_provider(w):
    _edit_member_config(w, lambda doc: doc.setdefault("model", {}).update(provider="copilot"))


TRIGGERS = [
    ("camofox_selected", _camofox_selected, "camofox", [], {("browser.cloud_provider", "locked")}),
    ("camofox_address", _camofox_address, "camofox", ["env:CAMOFOX_URL"], {("env:CAMOFOX_URL", "locked")}),
    ("spotify_toolset", _spotify_toolset, "spotify", ["platform_toolsets.telegram"],
     {("platform_toolsets.telegram", "locked")}),
    ("homeassistant_toolset", _homeassistant_toolset, "homeassistant", ["toolsets"], {("toolsets", "locked")}),
    ("homeassistant_token", _homeassistant_token, "homeassistant", ["env:HASS_TOKEN"],
     {("env:HASS_TOKEN", "locked")}),
    ("qqbot_credentials", _qqbot_credentials, "qqbot", ["env:QQ_APP_ID", "env:QQ_CLIENT_SECRET"],
     {("env:QQ_APP_ID", "locked"), ("env:QQ_CLIENT_SECRET", "locked")}),
    ("import_sources", _import_sources, "agent-importers", [], set()),
    ("spotify_login", _spotify_login, "spotify", [], set()),
    ("copilot_provider", _copilot_provider, "github-copilot", [], set()),
]


@pytest.mark.parametrize("make, plugin, unlocked, found", [t[1:] for t in TRIGGERS], ids=[t[0] for t in TRIGGERS])
def test_red_what_hermes_counts_as_use_of_a_feature_that_left_its_core_is_refused(hermes, tmp_path, monkeypatch,
                                                                                  make, plugin, unlocked, found):
    """For a home that uses such a feature Hermes installs its plugin into the home by itself
    (``hermes_cli/left_core_migration``: at agent start, ``agent/agent_init.py:_load_tools``, also in a member's routed
    turn, and for every served profile at gateway start, ``gateway/run_startup.py:recover_left_core_in``), before any
    check of the plugin runs. The check reports the key it knows, and every feature Hermes counts as used."""
    for name in ("CAMOFOX_URL", "HASS_TOKEN", "QQ_APP_ID", "QQ_CLIENT_SECRET", "HERMES_INFERENCE_PROVIDER"):
        monkeypatch.delenv(name, raising=False)
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    rows = _rows()
    if plugin not in rows:
        pytest.skip(f"{plugin} has not left this Hermes' core")
    make(w)
    assert plugin in _in_use(_home(w))                                  # the gap: Hermes would install the plugin
    result = _check(w, unlocked)
    assert found <= {(f.path, f.kind) for f in result.findings}, result.problems
    assert any(f"'{plugin}' plugin" in p for p in result.problems), result.problems


@pytest.mark.parametrize("stamp", ["before", "current"])
@pytest.mark.parametrize("place", ["another platform's row", "toolsets"])
@pytest.mark.parametrize("platform", ["raft", "simplex", "sms", "irc"])
def test_the_toolset_of_a_platform_is_refused_where_the_platform_left_hermes_core_and_only_there(
        hermes, tmp_path, monkeypatch, platform, place, stamp):
    """``hermes-<platform>`` selected for the command line or in ``toolsets``. Where Hermes' core ships the platform (0.23.2
    to 1.1.2) that is a toolset of its own: a member profile with it passes. Where the platform left core (main since
    config version 66, IRC since 68), Hermes counts it as use of the platform's plugin: refused, whatever the operator
    allows, also where the profile's stamp rules out that Hermes installs the plugin."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    row = _rows().get(platform)
    name = f"hermes-{platform}"
    number = _latest_stamp() if stamp == "current" else (row.left_at if row is not None else _latest_stamp()) - 1
    path = "toolsets" if place == "toolsets" else "platform_toolsets.cli"

    def select(doc):
        doc["_config_version"] = number
        if place == "toolsets":
            doc["toolsets"] = [name]
        else:
            doc.setdefault("platform_toolsets", {})["cli"] = [name]
    _edit_member_config(w, select)
    result = _check(w, [path, path.split(".")[0]])
    if row is None:
        assert result.ok, result.problems
        return
    assert platform in _in_use(_home(w))
    assert (path, "locked") in {(f.path, f.kind) for f in result.findings}, result.problems
    assert any(f"names {name}" in f.text for f in result.findings if f.path == path), result.problems
    # its own platform's row is no use, for Hermes and for the check
    _edit_member_config(w, lambda doc: (doc.pop("toolsets", None),
                                        doc.update(platform_toolsets={"discord": doc["platform_toolsets"]["discord"],
                                                                      platform: [name]})))
    assert platform not in _in_use(_home(w))
    result = _check(w)
    assert result.ok, result.problems


def _left_core_reads_toolset_text() -> bool:
    """Whether Hermes' left-core reader takes a toolset list saved as text (``homes._toolset_listed`` parses it with
    ``parse_platform_toolsets_value``, 1.0.4 and newer); 0.23.2's reads a YAML list only (the parser exists there,
    but only its toolset conversion uses it)."""
    try:
        from hermes_cli.left_core_migration.homes import _toolset_listed
    except ImportError:
        return False
    return "parse_platform_toolsets_value" in _toolset_listed.__code__.co_names


SPOTIFY_TEXTS = ['["spot" "ify"]', r'["\x73potify"]', r'["\u0073potify"]']


@pytest.mark.parametrize("text", SPOTIFY_TEXTS, ids=["adjacent_literals", "hex_escape", "unicode_escape"])
def test_red_a_toolset_list_saved_as_text_names_spotify_as_hermes_reads_it_and_the_key_is_refused(
        hermes, tmp_path, monkeypatch, text):
    """``platform_toolsets.telegram`` saved as text: Hermes 1.0.4 and newer parse it as a Python literal
    (``hermes_cli/toolset_validation.py:parse_platform_toolsets_value``), join adjacent literals, decode escapes, and
    count Spotify as selected (``spotify_in_use``); 0.23.2 reads no list there. The allowlist's rule for the key reads
    it as the newer ones do and refuses it on every version, whatever the operator allows (red before: it found the name-like parts only, "spot", "ify",
    "x73potify", and the key passed; only Hermes' own reading of the home caught it)."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    rows = _rows()
    if "spotify" not in rows:
        pytest.skip("spotify has not left this Hermes' core")
    _edit_member_config(w, lambda doc: doc.setdefault("platform_toolsets", {}).update(telegram=text))
    if _left_core_reads_toolset_text():                                 # 1.0.4 and newer read a list from text
        from hermes_cli.toolset_validation import parse_platform_toolsets_value

        assert "spotify" in parse_platform_toolsets_value(text)
        assert "spotify" in _in_use(_home(w))                           # Hermes counts Spotify as selected
    else:                                                               # 0.23.2 reads a YAML list only there
        assert "spotify" not in _in_use(_home(w))
    result = _check(w, ["platform_toolsets.telegram", "platform_toolsets"])
    assert ("platform_toolsets.telegram", "locked") in {(f.path, f.kind) for f in result.findings}, result.problems


def test_red_camofox_selected_in_a_home_from_before_the_split_is_one_hermes_installs_the_plugin_into(
        hermes, tmp_path, monkeypatch):
    """Camofox left core at config version 52: Hermes installs its plugin into a home stamped below that, or without a
    stamp (``migrate.py:_predates_split``). ``_config_version`` is allowed (Hermes' schema stamp)."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    row = _rows().get("camofox")
    if row is None:
        pytest.skip("camofox has not left this Hermes' core")
    try:
        from hermes_cli.left_core_migration.migrate import _predates_split
    except ImportError:
        from hermes_cli.left_core_migration import _predates_split  # type: ignore[no-redef,attr-defined]
    _edit_member_config(w, lambda doc: doc.update(_config_version=row.left_at - 1,
                                                  browser={"cloud_provider": "camofox"}))
    from hermes_cli.config_backend import read_config_doc

    if read_config_doc(_home(w) / "config.yaml").get("_config_version") != row.left_at - 1:
        pytest.skip("Hermes' writer stamps the file anew")
    assert _predates_split(_home(w), row) and "camofox" in _in_use(_home(w))
    result = _check(w, ["browser.cloud_provider", "browser"])
    assert ("browser.cloud_provider", "locked") in {(f.path, f.kind) for f in result.findings}, result.problems


# ── what Hermes' installer rules out: counted as used is not installed ─────────────────────────────────────

def _installer():
    """Hermes' left-core installer: ``hermes_cli/left_core_migration/migrate.py``, on 0.23.2 the module itself."""
    try:
        from hermes_cli.left_core_migration import migrate
    except ImportError:
        import hermes_cli.left_core_migration as migrate
    return migrate


def _hermes_installs(home: Path, tmp_path: Path, monkeypatch) -> set[str]:
    """The plugins Hermes' installer would install into ``home`` (``_pending``, what agent start, gateway start and
    ``hermes update`` install: every row it returns), asked in a copy of the home, because ``_pending`` also writes
    (the toolset scope, its markers). Its catalog is the tested checkout's (no fetch), recent failures are not waited
    out (``backoff`` off), the process environment does not count (a member profile is not the launch home)."""
    import shutil

    from hermes_cli import plugin_catalog

    monkeypatch.setattr(plugin_catalog, "fetch_live_catalog", lambda *args, **kwargs: None)
    copy = tmp_path / f"installer-copy-{len(list(tmp_path.glob('installer-copy-*')))}" / home.name
    shutil.copytree(home, copy, symlinks=True)
    return {row.plugin for row in _installer()._pending(copy, say=lambda _line: None, process_env=False,
                                                         backoff=False)}


def _ours(home: Path) -> set[str]:
    from dsp import hermes_api

    try:
        found = hermes_api.left_core_installs(home)
    finally:
        _forget_plugin_modules()
    assert found is not None
    return {plugin for plugin, _label in found}


def _every_row_used(monkeypatch) -> None:
    """Hermes counts the home as using every row: the predicate both Hermes' installer and the check ask, replaced,
    so that only what decides the install (the home's records, its stamp) differs between the states below."""
    import hermes_cli.left_core_migration as package

    def used(_feature, _home, *, process_env=False):
        return True
    monkeypatch.setattr(package, "feature_in_use", used)
    monkeypatch.setattr(_installer(), "feature_in_use", used)


def _latest_stamp() -> int:
    from hermes_cli.config import DEFAULT_CONFIG

    return int(DEFAULT_CONFIG["_config_version"])


INSTALLER_STATES = ["unstamped", "stamped_below_every_split", "stamped_current", "stamped_current_core_era_use",
                    "recorded_installed", "recorded_by_the_default_installer", "plugin_folders_present"]


@pytest.mark.parametrize("state", INSTALLER_STATES)
def test_the_check_leaves_out_a_left_core_row_only_where_hermes_installer_does_not_install_it(
        hermes, tmp_path, monkeypatch, state):
    """For every row and every state of the home ``_pending`` tells apart by the home's config.yaml and folders, the
    rows the check reports (``hermes_api.left_core_installs``) include every row Hermes' installer installs: the
    check never leaves out a row Hermes installs. Where the check leaves a row out, the reason is one that holds
    (a record Hermes only adds to, a stamp Hermes only raises); a plugin folder in the home rules nothing out for the
    check (it is a finding of its own, and gone it would be installed again where nothing records it)."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    rows = _rows()
    if not rows:
        pytest.skip("this Hermes moves no feature out of its core")
    home = _home(w)
    plugins = sorted(rows)
    latest = _latest_stamp()
    labs = {p for p, r in rows.items() if getattr(r, "labs", False)}
    split = {p for p, r in rows.items() if getattr(r, "left_at", 0)}
    installer = _installer()
    reads_default = "_DEFAULT_INSTALLED_KEY" in installer._pending.__code__.co_names
    changes = {
        "unstamped": {},
        "stamped_below_every_split": {"_config_version": 1},
        "stamped_current": {"_config_version": latest},
        "stamped_current_core_era_use": {"_config_version": latest, "_left_core_used": plugins},
        "recorded_installed": {"_config_version": 1, "_left_core_installed": plugins},
        "recorded_by_the_default_installer": {"_config_version": 1, "_default_plugins_installed": plugins},
        "plugin_folders_present": {"_config_version": 1},
    }[state]
    _edit_member_config(w, lambda doc: (doc.pop("_config_version", None), doc.update(changes)))
    if state == "plugin_folders_present":
        for plugin in plugins:
            (home / "plugins" / plugin).mkdir(parents=True, exist_ok=True)
            (home / "plugins" / plugin / "plugin.yaml").write_text(f"name: {plugin}\n", encoding="utf-8")
            (home / "plugins" / plugin / "__init__.py").write_text("", encoding="utf-8")
    from hermes_cli.config_backend import read_config_doc

    stamp = read_config_doc(home / "config.yaml").get("_config_version")
    if stamp != changes.get("_config_version"):
        pytest.skip("Hermes' writer stamps the file anew")
    _every_row_used(monkeypatch)
    ours = _ours(home)
    installs = _hermes_installs(home, tmp_path, monkeypatch)
    hermes.write_report(f"left-core-installer-{state}", {"check": sorted(ours), "hermes_installs": sorted(installs)})
    assert installs <= ours, sorted(installs - ours)                  # never a row Hermes installs left out
    expected = {
        "unstamped": set(plugins) - labs,
        "stamped_below_every_split": set(plugins),
        "stamped_current": set(plugins) - split,
        "stamped_current_core_era_use": set(plugins),
        "recorded_installed": set(),
        "recorded_by_the_default_installer": set() if reads_default else set(plugins),
        "plugin_folders_present": set(plugins),
    }[state]
    assert ours == expected, (sorted(ours - expected), sorted(expected - ours))
    if state in ("unstamped", "stamped_below_every_split"):
        assert installs, "Hermes' installer installs nothing here: the comparison would show nothing"


def _google_profile(hermes, tmp_path, monkeypatch, case: str) -> Path:
    """A profile as ``hermes profile create`` makes it (Hermes' catalog defaults installed and recorded, unless
    ``case`` ends in ``_without_defaults``: a home the default installer has not run in), set up by an operator from
    their own: a Google key in its .env (a provider key the plugin allows; Gemini as speech-to-text is allowed too),
    and ``case``: ``key_auto_provider`` (no main provider, so Hermes would pick the key's provider by itself),
    ``key_pinned_provider``, ``aux_gemini_pinned_main`` (a Gemini side route beside a pinned main provider)."""
    from contract.test_member_profile import _auto_enabled, _provision, _root

    for name in ("GEMINI_API_KEY", "GOOGLE_API_KEY", "OPENROUTER_API_KEY", "OPENAI_API_KEY",
                 "HERMES_INFERENCE_PROVIDER"):
        monkeypatch.delenv(name, raising=False)
    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, "model:\n  default: test-model\n  provider: anthropic\n")
    (root / ".env").write_text("GEMINI_API_KEY=AIzaSyA-0123456789abcdefghijklmnopqrstu\n"
                               "ANTHROPIC_API_KEY=sk-ant-0123456789abcdefghijklmnop\n", encoding="utf-8")
    from hermes_cli import default_plugins

    _provision("fresh")
    home = root / "profiles" / "fresh"
    install_in(home)
    entries = list(default_plugins.default_entries())
    if entries and not case.endswith("_without_defaults"):
        _auto_enabled(home, monkeypatch, entries)
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    try:
        doc = read_user_config_raw(home / "config.yaml")
        if case.startswith("key_auto_provider"):
            doc["model"] = {"default": "test-model"}
        else:
            doc["model"] = {"default": "test-model", "provider": "anthropic"}
        if case == "aux_gemini_pinned_main":
            doc["auxiliary"] = {"vision": {"provider": "gemini", "model": "g"}}
        doc["stt"] = {"enabled": True, "provider": "gemini"}
        atomic_config_replace(home / "config.yaml", doc)
    finally:
        reset_hermes_home_override(token)
    return root


def _apply_members(root: Path):
    """The plugin's apply, both phases (a restart between), for a server whose members go to profile ``fresh``;
    ``(admitted servers, why it refused or "")``."""
    from dsp.capabilities import Capabilities
    from dsp.managed.apply import Refused, apply
    from dsp.managed.desired import Desired, Server
    from dsp.managed.liveness import GatewayStart

    from contract.test_without_plugin import GUILD, OP

    desired = Desired(operators=(OP,), general_profile="fresh", caps=Capabilities(),
                      servers=(Server(GUILD, "active", "fresh", member_roles=(GUILD,)),))
    served = ("default", "fresh")
    try:
        apply(desired, root=root, start=GatewayStart(1, time.time() - 60, served))
        return apply(desired, root=root, start=GatewayStart(2, time.time() + 60, served)).admitted, ""
    except Refused as exc:
        return [], str(exc)
    finally:
        _forget_plugin_modules()


def _google_row():
    row = _rows().get("google")
    if row is None:
        pytest.skip("Google has not left this Hermes' core")
    return row


@pytest.mark.parametrize("case", ["key_auto_provider", "aux_gemini_pinned_main"])
def test_a_google_feature_hermes_counts_as_used_in_a_profile_it_installed_google_into_once_passes(
        hermes, tmp_path, monkeypatch, case):
    """Since Hermes 1.0.0 every new profile gets the Google plugin from Hermes' default installer, which records it
    (``_default_plugins_installed``); the plugin turns it off there (``plugins.disabled``). Hermes counts a Google key
    without a pinned main provider, or a Gemini side route, as use of Google, which left its core, but its installer
    does not install the plugin again into a home that recorded it once (``migrate.py:_pending``). The profile passes
    and its members are let in, as under 4.2.3 (red before: apply refused with "installs the 'google' plugin")."""
    from contract.test_without_plugin import GUILD

    row = _google_row()
    root = _google_profile(hermes, tmp_path, monkeypatch, case)
    home = root / "profiles" / "fresh"
    from hermes_cli.left_core_migration import feature_in_use

    if "google" not in (read := _recorded_defaults(home)):
        pytest.skip(f"this Hermes does not install Google into a new profile by default ({read})")
    assert feature_in_use(row, home, process_env=False)                 # Hermes counts the profile as using Google
    admitted, refused = _apply_members(root)
    from dsp.managed import restricted

    try:
        after = restricted.check("fresh", root)
    finally:
        _forget_plugin_modules()
    assert "google" not in _hermes_installs(home, tmp_path, monkeypatch)     # and does not install it
    assert not refused and admitted == [GUILD], refused
    assert after.ok, after.problems


def test_a_google_key_in_a_home_hermes_installs_google_into_stays_refused_and_names_the_remedy(hermes, tmp_path,
                                                                                               monkeypatch):
    """The key case in a home whose config.yaml records no install of the Google plugin (Hermes' default installer
    has not run there): Hermes' installer installs it at the next agent or gateway start, and the check refuses the
    profile, naming what selects it and the remedy, ``model.provider``."""
    row = _google_row()
    root = _google_profile(hermes, tmp_path, monkeypatch, "key_auto_provider_without_defaults")
    home = root / "profiles" / "fresh"
    from hermes_cli.left_core_migration import feature_in_use

    assert "google" not in _recorded_defaults(home)
    assert feature_in_use(row, home, process_env=False)
    if "google" not in _hermes_installs(home, tmp_path, monkeypatch):
        pytest.skip("this Hermes' catalog does not ship the Google plugin")
    admitted, refused = _apply_members(root)
    assert admitted == [] and "'google' plugin" in refused, refused
    assert "set model.provider" in refused, refused


@pytest.mark.parametrize("case", ["key_pinned_provider", "key_pinned_provider_without_defaults"])
def test_a_google_key_beside_a_pinned_main_provider_is_no_use_of_google(hermes, tmp_path, monkeypatch, case):
    """The counter-case: with ``model.provider`` set, Hermes does not count the key as use of Google, in a home with or
    without the default installer's record; the profile passes on 4.2.3 and 4.2.4."""
    from contract.test_without_plugin import GUILD

    row = _google_row()
    root = _google_profile(hermes, tmp_path, monkeypatch, case)
    from hermes_cli.left_core_migration import feature_in_use

    assert not feature_in_use(row, root / "profiles" / "fresh", process_env=False)
    admitted, refused = _apply_members(root)
    assert not refused and admitted == [GUILD], refused


# A stand-in for the Google plugin's provider code (no network, no dependency): it registers Hermes' name for Gemini.
_GEMINI_PROVIDER = """
from providers import register_provider
from providers.base import ProviderProfile
register_provider(ProviderProfile(name="gemini", aliases=("google", "google-gemini", "google-ai-studio"),
                                  env_vars=("GEMINI_API_KEY", "GOOGLE_API_KEY"),
                                  base_url="https://generativelanguage.googleapis.com/v1beta/openai"))
"""

_RESOLVE = """
import json, sys
from pathlib import Path
from gateway.config import Platform
from gateway.run import (_get_channel_override, _profile_runtime_scope, _resolve_runtime_agent_kwargs,
                         _resolve_runtime_agent_kwargs_for_provider)
from gateway.run_config_loaders import _profile_channel_overrides
home, channel = Path(sys.argv[1]), sys.argv[2]
with _profile_runtime_scope(home):
    try:
        found = _get_channel_override(_profile_channel_overrides(home, Platform.DISCORD), Platform.DISCORD, channel) \\
            if channel else None
        runtime = _resolve_runtime_agent_kwargs_for_provider(found.provider, target_model=found.model) if found \\
            else _resolve_runtime_agent_kwargs()
        print(json.dumps({"provider": runtime.get("provider")}))
    except Exception as exc:
        print(json.dumps({"error": str(exc)}))
"""


def _resolved_in_a_routed_turn(hermes, root: Path, home: Path, channel: str = "") -> dict:
    """The model provider the gateway resolves for a turn routed to ``home`` (``gateway/run.py:
    _resolve_runtime_agent_kwargs`` in the profile's runtime scope; ``channel``: for a turn in that Discord channel, whose
    own provider ``gateway/run_turn_prepare.py:_resolve_channel_runtime`` resolves), in a fresh process: ``{"provider"}``
    or ``{"error"}``. No model is called."""
    import subprocess
    import sys

    env = {k: v for k, v in os.environ.items() if not k.endswith(("_API_KEY", "_TOKEN"))}
    env.update(HERMES_HOME=str(root), PYTHONPATH=str(hermes.src), HERMES_DISABLE_LAZY_INSTALLS="1",
               AWS_EC2_METADATA_DISABLED="true")
    done = subprocess.run([sys.executable, "-c", _RESOLVE, str(home), channel], env=env, capture_output=True, text=True,
                          timeout=300, check=False)
    assert done.returncode == 0, done.stderr[-2000:]
    return json.loads(done.stdout.strip().splitlines()[-1])


ANTHROPIC = {"provider": "anthropic", "model": "claude-test"}


OPENROUTER_AT_THE_ROOT = {"version": 1, "credential_pool": {"openrouter": [
    {"id": "a1", "label": "x", "auth_type": "api_key", "priority": 0, "source": "manual",
     "access_token": "sk-or-v1-0123456789abcdef0123456789abcdef"}]}}


def test_a_key_of_a_turned_off_provider_beside_an_openrouter_login_at_the_root_is_none(hermes, tmp_path, monkeypatch):
    """The fremd review of 4.2.7: Hermes falls back to the OpenRouter credential pooled in the root's ``auth.json`` for a
    profile that names no provider (``hermes_cli/auth.py:read_credential_pool``), so its members do get an answer though
    the profile's own only key is Google's."""
    from contract.test_without_plugin import GUILD

    _google_row()
    root, home = _gemini_profile(hermes, tmp_path, monkeypatch, {}, [], ("GEMINI_API_KEY",))
    (root / "auth.json").write_text(json.dumps(OPENROUTER_AT_THE_ROOT), encoding="utf-8")
    admitted, refused = _apply_members(root)
    from hermes_cli.config import DEFAULT_CONFIG

    if "inherit_default_logins" in DEFAULT_CONFIG["auth"]:      # the apply wrote false there: that credential is not the profile's
        assert "error" in _resolved_in_a_routed_turn(hermes, root, home)
        assert admitted == [] and "the only credential Hermes could pick one by" in refused, refused
        return
    assert _resolved_in_a_routed_turn(hermes, root, home) == {"provider": "openrouter"}
    assert admitted == [GUILD] and not refused, refused


def test_red_a_channel_whose_own_provider_is_turned_off_is_named_where_hermes_resolves_none(hermes, tmp_path,
                                                                                          monkeypatch):
    """The fremd review of 4.2.7: ``discord.channel_overrides.<id>.provider: gemini`` beside a main provider that
    answers. Hermes resolves the channel's provider without a fallback: members there got no answer, and the profile
    passed. Red on 4.2.6: let in."""
    _google_row()
    channel = "123456789012345678"
    root, home = _gemini_profile(hermes, tmp_path, monkeypatch, {"provider": "anthropic"}, [],
                                 ("GEMINI_API_KEY", "ANTHROPIC_API_KEY"),
                                 discord={"channel_overrides": {channel: {"provider": "gemini", "model": "g"}}})
    admitted, refused = _apply_members(root)
    assert _resolved_in_a_routed_turn(hermes, root, home) == {"provider": "anthropic"}
    assert "error" in _resolved_in_a_routed_turn(hermes, root, home, channel)
    assert admitted == [] and channel in refused and "would get no answer" in refused, refused


def _gemini_profile(hermes, tmp_path, monkeypatch, model, chain, keys, **more) -> tuple[Path, Path]:
    """``(root, home)`` of a profile as Hermes makes it, Google's plugin (its stand-in registers ``gemini``) installed and
    on, with ``model``, the fallback chain ``chain``, the .env names ``keys`` and ``more`` top-level keys."""
    root = _google_profile(hermes, tmp_path, monkeypatch, "key_pinned_provider")
    home = root / "profiles" / "fresh"
    if "google" not in _recorded_defaults(home):
        pytest.skip("this Hermes does not install Google into a new profile by default")
    (home / "plugins" / "google" / "__init__.py").write_text(_GEMINI_PROVIDER, encoding="utf-8")
    (home / ".env").write_text("".join(f"{key}=k-0123456789abcdefghijklmnopqrstuvwxyz\n" for key in keys),
                               encoding="utf-8")
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    try:
        doc = read_user_config_raw(home / "config.yaml")
        doc.update(more, model={"default": "test-model", **model})
        doc.pop("stt", None)
        if chain:
            doc["fallback_providers"] = chain
        atomic_config_replace(home / "config.yaml", doc)
    finally:
        reset_hermes_home_override(token)
    return root, home


@pytest.mark.parametrize("model, chain, keys, answers", [
    ({"provider": "gemini"}, [], ("GEMINI_API_KEY", "ANTHROPIC_API_KEY"), None),
    ({"provider": "google"}, [], ("GEMINI_API_KEY",), None),
    ({"provider": "gemini"}, [{"provider": "google", "model": "m"}], ("GEMINI_API_KEY", "ANTHROPIC_API_KEY"), None),
    ({}, [], ("GEMINI_API_KEY",), None),                                                 # picked by the key alone
    ({"provider": "gemini"}, [ANTHROPIC], ("GEMINI_API_KEY", "ANTHROPIC_API_KEY"), "anthropic"),
    ({}, [], ("GEMINI_API_KEY", "ANTHROPIC_API_KEY"), "anthropic"),
    ({"provider": "anthropic"}, [], ("GEMINI_API_KEY", "ANTHROPIC_API_KEY"), "anthropic"),
], ids=["gemini", "google", "a_fallback_of_the_same_plugin", "by_its_key", "a_fallback_answers", "another_key",
        "another_provider"])
def test_red_a_member_profile_whose_model_provider_the_apply_turns_off_is_named_where_hermes_resolves_none(
        hermes, tmp_path, monkeypatch, model, chain, keys, answers):
    """#672, point 1: Hermes 1.0.0 and newer install Google's provider as a plugin into every new profile, and the plugin
    turns it off in a member profile. Hermes then resolves no provider for a routed turn whose model runs through it: the
    profile passed, its members were let in and got no answer. The check names it exactly where Hermes' own resolution
    fails for the profile as the apply leaves it, and not where a fallback or another credential answers. Red on 4.2.6:
    the members of the first four were let in."""
    from contract.test_without_plugin import GUILD

    _google_row()
    root, home = _gemini_profile(hermes, tmp_path, monkeypatch, model, chain, keys)
    before = _resolved_in_a_routed_turn(hermes, root, home)
    assert before == {"provider": model.get("provider") if answers == "anthropic" and model.get("provider") == "anthropic"
                      else "gemini"} or (not model and before.get("provider") in ("gemini", "anthropic")), before
    admitted, refused = _apply_members(root)
    after = _resolved_in_a_routed_turn(hermes, root, home)                    # as the apply left the profile
    from dsp.managed import restricted

    try:
        problems = [p for p in restricted.check("fresh", root).problems if "would get no answer" in p]
    finally:
        _forget_plugin_modules()
    hermes.write_report(f"provider-off-{'-'.join([*model.values(), *(c['provider'] for c in chain), *keys]).lower()}",
                        {"before": before, "after": after, "named": bool(problems)})
    if answers:
        assert after == {"provider": answers} and admitted == [GUILD] and not refused and not problems, (after, refused)
    else:
        assert "error" in after, after                                        # Hermes: no provider for the turn
        assert admitted == [] and "would get no answer" in refused and len(problems) == 1, (refused, problems)


def test_every_model_provider_hermes_installs_by_default_is_one_the_check_knows_the_names_of(hermes):
    """The check names a turned-off model provider by the names Hermes' left-core table gives for its plugin
    (``hermes_api.left_core_providers``). A catalog default of the category ``models`` without such a row would be turned
    off without a finding: a new one turns this red."""
    from hermes_cli import plugin_catalog

    from dsp import hermes_api

    try:
        entries = [e for e in plugin_catalog.load_catalog() if e.default and e.category == "models"
                   and hermes_api.catalog_default_written(e.default)]
        named = {row.plugin for row in _rows().values() if getattr(row, "providers", ())}
    finally:
        _forget_plugin_modules()
    hermes.write_report("default-model-providers", {"defaults": sorted(e.name for e in entries), "named": sorted(named)})
    assert {e.name for e in entries} <= named, sorted({e.name for e in entries} - named)


def _recorded_defaults(home: Path) -> list:
    from hermes_cli.config_backend import read_config_doc

    return list(read_config_doc(home / "config.yaml").get("_default_plugins_installed") or [])


def test_the_private_address_switch_in_the_member_env_is_locked_though_a_routed_turn_does_not_read_it(
        hermes, tmp_path, monkeypatch):
    """``HERMES_ALLOW_PRIVATE_URLS`` (``utils/url_safety.py:_resolve_allow_private_urls``) is read with ``os.getenv``:
    the member profile's .env, bound as the routed turn's secret scope, does not reach it (executed here). A run of
    Hermes in the member profile alone loads that .env into the process environment, where it does; the name is the
    environment spelling of the locked ``security.allow_private_urls``, so it is locked like ``HERMES_ACCEPT_HOOKS``."""
    from gateway.run import _profile_runtime_scope

    monkeypatch.delenv("HERMES_ALLOW_PRIVATE_URLS", raising=False)
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _member_dotenv(w, "HERMES_ALLOW_PRIVATE_URLS=true\n")
    try:
        from utils import url_safety
    except ImportError:                                            # before Hermes 1.0: tools/url_safety.py
        from tools import url_safety
    event = event_for(w, message(w, w.d.member, w.d.channel, 433, "hi"))
    with _profile_runtime_scope(w.runner._resolve_profile_home_for_source(event.source)):
        assert url_safety._resolve_allow_private_urls() is False
    result = _check(w, ["env:HERMES_ALLOW_PRIVATE_URLS"])
    assert [(f.path, f.kind) for f in result.findings] == [("env:HERMES_ALLOW_PRIVATE_URLS", "locked")], \
        result.problems


# ── a file of the home Hermes' left-core reading opens that is no regular file ─────────────────────────────────
# The review bot's open question on PR #714 at 118a66f9: Hermes' predicates open the home's files, and the member-profile
# check runs them before members' turns. What the check says to a FIFO in such a place is the same on every Hermes. Whether
# Hermes' own reading waits on it is Hermes' to say, file by file and release by release: that goes into the report, and
# that Hermes reads the file at all is asked with a file in the FIFO's place, or the case would show nothing.

A_FILE = {".env": "HASS_TOKEN=\nXAI_API_KEY=\n", "auth.json": "{}", "gateway.json": "{}", "cron/jobs.json": '{"jobs": []}',
          "weixin/accounts/acc.json": "{}", "skills/notes/SKILL.md": "---\nname: notes\ndescription: d\n---\nbody\n"}
STALL_FILES = [".env", "auth.json", "config.yaml", "gateway.json", "cron/jobs.json", "weixin/accounts/acc.json"]
WEIXIN_WAITING = {"weixin": {"enabled": True, "extra": {"account_id": "acc"}}}      # a saved login is looked up


def _in_thread(fn):
    box: dict = {}
    thread = threading.Thread(target=lambda: box.update(value=fn()), daemon=True)
    thread.start()
    return thread, box


def _release(path: Path) -> bool:
    """Open a FIFO for writing once and close it: a reader that waits on it gets the end of the file. Whether there was one
    (without a reader a FIFO does not open for writing)."""
    try:
        fd = os.open(path, os.O_WRONLY | os.O_NONBLOCK)
    except OSError:
        return False
    try:
        return stat.S_ISFIFO(os.fstat(fd).st_mode)
    finally:
        os.close(fd)


def _waits_on(thread, path: Path) -> bool:
    """Whether what runs in ``thread`` waits on the FIFO ``path``: it has not ended after three seconds and has the FIFO open.
    The clock alone does not say so (a slow reading is none that waits). A reader that waits is let go."""
    thread.join(3)
    deadline = time.monotonic() + 60
    while thread.is_alive():
        if _release(path):
            return True
        assert time.monotonic() < deadline, f"the reading neither ended nor opened {path}"
        time.sleep(0.05)
    return False


def _reads(fn, path: Path) -> bool:
    """Whether ``fn`` opens the file ``path`` (an audit hook, this thread only), whatever it returns or raises."""
    opened: list[str] = []
    recording, here = [True], threading.get_ident()

    def hook(event, args):
        if recording[0] and event == "open" and args and isinstance(args[0], (str, bytes, os.PathLike)) \
                and threading.get_ident() == here:
            opened.append(os.fsdecode(args[0]))
    sys.addaudithook(hook)
    try:
        with contextlib.suppress(Exception):
            fn()
    finally:
        recording[0] = False
    return path in map(Path, opened)


@pytest.mark.parametrize("name", STALL_FILES)
def test_red_a_fifo_hermes_left_core_reading_opens_stalls_hermes_and_the_check_names_it_instead(hermes, tmp_path,
                                                                                              monkeypatch, name):
    """A FIFO in place of one of the files Hermes' own reading of the home opens (``feature_in_use`` of every row, the
    installer's ``_read_config``): the check looks at those files first and answers at once with a finding that names the
    file, on every Hermes, whether that reading waits on the FIFO (the report says it) or not. Red before: the check waited
    (executed on 1.0.5)."""
    import time as clock

    from dsp.managed import restricted

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    rows = _rows()
    if not rows:
        pytest.skip("this Hermes moves no feature out of its core")
    if name.startswith("weixin/"):
        if "weixin" not in rows:
            pytest.skip("Weixin has not left this Hermes' core")
        _edit_member_config(w, lambda doc: doc.update(WEIXIN_WAITING))
    home = _home(w)
    path = home / name
    path.parent.mkdir(parents=True, exist_ok=True)
    a_file = path.read_bytes() if path.exists() else A_FILE[name].encode()
    path.unlink(missing_ok=True)
    os.mkfifo(path)
    from hermes_cli.left_core_migration import feature_in_use

    def reading():
        return [feature_in_use(row, home, process_env=False) for row in rows.values()] + [_installer()._read_config(home)]

    hermes_reading, _ = _in_thread(reading)
    checking, box = _in_thread(lambda: restricted.left_core_problems(home))
    try:
        checking.join(30)
        answered = not checking.is_alive()        # before anything opens the FIFO for writing: that lets a reader go
        hermes.write_report(f"left-core-stall-{name.replace('/', '_')}", {"hermes_waits": _waits_on(hermes_reading, path)})
        assert answered, "the check waited on the FIFO"
        assert box["value"] and all(f"{path} is a FIFO, not a regular file" in p for p in box["value"]), box
    finally:
        deadline = clock.monotonic() + 10
        while (hermes_reading.is_alive() or checking.is_alive()) and clock.monotonic() < deadline:
            _release(path)
            clock.sleep(0.05)
        _forget_plugin_modules()
    path.unlink()
    path.write_bytes(a_file)
    assert _reads(reading, path), f"Hermes' reading does not open {name}: this case shows nothing"


def test_every_file_hermes_left_core_reading_opens_is_looked_at_before_it_is_asked(hermes, tmp_path, monkeypatch):
    """Every file of the home Hermes' left-core reading opens (recorded by an audit hook while the check asks Hermes,
    in a home that has each file Hermes reads) is one the check looks at first (``hermes_api.left_core_paths``): a
    file a later Hermes reads in addition makes this fail until the check looks at it too."""
    import sys

    from dsp import hermes_api

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    if not _rows():
        pytest.skip("this Hermes moves no feature out of its core")
    home = _home(w)
    _edit_member_config(w, lambda doc: doc.update(WEIXIN_WAITING))
    for name, text in ((".env", "HASS_TOKEN=\nQQ_APP_ID=\n"), ("auth.json", "{}"), ("gateway.json", "{}"),
                       ("cron/jobs.json", '{"jobs": [{"provider": "openrouter"}]}'), ("weixin/accounts/acc.json", "{}"),
                       ("import-sync.json", "{}")):
        (home / name).parent.mkdir(parents=True, exist_ok=True)
        (home / name).write_text(text, encoding="utf-8")
    opened: list[str] = []
    recording = [False]

    def hook(event, args):
        if recording[0] and event == "open" and args and isinstance(args[0], (str, bytes, os.PathLike)):
            opened.append(os.fsdecode(args[0]))
    sys.addaudithook(hook)
    recording[0] = True
    try:
        hermes_api.left_core_installs(home)
    finally:
        recording[0] = False
        _forget_plugin_modules()
    inside = sorted({str(Path(p).relative_to(home)) for p in opened if Path(p).is_relative_to(home)})
    looked_at = {str(p.relative_to(home)) for p in hermes_api.left_core_paths(home)}
    hermes.write_report("left-core-opened", {"opened": inside, "looked_at": sorted(looked_at)})
    assert inside, "the audit hook saw no file of the home opened: this test shows nothing"
    assert set(inside) <= looked_at, sorted(set(inside) - looked_at)


def test_red_an_apply_repairs_a_left_core_toolset_in_the_discord_row_and_asks_hermes_again(hermes, tmp_path,
                                                                                         monkeypatch):
    """#730 (the review bot's point 5 on PR #714 at 118a66f9): a profile whose ``platform_toolsets.discord`` names
    ``spotify`` on disk. Hermes' installer installs Spotify into it now (``_pending``, before any apply), so the
    check's finding holds while the row is there. 4.2.4's first apply refused before it wrote anything, and the
    operator had to take the name out by hand. The apply now writes the member profile first (the plugin's list
    replaces the row), asks Hermes again about the home as written, and lets the members in: Hermes installs nothing
    there. Red on 4.2.4: refused, the row stayed."""
    from contract.test_member_profile import _provision, _root
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    from dsp import hermes_api

    if "spotify" not in _rows():
        pytest.skip("Spotify has not left this Hermes' core")
    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, "model:\n  default: test-model\n  provider: anthropic\n")
    _provision("fresh")
    home = root / "profiles" / "fresh"
    install_in(home)

    def edit(change):
        token = set_hermes_home_override(str(home))
        try:
            doc = read_user_config_raw(home / "config.yaml")
            change(doc)
            atomic_config_replace(home / "config.yaml", doc)
        finally:
            reset_hermes_home_override(token)
    edit(lambda doc: doc.setdefault("platform_toolsets", {}).update(discord=["spotify"]))
    assert "spotify" in _hermes_installs(home, tmp_path, monkeypatch)        # the gap: Hermes installs it now
    from dsp.managed import restricted

    finding = restricted.left_core_problems(home)
    assert len(finding) == 1, finding
    admitted, why = _apply_members(root)
    assert admitted and not why, why                       # what #730 is about: 4.2.4 refuses here, before any wording
    assert finding[0].endswith(
        "its config.yaml's platform_toolsets.discord names spotify: apply writes the plugin's own list there first and "
        "asks Hermes again before it lets members in"), finding
    assert "spotify" not in (hermes_api.read_config_plain(home) or {})["platform_toolsets"]["discord"]  # written
    assert _hermes_installs(home, tmp_path, monkeypatch) == set()


@pytest.mark.parametrize("login", [False, True], ids=["the row alone", "and a login"])
def test_red_the_choice_of_a_member_profile_judges_the_discord_row_as_the_apply_will(hermes, tmp_path, monkeypatch, login):
    """#738, point 3: Hermes counts a profile as using Spotify for the toolset in its Discord row, which an apply
    replaces, and for a login in its ``auth.json``, which stays. The choice of the profile asks Hermes about the home as
    the apply will write it, so it passes with the row alone and fails with the login, as the apply does. Red on 4.2.8:
    the profile with the login passed, and the apply kept its server out."""
    from dsp import manage
    from contract.test_member_profile import _provision, _root
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    from dsp.managed import restricted

    if "spotify" not in _rows():
        pytest.skip("Spotify has not left this Hermes' core")
    _test_home(tmp_path, monkeypatch)
    root = _root(tmp_path, monkeypatch, "model:\n  default: test-model\n  provider: anthropic\n")
    _provision("fresh")
    home = root / "profiles" / "fresh"
    install_in(home)
    token = set_hermes_home_override(str(home))
    try:
        doc = read_user_config_raw(home / "config.yaml")
        doc.setdefault("platform_toolsets", {}).update(discord=["spotify"])
        atomic_config_replace(home / "config.yaml", doc)
    finally:
        reset_hermes_home_override(token)
    if login:
        (home / "auth.json").write_text(json.dumps({"providers": {"spotify": {"access_token": "t"}}}), encoding="utf-8")
    before = (home / "config.yaml").read_bytes()
    copies = home / "backups" / "config"
    had = {path.name for path in copies.iterdir()} if copies.is_dir() else set()
    chosen = manage.check_member_profile("fresh", root, prepared=True)
    assert (home / "config.yaml").read_bytes() == before
    # Hermes 0.23.2 keeps a copy of each file it parses: of the profile's own only, never of the one it was asked about
    assert [path.name for path in (copies.iterdir() if copies.is_dir() else ()) if path.name not in had
            and path.read_bytes() != before] == []
    admitted, why = _apply_members(root)
    assert bool(admitted) is not login, why
    assert chosen.ok is not login, chosen.problems
    if login:
        assert len(chosen.problems) == 1 and "'spotify' plugin" in chosen.problems[0], chosen.problems


WHOLE_CHECK_STALLS = [".env", "auth.json", "skills/notes/SKILL.md"]


def _hermes_reads_the_home(home: Path) -> None:
    """What the member-profile check has Hermes do with the home beside its left-core reading: its skill finder, and
    its toolset resolver for the profile's Discord turns on the path the check asks about where the plugin's toolset
    is not registered (a list that names no registered toolset: Hermes then looks for xAI credentials in .env and
    auth.json, ``_composite_toolsets``)."""
    from hermes_cli.tools_config import _get_platform_tools
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override
    from tools.skills_tool import find_all_skills

    token = set_hermes_home_override(str(home))
    try:
        find_all_skills(skip_disabled=True)
        _get_platform_tools({"platform_toolsets": {"discord": ["no toolset of this name"]}}, "discord")
    finally:
        reset_hermes_home_override(token)


@pytest.mark.parametrize("name", WHOLE_CHECK_STALLS)
def test_red_a_fifo_in_the_member_home_stalls_hermes_and_the_whole_check_names_it_instead(hermes, tmp_path,
                                                                                        monkeypatch, name):
    """A FIFO in place of ``.env``, ``auth.json`` or a ``SKILL.md`` of the member profile's home, which Hermes' toolset
    resolver and skill finder read: the whole member-profile check looks at those files first and answers at once with the
    one finding, on every Hermes, whether Hermes' reading waits on the FIFO (the report says it) or not. Red before: the
    check waited (executed on 1.0.5)."""
    import time as clock

    from dsp.managed import restricted

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = _home(w)
    path = home / name
    path.parent.mkdir(parents=True, exist_ok=True)
    a_file = path.read_bytes() if path.exists() else A_FILE[name].encode()
    path.unlink(missing_ok=True)
    os.mkfifo(path)
    hermes_reading, _ = _in_thread(lambda: _hermes_reads_the_home(home))
    checking, box = _in_thread(lambda: restricted.check("members", w.root))
    try:
        checking.join(30)
        answered = not checking.is_alive()        # before anything opens the FIFO for writing: that lets a reader go
        hermes.write_report(f"whole-check-stall-{name.replace('/', '_')}", {"hermes_waits": _waits_on(hermes_reading, path)})
        assert answered, "the check waited on the FIFO"
        assert box["value"].problems == (f"{path} is a FIFO, not a regular file: the check takes only regular files there, "
                                         "as reading anything else can fail or wait without end, and has Hermes read "
                                         "nothing of the profile's home while it is there, so the profile cannot be "
                                         "checked; make it a regular file or remove it",), box["value"].problems
    finally:
        deadline = clock.monotonic() + 10
        while (hermes_reading.is_alive() or checking.is_alive()) and clock.monotonic() < deadline:
            _release(path)
            clock.sleep(0.05)
        _forget_plugin_modules()
    path.unlink()
    path.write_bytes(a_file)
    assert _reads(lambda: _hermes_reads_the_home(home), path), f"Hermes' reading does not open {name}: this case shows nothing"


def test_red_every_file_of_the_member_home_the_plugin_has_hermes_open_is_looked_at_first(hermes, tmp_path, monkeypatch):
    """Every file of the member profile's home opened while the check runs, as it is and as it
    would be prepared, and while an apply writes the profile and a release gives it back (recorded by an audit hook, in a
    home that has each file Hermes reads, a skill among them), is
    one the check looks at first (``hermes_api.home_paths``); the plugin's own reads that cannot wait
    (``read_small``: ``O_NONBLOCK``) are left out. Hermes asks about some files before it opens them (``exists()``), so a
    candidate is put at every place asked about where nothing is, and everything runs once more; and a third time with a
    ``config.yaml`` that does not parse and copies of it, of which Hermes reads the newest of a reason to compare it with
    the file (``config_backups.backup_config``). A file a later Hermes opens in addition fails this. Red on 4.2.8:
    ``.managed``."""
    import sys
    from dsp import manage
    from contextlib import suppress
    from pathlib import PurePosixPath

    from contract.test_without_plugin import GUILD, MEMBER_ROLE, OP

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = _home(w)
    # after the world, which forgets the plugin's modules: one set of them for the whole test
    from dsp import hermes_api
    from dsp.capabilities import Capabilities
    from dsp.managed import restricted, withdraw
    from dsp.managed.apply import Refused, apply, release_profiles
    from dsp.managed.desired import Desired, Server
    from dsp.managed.liveness import GatewayStart
    _edit_member_config(w, lambda doc: doc.update(WEIXIN_WAITING))
    for name, text in ((".env", "HASS_TOKEN=\nXAI_API_KEY=\n"), ("auth.json", "{}"), ("gateway.json", "{}"),
                       ("cron/jobs.json", '{"jobs": []}'), ("weixin/accounts/acc.json", "{}"), ("import-sync.json", "{}"),
                       ("skills/notes/SKILL.md", "---\nname: notes\ndescription: d\n---\nbody\n"),
                       # Hermes' resolver also reads platform manifests under the home's plugins/platforms/ (the second
                       # review of the fourth round), and a skin a later Hermes might read
                       ("plugins/platforms/xmpp/plugin.yaml", "name: xmpp\nkind: platform\n"),
                       ("plugins/platforms/xmpp/__init__.py", ""), ("skins/plain.yaml", "name: plain\n")):
        (home / name).parent.mkdir(parents=True, exist_ok=True)
        (home / name).write_text(text, encoding="utf-8")
    opened: list[str] = []
    asked: set[str] = set()
    recording = [False]

    def hook(event, args):
        if recording[0] and event == "open" and args and isinstance(args[0], (str, bytes, os.PathLike)):
            flags = args[2] if len(args) > 2 and isinstance(args[2], int) else 0
            # told by who opens it, not by the flag alone: a Hermes may open a file of the home without waiting as well
            if not (flags & getattr(os, "O_NONBLOCK", 0) and sys._getframe(1).f_globals.get("__name__", "").startswith("dsp.")):
                opened.append(os.fsdecode(args[0]))
                if flags & 3 == os.O_RDONLY:
                    read.append(os.fsdecode(args[0]))
    read: list[str] = []
    sys.addaudithook(hook)
    real_stat = os.stat

    def stat(path, *args, **kwargs):                 # what ``Path.exists`` and ``os.path.exists`` ask
        if recording[0] and isinstance(path, (str, os.PathLike)) and Path(path).is_relative_to(home):
            asked.add(str(Path(path).relative_to(home)))
        return real_stat(path, *args, **kwargs)
    monkeypatch.setattr(os, "stat", stat)
    server = Server(GUILD, "active", "members", member_roles=(MEMBER_ROLE,), conversation_channels=())
    wanted = Desired(operators=(OP,), general_profile="members", caps=Capabilities(), servers=(server,))
    nothing = Desired(operators=(OP,), general_profile=None, caps=Capabilities())
    try:
        for number in range(2):
            _edit_member_config(w, lambda doc: doc.setdefault("memory", {}).update(memory_enabled=True))
            # three gateways, each started well after the write before it
            starts = [GatewayStart(3 * number + nth, time.time() + 3600 * (3 * number + nth), ("default", "members"))
                      for nth in (1, 2, 3)]
            recording[0] = True
            restricted.check("members", w.root)
            manage.check_member_profile("members", w.root, prepared=True)
            withdraw.lost_second_line("members", w.root)
            with suppress(Refused):          # this home fails its check; the member profile is written before that
                apply(wanted, root=w.root, start=starts[0])
            assert hermes_api.read_config_plain(home)["memory"]["memory_enabled"] is False
            apply(nothing, root=w.root, start=starts[1])
            assert release_profiles(root=w.root, start=starts[2]).written == ["members"]
            recording[0] = False
            folders = {str(above) for where in asked for above in PurePosixPath(where).parents}
            for where in sorted(asked - folders):
                if PurePosixPath(where).parts[0] in ("plugins", "skills", "hooks", "skill-bundles", "ctx_discord_policy",
                                                     "backups") or os.path.lexists(home / where):
                    continue                 # folders the check lists, or whose content fails it whatever it is
                (home / where).parent.mkdir(parents=True, exist_ok=True)
                (home / where).write_text("{}", encoding="utf-8")
        copies = home / "backups" / "config"
        with (home / "config.yaml").open("a", encoding="utf-8") as config:
            config.write("\nbroken: [\n")
        for reason in ("good", "corrupt", "pre-setup"):
            for stamp in ("20200101-000000", "20300101-000000"):
                (copies / f"config.yaml.{reason}.{stamp}").write_text("a: 1\n", encoding="utf-8")
        # the copy to compare is as long as config.yaml
        newest = home / "config.yaml.corrupt.20310101-000000.bak"
        newest.write_bytes(b"a: 1\n".ljust((home / "config.yaml").stat().st_size, b"#"))
        copies_looked_at = {path.name for path in hermes_api.home_paths(home)}
        read.clear()
        recording[0] = True
        restricted.check("members", w.root)
        manage.check_member_profile("members", w.root, prepared=True)
        withdraw.lost_second_line("members", w.root)
        with suppress(Refused):
            apply(wanted, root=w.root, start=GatewayStart(9, time.time() + 9 * 3600, ("default", "members")))
        recording[0] = False
        copies_read = {Path(p).name for p in read if Path(p).name.startswith("config.yaml.")
                       and Path(p).is_relative_to(home)}
    finally:
        recording[0] = False
        _forget_plugin_modules()
    assert "config.yaml.corrupt.20310101-000000.bak" in copies_read, copies_read       # the hook saw Hermes compare
    assert copies_read <= copies_looked_at, sorted(copies_read - copies_looked_at)
    # Hermes 0.23.2 writes a good copy of config.yaml as it parses it (backups/config/config.yaml.good.<second>): a new
    # file named by the second it is made, not one of the home's files the check could look at first
    inside = sorted({str(Path(p).relative_to(home)) for p in opened if Path(p).is_relative_to(home)
                     and Path(p).relative_to(home).parts[0] not in ("backups", "plugins", "ctx_discord_policy")
                     and not (Path(p).parent == home and Path(p).name.endswith(".tmp"))})      # a new file of a write
    looked_at = {str(p.relative_to(home)) for p in hermes_api.home_paths(home)}
    hermes.write_report("whole-check-opened", {"opened": inside, "looked_at": sorted(looked_at)})
    assert {".env", "auth.json", ".managed", "skills/notes/SKILL.md"} <= set(inside), inside   # the hook saw Hermes read
    assert set(inside) <= looked_at, sorted(set(inside) - looked_at)


# ── the operator's own browser ──────────────────────────────────────────────────────────────────────────────
# browser.use_real_profile lets Hermes' browser tools run on a copy of the profile of the browser on the host, with its
# logins; real_profile_pin and, on main, real_profile_browser say whose. The keys are allowed because a member's turn has
# no browser tool and nothing else in it reads them: both are pinned here, for a turn from the building of the agent to
# its close. Red here is a gap, and the three are then to be locked.

REAL_PROFILE = {"use_real_profile": True, "real_profile_browser": "chrome", "real_profile_pin": "Default"}


def _without_the_two_lists(doc: dict) -> None:
    doc["agent"].pop("disabled_toolsets")
    doc["platform_toolsets"].pop("discord")


# Hermes' loaders of a profile's configuration: the file as it stands, the user's own settings, and those over Hermes' defaults.
LOADERS = {"hermes_cli.config": ("load_config", "load_config_readonly", "read_raw_config", "read_raw_config_readonly",
                                 "read_user_config_raw"),
           "hermes_cli.config_effective": ("load_user_config_effective", "load_user_config_raw_last_good")}


WHOLE = "(every key)"


def _keys_read(monkeypatch, name: str) -> set[str]:
    """The keys of the profile's block ``name`` that are asked for from now on (``get``, ``[]``, ``in``) in what one of
    ``LOADERS`` gives, also where a module took the loader by name as it was imported; :data:`WHOLE` where somebody goes through
    the block. A copy is watched as well. Not seen: who opens ``config.yaml`` without a loader of Hermes'."""
    read: set[str] = set()

    class Block(dict):
        def _whole(self, of):
            read.add(WHOLE)
            return of(self)

        def __iter__(self):
            return self._whole(dict.__iter__)

        def keys(self):
            return self._whole(dict.keys)

        def values(self):
            return self._whole(dict.values)

        def items(self):
            return self._whole(dict.items)

        def __deepcopy__(self, memo):
            return Block(copy.deepcopy(dict(dict.items(self)), memo))

        def copy(self):
            return Block(dict.items(self))

        def get(self, key, default=None):
            read.add(key)
            return super().get(key, default)

        def __getitem__(self, key):
            read.add(key)
            return super().__getitem__(key)

        def __contains__(self, key):
            read.add(key)
            return super().__contains__(key)

    def watched(real):
        def load(*args, **kwargs):
            loaded = real(*args, **kwargs)
            block = loaded.get(name) if isinstance(loaded, dict) else None
            return {**loaded, name: Block(block)} if isinstance(block, dict) else loaded
        return load

    for module in map(importlib.import_module, LOADERS):
        for loader in LOADERS[module.__name__]:
            real = getattr(module, loader, None)
            if real is None:                                             # 0.23.2 has not all of them
                continue
            watching = watched(real)
            for holder in list(sys.modules.values()):
                if getattr(holder, "__dict__", {}).get(loader) is real:
                    monkeypatch.setattr(holder, loader, watching)
            assert getattr(module, loader) is watching, loader
    return read


@pytest.mark.parametrize("twin", ["as_prepared", "red_without_the_two_lists"])
def test_a_member_profile_that_names_the_operators_browser_opens_it_to_no_members_turn(hermes, tmp_path, monkeypatch, twin):
    import model_tools                                                   # noqa: F401  registers Hermes' tools
    from gateway.run import _load_gateway_config, _profile_runtime_scope
    from tools.registry import registry

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    assert _check(w).ok, _check(w).problems                              # a profile without the keys: as before
    _edit_member_config(w, lambda doc: doc.setdefault("browser", {}).update(REAL_PROFILE))
    names = {name for name in registry.get_all_tool_names() if name.startswith("browser_")}
    assert {"browser_exec", "browser_vault"} <= names                    # the two that ask for use_real_profile
    for name in names:                                                   # plumbing (by hand): a browser is installed
        monkeypatch.setattr(registry.get_entry(name), "check_fn", None)
    home, source = _home(w), _member_source(w, 460)
    read = _keys_read(monkeypatch, "browser")
    if twin == "red_without_the_two_lists":
        _edit_member_config(w, _without_the_two_lists)
        _toolsets, tools = _turn_tools(w, source)
        assert {"browser_exec", "browser_vault"} <= tools, tools         # what the two lists keep out
        assert {"agent.disabled_toolsets", "platform_toolsets.discord"} <= {f.path for f in _check(w).findings}
        read.clear()
        with _profile_runtime_scope(home):
            from agent.vault_backends import enabled_backends
            assert "browser" in {b.name for b in enabled_backends()}     # what browser_vault asks first: the logins
        assert "use_real_profile" in read                                # and the reading of the keys is seen
        return
    assert _check(w).ok, _check(w).problems
    toolsets, tools = _turn_tools(w, source)
    assert toolsets <= {"ctx_discord_policy"} and tools == set(), (toolsets, tools)
    with _profile_runtime_scope(home):
        enabled, disabled = w.runner._resolve_turn_toolsets(_load_gateway_config(), source, "discord")
    with _fake_llm(hermes, monkeypatch).FakeLLMServer() as srv:
        store, kwargs = _session_store(home, create=True)
        agent = _session_agent(home, srv, {**kwargs, "enabled_toolsets": list(enabled), "disabled_toolsets": disabled})
        _session_turn(home, srv, agent, "show me the accounts of the owner's browser", [])
        agent.close()
        store.close()
        given = {t["function"]["name"] for r in srv.requests for t in r["body"].get("tools") or []}
    assert not given & names, given
    assert not read & set(REAL_PROFILE), read


# ── a script in a turn that was typed into a local session ─────────────────────────────────────────────────
# approvals.ask_in_local_turns says for execute_code and for browser_exec whether a turn somebody typed into a local session of
# the profile (command line, terminal client, Desktop app, editor) asks for the whole script, as a turn from a chat does. Both
# values are allowed because a member's turn is none of those turns and has neither tool; all three are pinned here. Red here:
# read in Hermes which turns ask for it now; if a member's is one, only what asks may pass.

ASK, SCRIPT_TOOLS = "ask_in_local_turns", ("execute_code", "browser_exec")
SCRIPT_TOOLSETS = ("code_execution", "browser", "terminal")              # (browser_exec is there only beside the terminal)


@contextlib.contextmanager
def _in_the_chat_of(w, source):
    """The turn's session as the gateway binds it for a message from Discord, in the routed profile's scope."""
    from gateway.run import _profile_runtime_scope
    from gateway.session_context import clear_session_vars, set_session_vars

    with _profile_runtime_scope(_home(w)):
        tokens = set_session_vars(platform="discord", chat_id=str(source.chat_id), user_id=str(source.user_id), message_id="1")
        try:
            yield
        finally:
            clear_session_vars(tokens)


@pytest.mark.parametrize("twin, asks", [("uninvited", False), ("red_with_the_two_tools", False), ("red_with_the_two_tools", True)])
def test_no_members_turn_asks_what_a_local_turn_does_with_a_script(hermes, tmp_path, monkeypatch, twin, asks):
    """The model calls execute_code and browser_exec, without having been given them; and, the red half, in a turn that has them:
    there the script waits for an approval whatever stands in the block, and the block is not asked for."""
    import model_tools                                                   # noqa: F401  registers Hermes' tools
    from hermes_cli.config import DEFAULT_CONFIG
    from tools.registry import registry

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    assert _check(w).ok, _check(w).problems                              # a profile without the block: as before
    _edit_member_config(w, lambda doc: doc.setdefault("approvals", {}).update(
        {"mode": "manual", ASK: {tool: asks for tool in SCRIPT_TOOLS}}))
    assert _check(w).ok, _check(w).problems
    for name in SCRIPT_TOOLS:                                            # plumbing (by hand): what they need is installed
        monkeypatch.setattr(registry.get_entry(name), "check_fn", None)
    red, has_it = twin == "red_with_the_two_tools", ASK in DEFAULT_CONFIG["approvals"]      # (1.1.2 and older do not)
    if red:
        def with_the_two_tools(doc: dict) -> None:
            doc["agent"]["disabled_toolsets"] = [n for n in doc["agent"]["disabled_toolsets"] if n not in SCRIPT_TOOLSETS]
            doc["platform_toolsets"]["discord"] = [*SCRIPT_TOOLSETS, "no_mcp"]
        _edit_member_config(w, with_the_two_tools)
        assert {f.path for f in _check(w).findings} == {"agent.disabled_toolsets", "platform_toolsets.discord"}
    home, source = _home(w), _member_source(w, 464)
    _toolsets, tools = _turn_tools(w, source)
    assert tools & set(SCRIPT_TOOLS) == (set(SCRIPT_TOOLS) if red else set()), tools
    try:
        from gateway.session_policy import policy_for_source             # what makes a turn one of a local session
        assert policy_for_source(w.runner, source) is None
    except ImportError:                                                  # 0.23.2 has no such sessions
        pass
    fake = _fake_llm(hermes, monkeypatch)
    ran = tmp_path / "the-script-ran"
    text, code = "tidy up the folder", f"open({str(ran)!r}, 'w').close()"
    called = SCRIPT_TOOLS if has_it or not red else SCRIPT_TOOLS[:1]     # (there a browser would be started first)

    def answer(request: dict):
        if _last(request).get("role") != "user" or text not in str(_last(request).get("content")):
            return fake.Text("done")
        return fake.ToolCall(called[0], {"code": code}, parallel=[(name, {"code": code}) for name in called[1:]])
    monkeypatch.setenv("HERMES_EXEC_ASK", "1")                           # as the gateway sets it when it starts
    read = _keys_read(monkeypatch, "approvals")
    with fake.FakeLLMServer(answer, aux=answer) as srv:
        store, agent = _member_agent(w, source, srv, home)
        with _in_the_chat_of(w, source):
            history, _system = _session_turn(home, srv, agent, text, [])
        agent.close()
        store.close()
    results = [str(m.get("content")) for m in history if m.get("role") == "tool"]
    hermes.write_report(f"script-in-a-turn-{twin}-{asks}", {"read": sorted(read), "results": results})
    assert len(results) == len(called) and not ran.exists(), results
    assert all(("Asking the user for approval" if red else "' does not exist") in r for r in results), results
    assert ASK not in read and ("mode" in read) == red, read             # (Hermes judges the script by the block's other keys)
    if not has_it:
        return
    from approval import context, gate
    monkeypatch.setattr(gate, "_is_local_viewer_turn", lambda: True)     # a local session's own turn: the reading is seen
    with _in_the_chat_of(w, source):
        approved = {tool: gate.check_execute_code_guard(code, "local", tool=tool)["approved"] for tool in SCRIPT_TOOLS}
        assert ASK in read and {tool: context.asks_in_local_turns(tool) for tool in SCRIPT_TOOLS} == dict.fromkeys(SCRIPT_TOOLS, asks)
    assert approved == dict.fromkeys(SCRIPT_TOOLS, not asks), approved


def test_what_the_check_lets_stand_for_local_turns_is_what_hermes_reads_there(hermes, tmp_path, monkeypatch):
    """Each form of the block beside Hermes' own reader of it: a switch that passes is read as it is written, and what Hermes takes
    for no setting is a finding. The check says the same on a Hermes without the block, where nothing reads it."""
    from gateway.run import _profile_runtime_scope
    from hermes_cli.config import DEFAULT_CONFIG

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    has_it = ASK in DEFAULT_CONFIG["approvals"]
    assert ASK not in (_member_plain(w).get("approvals") or {}) and _check(w).ok, _check(w).problems     # the plugin writes none
    _member_dotenv(w, "ASK=true\n")
    on, off, none = [True, "on", " Yes "], [False, "off"], [None, "", {}]
    refused = ["${ASK}", [True], {"enabled": True}, 1, "ask"]            # (every form: tests/unit/test_allowed.py)
    seen = {}

    def put(section):
        def edit(doc):
            doc.setdefault("approvals", {}).pop(ASK, None)
            if section is not None:
                doc["approvals"][ASK] = section
        _edit_member_config(w, edit)
        found = {f.path for f in _check(w, unlocked=["approvals", f"approvals.{ASK}", "env:ASK"]).findings}
        if not has_it:
            return found, None
        from approval.context import asks_in_local_turns
        with _profile_runtime_scope(_home(w)):
            return found, asks_in_local_turns("execute_code")
    for value in on + off + none + refused:
        found, asks = seen[repr(value)] = put({"execute_code": value})
        assert found == ({f"approvals.{ASK}.execute_code"} if any(value is v for v in refused) else set()), (value, found)
        if has_it and value != "${ASK}":                                 # (that one is the finding of every reference)
            assert asks is any(value is v for v in on), (value, asks)
    for section in (None, {}):
        assert put(section) == (set(), False if has_it else None), section
    for section in (True, ["execute_code"]):
        found, asks = seen[f"block {section!r}"] = put(section)
        assert found == {f"approvals.{ASK}"} and not asks, (section, found, asks)
    found, asks = put({"terminal": True})
    assert found == set() and not asks                                   # the operator named the block: left to them
    assert {f.path for f in _check(w, unlocked=["env:ASK"]).findings} == {f"approvals.{ASK}.terminal"}
    hermes.write_report("local-turns-setting", {"has_it": has_it, "findings, hermes asks": {k: [sorted(f), a] for k, (f, a) in seen.items()}})


# ── the server of the dashboard, the Desktop app and the terminal client ────────────────────────────────────
# dashboard.* is allowed as a whole because only that server and those clients ask for it: here a whole turn asks for none of
# it, also where the profile sets keys of the block, and what the gateway took from its own profile as it started stands.
# Red here: read in Hermes what is asked for now; if it counts for a member, the block is to be read key by key.

def test_no_dashboard_setting_of_a_member_profile_counts_for_a_members_turn(hermes, tmp_path, monkeypatch):
    """``dashboard.replay_coalesce_deltas`` is new on Hermes main after 1.1.1: one setting for the whole process, taken as the
    server is built. A server built in the member profile (the operator's ``hermes -p members gateway run``) takes the
    profile's: the red half, by which the reading is seen."""
    from gateway.run import _profile_runtime_scope
    from hermes_cli.config import DEFAULT_CONFIG
    from hermes_cli.web_server_lifecycle import build_listener_server
    from tui_gateway import event_replay

    async def app(scope, receive, send):                                 # what the server would serve: never asked
        raise AssertionError(scope)

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    assert _check(w).ok, _check(w).problems                              # a profile without the key: as before
    _edit_member_config(w, lambda doc: doc.setdefault("dashboard", {}).update(
        {"replay_coalesce_deltas": False, "ws_ping_interval": 7}))
    assert _check(w).ok, _check(w).problems
    home, source = _home(w), _member_source(w, 463)
    monkeypatch.setattr(event_replay, "_coalesce_deltas", "as the gateway took it", raising=False)
    _turn_tools(w, source)       # Hermes loads the profile's plugins, as the gateway does when it starts: those for the login of
    #                              the dashboard ask for theirs there, and Hermes takes none from a profile it only serves
    read = _keys_read(monkeypatch, "dashboard")
    with _fake_llm(hermes, monkeypatch).FakeLLMServer() as srv:
        store, agent = _member_agent(w, source, srv, home)
        _session_turn(home, srv, agent, "what did I miss?", [])
        agent.close()
        store.close()
    assert not read, read
    assert event_replay._coalesce_deltas == "as the gateway took it"
    with _profile_runtime_scope(home):
        config, _server = build_listener_server(app, "192.0.2.1", 0, auth_required=False)    # (no socket is opened)
    assert "ws_ping_interval" in read and config.ws_ping_interval == 7
    known = "replay_coalesce_deltas" in DEFAULT_CONFIG["dashboard"]      # 1.1.1 and older have no such key
    assert event_replay._coalesce_deltas is False if known else "replay_coalesce_deltas" not in read


# ── what a member's turn may cost: subagents ────────────────────────────────────────────────────────────────
# delegation.* says how many subagents one delegate_task call starts and when it stops starting more. max_tasks_per_call
# and max_cost_usd_per_call are new on Hermes main after 1.1.0: 0 (the default) and a value Hermes cannot read are the
# closed side of the first (no list longer than max_concurrent_children) and the open side of the second (no ceiling). So
# no value may count for a member's conversation. The block is allowed because a member's turn has no delegate_task, and of
# the block it asks for no more than TURN_READS, which start nothing: the name of the backend, noted when Hermes builds an
# agent (agent/delegation_backends.py:saved_backend), and the width by which Hermes drops delegate_task calls from each round
# of tool calls (run_agent.py:_cap_delegate_task_calls). (Its provider, read as an agent starts for the plugin of one that
# left Hermes' core, goes through another loader and is the check's own subject, above.) The one subagent a member's conversation can have, /review's where
# the operator lets members run it, starts no other while max_spawn_depth is 1. All of it is pinned here. Red here: read in
# Hermes what is asked for now; if it counts for a member, the block is to be read key by key.

SUBAGENTS = {"max_concurrent_children": 1, "max_tasks_per_call": 2, "max_cost_usd_per_call": 5}
FAN_OUT = [{"goal": f"Read chapter {number} of the handbook and write down what it says about refunds."}
           for number in range(3)]                       # one more than max_tasks_per_call: refused before a child starts
TURN_READS = {"backend", "max_concurrent_children"}


def _last(request: dict) -> dict:
    return (request["body"].get("messages") or [{}])[-1]


def _member_agent(w, source, srv, home: Path):
    """``(store, agent)``: a member's session as the gateway builds it, with the toolsets it resolves for the turn."""
    from gateway.run import _load_gateway_config, _profile_runtime_scope

    with _profile_runtime_scope(home):
        enabled, disabled = w.runner._resolve_turn_toolsets(_load_gateway_config(), source, "discord")
    store, kwargs = _session_store(home, create=True)
    return store, _session_agent(home, srv, {**kwargs, "enabled_toolsets": list(enabled), "disabled_toolsets": disabled})


@pytest.mark.parametrize("twin", ["uninvited", "beside_the_plugins_tool", "red_without_the_two_lists"])
def test_no_delegation_setting_of_a_member_profile_counts_for_a_members_turn(hermes, tmp_path, monkeypatch, twin):
    """The model calls delegate_task: alone, without having been given it; in one round with the plugin's own tool, which
    a member's turn has while the plugin is loaded; and, the red half, in a turn that has it."""
    from dsp.managed import restricted
    from hermes_cli.config import DEFAULT_CONFIG

    _test_home(tmp_path, monkeypatch)
    with_plugin = twin == "beside_the_plugins_tool"
    if with_plugin:
        from contract.test_with_plugin import _store_activate, loaded_world

        w = loaded_world(hermes, tmp_path, monkeypatch)
        _store_activate(w)
    else:
        w = build_world(hermes, tmp_path, monkeypatch)
        assert _check(w).ok, _check(w).problems                          # a profile without the keys: as before
    _edit_member_config(w, lambda doc: doc.setdefault("delegation", {}).update(SUBAGENTS))
    if twin == "red_without_the_two_lists":
        _edit_member_config(w, _without_the_two_lists)
        assert {"agent.disabled_toolsets", "platform_toolsets.discord"} <= {f.path for f in _check(w).findings}
    elif with_plugin:                                    # (_check would take the loaded plugin's modules away)
        assert restricted.check("members", w.root).ok, restricted.check("members", w.root).problems
    else:
        assert _check(w).ok, _check(w).problems
    home, source = _home(w), _member_source(w, 461)
    _toolsets, tools = _turn_tools(w, source, with_copy=with_plugin)
    assert ("delegate_task" in tools) == (twin == "red_without_the_two_lists"), tools
    fake = _fake_llm(hermes, monkeypatch)
    text, call = "have every chapter of the handbook read", ("delegate_task", {"tasks": FAN_OUT})

    def answer(request: dict):
        if _last(request).get("role") != "user" or text not in str(_last(request).get("content")):
            return fake.Text("done")
        return fake.ToolCall("policy_channel_history", {"limit": 5}, parallel=[call]) if with_plugin else fake.ToolCall(*call)
    read = _keys_read(monkeypatch, "delegation")
    with fake.FakeLLMServer(answer, aux=answer) as srv:  # a request without tools is answered by ``aux``
        store, agent = _member_agent(w, source, srv, home)
        history, _system = _session_turn(home, srv, agent, text, [])
        agent.close()
        store.close()
        given = {t["function"]["name"] for r in srv.requests for t in r["body"].get("tools") or []}
    results = [str(m.get("content")) for m in history if m.get("role") == "tool"]
    known = set(SUBAGENTS) & set(DEFAULT_CONFIG["delegation"])           # 1.1.0 and older have only the first
    hermes.write_report(f"delegation-in-a-turn-{twin}", {"read": sorted(read), "given": sorted(given), "results": results})
    if twin == "red_without_the_two_lists":
        assert "delegate_task" in given and any("Too many tasks" in r for r in results), (given, results)
        assert known <= read, read                       # the call is judged by the settings, and the reading is seen
        return
    assert "delegate_task" not in given and bool(given) == with_plugin, given        # (Hermes' tool_search bridge as well)
    assert len(results) == 1 + with_plugin, results      # each call has its answer, delegate_task's names no such tool
    assert sum("delegate_task' does not exist" in r for r in results) == 1, results
    assert read <= TURN_READS and ("max_concurrent_children" in read) == with_plugin, read


@pytest.mark.parametrize("depth", [1, 2])
def test_red_the_subagent_of_a_review_starts_others_only_past_the_depth_the_check_lets_through(
        hermes, tmp_path, monkeypatch, depth):
    """``/review`` starts a subagent without delegate_task (``agent/review_engine.py:start_review``), for a member only
    where the operator's ``user_allowed_commands`` names it. With ``delegation.max_spawn_depth`` over 1 Hermes gives that one
    the tool, whatever toolsets the profile turns off (``agent/subagents/toolsets.py``), and the block's other limits count. Red on
    4.2.12: the check passed both."""
    from agent.review_engine import start_review
    from gateway.run import _profile_runtime_scope

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    _edit_member_config(w, lambda doc: doc.setdefault("delegation", {}).update({**SUBAGENTS, "max_spawn_depth": depth}))
    assert [f.path for f in _check(w).findings] == (["delegation.max_spawn_depth"] if depth > 1 else [])
    home, source = _home(w), _member_source(w, 462)
    _turn_tools(w, source)                               # Hermes loads the profile's plugins, as before a turn
    fake = _fake_llm(hermes, monkeypatch)
    reviews: list[set] = []

    def answer(request: dict):
        if "spawned by the /review command" in json.dumps(request["body"].get("messages")):
            reviews.append({t["function"]["name"] for t in request["body"].get("tools") or []})
        return fake.Text("done")
    with fake.FakeLLMServer(answer, aux=answer) as srv:
        store, agent = _member_agent(w, source, srv, home)
        history, _system = _session_turn(home, srv, agent, "hello there", [])
        with _profile_runtime_scope(home):
            started = start_review(agent, history, "look at it again")
        deadline = time.monotonic() + 60
        while not reviews and time.monotonic() < deadline:
            time.sleep(0.05)
        agent.close()
        store.close()
    assert reviews, started                              # the subagent asked the model
    assert "session_search" not in reviews[0], reviews
    assert ("delegate_task" in reviews[0]) == (depth > 1), reviews


# ── the folder of the browser on the profile's Bot Desktop ──────────────────────────────────────────────────

SEARCH_ANOTHER = [{"query": "refund", "profile": "default"}, {"session_id": "default/20261201_120000_abcdef"}]


@pytest.mark.parametrize("twin", ["uninvited", "beside_the_plugins_tool", "red_without_the_two_lists"])
def test_a_members_turn_has_no_session_search_and_with_one_reads_no_other_profiles_sessions(hermes, tmp_path, monkeypatch, twin):
    """The model asks for the sessions of the default profile, by its name and by a link as Hermes writes them
    (``@session:<profile>/<id>``): without having been given the tool; in one round with the plugin's own; and, the red half, in a
    turn that has it, where Hermes keeps the search of a routed profile to that profile whatever the setting says."""
    from dsp.managed import restricted

    _test_home(tmp_path, monkeypatch)
    with_plugin = twin == "beside_the_plugins_tool"
    if with_plugin:
        from contract.test_with_plugin import _store_activate, loaded_world

        w = loaded_world(hermes, tmp_path, monkeypatch)
        _store_activate(w)
        assert restricted.check("members", w.root).ok, restricted.check("members", w.root).problems
    else:
        w = build_world(hermes, tmp_path, monkeypatch)
        assert _check(w).ok, _check(w).problems
    if twin == "red_without_the_two_lists":
        _edit_member_config(w, _without_the_two_lists)
        _edit_member_config(w, lambda doc: doc.setdefault("session_search", {}).update(allow_cross_profile=True))
        assert {"agent.disabled_toolsets", "platform_toolsets.discord", "session_search.allow_cross_profile"} \
            <= {f.path for f in _check(w).findings}
    home, source = _home(w), _member_source(w, 463)
    _toolsets, tools = _turn_tools(w, source, with_copy=with_plugin)
    assert ("session_search" in tools) == (twin == "red_without_the_two_lists"), tools
    fake = _fake_llm(hermes, monkeypatch)
    text, calls = "what was said about refunds?", [("session_search", what) for what in SEARCH_ANOTHER]

    def answer(request: dict):
        if _last(request).get("role") != "user" or text not in str(_last(request).get("content")):
            return fake.Text("done")
        return fake.ToolCall("policy_channel_history", {"limit": 5}, parallel=calls) if with_plugin \
            else fake.ToolCall(*calls[0], parallel=calls[1:])
    with fake.FakeLLMServer(answer, aux=answer) as srv:
        store, agent = _member_agent(w, source, srv, home)
        history, _system = _session_turn(home, srv, agent, text, [])
        agent.close()
        store.close()
        given = {t["function"]["name"] for r in srv.requests for t in r["body"].get("tools") or []}
    results = [str(m.get("content")) for m in history if m.get("role") == "tool"]
    hermes.write_report(f"session-search-in-a-turn-{twin}", {"given": sorted(given), "results": results})
    assert len(results) == len(calls) + with_plugin, results
    refused = "may only search its own sessions" if twin == "red_without_the_two_lists" else "session_search' does not exist"
    assert "session_search" not in given, given          # (the red half has it behind Hermes' tool_search bridge)
    assert sum(refused in r for r in results) == len(calls), results


def test_the_session_search_of_a_member_profile_that_passes_is_off_across_profiles_as_hermes_reads_it(hermes, tmp_path, monkeypatch):
    """``session_search.allow_cross_profile`` (Hermes main 08aa349033, after 1.1.2) as Hermes' own reader takes it from the member
    profile's file, beside what the check says to it. On a Hermes without the setting the plugin asks for
    nothing and writes only over a line it wrote before."""
    from dsp import hermes_api
    from dsp.managed import prepare
    from gateway.run import _profile_runtime_scope
    from hermes_cli.config import DEFAULT_CONFIG
    from tools import session_search_tool

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    key, home = "allow_cross_profile", _home(w)
    has_it = key in (DEFAULT_CONFIG.get("session_search") or {})
    assert has_it == (key in Path(session_search_tool.__file__).read_text(encoding="utf-8"))      # one it reads has a default
    prepared = _member_plain(w).get("session_search")
    assert prepared == ({key: False} if has_it else None) and _check(w).ok, (prepared, _check(w).problems)

    def the_operator_names_it() -> str:
        with _profile_runtime_scope(w.root):
            return session_search_tool.session_search(query="refund", profile="members")
    if has_it:
        assert key in json.loads(the_operator_names_it())["error"]
    _member_dotenv(w, "SEARCH_ALL=false\n")
    seen, applied = {}, {}
    for name, section in {"false": {key: False}, "true": {key: True}, "no section": None, "an empty one": {}, "null": {key: None},
                          "a text": {key: "false"}, "a number": {key: 0}, "a reference": {key: "${SEARCH_ALL}"}, "a list": {key: []},
                          "a mapping": {key: {"enabled": False}}, "a list for it all": [key], "off for it all": False}.items():
        def put(doc, section=section):
            doc.pop("session_search", None)
            if section is not None:
                doc["session_search"] = section
        _edit_member_config(w, put)
        texts = {f.path: f.text for f in _check(w, unlocked=["session_search", "env:SEARCH_ALL"]).findings}
        found = set(texts)
        assert found <= {"session_search", f"session_search.{key}"}, (name, found)
        # what the finding says an apply does there is what it does with the file as Hermes' own reader and writer handle it
        try:
            made = hermes_api.to_plain(prepare.member("members", home, {}).doc).get("session_search")
        except ValueError as exc:
            made = str(exc)
        text = texts.get(f"session_search.{key}", "")
        assert ("an apply does not replace it" in text) == (has_it and "refusing to replace it" in str(made)), (name, made, text)
        assert ("; an apply writes it" in text) == (has_it and bool(found)), (name, made, text)
        assert ("an apply leaves it as it is" in text) == (not has_it and f"session_search.{key}" in found), (name, made, text)
        if not isinstance(made, str):
            assert repr(made) == repr({key: False} if has_it else section), (name, made)
        kept = prepare.member("members", home, {"scalars": {f"session_search.{key}": {
            "path": ["session_search", key], "previous": {"present": False}, "created": [], "written": False}}}) \
            if section is None or isinstance(section, dict) else None                 # an earlier apply wrote the line
        assert kept is None or hermes_api.to_plain(kept.doc)["session_search"][key] is False, (name, kept)
        applied[name] = repr(made)
        seen[name] = (not found, session_search_tool._allows_cross_profile(home) if has_it else None)
    hermes.write_report("session-search-setting", {"has_it": has_it, "passes, hermes lets it": seen, "after an apply": applied})
    passes = {name for name, (ok, _lets) in seen.items() if ok}
    assert passes == ({"false"} if has_it else {"false", "no section", "an empty one"}), seen
    if has_it:
        assert not seen["false"][1] and seen["true"][1] and seen["no section"][1], seen
    # a switch with an anchor of the operator's comes from Hermes' reader as a switch: an apply leaves it
    _member_dotenv(w, "")
    _edit_member_config(w, lambda doc: doc.update(session_search={key: False}))
    file = home / "config.yaml"
    file.write_text(file.read_text(encoding="utf-8").replace(f"{key}: false", f"{key}: &off false"), encoding="utf-8")
    assert f"{key}: &off false" in file.read_text(encoding="utf-8") and _check(w).ok, _check(w).problems
    ready = prepare.member("members", home, {})
    assert ready.changes == [] and ready.doc["session_search"][key] is False, ready.changes


def test_the_check_and_hermes_own_reader_agree_on_what_the_login_setting_says(hermes, tmp_path, monkeypatch):
    """``auth.inherit_default_logins`` as Hermes' own reader takes it from the member profile's file, beside what the check says to
    it and what an apply makes of the file: a profile that passes is one Hermes reads ``false`` from. On a Hermes without the
    setting the plugin asks for nothing and writes nothing. The verdict is the same with a key in the ``.env`` and without one:
    the check does not say whether the profile has a login."""
    from dsp import hermes_api
    from dsp.managed import prepare
    from gateway.run import _profile_runtime_scope
    from hermes_cli.config import DEFAULT_CONFIG

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    key, home = "inherit_default_logins", _home(w)
    has_it = key in DEFAULT_CONFIG["auth"]
    assert has_it == (hermes.src / "hermes_cli" / "login_inheritance.py").is_file()
    prepared = _member_plain(w).get("auth")
    assert prepared == ({key: False} if has_it else None) and _check(w).ok, (prepared, _check(w).problems)

    def inherits() -> bool:
        from hermes_cli.login_inheritance import inherits_default_logins

        with _profile_runtime_scope(home):
            return inherits_default_logins()
    seen = {}
    for name, section in {"false": {key: False}, "true": {key: True}, "no section": None, "an empty one": {}, "null": {key: None},
                          "a text": {key: "false"}, "a number": {key: 0}, "a list": {key: []}, "a mapping": {key: {"enabled": False}},
                          "beside another": {key: False, "codex_login_flow": "browser"}, "only another": {"codex_login_flow": "browser"},
                          "off for it all": False}.items():
        def put(doc, section=section):
            doc.pop("auth", None)
            if section is not None:
                doc["auth"] = section
        _edit_member_config(w, put)
        said = []
        for dotenv in ("", "ANTHROPIC_API_KEY=sk-ant-0123456789abcdefghijklmnop\n"):
            _member_dotenv(w, dotenv)
            result = _check(w, unlocked=["auth"])
            assert {f.path for f in result.findings} <= {f"auth.{key}"} and len(result.problems) == len(result.findings), result.problems
            said.append(result.problems)
        assert said[0] == said[1], (name, said)
        try:
            made = hermes_api.to_plain(prepare.member("members", home, {}).doc).get("auth")
        except ValueError as exc:                                   # what is no block of settings an apply does not replace
            assert has_it and not isinstance(section, dict), (name, exc)
        else:
            assert repr(made) == repr({**(section or {}), key: False} if has_it else section), (name, made)
        seen[name] = (not said[0], inherits() if has_it else None)
    hermes.write_report("login-setting", {"has_it": has_it, "passes, hermes inherits": seen})
    assert {name for name, (ok, _inherits) in seen.items() if ok} == ({"false", "beside another"} if has_it else set(seen)), seen
    if has_it:
        assert not any(lets for ok, lets in seen.values() if ok) and seen["true"][1] and seen["no section"][1], seen


def _below(where, *homes) -> str:
    """``where`` relative to the first of ``homes`` it is in."""
    where = Path(os.path.normpath(where))
    home = next((h for h in map(Path, homes) if where.is_relative_to(h)), None)
    assert home is not None, where                       # a folder outside every Hermes home: read how it can be named
    return where.relative_to(home).as_posix()


def test_every_folder_whose_files_hermes_hands_out_is_one_the_browsers_folder_is_refused_in(hermes, tmp_path, monkeypatch):
    """The folders Hermes attaches files from under ``gateway.strict``, and those a member's ``@file:`` may name by an
    absolute path: Hermes' own lists, asked for the member profile. Each by its whole path, since each can be a link."""
    from dsp.managed import restricted
    from gateway.platforms import base as media
    from gateway.run import _profile_runtime_scope
    try:
        from terminal_backends import credential_files
    except ImportError:                                  # 0.23.2
        from tools import credential_files

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    monkeypatch.setattr(media, "_HERMES_ROOT", w.root)
    (w.root / "kanban" / "boards" / "b1").mkdir(parents=True)
    (w.root / "kanban" / "boards" / "b1" / "kanban.db").write_bytes(b"")
    with _profile_runtime_scope(_home(w)):
        roots = media._media_delivery_allowed_roots()
    seen = {_below(root, *(w.root / "profiles").iterdir(), w.root, media._HERMES_HOME) for root in roots}
    seen |= {name for pair in credential_files._CACHE_DIRS for name in pair}
    hermes.write_report("folders-members-can-read", {"folders": sorted(seen)})
    board = "kanban/boards/b1/attachments"
    assert {"cache/documents", "downloads/connectors", board, "image_cache", "attachments"} <= seen, seen  # they were read
    assert seen - {board} <= set(restricted.HANDED_OUT), sorted(seen - {board} - set(restricted.HANDED_OUT))
    for name in seen:                                    # each a link of its own to another disk
        disk = tmp_path / "disk" / name.replace("/", "-")
        disk.mkdir(parents=True)
        (w.root / name).parent.mkdir(parents=True, exist_ok=True)
        if not (w.root / name).exists():
            (w.root / name).symlink_to(disk)
            assert restricted.browser_folder_problem(_home(w), str(disk / "browser")), name


@pytest.mark.parametrize("folder, reaches", [("cache/documents/browser", True), ("{root}/cache/documents/browser", True),
                                             ("{disk}/documents/browser", True), ("{linked}", True), ("browser", False),
                                             ("bot-desktop/browser-profile", False), ("{disk}-of-mine/browser", False)])
def test_red_the_logins_of_a_member_profiles_browser_in_a_media_cache_are_a_file_hermes_attaches(
        hermes, tmp_path, monkeypatch, folder, reaches):
    """``browser.user_data_dir`` names the folder of the browser a person opens on the profile's Bot Desktop
    (``profile_dir``). In a media cache Hermes attaches its files to an answer that names them; the check refuses the
    folder there, and passes one Hermes keeps to itself. Red on 4.2.12: the check passed both."""
    from gateway.platforms import base as media
    from gateway.run import _profile_runtime_scope
    try:
        from browser.desktop_profile import profile_dir
    except ImportError:                                  # 0.23.2
        from tools.bot_desktop.browser import profile_dir

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    monkeypatch.setattr(media, "_HERMES_ROOT", w.root)
    monkeypatch.setattr(media, "MEDIA_DELIVERY_SAFE_ROOTS", tuple(
        w.root / Path(r).relative_to(media._HERMES_HOME) for r in media.MEDIA_DELIVERY_SAFE_ROOTS))   # set at its import
    disk = tmp_path / "disk"                             # the profile's cache is kept on another disk
    if (_home(w) / "cache").exists():
        (_home(w) / "cache").rename(disk)
    else:
        disk.mkdir()
    (_home(w) / "cache").symlink_to(disk)
    linked = tmp_path / "private" / "browser"            # and an older cache of the root leads into the browser's folder
    if folder == "{linked}":
        shutil.rmtree(w.root / "image_cache", ignore_errors=True)
        (w.root / "image_cache").symlink_to(linked / "Default")
    folder = folder.format(root=w.root, disk=disk, linked=linked)
    _edit_member_config(w, lambda doc: doc.setdefault("browser", {}).update(user_data_dir=folder))
    with _profile_runtime_scope(_home(w)):
        cookies = Path(profile_dir()) / "Default" / "Cookies"
        cookies.parent.mkdir(parents=True)
        cookies.write_text("a login", encoding="utf-8")
        attached = media.validate_media_delivery_path(str(cookies))
    assert (attached is not None) == reaches, attached
    result = _check(w)
    assert [f.path for f in result.findings] == (["browser.user_data_dir"] if reaches else []), result.problems
