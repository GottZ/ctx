"""The settings panels of /policy (4.0), replayed through discord.py's real dispatch, per role.

Panels whose settings Hermes' configuration carries (channels, member role, profiles) are operator-only and
write through ``dsp.manage``; the panels of the policy file only (identity, guidance; member lanes, operator
turns, managers for operators) write through ``dsp.store.ops`` and never touch Hermes' configuration.
"""

from __future__ import annotations

import json

import pytest

discord = pytest.importorskip("discord")

from tests.replay.harness import (  # noqa: E402
    ADMIN_USER_ID,
    GUILD_ID,
    MEMBER_USER_ID,
    interaction_payload,
)
from tests.replay.uitools import (  # noqa: E402
    AUDIT_CHANNEL,
    BOT,
    EPHEMERAL,
    FOREIGN_CHANNEL,
    FOREIGN_ROLE,
    GUILD,
    MANAGE,
    MEMBER_ROLE,
    OP_ID,
    OTHER_CHANNEL,
    OTHER_ROLE,
    PLAIN,
    PUBLIC_CHANNEL,
    QUIET_CHANNEL,
    assert_all_ephemeral,
    channels_resolved,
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
    modal_submit,
    open_panel,
    panel,
    roles_resolved,
    text,
)

pytestmark = [pytest.mark.asyncio, pytest.mark.replay]


def select_of(page, kind):
    return [c for c in controls(page) if c["type"] == kind]


# ── visibility per role ──────────────────────────────────────────────────────────────────────────────


@pytest.mark.parametrize("key", ["channels", "role", "profile", "lanes", "operator_lane", "managers"])
async def test_operator_only_panels_are_hidden_from_and_refused_to_managers(ui, key):
    ui.activate_directly()
    h = await harness(ui)
    try:
        home = panel(await command(h, user=ADMIN_USER_ID, perms=MANAGE))
        assert not [c for c in controls(home) if f":nav:{key}:" in c.get("custom_id", "")]
        cid = ui.items.encode(GUILD, "nav", key, ui.guild()["rev"])
        sent = await click(h, forged(cid), cid, user=ADMIN_USER_ID, perms=MANAGE)
        assert "Only the bot's operator" in text(sent)
        direct = await command(h, user=ADMIN_USER_ID, perms=MANAGE, page=key)
        assert "Only the bot's operator" in text(direct)
        page = await open_panel(h, key)                                       # the operator gets it
        assert embed(page)["title"]
        assert_all_ephemeral(sent + direct)
    finally:
        await h.close()


@pytest.mark.parametrize(("action", "arg"), [
    ("ln_history", "off"), ("ln_links", "off"), ("ln_limit", ""), ("ol_links", "on"), ("ol_guidance", "on"),
    ("ol_guidance_ask", ""), ("mg_mode", ""), ("mg_roles", ""), ("mg_audit", ""),
])
async def test_managers_cannot_change_operator_settings(ui, action, arg):
    ui.activate_directly()
    h = await harness(ui)
    try:
        before = ui.snapshot()
        cid = ui.items.encode(GUILD, action, arg, ui.guild()["rev"])
        sent = await click(h, forged(cid), cid, user=ADMIN_USER_ID, perms=MANAGE)
        assert kinds(sent) == [4]
        assert "Only the bot's operator" in text(sent) and "Next step" in text(sent)
        assert ui.snapshot() == before
    finally:
        await h.close()


@pytest.mark.parametrize(("action", "arg"), [("id_edit", ""), ("id_reset", ""), ("gd_edit", ""),
                                             ("gd_reset_ok", ""), ("gd_restore", "a" * 32)])
async def test_members_cannot_change_manager_settings(ui, action, arg):
    ui.activate_directly()
    h = await harness(ui)
    try:
        before = ui.snapshot()
        cid = ui.items.encode(GUILD, action, arg, ui.guild()["rev"])
        sent = await click(h, forged(cid), cid, user=MEMBER_USER_ID, perms=PLAIN)
        assert "Manage Server" in text(sent) and ui.snapshot() == before
    finally:
        await h.close()


# ── identity (policy file only) ──────────────────────────────────────────────────────────────────────


