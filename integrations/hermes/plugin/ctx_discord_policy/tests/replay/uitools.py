"""Shared pieces of the /policy replay suites: a Hermes-shaped world, the interface on a real ``commands.Bot``,
and helpers that read what the bot sent and click what it showed.

The world is ``fakes.managed_world.World`` (profiles as directories, ``config.yaml`` through PyYAML, a gateway
whose start time the test sets); ``dsp.manage`` and the configuration manager run for real on it. The operator
list is ``settings.operators`` read through ``dsp.config`` on every interaction.
"""

from __future__ import annotations

import json
from typing import Any, Optional

import discord
from fakes.managed_world import World, member_profile_config

from tests.replay.harness import (
    ADMIN_ROLE_ID,
    APP_ID,
    CHANNEL_ID,
    GUILD_ID,
    ReplayHarness,
    interaction_payload,
    message_payload,
    role_payload,
)

OP_ID = 123456789012345678          # operator (only through the configuration)
MANAGE = discord.Permissions(view_channel=True, send_messages=True, manage_guild=True)
ADMINISTRATOR = discord.Permissions(administrator=True)
PLAIN = discord.Permissions(view_channel=True, send_messages=True)
BOT, GUILD = str(APP_ID), str(GUILD_ID)
EPHEMERAL = 64
MEMBER_ROLE = 777777777777777781
OTHER_ROLE = 777777777777777782
FOREIGN_ROLE = 777777777777777789
PUBLIC_CHANNEL = CHANNEL_ID
OTHER_CHANNEL = 444444444444444446
QUIET_CHANNEL = 444444444444444448
AUDIT_CHANNEL = 444444444444444447
FOREIGN_CHANNEL = 999999999999999990
VIEW_CHANNEL = discord.Permissions(view_channel=True).value


class UI:
    """The interface under test, its world and what it sent outside the interaction (DMs, audit posts)."""

    def __init__(self, world: World, settings: dict) -> None:
        import dsp.manage
        import dsp.store.ops
        import dsp.ui.commands
        import dsp.ui.items
        import dsp.ui.modals
        import dsp.ui.panels

        self.world = world
        self.settings = settings
        self.commands = dsp.ui.commands
        self.items = dsp.ui.items
        self.panels = dsp.ui.panels
        self.modals = dsp.ui.modals
        self.ops = dsp.store.ops
        self.manage = dsp.manage
        self.store = dsp.manage.store(world.root)
        self.binding = None
        self.dms: list = []
        self.files: list = []
        self.audit_posts: list = []

    @property
    def root(self):
        return self.world.root

    def install(self, client, **kwargs):
        kwargs.setdefault("schedule", False)
        self.binding = self.commands.install(client, BOT, self.root, **kwargs)
        if self.binding is not None:
            self.wire(self.binding)
        return self.binding

    def wire(self, binding) -> None:
        async def record(user_id, text, file=None):
            self.dms.append((user_id, text))
            self.files.append(file)

        async def post(channel_id, text):
            self.audit_posts.append((channel_id, text))

        binding.notifier = record
        binding.channel_sink = post

    def guild(self, gid=GUILD):
        return self.store.read().guild(BOT, gid)

    def state(self, gid=GUILD):
        return self.store.read().guild_state(BOT, gid)

    def raw(self) -> str:
        return self.store.path.read_text() if self.store.path.exists() else ""

    def config(self, profile: str = "default") -> dict:
        return self.world.read(profile)

    def config_text(self, profile: str = "default") -> str:
        path = self.world.home(profile) / "config.yaml"
        return path.read_text() if path.exists() else ""

    def snapshot(self) -> tuple:
        """Bytes of everything an action could change: the policy file and every profile's config.yaml."""
        profiles = sorted(p.name for p in (self.root / "profiles").iterdir()) if (self.root / "profiles").exists() else []
        return (self.raw(),) + tuple(self.config_text(p) for p in ["default", *profiles])

    def allowed_roles(self) -> list:
        return list((self.config().get("discord") or {}).get("allowed_roles") or [])

    def audit(self) -> list:
        return json.loads(self.raw())["audit"] if self.raw() else []

    # direct (host-side) setup through dsp.manage, as the CLI would do it
    def activate_directly(self, gid=GUILD, *, role=MEMBER_ROLE, profile="members", finish=True) -> None:
        self.manage.activate(BOT, gid, by="cli", member_role=str(role), members_profile=profile, root=self.root)
        if finish:
            self.world.restart()
            self.manage.finish(BOT, gid, by="cli", root=self.root)


