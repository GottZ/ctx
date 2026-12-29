"""/policy of 4.0, replayed through discord.py's real dispatch on a real ``commands.Bot``.

Every test installs the real interface (``dsp.ui.commands.install``) and feeds raw interaction payloads; the
configuration manager (``dsp.manage``) runs for real on a Hermes-shaped world (``fakes.managed_world``). The
tests check what each role sees, that every answer is ephemeral, the refusal texts, and — the protection of
4.0 — that nothing but an operator's click ever changes Hermes' configuration, that a control whose settings
revision is stale changes nothing, and that every operator action goes through ``dsp.manage``.
"""

from __future__ import annotations

import json

import pytest

discord = pytest.importorskip("discord")

from tests.replay.harness import (  # noqa: E402
    ADMIN_ROLE_ID,
    ADMIN_USER_ID,
    GUILD_ID,
    MEMBER_USER_ID,
    OTHER_GUILD_ID,
    ReplayHarness,
    interaction_payload,
    message_payload,
)
from tests.replay.uitools import (  # noqa: E402
    ADMINISTRATOR,
    BOT,
    GUILD,
    MANAGE,
    MEMBER_ROLE,
    OP_ID,
    PLAIN,
    activate_through_ui,
    assert_all_ephemeral,
    choose,
    click,
    command,
    controls,
    custom_id,
    description,
    embed,
    field,
    field_names,
    forged,
    harness,
    kinds,
    labels,
    panel,
    roles_resolved,
    seed,
    text,
)

pytestmark = [pytest.mark.asyncio, pytest.mark.replay]

OTHER = str(OTHER_GUILD_ID)
OP2_ID = 123456789012345679
ROUTE = "ctx_discord_policy:catch-all"           # the server's member profile is the general one: no route of its own


def route_names(ui) -> set:
    return {r.get("name") for r in ui.config().get("profile_routes") or []}


# ── registration ─────────────────────────────────────────────────────────────────────────────────────


async def test_policy_is_a_guild_command_with_manage_server_default(ui):
    h = await harness(ui)
    try:
        cmd = h.tree.get_command("policy", guild=discord.Object(GUILD_ID))
        assert cmd is not None and h.tree.get_commands() == []          # no global command
        payload = cmd.to_dict(h.tree)
        assert payload["default_member_permissions"] == discord.Permissions(manage_guild=True).value
        assert payload["contexts"] == [0]                                  # guild only
        page = payload["options"][0]
        assert page["name"] == "page" and not page["required"]
        assert [c["value"] for c in page["choices"]] == ["home", "status", "identity", "guidance", "channels",
                                                         "role", "profile", "lanes", "operator_lane", "managers"]
        assert ui.binding.caps.mode == "full"
    finally:
        await h.close()


async def test_a_second_install_on_the_same_client_replaces_the_first(ui):
    h = await harness(ui)
    try:
        first = ui.binding
        listeners = {name: len(h.client.extra_events.get(name, [])) for name in ("on_ready", "on_guild_join",
                                                                                  "on_guild_remove")}
        second = ui.install(h.client)
        assert second is not first and ui.items.binding_for(h.client) is second
        assert {name: len(h.client.extra_events.get(name, [])) for name in listeners} == listeners
        assert [c.name for c in h.tree.get_commands(guild=discord.Object(GUILD_ID))] == ["policy"]
        assert len(h.state._view_store._dynamic_items) == 1
        sent = await command(h, user=OP_ID, perms=PLAIN)                   # the new binding answers
        assert kinds(sent) == [4] and h.task_errors == []
    finally:
        await h.close()


async def test_sync_is_guild_scoped_and_only_on_signature_change(ui, monkeypatch):
    h = await harness(ui)
    try:
        # Offline the real sync reaches the HTTP layer: a guild-scoped bulk overwrite, never a global one.
        result = await ui.binding.sync_guild(GUILD_ID)
        assert result.startswith("failed")
        puts = [r for r in h.requests if r.transport == "http"]
        assert [(r.method, r.path) for r in puts] == [("PUT", "/applications/{application_id}/guilds/{guild_id}/commands")]
        assert puts[0].route_params["guild_id"] == GUILD_ID
        assert [c["name"] for c in puts[0].payload] == ["policy"]
        assert not ui.binding.sync_path.exists()                            # a failed sync is retried later

        calls = []

        async def fake_sync(*, guild=None):
            calls.append(guild.id if guild else None)
            return []

        monkeypatch.setattr(h.tree, "sync", fake_sync)
        assert await ui.binding.sync_guild(GUILD_ID) == "synced"
        assert await ui.binding.sync_guild(GUILD_ID) == "unchanged"
        assert await ui.binding.sync_all() == {GUILD: "unchanged"}
        assert calls == [GUILD_ID]
        stored = json.loads(ui.binding.sync_path.read_text())
        assert stored[BOT][GUILD]["fingerprint"] == ui.binding.fingerprint(GUILD_ID)

        ui.binding.command = ui.binding.command.__class__(
            name="policy", description="changed", callback=ui.binding.command.callback)
        assert await ui.binding.sync_guild(GUILD_ID) == "synced"
        await ui.binding._on_guild_join(discord.Object(OTHER_GUILD_ID))
        assert calls == [GUILD_ID, GUILD_ID, OTHER_GUILD_ID]
        assert h.tree.get_command("policy", guild=discord.Object(OTHER_GUILD_ID)) is not None
        await ui.binding._on_guild_remove(discord.Object(OTHER_GUILD_ID))
        assert h.tree.get_command("policy", guild=discord.Object(OTHER_GUILD_ID)) is None
        assert OTHER not in json.loads(ui.binding.sync_path.read_text())[BOT]
        assert h.tree.get_commands() == []
    finally:
        await h.close()


