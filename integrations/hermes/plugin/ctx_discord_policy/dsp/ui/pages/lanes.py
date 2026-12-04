"""Member lanes: what members' turns may read in this server (operators only; setting ``public_lanes``).
Saved in the policy file only.

* channel history: the plugin's own tool reads up to N recent messages of the channel the member writes in,
  and only when the author and everyone who sees the answer may read that channel's history;
* message links: a member's turn gets the text of a linked message of this server when everyone who sees the
  answer may read it.

Members' turns never get other tools from this panel: what they can use is what their restricted Hermes
profile gives them.
"""

from __future__ import annotations

from ..panels import Control, Ctx, Page, Panel, action, register_panel
from .common import onoff

KEY = "lanes"
SETTING = "public_lanes"
LIMITS = (10, 25, 50, 100)


def _lanes(guild: dict) -> dict:
    return guild.get("lanes") or {}


def summary(guild: dict, ctx: Ctx) -> str:
    lanes = _lanes(guild)
    history = lanes.get("channel_history") or {}
    return " · ".join([
        f"channel history ≤{history.get('max_limit', 100)}" if history.get("enabled") else "no channel history",
        "message links" if lanes.get("permalink_hydration") else "no message links"])


def page(ctx: Ctx) -> Page:
    lanes = _lanes(ctx.guild or {})
    history = lanes.get("channel_history") or {}
    enabled = bool(history.get("enabled"))
    limit = int(history.get("max_limit", 100))
    fields = [
        ("Read the current channel", f"{onoff(enabled)} — up to {limit} recent messages of the channel the member "
                                     "writes in, when the member and everyone who sees the answer can read them"),
        ("Message links", onoff(lanes.get("permalink_hydration")) + " — the text of a linked message of this server, "
                                                                    "when everyone who sees the answer can read it"),
        ("Everything else", "Members' turns get what their restricted Hermes profile gives them; this panel adds "
                            "no other tool."),
    ]
    controls = [
        Control(SETTING, "ln_history", f"Channel history: {onoff(enabled)}", arg=onoff(not enabled), mutates=True),
        Control(SETTING, "ln_limit", kind="select", mutates=True, placeholder="How many recent messages",
                options=tuple((f"up to {n} messages", str(n), None, n == limit) for n in LIMITS)),
        Control(SETTING, "ln_links", f"Message links: {onoff(lanes.get('permalink_hydration'))}",
                arg=onoff(not lanes.get("permalink_hydration")), mutates=True),
        Control("panel.open", "nav", "Back", arg="home"),
    ]
    return Page("Member lanes", "What members' turns may read in this server.", fields, controls)


@action("ln_history", SETTING, mutates=True, page=KEY)
async def _history(ctx: Ctx) -> None:
    value = ctx.ref.arg == "on"
    if await ctx.write(SETTING, {"lanes.channel_history.enabled": value}, expected_rev=ctx.ref.rev, page=KEY):
        await ctx.show_page(KEY, notice=f"✅ Channel history: {onoff(value)}.")


@action("ln_limit", SETTING, mutates=True, page=KEY)
async def _limit(ctx: Ctx) -> None:
    values = list(getattr(ctx.item, "values", None) or [])
    try:
        limit = int(values[0])
    except (IndexError, ValueError):
        limit = 0
    if limit not in LIMITS:
        await ctx.say("That choice is not available. Nothing was saved. Next step: pick one from the list.")
        return
    if await ctx.write(SETTING, {"lanes.channel_history.max_limit": limit}, expected_rev=ctx.ref.rev, page=KEY):
        await ctx.show_page(KEY, notice=f"✅ Up to {limit} messages.")


@action("ln_links", SETTING, mutates=True, page=KEY)
async def _links(ctx: Ctx) -> None:
    value = ctx.ref.arg == "on"
    if await ctx.write(SETTING, {"lanes.permalink_hydration": value}, expected_rev=ctx.ref.rev, page=KEY):
        await ctx.show_page(KEY, notice=f"✅ Message links: {onoff(value)}.")


register_panel(Panel(KEY, "Member lanes", SETTING, 60, page, summary=summary))