def make_world(tmp_path) -> World:
    world = World(root=tmp_path / "root")
    world.root.mkdir()
    world.write("default", {"model": {"default": "m"}, "discord": {"typing_indicator": True}})
    world.make_profile("members", member_profile_config())
    world.make_profile("fresh", {"model": {"default": "m"}}, plugin=True)          # prepared on activation
    world.make_profile("wide", {"plugins": {"enabled": ["another_plugin"]}})       # never a member profile
    return world


def seed(h: ReplayHarness, *, roles=None, channels=None) -> discord.Guild:
    """The server in the client cache: roles (the member role, another, an admin role) and channels."""
    data = {
        "id": str(GUILD_ID), "name": "Example Guild", "owner_id": str(APP_ID),
        "roles": [role_payload(GUILD_ID, "@everyone", VIEW_CHANNEL, position=0),
                  role_payload(MEMBER_ROLE, "members", PLAIN, position=1),
                  role_payload(OTHER_ROLE, "helpers", PLAIN, position=2),
                  role_payload(ADMIN_ROLE_ID, "Operator", ADMINISTRATOR, position=3)] if roles is None else roles,
        "emojis": [], "stickers": [], "features": [], "member_count": 3, "preferred_locale": "en-US",
        "channels": [_channel(PUBLIC_CHANNEL, "general"), _channel(OTHER_CHANNEL, "talk", position=1),
                     _channel(QUIET_CHANNEL, "quiet", position=2),
                     _channel(AUDIT_CHANNEL, "policy-audit", position=3)] if channels is None else channels,
    }
    guild = discord.Guild(data=data, state=h.state)  # type: ignore[arg-type]
    h.state._add_guild(guild)
    return guild


def _channel(cid: int, name: str, *, position: int = 0) -> dict:
    return {"id": str(cid), "type": 0, "name": name, "position": position, "parent_id": None, "topic": None,
            "nsfw": False, "rate_limit_per_user": 0, "last_message_id": None, "permission_overwrites": [], "flags": 0}


async def harness(ui: UI, **install) -> ReplayHarness:
    h = ReplayHarness()
    await h.start()
    seed(h)
    ui.install(h.client, **install)
    return h


# ── reading what was sent ────────────────────────────────────────────────────────────────────────────


def assert_all_ephemeral(sent) -> None:
    """Every new message (type 4/5, followups) carries the ephemeral flag; updates (7) edit an ephemeral panel."""
    for request in sent:
        if request.callback_type in (4, 5):
            assert request.data.get("flags", 0) & EPHEMERAL, request.payload
        elif request.path == "/webhooks/{webhook_id}/{webhook_token}":
            assert request.payload.get("flags", 0) & EPHEMERAL, request.payload


def panel(sent) -> dict:
    """The last panel (embed + components) among the requests ``sent``: a message, an update or a deferred edit."""
    for request in reversed(sent):
        body = request.data if request.is_interaction_callback else (request.payload or {})
        if body.get("embeds"):
            return body
    raise AssertionError(f"no panel in {[(r.method, r.path, r.callback_type) for r in sent]}")


def text(sent) -> str:
    """The last plain answer (content) among the requests ``sent``."""
    for request in reversed(sent):
        body = request.data if request.is_interaction_callback else (request.payload or {})
        if body.get("content"):
            return body["content"]
    raise AssertionError(f"no text answer in {[(r.method, r.path, r.callback_type) for r in sent]}")


def kinds(sent) -> list:
    return [r.callback_type for r in sent if r.callback_type is not None]


def controls(page: dict) -> list:
    return [c for row in page.get("components") or [] for c in row.get("components", [])]


def labels(page: dict) -> list:
    return [c.get("label") for c in controls(page) if c.get("type") == 2]


def embed(page: dict) -> dict:
    embeds = page.get("embeds") or []
    return embeds[0] if embeds else {}


def description(page: dict) -> str:
    return embed(page).get("description") or ""


def field_names(page: dict) -> list:
    return [f["name"] for f in embed(page).get("fields", [])]


def field(page: dict, name: str) -> str:
    for f in embed(page).get("fields", []):
        if f["name"] == name or f["name"].lstrip("🔒 ") == name:
            return f["value"]
    raise AssertionError(f"no field {name!r} in {field_names(page)}")


def custom_id(page: dict, action: str, arg: Optional[str] = None) -> str:
    import dsp.ui.items as items

    for c in controls(page):
        cid = c.get("custom_id", "")
        ref = items.parse(cid)
        if ref.action == action and (arg is None or ref.arg == arg or ref.arg.startswith(arg)):
            return cid
    raise AssertionError(f"no control {action} in {[c.get('custom_id') for c in controls(page)]}")


