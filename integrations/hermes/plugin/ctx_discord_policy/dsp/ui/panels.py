"""Pages of ``/policy``: the page model, the panel registry, the start and status pages, the operator's
lifecycle actions (activate, finish, pause, resume, remove) and the dispatcher.

Two write paths, chosen by the setting a control names (:mod:`.perms`):

* settings of the policy file only (name, wake words, guidance, …): :meth:`Ctx.write` and friends, through
  ``dsp.store.ops``; they refuse every setting that changes Hermes' configuration;
* everything that changes Hermes' configuration (activation, pause, channels, member role, profiles): only an
  operator, only through :mod:`dsp.manage` (:meth:`Ctx.run_config`). The change is first previewed on a copy of
  the policy file (:func:`.managed_view.preview`); a change Hermes' configuration would refuse is refused
  before anything is written.

Settings panels live in :mod:`.pages`, one module each. How a panel is added:

1. a page builder ``def my_page(ctx: Ctx) -> Page`` that lists fields and :class:`Control` s; every control
   names the :mod:`.perms` setting that governs it, so a caller only sees what :data:`perms.TABLE` allows;
2. ``register_panel(Panel(key, title, setting, order, my_page, summary=…))`` — adds the navigation button
   and the summary row on the start page (only for callers who may use ``setting``) and the
   ``/policy page:`` choice;
3. one ``@action(name, setting, mutates=True, page=key)`` handler per control and, for forms,
   :meth:`Ctx.open_modal` plus one ``@modal_action(name, setting, page=key)`` handler;
4. import the module in :mod:`.pages` (``pages/__init__.py``).

The dispatcher (:func:`handle_component`, :func:`handle_modal`) re-resolves the caller's role on every
interaction (the operator list is read from Hermes' configuration each time), refuses a control whose
settings revision is not the server's current one, and takes the server from the interaction, never from the
``custom_id``.
"""

from __future__ import annotations

import asyncio
import io
import logging
import re
import time
from dataclasses import dataclass, field
from datetime import datetime
from typing import Any, Awaitable, Callable, Optional

from .. import config, manage
from ..store import ops
from ..store.file import CORRUPT, DOWNGRADE, ConflictError, Snapshot, StoreError
from ..store.schema import HARD_PROMPT_LIMIT, SchemaError, snowflake
from . import items, managed_view, modals, perms

logger = logging.getLogger("ctx_discord_policy")

VIEW_TIMEOUT = 840.0           # non-persistent fallback: just under Discord's 15-minute interaction token
DEFER_AFTER = 1.5              # seconds a slow step may take before the answer is deferred (Discord allows 3)
DRAFT_TTL = 1800.0             # an activation being prepared is kept this long (process memory only)
DRAFT_MAX = 256
PER_PAGE = 25
_CONTROL = re.compile(r"[\x00-\x1f\x7f\x85  ]+")
_TONES = {"active": 0x2ECC71, "pending": 0x3498DB, "paused": 0xF1C40F, "inactive": 0x95A5A6, "error": 0xE74C3C,
          "neutral": 0x5865F2}
_STYLES = ("primary", "secondary", "success", "danger")


# ── page model ───────────────────────────────────────────────────────────────────────────────────────


@dataclass
class Control:
    setting: str                   # perms key: shown only to callers who may use it, and checked on click
    action: str
    label: str = ""
    arg: str = ""
    kind: str = "button"           # "button" | "select" | "channel_select" | "role_select"
    style: str = "secondary"
    emoji: Optional[Any] = None
    options: tuple = ()            # select: (label, value, description, default[, emoji]) tuples
    placeholder: Optional[str] = None
    mutates: bool = False          # hidden while the store is read-only; refused when the revision changed
    min_values: int = 1
    max_values: int = 1
    defaults: tuple = ()           # channel/role select: preselected ids
    channel_types: tuple = ("text", "news", "forum")
    disabled: bool = False
    row: Optional[int] = None      # 0-4; None = Discord's automatic layout


@dataclass
class Page:
    title: str
    description: str = ""
    fields: list = field(default_factory=list)     # (name, value) pairs
    controls: list = field(default_factory=list)
    tone: str = "neutral"
    footer: str = ""


@dataclass
class Panel:
    key: str                       # navigation argument and /policy page value
    title: str                     # button label and page choice name
    setting: str                   # perms key that governs seeing and changing this panel
    order: int
    build: Callable[["Ctx"], Page]
    emoji: Optional[str] = None
    summary: Optional[Callable[[dict, "Ctx"], str]] = None   # one line on the start page
    needs_report: bool = False     # the page shows the configuration manager's dry run


@dataclass(frozen=True)
class Action:
    name: str
    setting: Any                   # perms key, or callable(ref) -> perms key
    handler: Callable[["Ctx"], Awaitable[None]]
    mutates: bool = False
    page: str = "home"             # page shown again after a conflict


@dataclass(frozen=True)
class ModalAction:
    name: str
    setting: str
    handler: Callable[["Ctx", dict], Awaitable[None]]
    page: str = "home"


PANELS: dict = {}
ACTIONS: dict = {}
MODAL_ACTIONS: dict = {}


def register_panel(panel: Panel) -> Panel:
    if panel.setting not in perms.SETTINGS:
        raise ValueError(f"panel {panel.key}: unknown setting {panel.setting}")
    PANELS[panel.key] = panel
    return panel


def registered_panels() -> list:
    return sorted(PANELS.values(), key=lambda p: (p.order, p.key))


def action(name: str, setting: Any, *, mutates: bool = False, page: str = "home"):
    def decorate(fn):
        ACTIONS[name] = Action(name, setting, fn, mutates, page)
        return fn
    return decorate


def modal_action(name: str, setting: str, *, page: str = "home"):
    def decorate(fn):
        MODAL_ACTIONS[name] = ModalAction(name, setting, fn, page)
        return fn
    return decorate


# ── text helpers ─────────────────────────────────────────────────────────────────────────────────────


def clean(value: Any, limit: int = 100, *, escape: bool = True) -> str:
    """Text from Discord or from server managers, made safe for one line: no control characters or line
    breaks, bounded length and (``escape``) no markdown, mentions or emoji syntax."""
    text = _CONTROL.sub(" ", str(value or "")).strip()
    text = re.sub(r"\s{2,}", " ", text)
    if len(text) > limit:
        text = text[: limit - 1] + "…"
    if escape:
        for ch in "\\*_~`|>[]()#@:<":
            text = text.replace(ch, "\\" + ch)
    return text


def when(iso: Any) -> str:
    try:
        stamp = datetime.fromisoformat(str(iso).replace("Z", "+00:00"))
    except ValueError:
        return ""
    return f"<t:{int(stamp.timestamp())}:R>"


def who(by: Any) -> str:
    text = str(by or "")
    return f"<@{text}>" if snowflake(text) else ("the host command line" if text == "cli" else "someone")


def code(value: Any, limit: int = 64) -> str:
    return f"`{clean(value, limit, escape=False)}`"


def role_text(role: Optional[str], guild_id: str) -> str:
    if not role:
        return "not chosen"
    return "@everyone (everyone in the server)" if str(role) == str(guild_id) else f"<@&{role}>"


def lines_block(lines: list, limit: int = 1000) -> str:
    text = "\n".join(str(line) for line in lines)
    if len(text) > limit - 8:
        text = text[: limit - 12] + "\n…"
    return f"```\n{text}\n```"


