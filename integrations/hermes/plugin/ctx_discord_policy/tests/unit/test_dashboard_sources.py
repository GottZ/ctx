"""Where the settings page's suggestions come from (4.0).

The bot side (``dsp.snapshot``, installed by the default profile's platform handler) keeps a directory of the
bot's servers as files and answers four read-only plugin RPC methods from its live client (``dsp.rpc``); the
page's backend reads the files and asks Discord's REST API with this bot's token for member names; with
nothing available the page falls back to IDs.
"""

from __future__ import annotations

import asyncio
import hashlib
import inspect
import json
import threading
import time
from pathlib import Path
from types import SimpleNamespace

import pytest

from fakes.dashboard import FakeBackend

BOT = "900000000000000001"
GUILD = "900000000000000002"
GUILD_B = "900000000000000003"
CHAN = "900000000000000051"
CAT = "900000000000000050"
ROLE = "900000000000000041"
EMOJI = "900000000000000061"
USER = "900000000000000071"


# ── a discord.py-shaped client ──────────────────────────────────────────────────────────────────


class Kind:
    def __init__(self, name):
        self.name = name


class Perms:
    view_channel = True
    send_messages = False


class Channel:
    def __init__(self, ident, name, kind, category=None, position=0):
        self.id, self.name, self.type, self.category_id, self.position = int(ident), name, Kind(kind), category, position

    def permissions_for(self, member):
        return Perms()


class Role:
    def __init__(self, ident, name, position, default=False):
        self.id, self.name, self.position, self.managed = int(ident), name, position, False
        self.color = SimpleNamespace(value=0x112233)
        self._default = default

    def is_default(self):
        return self._default


class Member:
    def __init__(self, ident, name, nick=None):
        self.id, self.name, self.display_name = int(ident), name, nick or name
        self.display_avatar = SimpleNamespace(url=f"https://cdn.example/{ident}.png")


class Guild:
    def __init__(self, ident, name, members=()):
        self.id, self.name = int(ident), name
        self.icon = SimpleNamespace(key="abc123")
        self.me = Member("900000000000000001", "bot")
        self.channels = [Channel(CAT, "Text channels", "category"), Channel(CHAN, "general", "text", int(CAT), 1)]
        self.threads = []
        self.roles = [Role(ident, "@everyone", 0, default=True), Role(ROLE, "Mods", 5)]
        self.emojis = [SimpleNamespace(id=int(EMOJI), name="wave", animated=False, available=True)]
        self._members = list(members)
        self.queries = []

    async def query_members(self, query, limit, cache):
        self.queries.append((query, limit, cache))
        return [m for m in self._members if m.name.lower().startswith(query.lower())][:limit]


# What a read may call on the client; anything else (send, edit, ban, kick, leave, create, delete …) is a write.
READS = frozenset({"add_listener", "remove_listener", "get_guild", "is_ready", "is_closed", "get_user", "fetch_user",
                   "guilds", "user", "loop"})


class Client:
    def __init__(self, guilds, loop=None):
        self.guilds = guilds
        self.user = SimpleNamespace(name="Policy Bot", display_name="Policy Bot", id=int(BOT))
        self.loop = loop
        self.listeners = {}
        self.users = {}
        self.calls = []

    def __getattr__(self, name):            # an attribute the fake does not have: recorded, then refused
        self.__dict__.setdefault("calls", []).append(name)
        raise AttributeError(name)

    def add_listener(self, fn, name):
        self.listeners.setdefault(name, []).append(fn)

    def remove_listener(self, fn, name):
        self.listeners.get(name, []).remove(fn)

    def get_guild(self, ident):
        return next((g for g in self.guilds if g.id == ident), None)

    def is_ready(self):
        return True

    def is_closed(self):
        return False

    def get_user(self, ident):
        return self.users.get(ident)

    async def fetch_user(self, ident):
        raise LookupError(ident)


@pytest.fixture
def loop_thread():
    loop = asyncio.new_event_loop()
    thread = threading.Thread(target=loop.run_forever, daemon=True)
    thread.start()
    yield loop
    loop.call_soon_threadsafe(loop.stop)
    thread.join(5)
    loop.close()


