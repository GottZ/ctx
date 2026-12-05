"""DP-33a (red until the wave lands) on real Hermes (Hermes' reader and writer; the CI matrix runs it on v0.23.2,
the oldest supported release): with a user on Hermes' allowlist who is no operator, ``uninstall`` refuses and the
catch-all route stays, also when ``gateway.require_profile_route`` names Discord (a key no released Hermes reads:
in this phase it does not count); forced, it hands the bot-wide backfill switch over instead of giving it back."""

from __future__ import annotations

import pytest

from contract.test_with_plugin import _store_activate
from contract.test_without_plugin import STRANGER, build_world

pytestmark = pytest.mark.red("DP-33a")
BOT = "910000000000000009"
CATCH_ALL = "ctx_discord_policy:catch-all"
# What Hermes' gateway config loader bridged from config.yaml into os.environ while the test built Hermes' objects
# (first writer wins). The CLI process that runs ``uninstall`` has none of it; left in place, the plugin would read
# the member role as an entry of DISCORD_ALLOWED_ROLES it cannot take out, and keep the routes.
BRIDGED = ("DISCORD_ALLOWED_USERS", "DISCORD_ALLOWED_ROLES", "DISCORD_ALLOWED_CHANNELS", "DISCORD_IGNORED_CHANNELS",
           "DISCORD_FREE_RESPONSE_CHANNELS", "DISCORD_ALLOW_ALL_USERS", "DISCORD_ALLOW_BOTS", "DISCORD_HISTORY_BACKFILL",
           "GATEWAY_ALLOW_ALL_USERS", "GATEWAY_ALLOWED_USERS", "GATEWAY_MULTIPLEX_PROFILES")


def _as_the_cli_process(monkeypatch):
    for name in BRIDGED:
        monkeypatch.delenv(name, raising=False)


def test_uninstall_on_hermes_refuses_while_a_user_on_the_allowlist_would_lose_the_catch_all_route(hermes, tmp_path,
                                                                                                    monkeypatch):
    w = build_world(hermes, tmp_path, monkeypatch)
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    from dsp import hermes_api, manage
    from dsp.managed.apply import Refused

    _store_activate(w)
    _as_the_cli_process(monkeypatch)
    path = w.root / "config.yaml"
    token = set_hermes_home_override(str(w.root))
    try:
        doc = read_user_config_raw(path)
        doc["discord"]["allow_from"] = list(doc["discord"]["allow_from"]) + [STRANGER]
        doc.setdefault("gateway", {})["require_profile_route"] = ["discord"]
        atomic_config_replace(path, doc)
    finally:
        reset_hermes_home_override(token)

    def own():
        return [r.get("name") for r in hermes_api.read_config_raw(w.root).get("profile_routes") or []]

    with pytest.raises(Refused) as refused:
        manage.uninstall(BOT, by="cli", root=w.root)
    assert any("catch-all route" in p for p in refused.value.problems), refused.value.problems
    assert CATCH_ALL in own()
    # negative: forced, the routes go and the bot-wide backfill switch stays in Hermes' configuration
    manage.uninstall(BOT, by="cli", root=w.root, force=True)
    assert CATCH_ALL not in own()
    assert (hermes_api.read_config_raw(w.root).get("discord") or {}).get("history_backfill") is False


def test_uninstall_on_hermes_goes_through_without_force_where_only_operators_can_be_admitted(hermes, tmp_path,
                                                                                            monkeypatch):
    """The other side: Hermes' allowlist names only the operator, no role the plugin did not write, and pairing is off
    as Hermes itself resolves it for Discord (``_get_unauthorized_dm_behavior``). ``uninstall`` then needs no
    ``force``; it takes the plugin's routes out and hands the bot-wide backfill switch over."""
    w = build_world(hermes, tmp_path, monkeypatch)
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    from contract.test_without_plugin import _hermes_objects
    from dsp import hermes_api, manage

    _store_activate(w)
    path = w.root / "config.yaml"
    token = set_hermes_home_override(str(w.root))
    try:
        doc = read_user_config_raw(path)
        doc["unauthorized_dm_behavior"] = "ignore"
        atomic_config_replace(path, doc)
    finally:
        reset_hermes_home_override(token)
    fresh = _hermes_objects(w.root)
    assert fresh.runner._get_unauthorized_dm_behavior(fresh.Platform.DISCORD) == "ignore"   # Hermes: no pairing
    _as_the_cli_process(monkeypatch)
    manage.uninstall(BOT, by="cli", root=w.root)
    routes = [r.get("name") for r in hermes_api.read_config_raw(w.root).get("profile_routes") or []]
    assert CATCH_ALL not in routes, routes
    assert (hermes_api.read_config_raw(w.root).get("discord") or {}).get("history_backfill") is False, \
        "uninstall gave the bot-wide history backfill switch back"
