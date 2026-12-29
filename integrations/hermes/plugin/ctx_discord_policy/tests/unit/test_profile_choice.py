"""Choosing member profiles (4.1.0 design §6): an allowlist of profiles, one rule for every chooser and setter.

A profile can be chosen for members when it passes the member-profile check once the plugin has prepared it
(``manage.eligible_profiles``); every setter refuses another one before it writes anything
(``manage.require_member_profile``): ``/policy``, the CLI and the settings page, which writes the policy store
only. Between a choice and the gateway's restart, members keep running in the profile the running gateway routes
them to, whichever way the choice was made (``manage.serves_members``). Hermes is stood in by
``tests/fakes/managed_world.py``.
"""

from __future__ import annotations

import argparse
import asyncio

import pytest
from fakes.managed_world import World, member_profile_config

from dsp import cli, config, hermes_api, manage
from dsp.instance import Instance
from dsp.managed import effective
from dsp.managed.apply import Refused
from dsp.policy import hooks
from dsp.store import ops
from dsp.store.file import ConflictError

OP, GUILD, ROLE, BOT = "100000000000000001", "200000000000000001", "300000000000000001", "400000000000000001"


@pytest.fixture
def world(tmp_path, monkeypatch):
    w = World(root=tmp_path / "root")
    w.root.mkdir()
    w.write("default", {"plugins": {"entries": {"ctx_discord_policy": {"settings": {"operators": [OP]}}}}})
    w.make_profile("members", member_profile_config())
    w.make_profile("members2", member_profile_config())
    w.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)        # passes once prepared
    w.make_profile("wide", member_profile_config(memory={"provider": "honcho"}))
    w.served = ("default", "members", "members2", "fresh", "wide")
    w.install(monkeypatch, hermes_api)
    monkeypatch.setattr(config, "_reader", None)
    monkeypatch.setattr(effective, "problems", lambda desired, admitted, root: [])
    hooks.checker.forget()
    manage.record_bot(BOT, w.root)
    return w


def admitted(world, profile="members"):
    """A server whose members are let in, routed to ``profile`` (also the general member profile)."""
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile=profile, root=world.root)
    world.restart()
    report = manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert GUILD in report.admitted, report.pending


def member_ok(world, name):
    hooks.checker.forget()
    return hooks.member_profile_ok(name, world.root)


def instance(world, profile):
    return Instance(plugin_id="ctx_discord_policy", profile=profile, home=world.home(profile), root=world.root)


# ── which profiles can be chosen ────────────────────────────────────────────────────────────────────

def test_eligible_profiles_pass_once_prepared_and_the_others_carry_their_first_finding(world):
    choice = manage.eligible_profiles(world.root)
    assert choice.eligible == ("fresh", "members", "members2")
    assert choice.ready == {"members", "members2"}                      # fresh passes once prepared
    (name, first, count), = choice.others
    assert name == "wide" and first.startswith("memory.provider is 'honcho'") and count == 1
    assert "default" not in choice.eligible + tuple(n for n, _f, _c in choice.others)


def test_an_allowed_key_makes_a_profile_eligible(world):
    world.make_profile("curated", member_profile_config(curator={"enabled": True}))
    assert "curated" in {n for n, _f, _c in manage.eligible_profiles(world.root).others}
    world.write("default", {"plugins": {"entries": {"ctx_discord_policy": {"settings": {
        "operators": [OP], "member_profile_keys": "curator"}}}}})
    assert "curated" in manage.eligible_profiles(world.root).eligible


# ── every setter refuses a profile that cannot be chosen, before it writes ────────────────────────────

def _cli(*argv: str) -> int:
    parser = argparse.ArgumentParser()
    cli.setup(parser)
    return cli.handler(parser.parse_args(list(argv)))