_STATE_WORD = {"unbound": "not active", "pending": "activation started", "active": "active", "paused": "paused"}


# ── activation drafts (the operator's choices before anything is written) ────────────────────────────


@dataclass
class Draft:
    token: str
    guild_id: str
    user_id: str
    role: Optional[str] = None
    members: Optional[str] = None      # chosen member profile; None: the stored one or the general profile
    created: float = field(default_factory=time.monotonic)


class Drafts:
    """Activations being prepared, per binding, in process memory (a restart drops them: start again)."""

    def __init__(self) -> None:
        self._drafts: dict[str, Draft] = {}

    def new(self, guild_id: str, user_id: str, **values: Any) -> Draft:
        self._prune()
        token = items.token()
        draft = Draft(token, str(guild_id), str(user_id), **values)
        self._drafts[token] = draft
        return draft

    def get(self, token: str, guild_id: str, user_id: str) -> Optional[Draft]:
        self._prune()
        draft = self._drafts.get(str(token))
        if draft is None or draft.guild_id != str(guild_id) or draft.user_id != str(user_id):
            return None
        return draft

    def drop(self, token: str) -> None:
        self._drafts.pop(str(token), None)

    def _prune(self) -> None:
        now = time.monotonic()
        for key, draft in list(self._drafts.items()):
            if now - draft.created > DRAFT_TTL:
                self._drafts.pop(key, None)
        while len(self._drafts) >= DRAFT_MAX:
            self._drafts.pop(next(iter(self._drafts)))


# ── interaction context ──────────────────────────────────────────────────────────────────────────────


class _NotStarted(Exception):
    """The preview refused a configuration change: nothing was written."""

    def __init__(self, cause: BaseException) -> None:
        super().__init__(str(cause))
        self.cause = cause


