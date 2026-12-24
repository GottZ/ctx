"""The settings page backend's guard and routes, without Hermes (4.0).

The routes are framework-free (``dsp.web.routes.handle(WebRequest) -> WebResponse``); FastAPI only carries
them in ``dashboard/plugin_api.py``. These tests drive the handlers directly with a stand-in for Hermes;
``tests/contract/test_dashboard_api.py`` drives the same code through Hermes' real dashboard app.

Protection pinned here: the page writes plain store settings only. Whatever an operator's action carries into
Hermes' configuration (state, member role, profiles, channels, wake names) is neither a form field, nor
resettable, nor importable (:func:`test_every_store_field_that_reaches_the_configuration_is_read_only_on_the_page`
derives that list from ``dsp.manage.plan_for`` itself).
"""

from __future__ import annotations

import copy
import json
import re
from pathlib import Path
from types import SimpleNamespace

import pytest
from fakes.dashboard import FakeReport, FakeBackend

BOT = "900000000000000001"
GUILD = "900000000000000002"
GUILD2 = "900000000000000003"
OP = "900000000000000011"
CHANNEL = "900000000000000051"
CHANNEL2 = "900000000000000052"
ROLE = "900000000000000041"
ROLE2 = "900000000000000042"
PLUGIN_DIR = Path(__file__).resolve().parents[2]


@pytest.fixture
def web(anchor):
    ns = SimpleNamespace()
    ns.anchor = anchor
    ns.routes = anchor.mod("web.routes")
    ns.guard = anchor.mod("web.guard")
    ns.catalog = anchor.mod("web.catalog")
    ns.ops = anchor.mod("store.ops")
    ns.file = anchor.mod("store.file")
    ns.schema = anchor.mod("store.schema")
    ns.hermes_api = anchor.mod("hermes_api")
    ns.backend = FakeBackend()
    ns.root = anchor.home
    ns.data = ns.hermes_api.plugin_data_dir(ns.root)
    ns.store = ns.file.PolicyStore(ns.data / "policy.json")

    def call(method, path, body=None, query=None):
        req = ns.routes.WebRequest(method=method, path=path, query=query or {}, body=body, root=ns.root,
                                   backend=ns.backend)
        resp = ns.routes.handle(req)
        json.dumps(resp.body)  # every answer is JSON
        return resp

    ns.call = call
    return ns


def _bind(web, guild=GUILD):
    """A server an operator activated (pending), with the member role and profiles chosen."""
    ops = web.ops
    ops.activate(web.store, BOT, guild, by=OP)
    ops.set_member_role(web.store, BOT, guild, ROLE, by=OP)
    ops.set_profiles(web.store, BOT, guild, members="members", by=OP)
    return web.store.read().guild(BOT, guild)["rev"]


def _directory(web, guilds=((GUILD, "Example Server"),), *, roles=((ROLE, "Members"),), at=None):
    import time

    folder = web.data / "directory" / BOT
    folder.mkdir(parents=True, exist_ok=True)
    when = time.time() if at is None else at
    (folder / "index.json").write_text(json.dumps({
        "schema": 1, "bot": BOT, "bot_name": "Lamplighter", "written_at": when, "reason": "test",
        "guilds": [{"id": g, "name": n, "icon": None} for g, n in guilds]}), encoding="utf-8")
    for guild, name in guilds:
        (folder / f"{guild}.json").write_text(json.dumps({
            "schema": 1, "guild": guild, "name": name, "icon": None, "written_at": when,
            "channels": [{"id": CHANNEL, "name": "general", "kind": "text", "parent_id": None, "position": 0}],
            "roles": [{"id": r, "name": n, "color": 0, "position": 1, "managed": False} for r, n in roles],
            "emojis": []}), encoding="utf-8")


# ── guard ───────────────────────────────────────────────────────────────────────────────────────


def _pre(web, method, headers=None, origin=True):
    return web.guard.precheck(method, {k.lower(): v for k, v in (headers or {}).items()}, origin_ok=lambda: origin)


@pytest.mark.parametrize("ctype", ["text/plain", "application/x-www-form-urlencoded", "multipart/form-data", ""])
def test_guard_writes_need_a_json_body(web, ctype):
    """An HTML form can post text/plain, urlencoded or multipart, never application/json."""
    response = _pre(web, "POST", {"Content-Type": ctype})
    assert response.status == 415 and response.body["error"]["code"] == "json_only"


def test_guard_checks_the_origin_of_writes_only(web):
    json_ct = {"Content-Type": "application/json; charset=utf-8"}
    assert _pre(web, "PATCH", json_ct, origin=False).status == 403
    assert _pre(web, "GET", origin=False) is None
    for method in ("POST", "PUT", "PATCH", "DELETE"):
        assert _pre(web, method, json_ct) is None

    def boom():
        raise RuntimeError("origin check broke")

    assert web.guard.precheck("POST", {"content-type": "application/json"}, origin_ok=boom).status == 403
    assert _pre(web, "OPTIONS", json_ct).status == 405