async def test_identity_form_saves_the_policy_file_only(ui):
    """A server manager sets the bot's name and reply language (policy file only). Wake words become Hermes'
    mention patterns, so they are not in the manager's form, and a forged click on the operator's control is
    refused."""
    ui.activate_directly()
    ui.ops.update_fields(ui.store, BOT, GUILD, {"identity.wake_names": ["lamp"]}, by="cli")
    h = await harness(ui)
    try:
        page = await open_panel(h, "identity", user=ADMIN_USER_ID, perms=MANAGE)
        assert "this Hermes does not yet" in field(page, "Wake words")       # no mention patterns here
        assert labels(page) == ["Edit…", "Reset to defaults", "Back"]
        opened = await click(h, page, custom_id(page, "id_edit"), user=ADMIN_USER_ID, perms=MANAGE)
        assert kinds(opened) == [9] and len(opened[0].data["title"]) <= 45
        assert [row["component"]["custom_id"] for row in opened[0].data["components"]] == ["bot_name", "language"]
        configs = ui.snapshot()[1:]
        values = {"bot_name": "Nova", "language": "German"}
        saved = await h.replay(modal_submit(opened[0], values, page=page, user=ADMIN_USER_ID, perms=MANAGE))
        assert kinds(saved) == [7]
        guild = ui.guild()
        assert guild["identity"] == {"bot_name": "Nova", "wake_names": ["lamp"]}
        assert guild["conversation"]["language"] == "German"
        assert ui.snapshot()[1:] == configs                                   # Hermes' configuration untouched

        before = ui.raw()
        cid = ui.items.encode(GUILD, "id_wake", "", ui.guild()["rev"])
        forged_wake = await click(h, forged(cid), cid, user=ADMIN_USER_ID, perms=MANAGE)
        assert "Only the bot's operator" in text(forged_wake) and ui.raw() == before
        reset = await click(h, panel(saved), custom_id(panel(saved), "id_reset"), user=ADMIN_USER_ID, perms=MANAGE)
        assert ui.guild()["identity"] == {"bot_name": "", "wake_names": ["lamp"]}   # the operator's words stay
        assert_all_ephemeral(saved + forged_wake + reset)
    finally:
        await h.close()


async def test_wake_words_are_an_operators_action_through_dsp_manage(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "identity")
        assert labels(page) == ["Edit…", "Wake words…", "Reset to defaults", "Back"]
        opened = await click(h, page, custom_id(page, "id_wake"), user=OP_ID, perms=PLAIN)
        assert kinds(opened) == [9] and len(opened[0].data["title"]) <= 45
        assert [row["component"]["custom_id"] for row in opened[0].data["components"]] == ["wake_names"]
        saved = await h.replay(modal_submit(opened[0], {"wake_names": "nova, nov, nova"}, page=page, user=OP_ID,
                                            perms=PLAIN))
        assert kinds(saved) == [7] and description(panel(saved)).startswith("✅ Wake words saved.")
        assert ui.guild()["identity"]["wake_names"] == ["nova", "nov"]

        opened = await click(h, panel(saved), custom_id(panel(saved), "id_wake"), user=OP_ID, perms=PLAIN)
        before = ui.raw()
        too_many = await h.replay(modal_submit(opened[0], {"wake_names": "a,b,c,d,e,f"}, page=panel(saved),
                                               user=OP_ID, perms=PLAIN))
        assert kinds(too_many) == [7] and "Nothing was changed" in description(panel(too_many))
        assert "at most 5" in description(panel(too_many)) and ui.raw() == before
        assert_all_ephemeral(saved + too_many)
        assert h.task_errors == []
    finally:
        await h.close()