SETTERS = {
    "activate": lambda w, p: manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile=p, root=w.root),
    "set_profiles": lambda w, p: manage.set_profiles(BOT, GUILD, by=OP, members=p, root=w.root),
    "set_general_profile": lambda w, p: manage.set_general_profile(BOT, p, by=OP, root=w.root),
    "choose_profiles": lambda w, p: manage.choose_profiles(BOT, GUILD, by="dashboard", members=p, root=w.root,
                                                           via="dashboard"),
    "choose_general_profile": lambda w, p: manage.choose_general_profile(BOT, p, by="dashboard", root=w.root,
                                                                         via="dashboard"),
}


@pytest.mark.parametrize("setter", sorted(SETTERS))
@pytest.mark.parametrize("profile, why", [("wide", "memory.provider"), ("nope", "does not exist"),
                                          ("default", "default profile")])
def test_every_setter_refuses_a_profile_that_cannot_be_chosen_before_anything_is_written(world, setter, profile, why):
    admitted(world)
    store_before, config_before = manage.store(world.root).read().data, world.text("default")
    with pytest.raises(Refused) as caught:
        SETTERS[setter](world, profile)
    message = "; ".join(caught.value.problems)
    assert f"profile {profile!r} cannot be a member profile" in message and why in message, message
    assert "Profiles that can be chosen: fresh, members, members2" in message
    assert manage.store(world.root).read().data == store_before and world.text("default") == config_before


@pytest.mark.parametrize("argv", [("profiles", GUILD, "--members", "wide"), ("general-profile", "wide"),
                                  ("activate", GUILD, "--role", ROLE, "--members-profile", "wide")])
def test_the_cli_refuses_a_profile_that_cannot_be_chosen_and_names_the_ones_that_can(world, capsys, argv):
    admitted(world)
    before = manage.store(world.root).read().data
    assert _cli(*argv) == 1
    err = capsys.readouterr().err
    assert "refused: profile 'wide' cannot be a member profile: memory.provider" in err
    assert "Profiles that can be chosen: fresh, members, members2" in err
    assert manage.store(world.root).read().data == before


def test_a_setter_takes_a_profile_that_passes_once_prepared_and_the_plugin_prepares_it(world):
    admitted(world)
    manage.set_profiles(BOT, GUILD, by=OP, members="fresh", root=world.root)
    assert world.read("fresh")["platform_toolsets"]["discord"] == ["ctx_discord_policy", "no_mcp"]
    assert manage.check_member_profile("fresh", world.root).ok


def test_the_choice_of_a_profile_and_the_apply_prepare_the_same_file(world, monkeypatch):
    """The choice prepared a profile's ``config.yaml`` against an empty record of what the plugin wrote there, the apply
    against the saved one (the review of #793): a profile that served the operators gets its own approvers back when it
    becomes a member profile, and with them the file was beyond a bound of the check's look only for the apply. The
    choice took it, the apply refused it, and the stored choice stayed. Now the choice refuses it, and the store is as it
    was. Red on 4.2.8: the choice passes."""
    from dsp.managed import ledger

    world.write("fresh", {**world.read("fresh"), "approvals": {"approvers": []}})
    data = hermes_api.plugin_data_dir(world.root)
    led = ledger.load(data)
    ledger.file_entry(led, "fresh")["scalars"]["approvals.approvers"] = {
        "path": ["approvals", "approvers"], "written": [], "created": [],
        "previous": {"present": True, "value": [str(n) for n in range(2000)]}}
    ledger.save(data, led)
    monkeypatch.setattr(hermes_api, "HOME_VALUES", 1000)         # beyond it only with the 2 000 approvers back
    result = manage.check_member_profile("fresh", world.root, prepared=True)
    assert not result.ok and "with the plugin's entries written into it" in result.problems[0], result.problems
    before = manage.store(world.root).read().data
    with pytest.raises(Refused, match="cannot be a member profile"):
        manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="fresh", root=world.root)
    assert manage.store(world.root).read().data == before


