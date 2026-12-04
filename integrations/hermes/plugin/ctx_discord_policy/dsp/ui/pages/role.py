"""Member role: whose messages the bot answers in this server (operators only; setting ``member_role``).

The role goes into Hermes' Discord allowlist (``discord.allowed_roles``) while the server's members are let in;
Hermes follows that list live, so a change applies without a restart. ``@everyone`` is the server's own id.
Written only through ``dsp.manage.set_member_role``, after a preview on a copy of the policy file.
"""

from __future__ import annotations

from ... import manage
from ..panels import Control, Ctx, Page, Panel, action, register_panel, role_text
from .common import config_write, foreign, guild_role_ids, report_notice, selected_ids

KEY = "role"
SETTING = "member_role"
PATH = "admission.member_role"


def _role(guild: dict):
    return (guild.get("admission") or {}).get("member_role")


def summary(guild: dict, ctx: Ctx) -> str:
    return role_text(_role(guild), ctx.guild_id)


def page(ctx: Ctx) -> Page:
    role = _role(ctx.guild or {})
    fields = [("Member role", role_text(role, ctx.guild_id)),
              ("What it does", "Members with this role are let in through Hermes' Discord allowlist while the policy "
                               "is active here; their turns run in the server's member profile. @everyone lets in "
                               "everyone in the server. A change applies at once.")]
    defaults = (role,) if role and str(role) != ctx.guild_id else ()
    controls = [Control(SETTING, "rl_set", kind="role_select", mutates=True, defaults=defaults, row=0,
                        placeholder="Choose the member role"),
                Control(SETTING, "rl_all", "@everyone", mutates=True, disabled=str(role) == ctx.guild_id, row=1),
                Control("panel.open", "nav", "Back", arg="home", row=1)]
    return Page("Member role", "Whose messages the bot answers in this server.", fields, controls)


async def _save(ctx: Ctx, role: str) -> None:
    binding, guild_id, rev, by = ctx.binding, ctx.guild_id, ctx.ref.rev, ctx.actor.user_id
    report = await config_write(
        ctx, SETTING, {PATH: role},
        lambda: manage.set_member_role(binding.bot_id, guild_id, role, by=by, root=binding.root, expected_rev=rev,
                                       via="discord"), page=KEY)
    if report is not None:
        extra = report_notice(report, guild_id)
        await ctx.show_page(KEY, notice=f"✅ Member role: {role_text(role, guild_id)}." + (f"\n{extra}" if extra else ""))


@action("rl_set", SETTING, mutates=True, page=KEY)
async def _set(ctx: Ctx) -> None:
    chosen = selected_ids(ctx.item)[:1]
    if not chosen or foreign(chosen, guild_role_ids(ctx)):
        await ctx.say("Nothing was changed: that role is not a role of this server. Next step: choose a role of this "
                      "server.")
        return
    await _save(ctx, chosen[0])


@action("rl_all", SETTING, mutates=True, page=KEY)
async def _everyone(ctx: Ctx) -> None:
    await _save(ctx, ctx.guild_id)


register_panel(Panel(KEY, "Member role", SETTING, 40, page, summary=summary))
