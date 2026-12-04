"""The settings page's public Hermes surfaces against real Hermes (4.0): plugin RPC registration and names, the
secret scope, the plugin event, the managed-install refusal, and the setting Hermes' own form accepts."""

from __future__ import annotations

import importlib
import inspect
from pathlib import Path
from types import SimpleNamespace

import pytest

PLUGIN = "ctx_discord_policy"
REPO = Path(__file__).resolve().parents[2]


def test_rpc_method_names_pass_hermes_rule_and_register_through_plugin_context(hermes, anchor):
    """``ctx.register_rpc(name, handler)`` (``PluginContext``) serves ``plugin.<id>.<name>``; our names pass
    Hermes' own name rule, and registering takes exactly the four read methods."""
    rpc = anchor.mod("rpc")
    from hermes_cli.plugin_events import plugin_event_name
    from hermes_cli.plugins import PluginContext

    assert callable(getattr(PluginContext, "register_rpc", None))
    assert list(inspect.signature(PluginContext.register_rpc).parameters)[:3] == ["self", "name", "handler"]
    names = [plugin_event_name(PLUGIN, name, kind="RPC method") for name in rpc.READ_METHODS]
    assert names == [f"plugin.{PLUGIN}.{n}" for n in rpc.READ_METHODS]
    registered = {}
    rpc.register(SimpleNamespace(register_rpc=lambda name, fn: registered.setdefault(name, fn)),
                 SimpleNamespace(root=anchor.home))
    assert list(registered) == list(rpc.READ_METHODS)
    # Hermes serves a method as handler(dict(params), session_id=...); without a bot in this copy every handler
    # answers None (members.search/users.resolve: also with member search on, which is the default).
    bot, guild = "900000000000000001", "900000000000000002"
    calls = {"directory.guilds": {"bot": bot}, "directory.guild": {"bot": bot, "guild": guild},
             "members.search": {"bot": bot, "guild": guild, "q": "al"}, "users.resolve": {"bot": bot, "ids": []}}
    for name, params in calls.items():
        assert registered[name](dict(params), session_id=None) is None, name
    hermes.write_report("dashboard-rpc", {"methods": names})


def test_the_bot_token_comes_from_the_secret_scope(hermes, anchor):
    from agent.secret_scope import get_secret

    assert "default" in inspect.signature(get_secret).parameters
    assert anchor.mod("hermes_api").secret("DISCORD_BOT_TOKEN") is None      # a fresh home: none, no exception
    assert anchor.mod("web.members").bot_token() is None


def test_the_settings_event_is_hermes_own_and_harmless_without_a_gateway(hermes, anchor):
    from hermes_cli.plugin_events import broadcast_plugin_event

    assert list(inspect.signature(broadcast_plugin_event).parameters) == ["plugin_id", "event", "payload"]
    anchor.mod("hermes_api").broadcast_settings_changed(["operators"])


def test_a_managed_install_is_not_written(hermes, anchor, monkeypatch):
    hermes_api = anchor.mod("hermes_api")
    (anchor.home / "config.yaml").write_text("plugins:\n  enabled: []\n", encoding="utf-8")
    monkeypatch.setenv("HERMES_MANAGED", "nix")
    with pytest.raises(hermes_api.ConfigNotWritable, match="managed"):
        hermes_api.set_plugin_settings(anchor.home, {"operator_label": "x"})
    assert (anchor.home / "config.yaml").read_text(encoding="utf-8") == "plugins:\n  enabled: []\n"
    monkeypatch.delenv("HERMES_MANAGED")
    assert hermes_api.set_plugin_settings(anchor.home, {"operator_label": "x"}) == ["operator_label"]


def test_the_public_url_of_the_origin_check_is_the_dashboards_own_setting(hermes, anchor, monkeypatch):
    hermes_api = anchor.mod("hermes_api")
    monkeypatch.delenv("HERMES_DASHBOARD_PUBLIC_URL", raising=False)
    assert hermes_api.dashboard_public_url() == ""
    (anchor.home / "config.yaml").write_text("dashboard:\n  public_url: https://dash.example/hermes\n",
                                             encoding="utf-8")
    assert hermes_api.dashboard_public_url() == "https://dash.example/hermes"
    from hermes_cli.dashboard_auth.prefix import resolve_public_url

    assert resolve_public_url() == "https://dash.example/hermes"           # the value Hermes' own check uses
    monkeypatch.setenv("HERMES_DASHBOARD_PUBLIC_URL", "https://other.example")
    assert hermes_api.dashboard_public_url() == "https://other.example" == resolve_public_url()


def test_member_search_is_a_setting_hermes_own_form_accepts(hermes, anchor):
    """``member_search`` (auto | off) is declared so that Hermes' own settings writer takes it (and its form
    offers it); any other value is refused there, not only in the plugin."""
    from hermes_cli.plugins_settings import save_plugin_settings

    with pytest.raises(ValueError):
        save_plugin_settings(PLUGIN, REPO, {"member_search": "maybe"})
    save_plugin_settings(PLUGIN, REPO, {"member_search": "off"})
    assert anchor.mod("hermes_api").plugin_settings(anchor.home).get("member_search") == "off"
    save_plugin_settings(PLUGIN, REPO, {"member_search": "auto"})


def test_the_directory_reader_and_the_bot_side_agree_on_the_place(hermes, anchor):
    snapshot, directory = anchor.mod("snapshot"), anchor.mod("web.directory")
    assert snapshot.directory_dir(anchor.home, "900000000000000001") == \
        directory.directory_root(anchor.home) / "900000000000000001"
    assert snapshot.DIRECTORY_SCHEMA == directory.SCHEMA
    from hermes_constants import get_default_hermes_root

    assert Path(get_default_hermes_root()) == anchor.home
    importlib.import_module("dsp.web.routes")
