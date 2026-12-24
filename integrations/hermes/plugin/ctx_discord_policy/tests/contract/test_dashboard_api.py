"""The settings page against Hermes' real dashboard app (4.0).

The plugin is installed into a temporary Hermes home; ``hermes_cli.web_server.app`` mounts
``dashboard/plugin_api.py`` exactly as in production (the hot-mount fallback on the first request), so every
request passes Hermes' own middleware chain: the session-token gate, the plugin runtime gate, the profile scope
dependency. Writes are checked on disk: the policy store (rev, audit, what stays read-only) and ``config.yaml``
(the plugin's settings only, through Hermes' own reader and atomic writer).

Protection pinned here, each through the real app:
* no route answers without a Hermes sign-in (the gate is Hermes', for every route of the page);
* a write from another origin or as a form post is refused;
* the page cannot set state, member role, profiles, channels or wake names, neither by a form nor by import;
* Hermes' own lints find no private import and no core override in the page's code.
"""

from __future__ import annotations

import importlib
import json
import shutil
import sys
from pathlib import Path
from types import SimpleNamespace

import pytest

REPO = Path(__file__).resolve().parents[2]
PLUGIN = "ctx_discord_policy"
BOT = "900000000000000001"
GUILD = "900000000000000002"
OP = "900000000000000011"
ROLE = "900000000000000041"
ROLE2 = "900000000000000042"
CHANNEL = "900000000000000051"
BASE = f"/api/plugins/{PLUGIN}/v1"
JSON_CT = {"Content-Type": "application/json"}
# The page's own code (the rest of the plugin belongs to other parts and has its own contract tests).
PAGE_FILES = ("dashboard/", "dsp/web/", "dsp/rpc.py", "dsp/snapshot.py")


def _install(home: Path) -> Path:
    target = home / "plugins" / PLUGIN
    if target.exists():
        shutil.rmtree(target)
    target.mkdir(parents=True)
    for name in ("__init__.py", "plugin.yaml"):
        shutil.copy2(REPO / name, target / name)
    for name in ("dsp", "dashboard"):
        shutil.copytree(REPO / name, target / name, ignore=shutil.ignore_patterns("__pycache__"))
    return target


def _set_plugins(**values) -> None:
    from hermes_cli.config import load_config, save_config

    cfg = load_config()
    plugins = cfg.setdefault("plugins", {})
    plugins.update(values)
    save_config(cfg)


def _dsp(name: str):
    return importlib.import_module(f"dsp.{name}")


@pytest.fixture(scope="module")
def dash(hermes):
    from hermes_constants import get_default_hermes_root

    home = Path(get_default_hermes_root())
    plugin_dir = _install(home)
    _set_plugins(enabled=[PLUGIN], disabled=[])
    from starlette.testclient import TestClient

    from hermes_cli import web_server
    from hermes_cli.web_server import _SESSION_HEADER_NAME, _SESSION_TOKEN, app

    web_server._dashboard_plugins_cache = None
    original_routes = list(app.router.routes)
    anonymous = TestClient(app)
    client = TestClient(app)
    client.headers[_SESSION_HEADER_NAME] = _SESSION_TOKEN
    ns = SimpleNamespace(home=home, plugin_dir=plugin_dir, app=app, client=client, anonymous=anonymous,
                         hermes=hermes, original_routes=original_routes, session=(_SESSION_HEADER_NAME, _SESSION_TOKEN))
    try:
        first = client.get(f"{BASE}/meta")
        assert first.status_code == 200, first.text
        yield ns
    finally:
        app.router.routes[:] = original_routes
        web_server._dashboard_plugins_cache = None


def _data(dash) -> Path:
    return dash.home / "plugin-data" / PLUGIN


def _store(dash):
    return _dsp("store.file").PolicyStore(_data(dash) / "policy.json")


