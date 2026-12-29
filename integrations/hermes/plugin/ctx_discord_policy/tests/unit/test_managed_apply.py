"""The configuration manager: order, ownership, idempotence, the way back (no Hermes needed).

The decisive cases run again against Hermes' real config reader/writer and loader in
``tests/contract/test_without_plugin.py``.
"""

from __future__ import annotations

import pytest
import yaml
from fakes.managed_world import World, member_profile_config

from dsp import hermes_api
from dsp.capabilities import Capabilities
from dsp.managed import apply as apply_mod
from dsp.managed import ledger as ledger_mod
from dsp.managed.apply import Refused, apply, release_profiles
from dsp.managed.desired import Desired, Server, routes
from dsp.managed.liveness import gateway_start, retired_targets, routed_profiles

OP = "100000000000000001"
OP2 = "100000000000000002"
GUILD = "200000000000000001"
GUILD2 = "200000000000000002"
ROLE = "300000000000000001"
CHAN = "400000000000000001"
QUIET = "400000000000000002"


@pytest.fixture
def world(tmp_path, monkeypatch):
    w = World(root=tmp_path / "root")
    w.root.mkdir()
    w.write("default", {"model": {"default": "m"}, "discord": {"allowed_roles": ["999"], "typing_indicator": True},
                        "profile_routes": [{"name": "theirs", "platform": "telegram", "chat_id": "5",
                                            "profile": "tg"}]})
    w.make_profile("members", member_profile_config())
    w.make_profile("tg", {"model": {"default": "m"}})
    w.install(monkeypatch, hermes_api)
    return w


def desired(*servers: Server, operators=(OP,), general="members", caps=None) -> Desired:
    return Desired(operators=tuple(operators), general_profile=general, servers=tuple(servers),
                   caps=caps or Capabilities())


def server(state="active", **kw) -> Server:
    base = dict(guild_id=GUILD, state=state, member_profile="members", member_roles=(ROLE,),
                conversation_channels=(CHAN,), excluded_channels=(QUIET,))
    base.update(kw)
    return Server(**base)


def run(world, d, **kw):
    return apply(d, root=world.root, now=world.now, **kw)


def test_first_apply_writes_routes_and_lists_but_admits_nobody(world):
    report = run(world, desired(server()))
    cfg = world.read("default")
    names = [r["name"] for r in cfg["profile_routes"]]
    assert names[0] == "theirs"                                   # foreign route first, untouched
    assert names[1:] == [r["name"] for r in routes(desired(server()))]
    assert cfg["multiplex_profiles"] is True
    assert cfg["discord"]["group_allow_admin_from"] == [OP]
    assert cfg["discord"]["allow_admin_from"] == [OP]
    assert cfg["discord"]["history_backfill"] is False
    assert cfg["approvals"]["approvers"] == []
    assert cfg["discord"]["ignored_channels"] == [QUIET]
    assert cfg["discord"]["allowed_roles"] == ["999"]             # no member role before the restart
    assert "free_response_channels" not in cfg["discord"]
    assert report.admitted == [] and GUILD in report.pending
    assert "restart" in report.pending[GUILD]
    assert report.restart_needed


def test_members_are_admitted_only_after_a_restart(world):
    run(world, desired(server()))
    world.tick()
    again = run(world, desired(server()))                         # same gateway: still pending
    assert again.admitted == [] and ROLE not in world.read("default")["discord"]["allowed_roles"]
    world.restart()
    report = run(world, desired(server()))
    cfg = world.read("default")
    assert report.admitted == [GUILD]
    assert cfg["discord"]["allowed_roles"] == ["999", ROLE]
    assert cfg["discord"]["free_response_channels"] == [CHAN]


def test_letting_members_in_writes_the_servers_members_route_and_asks_for_no_restart(world):
    """A server on the general member profile is let in through the catch-all route; the same write adds its own
    members' route to that profile, the trace of its member role (``desired.routes``). It routes as the catch-all
    route does, so it asks for no restart; taking the members out takes it out again, also without one."""
    name = f"ctx_discord_policy:server:{GUILD}:members"
    run(world, desired(server()))
    assert name not in {r["name"] for r in world.read("default")["profile_routes"]}
    world.restart()
    report = run(world, desired(server()))
    assert report.admitted == [GUILD] and not report.restart_needed, report.changes
    assert {r["name"]: r["profile"] for r in world.read("default")["profile_routes"]}.get(name) == "members"
    paused = run(world, desired(server(state="paused")))
    assert name not in {r["name"] for r in world.read("default")["profile_routes"]} and not paused.restart_needed


def test_no_gateway_running_is_not_in_force(world):
    run(world, desired(server()))
    world.pid = None
    world.tick(100)
    assert run(world, desired(server())).admitted == []


def test_apply_is_idempotent(world):
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    before = world.text("default")
    report = run(world, desired(server()))
    assert report.changes == [] and world.text("default") == before


def test_pending_server_gets_routes_and_no_admission(world):
    report = run(world, desired(server(state="pending")))
    cfg = world.read("default")
    assert any(r.get("name") == "ctx_discord_policy:catch-all" for r in cfg["profile_routes"])
    assert cfg["discord"]["allowed_roles"] == ["999"]
    assert report.pending[GUILD].startswith("waiting")