def test_the_origin_rule_is_hermes_rule_for_cookie_writes(web):
    check = web.guard.origin_ok
    assert check({}, host="127.0.0.1:9119", scheme="http")                                    # native client
    assert check({"sec-fetch-site": "none"}, host="h", scheme="http")
    assert not check({"sec-fetch-site": "cross-site", "origin": "http://evil.example"}, host="h", scheme="http")
    assert not check({"sec-fetch-site": "same-site", "origin": "http://h:1"}, host="h", scheme="http")
    assert not check({"sec-fetch-site": "cross-site"}, host="h", scheme="http")                # no origin, a page
    assert check({"sec-fetch-site": "same-origin", "origin": "https://dash.example"}, host="internal:9119",
                 scheme="http", public_url="https://dash.example")
    assert check({"origin": "http://127.0.0.1:9119"}, host="127.0.0.1:9119", scheme="http")
    assert not check({"origin": "http://internal"}, host="internal", scheme="http", public_url="https://dash.example")
    for bad in ("http://127.0.0.1:9119/path", "http://user@127.0.0.1:9119", "null", "file:///x",
                "http://127.0.0.1:9119, http://evil.example"):
        assert not check({"origin": bad}, host="127.0.0.1:9119", scheme="http"), bad
    assert not check({"origin": "http://127.0.0.1:5173"}, host="127.0.0.1:9119", scheme="http")
    assert check({"origin": "https://dash.example"}, host="internal", scheme="http",
                 public_url="https://dash.example/hermes/")
    assert not check({"origin": "http://h", "sec-fetch-site": "same-origin, cross-site"}, host="h", scheme="http")


_PRIVATE = re.compile(r"hermes_cli\.(plugin_host_http_auth|dashboard_auth\.|web_server|plugins_settings|plugins_state|"
                      r"inventory|gateway_client|gateway_runtime|profiles\b|plugin_rpc)|tools\.hook_output_spill|"
                      r"RUNTIME|status_lock|from \.\. import hermes\b|from \. import hermes\b")


def test_the_page_reads_no_private_hermes_module():
    """The settings page's code imports Hermes only through ``dsp.hermes_api`` (Hermes' own lint runs in the
    contract suite against each ref); the sign-in check is Hermes' gate, not a private function."""
    files = [PLUGIN_DIR / "dashboard" / "plugin_api.py", PLUGIN_DIR / "dsp" / "rpc.py", PLUGIN_DIR / "dsp" / "snapshot.py",
             *sorted((PLUGIN_DIR / "dsp" / "web").glob("*.py"))]
    hits = [(f.name, m.group(0)) for f in files for m in _PRIVATE.finditer(f.read_text(encoding="utf-8"))]
    assert hits == []
    for f in files:
        text = f.read_text(encoding="utf-8")
        assert not re.search(r"^\s*(from|import) (hermes_cli|gateway|agent|tools|hermes_constants)\b", text, re.M), f


# ── reading ─────────────────────────────────────────────────────────────────────────────────────


def test_meta_names_version_api_and_the_rpc_methods(web):
    body = web.call("GET", "/meta").body
    assert body["plugin_version"] == "4.2.13" and body["api"] == 2 and body["mode"] == "snapshot"
    assert body["features"]["rpc_methods"] == ["directory.guilds", "directory.guild", "members.search",
                                               "users.resolve"]
    assert body["act"] == {"discord": "/policy", "cli": "hermes ctx-discord-policy"}
    assert not {"process", "surface", "runtime_api", "conflict"} & set(body)


def test_overview_without_any_bot_explains_the_next_step(web):
    body = web.call("GET", "/overview").body
    assert body["bots"] == [] and "start the Hermes gateway" in body["next_step"]
    assert body["operators"] == {"count": 1, "readable": True}


def test_overview_shows_each_servers_state_role_profiles_check_and_admission(web):
    _directory(web, ((GUILD, "Example Server"), (GUILD2, "Second Server")))
    _bind(web)
    web.ops.set_general_profile(web.store, BOT, "members", by=OP)
    web.backend.report = FakeReport(changes=["default: discord.allowed_roles += " + ROLE], pending={
        GUILD: "the server's route is new or changed and takes effect at the next gateway start"},
        restart_needed=True)
    web.backend.profile_checks["members"] = ("gateway.strict is not on",)
    body = web.call("GET", "/overview").body
    bot = body["bots"][0]
    assert bot["id"] == BOT and bot["name"] == "Lamplighter" and bot["online"] is True
    assert bot["general_profile"] == "members" and bot["general_check"]["ok"] is False
    assert bot["configuration"]["available"] is True and bot["configuration"]["restart_needed"] is True
    assert bot["configuration"]["changes"] == ["default: discord.allowed_roles += " + ROLE]
    first, second = bot["guilds"]
    assert first["id"] == GUILD and first["state"] == "pending" and first["configured"] is True
    assert first["member_role"] == ROLE and first["member_role_name"] == "Members"
    assert first["profiles"] == {"members": "members", "operators": None, "general": "members",
                                 "members_effective": "members", "operators_effective": "default"}
    assert first["member_check"] == {"profile": "members", "ok": False, "problems": ["gateway.strict is not on"]}
    assert first["admission"] == {"admitted": False, "pending": web.backend.report.pending[GUILD]}
    assert second == {**second, "state": "unbound", "configured": False, "member_role": None, "member_check": None,
                      "admission": {"admitted": False, "pending": None}}
    assert web.backend.checked == ["members"]                     # one check per profile, not per server
    assert "protection" not in body and "other_profiles" not in body


def test_overview_says_when_the_configuration_cannot_be_computed(web):
    _bind(web)
    web.backend.reconcile_error = type("Refused", (RuntimeError,), {})("x")
    web.backend.reconcile_error.problems = ["profile 'members' is chosen both for members and for operators"]
    bot = web.call("GET", "/overview").body["bots"][0]
    assert bot["configuration"]["available"] is False and "chosen both" in bot["configuration"]["error"]
    assert bot["guilds"][0]["admission"] == {"admitted": None, "pending": None}


def test_overview_is_read_only_when_the_store_is_damaged(web):
    web.data.mkdir(parents=True, exist_ok=True)
    (web.data / "policy.json").write_text("{not json", encoding="utf-8")
    body = web.call("GET", "/overview").body
    assert body["mode"] == "read-only" and body["store"]["state"] == "corrupt"
    assert web.call("GET", "/meta").body["mode"] == "read-only"