@pytest.fixture
def src(anchor):
    ns = SimpleNamespace(anchor=anchor)
    ns.snapshot = anchor.mod("snapshot")
    ns.directory = anchor.mod("web.directory")
    ns.members = anchor.mod("web.members")
    ns.rpc = anchor.mod("rpc")
    ns.routes = anchor.mod("web.routes")
    ns.ops = anchor.mod("store.ops")
    ns.file = anchor.mod("store.file")
    ns.hermes_api = anchor.mod("hermes_api")
    ns.root = anchor.home
    ns.data = ns.hermes_api.plugin_data_dir(ns.root)
    ns.store = ns.file.PolicyStore(ns.data / "policy.json")
    ns.backend = FakeBackend()
    ns.members.reset()
    ns.snapshot.THROTTLE = ns.snapshot.Throttle()
    ns.members.REST_THROTTLE = ns.snapshot.Throttle()
    ns.settings = {"member_search": "auto"}
    ns.instance = SimpleNamespace(root=ns.root, profile="default")

    def call(method, path, body=None, query=None):
        req = ns.routes.WebRequest(method=method, path=path, query=query or {}, body=body, root=ns.root,
                                   backend=ns.backend)
        resp = ns.routes.handle(req)
        json.dumps(resp.body)
        return resp

    def handlers(root=None):
        table = {}
        ns.rpc.register(SimpleNamespace(register_rpc=lambda name, fn: table.setdefault(name, fn)),
                        SimpleNamespace(root=root or ns.root))
        return table

    ns.call = call
    ns.handlers = handlers
    yield ns
    for bot in list(ns.snapshot.LIVE):
        ns.snapshot.detach(bot)


@pytest.fixture
def settings(src, monkeypatch):
    """The default profile's plugin settings as the RPC methods read them (``hermes_api.plugin_settings``)."""
    monkeypatch.setattr(src.hermes_api, "plugin_settings", lambda root: src.settings)
    return src.settings


def _bind(ns, guild=GUILD):
    return ns.ops.activate(ns.store, BOT, guild, by="cli").guild(BOT, guild)["rev"]


def _refresh(src, client, reason="bound"):
    entry = src.snapshot.LiveBot(BOT, src.root, lambda: client)
    asyncio.run(src.snapshot.refresh(entry, reason))
    return src.directory.directory_root(src.root) / BOT


def _install(src, client):
    src.snapshot.install(client, BOT, src.root)
    return src.snapshot.LIVE[BOT]


def _tree(path: Path) -> dict:
    return {str(p.relative_to(path)): hashlib.sha256(p.read_bytes()).hexdigest()
            for p in sorted(path.rglob("*")) if p.is_file()}


# ── the directory files the bot side writes ─────────────────────────────────────────────────────


def test_refresh_writes_index_and_server_files_without_members(src):
    client = Client([Guild(GUILD, "Example Server", [Member(USER, "alice")])])
    root = _refresh(src, client)
    index = json.loads((root / "index.json").read_text())
    assert index["schema"] == 1 and index["bot_name"] == "Policy Bot"
    assert index["guilds"] == [{"id": GUILD, "name": "Example Server", "icon": "abc123"}]
    detail = json.loads((root / f"{GUILD}.json").read_text())
    assert [c["kind"] for c in detail["channels"]] == ["category", "text"]
    assert detail["channels"][1] == {"id": CHAN, "name": "general", "kind": "text", "parent_id": CAT, "position": 1,
                                     "can_view": True, "can_send": False}
    assert [r["name"] for r in detail["roles"]] == ["Mods"]          # @everyone: the server's own id stands for it
    assert detail["emojis"] == [{"id": EMOJI, "name": "wave", "animated": False, "available": True}]
    assert "alice" not in (root / f"{GUILD}.json").read_text()       # never members
    assert root == src.data / "directory" / BOT                     # under the default home


def test_detail_files_for_configured_servers_first_and_left_servers_removed(src, monkeypatch):
    monkeypatch.setattr(src.snapshot, "DETAIL_EXTRA", 1)
    _bind(src, GUILD_B)
    guilds = [Guild(f"9000000000000001{i:02d}", f"s{i}") for i in range(3)] + [Guild(GUILD_B, "configured")]
    root = _refresh(src, Client(guilds))
    assert sorted(p.stem for p in root.glob("*.json")) == sorted(["index", GUILD_B, "900000000000000100"])
    _refresh(src, Client([Guild(GUILD_B, "configured")]))
    assert sorted(p.stem for p in root.glob("*.json")) == sorted(["index", GUILD_B])