def test_pause_removes_admission_and_keeps_routes(world):
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    run(world, desired(server(state="paused")))
    cfg = world.read("default")
    assert cfg["discord"]["allowed_roles"] == ["999"]
    assert "free_response_channels" not in cfg["discord"]
    assert any(r.get("name") == "ctx_discord_policy:catch-all" for r in cfg["profile_routes"])
    run(world, desired(server()))                                 # resume: the route is still in force
    assert ROLE in world.read("default")["discord"]["allowed_roles"]


def test_deactivating_the_last_server_gives_back_exactly_what_was_there(world):
    original = world.read("default")
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    run(world, desired())                                         # no server left
    assert world.read("default") == original


def test_a_foreign_entry_the_plugin_also_wants_is_never_removed(world):
    cfg = world.read("default")
    cfg["discord"]["allowed_roles"] = ["999", ROLE]               # the operator had it before
    world.write("default", cfg)
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    run(world, desired())
    assert world.read("default")["discord"]["allowed_roles"] == ["999", ROLE]


def test_text_lists_keep_their_form(world):
    cfg = world.read("default")
    cfg["discord"]["allowed_roles"] = "999, 998"
    world.write("default", cfg)
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    assert world.read("default")["discord"]["allowed_roles"] == f"999,998,{ROLE}"
    run(world, desired())
    assert world.read("default")["discord"]["allowed_roles"] == "999,998"


def test_a_key_in_platforms_extra_is_managed_there(world):
    cfg = world.read("default")
    del cfg["discord"]
    cfg["platforms"] = {"discord": {"enabled": True, "extra": {"allowed_roles": ["777"]}}}
    world.write("default", cfg)
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    cfg = world.read("default")
    assert cfg["platforms"]["discord"]["extra"]["allowed_roles"] == ["777", ROLE]
    assert cfg["platforms"]["discord"]["extra"]["group_allow_admin_from"] == [OP]   # nested block: its extra
    assert "discord" not in cfg


def test_a_key_set_in_two_places_is_refused(world):
    cfg = world.read("default")
    cfg["platforms"] = {"discord": {"extra": {"allowed_roles": ["777"]}}}   # and discord.allowed_roles
    world.write("default", cfg)
    before = world.text("default")
    with pytest.raises(Refused, match="2 places"):
        run(world, desired(server()))
    assert world.text("default") == before


def test_routes_under_gateway_stay_there(world):
    cfg = world.read("default")
    cfg["gateway"] = {"profile_routes": cfg.pop("profile_routes"), "multiplex_profiles": False}
    world.write("default", cfg)
    run(world, desired(server()))
    cfg = world.read("default")
    assert "profile_routes" not in cfg and len(cfg["gateway"]["profile_routes"]) > 1
    assert cfg["gateway"]["multiplex_profiles"] is True
    run(world, desired())
    assert world.read("default")["gateway"]["multiplex_profiles"] is False


def test_a_member_profile_is_prepared_before_any_route_points_there(world):
    world.make_profile("fresh", {"model": {"default": "m"}, "platform_toolsets": {"discord": ["hermes-discord"]}},
                       plugin=True)
    run(world, desired(server(member_profile="fresh")))
    fresh = world.read("fresh")
    assert fresh["platform_toolsets"]["discord"] == ["ctx_discord_policy", "no_mcp"]
    assert fresh["gateway"] == {"strict": True, "trust_recent_files": False}
    assert world.writes.index("fresh") < world.writes.index("default")


HAS_IT = {"session_search": {"allow_cross_profile": True}}            # a Hermes with that setting
SEARCH = "session_search.allow_cross_profile"


@pytest.mark.parametrize("number", [int, float])
def test_an_apply_writes_a_switch_where_the_file_holds_a_number(world, monkeypatch, number):
    """``0 == False`` in Python: the check names a number at a switch the plugin sets, and the apply took it for the switch and left
    it, in every file it writes. Red on 4.2.25."""
    from dsp.managed import allowed

    monkeypatch.setattr(hermes_api, "default_config", lambda: HAS_IT)
    switches = {allowed.split(key): value for key, value in allowed.required_values("", HAS_IT).items() if isinstance(value, bool)}
    assert len(switches) == 7 and allowed.split(SEARCH) in switches
    config = world.read("members")
    for (section, key), value in switches.items():
        config.setdefault(section, {})[key] = number(value)
    world.write("members", config)
    world.write("default", {**world.read("default"), "multiplex_profiles": number(True), "discord": {"history_backfill": number(False)}})
    assert set(switches) <= {f.keys for f in allowed.findings(world.read("members"))}
    run(world, desired(server()))
    written = world.read("members")
    assert all(written[section][key] is value for (section, key), value in switches.items()), written
    default = world.read("default")
    assert default["multiplex_profiles"] is True and default["discord"]["history_backfill"] is False
    assert run(world, desired(server())).changes == []
    run(world, desired())                                                  # the way back: what stood there before
    world.restart()
    release_profiles(root=world.root, now=world.now)
    back = world.read("members")
    assert all(repr(back[section][key]) == repr(number(value)) for (section, key), value in switches.items()), back