@dataclass
class Ctx:
    binding: Any
    interaction: Any
    guild_id: str
    actor: perms.Actor
    snapshot: Snapshot
    ref: Optional[items.Ref] = None
    item: Any = None
    origin_view: Any = None        # non-persistent strategy: the view this interaction came from
    deferred_update: bool = False  # a slow step deferred the in-place update
    page_arg: str = ""             # page-local state for the next render (e.g. a list page number)
    report: Any = None             # the configuration manager's dry run (loaded for pages that show it)
    report_error: str = ""
    report_loaded: bool = False

    @property
    def discord(self) -> Any:
        return self.binding.discord

    @property
    def bot_id(self) -> str:
        return self.binding.bot_id

    @property
    def guild(self) -> Optional[dict]:
        return self.snapshot.guild(self.bot_id, self.guild_id)

    @property
    def state(self) -> str:
        return self.snapshot.guild_state(self.bot_id, self.guild_id)

    @property
    def rev(self) -> int:
        return self.snapshot.guild_rev(self.bot_id, self.guild_id)  # never repeats across a purge

    @property
    def general_profile(self) -> Optional[str]:
        bot = (self.snapshot.data.get("bots") or {}).get(self.bot_id) or {}
        return bot.get("general_profile")

    @property
    def guild_name(self) -> str:
        """Server name for embed titles (titles render no mentions; cleaned, not escaped)."""
        guild = getattr(self.interaction, "guild", None)
        name = getattr(guild, "name", None)
        return clean(name, 80, escape=False) if name else "this server"

    def may(self, key: str) -> bool:
        return perms.may(self.actor, key)

    def settings(self) -> dict:
        """The operator's global settings as the prompt engine reads them."""
        root = self.binding.root
        return {key: config.setting(root, key) for key in ("frame_prompt", "operator_label",
                                                           "guild_prompt_max_chars", "notify_operators")}

    def refresh(self) -> None:
        """Re-read the store and the caller's role (after a write or a conflict)."""
        self.snapshot = self.binding.store.read()
        self.actor = perms.from_interaction(self.interaction, owner_home=self.binding.root, guild_config=self.guild)
        self.report, self.report_error, self.report_loaded = None, "", False

    # ── responding ──

    async def say(self, text: str) -> None:
        """A short ephemeral answer in a new message (refusals, results); the panel stays as it is."""
        response = self.interaction.response
        if response.is_done():
            await self.interaction.followup.send(text, ephemeral=True)
        else:
            await response.send_message(text, ephemeral=True)

    refuse = say

    def _in_place(self) -> bool:
        return (getattr(self.interaction, "message", None) is not None
                and _interaction_kind(self.interaction) in ("component", "modal_submit"))

    def _retire_origin_view(self) -> None:
        # Non-persistent strategy only: the replaced view must stop now, or its later timeout removes the
        # (type, custom_id) keys it shares with the new panel on the same message (discord.py ViewStore).
        old = self.origin_view or getattr(self.item, "view", None)
        if not self.binding.persistent and old is not None and hasattr(old, "stop"):
            old.stop()

    async def show(self, page: Page, *, notice: str = "", new_message: bool = False) -> None:
        payload = render(self, page, notice=notice)
        response = self.interaction.response
        in_place = not new_message and self._in_place()
        if in_place:
            self._retire_origin_view()
        if in_place and self.deferred_update:
            await self.interaction.edit_original_response(**payload)
        elif response.is_done():
            await self.interaction.followup.send(ephemeral=True, **payload)
        elif in_place:
            await response.edit_message(**payload)
        else:
            await response.send_message(ephemeral=True, **payload)

    async def open_modal(self, spec: Any) -> None:
        """Open a form as the answer to this click (a modal must be the first response)."""
        modal = modals.build(self.discord, spec, guild_id=self.guild_id, rev=self.rev, opener_id=self.actor.user_id,
                             modern=self.binding.modern)
        modal.origin_view = getattr(self.item, "view", None)
        await self.interaction.response.send_modal(modal)

    async def acknowledge(self) -> None:
        """Answer now, update later (slow work: store lock, Hermes' configuration, downloads)."""
        if self.interaction.response.is_done():
            return
        if self._in_place():
            await self.interaction.response.defer()
            self.deferred_update = True
        else:
            await self.interaction.response.defer(ephemeral=True, thinking=True)

    async def send_file(self, text: str, name: str, data: bytes) -> None:
        """A new ephemeral message with one attached file (previews, downloads)."""
        file = self.discord.File(io.BytesIO(data), filename=name)
        if self.interaction.response.is_done():
            await self.interaction.followup.send(text, file=file, ephemeral=True)
        else:
            await self.interaction.response.send_message(text, file=file, ephemeral=True)

    async def slow(self, fn: Callable[[], Any]) -> Any:
        """Run blocking work off the event loop; acknowledge first when it takes longer than :data:`DEFER_AFTER`."""
        task = asyncio.ensure_future(asyncio.to_thread(fn))
        done, _ = await asyncio.wait({task}, timeout=DEFER_AFTER)
        if not done:
            await self.acknowledge()
        return await task

    async def load_report(self) -> None:
        """The configuration manager's dry run for the pages that show it (once per interaction)."""
        if self.report_loaded:
            return
        self.report_loaded = True
        try:
            self.report = await self.slow(lambda: managed_view.dry_run(self.binding))
            self.report_error = ""
        except managed_view.EXPECTED as exc:
            self.report, self.report_error = None, managed_view.problem_text(exc)
        except Exception:
            logger.exception("ctx_discord_policy: the dry run for /policy failed")
            self.report, self.report_error = None, "an unexpected error (details in the host log)"

    async def page(self, key: str) -> Page:
        key = shown_page(self, key)
        panel = PANELS.get(key)
        if key in REPORT_PAGES or (panel is not None and panel.needs_report):
            await self.load_report()
        return build_page(self, key)

    async def show_page(self, key: str, *, notice: str = "") -> None:
        await self.show(await self.page(key), notice=notice)

    # ── writing the policy file (settings without effect on Hermes' configuration) ──

    async def _guard(self, setting: str, paths: Any) -> bool:
        try:
            perms.check_write(self.actor, setting, paths)
        except perms.Refused as exc:
            await self.refuse(str(exc))
            return False
        if setting in perms.CONFIG_SETTINGS:
            await self.refuse(f"Internal error: {setting} changes Hermes' configuration and is not saved this way; "
                              "nothing was saved.")
            return False
        if self.state == "unbound":
            await self.refuse("Nothing was saved: the policy is not active in this server, so its settings can't "
                              "be changed. Next step: ask the bot's operator to activate it.")
            return False
        return True

    async def write(self, setting: str, changes: dict, *, expected_rev: int, page: str) -> bool:
        """Write settings through the one guarded path; answers refusals and conflicts itself."""
        if not await self._guard(setting, changes):
            return False
        # The operator's guidance cap binds guidance writes; a guidance that predates a lowered cap must not
        # block every other setting of the server (the turn context shortens it to the cap).
        cap = self.binding.prompt_cap() if "prompts.guild" in changes else HARD_PROMPT_LIMIT
        return await self._commit(lambda: ops.update_fields(self.binding.store, self.bot_id, self.guild_id, changes,
                                                            by=self.actor.user_id, expected_rev=expected_rev,
                                                            prompt_cap=cap),
                                  page, setting=setting, paths=list(changes))

    async def reset(self, setting: str, paths: list, *, expected_rev: int, page: str) -> bool:
        """Put ``paths`` back to their defaults (``ops.reset_fields``), with the same guards as :meth:`write`."""
        written = list(paths) + (["prompts.history"] if "prompts.guild" in paths else [])
        if not await self._guard(setting, written):
            return False
        cap = self.binding.prompt_cap() if "prompts.guild" in paths else HARD_PROMPT_LIMIT
        return await self._commit(lambda: ops.reset_fields(self.binding.store, self.bot_id, self.guild_id, paths,
                                                           by=self.actor.user_id, via="discord",
                                                           expected_rev=expected_rev, prompt_cap=cap),
                                  page, setting=setting, paths=list(paths))

    async def write_guidance(self, text: Optional[str], *, expected_rev: int, page: str,
                             restore: Optional[str] = None) -> bool:
        """Set (or, with ``restore`` = version id, restore) the server guidance through ``ops``."""
        if not await self._guard("guidance", ["prompts.guild", "prompts.history"]):
            return False
        cap = self.binding.prompt_cap()
        store, bot, guild, by = self.binding.store, self.bot_id, self.guild_id, self.actor.user_id
        if restore is not None:
            run = lambda: ops.restore_guidance(store, bot, guild, restore, by=by, via="discord",  # noqa: E731
                                               expected_rev=expected_rev, prompt_cap=cap)
        else:
            run = lambda: ops.set_guidance(store, bot, guild, text, by=by, via="discord",  # noqa: E731
                                           expected_rev=expected_rev, prompt_cap=cap)
        return await self._commit(run, page, setting="guidance", paths=["prompts.guild"])

    async def _commit(self, run: Callable[[], Snapshot], page: str, *, setting: str = "", paths: Any = ()) -> bool:
        before = self.guild
        try:
            await self.slow(lambda: _from_discord(run))
        except ConflictError:
            await self.conflict(page)
            return False
        except SchemaError as exc:  # a value the schema refuses (message names the setting, never a path on disk)
            await self.refuse(f"Nothing was saved: {exc}. Next step: run /policy again and choose another value.")
            return False
        except (StoreError, OSError) as exc:
            # Lock timeouts, a damaged or newer file, a full disk: details stay in the host log.
            logger.warning("ctx_discord_policy: write refused for guild %s: %s", self.guild_id, exc)
            await self.refuse("Nothing was saved: the policy file on the host can't be written right now. "
                              "Next step: try again in a moment; if this keeps happening, tell the bot's operator.")
            return False
        self.refresh()
        self._changed(setting, paths, before)
        return True

    def _changed(self, setting: str, paths: Any, before: Optional[dict]) -> None:
        try:
            self.binding.changed(self, setting, list(paths), before, self.guild)
        except Exception:  # audit and operator messages must never undo or hide a saved change
            logger.warning("ctx_discord_policy: change notification failed", exc_info=True)

    # ── changing Hermes' configuration (operators only, through dsp.manage) ──

    async def run_config(self, setting: str, job: Callable[[], Any], *, page: str, paths: Any = (),
                         precheck: Optional[Callable[[], Any]] = None, fail_page: Optional[str] = None) -> Any:
        """Run one operator action of :mod:`dsp.manage` and answer every failure. Returns its report, or None
        when it was refused or failed (the caller has nothing more to say then).

        ``precheck`` (usually :func:`.managed_view.preview` of the change) runs first in the same worker; when it
        refuses, nothing is written and the panel ``fail_page`` (default ``page``) says why. A failure of the
        action itself shows the start page with the state the policy file and Hermes' configuration hold
        after it, never a page that pretends the action happened."""
        try:
            perms.require_config(self.actor, setting)
        except perms.Refused as exc:
            await self.refuse(str(exc))
            return None
        before = self.guild

        def work() -> Any:
            if precheck is not None:
                try:
                    precheck()
                except managed_view.EXPECTED as exc:
                    raise _NotStarted(exc) from exc
            with ops.origin("discord"):
                return job()

        try:
            report = await self.slow(work)
        except ConflictError:
            await self.conflict(page)
            return None
        except _NotStarted as exc:
            self.refresh()
            await self.show_page(fail_page or page, notice=f"⚠️ Nothing was changed: "
                                                           f"{managed_view.problem_text(exc.cause)}")
            return None
        except managed_view.EXPECTED as exc:
            self.refresh()
            await self.show_page("home", notice=(f"⚠️ Not done: {managed_view.problem_text(exc)}\nThe page below "
                                                 "shows what the policy file and Hermes' configuration hold now."))
            return None
        except Exception:
            logger.exception("ctx_discord_policy: /policy action %s failed", setting)
            self.refresh()
            await self.show_page("home", notice=("⚠️ Not done: an unexpected error (details in the host log). The "
                                                 "page below shows what the policy file and Hermes' configuration "
                                                 "hold now."))
            return None
        self.refresh()
        self._changed(setting, paths, before)
        return report

    async def conflict(self, page: str) -> None:
        self.refresh()
        guild = self.guild or {}
        by = who(guild.get("updated_by"))
        stamp = when(guild.get("updated_at"))
        await self.show(await self.page(page), notice=(
            f"⚠️ Not saved: {by} changed this server's settings {stamp} after this panel was opened. "
            "The panel now shows the current settings; review them and try again."))


def _from_discord(run: Callable[[], Snapshot]) -> Snapshot:
    """Run one store write with the audit origin ``discord``."""
    with ops.origin("discord"):
        return run()


