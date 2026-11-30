"""Identity in this server: the name the bot uses, the words that wake it and the reply language (server
managers and operators; setting ``identity``). Saved in the policy file only.

Wake words need Hermes' Discord mention patterns (NousResearch/hermes-agent#66836); where Hermes has them, the
configuration manager writes them into Hermes' configuration at the next operator action.
"""

from __future__ import annotations

from ...store.schema import DEFAULT_LANGUAGE
from .. import modals
from ..panels import Control, Ctx, Page, Panel, action, clean, modal_action, register_panel
from .common import parse_list

KEY = "identity"
SETTING = "identity"
PATHS = ("identity.bot_name", "identity.wake_names", "conversation.language")


def _identity(ctx: Ctx) -> dict:
    return (ctx.guild or {}).get("identity") or {}


def _language(guild: dict) -> str:
    return (guild.get("conversation") or {}).get("language") or DEFAULT_LANGUAGE


def _wake_note(ctx: Ctx) -> str:
    if ctx.binding.hermes_caps.mention_patterns:
        return ("This Hermes can wake on words: they are written into its configuration the next time an operator "
                "applies it (an activation, a channel change or **Apply configuration**).")
    return "Wake words work only once Hermes supports Discord mention patterns; this Hermes does not yet."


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
                Control(SETTING, "id_reset", "Reset to defaults", style="danger", mutates=True),
                Control("panel.open", "nav", "Back", arg="home")]
    return Page("Bot identity in this server", "How the bot calls itself here, what wakes it and the language it "
                "answers in.", fields, controls)


def edit_form(ctx: Ctx) -> modals.ModalSpec:
    ident = _identity(ctx)
    return modals.ModalSpec("m_id_edit", "Bot identity in this server", [
        modals.Field("bot_name", "text", "Name the bot uses here", value=ident.get("bot_name") or "",
                     required=False, max_length=32, description="Empty: its server nickname."),
        modals.Field("wake_names", "text", "Wake words (comma separated)",
                     value=", ".join(ident.get("wake_names") or ()), required=False, max_length=200,
                     description="Up to 5; see the note on the panel."),
        modals.Field("language", "text", "Reply language", value=_language(ctx.guild or {}), max_length=100,
                     description="A language name, or “the language of the message”."),
    ])


@action("id_edit", SETTING, mutates=True, page=KEY)
async def _edit(ctx: Ctx) -> None:
    await ctx.open_modal(edit_form(ctx))


@modal_action("m_id_edit", SETTING, page=KEY)
async def _edit_submit(ctx: Ctx, values: dict) -> None:
    language = str(values.get("language") or "").strip() or DEFAULT_LANGUAGE
    changes = {
        "identity.bot_name": str(values.get("bot_name") or "").strip(),
        "identity.wake_names": parse_list(values.get("wake_names")),
        "conversation.language": language,
    }
    if await ctx.write(SETTING, changes, expected_rev=ctx.ref.rev, page=KEY):
        await ctx.show_page(KEY, notice="✅ Saved.")


@action("id_reset", SETTING, mutates=True, page=KEY)
async def _reset(ctx: Ctx) -> None:
    if await ctx.reset(SETTING, list(PATHS), expected_rev=ctx.ref.rev, page=KEY):
        await ctx.show_page(KEY, notice="✅ Identity reset to the defaults.")


register_panel(Panel(KEY, "Identity", SETTING, 10, page, summary=summary))