def test_a_bot_that_is_not_the_default_profiles_is_not_found(web):
    _bind(web)
    other = "900000000000000009"
    assert web.call("GET", f"/guilds/{other}/{GUILD}").status == 404
    assert web.call("GET", f"/guilds/{BOT}/900000000000000777").status == 404     # unknown server
    assert web.call("GET", "/guilds/x/y").status == 404


def test_the_bot_the_gateway_recorded_is_known_before_it_has_a_server(web, anchor):
    anchor.mod("manage").record_bot(BOT, web.root)
    assert [b["id"] for b in web.call("GET", "/overview").body["bots"]] == [BOT]


def test_schema_lists_the_page_sections_and_the_read_only_fields(web):
    body = web.call("GET", "/schema").body
    assert [s["key"] for s in body["sections"]] == ["identity", "guidance", "public_lanes", "operator_lane", "managers",
                                                    "templates"]
    paths = [f["path"] for s in body["sections"] for f in s["fields"]]
    assert "prompts.history" not in paths and not set(paths) & {r["path"] for r in body["readonly"]}
    assert [r["path"] for r in body["readonly"]] == ["state", "admission.member_role", "conversation.ambient_channels",
                                                     "conversation.excluded_channels", "identity.wake_names"]
    # 4.1.0: the profiles are chosen through their own route (the policy store only), never by a section's form
    assert [r["path"] for r in body["store_only"]] == ["profiles.members", "profiles.operators"]
    assert not set(paths) & {r["path"] for r in body["store_only"]}
    assert body["states"] == ["unbound", "pending", "active", "paused"] and body["modes"] == ["ambient", "direct"]
    assert "worklog_channel" not in body["placeholders"]
    assert not {"archive_minutes", "groupings"} & set(body)


def test_guild_body_carries_the_read_only_policy_and_says_where_to_act(web):
    _directory(web)
    _bind(web)
    web.backend.report = FakeReport(admitted=[GUILD], let_in=[GUILD])
    body = web.call("GET", f"/guilds/{BOT}/{GUILD}").body
    assert body["state"] == "pending" and body["name"] == "Example Server"
    assert body["policy"]["member_role"] == ROLE and body["policy"]["member_role_name"] == "Members"
    assert body["policy"]["admission"] == {"admitted": True, "pending": None}
    # Shown is what Hermes' configuration holds, not what the policy wants.
    web.backend.report = FakeReport(admitted=[GUILD])
    assert web.call("GET", f"/guilds/{BOT}/{GUILD}").body["policy"]["admission"] == {
        "admitted": False, "pending": "Hermes' configuration does not hold it yet; an operator's apply writes it"}
    web.backend.report = FakeReport(let_in=[GUILD], pending={GUILD: "paused"})
    assert web.call("GET", f"/guilds/{BOT}/{GUILD}").body["policy"]["admission"] == {"admitted": True,
                                                                                    "pending": None}
    assert "/policy" in body["policy"]["how"] and "hermes ctx-discord-policy" in body["policy"]["how"]
    assert set(body["readonly_paths"]) == {r["path"] for r in web.catalog.READONLY}
    settings = body["settings"]
    assert not {"progress", "worklog", "routing", "models"} & set(settings)
    assert "greetings" not in settings["identity"] and "skills" not in settings["lanes"]


def test_the_everyone_role_is_named(web):
    _directory(web)
    _bind(web)
    web.ops.set_member_role(web.store, BOT, GUILD, GUILD, by=OP)
    assert web.call("GET", f"/guilds/{BOT}/{GUILD}").body["policy"]["member_role_name"] == "@everyone"


@pytest.mark.parametrize("method,path", [
    ("POST", f"/guilds/{BOT}/{GUILD}/state"), ("POST", f"/guilds/{BOT}/{GUILD}/routing"),
    ("POST", f"/guilds/{BOT}/{GUILD}/routing/adopt"), ("GET", "/status"), ("GET", "/status/history"),
    ("GET", "/hermes/profiles"), ("GET", "/hermes/skills"), ("GET", "/hermes/models")])
def test_the_routes_of_removed_features_are_gone(web, method, path):
    _bind(web)
    before = web.store.read().guild(BOT, GUILD)
    response = web.call(method, path, {"expected_rev": before["rev"], "state": "active"} if method == "POST" else None)
    assert response.status == 404
    assert web.store.read().guild(BOT, GUILD) == before


def test_the_write_routes_are_exactly_these(web):
    # 4.1.0: the two profile routes (the policy store only, tests/unit/test_profile_choice_page.py)
    assert sorted(web.routes.WRITE_ROUTES) == [
        ("PATCH", "/guilds/([^/]+)/([^/]+)"), ("POST", "/guilds/([^/]+)/([^/]+)/guidance"),
        ("POST", "/guilds/([^/]+)/([^/]+)/guidance/restore"), ("POST", "/guilds/([^/]+)/([^/]+)/import"),
        ("POST", "/guilds/([^/]+)/([^/]+)/reset"), ("POST", "/preview"), ("PUT", "/bots/([^/]+)/general-profile"),
        ("PUT", "/guilds/([^/]+)/([^/]+)/profiles"), ("PUT", "/settings")]


def test_unknown_routes_wrong_methods_and_head(web):
    assert web.call("GET", "/nothing").status == 404
    assert web.call("DELETE", "/meta").status == 405
    assert web.call("HEAD", "/meta").status == 200


# ── writing plain settings ──────────────────────────────────────────────────────────────────────