def test_route_reads_the_snapshot_and_marks_an_old_one_as_stale(src):
    root = _refresh(src, Client([Guild(GUILD, "Example Server")]))
    body = src.call("GET", f"/directory/{BOT}/{GUILD}").body
    assert body["source"] == "snapshot" and body["stale"] is False and body["name"] == "Example Server"
    assert {c["id"] for c in body["channels"]} == {CAT, CHAN}
    old = time.time() - 3600
    for path in root.glob("*.json"):
        data = json.loads(path.read_text())
        data["written_at"] = old
        path.write_text(json.dumps(data))
    body = src.call("GET", f"/directory/{BOT}/{GUILD}").body
    assert body["stale"] is True and body["label"].startswith("directory of ")
    overview = src.call("GET", "/overview").body
    assert overview["bots"][0]["online"] is False and overview["bots"][0]["guilds"][0]["name"] == "Example Server"


def test_without_a_directory_the_page_gets_ids_only(src):
    _bind(src)
    body = src.call("GET", f"/directory/{BOT}/{GUILD}").body
    assert body["source"] == "none" and body["channels"] == [] and body["label"] == "IDs only"


def test_environment_warnings_use_the_directory(src):
    _refresh(src, Client([Guild(GUILD, "Example Server")]))
    rev = _bind(src)
    response = src.call("PATCH", f"/guilds/{BOT}/{GUILD}", {"expected_rev": rev, "section": "managers",
                                                           "changes": {"audit_channel": "900000000000000099",
                                                                       "managers.role_ids": [ROLE,
                                                                                             "900000000000000098"]}})
    assert response.status == 200, response.body
    assert sorted(w["code"] for w in response.body["warnings"]) == ["channel_unknown", "role_unknown"]


# ── installing on the live client ───────────────────────────────────────────────────────────────


def test_install_is_idempotent_per_client_and_a_new_client_replaces_the_old(src, loop_thread):
    client = Client([Guild(GUILD, "Example Server")], loop=loop_thread)
    first = _install(src, client)
    src.snapshot.install(client, BOT, src.root)
    assert src.snapshot.LIVE[BOT] is first
    assert set(client.listeners) == set(src.snapshot.EVENTS) and all(len(v) == 1 for v in client.listeners.values())
    newer = Client([Guild(GUILD, "Example Server")], loop=loop_thread)
    _install(src, newer)
    assert all(len(v) == 0 for v in client.listeners.values())        # the old client's listeners are gone
    assert all(len(v) == 1 for v in newer.listeners.values())
    assert src.snapshot.live_bot(src.root, BOT).client is newer


def test_install_never_raises_and_signature_is_the_one_the_lead_calls(src):
    assert list(inspect.signature(src.snapshot.install).parameters) == ["native", "bot_id", "root"]
    src.snapshot.install(SimpleNamespace(guilds=[]), BOT, src.root)       # no add_listener: ids only
    src.snapshot.install(None, BOT, src.root)
    src.snapshot.install(Client([]), "not-an-id", src.root)

    class Stubborn(Client):
        def add_listener(self, fn, name):
            raise TypeError("no listeners here")

    src.snapshot.install(Stubborn([]), BOT, src.root)
    assert src.snapshot.LIVE[BOT].listeners_ok is False


def test_install_writes_the_directory_once_on_the_bots_loop(src, loop_thread):
    client = Client([Guild(GUILD, "Example Server")], loop=loop_thread)
    _install(src, client)
    index = src.directory.directory_root(src.root) / BOT / "index.json"
    deadline = time.monotonic() + 3
    while not index.exists() and time.monotonic() < deadline:
        time.sleep(0.02)
    assert index.exists()
    assert src.snapshot.LIVE[BOT].heartbeat is not None


def test_changes_are_debounced_into_one_write(src, monkeypatch, loop_thread):
    monkeypatch.setattr(src.snapshot, "DEBOUNCE", 0.05)
    calls = []

    async def fake_refresh(entry, reason, guild_id=None):
        calls.append((reason, guild_id))

    monkeypatch.setattr(src.snapshot, "refresh", fake_refresh)
    guild = Guild(GUILD, "Example Server")
    client = Client([guild])                    # no running loop at install: nothing scheduled yet
    _install(src, client)
    client.loop = loop_thread
    handler = client.listeners["on_guild_channel_update"][0]
    for _ in range(3):
        asyncio.run_coroutine_threadsafe(handler(SimpleNamespace(guild=guild), SimpleNamespace(guild=guild)),
                                         loop_thread).result(2)
    time.sleep(0.3)
    assert calls == [("guild_channel_update", GUILD)]
    assert src.snapshot.LIVE[BOT].heartbeat is not None          # started by the first event on the loop