def test_a_number_that_somebody_put_in_the_place_of_the_plugins_switch_is_theirs(world):
    """What the plugin gives back is what it wrote itself, and a number is not."""
    run(world, desired(server()))
    run(world, desired())
    world.restart()
    config = world.read("members")
    config["gateway"]["strict"] = 1
    world.write("members", config)
    report = release_profiles(root=world.root, now=world.now)
    assert repr(world.read("members")["gateway"]["strict"]) == "1"
    assert [c.key for c in report.changes if c.kind == "drift"] == ["gateway.strict"], report.changes


def _number_at_the_catch_all(world) -> dict:
    config = world.read("default")
    route = next(r for r in config["profile_routes"] if r["name"] == "ctx_discord_policy:catch-all")
    assert route["history_backfill"] is False
    route["history_backfill"] = 0
    world.write("default", config)
    return route


def _catch_all(world) -> dict:
    return next(r for r in world.read("default")["profile_routes"] if r["name"] == "ctx_discord_policy:catch-all")


@pytest.mark.parametrize("admitted", [False, True])
def test_a_number_at_the_switch_of_a_route_is_another_route(world, admitted):
    """For a Hermes whose routes have a switch (``history_backfill``): it is written again, counts as written now, and lets nobody
    in who was not before the next restart."""
    d = desired(server(), caps=Capabilities(route_history_backfill=True))
    run(world, d)
    world.restart()
    if admitted:
        assert run(world, d).admitted == [GUILD]
    route = _number_at_the_catch_all(world)
    before = ledger_mod.load(hermes_api.plugin_data_dir(world.root))["routes"][route["name"]]["written_at"]
    world.clock += 60
    report = run(world, d)
    assert _catch_all(world)["history_backfill"] is False
    assert [c.line() for c in report.changes if c.kind == "routes"] == [f"default: profile_routes: change {route['name']}"]
    assert report.restart_needed and report.admitted == ([GUILD] if admitted else [])
    assert admitted or "is new or changed and takes effect at the next gateway start" in report.pending[GUILD]
    assert ledger_mod.load(hermes_api.plugin_data_dir(world.root))["routes"][route["name"]]["written_at"] > before


@pytest.mark.parametrize("by_hand", ["a number", "another profile", "gone"])
def test_a_profile_still_counts_as_routed_after_its_route_was_written_again(world, by_hand):
    """Somebody changed the plugin's route in the file, and an apply writes it again. The gateway that runs still has it, so its
    target counts until the restart, also once members are to go to another profile. Red on 4.2.25."""
    d = desired(server(), caps=Capabilities(route_history_backfill=True))
    run(world, d)
    world.restart()
    assert run(world, d).admitted == [GUILD]

    def counted() -> set[str]:
        return routed_profiles(ledger_mod.load(hermes_api.plugin_data_dir(world.root)), gateway_start(world.root))
    assert counted() == {"members"}
    if by_hand == "a number":
        _number_at_the_catch_all(world)
    else:
        config = world.read("default")
        for route in [r for r in config["profile_routes"] if r["name"].startswith("ctx_discord_policy:") and not r.get("user_id")]:
            if by_hand == "gone":
                config["profile_routes"].remove(route)
            else:
                route["profile"] = "tg"
        world.write("default", config)
    world.clock += 60
    run(world, d)
    assert _catch_all(world)["history_backfill"] is False and counted() == {"members"}
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    world.clock += 60
    run(world, desired(server(member_profile="fresh"), general="fresh", caps=Capabilities(route_history_backfill=True)))
    assert "members" in counted()
    world.restart()
    run(world, desired(server(member_profile="fresh"), general="fresh", caps=Capabilities(route_history_backfill=True)))
    assert counted() == {"fresh"}


def test_a_route_written_again_is_a_former_one_only_where_it_was_written_before():
    route = {"name": "ctx_discord_policy:catch-all", "platform": "discord", "profile": "members"}
    own = {"name": "ctx_discord_policy:operator:1", "platform": "discord", "user_id": "1", "profile": "default"}
    former = [{"profile": "members", "route": route["name"], "until": None}]
    for written_at, anew, expected in ((5.0, [route["name"], own["name"]], former), (5.0, [], []), (None, [route["name"]], [])):
        led = {"routes": {r["name"]: {"entry": dict(r), "written_at": written_at} for r in (route, own)}}
        assert retired_targets(led, [route, own], None, anew) == expected, (written_at, anew)


def test_a_number_at_the_switch_of_a_route_into_a_profile_that_is_not_right_is_not_written_again(world):
    d = desired(server(), caps=Capabilities(route_history_backfill=True))
    run(world, d)
    route = _number_at_the_catch_all(world)
    right = world.read("members")
    world.write("members", {**right, "agent": {"disabled_toolsets": "a text"}})             # cannot be prepared
    report = run(world, d)
    assert any(p.startswith(f"route {route['name']} into profile 'members' is not written") for p in report.problems), report.problems
    assert _catch_all(world) == route and _catch_all(world)["history_backfill"] is not False
    world.write("members", {**right, "hooks": {"x": [{"command": "y"}]}})                    # does not pass the check
    with pytest.raises(Refused, match=f"route {route['name']} would send members to profile 'members'"):
        run(world, d)