def test_patch_writes_through_the_store_with_rev_and_audit(web):
    rev = _bind(web)
    response = web.call("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": rev, "section": "public_lanes",
                                                           "changes": {"lanes.channel_history.max_limit": 20}})
    assert response.status == 200, response.body
    snap = web.store.read()
    assert snap.guild(BOT, GUILD)["lanes"]["channel_history"]["max_limit"] == 20
    assert snap.guild(BOT, GUILD)["rev"] == rev + 1 and snap.guild(BOT, GUILD)["updated_by"] == "dashboard"
    assert snap.data["audit"][-1]["via"] == "dashboard" and snap.data["audit"][-1]["by"] == "dashboard"
    assert response.body["guild"]["rev"] == rev + 1


def test_patch_with_a_stale_revision_is_a_conflict(web):
    rev = _bind(web)
    body = {"expected_rev": rev, "section": "identity", "changes": {"identity.bot_name": "Lamp"}}
    assert web.call("PATCH", f"/guilds/{BOT}/{GUILD}", body).status == 200
    stale = web.call("PATCH", f"/guilds/{BOT}/{GUILD}", dict(body, changes={"identity.bot_name": "Other"}))
    assert stale.status == 409 and stale.body["current_rev"] == rev + 1
    assert stale.body["updated_by_label"] == "the Hermes settings page"
    assert web.store.read().guild(BOT, GUILD)["identity"]["bot_name"] == "Lamp"


@pytest.mark.parametrize("changes,section,field", [
    ({"lanes.channel_history.max_limit": 0}, "public_lanes", "lanes.channel_history.max_limit"),
    ({"managers.mode": "everyone"}, "managers", "managers.mode"),
    ({"identity.bot_name": "x" * 33}, "identity", "identity.bot_name"),
    ({"conversation.language": ""}, "identity", "conversation.language"),
])
def test_patch_validates_in_the_server(web, changes, section, field):
    rev = _bind(web)
    response = web.call("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": rev, "section": section, "changes": changes})
    assert response.status == 422 and response.body["error"]["field"] == field
    assert web.store.read().guild(BOT, GUILD)["rev"] == rev


def test_patch_refuses_paths_outside_the_named_section_and_unknown_sections(web):
    rev = _bind(web)
    url = f"/guilds/{BOT}/{GUILD}"
    wrong = web.call("PATCH", url, {"expected_rev": rev, "section": "identity", "changes": {"managers.mode": "role"}})
    assert wrong.status == 422 and wrong.body["error"]["field"] == "managers.mode"
    for section in ("progress", "worklog", "routing", "model", "channels", None):
        response = web.call("PATCH", url, {"expected_rev": rev, "section": section,
                                           "changes": {"identity.bot_name": "x"}})
        assert response.status == 422, section
    for gone in ("progress.grouping", "worklog.channel", "lanes.skills", "identity.reaction_emoji"):
        assert web.call("PATCH", url, {"expected_rev": rev, "section": "public_lanes",
                                       "changes": {gone: None}}).status == 422, gone
    assert web.call("PATCH", url, {"expected_rev": rev, "section": "identity", "changes": {"identity.bot_name": "x"},
                                   "root": "/elsewhere"}).status == 422            # no store named in the body
    assert web.call("PATCH", url, {"expected_rev": "1", "section": "identity",
                                   "changes": {"identity.bot_name": "x"}}).status == 422
    assert web.store.read().guild(BOT, GUILD)["rev"] == rev


def test_a_server_without_settings_cannot_be_created_by_the_page(web):
    _directory(web)
    _bind(web, GUILD2)
    response = web.call("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": 0, "section": "identity",
                                                           "changes": {"identity.bot_name": "x"}})
    assert response.status == 404 and response.body["error"]["code"] == "not_configured"
    assert web.store.read().guild(BOT, GUILD) is None


READONLY_VALUES = {
    "state": "active", "admission.member_role": ROLE2, "profiles.members": "community",
    "profiles.operators": "work", "profiles.set_by": "dashboard", "profiles.set_at": "2026-01-01T00:00:00Z",
    "conversation.ambient_channels": [CHANNEL2], "conversation.excluded_channels": [CHANNEL2],
    "identity.wake_names": ["lamp"], "rev": 99, "bound_by": "dashboard", "updated_by": "dashboard",
}


@pytest.mark.parametrize("path", sorted(READONLY_VALUES))
@pytest.mark.parametrize("section", ["identity", "managers"])
def test_the_page_cannot_set_a_field_that_reaches_hermes_configuration(web, path, section):
    """Protection: state, member role, profiles, channels and wake names are written by an operator's action
    only; a form names them in vain, under any section."""
    rev = _bind(web)
    before = web.store.read().guild(BOT, GUILD)
    response = web.call("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": rev, "section": section,
                                                           "changes": {path: READONLY_VALUES[path]}})
    assert response.status == 422 and response.body["error"]["code"] == "config_effective", response.body
    assert response.body["error"]["field"] == path and "/policy" in response.body["error"]["message"]
    reset = web.call("POST", f"/guilds/{BOT}/{GUILD}/reset", {"expected_rev": rev, "section": section, "paths": [path]})
    assert reset.status == 422 and reset.body["error"]["code"] == "config_effective"
    assert web.store.read().guild(BOT, GUILD) == before


def test_resetting_a_whole_section_touches_only_its_own_fields(web):
    rev = _bind(web)
    web.ops.update_fields(web.store, BOT, GUILD, {"identity.wake_names": ["lamp"], "identity.bot_name": "Lamp"},
                          by=OP)
    rev = web.store.read().guild(BOT, GUILD)["rev"]
    response = web.call("POST", f"/guilds/{BOT}/{GUILD}/reset", {"expected_rev": rev, "section": "identity"})
    assert response.status == 200, response.body
    guild = web.store.read().guild(BOT, GUILD)
    assert guild["identity"] == {"bot_name": "", "wake_names": ["lamp"]}             # wake names untouched
    assert guild["admission"]["member_role"] == ROLE and guild["state"] == "pending"