async def test_wake_word_note_follows_hermes(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        import dataclasses

        ui.binding.hermes_caps = dataclasses.replace(ui.binding.hermes_caps, mention_patterns=True)
        page = await open_panel(h, "identity", user=ADMIN_USER_ID, perms=MANAGE)
        assert "written into its configuration when an operator sets them" in field(page, "Wake words")
    finally:
        await h.close()


# ── channels (operators, Hermes' configuration) ─────────────────────────────────────────────────────


async def test_channels_are_written_into_hermes_configuration(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "channels")
        selects = select_of(page, 8)
        assert len(selects) == 2 and all(s["max_values"] == 25 and s["min_values"] == 0 for s in selects)
        assert "Hermes answers every message there" in field(page, "In a conversation channel")
        saved = await choose(h, page, custom_id(page, "ch_set", "ambient"), [OTHER_CHANNEL], user=OP_ID, perms=PLAIN,
                             component_type=8, resolved=channels_resolved(OTHER_CHANNEL))
        assert kinds(saved) == [7] and description(panel(saved)).startswith("✅ Conversation channels:")
        assert ui.guild()["conversation"]["ambient_channels"] == [str(OTHER_CHANNEL)]
        assert ui.config()["discord"]["free_response_channels"] == [str(OTHER_CHANNEL)]
        quiet = await choose(h, panel(saved), custom_id(panel(saved), "ch_set", "excluded"), [QUIET_CHANNEL],
                             user=OP_ID, perms=PLAIN, component_type=8, resolved=channels_resolved(QUIET_CHANNEL))
        assert ui.config()["discord"]["ignored_channels"] == [str(QUIET_CHANNEL)]
        before = ui.snapshot()
        both = await choose(h, panel(quiet), custom_id(panel(quiet), "ch_set", "excluded"), [OTHER_CHANNEL],
                            user=OP_ID, perms=PLAIN, component_type=8, resolved=channels_resolved(OTHER_CHANNEL))
        assert "can't be in both lists" in text(both) and ui.snapshot() == before
        foreign = await choose(h, panel(quiet), custom_id(panel(quiet), "ch_set", "excluded"), [FOREIGN_CHANNEL],
                               user=OP_ID, perms=PLAIN, component_type=8,
                               resolved=channels_resolved(FOREIGN_CHANNEL))
        assert "not part of this server" in text(foreign) and ui.snapshot() == before
        cleared = await choose(h, panel(quiet), custom_id(panel(quiet), "ch_set", "ambient"), [], user=OP_ID,
                               perms=PLAIN, component_type=8, resolved={})
        assert ui.guild()["conversation"]["ambient_channels"] == []
        assert not (ui.config()["discord"].get("free_response_channels") or [])
        assert_all_ephemeral(saved + quiet + both + foreign + cleared)
        assert h.task_errors == []
    finally:
        await h.close()


async def test_a_channel_change_hermes_would_refuse_is_not_saved(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "channels")
        before = ui.snapshot()
        ui.world.managed = "a package manager"
        sent = await choose(h, page, custom_id(page, "ch_set", "ambient"), [OTHER_CHANNEL], user=OP_ID, perms=PLAIN,
                            component_type=8, resolved=channels_resolved(OTHER_CHANNEL))
        assert description(panel(sent)).startswith("⚠️ Nothing was changed: this Hermes is managed")
        assert ui.snapshot() == before
    finally:
        await h.close()


# ── member role (operators, Hermes' configuration) ───────────────────────────────────────────────────


async def test_member_role_follows_into_the_allowlist(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "role")
        assert field(page, "Member role") == f"<@&{MEMBER_ROLE}>"
        saved = await choose(h, page, custom_id(page, "rl_set"), [OTHER_ROLE], user=OP_ID, perms=PLAIN,
                             component_type=6, resolved=roles_resolved(OTHER_ROLE))
        assert description(panel(saved)).startswith(f"✅ Member role: <@&{OTHER_ROLE}>.")
        assert ui.guild()["admission"]["member_role"] == str(OTHER_ROLE)
        assert ui.allowed_roles() == [str(OTHER_ROLE)]                        # live: the old role is gone
        before = ui.snapshot()
        foreign = await choose(h, panel(saved), custom_id(panel(saved), "rl_set"), [FOREIGN_ROLE], user=OP_ID,
                               perms=PLAIN, component_type=6, resolved=roles_resolved(FOREIGN_ROLE))
        assert "not a role of this server" in text(foreign) and ui.snapshot() == before
        everyone = await click(h, panel(saved), custom_id(panel(saved), "rl_all"), user=OP_ID, perms=PLAIN)
        assert ui.allowed_roles() == [GUILD]
        assert "@everyone" in description(panel(everyone))
    finally:
        await h.close()


# ── profiles (operators, Hermes' configuration) ──────────────────────────────────────────────────────


async def test_profiles_page_and_switching_the_member_profile(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "profile")
        assert field(page, "Members' turns here run in").startswith("`members`\npasses the member-profile check")
        assert "after the next gateway restart" in field(page, "When a change takes effect")
        pick = panel(await click(h, page, custom_id(page, "pf_pick", "m"), user=OP_ID, perms=PLAIN))
        options = select_of(pick, 3)[0]["options"]
        # "-": the general profile; 4.1.0: "wide" is not offered (it does not pass once prepared), and says why
        assert [o["value"] for o in options] == ["-", "fresh", "members"]
        assert field(pick, "Not offered").startswith("`wide`: plugins.enabled has another_plugin")
        switched = await choose(h, pick, custom_id(pick, "pf_set", "m"), ["fresh"], user=OP_ID, perms=PLAIN)
        notice = description(panel(switched))
        assert notice.startswith("✅ Members' turns here run in `fresh`.") and "gateway restart" in notice
        assert ui.guild()["profiles"]["members"] == "fresh"
        routes = {r["name"]: r for r in ui.config()["profile_routes"]}
        assert routes[f"ctx_discord_policy:server:{GUILD}:members"]["profile"] == "fresh"
        assert ui.config("fresh")["platform_toolsets"]["discord"] == ["ctx_discord_policy", "no_mcp"]

        pick = panel(await click(h, panel(switched), custom_id(panel(switched), "pf_pick", "m"), user=OP_ID,
                                 perms=PLAIN))
        before = ui.snapshot()
        wide = await choose(h, pick, custom_id(pick, "pf_set", "m"), ["wide"], user=OP_ID, perms=PLAIN)
        assert description(panel(wide)).startswith("⚠️ Nothing was changed:") and "another_plugin" in \
            description(panel(wide))
        assert ui.snapshot() == before and ui.guild()["profiles"]["members"] == "fresh"
        assert h.task_errors == []
    finally:
        await h.close()


async def test_operators_profile_and_general_profile(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "profile")
        pick = panel(await click(h, page, custom_id(page, "pf_pick", "o"), user=OP_ID, perms=PLAIN))
        assert [o["value"] for o in select_of(pick, 3)[0]["options"]] == ["default", "fresh", "members", "wide"]
        before = ui.snapshot()
        same = await choose(h, pick, custom_id(pick, "pf_set", "o"), ["members"], user=OP_ID, perms=PLAIN)
        assert "chosen both for members and for operators" in description(panel(same))
        assert ui.snapshot() == before
        owner = await choose(h, pick, custom_id(pick, "pf_set", "o"), ["fresh"], user=OP_ID, perms=PLAIN)
        assert description(panel(owner)).startswith("✅ Operators' turns here run in `fresh`.")
        assert ui.config("fresh")["approvals"]["approvers"] == []
        routes = {r["name"]: r for r in ui.config()["profile_routes"]}
        assert routes[f"ctx_discord_policy:server:{GUILD}:operator:{OP_ID}"]["profile"] == "fresh"

        page = await open_panel(h, "profile")
        general = panel(await click(h, page, custom_id(page, "pf_pick", "g"), user=OP_ID, perms=PLAIN))
        wide = await choose(h, general, custom_id(general, "pf_set", "g"), ["wide"], user=OP_ID, perms=PLAIN)
        assert description(panel(wide)).startswith("⚠️ Nothing was changed:")
        assert ui.store.read().data["bots"][BOT]["general_profile"] == "members"
        manager = await choose(h, general, custom_id(general, "pf_set", "g"), ["fresh"], user=ADMIN_USER_ID,
                               perms=MANAGE)
        assert "Only the bot's operator" in text(manager)
    finally:
        await h.close()


# ── member lanes, operator turns, managers (policy file only) ───────────────────────────────────────


async def test_member_lanes_toggles_and_limit(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "lanes")
        assert labels(page) == ["Channel history: on", "Message links: on", "Back"]
        configs = ui.snapshot()[1:]
        off = await click(h, page, custom_id(page, "ln_history", "off"), user=OP_ID, perms=PLAIN)
        assert ui.guild()["lanes"]["channel_history"]["enabled"] is False
        limited = await choose(h, panel(off), custom_id(panel(off), "ln_limit"), ["25"], user=OP_ID, perms=PLAIN)
        assert ui.guild()["lanes"]["channel_history"]["max_limit"] == 25
        bogus = await choose(h, panel(limited), custom_id(panel(limited), "ln_limit"), ["7"], user=OP_ID,
                             perms=PLAIN)
        assert "not available" in text(bogus)
        await click(h, panel(limited), custom_id(panel(limited), "ln_links", "off"), user=OP_ID, perms=PLAIN)
        assert ui.guild()["lanes"]["permalink_hydration"] is False
        assert ui.snapshot()[1:] == configs
    finally:
        await h.close()


async def test_operator_turns_links_and_guidance_with_confirmation(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "operator_lane")
        assert "other people's text" in field(page, "Message links in my turns")
        links = await click(h, page, custom_id(page, "ol_links", "on"), user=OP_ID, perms=PLAIN)
        assert ui.guild()["operator_lane"]["channel_hydration"] is True
        confirm = panel(await click(h, panel(links), custom_id(panel(links), "ol_guidance_ask"), user=OP_ID,
                                    perms=PLAIN))
        import dsp.ui.perms

        assert dsp.ui.perms.SETTINGS["operator_lane"].note in description(confirm)
        assert ui.guild()["prompts"]["guild_in_operator_lane"] is False
        on = await click(h, confirm, custom_id(confirm, "ol_guidance", "on"), user=OP_ID, perms=PLAIN)
        assert ui.guild()["prompts"]["guild_in_operator_lane"] is True
        await click(h, panel(on), custom_id(panel(on), "ol_guidance", "off"), user=OP_ID, perms=PLAIN)
        assert ui.guild()["prompts"]["guild_in_operator_lane"] is False
    finally:
        await h.close()


async def test_managers_mode_roles_and_audit_channel(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "managers")
        mode = await choose(h, page, custom_id(page, "mg_mode"), ["role"], user=OP_ID, perms=PLAIN)
        assert "No role chosen" in json.dumps(embed(panel(mode)))
        roles = await choose(h, panel(mode), custom_id(panel(mode), "mg_roles"), [OTHER_ROLE], user=OP_ID,
                             perms=PLAIN, component_type=6, resolved=roles_resolved(OTHER_ROLE))
        before = ui.raw()
        foreign = await choose(h, panel(roles), custom_id(panel(roles), "mg_roles"), [FOREIGN_ROLE], user=OP_ID,
                               perms=PLAIN, component_type=6, resolved=roles_resolved(FOREIGN_ROLE))
        assert "not part of this server" in text(foreign) and ui.raw() == before
        await choose(h, panel(roles), custom_id(panel(roles), "mg_audit"), [AUDIT_CHANNEL], user=OP_ID, perms=PLAIN,
                     component_type=8, resolved=channels_resolved(AUDIT_CHANNEL))
        guild = ui.guild()
        assert guild["managers"] == {"mode": "role", "role_ids": [str(OTHER_ROLE)]}
        assert guild["audit_channel"] == str(AUDIT_CHANNEL)

        manager = await command(h, user=ADMIN_USER_ID, perms=MANAGE)
        assert "Manage Server" in text(manager)                               # lacks the role now
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        await click(h, home, custom_id(home, "pause"), user=OP_ID, perms=PLAIN)
        assert ui.audit_posts[-1] == (str(AUDIT_CHANNEL), f"<@{OP_ID}> set the server policy to **paused** (/policy).")
    finally:
        await h.close()


# ── server guidance ──────────────────────────────────────────────────────────────────────────────────


async def edit_guidance(h, page, value, *, user=ADMIN_USER_ID, perms=MANAGE):
    opened = await click(h, page, custom_id(page, "gd_edit"), user=user, perms=perms)
    assert kinds(opened) == [9], opened
    return await h.replay(modal_submit(opened[0], {"part1": value[:4000], "part2": value[4000:]}, page=page,
                                       user=user, perms=perms))


async def test_guidance_page_explains_itself(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        assert {"Length", "What the bot does with it", "In the operator's turns", "Placeholders"} <= set(
            field_names(page))
        placeholders = field(page, "Placeholders")
        for name in ("bot_name", "server_name", "channel_name", "channel", "language", "operator_label"):
            assert "{" + name + "}" in placeholders
        assert "{worklog_channel}" not in placeholders                   # 4.0 has no worklog
        assert labels(page) == ["Edit…", "Upload file…", "Download", "History (0)", "Reset…", "Back"]
        opened = await click(h, page, custom_id(page, "gd_edit"), user=ADMIN_USER_ID, perms=MANAGE)
        parts = [row["component"] for row in opened[0].data["components"]]
        assert [(p["custom_id"], p["max_length"]) for p in parts] == [("part1", 4000), ("part2", 2000)]
    finally:
        await h.close()


async def test_guidance_saved_announced_and_sent_to_operators_with_a_diff(ui):
    ui.activate_directly()
    ui.ops.update_fields(ui.store, BOT, GUILD, {"audit_channel": str(AUDIT_CHANNEL)}, by="cli")
    h = await harness(ui)
    try:
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        configs = ui.snapshot()[1:]
        value = "We talk about {server_name} retro games.\nBe kind. Answer in {language}."
        saved = await edit_guidance(h, page, value)
        assert kinds(saved) == [7] and description(panel(saved)).startswith("✅ Saved:")
        prompts = ui.guild()["prompts"]
        assert prompts["guild"] == value and prompts["history"][0]["by"] == str(ADMIN_USER_ID)
        assert ui.dms and ui.dms[-1][0] == str(OP_ID) and "changed the server guidance" in ui.dms[-1][1]
        name, data = ui.files[-1]
        assert name.endswith(".diff") and b"+We talk about {server_name} retro games." in data
        channel, line = ui.audit_posts[-1]
        assert channel == str(AUDIT_CHANNEL) and f"<@{ADMIN_USER_ID}> changed server guidance" in line
        assert "retro" not in line                                            # names and size, never the text
        assert ui.snapshot()[1:] == configs                                   # Hermes' configuration untouched
    finally:
        await h.close()


async def test_guidance_over_the_limit_is_not_saved(ui):
    ui.activate_directly()
    ui.settings["guild_prompt_max_chars"] = 50
    h = await harness(ui)
    try:
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        before = ui.raw()
        sent = await edit_guidance(h, page, "x" * 60)
        assert "The guidance has 60 characters; the limit is 50." in text(sent)
        assert ui.raw() == before and ui.dms == []
    finally:
        await h.close()


async def test_guidance_over_the_member_profiles_context_budget_is_not_saved(ui):
    ui.activate_directly()
    config = ui.config("members")
    config["hooks"] = {"output_spill": {"enabled": True, "max_chars": 2500}}
    ui.world.write("members", config)
    h = await harness(ui)
    try:
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        before = ui.raw()
        sent = await edit_guidance(h, page, "y" * 1900)
        assert "context budget leaves room for" in text(sent) and ui.raw() == before
    finally:
        await h.close()


async def test_unknown_placeholders_are_saved_with_a_warning(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        saved = await edit_guidance(h, page, "Hi {nickname}, see {x.__class__}.")
        assert "Not placeholders, kept as written" in description(panel(saved))
        assert "{nickname}" in description(panel(saved))
        assert ui.guild()["prompts"]["guild"] == "Hi {nickname}, see {x.__class__}."
    finally:
        await h.close()


def _capture_files(h):
    captured = []
    original = h.adapter.request

    async def request(route, session, *, payload=None, multipart=None, files=None, **kwargs):
        for f in files or ():
            f.fp.seek(0)
            captured.append((f.filename, f.fp.read()))
            f.fp.seek(0)
        return await original(route, session, payload=payload, multipart=multipart, files=files, **kwargs)

    h.adapter.request = request
    return captured


@pytest.mark.parametrize(("key", "lane", "mode"), [("public.ambient", "public", "ambient"),
                                                   ("public.direct", "public", "direct"),
                                                   ("operator.direct", "operator", "direct")])
async def test_preview_is_what_assemble_returns(ui, key, lane, mode):
    ui.activate_directly()
    ui.ops.update_fields(ui.store, BOT, GUILD, {"identity.bot_name": "Nova"}, by="cli")
    ui.ops.set_guidance(ui.store, BOT, GUILD, "Talk about {server_name} in #{channel_name}.", by="cli")
    ui.settings.update(operator_label="the host", frame_prompt="You serve {server_name}.")
    h = await harness(ui)
    try:
        captured = _capture_files(h)
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        sent = await choose(h, page, custom_id(page, "gd_preview"), [key], user=ADMIN_USER_ID, perms=MANAGE)
        assert kinds(sent) == [4] and sent[0].data["flags"] & EPHEMERAL and sent[0].file_count == 1
        name, data = captured[-1]
        assert name == f"preview-{key.replace('.', '-')}.md"

        # Independent of the panel: the prompt engine with the same turn facts.
        from dsp import prompts
        from dsp.turn import context

        settings = {"frame_prompt": "You serve {server_name}.", "operator_label": "the host",
                    "guild_prompt_max_chars": 6000, "notify_operators": True}
        guild = ui.guild()
        expected = prompts.assemble(settings, guild, lane=lane, mode=mode,
                                    capability=context.capability_text(lane, guild),
                                    budget=prompts.budget_from_spill(None), server_name="Example Guild",
                                    channel_name="general", channel_id=str(PUBLIC_CHANNEL),
                                    bot_display_name="replay-bot", silence=False)
        assert data.decode("utf-8") == expected.text
        assert ("Talk about Example Guild in #general." in expected.text) is (lane == "public")
        assert ("policy_channel_history" in expected.text) is (lane == "public")
    finally:
        await h.close()


class _Attachment:
    def __init__(self, filename, data, *, size=None):
        self.id = 123450000000000001
        self.filename = filename
        self.size = len(data) if size is None else size
        self.data = data


def _attachment_resolved(att):
    return {"attachments": {str(att.id): {"id": str(att.id), "filename": att.filename, "size": att.size,
                                          "url": "https://cdn.invalid/x", "proxy_url": "https://cdn.invalid/x"}}}


@pytest.mark.parametrize(("filename", "data", "replace", "outcome"), [
    ("rules.md", "New rules.\n".encode(), True, "New rules.\n"),
    ("rules.txt", "\ufeffMore.".encode("utf-8"), False, "Old text.\n\nMore."),
    ("rules.exe", b"x", True, "only .md and .txt"),
    ("rules.md", b"\xff\xfe\x00", True, "not UTF-8"),
    ("big.md", b"x" * (64 * 1024 + 1), True, "at most 65 536"),
], ids=["replace", "append-bom", "suffix", "encoding", "size"])
async def test_guidance_upload_modal(ui, filename, data, replace, outcome):
    ui.activate_directly()
    ui.ops.set_guidance(ui.store, BOT, GUILD, "Old text.", by="cli")
    h = await harness(ui)
    try:
        att = _Attachment(filename, data)

        async def read(attachment):
            assert str(attachment.id) == str(att.id)
            return att.data

        ui.binding.read_attachment = read
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        opened = await click(h, page, custom_id(page, "gd_upload"), user=ADMIN_USER_ID, perms=MANAGE)
        assert [row["component"]["type"] for row in opened[0].data["components"]] == [19, 23]
        before = ui.raw()
        sent = await h.replay(modal_submit(opened[0], {"file": [att.id], "replace": replace}, page=page,
                                           user=ADMIN_USER_ID, perms=MANAGE, resolved=_attachment_resolved(att)))
        assert sent[0].callback_type == 6                                     # acknowledged before downloading
        if outcome.endswith("\n") or outcome.endswith("."):
            assert ui.guild()["prompts"]["guild"] == outcome
        else:
            assert outcome in text(sent) and ui.raw() == before
        assert_all_ephemeral(sent)
    finally:
        await h.close()


async def test_guidance_upload_through_the_command_option(ui):
    ui.activate_directly()
    h = await harness(ui, mode="classic")
    try:
        att = _Attachment("guide.md", b"From a file.")

        async def read(attachment):
            return att.data

        ui.binding.read_attachment = read
        data = {"id": "999999999999999999", "name": "policy", "type": 1, "guild_id": str(GUILD_ID),
                "options": [{"name": "guidance_file", "type": 11, "value": str(att.id)}],
                "resolved": _attachment_resolved(att)}
        sent = await h.replay(interaction_payload(2, data, user_id=ADMIN_USER_ID, permissions=MANAGE))
        assert sent[0].callback_type == 5 and ui.guild()["prompts"]["guild"] == "From a file."
        member = await h.replay(interaction_payload(2, data, user_id=MEMBER_USER_ID, permissions=PLAIN))
        assert kinds(member) == [4] and "Manage Server" in text(member)
        assert_all_ephemeral(sent + member)
    finally:
        await h.close()


async def test_guidance_history_restore_with_rev_and_reset(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        first = panel(await edit_guidance(h, page, "Version one."))
        second = panel(await edit_guidance(h, first, "Version two."))
        history = panel(await click(h, second, custom_id(second, "gd_history"), user=ADMIN_USER_ID, perms=MANAGE))
        restore = [c for c in controls(history) if ":gd_restore:" in c.get("custom_id", "")]
        assert len(restore) == 1                                              # the current version has none
        done = panel(await click(h, history, restore[0]["custom_id"], user=ADMIN_USER_ID, perms=MANAGE))
        assert ui.guild()["prompts"]["guild"] == "Version one." and len(ui.guild()["prompts"]["history"]) == 3
        before = ui.raw()
        again = await click(h, history, restore[0]["custom_id"], user=ADMIN_USER_ID, perms=MANAGE)
        assert description(panel(again)).startswith("⚠️ Not saved:") and ui.raw() == before
        confirm = panel(await click(h, done, custom_id(done, "gd_reset"), user=ADMIN_USER_ID, perms=MANAGE))
        await click(h, confirm, custom_id(confirm, "gd_reset_ok"), user=ADMIN_USER_ID, perms=MANAGE)
        prompts = ui.guild()["prompts"]
        assert prompts["guild"] == "" and prompts["history"][-2]["text"] == "Version one."
    finally:
        await h.close()


async def test_guidance_download(ui):
    ui.activate_directly()
    ui.ops.set_guidance(ui.store, BOT, GUILD, "Be nice.", by="cli")
    h = await harness(ui)
    try:
        captured = _capture_files(h)
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        sent = await click(h, page, custom_id(page, "gd_download"), user=ADMIN_USER_ID, perms=MANAGE)
        assert sent[0].data["flags"] & EPHEMERAL and captured[-1] == ("guidance.md", b"Be nice.")
    finally:
        await h.close()


async def test_history_offers_each_version_once(ui):
    ui.activate_directly()
    for value in ("A.", "B.", "A.", "B."):
        ui.ops.set_guidance(ui.store, BOT, GUILD, value, by=str(ADMIN_USER_ID))
    h = await harness(ui)
    try:
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        history = panel(await click(h, page, custom_id(page, "gd_history"), user=ADMIN_USER_ID, perms=MANAGE))
        ids = [c["custom_id"] for c in controls(history)]
        assert len(ids) == len(set(ids))                                      # Discord refuses duplicate ids
        assert len([i for i in ids if ":gd_restore:" in i]) == 1              # "A." once; "B." is current
    finally:
        await h.close()


async def test_a_lowered_cap_does_not_block_other_settings(ui):
    ui.activate_directly()
    ui.ops.set_guidance(ui.store, BOT, GUILD, "z" * 80, by="cli")
    ui.settings["guild_prompt_max_chars"] = 50
    h = await harness(ui)
    try:
        page = await open_panel(h, "identity", user=ADMIN_USER_ID, perms=MANAGE)
        opened = await click(h, page, custom_id(page, "id_edit"), user=ADMIN_USER_ID, perms=MANAGE)
        await h.replay(modal_submit(opened[0], {"bot_name": "Nova", "wake_names": "", "language": "English"},
                                    page=page, user=ADMIN_USER_ID, perms=MANAGE))
        assert ui.guild()["identity"]["bot_name"] == "Nova"
        guidance = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        assert "the limit is 50" in json.dumps(embed(guidance))               # shown where it can be fixed
    finally:
        await h.close()


# ── operator messages: coalesced, switchable, dropped with the settings ─────────────────────────────


async def notify_wait(ui, *, expected, timeout=3.0):
    import asyncio

    loop = asyncio.get_running_loop()
    deadline = loop.time() + timeout
    while loop.time() < deadline:
        if len(ui.dms) >= expected and not ui.binding.notify._pending and not ui.binding._tasks:
            return
        await asyncio.sleep(0.02)


async def test_guidance_message_inside_the_window_is_delayed_not_dropped(ui, monkeypatch):
    ui.activate_directly()
    h = await harness(ui)
    try:
        import dsp.ui.notify as notify

        clock = [1000.0]
        monkeypatch.setattr(notify, "time", type("Clock", (), {"time": staticmethod(lambda: clock[0])}))
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        first = panel(await edit_guidance(h, page, "One."))
        assert len(ui.dms) == 1
        await edit_guidance(h, first, "Two.")
        assert len(ui.dms) == 1                                # inside the window: held back, not dropped
        (timer,) = ui.binding.notify._pending.values()         # armed for the end of the window
        clock[0] += notify.GUIDANCE_WINDOW
        fire, args = timer._callback, timer._args              # what the event loop runs when the timer fires
        timer.cancel()
        fire(*args)
        await notify_wait(ui, expected=2)
        assert len(ui.dms) == 2
        name, data = ui.files[-1]
        assert b"-One." in data and b"+Two." in data
    finally:
        await h.close()


async def test_operator_messages_can_be_switched_off(ui):
    ui.activate_directly()
    ui.settings["notify_operators"] = False
    h = await harness(ui)
    try:
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        await edit_guidance(h, page, "Quiet.")
        assert ui.dms == [] and ui.guild()["prompts"]["guild"] == "Quiet."
    finally:
        await h.close()


async def test_deleting_the_settings_drops_the_held_guidance_copy(ui):
    ui.activate_directly()
    h = await harness(ui)
    try:
        page = await open_panel(h, "guidance", user=ADMIN_USER_ID, perms=MANAGE)
        await edit_guidance(h, page, "Remember me.")
        state = ui.binding.notify.state
        assert any(k.startswith("guidance:") for k in state._read())
        home = panel(await command(h, user=OP_ID, perms=PLAIN))
        confirm = panel(await click(h, home, custom_id(home, "rm"), user=OP_ID, perms=PLAIN))
        await click(h, confirm, custom_id(confirm, "rm_purge"), user=OP_ID, perms=PLAIN)
        assert ui.guild() is None and not any(k.startswith("guidance:") for k in state._read())
    finally:
        await h.close()
