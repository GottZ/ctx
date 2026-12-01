"""Profiles: the Hermes profiles the turns of this server run in (operators only; settings ``profile`` and
``general_profile``).

* members' profile of this server (``profiles.members``; none: the bot's general member profile) — a restricted
  profile; the configuration manager writes the member values there (``managed_view.MEMBER_PROFILE_ENTRIES``).
  Only profiles that pass the member-profile check once prepared are offered (``managed_view.eligible``); the
  others are named with their first finding, and the setters refuse them as well (``manage.require_member_profile``);
* operators' profile of this server (``profiles.operators``; none: ``default``) — gets
  ``approvals.approvers: []``;
* the bot's general member profile (catch-all route for everyone the bot admits who is no operator).

Routes are read when the gateway starts: a change takes effect after the next gateway restart, and the previous
route stays in force until then. Every change goes through ``dsp.manage`` after a preview on a copy of the
policy file; listing the profiles and checking them happens off the event loop.
"""

from __future__ import annotations

from typing import Optional

from ... import manage
from .. import managed_view
from ..panels import Control, Ctx, Page, Panel, PER_PAGE, action, code, register_panel, when, who
from .common import config_write, report_notice

KEY = "profile"
SETTING = "profile"
GENERAL = "general_profile"
RESTART = ("Routes are read when the gateway starts: a change takes effect after the next gateway restart; until "
           "then the previous route stays in force.")
KINDS = {"m": "members' profile", "o": "operators' profile", "g": "general member profile"}
USE_GENERAL = "-"


def _setting_of(ref) -> Optional[str]:
    kind = str(ref.arg or "")[:1]
    return GENERAL if kind == "g" else (SETTING if kind in ("m", "o") else None)


def _profiles(guild: dict) -> dict:
    return guild.get("profiles") or {}


def summary(guild: dict, ctx: Ctx) -> str:
    profiles = _profiles(guild)
    members = profiles.get("members")
    general = ctx.general_profile
    member_text = code(members) if members else (f"{code(general)} (general)" if general else "not chosen")
    return f"members {member_text} · operators {code(profiles.get('operators') or 'default')}"


def page(ctx: Ctx) -> Page:
    guild = ctx.guild or {}
    profiles = _profiles(guild)
    members = profiles.get("members")
    general = ctx.general_profile
    effective = members or general
    check = None if ctx.report is None or not effective else ctx.report.checks.get(effective)
    member_value = (code(members) if members else
                    (f"{code(general)} (the bot's general member profile)" if general else "not chosen"))
    if effective:
        member_value += "\n" + (managed_view.check_line(check, 900) if ctx.report is not None else
                                f"not checked: {ctx.report_error or 'unknown'}")
    fields = [("Members' turns here run in", member_value),
              ("Operators' turns here run in", code(profiles.get("operators") or "default")),
              ("General member profile (all servers)", code(general) if general else "not chosen"),
              ("When a change takes effect", RESTART),
              ("What the plugin sets", "In a member profile: " + ", ".join(managed_view.MEMBER_PROFILE_ENTRIES)
               + ". In an operators' profile: approvals.approvers: [] (only the asking user and the operators "
                 "answer approval cards).")]
    if profiles.get("set_at"):
        fields.append(("Last chosen", f"by {who(profiles.get('set_by'))} {when(profiles.get('set_at'))}"))
    controls = [Control(SETTING, "pf_pick", "Members' profile…", arg="m.0", style="primary", mutates=True),
                Control(SETTING, "pf_pick", "Operators' profile…", arg="o.0", mutates=True),
                Control(GENERAL, "pf_pick", "General member profile…", arg="g.0", mutates=True),
                Control("panel.open", "nav", "Back", arg="home")]
    return Page("Hermes profiles of this server", "Only operators see this. A profile decides the tools, model, "
                "credentials and memory of the turns that run in it.", fields, controls)