def test_a_file_that_holds_a_number_does_not_hold_what_was_written():
    from dsp.managed.desired import FileWish
    from dsp.managed.reconcile import verify

    route = {"name": "ctx_discord_policy:catch-all", "platform": "discord", "profile": "members", "history_backfill": False}
    wish = FileWish("default", scalars={"multiplex_profiles": True}, routes=[route])
    assert verify({"multiplex_profiles": True, "profile_routes": [dict(route)]}, wish) == []
    assert verify({"multiplex_profiles": 1, "profile_routes": [dict(route)]}, wish) == ["multiplex_profiles is 1, not True"]
    assert verify({"multiplex_profiles": True, "profile_routes": [{**route, "history_backfill": 0}]}, wish) \
        == ["profile_routes do not hold the plugin's routes"]


def test_a_switch_is_no_number_at_any_depth():
    from dsp.managed.docpath import same_value
    from dsp.plain import same

    for one, other, alike in ((0, False, False), (1.0, True, False), (0, 0.0, True), ("", False, False), (None, False, False),
                              ("0", 0, False), ([0], [False], False), ({"a": [1]}, {"a": [True]}, False), ([], {}, False),
                              ({"a": [1]}, {"a": [1]}, True), ({"a": 1}, {"a": 1, "b": None}, False), ([1], [1, 2], False),
                              (False, False, True), ((1, 2), [1, 2], True)):
        assert same(one, other) is alike and same(other, one) is alike and same_value(one, other) is alike, (one, other)


def test_the_settings_page_stores_a_switch_where_the_file_holds_a_number(world):
    config = world.read("default")
    config["plugins"] = {"entries": {"ctx_discord_policy": {"settings": {"notify_operators": 0}}}}
    world.write("default", config)
    assert hermes_api.set_plugin_settings(world.root, {"notify_operators": False}) == ["notify_operators"]
    assert world.read("default")["plugins"]["entries"]["ctx_discord_policy"]["settings"]["notify_operators"] is False
    assert hermes_api.set_plugin_settings(world.root, {"notify_operators": False}) == []


@pytest.mark.parametrize("before", ["no line", True, False])
def test_the_line_stays_when_an_older_hermes_runs_again(world, monkeypatch, before):
    """The setting is one not every Hermes has. The apply took its line back on a Hermes without it, or put back the operator's
    ``true`` that stood there before, which the check refuses on every Hermes; and a later Hermes with the setting found the
    profile without the line. Red on 4.2.25. Given back it is where the profile is no member profile any more."""
    if before != "no line":
        world.write("members", {**world.read("members"), "session_search": {"allow_cross_profile": before}})
    monkeypatch.setattr(hermes_api, "default_config", lambda: HAS_IT)
    run(world, desired(server()))
    assert world.read("members")["session_search"] == {"allow_cross_profile": False}
    monkeypatch.setattr(hermes_api, "default_config", dict)
    for again in (False, True):
        changes = [c.line() for c in run(world, desired(server())).changes]                      # (its record of the operator's
        assert changes == ([] if before is not False or again else [f"members: {SEARCH} back to False"])        # line goes)
        assert world.read("members")["session_search"] == {"allow_cross_profile": False}
    world.write("members", {**world.read("members"), "session_search": {"allow_cross_profile": True}})
    run(world, desired(server()))                                          # the plugin's line it keeps right there too, the
    assert world.read("members")["session_search"] == {"allow_cross_profile": before is False}               # operator's not
    world.write("members", {**world.read("members"), "session_search": {"allow_cross_profile": False}})
    run(world, desired())
    world.restart()
    release_profiles(root=world.root, now=world.now)
    assert world.read("members").get("session_search") == (None if before == "no line" else {"allow_cross_profile": before})


def test_on_a_hermes_without_the_setting_an_apply_writes_no_line_of_its_own(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "default_config", dict)
    for section in (None, {"allow_cross_profile": True}, {"allow_cross_profile": 0}):
        config = world.read("members")
        config.pop("session_search", None)
        world.write("members", config if section is None else {**config, "session_search": section})
        run(world, desired(server()))
        assert repr(world.read("members").get("session_search")) == repr(section)


def test_a_profile_with_another_plugin_gets_no_route(world):
    world.make_profile("busy", {"plugins": {"enabled": ["ctx_discord_policy", "other_plugin"]}})
    with pytest.raises(Refused) as refused:
        run(world, desired(server(member_profile="busy")))
    assert "other_plugin" in str(refused.value)
    assert len(world.read("default")["profile_routes"]) == 1      # no route written
    # from 4.2.5 on the member profile is written before anything is decided (#730): only narrowed, the other plugin
    # stays enabled, and the check of the written profile refuses the route
    assert world.read("busy")["plugins"]["enabled"] == ["ctx_discord_policy", "other_plugin"]
    assert world.read("busy")["gateway"]["strict"] is True


def test_the_default_profile_is_never_a_member_profile(world):
    with pytest.raises(Refused, match="default"):
        run(world, desired(server(member_profile="default")))


def test_a_profile_cannot_serve_members_and_operators(world):
    with pytest.raises(Refused, match="both"):
        run(world, desired(server(owner_profile="members")))


