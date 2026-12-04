"""Channels: conversation channels and excluded channels of this server (operators only; setting ``channels``).

Both lists end up in Hermes' configuration: conversation channels in ``discord.free_response_channels`` (while
the server's members are let in), excluded channels in ``discord.ignored_channels``. A choice is previewed on a
copy of the policy file, then saved and written into Hermes' configuration through ``dsp.manage.set_channels``.

Each list is a channel select of this server. Discord shows at most 25 chosen channels in one select, so a
longer list (for example from an import) is shown but not edited here.
"""

from __future__ import annotations

from ... import manage
from ..panels import Control, Ctx, Page, Panel, action, register_panel
from .common import config_write, foreign, guild_channel_ids, mentions, report_notice, selected_ids

KEY = "channels"
SETTING = "channels"
SELECT_MAX = 25
LISTS = {
    "ambient": ("conversation.ambient_channels", "Conversation channels"),
    "excluded": ("conversation.excluded_channels", "Excluded channels"),
}


def _conversation(guild: dict) -> dict:
    return guild.get("conversation") or {}


def _conversation_text(ctx: Ctx) -> str:
    if ctx.binding.hermes_caps.ambient_silence:
        return ("Hermes reads every message there; the bot answers without being addressed when it has something "
                "to add (Hermes' free-response channels).")
    return ("Hermes answers every message there, also without being addressed (Hermes' free-response channels; "
            "this Hermes has no silence for such messages yet).")


def summary(guild: dict, ctx: Ctx) -> str:
    conv = _conversation(guild)
    ambient = conv.get("ambient_channels") or []
    text = f"conversation in {mentions(ambient)}" if ambient else "only when addressed"
    excluded = conv.get("excluded_channels") or []
    return text + (f" · never in {mentions(excluded)}" if excluded else "")


def page(ctx: Ctx) -> Page:
    conv = _conversation(ctx.guild or {})
    fields = []
    controls = []
    for which, (path, label) in LISTS.items():
        current = list(conv.get(path.split(".")[-1]) or [])
        fields.append((label, mentions(current)))
        if len(current) > SELECT_MAX:
            fields.append((f"{label}: too long for a menu",
                           f"This list has {len(current)} channels; a Discord menu holds {SELECT_MAX}. Change it "
                           "on the host (`hermes ctx-discord-policy import`)."))
            continue
        controls.append(Control(SETTING, "ch_set", kind="channel_select", arg=which, mutates=True, min_values=0,
                                max_values=SELECT_MAX, defaults=tuple(current),
                                placeholder=label if current else f"{label}: none chosen"))
    fields += [("In a conversation channel", _conversation_text(ctx) + " The list takes effect while the server's "
                                                                        "members are let in."),
               ("In an excluded channel", "The bot never answers there (Hermes' ignored channels)."),
               ("Everywhere else", "Hermes' own rules for addressing the bot apply (for example a mention).")]
    controls.append(Control("panel.open", "nav", "Back", arg="home"))
    return Page("Channels", "Where the bot joins every conversation and where it stays silent. Both lists are "
                "written into Hermes' configuration.", fields, controls)


@action("ch_set", SETTING, mutates=True, page=KEY)
async def _set(ctx: Ctx) -> None:
    entry = LISTS.get(ctx.ref.arg)
    if entry is None:
        await ctx.say("This control is not known to this version of the plugin. Next step: run /policy again.")
        return
    path, label = entry
    chosen = selected_ids(ctx.item)
    stray = foreign(chosen, guild_channel_ids(ctx))
    if stray:
        await ctx.say("Nothing was changed: some chosen channels are not part of this server. Next step: choose "
                      "channels of this server.")
        return
    other_path = LISTS["excluded" if ctx.ref.arg == "ambient" else "ambient"][0]
    other = set(_conversation(ctx.guild or {}).get(other_path.split(".")[-1]) or [])
    both = [c for c in chosen if c in other]
    if both:
        await ctx.say(f"Nothing was changed: {mentions(both)} can't be in both lists. Next step: remove it from the "
                      "other list first.")
        return
    binding, guild_id, rev, by = ctx.binding, ctx.guild_id, ctx.ref.rev, ctx.actor.user_id
    which = {"conversation" if ctx.ref.arg == "ambient" else "excluded": chosen}

    def job():
        return manage.set_channels(binding.bot_id, guild_id, by=by, root=binding.root, expected_rev=rev,
                                   via="discord", **which)

    report = await config_write(ctx, SETTING, {path: chosen}, job, page=KEY)
    if report is not None:
        notice = f"✅ {label}: {mentions(chosen)}."
        extra = report_notice(report, guild_id)
        await ctx.show_page(KEY, notice=notice + (f"\n{extra}" if extra else ""))


register_panel(Panel(KEY, "Channels", SETTING, 30, page, summary=summary))