def test_detach_cancels_pending_writes(src, loop_thread, monkeypatch):
    monkeypatch.setattr(src.snapshot, "DEBOUNCE", 30)
    guild = Guild(GUILD, "Example Server")
    client = Client([guild])
    entry = _install(src, client)
    client.loop = loop_thread
    handler = client.listeners["on_guild_role_update"][0]
    asyncio.run_coroutine_threadsafe(handler(SimpleNamespace(guild=guild), SimpleNamespace(guild=guild)),
                                     loop_thread).result(2)
    handle = next(iter(entry.pending.values()))
    src.snapshot.detach(BOT)
    time.sleep(0.1)
    assert handle.cancelled() and BOT not in src.snapshot.LIVE


def test_a_closed_or_unready_client_writes_no_fresh_directory(src):
    client = Client([Guild(GUILD, "Example Server")])
    client.is_closed = lambda: True
    root = _refresh(src, client)
    assert not (root / "index.json").exists()
    client.is_closed = lambda: False
    client.is_ready = lambda: False
    assert not (_refresh(src, client) / "index.json").exists()
    client.is_ready = lambda: True
    assert (_refresh(src, client) / "index.json").exists()


def test_the_heartbeat_rewrites_the_directory_until_the_client_is_gone(src, monkeypatch):
    monkeypatch.setattr(src.snapshot, "HEARTBEAT", 0.02)
    client = Client([Guild(GUILD, "Example Server")])
    holder = {"client": client}
    entry = src.snapshot.LiveBot(BOT, src.root, lambda: holder["client"])
    src.snapshot.LIVE[BOT] = entry
    reasons = []

    async def refresh(entry_, reason, guild_id=None):
        reasons.append(reason)
        if len(reasons) == 3:
            holder["client"] = None

    monkeypatch.setattr(src.snapshot, "refresh", refresh)
    asyncio.run(asyncio.wait_for(src.snapshot._heartbeat(entry), 2))
    assert reasons == ["heartbeat"] * 3


# ── the RPC methods (live client, read-only) ────────────────────────────────────────────────────


def test_rpc_registers_exactly_the_read_methods_with_the_documented_signature(src):
    registered = {}
    src.rpc.register(SimpleNamespace(register_rpc=lambda name, fn: registered.setdefault(name, fn)), src.instance)
    assert list(registered) == ["directory.guilds", "directory.guild", "members.search", "users.resolve"]
    assert list(registered) == list(src.rpc.READ_METHODS)
    for fn in registered.values():
        params = inspect.signature(fn).parameters
        assert "session_id" in params and any(p.kind is p.VAR_KEYWORD for p in params.values())
    src.rpc.register(SimpleNamespace(), src.instance)                 # a Hermes without plugin RPC: nothing, no error
    assert list(inspect.signature(src.rpc.register).parameters) == ["ctx", "instance"]


def test_rpc_handlers_answer_from_the_live_client_and_only_for_their_own_home(src, loop_thread, settings):
    client = Client([Guild(GUILD, "Live Server")], loop=loop_thread)
    _install(src, client)
    table = src.handlers()
    data = table["directory.guild"]({"bot": BOT, "guild": GUILD}, session_id=None)
    assert data["name"] == "Live Server" and {c["id"] for c in data["channels"]} == {CAT, CHAN}
    assert table["directory.guilds"]({"bot": BOT}, session_id=None)["guilds"][0]["id"] == GUILD
    other = src.handlers(src.anchor.tmp / "another-home")
    assert other["directory.guild"]({"bot": BOT, "guild": GUILD}, session_id=None) is None
    assert table["directory.guild"]({"bot": "900000000000000009", "guild": GUILD}, session_id=None) is None
    for bad in ({"bot": "x", "guild": GUILD}, {"bot": BOT, "guild": "1"}, None):
        with pytest.raises(ValueError):
            table["directory.guild"](bad, session_id=None)


