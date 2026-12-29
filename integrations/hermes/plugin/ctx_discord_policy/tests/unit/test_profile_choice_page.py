"""The settings page chooses member and operators' profiles (4.1.0 design §6): the policy store only, by the same
rule as ``/policy`` and the CLI, refused where an operator's apply would refuse, over the revision the page read.
Hermes is stood in by ``tests/fakes/managed_world.py``; the page's guard is the same for every write
(``tests/unit/test_dashboard_routes.py``, ``tests/contract/test_dashboard_api.py``)."""

from __future__ import annotations

import pytest
from fakes.managed_world import World, member_profile_config

from dsp import config, hermes_api, manage
from dsp.managed import effective
from dsp.policy import hooks
from dsp.web import routes

OP, GUILD, ROLE, BOT = "100000000000000001", "200000000000000001", "300000000000000001", "400000000000000001"


@pytest.fixture
def world(tmp_path, monkeypatch):
    w = World(root=tmp_path / "root")
    w.root.mkdir()
    w.write("default", {"plugins": {"entries": {"ctx_discord_policy": {"settings": {"operators": [OP]}}}}})
    w.make_profile("members", member_profile_config())
    w.make_profile("members2", member_profile_config())
    w.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    w.make_profile("wide", member_profile_config(memory={"provider": "honcho"}))
    w.served = ("default", "members", "members2", "fresh", "wide")
    w.install(monkeypatch, hermes_api)
    monkeypatch.setattr(config, "_reader", None)
    monkeypatch.setattr(effective, "problems", lambda desired, admitted, root: [])
    hooks.checker.forget()
    manage.record_bot(BOT, w.root)
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=w.root)
    w.restart()
    manage.finish(BOT, GUILD, by=OP, root=w.root)
    return w


def call(world, method, path, body=None):
    return routes.handle(routes.WebRequest(method=method, path=path, body=body, root=world.root,
                                           backend=routes.HermesBackend()))


def rev(world):
    return manage.store(world.root).read().guild(BOT, GUILD)["rev"]


def test_the_page_offers_the_profiles_that_can_be_chosen_and_says_why_the_others_cannot(world):
    body = call(world, "GET", "/profiles").body
    assert body["eligible"] == [{"name": "fresh", "ready": False}, {"name": "members", "ready": True},
                                {"name": "members2", "ready": True}]
    (other,) = body["others"]
    assert other["name"] == "wide" and other["first"].startswith("memory.provider is 'honcho'") and other["count"] == 1
    assert body["profiles"] == ["default", "fresh", "members", "members2", "wide"]


def test_a_choice_on_the_page_is_recorded_in_the_store_only_and_named_as_needing_an_apply(world):
    before = world.text("default")
    response = call(world, "PUT", f"/guilds/{BOT}/{GUILD}/profiles", {"expected_rev": rev(world), "members": "fresh"})
    assert response.status == 200, response.body
    assert response.body["apply_needed"] is True
    assert response.body["guild"]["settings"]["profiles"]["members"] == "fresh"
    assert world.text("default") == before and "platform_toolsets" not in world.read("fresh")   # nothing in Hermes
    entry = manage.store(world.root).read().data["audit"][-1]
    assert entry["field"] == "profiles.members" and entry["by"] == "dashboard" and entry["via"] == "dashboard"
    assert call(world, "GET", f"/guilds/{BOT}/{GUILD}").body["policy"]["profiles"]["members"] == "fresh"


@pytest.mark.parametrize("body, field, words", [
    ({"members": "wide"}, "profiles.members", ["cannot be a member profile", "memory.provider",
                                               "Profiles that can be chosen: fresh, members, members2"]),
    ({"members": "nope"}, "profiles.members", ["does not exist"]),
    ({"members": "default"}, "profiles.members", ["cannot be a member profile"]),
    ({"operators": "members"}, "profiles.members", ["chosen both for members and for operators"]),
    ({"operators": "nope"}, "profiles.operators", ["there is no profile 'nope'"]),
    ({"members": 5}, "members", ["profile name or null"]),
])
def test_the_page_refuses_what_an_operator_action_would_refuse_and_writes_nothing(world, body, field, words):
    before, config_before = manage.store(world.root).read().data, world.text("default")
    response = call(world, "PUT", f"/guilds/{BOT}/{GUILD}/profiles", {"expected_rev": rev(world), **body})
    assert response.status == 422, response.body
    message = response.body["error"]["message"]
    assert all(w in message for w in words), message
    assert response.body["error"]["field"] in (field, "profiles.operators")
    assert manage.store(world.root).read().data == before and world.text("default") == config_before


def test_a_stale_page_is_refused_and_a_package_managed_hermes_too(world):
    stale = rev(world)
    manage.choose_profiles(BOT, GUILD, by=OP, members="members2", root=world.root, via="discord")
    response = call(world, "PUT", f"/guilds/{BOT}/{GUILD}/profiles", {"expected_rev": stale, "members": "fresh"})
    assert response.status == 409 and manage.store(world.root).read().guild(BOT, GUILD)["profiles"]["members"] == \
        "members2"
    world.managed = "a package manager"
    response = call(world, "PUT", f"/guilds/{BOT}/{GUILD}/profiles", {"expected_rev": rev(world), "members": "fresh"})
    assert response.status == 422 and "managed by a package manager" in response.body["error"]["message"]


def test_the_page_sets_the_general_member_profile_over_the_value_it_read(world):
    before = world.text("default")
    stale = call(world, "PUT", f"/bots/{BOT}/general-profile", {"expected": "fresh", "profile": "members2"})
    assert stale.status == 409 and stale.body["current"] == "members"
    wide = call(world, "PUT", f"/bots/{BOT}/general-profile", {"expected": "members", "profile": "wide"})
    assert wide.status == 422 and "memory.provider" in wide.body["error"]["message"]
    done = call(world, "PUT", f"/bots/{BOT}/general-profile", {"expected": "members", "profile": "members2"})
    assert done.status == 200 and done.body == {"general_profile": "members2", "apply_needed": True}
    assert manage.store(world.root).read().data["bots"][BOT]["general_profile"] == "members2"
    assert world.text("default") == before
    assert call(world, "GET", "/overview").body["bots"][0]["general_profile"] == "members2"


def test_a_form_a_reset_or_an_import_still_cannot_set_a_profile(world):
    for path in ("profiles.members", "profiles.operators"):
        response = call(world, "PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": rev(world), "section": "identity",
                                                                   "changes": {path: "members2"}})
        assert response.status == 422 and response.body["error"]["code"] == "config_effective"
        assert "profile chooser" in response.body["error"]["message"]
    assert manage.store(world.root).read().guild(BOT, GUILD)["profiles"]["members"] == "members"