def test_preparing_a_profile_changes_neither_its_file_nor_the_record_it_is_given(world):
    """In memory only: an apply that cannot prepare a profile keeps what it recorded there before."""
    from dsp.managed import prepare

    before = world.text("fresh")
    record = {"lists": {}, "scalars": {}}
    ready = prepare.member("fresh", world.home("fresh"), record)
    assert ready.changes and ready.entry["scalars"] and record == {"lists": {}, "scalars": {}}
    assert world.text("fresh") == before


def test_a_profile_cannot_be_chosen_while_the_plugins_record_cannot_be_read(world):
    """Every apply refuses then (nothing is changed until the record is restored), so a choice refuses too, and says
    why; the check of a profile as it is does not need the record."""
    from dsp.managed import ledger

    path = hermes_api.plugin_data_dir(world.root) / ledger.FILENAME
    path.write_text("{", encoding="utf-8")
    result = manage.check_member_profile("fresh", world.root, prepared=True)
    assert len(result.problems) == 1 and "record of what it wrote (managed.json) cannot be read" in result.problems[0], \
        result.problems
    assert manage.check_member_profile("members", world.root).ok


def test_the_general_profile_is_written_only_over_the_value_the_page_read(world):
    admitted(world)
    with pytest.raises(ConflictError):
        manage.choose_general_profile(BOT, "members2", by="dashboard", root=world.root, expected="fresh")
    manage.choose_general_profile(BOT, "members2", by="dashboard", root=world.root, expected="members")
    assert manage.store(world.root).read().data["bots"][BOT]["general_profile"] == "members2"


def test_a_choice_made_on_the_page_writes_the_policy_store_only(world):
    admitted(world)
    config_before = world.text("default")
    manage.choose_profiles(BOT, GUILD, by="dashboard", members="members2", root=world.root, via="dashboard")
    manage.choose_general_profile(BOT, "members2", by="dashboard", root=world.root)
    assert world.text("default") == config_before
    report = manage.reconcile(BOT, root=world.root, dry_run=True)
    assert [c.kind for c in report.changes] == ["routes"]                 # an operator's apply writes the routes


# ── members keep their profile until the gateway restarts, whichever way it was chosen ─────────────

def _choose(world, way, profile):
    if way == "discord":                    # /policy and the CLI: store, then Hermes' configuration at once
        manage.set_profiles(BOT, GUILD, by=OP, members=profile, root=world.root, via="discord")
        manage.set_general_profile(BOT, profile, by=OP, root=world.root, via="discord")
    else:                                   # the settings page: the policy store only
        manage.choose_profiles(BOT, GUILD, by="dashboard", members=profile, root=world.root, via="dashboard")
        manage.choose_general_profile(BOT, profile, by="dashboard", root=world.root, via="dashboard")


@pytest.mark.parametrize("way", ["discord", "page"])
def test_members_keep_running_in_their_profile_until_the_gateway_restarts_whichever_way_it_was_chosen(world, way):
    admitted(world)
    _choose(world, way, "members2")
    assert "members" not in manage.member_profiles(world.root)             # the store names the new one only
    # Hermes reads routes at its start: the running gateway still routes the server's members to "members".
    assert member_ok(world, "members") and instance(world, "members").is_member_profile()
    assert member_ok(world, "members2") and instance(world, "members2").is_member_profile()
    if way == "page":
        manage.reconcile(BOT, root=world.root)                              # an operator applies the choice
        assert member_ok(world, "members") and instance(world, "members").is_member_profile()
    world.restart()
    assert not member_ok(world, "members") and not instance(world, "members").is_member_profile()
    assert member_ok(world, "members2")


def _dispatch(world, text):
    """``pre_gateway_dispatch`` for a member's message the gateway routes to ``members``, in that profile's copy
    (Hermes asks the plugins of the profile a message is routed to)."""
    from types import SimpleNamespace

    gate = hooks.make_pre_gateway_dispatch(instance(world, "members"))
    event = SimpleNamespace(internal=False, text=text, source=SimpleNamespace(
        platform=SimpleNamespace(value="discord"), user_id="100000000000000009", profile="members",
        scope_id=GUILD, guild_id=GUILD))
    hooks.checker.forget()
    return asyncio.run(gate(event=event))