@pytest.fixture
def bound(dash):
    """A clean store with one server an operator activated (pending, member role and profiles chosen)."""
    data = _data(dash)
    shutil.rmtree(data, ignore_errors=True)
    data.mkdir(parents=True)
    ops, store = _dsp("store.ops"), _store(dash)
    ops.activate(store, BOT, GUILD, by=OP)
    ops.set_member_role(store, BOT, GUILD, ROLE, by=OP)
    ops.set_profiles(store, BOT, GUILD, members="members", by=OP)
    ops.set_general_profile(store, BOT, "members", by=OP)     # as manage.activate does for the first server
    ops.update_fields(store, BOT, GUILD, {"conversation.ambient_channels": [CHANNEL]}, by=OP)
    yield store
    shutil.rmtree(data, ignore_errors=True)


def _rev(store) -> int:
    return store.read().guild(BOT, GUILD)["rev"]


def _report(dash, name: str, payload: dict) -> None:
    dash.hermes.write_report(name, payload)


# ── the gate and the mount ──────────────────────────────────────────────────────────────────────


ROUTES = [("GET", "/meta"), ("GET", "/overview"), ("GET", "/schema"), ("GET", f"/guilds/{BOT}/{GUILD}"),
          ("PATCH", f"/guilds/{BOT}/{GUILD}"), ("POST", f"/guilds/{BOT}/{GUILD}/guidance"),
          ("POST", f"/guilds/{BOT}/{GUILD}/guidance/restore"), ("POST", f"/guilds/{BOT}/{GUILD}/reset"),
          ("GET", f"/guilds/{BOT}/{GUILD}/export"), ("POST", f"/guilds/{BOT}/{GUILD}/import"), ("POST", "/preview"),
          ("GET", "/settings"), ("PUT", "/settings"), ("GET", "/audit"), ("GET", f"/directory/{BOT}/{GUILD}"),
          ("GET", f"/members/{BOT}/{GUILD}"), ("GET", f"/users/{BOT}"), ("GET", "/member-profile-keys"),
          ("GET", "/profiles"), ("PUT", f"/guilds/{BOT}/{GUILD}/profiles"), ("PUT", f"/bots/{BOT}/general-profile")]


def test_the_route_list_is_the_page_s_route_list(dash):
    routes = _dsp("web.routes")
    expected = {(m, "/" + p.strip("/").replace(BOT, "([^/]+)").replace(GUILD, "([^/]+)")) for m, p in ROUTES}
    assert expected == {(m, pattern.pattern) for m, pattern, _h in routes.ROUTES}


@pytest.mark.parametrize("method,path", ROUTES)
def test_every_route_needs_a_hermes_sign_in(dash, bound, method, path):
    """Protection: no route of the page is reachable without the dashboard credential (Hermes' gate)."""
    before = bound.read().data
    response = dash.anonymous.request(method, BASE + path, headers=JSON_CT,
                                      content=json.dumps({"expected_rev": _rev(bound), "section": "identity",
                                                          "changes": {"identity.bot_name": "x"}}))
    assert response.status_code == 401, (method, path, response.status_code, response.text[:200])
    assert bound.read().data == before


def test_meta_answers_behind_the_gate(dash, bound):
    body = dash.client.get(f"{BASE}/meta").json()
    assert body["plugin_version"] == "4.2.13" and body["api"] == 2 and body["mode"] == "snapshot"
    _report(dash, "dashboard-meta", {"meta": body})


def test_a_disabled_plugin_answers_not_found(dash):
    _set_plugins(enabled=[], disabled=[PLUGIN])
    try:
        assert dash.client.get(f"{BASE}/meta").status_code == 404
    finally:
        _set_plugins(enabled=[PLUGIN], disabled=[])
    assert dash.client.get(f"{BASE}/meta").status_code == 200


def test_the_backend_loads_its_own_copy_of_the_package_and_no_hermes_module_is_replaced(dash):
    api = next(m for n, m in sys.modules.items() if n.startswith("hermes_dashboard_plugin_") and PLUGIN in n)
    assert api.PACKAGE in sys.modules and sys.modules[api.PACKAGE].__file__.startswith(str(dash.plugin_dir))
    assert not any(n.startswith(("hermes_cli.", "gateway.")) and getattr(m, "__file__", "") and
                   str(dash.plugin_dir) in str(getattr(m, "__file__", "")) for n, m in list(sys.modules.items()))