def describe_change(ctx: "Ctx", setting: str, paths: list, before: Optional[dict], after: Optional[dict]) -> str:
    """One audit line: who changed which settings — names only, never values (guidance: size and version)."""
    label = perms.SETTINGS[setting].label if setting in perms.SETTINGS else "settings"
    names = sorted({p.split(".")[-1].replace("_", " ") for p in paths if p != "state"})
    if "state" in paths:
        state = (after or {}).get("state", "deleted") if after else "deleted"
        return f"<@{ctx.actor.user_id}> set the server policy to **{_STATE_WORD.get(state, state)}** (/policy)."
    text = f"<@{ctx.actor.user_id}> changed {label} in /policy"
    if "prompts.guild" in paths:
        guidance = ((after or {}).get("prompts") or {}).get("guild") or ""
        text += f": {len(guidance)} characters" + (f", version {ops.guidance_digest(guidance)[:12]}" if guidance
                                                     else " (now empty)")
    elif names:
        text += f": {', '.join(names)}"
    return text + "."


def _interaction_kind(interaction: Any) -> str:
    kind = getattr(interaction, "type", None)
    return str(getattr(kind, "name", kind) or "")


# ── rendering (one derivation of visibility: perms.may on each control's setting) ────────────────────


def visible_controls(ctx: Ctx, page: Page) -> list:
    out = []
    for control in page.controls:
        if not ctx.may(control.setting):
            continue
        if control.mutates and not ctx.snapshot.writable:
            continue
        out.append(control)
    return out


def _item(ctx: Ctx, control: Control) -> Any:
    discord = ctx.discord
    custom_id = items.encode(ctx.guild_id, control.action, control.arg, ctx.rev)
    if control.kind == "select":
        options = [discord.SelectOption(label=str(opt[0])[:100], value=str(opt[1]),
                                        description=(str(opt[2])[:100] if opt[2] else None),
                                        default=bool(opt[3]), emoji=(opt[4] if len(opt) > 4 else None))
                   for opt in control.options]
        item = discord.ui.Select(custom_id=custom_id, options=options, placeholder=control.placeholder,
                                 min_values=min(control.min_values, len(options)),
                                 max_values=min(control.max_values, len(options)), disabled=control.disabled,
                                 row=control.row)
    elif control.kind == "channel_select":
        types = [getattr(discord.ChannelType, t) for t in control.channel_types]
        item = discord.ui.ChannelSelect(custom_id=custom_id, channel_types=types, placeholder=control.placeholder,
                                        min_values=control.min_values, max_values=control.max_values,
                                        default_values=[discord.Object(id=int(i), type=discord.abc.GuildChannel)
                                                        for i in control.defaults],
                                        disabled=control.disabled, row=control.row)
    elif control.kind == "role_select":
        item = discord.ui.RoleSelect(custom_id=custom_id, placeholder=control.placeholder,
                                     min_values=control.min_values, max_values=control.max_values,
                                     default_values=[discord.Object(id=int(i), type=discord.Role)
                                                     for i in control.defaults],
                                     disabled=control.disabled, row=control.row)
    else:
        style = getattr(discord.ButtonStyle, control.style if control.style in _STYLES else "secondary")
        item = discord.ui.Button(custom_id=custom_id, label=control.label[:80], style=style, emoji=control.emoji,
                                 disabled=control.disabled, row=control.row)
    if ctx.binding.persistent:
        return items.component_class(discord)(item)

    async def callback(interaction: Any, _item: Any = item) -> None:
        await items.dispatch(interaction, _item)

    item.callback = callback
    return item


def render(ctx: Ctx, page: Page, *, notice: str = "") -> dict:
    discord = ctx.discord
    description = "\n\n".join(part for part in (notice, page.description) if part)
    embed = discord.Embed(title=page.title[:256], description=description[:4000] or None,
                          colour=_TONES.get(page.tone, _TONES["neutral"]))
    for name, value in page.fields[:25]:
        embed.add_field(name=str(name)[:256], value=(str(value) or "—")[:1024], inline=False)
    if page.footer:
        embed.set_footer(text=page.footer[:2048])
    # Persistent panels never time out: discord.py drops the dynamic-item registration of a view that
    # stops, so a stopping panel would disarm every persistent control in the process.
    view = discord.ui.View(timeout=None if ctx.binding.persistent else VIEW_TIMEOUT)
    for control in visible_controls(ctx, page)[:25]:
        view.add_item(_item(ctx, control))
    return {"embed": embed, "view": view}


# ── summaries on the start page (each row governed by one perms setting) ─────────────────────────────


def summary_rows(ctx: "Ctx") -> list:
    guild = ctx.guild
    if not guild:
        return []
    out = []
    for panel in registered_panels():
        if panel.summary is not None and ctx.may(panel.setting):
            out.append((("🔒 " if _locked(panel.setting) else "") + panel.title, panel.summary(guild, ctx)))
    return out


def operators_readable(ctx: Ctx) -> bool:
    return bool(perms.operator_list(ctx.binding.root)[1])


def _locked(key: str) -> bool:
    return perms.SETTINGS[key].roles == frozenset({perms.OPERATOR})


def _operators_line(ctx: Ctx) -> str:
    found, readable = perms.operator_list(ctx.binding.root)
    if not readable:
        return ("can't be read: the bot's Hermes configuration on the host is damaged; nobody is operator until "
                "it is repaired")
    if not found:
        return "none configured: nobody can activate the policy (set in the Hermes configuration on the host)"
    return f"{len(found)} configured (in the Hermes configuration on the host)"


def _profiles_line(ctx: Ctx) -> str:
    guild = ctx.guild or {}
    profiles = guild.get("profiles") or {}
    members = profiles.get("members")
    general = ctx.general_profile
    member_text = code(members) if members else (f"{code(general)} (the general member profile)" if general
                                                 else "not chosen")
    return f"members: {member_text} · operators: {code(profiles.get('operators') or 'default')}"


def _member_profile(ctx: Ctx) -> Optional[str]:
    return ((ctx.guild or {}).get("profiles") or {}).get("members") or ctx.general_profile


def _members_word(ctx: Ctx) -> str:
    """Whether members are let in, without the host's details (for server managers)."""
    if ctx.report is not None and ctx.guild_id in (ctx.report.allowlisted or {}) \
            and ctx.guild_id not in ctx.report.admitted:
        return "let in by a setting on the host that the policy does not control (the operator can change it)"
    if ctx.state == "paused":
        return "not let in: the policy is paused here"
    if ctx.report is None:
        return "unknown right now"
    return "let in" if ctx.guild_id in ctx.report.admitted else "not let in yet"


def _config_line(ctx: Ctx) -> str:
    if ctx.report is None:
        return f"could not be checked: {ctx.report_error or 'unknown'}"
    if not ctx.report.changes:
        return "matches the policy"
    count = len(ctx.report.changes)
    text = (f"{count} entr{'ies differ' if count != 1 else 'y differs'} from the policy; they are written by the "
            "next operator action (or **Apply configuration** on the status page)")
    if ctx.report.restart_needed:
        text += "; some take effect only after a gateway restart"
    return text


# ── pages ────────────────────────────────────────────────────────────────────────────────────────────


def _nav(panel: Panel) -> Control:
    label = ("🔒 " if _locked(panel.setting) else "") + panel.title
    return Control(panel.setting, "nav", label, arg=panel.key, emoji=panel.emoji)