def _member_turn(world, monkeypatch, text):
    """``pre_llm_call`` in the profile ``members`` for that member's turn."""
    env = {"HERMES_SESSION_PLATFORM": "discord", "HERMES_SESSION_ACTOR_ID": "100000000000000009",
           "HERMES_SESSION_SCOPE_ID": GUILD}
    monkeypatch.setattr(hermes_api, "session_env", lambda name: env.get(name, ""))
    hooks.checker.forget()
    result = hooks.make_pre_llm_call(instance(world, "members"))(platform="discord", user_message=text)
    return result if result is not None and result.get("action") == "block" else None


@pytest.mark.parametrize("way", ["discord", "page"])
def test_the_member_turn_check_keeps_the_former_profile_exactly_as_the_dispatch_hook_does(world, monkeypatch, way):
    """Until the restart a former member profile (the ledger's ``retired``) is a member profile for
    ``pre_llm_call`` in that profile as for ``pre_gateway_dispatch``: an ordinary turn runs, one with an ``@``
    reference is refused by both; after the restart both refuse every member turn routed there."""
    admitted(world)
    _choose(world, way, "members2")
    if way == "page":
        manage.reconcile(BOT, root=world.root)
    assert "members" not in manage.member_profiles(world.root)
    assert _dispatch(world, "hello") is None and _member_turn(world, monkeypatch, "hello") is None
    assert _dispatch(world, "look @url:https://example.invalid/x")["action"] == "skip"
    assert _member_turn(world, monkeypatch, "look @url:https://example.invalid/x") == {
        "action": "block", "message": hooks.HOST_CONTENT_REFUSED}
    world.restart()
    assert _dispatch(world, "hello")["action"] == "skip"
    assert _member_turn(world, monkeypatch, "hello") == {"action": "block", "message": hooks.TURN_REFUSED}


def test_a_former_profile_that_fails_its_check_is_refused_by_both_hooks(world, monkeypatch):
    admitted(world)
    _choose(world, "discord", "members2")
    world.write("members", {**world.read("members"), "hooks": {"pre_tool_call": [{"command": "true"}]}})
    assert _dispatch(world, "hello")["action"] == "skip"
    assert _member_turn(world, monkeypatch, "hello") == {"action": "block", "message": hooks.TURN_REFUSED}


def test_without_an_apply_the_restarted_gateway_keeps_routing_to_the_profile_its_file_names(world):
    admitted(world)
    _choose(world, "page", "members2")
    world.restart()                           # config.yaml still routes members to "members": Hermes does
    assert member_ok(world, "members") and member_ok(world, "members2")


def test_a_profile_the_gateway_still_routes_to_must_pass_its_check(world):
    admitted(world)
    _choose(world, "discord", "members2")
    world.write("members", {**world.read("members"), "hooks": {"pre_tool_call": [{"command": "true"}]}})
    assert not member_ok(world, "members")                                   # routed, but it fails: dropped
    assert instance(world, "members").is_member_profile()                    # its own copy keeps the member rules


def test_a_paused_server_is_not_let_back_in_through_its_former_profile(world):
    admitted(world)
    _choose(world, "discord", "members2")
    manage.pause(BOT, GUILD, by=OP, root=world.root)
    gate = hooks.make_pre_gateway_dispatch(instance(world, "default"))
    from types import SimpleNamespace
    event = SimpleNamespace(internal=False, text="hello", source=SimpleNamespace(
        platform=SimpleNamespace(value="discord"), user_id="100000000000000009", profile="members",
        scope_id=GUILD, guild_id=GUILD))
    hooks.checker.forget()
    assert asyncio.run(gate(event=event))["action"] == "skip"


class _Stopped(BaseException):
    """The process ends inside the write (a kill): nothing after it runs, no clean-up either."""