def test_hermes_lints_find_no_private_import_and_no_core_override_in_the_page(dash):
    from hermes_cli.plugin_validate_core_override import core_override_findings
    from hermes_cli.plugin_validate_private_imports import private_import_findings

    private = [f for f in private_import_findings(REPO) if f.startswith(PAGE_FILES)]
    override = [f for f in core_override_findings(REPO) if f.startswith(PAGE_FILES)]
    _report(dash, "dashboard-lints", {"private": private, "override": override})
    assert private == [] and override == []


# ── the request guard through the real app ──────────────────────────────────────────────────────


@pytest.mark.parametrize("ctype", ["text/plain", "application/x-www-form-urlencoded"])
def test_form_posts_are_refused(dash, bound, ctype):
    rev = _rev(bound)
    response = dash.client.patch(f"{BASE}/guilds/{BOT}/{GUILD}", headers={"Content-Type": ctype},
                                 content=json.dumps({"expected_rev": rev, "section": "identity",
                                                     "changes": {"identity.bot_name": "x"}}))
    assert response.status_code == 415
    assert _rev(bound) == rev


@pytest.mark.parametrize("headers", [
    {"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"},
    {"Origin": "http://testserver:8080", "Sec-Fetch-Site": "same-site"},
    {"Origin": "https://evil.example"},
    {"Sec-Fetch-Site": "cross-site"},
])
def test_writes_from_another_origin_are_refused(dash, bound, headers):
    """Protection: a signed-in browser's write that another page made is refused."""
    rev = _rev(bound)
    for method, path, body in (("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": rev, "section": "identity",
                                                                    "changes": {"identity.bot_name": "x"}}),
                               ("PUT", "/settings", {"expected_digest": "x", "values": {"operator_label": "x"}}),
                               ("PUT", f"/guilds/{BOT}/{GUILD}/profiles", {"expected_rev": rev, "members": None}),
                               ("PUT", f"/bots/{BOT}/general-profile", {"expected": None, "profile": None})):
        response = dash.client.request(method, BASE + path, headers={**JSON_CT, **headers}, json=body)
        assert response.status_code == 403, (method, headers, response.text)
    assert _rev(bound) == rev


def test_native_client_and_same_origin_writes_pass(dash, bound):
    url = f"{BASE}/guilds/{BOT}/{GUILD}"
    rev = _rev(bound)
    native = dash.client.patch(url, headers=JSON_CT, json={"expected_rev": rev, "section": "identity",
                                                           "changes": {"identity.bot_name": "Lamp"}})
    assert native.status_code == 200, native.text
    webapp = dash.client.patch(url, headers={**JSON_CT, "Origin": "http://testserver", "Sec-Fetch-Site": "same-origin"},
                               json={"expected_rev": rev + 1, "section": "identity",
                                     "changes": {"identity.bot_name": "Lamp 2"}})
    assert webapp.status_code == 200, webapp.text
    snap = bound.read()
    assert snap.guild(BOT, GUILD)["identity"]["bot_name"] == "Lamp 2" and snap.data["audit"][-1]["via"] == "dashboard"


def test_get_never_changes_state_and_bodies_are_capped(dash, bound):
    rev = _rev(bound)
    assert dash.client.get(f"{BASE}/guilds/{BOT}/{GUILD}/guidance", params={"text": "x"}).status_code == 405
    big = json.dumps({"expected_rev": rev, "text": "x" * (300 * 1024)})
    assert dash.client.post(f"{BASE}/guilds/{BOT}/{GUILD}/guidance", headers=JSON_CT, content=big).status_code == 413
    nested = "[" * 100_000 + "]" * 100_000
    response = dash.client.post(f"{BASE}/guilds/{BOT}/{GUILD}/guidance", headers=JSON_CT, content=nested)
    assert response.status_code == 400 and response.json()["error"]["code"] == "bad_request"
    assert _rev(bound) == rev


# ── what the page may write ─────────────────────────────────────────────────────────────────────