# The schema leaf paths and, for each, a valid value that differs from the base server below.
ALTERNATE = {
    "state": "paused", "identity.bot_name": "Other", "identity.wake_names": ["other"],
    "conversation.ambient_channels": [CHANNEL2], "conversation.excluded_channels": [CHANNEL2],
    "conversation.language": "English", "prompts.guild": "Other text", "prompts.guild_in_operator_lane": True,
    "prompts.history": [{"sha256": "a" * 64, "by": "x", "at": "2026-01-01T00:00:00Z", "text": "t"}],
    "prompts.template_overrides": {"direct": "Other template"}, "lanes.channel_history.enabled": False,
    "lanes.channel_history.max_limit": 5, "lanes.permalink_hydration": False,
    "operator_lane.channel_hydration": True, "managers.mode": "role", "managers.role_ids": [ROLE2],
    "audit_channel": CHANNEL2, "admission.member_role": ROLE2, "profiles.members": "community",
    "profiles.operators": "work", "profiles.set_by": "someone", "profiles.set_at": "2026-02-02T00:00:00Z",
}


# Store fields that reach Hermes' configuration and that the page nevertheless lets an operator choose, through
# their own route only: checked like /policy checks them (manage.require_member_profile), refused where an apply
# would refuse (manage.preview), written to the policy store only (Hermes' configuration follows at an operator's
# apply). A deliberate, named exception (User decision 2026-12-01: profile choice with autocomplete on the settings
# page as well); no form, reset or import writes them, which the tests above pin.
STORE_ONLY_EXCEPTIONS = {"profiles.members", "profiles.operators"}


def test_every_store_field_that_reaches_the_configuration_is_read_only_on_the_page(web, anchor):
    """Derived from the operator's own planning (``manage.plan_for``): every field whose change changes what an
    ``apply`` would write is read-only here or one of the named store-only exceptions, and every field the page's
    forms edit changes nothing there."""
    manage, capabilities = anchor.mod("manage"), anchor.mod("capabilities")
    caps = capabilities.Capabilities(mention_patterns=True, shared_session_channels=True)
    base = web.schema.guild_defaults()
    for path, value in {"state": "active", "admission.member_role": ROLE, "profiles.members": "members",
                        "conversation.ambient_channels": [CHANNEL], "identity.wake_names": ["lamp"]}.items():
        web.catalog.put(base, path, value)
    base, _ = web.schema.validate_guild(base)

    def plan(guild):
        # A bot without a general member profile gets no server routes at all (the catch-all needs one), so
        # every field would look ineffective: the plan is derived for a bot that has one.
        bot = {"guilds": {GUILD: guild}, "general_profile": "general"}
        snap = web.file.Snapshot("ok", {"schema": 2, "bots": {BOT: bot}, "audit": []})
        return manage.plan_for(snap, BOT, root=web.root, caps=caps).desired

    reference = plan(base)
    assert [s.guild_id for s in reference.servers] == [GUILD], "the reference plan must route the server"
    store_owned = {"rev", "bound_by", "bound_at", "updated_by", "updated_at"}
    leaves = [p for p in web.schema.field_paths() if p not in store_owned]
    assert sorted(leaves) == sorted(ALTERNATE), "a new schema field needs an alternate value here"
    effective = set()
    for path in leaves:
        changed = copy.deepcopy(base)
        web.catalog.put(changed, path, copy.deepcopy(ALTERNATE[path]))
        changed, _ = web.schema.validate_guild(changed)
        if plan(changed) != reference:
            effective.add(path)
    assert {r["path"] for r in web.catalog.STORE_ONLY} == STORE_ONLY_EXCEPTIONS
    assert effective == {r["path"] for r in web.catalog.READONLY} | STORE_ONLY_EXCEPTIONS
    assert not effective & web.catalog.WRITABLE
    assert effective <= web.catalog.READONLY_PATHS          # no form, reset or import writes any of them
    assert web.catalog.WRITABLE <= set(leaves) and web.catalog.READONLY_PATHS <= set(leaves)


# ── guidance ────────────────────────────────────────────────────────────────────────────────────


def test_guidance_is_saved_with_history_and_restored(web):
    rev = _bind(web)
    url = f"/guilds/{BOT}/{GUILD}/guidance"
    first = web.call("POST", url, {"expected_rev": rev, "text": "Be kind."})
    assert first.status == 200 and first.body["history"] is True
    second = web.call("POST", url, {"expected_rev": rev + 1, "text": "Be brief."})
    assert second.status == 200
    history = second.body["guild"]["guidance"]["history"]
    assert [h["chars"] for h in history] == [9, 8] and history[0]["label"] == "the Hermes settings page"
    old = web.store.read().guild(BOT, GUILD)["prompts"]["history"][0]["sha256"]
    restored = web.call("POST", f"{url}/restore", {"expected_rev": rev + 2, "sha256": old})
    assert restored.status == 200 and web.store.read().guild(BOT, GUILD)["prompts"]["guild"] == "Be kind."
    gone = web.call("POST", f"{url}/restore", {"expected_rev": rev + 3, "sha256": "f" * 64})
    assert gone.status == 404


def test_guidance_longer_than_the_operator_cap_is_refused_and_patch_never_writes_it(web):
    rev = _bind(web)
    web.backend.settings["guild_prompt_max_chars"] = 10
    response = web.call("POST", f"/guilds/{BOT}/{GUILD}/guidance", {"expected_rev": rev, "text": "x" * 11})
    assert response.status == 422
    patch = web.call("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": rev, "section": "guidance",
                                                        "changes": {"prompts.guild": "x"}})
    assert patch.status == 422 and patch.body["error"]["field"] == "prompts.guild"
    history = web.call("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": rev, "section": "guidance",
                                                          "changes": {"prompts.history": []}})
    assert history.status == 422 and web.store.read().guild(BOT, GUILD)["rev"] == rev