def test_a_profile_that_drifts_is_narrowed_again_by_the_next_apply(world):
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    cfg = world.read("members")
    cfg["platform_toolsets"]["discord"].append("terminal")
    world.write("members", cfg)
    report = run(world, desired(server()))
    assert world.read("members")["platform_toolsets"]["discord"] == ["ctx_discord_policy", "no_mcp"]
    assert any(c.profile == "members" and c.key == "platform_toolsets.discord" for c in report.changes)


def test_a_profile_that_drifts_beyond_repair_loses_its_members(world):
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    cfg = world.read("members")
    cfg["plugins"]["enabled"].append("other_plugin")
    world.write("members", cfg)
    report = run(world, desired(server()))
    assert report.admitted == [] and "other_plugin" in report.pending[GUILD]
    assert ROLE not in world.read("default")["discord"]["allowed_roles"]


def test_env_roles_keep_members_out(world):
    world.env["DISCORD_ALLOWED_ROLES"] = "1"
    run(world, desired(server()))
    world.restart()
    report = run(world, desired(server()))
    assert report.admitted == [] and "DISCORD_ALLOWED_ROLES" in report.pending[GUILD]


def test_env_backfill_keeps_members_out_unless_routes_narrow_it(world):
    world.env["DISCORD_HISTORY_BACKFILL"] = "true"
    run(world, desired(server()))
    world.restart()
    assert run(world, desired(server())).admitted == []
    caps = Capabilities(route_history_backfill=True)
    run(world, desired(server(), caps=caps))
    world.restart()
    report = run(world, desired(server(), caps=caps))
    assert report.admitted == [GUILD]
    cfg = world.read("default")
    assert "history_backfill" not in cfg["discord"]
    assert all(r.get("history_backfill") is False for r in cfg["profile_routes"]
               if r["name"].startswith("ctx_discord_policy:") and not r.get("user_id"))


def test_a_foreign_channel_route_into_a_full_profile_keeps_members_out(world):
    cfg = world.read("default")
    cfg["profile_routes"].append({"name": "busy", "platform": "discord", "chat_id": CHAN, "profile": "tg"})
    world.write("default", cfg)
    run(world, desired(server()))
    world.restart()
    report = run(world, desired(server()))
    assert report.admitted == [] and "busy" in report.pending[GUILD]


def test_a_managed_install_writes_nothing(world):
    world.managed = "nix"
    before = world.text("default")
    with pytest.raises(Refused, match="managed by nix"):
        run(world, desired(server()))
    assert world.text("default") == before


def test_a_failed_write_leaves_no_admission_and_heals(world):
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        run(world, desired(server()))
    assert "profile_routes" in world.read("default") and len(world.read("default")["profile_routes"]) == 1
    world.fail_write.clear()
    world.restart()                                              # a restart before the routes exist proves nothing
    report = run(world, desired(server()))
    assert report.admitted == [] and "restart" in report.pending[GUILD]
    world.restart()
    assert run(world, desired(server())).admitted == [GUILD]


@pytest.mark.parametrize("later", ["paused", "gone"])
def test_a_failed_write_that_takes_entries_out_keeps_them_the_plugins_own(world, later):
    """The ledger saved before the write still claims what the write was taking out: when the write fails, the
    member role and the conversation channel stay the plugin's, and the next run takes them out."""
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    assert ROLE in world.read("default")["discord"]["allowed_roles"]
    wish = desired(server(state="paused")) if later == "paused" else desired()
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        run(world, wish)
    owned = ledger_mod.load(hermes_api.plugin_data_dir(world.root))["files"]["default"]["lists"]
    assert ROLE in owned["discord.allowed_roles"]["added"] and CHAN in owned["discord.free_response_channels"]["added"]
    world.fail_write.clear()
    run(world, wish)
    cfg = world.read("default")
    assert cfg["discord"]["allowed_roles"] == ["999"] and "free_response_channels" not in cfg["discord"]


def test_a_failed_write_that_lets_members_in_records_no_admission(world):
    run(world, desired(server()))
    world.restart()
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        run(world, desired(server()))
    assert ledger_mod.load(hermes_api.plugin_data_dir(world.root)).get("admitted") == []
    world.fail_write.clear()
    assert run(world, desired(server())).admitted == [GUILD]
    assert ledger_mod.load(hermes_api.plugin_data_dir(world.root))["admitted"] == [GUILD]


def test_changing_the_member_profile_keeps_admitted_members_routed_narrowly(world):
    world.make_profile("members2", member_profile_config())
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    report = run(world, desired(server(member_profile="members2")))
    assert report.admitted == [GUILD] and report.restart_needed
    assert world.read("members")["gateway"]["strict"] is True     # the old one stays narrow until release


def test_owner_profile_gets_approvers_before_its_route(world):
    world.make_profile("owner", {"model": {"default": "m"}})
    run(world, desired(server(owner_profile="owner")))
    assert world.read("owner")["approvals"]["approvers"] == []
    assert world.writes.index("owner") < world.writes.index("default")