def _head(ctx: Ctx) -> str:
    state = ctx.state
    if state == "unbound":
        if ctx.actor.is_operator:
            return ("**Not active.** The bot treats this server as Hermes' configuration says, without this policy. "
                    "Activating chooses who the bot answers here (a role) and the restricted Hermes profile their "
                    "turns run in, and writes that into Hermes' configuration.")
        return "**Not active.** Only the bot's operator can activate it here."
    if state == "pending":
        return ("**Activation started.** Hermes' configuration has this server's routes; members are let in once "
                "the gateway has restarted and an operator finishes the activation.")
    if state == "paused":
        return "**Paused.** Members are not let in; the settings and the routes are kept."
    return "**Active.**"


def home_page(ctx: Ctx) -> Page:
    title = f"Server policy — {ctx.guild_name}"
    snap = ctx.snapshot
    status_button = Control("status.summary", "nav", "Status", arg="status")
    if snap.state == CORRUPT:
        return Page(title, ("**The policy file on the host is damaged.** Nothing can be changed here until the "
                            "operator repairs it (`hermes ctx-discord-policy status` on the host shows the "
                            "details). Hermes' configuration is not changed by this plugin meanwhile."), [],
                    [status_button], tone="error")
    if snap.state == DOWNGRADE:
        return Page(title, ("**The policy file was written by a newer version of this plugin.** This version only "
                            "reads it and changes nothing; the operator can restore the newer version or repair the "
                            "file on the host."), [], [status_button], tone="error")
    state, guild = ctx.state, ctx.guild
    description = _head(ctx)
    if guild and guild.get("updated_at") and state != "unbound":
        description += f"\nLast change by {who(guild.get('updated_by'))} {when(guild.get('updated_at'))}."
    if not operators_readable(ctx):
        description += ("\n\n⚠️ The bot's operator list can't be read right now (its Hermes configuration on the "
                        "host is damaged), so nobody is treated as operator until it is repaired.")
    fields: list = []
    if ctx.actor.is_operator:
        fields.append(("Members", managed_view.members_line(ctx.report, ctx.guild_id, state)))
    elif state != "unbound":
        fields.append(("Members", _members_word(ctx)))
    if ctx.actor.is_operator and guild:
        role = (guild.get("admission") or {}).get("member_role")
        fields.append(("Member role", role_text(role, ctx.guild_id)))
        fields.append(("Profiles", _profiles_line(ctx)))
    if ctx.actor.is_operator:
        fields.append(("Hermes' configuration", _config_line(ctx)))
    controls: list = []
    if state == "unbound":
        controls += [Control("guild.activate", "act", "Activate…", style="primary", mutates=True),
                     Control("guild.request", "request", "Ask the operator to activate", style="primary")]
        if guild is not None:
            controls.append(Control("guild.unbind", "rm", "Delete settings…", mutates=True))
        controls.append(status_button)
        return Page(title, description, fields, controls, tone="inactive",
                    footer=f"Settings revision {ctx.rev}" if guild else "")
    fields += summary_rows(ctx)
    controls += [_nav(p) for p in registered_panels()]
    controls.append(status_button)
    admitted = ctx.report is not None and ctx.guild_id in ctx.report.admitted
    if state == "pending" or (state == "active" and not admitted):
        controls.append(Control("guild.activate", "fin", "Finish activation", style="success", mutates=True))
    if state == "active":
        controls.append(Control("guild.pause", "pause", "Pause", style="danger", mutates=True))
    if state == "paused":
        controls.append(Control("guild.pause", "resume", "Resume", style="success", mutates=True))
    controls.append(Control("guild.unbind", "rm", "Remove…", mutates=True))
    return Page(title, description, fields, controls, tone=state, footer=f"Settings revision {ctx.rev}")


def status_page(ctx: Ctx) -> Page:
    state = ctx.state
    fields = [("Policy in this server", _STATE_WORD.get(state, state))]
    controls = []
    if ctx.may("status.full"):
        report = ctx.report
        guild = ctx.guild or {}
        fields.append(("Members", managed_view.members_line(report, ctx.guild_id, state)))
        if guild:
            fields.append(("Member role", role_text((guild.get("admission") or {}).get("member_role"), ctx.guild_id)))
            fields.append(("Profiles", _profiles_line(ctx)))
        member_profile = _member_profile(ctx)
        if report is not None and member_profile:
            fields.append((f"Member profile {code(member_profile)}",
                           managed_view.check_line(report.checks.get(member_profile), 1000)))
        fields.append(("Hermes' configuration", _config_line(ctx)))
        if report is not None and report.changes:
            fields.append(("Entries that differ", lines_block(report.lines())))
        if report is not None and report.problems:
            fields.append(("Problems", "\n".join(f"• {clean(p, 300, escape=False)}" for p in report.problems)[:1024]))
        if report is not None and report.notes:
            fields.append(("Notes", "\n".join(f"• {clean(n, 300, escape=False)}" for n in report.notes)[:1024]))
        fields.append(("Operators", _operators_line(ctx)))
        fields.append(("This interface", ctx.binding.caps.reason))
        fields.append(("Policy file", ctx.snapshot.state + (f": {clean(ctx.snapshot.error, 200)}"
                                                            if ctx.snapshot.error else "")))
        if report is not None and report.changes:
            controls.append(Control("config.apply", "cfg_apply", "Apply configuration", style="primary",
                                    mutates=True))
        description = ("What the policy wants and what Hermes' configuration holds, as the configuration manager "
                       "checks it now (nothing is written by this page).")
    else:
        if state != "unbound":
            fields.append(("Members", _members_word(ctx)))
        description = "The operator sees the details."
    controls.append(Control("panel.open", "nav", "Back", arg="home"))
    return Page("Policy status", description, fields, controls)


SPECIAL_PAGES = {"home": ("panel.open", home_page), "status": ("status.summary", status_page)}
REPORT_PAGES = frozenset(SPECIAL_PAGES)


def page_setting(key: str) -> Optional[str]:
    if key in SPECIAL_PAGES:
        return SPECIAL_PAGES[key][0]
    panel = PANELS.get(key)
    return panel.setting if panel else None


def shown_page(ctx: Ctx, key: str) -> str:
    """The page ``key`` shows: a settings panel of a server without active settings shows the start page."""
    if key in SPECIAL_PAGES:
        return key
    if key not in PANELS or not ctx.guild or ctx.state == "unbound":
        return "home"
    return key


def build_page(ctx: Ctx, key: str) -> Page:
    key = shown_page(ctx, key)
    if key in SPECIAL_PAGES:
        return SPECIAL_PAGES[key][1](ctx)
    return PANELS[key].build(ctx)


# ── activation (operator): choose role and member profile, preview, activate, finish ─────────────────


def _draft_for(ctx: Ctx) -> Optional[Draft]:
    return ctx.binding.drafts.get(ctx.ref.arg.split(".")[0], ctx.guild_id, ctx.actor.user_id)


async def _expired(ctx: Ctx) -> None:
    await ctx.show_page("home", notice="This activation was started too long ago or by someone else. Nothing was "
                                       "changed. Next step: press **Activate…** again.")