def test_rpc_methods_write_nothing(src, loop_thread, settings):
    """Protection: every RPC method only reads — no file under the plugin's data, no store revision, no
    Discord call beyond reading the cache, searching by prefix and fetching a user."""
    _bind(src)
    guild = Guild(GUILD, "Live Server", [Member(USER, "alice")])
    client = Client([guild], loop=loop_thread)
    client.users[int(USER)] = SimpleNamespace(name="alice", display_name="Alice")
    _install(src, client)
    index = src.directory.directory_root(src.root) / BOT / "index.json"
    deadline = time.monotonic() + 3
    while not index.exists() and time.monotonic() < deadline:   # let install's own first write land
        time.sleep(0.02)
    time.sleep(0.1)
    before, store_before = _tree(src.data), src.store.read().data
    table = src.handlers()
    calls = {"directory.guilds": {"bot": BOT}, "directory.guild": {"bot": BOT, "guild": GUILD},
             "members.search": {"bot": BOT, "guild": GUILD, "q": "al"}, "users.resolve": {"bot": BOT, "ids": [USER]}}
    assert set(calls) == set(src.rpc.READ_METHODS)
    answers = {name: table[name](dict(params), session_id=None) for name, params in calls.items()}
    assert answers["members.search"]["results"][0]["id"] == USER
    assert answers["users.resolve"]["users"][USER]["name"] == "alice"
    time.sleep(0.1)
    assert _tree(src.data) == before and src.store.read().data == store_before
    assert set(client.calls) <= READS, client.calls
    assert guild.queries == [("al", 25, False)]


def test_member_search_over_rpc_is_throttled_and_off_unless_auto(src, loop_thread, settings):
    guild = Guild(GUILD, "Live Server", [Member(USER, "alice"), Member("900000000000000072", "albert")])
    client = Client([guild], loop=loop_thread)
    _install(src, client)
    search = src.handlers()["members.search"]
    assert [r["id"] for r in search({"bot": BOT, "guild": GUILD, "q": "al"}, session_id=None)["results"]] == \
        [USER, "900000000000000072"]
    assert search({"bot": BOT, "guild": GUILD, "q": "ali"}, session_id=None) == {"busy": True, "results": []}
    with pytest.raises(ValueError):
        search({"bot": BOT, "guild": GUILD, "q": "a"}, session_id=None)
    for stored in (False, None, "no", "Off"):
        settings["member_search"] = stored
        assert search({"bot": BOT, "guild": GUILD, "q": "al"}, session_id=None) == {"off": True, "results": []}
        assert src.handlers()["users.resolve"]({"bot": BOT, "ids": [USER]}, session_id=None) == {"users": {}}
    assert len(guild.queries) == 1


def test_member_search_over_rpc_is_off_while_the_configuration_is_unreadable(src, loop_thread, monkeypatch):
    guild = Guild(GUILD, "Live Server", [Member(USER, "alice")])
    _install(src, Client([guild], loop=loop_thread))
    monkeypatch.setattr(src.hermes_api, "plugin_settings", lambda root: None)
    assert src.handlers()["members.search"]({"bot": BOT, "guild": GUILD, "q": "al"}, session_id=None)["off"] is True
    assert guild.queries == []


def test_name_lookups_in_the_gateway_fetch_at_most_ten_unknown_users(src, loop_thread):
    client = Client([Guild(GUILD, "Live Server")], loop=loop_thread)
    fetched = []

    async def fetch_user(ident):
        fetched.append(ident)
        return SimpleNamespace(name=f"u{ident}", display_name="")

    client.fetch_user = fetch_user
    _install(src, client)
    found = src.snapshot.live_users(src.root, BOT, [f"9000000000000002{i:02d}" for i in range(25)])
    assert len(fetched) == src.snapshot.FETCH_LIMIT == 10 and len(found) == 10


def test_a_closed_or_unready_client_gives_no_live_data(src, loop_thread):
    client = Client([Guild(GUILD, "Live Server")], loop=loop_thread)
    _install(src, client)
    assert src.snapshot.live_guild(src.root, BOT, GUILD) is not None
    client.is_ready = lambda: False
    assert src.snapshot.live_guild(src.root, BOT, GUILD) is None and src.snapshot.live_index(src.root, BOT) is None
    client.is_ready = lambda: True
    client.is_closed = lambda: True
    assert src.snapshot.live_guild(src.root, BOT, GUILD) is None
    assert src.snapshot.live_members(src.root, BOT, GUILD, "al") is None