# ── /policy per role ─────────────────────────────────────────────────────────────────────────────────


async def test_policy_unbound_per_role(ui):
    h = await harness(ui)
    try:
        op = await command(h, user=OP_ID, perms=PLAIN)
        assert kinds(op) == [4]
        assert embed(panel(op))["title"] == "Server policy — Example Guild"
        assert labels(panel(op)) == ["Activate…", "Status"]
        assert field(panel(op), "Members").startswith("not let in by this policy")

        manager = await command(h, user=ADMIN_USER_ID, perms=MANAGE)
        assert labels(panel(manager)) == ["Ask the operator to activate", "Status"]
        assert "Only the bot's operator can activate" in description(panel(manager))
        assert field_names(panel(manager)) == []                           # no host details for managers

        # Administrator plus a role called "Operator": still a manager, never an operator.
        admin = await command(h, user=ADMIN_USER_ID, perms=ADMINISTRATOR)
        assert labels(panel(admin)) == ["Ask the operator to activate", "Status"]

        member = await command(h, user=MEMBER_USER_ID, perms=PLAIN)
        assert kinds(member) == [4]
        assert "Manage Server" in text(member) and "Next step" in text(member)
        assert not member[0].data.get("components") and not member[0].data.get("embeds")
        assert_all_ephemeral(op + manager + admin + member)
        assert ui.raw() == "" and "profile_routes" not in ui.config()       # opening never writes
        assert h.task_errors == []
    finally:
        await h.close()


async def test_a_panel_of_a_server_without_active_settings_opens_the_start_page(ui):
    h = await harness(ui)
    try:
        shown = panel(await command(h, user=OP_ID, perms=PLAIN, page="channels"))
        assert embed(shown)["title"] == "Server policy — Example Guild" and labels(shown) == ["Activate…", "Status"]
        assert field(shown, "Hermes' configuration") == "matches the policy"     # the dry run ran for it
    finally:
        await h.close()