def role_page(ctx: Ctx, draft: Draft) -> Page:
    return Page(f"Activate in {ctx.guild_name}: member role", (
        "Who should the bot answer in this server? Members with this role are let in through Hermes' Discord "
        "allowlist once the activation is finished; their turns run in a restricted Hermes profile. "
        "**@everyone** lets in everyone in the server."), [], [
        Control("guild.activate", "act_role", kind="role_select", arg=draft.token, mutates=True, row=0,
                placeholder="Choose the member role"),
        Control("guild.activate", "act_all", "@everyone", arg=draft.token, mutates=True, row=1),
        Control("panel.open", "nav", "Cancel", arg="home", row=1),
    ], tone="inactive")


def profile_options(choice: Any, index: int, current: Optional[str]) -> tuple[tuple, int, int]:
    """The select options of one page of the profiles that can be chosen (``managed_view.eligible``)."""
    names = list(choice.eligible)
    pages = max(1, -(-len(names) // PER_PAGE))
    index = max(0, min(index, pages - 1))
    chunk = names[index * PER_PAGE:(index + 1) * PER_PAGE]
    options = tuple((name[:100], name, managed_view.eligible_text(name, choice), name == current) for name in chunk)
    return options, index, pages


def profile_page(ctx: Ctx, draft: Draft, choice: Any, index: int = 0) -> Page:
    options, index, pages = profile_options(choice, index, draft.members)
    fields = [("What the plugin sets in the profile you choose",
               "\n".join(f"• {entry}" for entry in managed_view.MEMBER_PROFILE_ENTRIES)
               + "\nOnly profiles that pass the check once prepared are offered; other findings must be fixed on the "
                 "host.")]
    controls = []
    if options:
        controls.append(Control("guild.activate", "act_prof", kind="select", arg=draft.token, mutates=True, row=0,
                                placeholder="Choose the member profile", options=options))
    elif choice.others:
        fields.insert(0, ("No profile to choose", managed_view.NONE_ELIGIBLE + " Then press **Activate…** again."))
    else:
        fields.insert(0, ("No profile to choose", "There is no Hermes profile besides `default`. Next step: create "
                                                  "one on the host (`hermes profile create <name>`), then press "
                                                  "**Activate…** again."))
    if choice.others:
        fields.append(("Not offered", managed_view.not_offered(choice)))
    if pages > 1:
        controls.append(Control("guild.activate", "act_pp", "Previous", arg=f"{draft.token}.{(index - 1) % pages}",
                                mutates=True, row=1))
        controls.append(Control("guild.activate", "act_pp", "Next", arg=f"{draft.token}.{(index + 1) % pages}",
                                mutates=True, row=1))
    controls.append(Control("panel.open", "nav", "Cancel", arg="home", row=2))
    text = ("Members' turns in this server run in this Hermes profile: its tools, model and memory. It must be a "
            "restricted profile (never `default`).")
    if pages > 1:
        text += f" Page {index + 1} of {pages}."
    return Page(f"Activate in {ctx.guild_name}: member profile", text, fields, controls, tone="inactive")


def preview_page(ctx: Ctx, draft: Draft, members: str, report: Any, error: str) -> Page:
    guild = ctx.guild or {}
    owner = (guild.get("profiles") or {}).get("operators") or "default"
    fields = [("Member role", role_text(draft.role, ctx.guild_id)),
              ("Member profile", code(members) + ("" if report is None else
                                                  " — " + managed_view.check_line(report.checks.get(members), 900))),
              ("Operators' turns here run in", code(owner))]
    controls = []
    if error:
        fields.append(("Can't activate", clean(error, 1000, escape=False)))
    else:
        if report.changes:
            fields.append(("Hermes' configuration that is written now", lines_block(report.lines())))
        if report.problems:
            fields.append(("Problems", "\n".join(f"• {clean(p, 300, escape=False)}" for p in report.problems)[:1024]))
        if report.notes:
            fields.append(("Notes", "\n".join(f"• {clean(n, 300, escape=False)}" for n in report.notes)[:1024]))
        controls.append(Control("guild.activate", "act_ok", "Activate", arg=draft.token, style="primary",
                                mutates=True, row=0))
    controls += [Control("guild.activate", "act_chrole", "Change role…", arg=draft.token, mutates=True, row=1),
                 Control("guild.activate", "act_chprof", "Change profile…", arg=draft.token, mutates=True, row=1),
                 Control("panel.open", "nav", "Cancel", arg="home", row=1)]
    return Page(f"Activate the policy in {ctx.guild_name}?", (
        "**Activate** writes the routes of this server and the operators' admin lists into Hermes' configuration. "
        "Members are not let in yet: restart the gateway, then press **Finish activation**."), fields, controls,
        tone="error" if error else "pending")


async def _activation_step(ctx: Ctx, draft: Draft, *, profile_index: int = 0) -> None:
    if not draft.role:
        await ctx.show(role_page(ctx, draft))
        return
    members = draft.members or _member_profile(ctx)
    if not members:
        try:
            choice = await ctx.slow(lambda: managed_view.eligible(ctx.binding.root))
        except managed_view.EXPECTED as exc:
            await ctx.show_page("home", notice=f"⚠️ The Hermes profiles can't be listed: "
                                               f"{managed_view.problem_text(exc)}")
            return
        await ctx.show(profile_page(ctx, draft, choice, profile_index))
        return
    change = managed_view.activation(ctx.bot_id, ctx.guild_id, role=draft.role, members=members)
    try:
        report, error = await ctx.slow(lambda: managed_view.preview(ctx.binding, change)), ""
    except managed_view.EXPECTED as exc:
        report, error = None, managed_view.problem_text(exc)
    await ctx.show(preview_page(ctx, draft, members, report, error))


@action("act", "guild.activate", mutates=True)
async def _act(ctx: Ctx) -> None:
    if ctx.state != "unbound":
        await ctx.show_page("home", notice=f"Nothing to activate: the policy is {_STATE_WORD[ctx.state]} here.")
        return
    guild = ctx.guild or {}
    draft = ctx.binding.drafts.new(ctx.guild_id, ctx.actor.user_id,
                                   role=(guild.get("admission") or {}).get("member_role"),
                                   members=(guild.get("profiles") or {}).get("members"))
    await _activation_step(ctx, draft)


@action("act_role", "guild.activate", mutates=True)
async def _act_role(ctx: Ctx) -> None:
    from .pages.common import foreign, guild_role_ids, selected_ids

    draft = _draft_for(ctx)
    if draft is None:
        await _expired(ctx)
        return
    chosen = selected_ids(ctx.item)[:1]
    if not chosen or foreign(chosen, guild_role_ids(ctx)):
        await ctx.say("That role is not a role of this server. Nothing was changed. Next step: choose a role of "
                      "this server.")
        return
    draft.role = chosen[0]
    await _activation_step(ctx, draft)


@action("act_all", "guild.activate", mutates=True)
async def _act_all(ctx: Ctx) -> None:
    draft = _draft_for(ctx)
    if draft is None:
        await _expired(ctx)
        return
    draft.role = ctx.guild_id                     # the @everyone role has the server's id
    await _activation_step(ctx, draft)


@action("act_prof", "guild.activate", mutates=True)
async def _act_prof(ctx: Ctx) -> None:
    draft = _draft_for(ctx)
    if draft is None:
        await _expired(ctx)
        return
    values = list(getattr(ctx.item, "values", None) or [])
    name = str(values[0]) if values else ""
    known = await ctx.slow(lambda: managed_view.profiles(ctx.binding.root))
    if name not in known:
        await ctx.say("That profile does not exist (any more). Nothing was changed. Next step: choose one from "
                      "the list.")
        return
    draft.members = name
    await _activation_step(ctx, draft)


@action("act_pp", "guild.activate", mutates=True)
async def _act_pp(ctx: Ctx) -> None:
    draft = _draft_for(ctx)
    if draft is None:
        await _expired(ctx)
        return
    try:
        index = int(ctx.ref.arg.split(".")[1])
    except (IndexError, ValueError):
        index = 0
    await _activation_step(ctx, draft, profile_index=index)


@action("act_chrole", "guild.activate", mutates=True)
async def _act_chrole(ctx: Ctx) -> None:
    draft = _draft_for(ctx)
    if draft is None:
        await _expired(ctx)
        return
    draft.role = None
    await _activation_step(ctx, draft)


@action("act_chprof", "guild.activate", mutates=True)
async def _act_chprof(ctx: Ctx) -> None:
    draft = _draft_for(ctx)
    if draft is None:
        await _expired(ctx)
        return
    try:
        choice = await ctx.slow(lambda: managed_view.eligible(ctx.binding.root))
    except managed_view.EXPECTED as exc:
        await ctx.show_page("home", notice=f"⚠️ The Hermes profiles can't be listed: {managed_view.problem_text(exc)}")
        return
    await ctx.show(profile_page(ctx, draft, choice))


@action("act_ok", "guild.activate", mutates=True)
async def _act_ok(ctx: Ctx) -> None:
    draft = _draft_for(ctx)
    if draft is None or not draft.role:
        await _expired(ctx)
        return
    if ctx.state != "unbound":
        await ctx.show_page("home", notice=f"Nothing to activate: the policy is {_STATE_WORD[ctx.state]} here.")
        return
    members = draft.members or _member_profile(ctx)
    if not members:
        await _expired(ctx)
        return
    binding, rev, role = ctx.binding, ctx.ref.rev, draft.role
    report = await ctx.run_config(
        "guild.activate",
        lambda: manage.activate(binding.bot_id, ctx.guild_id, by=ctx.actor.user_id, member_role=role,
                                members_profile=draft.members, root=binding.root, expected_rev=rev, via="discord"),
        precheck=lambda: managed_view.preview(binding, managed_view.activation(binding.bot_id, ctx.guild_id,
                                                                               role=role, members=members)),
        page="home", paths=["state", "admission.member_role", "profiles.members"])
    if report is None:
        return
    binding.drafts.drop(draft.token)
    missing = _routes_not_written(report, ctx.guild_id)
    if missing:
        # since 4.2.5 a member profile that cannot be written leaves the run going (the removals are written), and its
        # routes are not written: the action says so instead of the activation's success (the review bot on #737)
        notice = ("⚠️ The server is recorded as pending, but Hermes' configuration does not have its routes yet "
                  f"({', '.join(missing)}). Next step: fix what is named below, then press **Apply configuration** on "
                  "the status page; once the routes are written, restart the gateway and press **Finish activation**.")
    else:
        notice = ("✅ Hermes' configuration has the routes of this server and the operators' admin lists. Next step: "
                  "restart the gateway, then press **Finish activation**.")
    if report.problems:
        notice += "\n⚠️ " + "; ".join(clean(p, 200, escape=False) for p in report.problems)
    await ctx.show_page("home", notice=notice)


def _routes_not_written(report: Any, guild_id: str) -> list[str]:
    """The routes that take members of ``guild_id`` to a profile (its own, the catch-all route) and its operators'
    routes, which the run wanted and did not write (``apply.Report.unwritten_routes``)."""
    from ..managed.desired import ROUTE_PREFIX, members_route_name, route_name

    own = {members_route_name(str(guild_id)), route_name("catch-all")}
    server = f"{ROUTE_PREFIX}server:{guild_id}:"
    return [name for name in getattr(report, "unwritten_routes", ()) or ()
            if name in own or str(name).startswith(server)]


def _admission_notice(ctx: Ctx, report: Any) -> str:
    role = role_text(((ctx.guild or {}).get("admission") or {}).get("member_role"), ctx.guild_id)
    if ctx.guild_id in report.admitted:
        return f"✅ Members with {role} are let in."
    reason = report.pending.get(ctx.guild_id) or "the configuration manager did not let them in"
    return f"⚠️ Members are not let in yet: {clean(reason, 600, escape=False)}"


@action("fin", "guild.activate", mutates=True)
async def _fin(ctx: Ctx) -> None:
    if ctx.state not in ("pending", "active"):
        await ctx.show_page("home", notice=f"Nothing to finish: the policy is {_STATE_WORD[ctx.state]} here.")
        return
    binding, rev = ctx.binding, ctx.ref.rev
    report = await ctx.run_config(
        "guild.activate",
        lambda: manage.finish(binding.bot_id, ctx.guild_id, by=ctx.actor.user_id, root=binding.root,
                              expected_rev=rev, via="discord"),
        precheck=lambda: managed_view.preview(binding, managed_view.nothing), page="home", paths=["state"])
    if report is not None:
        await ctx.show_page("home", notice=_admission_notice(ctx, report))


@action("pause", "guild.pause", mutates=True)
async def _pause(ctx: Ctx) -> None:
    if ctx.state != "active":
        await ctx.show_page("home", notice=f"Nothing to pause: the policy is {_STATE_WORD[ctx.state]} here.")
        return
    binding, rev = ctx.binding, ctx.ref.rev
    report = await ctx.run_config(
        "guild.pause",
        lambda: manage.pause(binding.bot_id, ctx.guild_id, by=ctx.actor.user_id, root=binding.root,
                             expected_rev=rev, via="discord"),
        precheck=lambda: managed_view.preview(binding, managed_view.nothing), page="home", paths=["state"])
    if report is not None:
        await ctx.show_page("home", notice=managed_view.pause_notice(report, ctx.guild_id))


@action("resume", "guild.pause", mutates=True)
async def _resume(ctx: Ctx) -> None:
    if ctx.state != "paused":
        await ctx.show_page("home", notice=f"Nothing to resume: the policy is {_STATE_WORD[ctx.state]} here.")
        return
    binding, rev = ctx.binding, ctx.ref.rev
    report = await ctx.run_config(
        "guild.pause",
        lambda: manage.finish(binding.bot_id, ctx.guild_id, by=ctx.actor.user_id, root=binding.root,
                              expected_rev=rev, via="discord"),
        precheck=lambda: managed_view.preview(binding, managed_view.nothing), page="home", paths=["state"])
    if report is not None:
        await ctx.show_page("home", notice="▶️ Resumed. " + _admission_notice(ctx, report))


def remove_page(ctx: Ctx) -> Page:
    configured = ctx.state != "unbound"
    text = ("**Remove** takes the member role out of Hermes' allowlist at once and this server's routes out of "
            "Hermes' configuration; the running gateway keeps those routes until it restarts (they only narrow). "
            "The settings are kept, so activating again restores them. **Remove and delete settings** also "
            "deletes them." if configured else
            "The policy is not active here; **Delete settings** removes the settings it kept for this server.")
    controls = []
    if configured:
        controls.append(Control("guild.unbind", "rm_ok", "Remove", style="danger", mutates=True))
    controls += [Control("guild.unbind", "rm_purge", "Remove and delete settings" if configured else "Delete settings",
                         style="danger", mutates=True),
                 Control("panel.open", "nav", "Cancel", arg="home")]
    return Page(f"Remove the policy from {ctx.guild_name}?", text, [], controls, tone="paused")


@action("rm", "guild.unbind", mutates=True)
async def _rm(ctx: Ctx) -> None:
    if ctx.guild is None:
        await ctx.show_page("home", notice="This server has no policy settings.")
        return
    await ctx.show(remove_page(ctx))


async def _remove(ctx: Ctx, *, purge: bool) -> None:
    if ctx.guild is None:
        await ctx.show_page("home", notice="This server has no policy settings.")
        return
    binding, rev = ctx.binding, ctx.ref.rev
    report = await ctx.run_config(
        "guild.unbind",
        lambda: manage.deactivate(binding.bot_id, ctx.guild_id, by=ctx.actor.user_id, purge=purge, root=binding.root,
                                  expected_rev=rev, via="discord"),
        precheck=lambda: managed_view.preview(binding, managed_view.nothing), page="home", paths=["state"])
    if report is None:
        return
    if purge:
        binding.notify.forget_guild(ctx.guild_id)        # no held copy of a deleted server's guidance
    notice = ("Removed and settings deleted." if purge else
              "Removed. The settings are kept; activating again restores them.")
    warning = managed_view.allowlist_warning(report, ctx.guild_id)
    await ctx.show_page("home", notice=notice + ("\n" + warning if warning else ""))


@action("rm_ok", "guild.unbind", mutates=True)
async def _rm_ok(ctx: Ctx) -> None:
    await _remove(ctx, purge=False)


@action("rm_purge", "guild.unbind", mutates=True)
async def _rm_purge(ctx: Ctx) -> None:
    await _remove(ctx, purge=True)


@action("cfg_apply", "config.apply", mutates=True, page="status")
async def _cfg_apply(ctx: Ctx) -> None:
    binding = ctx.binding
    report = await ctx.run_config(
        "config.apply", lambda: manage.reconcile(binding.bot_id, root=binding.root),
        precheck=lambda: managed_view.preview(binding, managed_view.nothing), page="status")
    if report is not None:
        written = len(report.changes)
        notice = f"✅ Hermes' configuration written ({written} entr{'ies' if written != 1 else 'y'})."
        if report.restart_needed:
            notice += " Some of them take effect after the next gateway restart."
        if report.installed_version:
            notice += "\n⚠️ " + clean(report.notes[0], 300, escape=False)
        if report.problems:
            # what the run did not do (a member profile it could not write, a route it did not write): since 4.2.5 the
            # run goes on past them, so the action names them beside what it wrote
            notice = notice.replace("✅", "⚠️", 1) + "\n⚠️ Not done: " + "; ".join(
                clean(p, 200, escape=False) for p in report.problems)
        await ctx.show_page("status", notice=notice)


@action("nav", lambda ref: page_setting(ref.arg))
async def _nav_action(ctx: Ctx) -> None:
    await ctx.show_page(ctx.ref.arg)


@action("request", "guild.request")
async def _request(ctx: Ctx) -> None:
    if ctx.state != "unbound":
        await ctx.show_page("home", notice=f"Nothing to ask: the policy is {_STATE_WORD[ctx.state]} here.")
        return
    await ctx.binding.request_activation(ctx)


# ── dispatch ─────────────────────────────────────────────────────────────────────────────────────────


def make_ctx(binding: Any, interaction: Any, *, ref: Optional[items.Ref] = None, item: Any = None) -> Optional[Ctx]:
    guild_id = snowflake(getattr(interaction, "guild_id", None))
    if guild_id is None:
        return None
    snapshot = binding.store.read()
    actor = perms.from_interaction(interaction, owner_home=binding.root,
                                   guild_config=snapshot.guild(binding.bot_id, guild_id))
    return Ctx(binding, interaction, guild_id, actor, snapshot, ref, item)


async def _no_guild(interaction: Any) -> None:
    await interaction.response.send_message("/policy works inside a server, not in direct messages. "
                                            "Next step: run /policy in the server you want to set up.",
                                            ephemeral=True)


async def open_from_command(binding: Any, interaction: Any, page: str) -> None:
    ctx = make_ctx(binding, interaction)
    if ctx is None:
        await _no_guild(interaction)
        return
    setting = page_setting(page)
    if setting is None:
        await ctx.refuse("That page is not available in this version. Next step: run /policy without options.")
        return
    if not ctx.may("panel.open"):
        await ctx.refuse(perms.refusal(ctx.actor, "panel.open"))
        return
    if not ctx.may(setting):
        await ctx.refuse(perms.refusal(ctx.actor, setting))
        return
    await ctx.show(await ctx.page(page), new_message=True)


async def handle_component(binding: Any, interaction: Any, item: Any) -> None:
    try:
        ref = items.parse(getattr(item, "custom_id", None))
    except items.BadId as exc:
        await interaction.response.send_message(str(exc), ephemeral=True)
        return
    ctx = make_ctx(binding, interaction, ref=ref, item=item)
    if ctx is None:
        await _no_guild(interaction)
        return
    if ref.guild != ctx.guild_id:
        await ctx.refuse("This control belongs to a panel of a different server; nothing was changed. "
                         "Next step: run /policy in this server.")
        return
    act = ACTIONS.get(ref.action)
    setting = None if act is None else (act.setting(ref) if callable(act.setting) else act.setting)
    if act is None or setting is None:
        await ctx.refuse("This control is not known to this version of the plugin. Next step: run /policy again.")
        return
    if not ctx.may(setting):
        await ctx.refuse(perms.refusal(ctx.actor, setting))
        return
    if act.mutates:
        if not ctx.snapshot.writable:
            await ctx.refuse("Settings can't be changed right now: the policy file on the host is "
                             f"{ctx.snapshot.state}. Next step: tell the bot's operator.")
            return
        if ref.rev != ctx.rev:
            await ctx.conflict(act.page)
            return
    await act.handler(ctx)


async def handle_modal(binding: Any, interaction: Any, modal: Any) -> None:
    try:
        ref = items.parse(getattr(modal, "custom_id", None))
    except items.BadId as exc:
        await interaction.response.send_message(str(exc), ephemeral=True)
        return
    ctx = make_ctx(binding, interaction, ref=ref)
    if ctx is None:
        await _no_guild(interaction)
        return
    user_id = str(getattr(getattr(interaction, "user", None), "id", ""))
    if ref.guild != ctx.guild_id or modal.guild_id != ctx.guild_id or modal.opener_id != user_id:
        await ctx.refuse("This form belongs to someone else or to another server; nothing was saved.")
        return
    act = MODAL_ACTIONS.get(ref.action)
    if act is None:
        await ctx.refuse("This form is not known to this version of the plugin. Nothing was saved.")
        return
    if not ctx.may(act.setting):
        await ctx.refuse(perms.refusal(ctx.actor, act.setting))
        return
    if not ctx.snapshot.writable:
        await ctx.refuse("Nothing was saved: the policy file on the host is "
                         f"{ctx.snapshot.state}. Next step: tell the bot's operator.")
        return
    if ref.rev != ctx.rev:
        await ctx.conflict(act.page)
        return
    ctx.origin_view = getattr(modal, "origin_view", None)
    await act.handler(ctx, modal.values())