def test_a_call_on_the_bots_own_loop_is_refused_not_deadlocked(src, loop_thread):
    client = Client([], loop=loop_thread)

    async def inner():
        return src.snapshot._on_loop(client, lambda: asyncio.sleep(0), 1.0)

    with pytest.raises(RuntimeError, match="own event loop"):
        asyncio.run_coroutine_threadsafe(inner(), loop_thread).result(3)


def test_a_slow_read_times_out_and_is_cancelled_on_the_bots_loop(src, loop_thread):
    client = Client([], loop=loop_thread)
    state = {"cancelled": False}

    async def slow():
        try:
            await asyncio.sleep(5)
        except asyncio.CancelledError:
            state["cancelled"] = True
            raise

    started = time.monotonic()
    with pytest.raises(Exception):
        src.snapshot._on_loop(client, slow, 0.2)
    assert time.monotonic() - started < 2
    time.sleep(0.2)
    assert state["cancelled"] is True


def test_the_throttle_limits_per_server_and_per_bot(src):
    throttle = src.snapshot.Throttle(per_guild=1.0, per_bot_minute=2)
    assert throttle.allow(BOT, "g1", now=100.0) and not throttle.allow(BOT, "g1", now=100.5)
    assert throttle.allow(BOT, "g2", now=100.6) and not throttle.allow(BOT, "g3", now=100.7)   # 2 per minute
    assert throttle.allow(BOT, "g3", now=161.0)


# ── member search and names from the page's backend (REST with this bot's token) ───────────────


def test_member_search_uses_rest_only_with_this_bots_token(src, monkeypatch):
    _bind(src)
    src.backend.token = "token-value"
    seen = []

    def fake_rest(path, token):
        seen.append(path)
        if path == "/oauth2/applications/@me":
            return {"id": BOT}
        return [{"user": {"id": USER, "username": "alice", "global_name": "Alice"}, "nick": None}]

    monkeypatch.setattr(src.members, "_rest", fake_rest)
    response = src.call("GET", f"/members/{BOT}/{GUILD}", query={"q": "al"})
    assert response.status == 200 and response.body["source"] == "rest"
    assert response.body["results"] == [{"id": USER, "name": "alice", "display_name": "Alice", "avatar": None}]
    assert seen[1].startswith(f"/guilds/{GUILD}/members/search?") and "token-value" not in json.dumps(response.body)
    src.members.reset()

    def other_bots_token(path, token):
        if path == "/oauth2/applications/@me":
            return {"id": "900000000000000999"}
        return [{"user": {"id": USER, "username": "bob"}, "nick": None}]

    monkeypatch.setattr(src.members, "_rest", other_bots_token)
    monkeypatch.setattr(src.members, "REST_THROTTLE", src.snapshot.Throttle())
    refused = src.call("GET", f"/members/{BOT}/{GUILD}", query={"q": "bo"})   # the token is another bot's
    assert refused.status == 503 and "not available" in refused.body["error"]["message"]
    assert refused.body["off"] is False
    src.backend.token = None
    assert src.call("GET", f"/members/{BOT}/{GUILD}", query={"q": "ca"}).status == 503


@pytest.mark.parametrize("stored", [False, None, "no", "Off", "off"])
def test_member_search_is_off_for_anything_but_auto(src, monkeypatch, stored):
    _bind(src)
    src.backend.token = "token-value"
    monkeypatch.setattr(src.members, "_rest", lambda path, token: (_ for _ in ()).throw(AssertionError(path)))
    src.backend.settings["member_search"] = stored
    response = src.call("GET", f"/members/{BOT}/{GUILD}", query={"q": "al"})
    assert response.status == 503 and "switched off" in response.body["error"]["message"] and response.body["off"]
    assert src.call("GET", "/meta").body["features"]["member_search"] is False
    assert src.call("GET", f"/users/{BOT}", query={"ids": USER}).body == {"users": {}}
    src.backend.unreadable = True
    assert src.call("GET", f"/members/{BOT}/{GUILD}", query={"q": "al"}).status == 503