def test_second_operator_gets_routes_everywhere(world):
    world.make_profile("owner", {"model": {"default": "m"}})
    run(world, desired(server(owner_profile="owner"), operators=(OP, OP2)))
    names = {r["name"] for r in world.read("default")["profile_routes"]}
    assert f"ctx_discord_policy:operator:{OP2}" in names
    assert f"ctx_discord_policy:server:{GUILD}:operator:{OP2}" in names
    assert set(world.read("default")["discord"]["group_allow_admin_from"]) == {OP, OP2}


def test_release_profiles_waits_until_no_route_can_be_in_force(world, monkeypatch):
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)
    original = world.read("fresh")
    run(world, desired(server(member_profile="fresh")))
    assert world.read("fresh")["gateway"]["strict"] is True
    with pytest.raises(Refused, match="still has routes"):
        release_profiles(root=world.root, now=world.now)
    run(world, desired())
    with pytest.raises(Refused, match="may still be in force"):
        release_profiles(root=world.root, now=world.now)
    world.pid = None                                                # Hermes names no gateway, and one holds its lock
    monkeypatch.setattr(hermes_api, "gateway_lock", lambda home: (True, 7))
    with pytest.raises(Refused, match="may still be in force.*gateway.lock"):
        release_profiles(root=world.root, now=world.now)
    world.restart()
    release_profiles(root=world.root, now=world.now)
    assert world.read("fresh") == original
    ledger = ledger_mod.load(hermes_api.plugin_data_dir(world.root))
    assert "fresh" not in ledger["files"]


def test_dry_run_changes_nothing(world):
    before = world.text("default")
    report = run(world, desired(server()), dry_run=True)
    assert report.changes and world.text("default") == before
    assert not (hermes_api.plugin_data_dir(world.root) / ledger_mod.FILENAME).exists()


def test_ledger_records_only_what_the_plugin_added(world):
    run(world, desired(server()))
    led = ledger_mod.load(hermes_api.plugin_data_dir(world.root))
    lists = led["files"]["default"]["lists"]
    assert lists["discord.group_allow_admin_from"]["added"] == [OP]
    assert "discord.allowed_roles" not in lists                   # nothing added yet
    scalars = led["files"]["default"]["scalars"]
    assert scalars["multiplex_profiles"]["previous"] == {"present": False}
    assert led["routes"]["ctx_discord_policy:catch-all"]["written_at"] == world.clock


def test_routes_shape(world):
    d = desired(server(owner_profile="owner", member_profile="members2"))   # both differ: routes of its own
    out = routes(d)
    catch_all, op, members, op_server = out
    assert catch_all == {"name": "ctx_discord_policy:catch-all", "platform": "discord", "profile": "members"}
    assert op == {"name": f"ctx_discord_policy:operator:{OP}", "platform": "discord", "user_id": OP,
                  "profile": "default"}
    assert members["guild_id"] == GUILD and members["profile"] == "members2" and "user_id" not in members
    assert op_server == {"name": f"ctx_discord_policy:server:{GUILD}:operator:{OP}", "platform": "discord",
                         "guild_id": GUILD, "user_id": OP, "profile": "owner"}
    assert yaml.safe_dump(out)  # plain data


def test_the_route_names_the_plugin_writes_are_told_from_3x_and_foreign_names():
    from dsp.managed.desired import scheme_parts

    written = routes(desired(server(owner_profile="owner"), operators=(OP, OP2)))
    assert all(scheme_parts(r["name"]) for r in written)
    for name in (f"ctx_discord_policy:{OP}:{GUILD}", "ctx_discord_policy:", "ctx_discord_policy:server:",
                 f"ctx_discord_policy:server:{GUILD}", f"ctx_discord_policy:server:{GUILD}:operator",
                 "ctx_discord_policy:operator:", "ctx_discord_policy:catch-all:x", "theirs", None):
        assert scheme_parts(name) is None, name


def test_no_server_means_no_routes():
    assert routes(Desired(operators=(OP,), general_profile="members")) == []


def test_apply_module_has_no_hermes_import():
    import inspect
    source = inspect.getsource(apply_mod)
    assert "from hermes" not in source and "import gateway" not in source


def test_a_gateway_that_does_not_multiplex_gets_no_members(world):
    run(world, desired(server()))
    world.restart()
    world.standalone = "an s6 container"
    report = run(world, desired(server()))
    assert report.admitted == [] and "does not multiplex" in report.pending[GUILD]


def test_a_gateway_that_does_not_serve_the_member_profile_loses_its_members(world):
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    world.served = ("default",)
    report = run(world, desired(server()))
    assert report.admitted == [] and "does not serve profile 'members'" in report.pending[GUILD]
    assert ROLE not in world.read("default")["discord"]["allowed_roles"]


def test_no_running_gateway_keeps_an_earlier_admission(world):
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    world.pid = None
    assert run(world, desired(server())).admitted == [GUILD]