@pytest.mark.parametrize("stop", ["fails", "process ends"])
def test_a_profile_switch_whose_default_write_does_not_happen_keeps_the_former_profile_until_a_run_succeeds(
        world, monkeypatch, stop):
    """The default profile's write that replaces the members' routes fails, or the process ends in it: config.yaml
    still routes members to the former profile, and the ledger already holds the new routes. The former profile stays
    a member profile through that and through a retry that fails again; once a run writes the routes, until the
    gateway restarts (red before: the ledger's intent replaced the route records without the former target, and both
    hooks dropped the members Hermes still routes there)."""
    admitted(world)
    _choose(world, "page", "members2")
    real_write = hermes_api.write_config_raw

    def write(home, document):
        if str(home) == str(world.root):
            if stop == "fails":
                raise hermes_api.ConfigNotWritable("simulated failure")
            raise _Stopped()
        return real_write(home, document)

    for _attempt in range(2):                                        # the run, and a retry the same way
        monkeypatch.setattr(hermes_api, "write_config_raw", write)
        with pytest.raises((hermes_api.ConfigNotWritable, _Stopped)):
            manage.reconcile(BOT, root=world.root)
        assert [r["profile"] for r in world.read("default")["profile_routes"]
                if str(r.get("name")).endswith(f"{GUILD}:members")] == ["members"]
        assert member_ok(world, "members") and instance(world, "members").is_member_profile()
    monkeypatch.setattr(hermes_api, "write_config_raw", real_write)
    manage.reconcile(BOT, root=world.root)
    assert member_ok(world, "members") and member_ok(world, "members2")    # the running gateway has the old routes
    world.restart()
    assert not member_ok(world, "members") and member_ok(world, "members2")


def test_the_ledger_forgets_a_former_profile_once_the_gateway_restarted(world):
    admitted(world)
    _choose(world, "discord", "members2")
    from dsp.managed import ledger
    assert {r["profile"] for r in ledger.load(hermes_api.plugin_data_dir(world.root))["retired"]} == {"members"}
    world.restart()
    manage.set_profiles(BOT, GUILD, by=OP, members="fresh", root=world.root)
    retired = ledger.load(hermes_api.plugin_data_dir(world.root)).get("retired") or []
    assert {r["profile"] for r in retired} == {"members2"}


# ── a server stays let in only while every profile the running gateway routes its members to passes ──────────

def _roles(world):
    return list((world.read("default").get("discord") or {}).get("allowed_roles") or [])


def _widen(world, name):
    world.write(name, {**world.read(name), "hooks": {"pre_tool_call": [{"command": "true"}]}})


def _choose_route(world, route, profile):
    """The settings page's choice for one route only: the server's members route or the catch-all route."""
    if route == "server":
        manage.choose_profiles(BOT, GUILD, by="dashboard", members=profile, root=world.root, via="dashboard")
    else:
        manage.choose_general_profile(BOT, profile, by="dashboard", root=world.root, via="dashboard")


def test_an_admitted_server_whose_member_profile_fails_its_check_loses_its_members_at_the_next_apply(world):
    admitted(world)
    _widen(world, "members")
    report = manage.reconcile(BOT, root=world.root)
    assert GUILD not in report.admitted and ROLE not in _roles(world)


@pytest.mark.parametrize("route", ["server", "catch-all"])
def test_a_server_stays_out_while_the_running_gateway_routes_its_members_to_a_former_profile_that_fails(
        world, route):
    """The operator moves a route of an admitted server from ``members`` to ``members2``; ``members`` fails its check
    by the time of the apply. The running gateway routes members to ``members`` until it restarts, so the apply takes
    the server's members out until then, as it would without the switch (red before: the admission loop checked
    only the profiles the store names now, and the member role stayed in Hermes' allowlist)."""
    admitted(world)
    other = "catch-all" if route == "server" else "server"
    _choose_route(world, other, "members2")                      # the other route leads elsewhere, in force
    manage.reconcile(BOT, root=world.root)
    world.restart()
    assert GUILD in manage.reconcile(BOT, root=world.root).admitted
    _choose_route(world, route, "members2")
    _widen(world, "members")
    for _run in range(2):                                         # the switch's apply, and each one until the restart
        report = manage.reconcile(BOT, root=world.root)
        assert GUILD not in report.admitted and ROLE not in _roles(world), report.pending
        why = report.pending[GUILD]
        assert "the running gateway routes members to profile 'members' until it restarts" in why, why
        assert "restart the gateway, then finish" in why
    world.restart()
    report = manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert GUILD in report.admitted and ROLE in _roles(world), report.pending