def test_resetting_the_guidance_saves_an_empty_version(web):
    rev = _bind(web)
    web.call("POST", f"/guilds/{BOT}/{GUILD}/guidance", {"expected_rev": rev, "text": "Be kind."})
    response = web.call("POST", f"/guilds/{BOT}/{GUILD}/reset", {"expected_rev": rev + 1, "section": "guidance",
                                                                "paths": ["prompts.guild"]})
    assert response.status == 200
    guild = web.store.read().guild(BOT, GUILD)
    assert guild["prompts"]["guild"] == "" and [h["text"] for h in guild["prompts"]["history"]] == ["Be kind.", ""]
    assert web.call("POST", f"/guilds/{BOT}/{GUILD}/reset", {"expected_rev": rev + 2, "section": "guidance",
                                                            "paths": ["prompts.guild", "prompts.history"]}).status == 422


def test_an_operation_without_a_revision_check_is_not_called(web, monkeypatch):
    calls = []

    def reset_fields(store, bot, guild, paths, *, by):
        calls.append(paths)

    monkeypatch.setattr(web.ops, "reset_fields", reset_fields)
    rev = _bind(web)
    response = web.call("POST", f"/guilds/{BOT}/{GUILD}/reset", {"expected_rev": rev, "section": "public_lanes"})
    assert response.status == 501 and calls == []


# ── export and import ───────────────────────────────────────────────────────────────────────────


def test_export_and_import_round_trip_with_rev(web):
    rev = _bind(web)
    exported = web.call("GET", f"/guilds/{BOT}/{GUILD}/export").body
    assert exported["schema"] == 2 and exported["bots"][BOT]["guilds"][GUILD]["admission"]["member_role"] == ROLE
    exported["bots"][BOT]["guilds"][GUILD]["identity"]["bot_name"] = "Imported"
    url = f"/guilds/{BOT}/{GUILD}/import"
    assert web.call("POST", url, {"expected_rev": rev + 5, "document": exported}).status == 409
    response = web.call("POST", url, {"expected_rev": rev, "document": exported})
    assert response.status == 200 and response.body["changed"] is True and response.body["ignored"] == []
    assert web.store.read().guild(BOT, GUILD)["identity"]["bot_name"] == "Imported"
    bad = web.call("POST", url, {"expected_rev": rev + 1, "document": {"managers": {"mode": "everyone"}}})
    assert bad.status == 422


def test_an_import_cannot_set_a_field_that_reaches_hermes_configuration(web):
    """Protection: a settings file is plain settings. Its state, member role, profiles, channels and wake names
    are not taken over (they would reach Hermes' configuration with the next operator action), and the answer
    names them."""
    rev = _bind(web)
    before = web.store.read().guild(BOT, GUILD)
    document = copy.deepcopy(before)
    document.update(state="active", admission={"member_role": ROLE2},
                    profiles={"members": "community", "operators": "work", "set_by": "x", "set_at": None})
    document["conversation"]["ambient_channels"] = [CHANNEL2]
    document["conversation"]["excluded_channels"] = [CHANNEL2]
    document["identity"]["wake_names"] = ["lamp"]
    document["identity"]["bot_name"] = "Imported"
    document["prompts"]["history"] = [{"sha256": "a" * 64, "by": "forged", "at": "2020-01-01T00:00:00Z",
                                       "text": "forged"}]
    response = web.call("POST", f"/guilds/{BOT}/{GUILD}/import", {"expected_rev": rev, "document": document})
    assert response.status == 200, response.body
    assert response.body["ignored"] == ["state", "admission.member_role", "profiles.members", "profiles.operators",
                                        "conversation.ambient_channels", "conversation.excluded_channels",
                                        "identity.wake_names"]
    after = web.store.read().guild(BOT, GUILD)
    assert after["identity"]["bot_name"] == "Imported"
    for row in web.anchor.mod("web.catalog").READONLY:
        assert web.catalog.get(after, row["path"]) == web.catalog.get(before, row["path"]), row["path"]
    assert after["profiles"] == before["profiles"] and after["prompts"]["history"] == before["prompts"]["history"]


def test_an_import_needs_a_server_an_operator_activated(web):
    _directory(web)
    _bind(web, GUILD2)
    payload = web.schema.guild_defaults()
    payload["state"] = "active"
    response = web.call("POST", f"/guilds/{BOT}/{GUILD}/import", {"expected_rev": 0, "document": payload})
    assert response.status == 404 and response.body["error"]["code"] == "not_configured"
    assert web.store.read().guild(BOT, GUILD) is None


def test_importing_the_current_settings_changes_nothing(web):
    rev = _bind(web)
    exported = web.call("GET", f"/guilds/{BOT}/{GUILD}/export").body
    audit_before = len(web.store.read().data["audit"])
    url = f"/guilds/{BOT}/{GUILD}/import"
    response = web.call("POST", url, {"expected_rev": rev, "document": exported})
    assert response.status == 200 and response.body["changed"] is False
    snap = web.store.read()
    assert snap.guild(BOT, GUILD)["rev"] == rev and len(snap.data["audit"]) == audit_before
    assert web.call("POST", url, {"expected_rev": rev + 5, "document": exported}).status == 409


def test_an_import_without_a_section_keeps_what_is_set_and_the_history(web):
    rev = _bind(web)
    web.call("POST", f"/guilds/{BOT}/{GUILD}/guidance", {"expected_rev": rev, "text": "Be kind."})
    before = web.store.read().guild(BOT, GUILD)
    response = web.call("POST", f"/guilds/{BOT}/{GUILD}/import",
                        {"expected_rev": rev + 1, "document": {"identity": {"bot_name": "Imported"}}})
    assert response.status == 200, response.body
    after = web.store.read().guild(BOT, GUILD)
    assert after["prompts"] == before["prompts"] and after["identity"]["bot_name"] == "Imported"
    assert web.call("POST", f"/guilds/{BOT}/{GUILD}/import", {"expected_rev": rev + 2, "document": {
        "bots": {BOT: {"guilds": {GUILD: {}, GUILD2: {}}}}}}).status == 422