async def test_policy_active_shows_operator_areas_only_to_the_operator(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        op = panel(await command(h, user=OP_ID, perms=PLAIN))
        manager = panel(await command(h, user=ADMIN_USER_ID, perms=MANAGE))
        common = ["Identity", "Guidance"]
        locked = ["🔒 Channels", "🔒 Member role", "🔒 Profiles", "🔒 Member lanes", "🔒 Operator turns",
                  "🔒 Managers"]
        assert labels(op) == common + locked + ["Status", "Pause", "Remove…"]
        assert labels(manager) == common + ["Status"]                       # no pause for managers in 4.0
        assert set(locked) <= set(field_names(op))
        assert field(op, "Members") == "let in" and field(manager, "Members") == "let in"
        assert field(op, "Member role") == f"<@&{MEMBER_ROLE}>"
        assert "`members`" in field(op, "Profiles")
        assert field(op, "Hermes' configuration") == "matches the policy"
        assert not [n for n in field_names(manager) if n.startswith("🔒")]
        assert "Member role" not in field_names(manager) and "Hermes' configuration" not in field_names(manager)
        assert description(op).startswith("**Active.**")
        assert h.task_errors == []
    finally:
        await h.close()


async def test_status_page_full_for_operator_summary_for_manager(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        op = panel(await command(h, user=OP_ID, perms=PLAIN, page="status"))
        manager = panel(await command(h, user=ADMIN_USER_ID, perms=MANAGE, page="status"))
        assert {"Members", "Member role", "Profiles", "Member profile `members`", "Hermes' configuration",
                "Operators", "This interface", "Policy file"} <= set(field_names(op))
        assert field(op, "Member profile `members`") == "passes the member-profile check"
        assert field_names(manager) == ["Policy in this server", "Members"]
        assert "operator sees the details" in description(manager)
        assert labels(op) == labels(manager) == ["Back"]                   # nothing differs: no Apply
    finally:
        await h.close()


async def test_operator_list_unreadable_is_shown_not_treated_as_empty(ui):
    h = await harness(ui)
    try:
        def broken(home, key, default):
            raise RuntimeError("config.yaml could not be read")

        import dsp.config

        dsp.config.set_reader(broken)
        sent = await command(h, user=OP_ID, perms=MANAGE)
        assert labels(panel(sent)) == ["Ask the operator to activate", "Status"]   # nobody is operator now
        assert "operator list can't be read" in description(panel(sent))
        request = await click(h, panel(sent), custom_id(panel(sent), "request"), user=ADMIN_USER_ID, perms=MANAGE)
        assert "can't be read" in text(request) and ui.dms == []
    finally:
        await h.close()


# ── activation in two steps (operator, through dsp.manage) ──────────────────────────────────────────


async def test_operator_activates_in_two_steps(ui):
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        role_page = panel(await click(h, home, custom_id(home, "act"), user=OP_ID, perms=PLAIN))
        assert "member role" in embed(role_page)["title"]
        assert labels(role_page) == ["@everyone", "Cancel"] and controls(role_page)[0]["type"] == 6
        profiles = panel(await choose(h, role_page, custom_id(role_page, "act_role"), [MEMBER_ROLE], user=OP_ID,
                                      perms=PLAIN, component_type=6, resolved=roles_resolved(MEMBER_ROLE)))
        select = [c for c in controls(profiles) if c["type"] == 3][0]
        # 4.1.0: only profiles that pass the check once prepared are offered; never "default"
        assert [o["value"] for o in select["options"]] == ["fresh", "members"]
        descriptions = {o["value"]: o.get("description", "") for o in select["options"]}
        assert descriptions["members"] == "passes the member-profile check"
        assert descriptions["fresh"] == "passes once the plugin prepares it"
        assert field(profiles, "Not offered").startswith("`wide`: plugins.enabled has another_plugin")
        assert "platform_toolsets.discord: [ctx_discord_policy, no_mcp]" in json.dumps(embed(profiles))
        assert ui.raw() == ""                                                # choosing writes nothing

        preview = panel(await choose(h, profiles, custom_id(profiles, "act_prof"), ["members"], user=OP_ID,
                                     perms=PLAIN))
        assert labels(preview) == ["Activate", "Change role…", "Change profile…", "Cancel"]
        assert field(preview, "Member role") == f"<@&{MEMBER_ROLE}>"
        assert "passes the member-profile check" in field(preview, "Member profile")
        lines = field(preview, "Hermes' configuration that is written now")
        assert ROUTE in lines and "allowed_roles" not in lines               # phase A: no member role yet
        assert ui.raw() == "" and "profile_routes" not in ui.config()        # the preview writes nothing

        done = await click(h, preview, custom_id(preview, "act_ok"), user=OP_ID, perms=PLAIN)
        assert kinds(done) == [7]
        after = panel(done)
        assert description(after).startswith("✅ Hermes' configuration has the routes")
        assert "restart the gateway" in description(after)
        assert labels(after)[-2:] == ["Finish activation", "Remove…"]
        guild = ui.guild()
        assert guild["state"] == "pending" and guild["bound_by"] == str(OP_ID)
        assert guild["admission"]["member_role"] == str(MEMBER_ROLE) and guild["profiles"]["members"] == "members"
        assert ROUTE in route_names(ui) and ui.allowed_roles() == []
        assert ui.config()["discord"]["group_allow_admin_from"] == [str(OP_ID)]

        early = await click(h, after, custom_id(after, "fin"), user=OP_ID, perms=PLAIN)
        assert description(panel(early)).startswith("⚠️ Members are not let in yet:")
        assert "restart the gateway" in description(panel(early)) and ui.allowed_roles() == []

        ui.world.restart()
        finished = await click(h, panel(early), custom_id(panel(early), "fin"), user=OP_ID, perms=PLAIN)
        assert description(panel(finished)).startswith(f"✅ Members with <@&{MEMBER_ROLE}> are let in.")
        assert ui.state() == "active" and ui.allowed_roles() == [str(MEMBER_ROLE)]
        assert "Finish activation" not in labels(panel(finished))
        assert_all_ephemeral(done + early + finished)
        assert h.task_errors == []
    finally:
        await h.close()


async def test_activation_for_everyone_prepares_a_fresh_profile(ui):
    h = await harness(ui)
    try:
        after = await activate_through_ui(h, role="everyone", profile="fresh")
        assert description(after).startswith("✅")
        assert ui.guild()["admission"]["member_role"] == GUILD                # @everyone is the server's id
        fresh = ui.config("fresh")
        assert fresh["platform_toolsets"]["discord"] == ["ctx_discord_policy", "no_mcp"]
        assert fresh["gateway"] == {"strict": True, "trust_recent_files": False}
        ui.world.restart()
        await click(h, after, custom_id(after, "fin"), user=OP_ID, perms=PLAIN)
        assert ui.allowed_roles() == [GUILD]
    finally:
        await h.close()


async def test_a_profile_that_stays_wide_is_refused_before_anything_is_written(ui):
    h = await harness(ui)
    try:
        before = ui.snapshot()
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        page = panel(await click(h, home, custom_id(home, "act"), user=OP_ID, perms=PLAIN))
        page = panel(await click(h, page, custom_id(page, "act_all"), user=OP_ID, perms=PLAIN))
        preview = panel(await choose(h, page, custom_id(page, "act_prof"), ["wide"], user=OP_ID, perms=PLAIN))
        assert "Activate" not in labels(preview)
        assert "another_plugin" in field(preview, "Can't activate")
        assert ui.snapshot() == before
    finally:
        await h.close()


async def test_without_a_profile_that_can_be_chosen_the_activation_says_what_to_do(ui):
    for name in ("fresh", "members"):
        ui.world.make_profile(name, {"plugins": {"enabled": ["another_plugin"]}})
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        page = panel(await click(h, home, custom_id(home, "act"), user=OP_ID, perms=PLAIN))
        page = panel(await click(h, page, custom_id(page, "act_all"), user=OP_ID, perms=PLAIN))
        assert not [c for c in controls(page) if c["type"] == 3]              # nothing to choose from
        assert "No profile passes the member-profile check once prepared" in field(page, "No profile to choose")
        assert "hermes ctx-discord-policy check-profile <name>" in field(page, "No profile to choose")
        assert field(page, "Not offered").count("plugins.enabled has another_plugin") == 3
    finally:
        await h.close()


async def test_a_package_managed_hermes_is_refused_at_the_click_and_nothing_is_written(ui):
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        page = panel(await click(h, home, custom_id(home, "act"), user=OP_ID, perms=PLAIN))
        page = panel(await click(h, page, custom_id(page, "act_all"), user=OP_ID, perms=PLAIN))
        preview = panel(await choose(h, page, custom_id(page, "act_prof"), ["members"], user=OP_ID, perms=PLAIN))
        before = ui.snapshot()
        ui.world.managed = "a package manager"                               # after the preview was shown
        sent = await click(h, preview, custom_id(preview, "act_ok"), user=OP_ID, perms=PLAIN)
        shown = panel(sent)
        assert description(shown).startswith("⚠️ Nothing was changed: this Hermes is managed by a package manager")
        assert ui.snapshot() == before and ui.state() == "unbound"
        assert labels(shown) == ["Activate…", "Status"]                      # the page shows what holds now
        assert h.task_errors == []
    finally:
        await h.close()


async def test_a_failed_configuration_write_shows_the_state_that_holds_now(ui):
    h = await harness(ui)
    try:
        ui.world.fail_write = {"default"}
        after = await activate_through_ui(h)
        assert description(after).startswith("⚠️ Not done: Hermes' configuration can't be read or written")
        assert "what the policy file and Hermes' configuration hold now" in description(after)
        assert "profile_routes" not in ui.config()                           # nothing of the plugin in it
        assert ui.state() == "pending"                                       # the wish is recorded …
        assert "Finish activation" in labels(after)                          # … and shown as such
        assert "entries differ" in field(after, "Hermes' configuration") or \
            "could not be checked" in field(after, "Hermes' configuration")
        assert h.task_errors == []
    finally:
        await h.close()


async def test_an_activation_whose_member_profile_cannot_be_written_does_not_claim_its_routes(ui):
    """#738 point 8 (the review bot on #737): since 4.2.5 a member profile whose write fails leaves the run going (the
    removals are written) without the route into it; the activation said "Hermes' configuration has the routes of this
    server" all the same. It says now that they are not written yet, and what to do. Red on 4.2.8: the success text."""
    h = await harness(ui)
    try:
        ui.world.fail_write = {"fresh"}
        after = await activate_through_ui(h, role="everyone", profile="fresh")
        assert not description(after).startswith("✅"), description(after)
        assert "does not have its routes yet" in description(after), description(after)
        assert "fresh" in description(after) and ROUTE not in route_names(ui)
        assert ui.state() == "pending"
        assert h.task_errors == []
    finally:
        await h.close()


async def test_an_environment_override_keeps_members_out_with_the_reason(ui):
    ui.world.env["DISCORD_ALLOWED_ROLES"] = "1"
    h = await harness(ui)
    try:
        after = await activate_through_ui(h)
        ui.world.restart()
        finished = panel(await click(h, after, custom_id(after, "fin"), user=OP_ID, perms=PLAIN))
        assert "DISCORD_ALLOWED_ROLES is set in the environment" in description(finished)
        assert ui.allowed_roles() == []
    finally:
        await h.close()


# ── protection: nothing but an operator's click changes Hermes' configuration ───────────────────────


CONFIG_ACTIONS = [
    ("act", ""), ("act_role", "0123456789"), ("act_all", "0123456789"), ("act_prof", "0123456789"),
    ("act_pp", "0123456789.1"), ("act_chrole", "0123456789"), ("act_chprof", "0123456789"),
    ("act_ok", "0123456789"), ("fin", ""), ("pause", ""), ("resume", ""), ("rm", ""), ("rm_ok", ""),
    ("rm_purge", ""), ("cfg_apply", ""), ("ch_set", "ambient"), ("ch_set", "excluded"), ("rl_set", ""),
    ("rl_all", ""), ("pf_pick", "m.0"), ("pf_pick", "g.0"), ("pf_set", "m"), ("pf_set", "o"), ("pf_set", "g"),
]


@pytest.mark.parametrize(("action", "arg"), CONFIG_ACTIONS, ids=[f"{a}-{b}" for a, b in CONFIG_ACTIONS])
@pytest.mark.parametrize(("user", "perms", "roles", "refusal"), [
    (ADMIN_USER_ID, MANAGE, (), "Only the bot's operator"),
    (ADMIN_USER_ID, ADMINISTRATOR, (ADMIN_ROLE_ID,), "Only the bot's operator"),
    (MEMBER_USER_ID, PLAIN, (), "Manage Server"),
], ids=["manager", "administrator", "member"])
async def test_no_configuration_action_for_anyone_but_an_operator(ui, action, arg, user, perms, roles, refusal):
    ui.activate_directly()
    h = await harness(ui)
    try:
        before = ui.snapshot()
        cid = ui.items.encode(GUILD, action, arg, ui.guild()["rev"])          # the current revision
        sent = await click(h, forged(cid), cid, user=user, perms=perms, roles=roles)
        assert kinds(sent) == [4]
        assert refusal in text(sent) and "Next step" in text(sent)
        assert ui.snapshot() == before
        assert_all_ephemeral(sent)
    finally:
        await h.close()


async def test_an_operators_own_controls_replayed_by_a_manager_change_nothing(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        rm = panel(await click(h, home, custom_id(home, "rm"), user=OP_ID, perms=PLAIN))
        before = ui.snapshot()
        for page, action in ((home, "pause"), (rm, "rm_ok"), (rm, "rm_purge")):
            sent = await click(h, page, custom_id(page, action), user=ADMIN_USER_ID, perms=ADMINISTRATOR,
                               roles=[ADMIN_ROLE_ID])
            assert "Only the bot's operator" in text(sent)
        assert ui.snapshot() == before and ui.state() == "active"
    finally:
        await h.close()


async def test_an_activation_started_by_an_operator_is_not_completed_by_a_manager(ui):
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        page = panel(await click(h, home, custom_id(home, "act"), user=OP_ID, perms=PLAIN))
        page = panel(await click(h, page, custom_id(page, "act_all"), user=OP_ID, perms=PLAIN))
        preview = panel(await choose(h, page, custom_id(page, "act_prof"), ["members"], user=OP_ID, perms=PLAIN))
        before = ui.snapshot()
        manager = await click(h, preview, custom_id(preview, "act_ok"), user=ADMIN_USER_ID, perms=MANAGE)
        assert "Only the bot's operator can activate" in text(manager)
        ui.settings["operators"] = [str(OP_ID), str(OP2_ID)]                 # another operator: not their draft
        other = await click(h, preview, custom_id(preview, "act_ok"), user=OP2_ID, perms=PLAIN)
        assert "started too long ago or by someone else" in description(panel(other))
        assert ui.snapshot() == before
    finally:
        await h.close()


async def test_a_changed_revision_is_refused_and_nothing_is_written(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        ui.ops.update_fields(ui.store, BOT, GUILD, {"identity.bot_name": "Nova"}, by=str(ADMIN_USER_ID))
        before = ui.snapshot()
        for action in ("pause", "rm"):
            sent = await click(h, home, custom_id(home, action), user=OP_ID, perms=PLAIN)
            shown = panel(sent)
            assert description(shown).startswith(f"⚠️ Not saved: <@{ADMIN_USER_ID}> changed this server's settings")
            assert ui.items.parse(custom_id(shown, "pause")).rev == ui.guild()["rev"]   # the fresh panel works
        assert ui.snapshot() == before and ui.state() == "active"
    finally:
        await h.close()


async def test_an_old_control_cannot_be_used_twice(ui):
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        page = panel(await click(h, home, custom_id(home, "act"), user=OP_ID, perms=PLAIN))
        page = panel(await click(h, page, custom_id(page, "act_all"), user=OP_ID, perms=PLAIN))
        preview = panel(await choose(h, page, custom_id(page, "act_prof"), ["members"], user=OP_ID, perms=PLAIN))
        after = panel(await click(h, preview, custom_id(preview, "act_ok"), user=OP_ID, perms=PLAIN))
        ui.world.restart()
        await click(h, after, custom_id(after, "fin"), user=OP_ID, perms=PLAIN)
        current = panel(await command(h, user=OP_ID, perms=PLAIN))
        paused = panel(await click(h, current, custom_id(current, "pause"), user=OP_ID, perms=PLAIN))
        assert ui.state() == "paused"
        before = ui.snapshot()
        for page_, action in ((preview, "act_ok"), (after, "fin"), (current, "pause")):
            sent = await click(h, page_, custom_id(page_, action), user=OP_ID, perms=PLAIN)
            assert description(panel(sent)).startswith("⚠️ Not saved:"), action
        assert ui.snapshot() == before and ui.state() == "paused"
        assert "Resume" in labels(paused)
    finally:
        await h.close()


@pytest.mark.parametrize(("cid", "message"), [
    (f"dsp:2:{GUILD}:zz_unknown::0", "not known to this version"),
    (f"dsp:1:{GUILD}:pause::1", "outdated panel"),                           # a 3.x control
    (f"dsp:1:{GUILD}:activate_ok::0", "outdated panel"),
    (f"dsp:2:{GUILD}:pause:x:1:extra", "outdated panel"),
    (f"dsp:2:{GUILD}:Pause::1", "outdated panel"),
    ("dsp:2:../../etc:pause::1", "outdated panel"),
    (f"dsp:2:{GUILD}:nav:nopage:0", "not known"),
], ids=["unknown-action", "3x-pause", "3x-activate", "extra-field", "bad-action", "bad-guild", "unknown-page"])
async def test_malformed_old_or_unknown_custom_ids_are_answered_and_change_nothing(ui, cid, message):
    ui.activate_directly()
    h = await harness(ui)
    try:
        before = ui.snapshot()
        sent = await click(h, forged(cid), cid, user=OP_ID, perms=PLAIN)
        assert kinds(sent) == [4] and message in text(sent)
        assert_all_ephemeral(sent)
        assert ui.snapshot() == before
    finally:
        await h.close()


async def test_custom_id_of_another_server_changes_nothing(ui):
    ui.activate_directly()
    ui.activate_directly(OTHER)
    h = await harness(ui)
    try:
        before = ui.snapshot()
        for action in ("pause", "rm_ok", "rm_purge", "fin"):
            cid = ui.items.encode(OTHER, action, "", ui.guild(OTHER)["rev"])
            sent = await click(h, forged(cid), cid, user=OP_ID, perms=PLAIN)   # clicked in GUILD
            assert "different server" in text(sent)
        assert ui.snapshot() == before
    finally:
        await h.close()


async def test_operator_removed_from_config_is_refused_on_the_next_click(ui):
    """Rights are checked on every interaction, not when the panel was opened."""
    ui.activate_directly()
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        before = ui.snapshot()
        ui.settings["operators"] = []
        sent = await click(h, home, custom_id(home, "pause"), user=OP_ID, perms=PLAIN)
        assert kinds(sent) == [4] and "Manage Server" in text(sent)
        assert ui.snapshot() == before
    finally:
        await h.close()


async def test_custom_ids_stay_within_discord_limits(ui):
    longest = ui.items.encode("9" * 20, "a" * 16, "b" * 32, 10 ** 12 - 1)
    assert len(longest) <= 100
    ui.activate_directly()
    h = await harness(ui)
    try:
        for user, perms in ((OP_ID, PLAIN), (ADMIN_USER_ID, MANAGE)):
            for c in controls(panel(await command(h, user=user, perms=perms))):
                assert len(c["custom_id"]) <= 100 and ui.items.parse(c["custom_id"]).guild == GUILD
    finally:
        await h.close()


# ── pause, resume, remove (operator, through dsp.manage) ────────────────────────────────────────────


async def test_operator_pauses_resumes_and_removes(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        paused = panel(await click(h, home, custom_id(home, "pause"), user=OP_ID, perms=PLAIN))
        assert description(paused).startswith("⏸️ Paused.")
        assert ui.state() == "paused" and ui.allowed_roles() == [] and ROUTE in route_names(ui)
        resumed = panel(await click(h, paused, custom_id(paused, "resume"), user=OP_ID, perms=PLAIN))
        assert description(resumed).startswith(f"▶️ Resumed. ✅ Members with <@&{MEMBER_ROLE}> are let in.")
        assert ui.state() == "active" and ui.allowed_roles() == [str(MEMBER_ROLE)]
        confirm = panel(await click(h, resumed, custom_id(resumed, "rm"), user=OP_ID, perms=PLAIN))
        assert labels(confirm) == ["Remove", "Remove and delete settings", "Cancel"]
        removed = panel(await click(h, confirm, custom_id(confirm, "rm_ok"), user=OP_ID, perms=PLAIN))
        assert description(removed).startswith("Removed. The settings are kept")
        assert ui.state() == "unbound" and ui.guild() is not None
        assert ui.allowed_roles() == [] and not route_names(ui) & {ROUTE}
        assert labels(removed) == ["Activate…", "Delete settings…", "Status"]
        confirm = panel(await click(h, removed, custom_id(removed, "rm"), user=OP_ID, perms=PLAIN))
        assert labels(confirm) == ["Delete settings", "Cancel"]
        deleted = panel(await click(h, confirm, custom_id(confirm, "rm_purge"), user=OP_ID, perms=PLAIN))
        assert description(deleted).startswith("Removed and settings deleted.") and ui.guild() is None
        assert h.task_errors == []
    finally:
        await h.close()


async def test_status_offers_to_apply_what_differs(ui):
    ui.activate_directly()
    ui.settings["operators"] = [str(OP_ID), str(OP2_ID)]                     # a second operator, not yet written
    h = await harness(ui)
    try:
        status = panel(await command(h, user=OP_ID, perms=PLAIN, page="status"))
        assert "entries differ" in field(status, "Hermes' configuration")
        assert str(OP2_ID) in field(status, "Entries that differ")
        assert labels(status) == ["Apply configuration", "Back"]
        manager = panel(await command(h, user=ADMIN_USER_ID, perms=MANAGE, page="status"))
        assert labels(manager) == ["Back"]
        done = panel(await click(h, status, custom_id(status, "cfg_apply"), user=OP_ID, perms=PLAIN))
        assert description(done).startswith("✅ Hermes' configuration written")
        assert str(OP2_ID) in ui.config()["discord"]["allow_admin_from"]
        assert labels(done) == ["Back"]
    finally:
        await h.close()


# ── activation requests (server managers) ────────────────────────────────────────────────────────────


async def test_manager_asks_the_operator_throttled(ui):
    h = await harness(ui)
    try:
        home = panel(await command(h, user=ADMIN_USER_ID, perms=MANAGE))
        cid = custom_id(home, "request")
        first = await click(h, home, cid, user=ADMIN_USER_ID, perms=MANAGE)
        assert first[0].callback_type == 5 and first[0].data["flags"] & 64           # deferred, thinking
        assert text(first).startswith("✅ Request sent")
        assert ui.dms == [(str(OP_ID), ui.dms[0][1])]
        assert f"<@{ADMIN_USER_ID}>" in ui.dms[0][1] and "Example Guild" in ui.dms[0][1]
        assert f"(id {GUILD})" in ui.dms[0][1] and "hermes ctx-discord-policy activate" in ui.dms[0][1]
        second = await click(h, home, cid, user=ADMIN_USER_ID, perms=MANAGE)
        assert "already asked" in text(second) and len(ui.dms) == 1
        assert_all_ephemeral(first + second)
        assert ui.raw() == ""                                               # no policy change
    finally:
        await h.close()


async def test_request_through_discord_dm_failure_releases_the_slot(ui):
    h = await harness(ui)
    try:
        ui.binding.notifier = None                                          # the real direct-message path
        home = panel(await command(h, user=ADMIN_USER_ID, perms=MANAGE))
        sent = await click(h, home, custom_id(home, "request"), user=ADMIN_USER_ID, perms=MANAGE)
        attempts = [r for r in sent if r.transport == "http"]
        assert attempts and attempts[0].path == "/users/{user_id}" and str(OP_ID) in attempts[0].url
        assert "could not be delivered" in text(sent)
        assert ui.binding.requests.claim(BOT, GUILD)[0]                     # slot was released
    finally:
        await h.close()


async def test_request_refused_for_operator_and_member_and_without_operators(ui):
    h = await harness(ui)
    try:
        cid = ui.items.encode(GUILD, "request", "", 0)
        op = await click(h, forged(cid), cid, user=OP_ID, perms=PLAIN)
        assert "activate the policy directly" in text(op)
        member = await click(h, forged(cid), cid, user=MEMBER_USER_ID, perms=PLAIN)
        assert "Manage Server" in text(member)
        ui.settings["operators"] = []
        none = await click(h, forged(cid), cid, user=ADMIN_USER_ID, perms=MANAGE)
        assert "no operator yet" in text(none)
        ui.settings.update(operators=[str(OP_ID)], notify_operators=False)
        off = await click(h, forged(cid), cid, user=ADMIN_USER_ID, perms=MANAGE)
        assert "does not take activation requests" in text(off)
        assert ui.dms == []
        assert_all_ephemeral(op + member + none + off)
    finally:
        await h.close()


# ── persistence across a restart, the non-persistent fallback, slow actions ─────────────────────────


async def test_controls_survive_a_restart(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
    finally:
        await h.close()
    cid = custom_id(home, "pause")

    restarted = ReplayHarness()                       # a new process: fresh client, nothing in memory
    await restarted.start()
    try:
        seed(restarted)
        assert await click(restarted, home, cid, user=OP_ID, perms=PLAIN) == []      # not installed yet
        ui.install(restarted.client)
        sent = await click(restarted, home, cid, user=OP_ID, perms=PLAIN)
        assert kinds(sent) == [7] and ui.state() == "paused"
        assert restarted.task_errors == []
    finally:
        await restarted.close()


async def test_views_strategy_without_dynamic_items(ui):
    ui.activate_directly()
    h = await harness(ui, mode="views")
    try:
        assert ui.binding.persistent is False
        assert not h.state._view_store._dynamic_items                    # nothing persistent registered
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        stored = [mid for mid, info in h.state._view_store._views.items() if mid is not None and info]
        assert len(stored) == 1                                           # a live view with a timeout
        view = h.state._view_store._synced_message_views[stored[0]]
        assert view.timeout == ui.panels.VIEW_TIMEOUT
        message = message_payload(home["components"], message_id=stored[0], flags=64)
        data = {"custom_id": custom_id(home, "pause"), "component_type": 2}
        sent = await h.replay(interaction_payload(3, data, message=message, user_id=OP_ID, permissions=PLAIN))
        assert kinds(sent) == [7] and ui.state() == "paused"
    finally:
        await h.close()


async def test_slow_action_is_deferred_and_then_updates_the_panel(ui, monkeypatch):
    import time as _time

    ui.activate_directly()
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        real = ui.manage.pause

        def slow(*args, **kwargs):
            _time.sleep(0.3)                       # e.g. the CLI holds the configuration lock
            return real(*args, **kwargs)

        monkeypatch.setattr(ui.manage, "pause", slow)
        monkeypatch.setattr(ui.panels, "DEFER_AFTER", 0.05)
        sent = await click(h, home, custom_id(home, "pause"), user=OP_ID, perms=PLAIN)
        assert sent[0].callback_type == 6                                   # acknowledged in time
        assert (sent[-1].method, sent[-1].path) == ("PATCH", "/webhooks/{webhook_id}/{webhook_token}/messages/@original")
        assert sent[-1].payload["embeds"][0]["description"].startswith("⏸️ Paused.")
        assert ui.state() == "paused" and h.task_errors == []
    finally:
        await h.close()


async def test_failed_install_leaves_nothing_behind(ui, monkeypatch):
    h = ReplayHarness()
    await h.start()
    try:
        seed(h)

        def broken(*items):
            raise RuntimeError("synthetic failure")

        monkeypatch.setattr(h.client, "add_dynamic_items", broken)
        assert ui.install(h.client) is None
        assert ui.items.binding_for(h.client) is None
        assert h.tree.get_command("policy", guild=discord.Object(GUILD_ID)) is None
        assert not any(h.client.extra_events.get(name) for name in ("on_ready", "on_guild_join", "on_guild_remove"))
        assert await command(h, user=OP_ID, perms=PLAIN) == []
    finally:
        await h.close()


async def test_an_interface_switched_off_says_why_and_leaves_no_binding(ui, caplog):
    h = await harness(ui)
    try:
        caplog.set_level("WARNING", logger="ctx_discord_policy")
        assert ui.items.binding_for(h.client) is ui.binding
        assert ui.commands.install(h.client, BOT, ui.root, mode="off", schedule=False) is None
        assert "/policy is off: off (forced)" in caplog.text
        assert ui.items.binding_for(h.client) is None                      # the previous binding is gone
        assert h.tree.get_command("policy", guild=discord.Object(GUILD_ID)) is None
        assert await command(h, user=OP_ID, perms=PLAIN) == []
    finally:
        await h.close()


# ── the dispatcher refuses before any handler runs (independent of the write paths) ─────────────────


async def test_dispatcher_checks_rights_and_revision_before_any_handler(ui):
    ui.activate_directly()
    panels, modals = ui.panels, ui.modals
    calls = []

    @panels.action("zz_probe", "managers", mutates=True)
    async def probe(ctx):
        calls.append(("click", ctx.actor.role))
        await ctx.say("probe ran")

    @panels.modal_action("m_zz_probe", "managers")
    async def probe_form(ctx, values):
        calls.append(("form", ctx.actor.role, values))
        await ctx.say("probe form ran")

    h = await harness(ui)
    try:
        rev = ui.guild()["rev"]
        cid = ui.items.encode(GUILD, "zz_probe", "", rev)
        refused = await click(h, forged(cid), cid, user=ADMIN_USER_ID, perms=MANAGE)
        assert "Only the bot's operator" in text(refused) and calls == []
        stale = ui.items.encode(GUILD, "zz_probe", "", rev - 1)
        await click(h, forged(stale), stale, user=OP_ID, perms=PLAIN)
        assert calls == []                                                   # a stale revision never runs it
        await click(h, forged(cid), cid, user=OP_ID, perms=PLAIN)
        assert calls == [("click", "operator")]

        spec = modals.ModalSpec("m_zz_probe", "Probe", [modals.Field("text", "text", "Text")])
        for opener, perms_, expected in ((str(ADMIN_USER_ID), MANAGE, None), (str(OP_ID), PLAIN, "form")):
            form = modals.build(discord, spec, guild_id=GUILD, rev=rev, opener_id=opener, modern=True)
            h.state.store_view(form)
            data = {"custom_id": form.custom_id, "components": [
                {"type": 18, "id": 1, "component": {"type": 4, "id": 2, "custom_id": "text", "value": "x"}}]}
            sent = await h.replay(interaction_payload(5, data, user_id=int(opener), permissions=perms_))
            assert_all_ephemeral(sent)
            if expected is None:
                assert "Only the bot's operator" in text(sent)
        assert calls == [("click", "operator"), ("form", "operator", {"text": "x"})]
    finally:
        panels.ACTIONS.pop("zz_probe", None)
        panels.MODAL_ACTIONS.pop("m_zz_probe", None)
        await h.close()


@pytest.mark.parametrize(("damage", "message"), [
    ("corrupt", "policy file on the host is damaged"),
    ("newer", "written by a newer version"),
], ids=["corrupt", "newer-schema"])
async def test_damaged_or_newer_store_is_shown_and_never_written(ui, damage, message):
    ui.activate_directly()
    h = await harness(ui)
    try:
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        raw = json.loads(ui.raw())
        if damage == "corrupt":
            raw["bots"][BOT]["guilds"][GUILD]["state"] = "sleeping"
        else:
            raw["schema"] = 99
        ui.store.path.write_text(json.dumps(raw))
        before = ui.snapshot()
        shown = panel(await command(h, user=OP_ID, perms=PLAIN))
        assert message in description(shown) and labels(shown) == ["Status"]
        sent = await click(h, home, custom_id(home, "pause"), user=OP_ID, perms=PLAIN)
        assert kinds(sent) == [4] and "can't be changed right now" in text(sent)
        assert ui.snapshot() == before
    finally:
        await h.close()


async def test_every_discord_write_records_its_origin(ui):
    """Lifecycle and settings writes made in /policy all carry ``via = "discord"`` in the audit."""
    h = await harness(ui)
    try:
        after = await activate_through_ui(h)
        ui.world.restart()
        await click(h, after, custom_id(after, "fin"), user=OP_ID, perms=PLAIN)
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        await click(h, home, custom_id(home, "pause"), user=OP_ID, perms=PLAIN)
        assert ui.state() == "paused"
        audit = ui.audit()
        assert {"created", "state", "admission.member_role", "profiles.members"} <= {a["field"] for a in audit}
        assert [a for a in audit if a.get("via") != "discord"] == []
    finally:
        await h.close()


async def test_the_settings_path_refuses_what_changes_hermes_configuration(ui):
    """``Ctx.write`` (the policy-file path) never writes a setting Hermes' configuration carries, even for an
    operator: those go through dsp.manage only."""
    ui.activate_directly()
    panels = ui.panels
    results = []

    @panels.action("zz_bypass", "channels", mutates=True)
    async def bypass(ctx):
        results.append(await ctx.write("channels", {"conversation.ambient_channels": ["444444444444444446"]},
                                       expected_rev=ctx.ref.rev, page="home"))

    h = await harness(ui)
    try:
        before = ui.snapshot()
        cid = ui.items.encode(GUILD, "zz_bypass", "", ui.guild()["rev"])
        sent = await click(h, forged(cid), cid, user=OP_ID, perms=PLAIN)
        assert results == [False] and "changes Hermes' configuration" in text(sent)
        assert ui.snapshot() == before
    finally:
        panels.ACTIONS.pop("zz_bypass", None)
        await h.close()