def message(page: dict) -> dict:
    return message_payload(page.get("components") or [], flags=EPHEMERAL)


# ── acting ───────────────────────────────────────────────────────────────────────────────────────────


async def command(h, *, user, perms, page: Optional[str] = None, guild_id=GUILD_ID, options=None):
    options = options or ([{"name": "page", "type": 3, "value": page}] if page else None)
    from tests.replay.harness import app_command_payload

    return await h.replay(app_command_payload("policy", options=options, user_id=user, permissions=perms,
                                              guild_id=guild_id, command_guild_id=GUILD_ID))


async def click(h, page: dict, cid: str, *, user, perms, guild_id=GUILD_ID, roles=()):
    data: dict[str, Any] = {"custom_id": cid, "component_type": 2}
    return await h.replay(interaction_payload(3, data, message=message(page), user_id=user, permissions=perms,
                                              guild_id=guild_id, roles=roles))


async def choose(h, page: dict, cid: str, values, *, user, perms, component_type=3, resolved=None, roles=()):
    data: dict[str, Any] = {"custom_id": cid, "component_type": component_type, "values": [str(v) for v in values]}
    if resolved is not None:
        data["resolved"] = resolved
    return await h.replay(interaction_payload(3, data, message=message(page), user_id=user, permissions=perms,
                                              roles=roles))


def roles_resolved(*ids):
    return {"roles": {str(i): role_payload(i, f"r{i}", 0) for i in ids}}


def channels_resolved(*ids):
    return {"channels": {str(i): {"id": str(i), "type": 0, "name": f"c{i}", "permissions": "0"} for i in ids}}


def forged(cid: str, *, select: bool = False) -> dict:
    """A panel carrying one control with ``cid`` (what a modified client could send)."""
    if select:
        row = {"type": 1, "components": [{"type": 3, "custom_id": cid, "options": [
            {"label": "x", "value": "members"}], "min_values": 1, "max_values": 1}]}
    else:
        row = {"type": 1, "components": [{"type": 2, "style": 1, "label": "x", "custom_id": cid}]}
    return {"components": [row]}


def modal_submit(opened, values: dict, *, page: dict, user, perms, resolved=None):
    """Submit the modal recorded in ``opened`` (a request) with ``values`` keyed by input custom_id."""
    comps = []
    for n, row in enumerate(opened.data["components"], start=1):
        inner = row.get("component") or (row.get("components") or [{}])[0]
        key = inner["custom_id"]
        if key not in values:
            continue
        value = values[key]
        item: dict[str, Any] = {"type": inner["type"], "id": n * 10, "custom_id": key}
        if inner["type"] == 19:
            item["values"] = [str(v) for v in value]
        else:
            item["value"] = value
        comps.append({"type": 18, "id": n, "component": item} if "component" in row else
                     {"type": 1, "id": n, "components": [item]})
    data: dict[str, Any] = {"custom_id": opened.data["custom_id"], "components": comps}
    if resolved is not None:
        data["resolved"] = resolved
    return interaction_payload(5, data, message=message(page), user_id=user, permissions=perms)


async def open_panel(h, key, *, user=OP_ID, perms=PLAIN) -> dict:
    home = panel(await command(h, user=user, perms=perms))
    sent = await click(h, home, custom_id(home, "nav", key), user=user, perms=perms)
    assert kinds(sent) == [7], sent
    return panel(sent)


async def activate_through_ui(h, *, role=MEMBER_ROLE, profile="members", user=OP_ID) -> dict:
    """The operator's activation: Activate… → role → profile → preview → Activate. Returns the last panel."""
    home = panel(await command(h, user=user, perms=PLAIN))
    page = panel(await click(h, home, custom_id(home, "act"), user=user, perms=PLAIN))
    if role == "everyone":
        page = panel(await click(h, page, custom_id(page, "act_all"), user=user, perms=PLAIN))
    else:
        page = panel(await choose(h, page, custom_id(page, "act_role"), [role], user=user, perms=PLAIN,
                                  component_type=6, resolved=roles_resolved(role)))
    page = panel(await choose(h, page, custom_id(page, "act_prof"), [profile], user=user, perms=PLAIN))
    assert "Activate" in labels(page), (description(page), field_names(page))
    return panel(await click(h, page, custom_id(page, "act_ok"), user=user, perms=PLAIN))