def test_writes_on_a_damaged_store_are_read_only(web):
    _bind(web)
    (web.data / "policy.json").write_text("{not json", encoding="utf-8")
    web.anchor.mod("manage").record_bot(BOT, web.root)
    for method, path, body in (
            ("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": 1, "section": "identity",
                                                "changes": {"identity.bot_name": "x"}}),
            ("POST", f"/guilds/{BOT}/{GUILD}/guidance", {"expected_rev": 1, "text": "x"}),
            ("POST", f"/guilds/{BOT}/{GUILD}/import", {"expected_rev": 1, "document": {}})):
        assert web.call(method, path, body).status == 423, path


def test_a_busy_store_answers_unavailable(web, monkeypatch):
    rev = _bind(web)

    def locked(*args, **kwargs):
        raise web.file.StoreError("could not lock policy.json.lock")

    monkeypatch.setattr(web.ops, "update_fields", locked)
    response = web.call("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": rev, "section": "identity",
                                                           "changes": {"identity.bot_name": "x"}})
    assert response.status == 503 and "busy" in response.body["error"]["message"]


# ── preview ─────────────────────────────────────────────────────────────────────────────────────


def test_preview_assembles_the_unsaved_draft_and_writes_nothing(web):
    rev = _bind(web)
    path = web.data / "policy.json"
    before = path.stat().st_mtime_ns
    response = web.call("POST", "/preview", {"bot": BOT, "guild": GUILD, "lane": "public", "mode": "ambient",
                                             "draft": "Talk about {server_name}. {botname}"})
    assert response.status == 200, response.body
    body = response.body
    assert "> Talk about" in body["text"] and body["guidance"] == "included"
    assert [s["kind"] for s in body["sections"]] == ["frame", "capability", "conversation", "guidance"]
    assert body["capability_source"] == "runtime" and body["budget"] == 9500
    assert "{botname}" in body["unknown_placeholders"]
    assert path.stat().st_mtime_ns == before and web.store.read().guild(BOT, GUILD)["rev"] == rev


@pytest.mark.parametrize("lane", ["public", "operator"])
@pytest.mark.parametrize("history", [True, False])
def test_preview_shows_exactly_the_capability_section_a_turn_gets(web, anchor, lane, history):
    """One source: the page's capability section is ``dsp.turn.context.capability_text`` for the same server."""
    rev = _bind(web)
    web.ops.update_fields(web.store, BOT, GUILD, {"lanes.channel_history.enabled": history,
                                                  "lanes.channel_history.max_limit": 37}, by=OP,
                          expected_rev=rev)
    body = web.call("POST", "/preview", {"bot": BOT, "guild": GUILD, "lane": lane, "mode": "direct"}).body
    expected = anchor.mod("turn.context").capability_text(lane, web.store.read().guild(BOT, GUILD))
    assert [s["text"] for s in body["sections"] if s["kind"] == "capability"] == [expected.strip("\n")]
    assert expected in body["text"] and ("up to 37 recent messages" in expected) is (lane == "public" and history)


def test_preview_in_the_operator_lane_leaves_guidance_out_by_default(web):
    _bind(web)
    body = web.call("POST", "/preview", {"bot": BOT, "guild": GUILD, "lane": "operator", "mode": "direct",
                                         "draft": "Some guidance"}).body
    assert body["guidance"] == "excluded_operator_lane" and "Some guidance" not in body["text"]


@pytest.mark.parametrize("lane,mode", [("root", "direct"), ("public", "worklog"), ("public", "reaction_wakeup")])
def test_preview_refuses_unknown_lanes_and_modes(web, lane, mode):
    _bind(web)
    assert web.call("POST", "/preview", {"bot": BOT, "guild": GUILD, "lane": lane, "mode": mode}).status == 422


# ── global settings (the default profile's config.yaml) ─────────────────────────────────────────


def test_settings_round_trip_with_digest_and_the_apply_hint(web):
    got = web.call("GET", "/settings").body
    assert got["values"]["operators"] == [OP] and got["readable"] is True
    assert set(got["values"]) == {"operators", "frame_prompt", "operator_label", "guild_prompt_max_chars",
                                  "notify_operators", "member_search", "member_profile_keys",
                                  "withdraw_on_lost_second_line", "member_check_seconds", "member_check_megabytes"}
    assert {k["key"] for k in got["keys"]} == set(got["values"])
    response = web.call("PUT", "/settings", {"expected_digest": got["digest"],
                                             "values": {"operators": [OP, "900000000000000012"],
                                                        "operator_label": "the host"}})
    assert response.status == 200, response.body
    assert web.backend.writes == [{"operators": f"{OP}, 900000000000000012", "operator_label": "the host"}]
    assert response.body["values"]["operators"] == [OP, "900000000000000012"]
    assert response.body["apply_needed"] is True and web.backend.events == [["operator_label", "operators"]]
    again = web.call("PUT", "/settings", {"expected_digest": response.body["digest"],
                                          "values": {"operator_label": "the owner"}})
    assert again.status == 200 and again.body["apply_needed"] is False
    assert not (web.data / "policy.json").exists()      # never the policy store


