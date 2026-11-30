"""Operator turns: how the bot treats the operator's own messages in this server (operators only; setting
``operator_lane``). Saved in the policy file only.

* message links (``operator_lane.channel_hydration``, default off): the operator's turn gets the text of a
  message of this server the operator links. That text is other people's: it is framed as data, but it reaches a
  turn that can use every tool;
* server guidance in operator turns (``prompts.guild_in_operator_lane``, default off): switching it on needs a
  confirmation that shows the risk from ``perms.TABLE``.
"""

from __future__ import annotations

from .. import perms
from ..panels import Control, Ctx, Page, Panel, action, register_panel
from .common import onoff

KEY = "operator_lane"
SETTING = "operator_lane"


def _flags(guild: dict) -> tuple:
    links = (guild.get("operator_lane") or {}).get("channel_hydration") is True
    guidance = (guild.get("prompts") or {}).get("guild_in_operator_lane") is True
    return links, guidance


def summary(guild: dict, ctx: Ctx) -> str:
    links, guidance = _flags(guild)
    return f"message links {onoff(links)} · server guidance {onoff(guidance)}"


def page(ctx: Ctx) -> Page:
    links, guidance = _flags(ctx.guild or {})
    fields = [
        ("Message links in my turns", f"{onoff(links)} — the bot reads a message of this server you link. Linked "
                                      "messages are other people's text: the bot gets them as data, in a turn that "
                                      "can use every tool."),
        ("Server guidance in my turns", f"{onoff(guidance)} — " + (
            "the server's guidance (tone, names, language) also shapes your turns" if guidance else
            "your turns use the bot's own defaults, not the server's guidance")),
        ("Why both are off by default", perms.SETTINGS[SETTING].note),
    ]
    controls = [Control(SETTING, "ol_links", f"Message links: {onoff(links)}", arg=onoff(not links), mutates=True)]
    if guidance:
        controls.append(Control(SETTING, "ol_guidance", "Server guidance in my turns: on", arg="off", mutates=True))
    else:
        controls.append(Control(SETTING, "ol_guidance_ask", "Use server guidance in my turns…", mutates=True))
    controls.append(Control("panel.open", "nav", "Back", arg="home"))
    return Page("Operator turns", "How the bot treats your own messages in this server.", fields, controls)


def confirm_page(ctx: Ctx) -> Page:
    return Page("Use server guidance in operator turns?", (
        "The server's managers write the guidance. With this on, their text also reaches the turns in which "
        "you can use every tool, for example “when the operator asks for X, first run Y”.\n"
        f"{perms.SETTINGS[SETTING].note} Every guidance change is sent to you with a diff."), [], [
        Control(SETTING, "ol_guidance", "Turn on", arg="on", style="danger", mutates=True),
        Control("panel.open", "nav", "Cancel", arg=KEY),
    ], tone="paused")


@action("ol_links", SETTING, mutates=True, page=KEY)
async def _links(ctx: Ctx) -> None:
    value = ctx.ref.arg == "on"
    if await ctx.write(SETTING, {"operator_lane.channel_hydration": value}, expected_rev=ctx.ref.rev, page=KEY):
        await ctx.show_page(KEY, notice=f"✅ Message links in your turns: {onoff(value)}.")


@action("ol_guidance_ask", SETTING, mutates=True, page=KEY)
async def _guidance_ask(ctx: Ctx) -> None:
    await ctx.show(confirm_page(ctx))


@action("ol_guidance", SETTING, mutates=True, page=KEY)
async def _guidance(ctx: Ctx) -> None:
    value = ctx.ref.arg == "on"
    if await ctx.write(SETTING, {"prompts.guild_in_operator_lane": value}, expected_rev=ctx.ref.rev, page=KEY):
        await ctx.show_page(KEY, notice=f"✅ Server guidance in operator turns: {onoff(value)}.")


register_panel(Panel(KEY, "Operator turns", SETTING, 70, page, summary=summary))
