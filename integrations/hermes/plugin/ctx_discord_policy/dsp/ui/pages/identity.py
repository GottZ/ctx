"""Identity in this server: the name the bot uses and the reply language (server managers and operators;
setting ``identity``, saved in the policy file only), and the words that wake it (operators only; setting
``wake_names``).

Wake words need Hermes' Discord mention patterns (NousResearch/hermes-agent#66836); where Hermes has them, the
configuration manager writes them into Hermes' configuration. That makes them an operator's action, written
through ``dsp.manage.set_wake_names`` after a preview on a copy of the policy file.
"""

from __future__ import annotations

from ... import manage
from ...store.schema import DEFAULT_LANGUAGE
from .. import modals
from ..panels import Control, Ctx, Page, Panel, action, clean, modal_action, register_panel
from .common import config_write, parse_list, report_notice

KEY = "identity"
SETTING = "identity"
WAKE = "wake_names"
PATHS = ("identity.bot_name", "conversation.language")
WAKE_PATH = "identity.wake_names"


def _identity(ctx: Ctx) -> dict:
    return (ctx.guild or {}).get("identity") or {}


def _language(guild: dict) -> str:
    return (guild.get("conversation") or {}).get("language") or DEFAULT_LANGUAGE


def _wake_note(ctx: Ctx) -> str:
    if ctx.binding.hermes_caps.mention_patterns:
        return ("This Hermes can wake on words: they are written into its configuration when an operator sets them "
                "(they reach Hermes while the server's members are let in). Only the bot's operator sets them.")
    return ("Wake words work only once Hermes supports Discord mention patterns; this Hermes does not yet. Only the "
            "bot's operator sets them.")


def summary(guild: dict, ctx: Ctx) -> str:
    ident = guild.get("identity") or {}
    name = clean(ident.get("bot_name"), 32)
    wakes = ", ".join(clean(w, 32) for w in ident.get("wake_names") or ()) or "none"
    return f"{name or 'its server nickname'} · wake words: {wakes} · replies in: {clean(_language(guild), 60)}"


def page(ctx: Ctx) -> Page:
    guild = ctx.guild or {}
    ident = guild.get("identity") or {}
    fields = [
        ("Name in this server", clean(ident.get("bot_name"), 32) or "its server nickname (nothing set)"),
        ("Wake words", (", ".join(clean(w, 32) for w in ident.get("wake_names") or ()) or "none")
         + "\n" + _wake_note(ctx)),
        ("Replies in", clean(_language(guild), 100)),
    ]
    controls = [Control(SETTING, "id_edit", "Edit…", style="primary", mutates=True),
                Control(WAKE, "id_wake", "Wake words…", mutates=True),
                Control(SETTING, "id_reset", "Reset to defaults", style="danger", mutates=True),
                Control("panel.open", "nav", "Back", arg="home")]
    return Page("Bot identity in this server", "How the bot calls itself here, what wakes it and the language it "
                "answers in.", fields, controls)


def edit_form(ctx: Ctx) -> modals.ModalSpec:
    ident = _identity(ctx)
    return modals.ModalSpec("m_id_edit", "Bot identity in this server", [
        modals.Field("bot_name", "text", "Name the bot uses here", value=ident.get("bot_name") or "",
                     required=False, max_length=32, description="Empty: its server nickname."),
        modals.Field("language", "text", "Reply language", value=_language(ctx.guild or {}), max_length=100,
                     description="A language name, or “the language of the message”."),
    ])


def wake_form(ctx: Ctx) -> modals.ModalSpec:
    return modals.ModalSpec("m_id_wake", "Wake words in this server", [
        modals.Field("wake_names", "text", "Wake words (comma separated)",
                     value=", ".join(_identity(ctx).get("wake_names") or ()), required=False, max_length=200,
                     description="Up to 5; empty: none. See the note on the panel."),
    ])


@action("id_edit", SETTING, mutates=True, page=KEY)
async def _edit(ctx: Ctx) -> None:
    await ctx.open_modal(edit_form(ctx))


@modal_action("m_id_edit", SETTING, page=KEY)
async def _edit_submit(ctx: Ctx, values: dict) -> None:
    language = str(values.get("language") or "").strip() or DEFAULT_LANGUAGE
    changes = {
        "identity.bot_name": str(values.get("bot_name") or "").strip(),
        "conversation.language": language,
    }
    if await ctx.write(SETTING, changes, expected_rev=ctx.ref.rev, page=KEY):
        await ctx.show_page(KEY, notice="✅ Saved.")


@action("id_wake", WAKE, mutates=True, page=KEY)
async def _wake(ctx: Ctx) -> None:
    await ctx.open_modal(wake_form(ctx))


@modal_action("m_id_wake", WAKE, page=KEY)
async def _wake_submit(ctx: Ctx, values: dict) -> None:
    names = parse_list(values.get("wake_names"))
    binding, guild_id, rev, by = ctx.binding, ctx.guild_id, ctx.ref.rev, ctx.actor.user_id
    report = await config_write(
        ctx, WAKE, {WAKE_PATH: names},
        lambda: manage.set_wake_names(binding.bot_id, guild_id, names, by=by, root=binding.root, expected_rev=rev,
                                      via="discord"), page=KEY)
    if report is not None:
        extra = report_notice(report, guild_id)
        await ctx.show_page(KEY, notice="✅ Wake words saved." + (f"\n{extra}" if extra else ""))


@action("id_reset", SETTING, mutates=True, page=KEY)
async def _reset(ctx: Ctx) -> None:
    if await ctx.reset(SETTING, list(PATHS), expected_rev=ctx.ref.rev, page=KEY):
        await ctx.show_page(KEY, notice="✅ Identity reset to the defaults.")


register_panel(Panel(KEY, "Identity", SETTING, 10, page, summary=summary))