def test_a_former_target_counts_for_its_own_route_only():
    """``liveness.routed_profiles``: the targets of routes in force and the former targets of routes replaced since
    the gateway started, per route (a record from before records named their route counts for every route)."""
    from dsp.managed.liveness import GatewayStart, routed_profiles

    start = GatewayStart(pid=1, started_at=100.0)
    led = {"routes": {"a": {"entry": {"name": "a", "profile": "p-a"}, "written_at": 50.0},
                      "b": {"entry": {"name": "b", "profile": "p-b"}, "written_at": 150.0},
                      "op": {"entry": {"name": "op", "profile": "owner", "user_id": OP}, "written_at": 50.0}},
           "retired": [{"profile": "old-a", "route": "a", "until": 150.0},
                       {"profile": "old-b", "route": "b", "until": 150.0},
                       {"profile": "unnamed", "until": 150.0},
                       {"profile": "gone", "route": "a", "until": 50.0}]}
    assert routed_profiles(led, start, routes={"a"}) == {"p-a", "old-a", "unnamed"}
    assert routed_profiles(led, start, routes={"b"}) == {"old-b", "unnamed"}       # b's new target is not in force
    assert routed_profiles(led, start) == {"p-a", "old-a", "old-b", "unnamed"}


@pytest.mark.parametrize("route", ["server", "catch-all"])
def test_members_stay_let_in_across_a_profile_switch_while_both_profiles_pass(world, route):
    """The normal case: the former profile and the new one pass, so members stay let in until the restart (they run
    in the former one) and after it (in the new one)."""
    admitted(world)
    _choose_route(world, route, "members2")
    report = manage.reconcile(BOT, root=world.root)
    assert GUILD in report.admitted and ROLE in _roles(world), report.pending
    world.restart()
    report = manage.reconcile(BOT, root=world.root)
    assert GUILD in report.admitted and ROLE in _roles(world), report.pending


def test_a_former_profile_that_passes_again_no_longer_keeps_the_server_out(world):
    """Every apply checks the former profile again: once it passes, that reason is gone, and the other conditions
    decide: here the route that takes the server's members, which the switch moved from the server's own route to
    the catch-all route (the server's member profile is the general one now), so its members wait for the restart."""
    admitted(world)
    _choose_route(world, "server", "members2")
    manage.reconcile(BOT, root=world.root)
    world.restart()
    assert GUILD in manage.reconcile(BOT, root=world.root).admitted
    _choose_route(world, "catch-all", "members2")
    before = world.read("members")
    _widen(world, "members")
    assert GUILD not in manage.reconcile(BOT, root=world.root).admitted and ROLE not in _roles(world)
    world.write("members", before)
    report = manage.reconcile(BOT, root=world.root)
    # The server's member profile is the general one now: its own route is gone and the catch-all route, written
    # anew, takes its members. The former profile's reason is gone; that route decides until the restart.
    why = report.pending.get(GUILD, "")
    assert GUILD not in report.admitted and "routes members to profile 'members'" not in why, why
    assert "restart the gateway, then finish" in why
    world.restart()
    report = manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert GUILD in report.admitted and ROLE in _roles(world), report.pending


def _rewrite_routes_to_the_same_profile(world, monkeypatch):
    """Hermes learns ``history_backfill`` on a route: the next apply writes the members' routes anew with
    ``history_backfill: false``, to the profile they already lead to; the running gateway keeps the routes it read."""
    monkeypatch.setattr(hermes_api, "route_capabilities", lambda: (frozenset({"history_backfill"}), False))
    manage.reconcile(BOT, root=world.root)
    ours = [r for r in world.read("default")["profile_routes"] if "user_id" not in r]
    assert ours and all(r["profile"] == "members" and r["history_backfill"] is False for r in ours), ours