@pytest.mark.parametrize("path,value", [("state", "active"), ("admission.member_role", ROLE2),
                                        ("profiles.members", "community"), ("profiles.operators", "work"),
                                        ("conversation.ambient_channels", []), ("conversation.excluded_channels", [CHANNEL]),
                                        ("identity.wake_names", ["lamp"])])
def test_the_page_cannot_set_what_reaches_hermes_configuration(dash, bound, path, value):
    """Protection (through the real app): state, member role, profiles, channels and wake names are an
    operator's action; the page answers config_effective and the store stays as it was."""
    before = bound.read().guild(BOT, GUILD)
    response = dash.client.patch(f"{BASE}/guilds/{BOT}/{GUILD}", headers=JSON_CT,
                                 json={"expected_rev": before["rev"], "section": "identity", "changes": {path: value}})
    assert response.status_code == 422 and response.json()["error"]["code"] == "config_effective", response.text
    lifecycle = dash.client.post(f"{BASE}/guilds/{BOT}/{GUILD}/state", headers=JSON_CT,
                                 json={"expected_rev": before["rev"], "state": "active"})
    assert lifecycle.status_code == 404
    assert bound.read().guild(BOT, GUILD) == before


def test_an_import_cannot_set_what_reaches_hermes_configuration(dash, bound):
    before = bound.read().guild(BOT, GUILD)
    exported = dash.client.get(f"{BASE}/guilds/{BOT}/{GUILD}/export").json()
    guild = exported["bots"][BOT]["guilds"][GUILD]
    guild.update(state="active", admission={"member_role": ROLE2})
    guild["profiles"]["members"] = "community"
    guild["conversation"]["ambient_channels"] = []
    guild["identity"]["bot_name"] = "Imported"
    response = dash.client.post(f"{BASE}/guilds/{BOT}/{GUILD}/import", headers=JSON_CT,
                                json={"expected_rev": before["rev"], "document": exported})
    assert response.status_code == 200, response.text
    assert response.json()["ignored"] == ["state", "admission.member_role", "profiles.members",
                                          "conversation.ambient_channels"]
    after = bound.read().guild(BOT, GUILD)
    assert after["identity"]["bot_name"] == "Imported"
    assert (after["state"], after["admission"], after["profiles"], after["conversation"]["ambient_channels"]) == \
        (before["state"], before["admission"], before["profiles"], before["conversation"]["ambient_channels"])
    _report(dash, "dashboard-import", {"ignored": response.json()["ignored"]})


def test_the_overview_shows_the_operator_tools_dry_run_and_writes_nothing(dash, bound):
    """The page reads the configuration through the operator's own planning (a dry run): Hermes' config files
    stay as they were."""
    config = dash.home / "config.yaml"
    before = config.read_bytes()
    body = dash.client.get(f"{BASE}/overview").json()
    bot = next(b for b in body["bots"] if b["id"] == BOT)
    row = next(g for g in bot["guilds"] if g["id"] == GUILD)
    assert row["state"] == "pending" and row["member_role"] == ROLE
    assert row["profiles"]["members_effective"] == "members"
    assert row["member_check"]["profile"] == "members" and row["member_check"]["ok"] is False   # no such profile
    assert bot["configuration"]["available"] in (True, False)
    if bot["configuration"]["available"]:
        assert bot["configuration"]["changes"]                     # nothing applied yet: an apply would write
        assert row["admission"]["admitted"] is False and row["admission"]["pending"]
    assert config.read_bytes() == before
    assert not (dash.home / "profiles" / "members").exists()
    _report(dash, "dashboard-overview", {"configuration": bot["configuration"], "row": row})