def test_member_search_checks_its_query_and_is_throttled(src, monkeypatch):
    _bind(src)
    src.backend.token = "token-value"
    monkeypatch.setattr(src.members, "_rest", lambda path, token: {"id": BOT} if path.startswith("/oauth2") else [])
    assert src.call("GET", f"/members/{BOT}/{GUILD}", query={"q": "a"}).status == 422
    assert src.call("GET", f"/members/{BOT}/{GUILD}", query={"q": "al"}).status == 200
    second = src.call("GET", f"/members/{BOT}/{GUILD}", query={"q": "bo"})
    assert second.status == 503 and "too fast" in second.body["error"]["message"]


def test_user_names_over_rest_stop_at_the_first_network_failure_or_a_rate_limit(src, monkeypatch):
    _bind(src)
    src.backend.token = "token-of-this-bot"
    calls = []
    failure = {"error": src.members.urllib.error.URLError("timed out")}

    def rest(path, token):
        calls.append(path)
        if path == "/oauth2/applications/@me":
            return {"id": BOT}
        raise failure["error"]

    monkeypatch.setattr(src.members, "_rest", rest)
    ids = ",".join(f"9000000000000001{i:02d}" for i in range(10))
    assert src.call("GET", f"/users/{BOT}", query={"ids": ids}).body == {"users": {}}
    assert len([c for c in calls if c.startswith("/users/")]) == 1
    src.members.reset()
    calls.clear()
    failure["error"] = src.members.urllib.error.HTTPError("x", 429, "Too Many Requests", {}, None)
    assert src.call("GET", f"/users/{BOT}", query={"ids": ids}).body == {"users": {}}
    assert len([c for c in calls if c.startswith("/users/")]) == 1


def test_the_token_owner_is_checked_again_after_ten_minutes_and_a_network_failure_soon(src, monkeypatch):
    clock = {"now": 1000.0}
    monkeypatch.setattr(src.members.time, "monotonic", lambda: clock["now"])
    answers = {"app": BOT}
    asked = []

    def rest(path, token):
        asked.append(path)
        if answers["app"] is None:
            raise src.members.urllib.error.URLError("down")
        return {"id": answers["app"]}

    monkeypatch.setattr(src.members, "_rest", rest)
    tokens = lambda: "tok"  # noqa: E731
    assert src.members._token_for(BOT, tokens) == "tok"
    answers["app"] = "900000000000000999"
    clock["now"] += 500
    assert src.members._token_for(BOT, tokens) == "tok" and len(asked) == 1        # cached
    clock["now"] += 200
    assert src.members._token_for(BOT, tokens) is None and len(asked) == 2         # re-checked after 10 min
    src.members.reset()
    answers["app"] = None
    assert src.members._token_for(BOT, tokens) is None                              # network down
    answers["app"] = BOT
    clock["now"] += 90
    assert src.members._token_for(BOT, tokens) == "tok"                             # retried after a minute


def test_the_backend_has_no_live_or_rpc_source_of_its_own(src, loop_thread):
    """The page's backend reads files and REST only; live data over RPC is the page's own fallback."""
    _bind(src)
    _install(src, Client([Guild(GUILD, "Live Server")], loop=loop_thread))
    for path in sorted(src.directory.directory_root(src.root).rglob("*.json")):
        path.unlink()
    body = src.call("GET", f"/directory/{BOT}/{GUILD}").body
    assert body["source"] == "none"
    assert not hasattr(src.directory, "register_provider")


def test_the_discord_attributes_the_directory_reads_exist_in_discord_py():
    """The fakes above mirror discord.py (Hermes' pin); this keeps them honest."""
    discord = pytest.importorskip("discord")
    from discord.ext import commands

    params = inspect.signature(discord.Guild.query_members).parameters
    assert {"query", "limit", "cache"} <= set(params)
    for owner, names in ((discord.Guild, ("channels", "threads", "roles", "emojis", "me", "icon", "get_channel")),
                         (discord.TextChannel, ("category_id", "position", "permissions_for", "type")),
                         (discord.Thread, ("parent_id", "permissions_for", "type")),
                         (discord.Role, ("is_default", "color", "position", "managed")),
                         (discord.Emoji, ("animated", "available")), (discord.Asset, ("key",)),
                         (discord.Member, ("display_name", "display_avatar")),
                         (discord.Permissions, ("view_channel", "send_messages")),
                         (commands.Bot, ("add_listener", "remove_listener", "get_guild", "get_user", "fetch_user",
                                         "is_ready", "is_closed", "guilds"))):
        for name in names:
            assert hasattr(owner, name), f"{owner.__name__}.{name}"
