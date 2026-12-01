"""Real discord.py model objects (Guild, Role, Member, TextChannel, Thread) in a real client's cache, no network.

Shared by the contract tests that need discord.py's own permission semantics (S5 ingress, S-INT 2 end to end).
"""

from __future__ import annotations

from types import SimpleNamespace

GUILD, CHANNEL, MODS_CHANNEL, PRIVATE_THREAD = ("950000000000000100", "950000000000000200",
                                                "950000000000000201", "950000000000000202")
OTHER_GUILD, OTHER_CHANNEL = "950000000000000110", "950000000000000210"
CLUB_CHANNEL, CLUB_OPEN_CHANNEL, UNCACHED = "950000000000000203", "950000000000000204", "950000000000000777"
LOUNGE_CHANNEL, LOUNGE_MODS_CHANNEL, RESTRICTED_ROLE, BOTH = ("950000000000000205", "950000000000000206",
                                                             "950000000000000601", "950000000000000503")
BOT, OPERATOR, MEMBER, MOD, MODS_ROLE, EMOJI = ("950000000000000300", "950000000000000400", "950000000000000500",
                                               "950000000000000501", "950000000000000600", "950000000000000700")
ORIGINAL = 950000000000009000

READ = dict(view_channel=True, read_message_history=True, send_messages=True, send_messages_in_threads=True)


def _perm(**flags):
    import discord
    return discord.Permissions(**flags).value


def _channel_payload(cid, name, overwrites=()):
    return {"id": cid, "type": 0, "guild_id": GUILD, "name": name, "position": 0, "parent_id": None,
            "topic": None, "nsfw": False, "rate_limit_per_user": 0, "last_message_id": None, "flags": 0,
            "permission_overwrites": [{"id": entry[0], "type": entry[3] if len(entry) > 3 else 0,
                                       "allow": str(entry[1]), "deny": str(entry[2])} for entry in overwrites]}


def _member_payload(uid, roles=()):
    return {"user": {"id": uid, "username": f"user{uid[-3:]}", "global_name": None, "discriminator": "0",
                     "avatar": None, "public_flags": 0},
            "roles": list(roles), "joined_at": "2026-01-01T00:00:00+00:00", "premium_since": None, "nick": None,
            "avatar": None, "banner": None, "pending": False, "flags": 0, "deaf": False, "mute": False,
            "communication_disabled_until": None}