def test_global_settings_are_written_into_the_default_profiles_config(dash, bound):
    from hermes_cli.config import load_config

    path = dash.home / "config.yaml"
    path.write_text(path.read_text(encoding="utf-8") + "# kept: a comment of the operator\n", encoding="utf-8")
    before = load_config()
    store_bytes = bound.path.read_bytes()
    got = dash.client.get(f"{BASE}/settings").json()
    assert got["readable"] is True
    response = dash.client.put(f"{BASE}/settings", headers=JSON_CT, json={
        "expected_digest": got["digest"], "values": {"operators": [OP], "operator_label": "the host"}})
    assert response.status_code == 200, response.text
    assert response.json()["apply_needed"] is True
    after = load_config()
    settings = after["plugins"]["entries"][PLUGIN]["settings"]
    assert settings["operators"] == OP and settings["operator_label"] == "the host"
    assert dash.client.get(f"{BASE}/settings").json()["values"]["operators"] == [OP]
    assert after["plugins"]["enabled"] == before["plugins"]["enabled"]       # other keys unchanged
    assert "# kept: a comment of the operator" in path.read_text(encoding="utf-8")
    assert bound.path.read_bytes() == store_bytes                           # never the policy store
    stale = dash.client.put(f"{BASE}/settings", headers=JSON_CT, json={
        "expected_digest": got["digest"], "values": {"operator_label": "again"}})
    assert stale.status_code == 409
    _report(dash, "dashboard-settings-write", {"written": response.json()["written"]})


def test_settings_are_not_written_over_a_broken_configuration(dash, bound):
    """Hermes serves a fallback copy for an unreadable config.yaml; the page refuses to write over it."""
    path = dash.home / "config.yaml"
    good = path.read_bytes()
    digest = dash.client.get(f"{BASE}/settings").json()["digest"]
    try:
        path.write_bytes(good + b"\n  broken: [unclosed\n")
        response = dash.client.put(f"{BASE}/settings", headers=JSON_CT, json={
            "expected_digest": digest, "values": {"operator_label": "x"}})
        assert response.status_code == 423, response.text
        assert path.read_bytes().endswith(b"broken: [unclosed\n")
        _report(dash, "dashboard-broken-config", {"status": response.status_code})
    finally:
        path.write_bytes(good)


def test_the_settings_writer_writes_only_the_plugins_entry(dash):
    """``hermes_api.set_plugin_settings``: Hermes' comment-preserving reader, atomic replace, read back."""
    hermes_api = _dsp("hermes_api")
    path = dash.home / "config.yaml"
    before = hermes_api.read_config_raw(dash.home)
    changed = hermes_api.set_plugin_settings(dash.home, {"notify_operators": False})
    assert changed == ["notify_operators"] and hermes_api.set_plugin_settings(dash.home, {"notify_operators": False}) == []
    after = hermes_api.read_config_raw(dash.home)
    assert hermes_api.to_plain({k: v for k, v in after.items() if k != "plugins"}) == \
        hermes_api.to_plain({k: v for k, v in before.items() if k != "plugins"})
    assert after["plugins"]["entries"][PLUGIN]["settings"]["notify_operators"] is False
    assert oct(path.stat().st_mode & 0o777) == "0o600"
    hermes_api.set_plugin_settings(dash.home, {"notify_operators": True})


# ── plugins.isolation: host ─────────────────────────────────────────────────────────────────────


def test_a_hosted_backend_is_reached_only_through_hermes_gate(dash, bound):
    """``plugins.isolation: host``: the parent forwards a request to the plugin-host child only after its own
    gate; anonymous requests get 401 there, signed-in ones are served by the router in the child."""
    from hermes_cli import web_server

    _set_plugins(isolation="host")
    dash.app.router.routes[:] = dash.original_routes
    web_server._dashboard_plugins_cache = None
    try:
        assert dash.anonymous.get(f"{BASE}/meta").status_code == 401
        served = dash.client.get(f"{BASE}/meta")
        assert served.status_code == 200, served.text
        assert served.json()["api"] == 2
        assert dash.anonymous.patch(f"{BASE}/guilds/{BOT}/{GUILD}", headers=JSON_CT, json={}).status_code == 401
        _report(dash, "dashboard-hosted", {"served": served.status_code})
    finally:
        _set_plugins(isolation="in_process")
        dash.app.router.routes[:] = dash.original_routes
        web_server._dashboard_plugins_cache = None
        try:
            from hermes_cli.plugins import get_plugin_manager

            host = getattr(get_plugin_manager(), "_plugin_host_instance", None)
            if host is not None:
                host.shutdown()
        except Exception:
            pass
        assert dash.client.get(f"{BASE}/meta").status_code == 200
