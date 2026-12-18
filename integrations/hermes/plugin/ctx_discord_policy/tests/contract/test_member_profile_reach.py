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

import json
import os
from pathlib import Path

import pytest

from contract.test_member_profile import _edit_member_config, _member_dotenv, _test_home
from contract.test_without_plugin import _forget_plugin_modules, build_world, event_for, message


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
    # a bundled platform plugin's manifest name names its directory's platform (Platform._missing_)
    ("gateway_key_by_manifest_name", {"gateway": {"Irc-Platform": {"enabled": True}}}, "irc",
     ["gateway.Irc-Platform"], {"gateway.Irc-Platform.enabled"}),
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