def pick_page(ctx: Ctx, kind: str, choices, index: int) -> Page:
    """``choices``: the profile names (operators' profile) or ``managed_view.eligible`` (members' profiles)."""
    profiles = _profiles(ctx.guild or {})
    general = ctx.general_profile
    choice = None
    if kind == "o":
        current = profiles.get("operators") or "default"
        rows = [("default", "default", "the bot's own profile")] + [
            (name, name, "gets approvals.approvers: []") for name in choices]
    else:
        choice = choices
        current = profiles.get("members") if kind == "m" else general
        rows = [(name, name, managed_view.eligible_text(name, choice)) for name in choice.eligible]
        if kind == "m" and general:
            rows.insert(0, (f"Use the general member profile ({general})"[:100], USE_GENERAL,
                            "no profile of this server's own"))
            current = current or USE_GENERAL
    pages = max(1, -(-len(rows) // PER_PAGE))
    index = max(0, min(index, pages - 1))
    chunk = rows[index * PER_PAGE:(index + 1) * PER_PAGE]
    setting = GENERAL if kind == "g" else SETTING
    controls = []
    fields = []
    if chunk:
        controls.append(Control(setting, "pf_set", kind="select", arg=kind, mutates=True, row=0,
                                placeholder=f"Choose the {KINDS[kind]}",
                                options=tuple((label[:100], value, text, value == current)
                                              for label, value, text in chunk)))
    elif choice is not None and choice.others:
        fields.append(("No profile to choose", managed_view.NONE_ELIGIBLE))
    else:
        fields.append(("No profile to choose", "There is no Hermes profile besides `default`. Next step: create one "
                                               "on the host (`hermes profile create <name>`)."))
    if choice is not None and choice.others:
        fields.append(("Not offered", managed_view.not_offered(choice)))
    if pages > 1:
        controls.append(Control(setting, "pf_pick", "Previous", arg=f"{kind}.{(index - 1) % pages}", mutates=True,
                                row=1))
        controls.append(Control(setting, "pf_pick", "Next", arg=f"{kind}.{(index + 1) % pages}", mutates=True,
                                row=1))
    controls.append(Control(SETTING if kind != "g" else GENERAL, "nav", "Back", arg=KEY, row=2))
    if kind != "o":
        fields.append(("What the plugin sets in the profile you choose",
                       ", ".join(managed_view.MEMBER_PROFILE_ENTRIES) + ". Only profiles that pass the check once "
                       "prepared are offered; other findings must be fixed on the host."))
    fields.append(("When it takes effect", RESTART))
    text = f"Choose the {KINDS[kind]}." + (f" Page {index + 1} of {pages}." if pages > 1 else "")
    return Page(f"Choose the {KINDS[kind]}", text, fields, controls)


@action("pf_pick", _setting_of, mutates=True, page=KEY)
async def _pick(ctx: Ctx) -> None:
    kind, _, number = ctx.ref.arg.partition(".")
    try:
        index = int(number or 0)
    except ValueError:
        index = 0
    if kind not in KINDS:
        await ctx.say("This control is not known to this version of the plugin. Next step: run /policy again.")
        return
    root = ctx.binding.root
    try:
        if kind == "o":
            choices = await ctx.slow(lambda: managed_view.profiles(root))
        else:
            choices = await ctx.slow(lambda: managed_view.eligible(root))
    except managed_view.EXPECTED as exc:
        await ctx.show_page(KEY, notice=f"⚠️ The Hermes profiles can't be listed: {managed_view.problem_text(exc)}")
        return
    await ctx.show(pick_page(ctx, kind, choices, index))


def _done(ctx: Ctx, what: str, report) -> str:
    extra = report_notice(report, ctx.guild_id)
    return f"✅ {what} {RESTART}" + (f"\n{extra}" if extra else "")


@action("pf_set", _setting_of, mutates=True, page=KEY)
async def _set(ctx: Ctx) -> None:
    kind = ctx.ref.arg[:1]
    values = list(getattr(ctx.item, "values", None) or [])
    value = str(values[0]) if values else ""
    known = await ctx.slow(lambda: managed_view.profiles(ctx.binding.root))
    binding, guild_id, rev, by = ctx.binding, ctx.guild_id, ctx.ref.rev, ctx.actor.user_id
    if kind == "m":
        if value == USE_GENERAL and ctx.general_profile:
            profile = None
        elif value in known:
            profile = value
        else:
            await ctx.say("That profile does not exist (any more). Nothing was changed. Next step: choose one from "
                          "the list.")
            return
        report = await config_write(
            ctx, SETTING, {"profiles.members": profile},
            lambda: manage.set_profiles(binding.bot_id, guild_id, by=by, members=profile, root=binding.root,
                                        expected_rev=rev, via="discord"), page=KEY)
        target = code(profile) if profile else "the general member profile"
        if report is not None:
            await ctx.show_page(KEY, notice=_done(ctx, f"Members' turns here run in {target}.", report))
        return
    if kind == "o":
        if value != "default" and value not in known:
            await ctx.say("That profile does not exist (any more). Nothing was changed. Next step: choose one from "
                          "the list.")
            return
        profile = None if value == "default" else value
        report = await config_write(
            ctx, SETTING, {"profiles.operators": profile},
            lambda: manage.set_profiles(binding.bot_id, guild_id, by=by, operators=profile, root=binding.root,
                                        expected_rev=rev, via="discord"), page=KEY)
        if report is not None:
            await ctx.show_page(KEY, notice=_done(ctx, f"Operators' turns here run in {code(value)}.", report))
        return
    if kind == "g":
        if value not in known:
            await ctx.say("That profile does not exist (any more). Nothing was changed. Next step: choose one from "
                          "the list.")
            return
        report = await ctx.run_config(
            GENERAL, lambda: manage.set_general_profile(binding.bot_id, value, by=by, root=binding.root,
                                                       via="discord"),
            page=KEY, precheck=lambda: managed_view.preview(binding, managed_view.general_profile(binding.bot_id,
                                                                                                 value)))
        if report is not None:
            await ctx.show_page(KEY, notice=_done(ctx, f"The general member profile is {code(value)}.", report))
        return
    await ctx.say("This control is not known to this version of the plugin. Next step: run /policy again.")


register_panel(Panel(KEY, "Profiles", SETTING, 50, page, summary=summary, needs_report=True))