@pytest.mark.parametrize("gateway", ["none", "one that may run", "one that does not serve the profile"])
def test_where_hermes_reloads_routes_a_server_waits_for_a_gateway_known_to_serve_it(world, monkeypatch, gateway):
    """No Hermes does yet (``ROUTES_FOLLOW_CONFIG``). A route is in force there without a restart, but in no gateway that is
    not known. Red on 4.2.15: that a while had passed was enough."""
    from dsp.managed.liveness import still_routed

    wanted = desired(server(), caps=Capabilities(routes_follow_config=True))
    run(world, wanted)
    world.tick(100)
    pid, world.pid = world.pid, world.pid if "serve" in gateway else None
    served, world.served = world.served, ("default",) if "serve" in gateway else world.served
    if "may run" in gateway:
        monkeypatch.setattr(hermes_api, "gateway_lock", lambda home: (True, 7))
    report = run(world, wanted)
    assert report.admitted == [] and "gateway" in report.pending[GUILD], report
    assert ("gateway.lock" in report.pending[GUILD]) is ("may run" in gateway)
    former = [{"profile": "members", "route": "r", "until": 1.0}]
    start = apply_mod.gateway_start(world.root)
    assert bool(still_routed(former, start, follows_config=True, now=world.now)) is (start.pid is None)
    world.pid, world.served = pid, served
    assert run(world, wanted).admitted == [GUILD]


def test_an_environment_that_cannot_be_read_is_named(world, monkeypatch):
    """The command line runs as another user than the gateway: what only the gateway has is not said to be fine."""
    run(world, desired(server()))
    world.restart()
    assert not [note for note in run(world, desired(server())).notes if "cannot be read here" in note]
    monkeypatch.setattr(hermes_api, "process_environ", lambda pid, keys: None)
    note, = [note for note in run(world, desired(server())).notes if "cannot be read here" in note]
    assert f"process {world.pid}" in note and "DISCORD_ALLOWED_ROLES" in note and "the gateway's user" in note
    world.pid = None
    assert not [note for note in run(world, desired(server())).notes if "cannot be read here" in note]


def test_the_running_gateways_environment_counts(world):
    run(world, desired(server()))
    world.restart()
    world.gateway_env["GATEWAY_MULTIPLEX_PROFILES"] = "false"
    report = run(world, desired(server()))
    assert report.admitted == [] and "GATEWAY_MULTIPLEX_PROFILES" in report.pending[GUILD]


def test_the_read_back_says_what_hermes_does_with_multiplex_profiles_it_does_not_read_as_true(world, monkeypatch):
    """The CLI's read-back through Hermes' loader (``effective.problems``): a ``multiplex_profiles`` Hermes does not
    read as true (GATEWAY_MULTIPLEX_PROFILES in the environment wins over the plugin's value) hands the decision back
    to Hermes' boot checks; it does not by itself make Hermes ignore the routes (issue #584 of this repository)."""
    from types import SimpleNamespace

    from dsp.managed import effective

    loaded = SimpleNamespace(multiplex_profiles=False, profile_routes=[], platforms={})
    monkeypatch.setattr(hermes_api, "effective_gateway_config", lambda root: loaded)
    problems = effective.problems(desired(server()), set(), world.root)
    text = " ".join(problems)
    assert "multiplex_profiles" in text and "boot checks" in text, problems
    assert "every route would be ignored" not in text, problems
    # negative: read as true, the read-back names nothing about it
    loaded.multiplex_profiles = True
    assert not any("multiplex_profiles" in p for p in effective.problems(desired(server()), set(), world.root))


def test_allow_all_is_a_note_not_a_refusal(world):
    world.env["DISCORD_ALLOWED_USERS"] = "*"
    run(world, desired(server()))
    world.restart()
    report = run(world, desired(server()))
    assert report.admitted == [GUILD] and any("admits everyone" in n for n in report.notes)


def test_a_foreign_user_route_into_a_full_profile_keeps_members_out(world):
    cfg = world.read("default")
    cfg["profile_routes"].append({"name": "friend", "platform": "discord", "user_id": "555555555555555555",
                                  "profile": "tg"})
    world.write("default", cfg)
    run(world, desired(server()))
    world.restart()
    report = run(world, desired(server()))
    assert report.admitted == [] and "friend" in report.pending[GUILD]


@pytest.mark.parametrize("extra, needle", [
    ({"memory": {"provider": "honcho"}}, "memory.provider"),
    ({"context": {"engine": "lcm"}}, "context.engine"),
    ({"gateway": {"strict": True, "trust_recent_files": False, "media_delivery_allow_dirs": ["/srv"]}},
     "media_delivery_allow_dirs"),
    ({"discord": {"enabled": True}}, "Discord is enabled"),
])
def test_member_profile_settings_that_reach_members_are_refused(world, extra, needle):
    world.make_profile("wide", member_profile_config(**extra))
    with pytest.raises(Refused, match=needle):
        run(world, desired(server(member_profile="wide")))


def test_a_member_profile_with_its_own_bot_token_is_refused(world):
    home = world.make_profile("botty", member_profile_config())
    (home / ".env").write_text("DISCORD_BOT_TOKEN=abc\n", encoding="utf-8")
    with pytest.raises(Refused, match="DISCORD_BOT_TOKEN"):
        run(world, desired(server(member_profile="botty")))
    (home / ".env").write_text("DISCORD_BOT_TOKEN=\n", encoding="utf-8")
    run(world, desired(server(member_profile="botty")))