def test_a_route_written_anew_to_the_same_profile_keeps_that_profile_routed_until_the_restart(world, monkeypatch):
    """After a same-target rewrite the store names another profile and the former one fails its check: the running
    gateway still routes members to it, so the hooks still count it as a member profile and the apply takes the
    server's members out until the restart (red before: the rewrite refreshed the route's write time without a retired
    record, so the former profile dropped out of the routed set; the hooks no longer served it and the apply kept the
    member role in Hermes' allowlist)."""
    admitted(world)
    _rewrite_routes_to_the_same_profile(world, monkeypatch)
    assert "members" in manage.routed_member_profiles(world.root)
    _choose(world, "page", "members2")
    assert member_ok(world, "members") and instance(world, "members").is_member_profile()
    _widen(world, "members")
    report = manage.reconcile(BOT, root=world.root)
    assert GUILD not in report.admitted and ROLE not in _roles(world), report.pending
    assert "the running gateway routes members to profile 'members' until it restarts" in report.pending[GUILD]
    world.restart()
    assert "members" not in manage.routed_member_profiles(world.root)
    report = manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert GUILD in report.admitted and ROLE in _roles(world), report.pending


def test_a_same_profile_rewrite_lets_no_one_in_before_the_restart_and_keeps_members_in_while_it_passes(
        world, monkeypatch):
    """The normal case: the former profile passes, so members stay let in across the rewrite and the switch. The
    rewrite changes no write time the route gate reads: a server not let in yet still waits for the restart."""
    from dsp.managed import ledger

    admitted(world)
    _rewrite_routes_to_the_same_profile(world, monkeypatch)
    led = ledger.load(hermes_api.plugin_data_dir(world.root))
    name = f"ctx_discord_policy:server:{GUILD}:members"
    assert led["routes"][name]["written_at"] > world.started_at                     # not in force before the restart
    _choose(world, "page", "members2")
    report = manage.reconcile(BOT, root=world.root)
    assert GUILD in report.admitted and ROLE in _roles(world), report.pending
    manage.pause(BOT, GUILD, by=OP, root=world.root)
    report = manage.finish(BOT, GUILD, by=OP, root=world.root)                       # a route gate decides again
    assert GUILD not in report.admitted and "restart the gateway, then finish" in report.pending[GUILD]
    world.restart()
    assert GUILD in manage.finish(BOT, GUILD, by=OP, root=world.root).admitted


def test_the_discord_pages_name_every_key_the_plugin_writes_into_a_member_profile(tmp_path):
    """``/policy`` shows what the plugin sets in a member profile (``MEMBER_PROFILE_ENTRIES``): every key of the
    configuration manager's wish for it, no other, on a Hermes that has every setting the plugin asks for."""
    from dsp.managed.desired import member_wish
    from dsp.ui import managed_view

    wish = member_wish("members", tmp_path / "members", ["a-skill"], defaults={"session_search": {"allow_cross_profile": True}})
    named = [entry.split(":", 1)[0] for entry in managed_view.MEMBER_PROFILE_ENTRIES]
    assert sorted(named) == sorted(set(wish.scalars) | set(wish.lists)), named


def test_the_profiles_not_offered_fit_a_discord_field_and_say_how_to_see_the_rest():
    from dsp.ui import managed_view

    choice = manage.Eligibility(others=tuple((f"profile{i:02d}", "x" * 300, 4) for i in range(60)))
    text = managed_view.not_offered(choice)
    assert len(text) <= 1024 and text.startswith("`profile00`: " + "x" * 50)
    assert text.splitlines()[-1].startswith("… and ") and "check-profile <name>" in text.splitlines()[-1]
    assert managed_view.not_offered(manage.Eligibility(others=(("one", "a finding", 1),))) == "`one`: a finding"