class DiscordWorld:
    """Real discord.py model objects in a real client's cache (no network)."""

    def __init__(self, client):
        import discord

        self.discord = discord
        state = client._connection
        state.user = discord.ClientUser(state=state, data={"id": BOT, "username": "contract-bot", "bot": True,
                                                           "global_name": None, "discriminator": "0",
                                                           "avatar": None, "public_flags": 0})
        state._users[state.user.id] = state.user
        role = lambda rid, name, perms, pos: {  # noqa: E731
            "id": rid, "name": name, "color": 0, "hoist": False, "icon": None, "unicode_emoji": None,
            "position": pos, "permissions": str(perms), "managed": False, "mentionable": False, "flags": 0,
            "colors": {"primary_color": 0, "secondary_color": None, "tertiary_color": None}}
        self.guild = discord.Guild(data={
            "id": GUILD, "name": "contract-guild", "owner_id": BOT, "emojis": [], "stickers": [], "features": [],
            "channels": [], "member_count": 4, "preferred_locale": "en-US",
            "roles": [role(GUILD, "@everyone", _perm(**READ), 0), role(MODS_ROLE, "Mods", _perm(), 1),
                      role(RESTRICTED_ROLE, "Restricted", _perm(), 2)]},
            state=state)
        state._add_guild(self.guild)
        world = self

        class Text(discord.TextChannel):
            """A real TextChannel whose message reads come from memory instead of the REST API."""

            def __init__(self, *args, **kwargs):
                super().__init__(*args, **kwargs)
                self.messages = {}
                self.fetched = []
                self.history_calls = []

            async def fetch_message(self, mid):
                self.fetched.append(int(mid))
                return self.messages[int(mid)]

            def history(self, *, limit=100, before=None, oldest_first=False, **kwargs):
                """Newest first (discord.py's order without ``oldest_first``), ``before`` honoured, at most
                ``limit``; every call is recorded."""
                self.history_calls.append({"limit": limit, "before": before, "oldest_first": oldest_first})
                bound = getattr(before, "id", before)
                items = sorted((m for m in self.messages.values() if bound is None or m.id < int(bound)),
                               key=lambda m: m.id, reverse=True)[:limit]

                async def gen():
                    for item in items:
                        yield item

                return gen()

        class Thread(discord.Thread):
            def __init__(self, *args, **kwargs):
                super().__init__(*args, **kwargs)
                self.messages, self.fetched, self.history_calls = {}, [], []

            async def fetch_message(self, mid):
                self.fetched.append(int(mid))
                return self.messages[int(mid)]

            history = Text.history

        hidden = discord.Permissions(view_channel=True).value
        self.general = Text(state=state, guild=self.guild, data=_channel_payload(CHANNEL, "general"))
        self.mods = Text(state=state, guild=self.guild, data=_channel_payload(
            MODS_CHANNEL, "mods", [(GUILD, 0, hidden), (MODS_ROLE, hidden, 0)]))
        # a mods channel that one uncached member may also read (discord.py lists them as a discord.Object)
        self.club = Text(state=state, guild=self.guild, data=_channel_payload(
            CLUB_CHANNEL, "club", [(GUILD, 0, hidden), (MODS_ROLE, hidden, 0)]))
        self.club_open = Text(state=state, guild=self.guild, data=_channel_payload(
            CLUB_OPEN_CHANNEL, "club-open", [(GUILD, 0, hidden), (MODS_ROLE, hidden, 0), (UNCACHED, hidden, 0, 1)]))
        # a lounge the Restricted role is denied; the second one also allows the Mods role explicitly
        self.lounge = Text(state=state, guild=self.guild, data=_channel_payload(
            LOUNGE_CHANNEL, "lounge", [(RESTRICTED_ROLE, 0, hidden)]))
        self.lounge_mods = Text(state=state, guild=self.guild, data=_channel_payload(
            LOUNGE_MODS_CHANNEL, "lounge-mods", [(RESTRICTED_ROLE, 0, hidden), (MODS_ROLE, hidden, 0)]))
        for channel in (self.general, self.mods, self.club, self.club_open, self.lounge, self.lounge_mods):
            self.guild._add_channel(channel)
        self.private_thread = Thread(guild=self.guild, state=state, data={
            "id": PRIVATE_THREAD, "type": 12, "guild_id": GUILD, "parent_id": CHANNEL, "owner_id": MOD,
            "name": "private", "last_message_id": None, "rate_limit_per_user": 0, "message_count": 0,
            "member_count": 1, "flags": 0, "thread_metadata": {
                "archived": False, "auto_archive_duration": 1440, "locked": False, "invitable": False,
                "archive_timestamp": "2026-01-01T00:00:00+00:00"}})
        self.guild._add_thread(self.private_thread)
        self.member = discord.Member(data=_member_payload(MEMBER), guild=self.guild, state=state)
        self.mod = discord.Member(data=_member_payload(MOD, [MODS_ROLE]), guild=self.guild, state=state)
        self.operator = discord.Member(data=_member_payload(OPERATOR, [MODS_ROLE]), guild=self.guild, state=state)
        self.both = discord.Member(data=_member_payload(BOTH, [MODS_ROLE, RESTRICTED_ROLE]), guild=self.guild,
                                   state=state)
        for m in (self.member, self.mod, self.operator, self.both):
            self.guild._add_member(m)
        world.text_class = Text
        world.thread_class = Thread
        self.other_guild = discord.Guild(data={
            "id": OTHER_GUILD, "name": "elsewhere", "owner_id": BOT, "emojis": [], "stickers": [], "features": [],
            "channels": [], "member_count": 2, "preferred_locale": "en-US",
            "roles": [role(OTHER_GUILD, "@everyone", _perm(**READ), 0)]}, state=state)
        state._add_guild(self.other_guild)
        self.elsewhere = Text(state=state, guild=self.other_guild, data={
            **_channel_payload(OTHER_CHANNEL, "elsewhere"), "guild_id": OTHER_GUILD})
        self.other_guild._add_channel(self.elsewhere)

    def post(self, channel, author, content, mid):
        message = SimpleNamespace(id=mid, channel=channel, author=author, content=content, clean_content=content,
                                  attachments=[], created_at=None, guild=self.guild, jump_url="")
        channel.messages[mid] = message
        return message

    def _payload(self, channel, author, content, mid, *, mentions=(), reply_to=None, attachments=()):
        member = _member_payload(str(author.id), [str(r.id) for r in getattr(author, "roles", ())
                                                  if str(r.id) != str(self.guild.id)])
        user = dict(member.pop("user"), bot=bool(getattr(author, "bot", False)))
        guild_id = str(channel.guild.id)
        data = {"id": str(mid), "channel_id": str(channel.id), "guild_id": guild_id, "author": user,
                "member": member, "content": content, "timestamp": "2026-01-02T03:04:05+00:00",
                "edited_timestamp": None, "tts": False, "mention_everyone": False, "mention_roles": [],
                "mentions": [], "embeds": [], "pinned": False, "type": 0, "flags": 0,
                "attachments": [{"id": str(mid + 7 + i), "filename": name, "size": 1, "url": f"https://cdn.example/{name}",
                                 "proxy_url": f"https://cdn.example/{name}"} for i, name in enumerate(attachments)]}
        for target in mentions:
            data["mentions"].append({"id": str(target.id), "username": f"user{str(target.id)[-3:]}",
                                     "global_name": None, "discriminator": "0", "avatar": None,
                                     "bot": bool(getattr(target, "bot", False)), "public_flags": 0})
        if reply_to is not None:
            data["type"] = 19
            data["message_reference"] = {"message_id": str(reply_to.id), "channel_id": str(channel.id),
                                         "guild_id": guild_id}
            data["referenced_message"] = self._payloads[reply_to.id]
        return data

    def message(self, channel, author, content, mid, *, mentions=(), reply_to=None, attachments=()):
        """A real ``discord.Message`` (author resolved to the server's ``Member`` by discord.py, mentions and
        reply references parsed by discord.py), kept in ``channel.messages`` for history and fetches."""
        if not hasattr(self, "_payloads"):
            self._payloads = {}
        data = self._payload(channel, author, content, mid, mentions=mentions, reply_to=reply_to,
                             attachments=attachments)
        message = self.discord.Message(state=self.guild._state, channel=channel, data=data)
        self._payloads[mid] = data
        channel.messages[mid] = message
        return message

    def bot_message(self, channel, content, mid):
        """A real message written by the bot itself (author: the client's own user)."""
        if not hasattr(self, "_payloads"):
            self._payloads = {}
        state = self.guild._state
        user = {"id": BOT, "username": "contract-bot", "global_name": None, "discriminator": "0", "avatar": None,
                "bot": True, "public_flags": 0}
        data = {"id": str(mid), "channel_id": str(channel.id), "guild_id": str(channel.guild.id), "author": user,
                "content": content, "timestamp": "2026-01-02T03:04:05+00:00", "edited_timestamp": None,
                "tts": False, "mention_everyone": False, "mention_roles": [], "mentions": [], "embeds": [],
                "pinned": False, "type": 0, "flags": 0, "attachments": []}
        message = self.discord.Message(state=state, channel=channel, data=data)
        self._payloads[mid] = data
        channel.messages[mid] = message
        return message