def test_commands_the_operator_opened_to_everyone_are_named(world):
    cfg = world.read("default")
    cfg["discord"]["group_user_allowed_commands"] = ["reset", "model"]
    world.write("default", cfg)
    report = run(world, desired(server()))
    assert any("group_user_allowed_commands" in n and "reset" in n for n in report.notes)


def test_a_conflict_that_appears_later_never_blocks_taking_members_out(world):
    run(world, desired(server()))
    world.restart()
    run(world, desired(server()))
    cfg = world.read("default")
    cfg["platforms"] = {"discord": {"extra": {"allowed_roles": ["777"]}}}     # a second place, by hand
    world.write("default", cfg)
    with pytest.raises(Refused, match="2 places"):
        run(world, desired(server(member_roles=(ROLE, "300000000000000003"))))   # adding: refused
    run(world, desired(server(state="paused")))                               # taking out: still works
    assert ROLE not in world.read("default")["discord"]["allowed_roles"]


def _roles(world) -> list:
    return list((world.read("default").get("discord") or {}).get("allowed_roles") or [])


def _route_names(world) -> list:
    return [r["name"] for r in world.read("default").get("profile_routes") or []]


@pytest.mark.parametrize("where", ["members", "owner"])
def test_a_profile_that_cannot_be_prepared_keeps_its_servers_out_and_never_blocks_taking_members_out(world, where):
    """Drift the plugin cannot write around (a parent that is no mapping any more) in a member or an operators'
    profile: nothing is written there, the servers that use it are not let in, and the run goes on, so the
    default profile's file still takes members out (a pause, a deactivation)."""
    world.make_profile("owner", {"model": {"default": "m"}})
    run(world, desired(server(owner_profile="owner")))
    world.restart()
    assert run(world, desired(server(owner_profile="owner"))).admitted == [GUILD]
    cfg = world.read(where)
    if where == "owner":
        cfg["approvals"] = "off"
    else:
        cfg["gateway"] = "strict"
    world.write(where, cfg)
    before = world.text(where)
    report = run(world, desired(server(owner_profile="owner")))
    assert report.admitted == [] and f"{where!r}" in report.pending[GUILD], report.pending
    assert any(f"{where!r}" in p for p in report.problems) and ROLE not in _roles(world)
    assert world.text(where) == before
    report = run(world, desired(server(state="paused", owner_profile="owner")))
    assert report.admitted == [] and ROLE not in _roles(world)
    run(world, desired())
    assert not [n for n in _route_names(world) if n.startswith("ctx_discord_policy:")]
    assert world.text(where) == before


def test_no_new_route_leads_into_a_profile_that_cannot_be_prepared(world):
    """A new route into a profile the plugin could not prepare is not written (``approvals.approvers: []`` comes
    before an operators' route, the member profile's narrowing before a members' route); the rest is."""
    world.make_profile("owner", {"approvals": "off"})
    world.make_profile("members2", member_profile_config(gateway="strict"))
    report = run(world, desired(server(owner_profile="owner"),
                                server(guild_id=GUILD2, member_profile="members2",
                                       member_roles=("300000000000000009",))))
    names = _route_names(world)
    assert "ctx_discord_policy:catch-all" in names                     # it takes GUILD's members (the general profile)
    assert f"ctx_discord_policy:server:{GUILD}:members" not in names
    assert f"ctx_discord_policy:server:{GUILD}:operator:{OP}" not in names
    assert f"ctx_discord_policy:server:{GUILD2}:members" not in names
    assert any("'owner'" in p for p in report.problems) and any("'members2'" in p for p in report.problems)
    assert world.read("owner") == {"approvals": "off"} and world.read("members2")["gateway"] == "strict"
    assert {GUILD, GUILD2} <= set(report.pending)


def test_every_admission_needs_the_general_member_profile_to_pass_its_check(world):
    """The catch-all route leads everyone the bot admits without a server route into the general member profile:
    no server's members are let in while that profile fails its check, even when their own profile passes."""
    world.make_profile("members2", member_profile_config())
    run(world, desired(server(member_profile="members2")))
    world.restart()
    assert run(world, desired(server(member_profile="members2"))).admitted == [GUILD]
    cfg = world.read("members")
    cfg["plugins"]["enabled"].append("other_plugin")
    world.write("members", cfg)
    report = run(world, desired(server(member_profile="members2")))
    assert report.admitted == [] and "'members'" in report.pending[GUILD] and "other_plugin" in report.pending[GUILD]
    assert ROLE not in _roles(world)


@pytest.mark.parametrize("bot_profile", [" default", "default ", "", None])
def test_a_foreign_route_of_the_default_bot_is_recognised_as_hermes_normalises_its_bot_profile(world, bot_profile):
    """Hermes strips ``bot_profile`` and reads an empty one and ``default`` as the default profile's bot
    (``gateway/profile_routing.py:_bot_profile_key``): such a route into a full profile keeps members out."""
    cfg = world.read("default")
    cfg["profile_routes"].append({"name": "spaced", "platform": "discord", "chat_id": "600000000000000001",
                                  "profile": "tg", "bot_profile": bot_profile})
    world.write("default", cfg)
    run(world, desired(server()))
    world.restart()
    report = run(world, desired(server()))
    assert report.admitted == [] and "spaced" in report.pending[GUILD]