def test_settings_conflict_and_validation(web):
    digest = web.call("GET", "/settings").body["digest"]
    web.backend.settings["operator_label"] = "changed elsewhere"
    stale = web.call("PUT", "/settings", {"expected_digest": digest, "values": {"operator_label": "x"}})
    assert stale.status == 409 and web.backend.writes == []
    digest = web.call("GET", "/settings").body["digest"]
    for values, field in (({"operators": ["not-an-id"]}, "operators"),
                          ({"guild_prompt_max_chars": 20001}, "guild_prompt_max_chars"),
                          ({"operator_label": "two\nlines"}, "operator_label"),
                          ({"notify_operators": "yes"}, "notify_operators"),
                          ({"locked_profiles": "x"}, "locked_profiles"),
                          ({"bot_messages": "member"}, "bot_messages")):
        response = web.call("PUT", "/settings", {"expected_digest": digest, "values": values})
        assert response.status == 422 and response.body["error"]["field"] == field, values
    assert web.backend.writes == []


def test_settings_are_not_written_over_an_unreadable_or_managed_configuration(web):
    web.backend.unreadable = True
    got = web.call("GET", "/settings").body
    assert got["readable"] is False and got["values"]["operators"] == []
    response = web.call("PUT", "/settings", {"expected_digest": got["digest"], "values": {"operator_label": "x"}})
    assert response.status == 423 and web.backend.writes == []
    web.backend.unreadable, web.backend.managed = False, True
    digest = web.call("GET", "/settings").body["digest"]
    assert web.call("PUT", "/settings", {"expected_digest": digest, "values": {"operator_label": "x"}}).status == 423


# ── audit and answers ───────────────────────────────────────────────────────────────────────────


def test_audit_is_filtered_and_names_the_origin(web):
    rev = _bind(web)
    web.call("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": rev, "section": "identity",
                                                "changes": {"identity.bot_name": "Lamp"}})
    _bind(web, GUILD2)
    entries = web.call("GET", "/audit", query={"bot": BOT, "guild": GUILD}).body["entries"]
    assert {e["guild"] for e in entries} == {GUILD}
    assert entries[0]["field"] == "identity.bot_name" and entries[0]["via"] == "dashboard"
    assert entries[0]["label"] == "the Hermes settings page"
    assert entries[-1]["label"] == f"Discord user {OP}"


def test_no_answer_carries_a_secret_or_a_host_path(web, monkeypatch):
    monkeypatch.setenv("DISCORD_BOT_TOKEN", "secret-token-value-123")
    _bind(web)
    web.backend.reconcile_error = RuntimeError(f"cannot read {web.root}/profiles/members/config.yaml")
    for method, path in (("GET", "/meta"), ("GET", "/overview"), ("GET", "/settings"), ("GET", "/schema"),
                         ("GET", f"/guilds/{BOT}/{GUILD}")):
        text = json.dumps(web.call(method, path).body)
        assert "secret-token-value-123" not in text and str(web.root) not in text, path


def test_settings_people_wrote_are_never_redacted(web):
    rev = _bind(web)
    text = "Point people to /policy/help/faq and https://example.org/a/b."
    web.call("POST", f"/guilds/{BOT}/{GUILD}/guidance", {"expected_rev": rev, "text": text})
    assert web.call("GET", f"/guilds/{BOT}/{GUILD}").body["settings"]["prompts"]["guild"] == text


def test_catalogue_limits_agree_with_the_schema(web):
    """The browser's provisional checks use the catalogue; the server validates with the schema. They agree."""
    catalog, schema = web.catalog, web.schema
    checked = 0
    for path, entry in catalog.FIELDS.items():
        def guild(value):
            out = schema.guild_defaults()
            catalog.put(out, path, value)
            return out

        if entry["kind"] == "role_list":
            schema.validate_guild(guild([str(900000000000000200 + i) for i in range(entry["max_items"])]))
            with pytest.raises(schema.SchemaError):
                schema.validate_guild(guild([str(900000000000000200 + i) for i in range(entry["max_items"] + 1)]))
            checked += 1
        if entry["kind"] == "text":
            schema.validate_guild(guild("x" * entry["max_length"]))
            with pytest.raises(schema.SchemaError):
                schema.validate_guild(guild("x" * (entry["max_length"] + 1)))
            checked += 1
        if entry["kind"] == "int":
            schema.validate_guild(guild(entry["max"]))
            with pytest.raises(schema.SchemaError):
                schema.validate_guild(guild(entry["max"] + 1))
            checked += 1
        if entry["kind"] == "choice":
            for choice in entry["choices"]:
                schema.validate_guild(guild(choice["value"]))
            checked += 1
    assert checked == 5


def test_every_page_field_has_a_catalogue_entry_and_exists_in_the_schema(web):
    leaves = set(web.schema.field_paths())
    for section in web.catalog.SECTIONS:
        for path in section.fields:
            assert path in leaves, path
            assert path in web.catalog.FIELDS or path in web.catalog.HIDDEN, path


def test_the_limits_of_the_check_are_saved_and_read_as_the_check_reads_them(web):
    """The review bot: a limit above the longest guidance text came back as that, and one below 1 as 0."""
    got = web.call("GET", "/settings").body
    assert got["values"]["member_check_seconds"] == 120 and got["values"]["member_check_megabytes"] == 512
    saved = web.call("PUT", "/settings", {"expected_digest": got["digest"], "values": {"member_check_megabytes": 32768}})
    assert saved.status == 200 and saved.body["values"]["member_check_megabytes"] == 32768, saved.body
    assert web.backend.writes[-1] == {"member_check_megabytes": 32768}
    for refused in (0, -5, True, "300", 1.5):
        assert web.call("PUT", "/settings", {"expected_digest": saved.body["digest"],
                                             "values": {"member_check_seconds": refused}}).status == 422, refused
    web.backend.settings["member_check_seconds"] = 0
    assert web.call("GET", "/settings").body["values"]["member_check_seconds"] == 120
