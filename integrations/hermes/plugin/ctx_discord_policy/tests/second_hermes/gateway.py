"""A gateway for one test run, as a process of its own: ``python gateway.py <folder> <what>``. Hermes' own
``GatewayRunner`` and Discord adapter without a connection, the plugin installed in the bot's profile and in a member
profile that is switched on for a second Hermes, an apply before the start, and a stand-in for the model.

``build``: the Hermes root as an operator leaves it. ``run``: the messages of :func:`main`, sent through the handler Hermes
gives its Discord adapter; what came of each is printed as one line of JSON (``name``, ``said``: what the member read,
``messages``: their ids, ``answers``: the message each answer in the channel replies to and its text, ``asked``: the calls the
model got meanwhile, ``here``: what the agents were asked that were begun in this process, ``left``: the channel histories
that still lie in the second Hermes' folder then)."""

from __future__ import annotations

import asyncio
import base64
import datetime
import json
import os
import re
import sys
import time
from pathlib import Path
from types import SimpleNamespace

HERE = Path(__file__).resolve().parent
PLUGIN_ROOT = HERE.parents[1]
sys.path[:0] = [os.environ["HERMES_SRC"], str(PLUGIN_ROOT), str(PLUGIN_ROOT / "tests")]
os.chdir(os.environ["HERMES_SRC"])

from contract.test_without_plugin import BOT, GUILD, MEMBER, OP, ROLE_HOLDER, _discord_objects, install_in, message  # noqa: E402
from fakes import stacks, standin_model  # noqa: E402
from fakes.hermes_homes import edit_config, install_plugin, load_in  # noqa: E402

FOLDER = Path(sys.argv[1])
ROOT = FOLDER / "root"
FRONT = ROOT / "profiles" / "members-front"
RUN = ROOT / "plugin-data" / "ctx_discord_policy" / "members" / "members" / "run"
KEY = "sk-of-the-member-profile"
LIMIT = 120                     # seconds for what comes of one message
PICTURE = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")


def build(port: int) -> None:
    from dsp import manage
    from dsp.managed.liveness import GatewayStart
    from dsp.store import ops
    from hermes_cli.profiles import create_profile

    ROOT.mkdir(parents=True)
    (ROOT / "config.yaml").write_text(json.dumps({
        "model": {"default": "test-model", "provider": "custom", "base_url": f"http://127.0.0.1:{port}/v1",
                  "api_key": "sk-of-the-operator"},
        "group_sessions_per_user": False,                           # one conversation for everybody in a channel
        "discord": {"allow_from": [OP], "require_mention": True, "auto_thread": False,
                    "group_user_allowed_commands": ["btw", "bg", "background"]},   # commands that ask a model
        "platforms": {"discord": {"enabled": True}},
        "plugins": {"enabled": ["ctx_discord_policy"], "entries": {"ctx_discord_policy": {"settings": {
            "operators": [OP], "member_second_hermes": "members"}}}}}), encoding="utf-8")
    # A login of the operator's: Hermes gives it to every profile that has no key of its own.
    (ROOT / "auth.json").write_text(json.dumps({"version": 1, "providers": {}, "credential_pool": {"openrouter": [{
        "id": "op", "label": "operator", "auth_type": "api_key", "priority": 0, "source": "manual",
        "access_token": "sk-of-the-operators-login", "base_url": f"http://127.0.0.1:{port}/v1"}]}}), encoding="utf-8")
    os.chmod(ROOT / "auth.json", 0o600)
    install_plugin(ROOT / "plugins" / "ctx_discord_policy")
    create_profile("members", no_alias=True, no_skills=True, seed_model=False)
    members = ROOT / "profiles" / "members"
    install_in(members)
    edit_config(members, lambda doc: doc.update(model={
        "default": "test-model", "provider": "custom", "base_url": f"http://127.0.0.1:{port}/v1", "api_key": KEY,
        "supports_vision": True}))
    store = manage.store(ROOT)
    ops.activate(store, BOT, GUILD, by="cli")
    ops.set_profiles(store, BOT, GUILD, members="members", by="cli")
    ops.set_member_role(store, BOT, GUILD, GUILD, by="cli")         # @everyone
    ops.set_general_profile(store, BOT, "members", by="cli")
    ops.set_guidance(store, BOT, GUILD, "Speak like a pirate.", by="cli")
    ops.finish(store, BOT, GUILD, by="cli")
    served = ("default", "members", "members-front")
    manage.reconcile(BOT, root=ROOT, start=GatewayStart(1, time.time() - 60, served))
    report = manage.reconcile(BOT, root=ROOT, start=GatewayStart(2, time.time() + 60, served))
    if report.admitted != [GUILD]:
        sys.exit(f"nobody was let in: {report.pending} {report.problems}")


class Gateway:
    """Started as ``hermes gateway run`` starts it (``gateway/run_bootstrap.py:start_gateway``), as far as that needs no
    connection: the homes reserved, a session authority for each of them, the Discord adapter made and wired by the runner,
    the bot connected, and only then every other served profile's plugins loaded. The authority is what keeps the messages that come in while a turn runs: without it
    Hermes' code takes another way with them (the adapter's slot and the runner's overflow), which no gateway of a supported
    version goes."""

    @classmethod
    async def start(cls) -> "Gateway":
        from gateway.run import GatewayRunner, _multiplex_profile_homes, load_gateway_config_for_runner
        from gateway.run_bootstrap import _start_gateway_reserve_profiles
        from gateway.run_runtime import initialize_gateway_runtime

        config = load_gateway_config_for_runner()
        homes = _multiplex_profile_homes(config)
        if FRONT.resolve() not in {Path(home).resolve() for _name, home in homes} or not _start_gateway_reserve_profiles(homes):
            sys.exit(f"this gateway does not serve the front: {homes}")
        config._runtime_profile_homes = tuple(homes)
        runner = GatewayRunner(config)
        await initialize_gateway_runtime(runner)
        gateway = cls(runner)
        gateway.connect()
        await runner._start_secondary_profile_adapters()
        return gateway

    def __init__(self, runner) -> None:
        from gateway.config import Platform
        from gateway.platforms.base import SendResult
        from gateway.platforms.helpers import MessageDeduplicator
        from run_agent import AIAgent

        self.asked: list[dict] = []
        self.begun: list[str] = []
        self.sent: list[str] = []
        self.answers: list[list[str]] = []              # the message each is a reply to, and its text
        self.attached: tuple = ()                       # as Hermes' adapter hands on what it fetched from Discord
        self.numbers = iter(range(700, 9000))
        begin = AIAgent.run_conversation

        def counted(agent, *args, **kwargs):
            self.begun.append(str(kwargs.get("user_message") or args[:1])[:200])
            return begin(agent, *args, **kwargs)
        AIAgent.run_conversation = counted
        self.runner = runner
        self.adapter = adapter = runner._create_adapter(Platform.DISCORD, runner.config.platforms[Platform.DISCORD])
        runner._wire_adapter_handlers(adapter)
        runner.adapters = {Platform.DISCORD: adapter}
        adapter._dedup = getattr(adapter, "_dedup", None) or MessageDeduplicator()
        self.d = d = _discord_objects()
        adapter._client = self.native = SimpleNamespace(user=d.client.user, application_id=int(BOT),
                                                        get_guild=d.client.get_guild, get_channel=d.client.get_channel)
        adapter._derive_connect_gates()
        self.events: list = []

        async def capture(event):
            self.events.append(event)

        async def attachments(_attachments, files_only=()):
            return self.attached or ([], [], [], None)

        async def send(chat_id, content=None, reply_to=None, metadata=None, **_):
            self.sent.append(str(content))
            self.answers.append([str(reply_to or ""), str(content)])
            return SendResult(success=True, message_id=str(8 * 10 ** 17 + len(self.sent)))

        async def nothing(*_args, **_kwargs):
            return None

        async def fetch_member(guild, user_id):         # Hermes asks Discord for a member's roles again
            return guild.get_member(user_id)

        type(d.guild).fetch_member = fetch_member

        adapter.handle_message, adapter._collect_attachment_media, adapter.send = capture, attachments, send
        adapter.send_typing = adapter.stop_typing = nothing

    @staticmethod
    def module(name: str, home: Path = ROOT):
        """A module of the copy of the plugin that is loaded in ``home``; None where none is."""
        from hermes_cli.plugins import get_plugin_manager
        from hermes_constants import reset_hermes_home_override, set_hermes_home_override

        token = set_hermes_home_override(str(home))
        try:
            loaded = [p.module for p in get_plugin_manager()._plugins.values() if p.manifest.name == "ctx_discord_policy"]
        finally:
            reset_hermes_home_override(token)
        return sys.modules[f"{loaded[0].__name__}.dsp.{name}"] if loaded and loaded[0] else None

    def connect(self) -> None:
        """What Hermes does with the platform handler of the bot profile's copy when the bot connects."""
        register, instance = self.module("register"), self.module("instance")
        register.platform_handler(instance.Instance("ctx_discord_policy", "default", ROOT, ROOT))(self.native, self.adapter)

    async def event(self, text: str, author=None, mention: bool = True):
        msg = message(SimpleNamespace(d=self.d), author or self.d.member, self.d.channel, next(self.numbers), text,
                      mention=mention)
        msg.created_at = datetime.datetime.now(datetime.timezone.utc)       # Hermes writes it into its queue
        admitted, role = self.adapter._discord_message_admission(msg, claim=True)
        if not admitted:
            raise RuntimeError("Hermes' admission refused the message")
        before = len(self.events)
        await self.adapter._handle_message(msg, role_authorized=role)
        return self.events[before]

    async def meanwhile(self, name: str, *messages) -> None:
        """Through the adapter's own entry, which keeps what comes in while a turn runs."""
        from gateway.platforms.base import BasePlatformAdapter

        events = []
        for text, author in messages:
            events.append(await self.event(text, author))

        async def all_of_them():
            for event in events:
                await BasePlatformAdapter.handle_message(self.adapter, event)
                await asyncio.sleep(0.7)
            quiet = 0
            while quiet < 10:
                quiet = 0 if [t for t in list(self.adapter._background_tasks) if not t.done()] else quiet + 1
                await asyncio.sleep(0.2)
            return None
        await self._told(name, events, [stacks.within(LIMIT * len(events), all_of_them(), name, ROOT)])

    @staticmethod
    def fetched(what: str) -> tuple:
        """As Hermes' adapter hands on what it fetched from Discord, in the cache Hermes itself puts it in."""
        from gateway.platforms.base import cache_document_from_bytes, cache_image_from_bytes

        if what == "a text file":
            return ([cache_document_from_bytes(b"what the notes say", "notes.txt")], ["text/plain"], [True],
                    "[Content of notes.txt]:\nwhat the notes say")
        if what == "a document":
            return [cache_document_from_bytes(b"%PDF-1.7", "plan.pdf")], ["application/pdf"], [False], None
        pictures = [PICTURE, PICTURE + b"another"][:2 if what == "two pictures" else 1]
        return [cache_image_from_bytes(p, ".png") for p in pictures], ["image/png"] * len(pictures), [False] * len(pictures), None

    async def tell(self, name: str, *messages, limit: float = LIMIT, attached: str = "", joined: bool = False) -> None:
        """``attached``: what :meth:`fetched` knows. ``joined``: by Hermes, before anybody has seen one of them."""
        from gateway.platforms.base import MessageType, merge_pending_message_event

        events = []
        for text, author in messages:
            if attached:
                self.attached = self.fetched(attached)
            events.append(event := await self.event(text, author))
            if attached:
                event.message_type = MessageType.PHOTO if "picture" in attached else MessageType.DOCUMENT
        self.attached = ()
        if joined:
            slot: dict = {}
            for event in events:
                merge_pending_message_event(slot, "", event)
            events = list(slot.values())
        await self._told(name, events, [
            stacks.within(limit, self.adapter._message_handler(event), name, ROOT) for event in events])

    async def _told(self, name: str, events: list, turns: list) -> None:
        asked, begun, sent, answered = len(self.asked), len(self.begun), len(self.sent), len(self.answers)
        began = time.monotonic()
        answers = [await turn for turn in turns]
        await asyncio.sleep(0.3)
        print(json.dumps({"name": name, "said": [str(a) for a in answers if a is not None] + self.sent[sent:],
                          "messages": [str(e.message_id) for e in events], "answers": self.answers[answered:],
                          "asked": self.asked[asked:], "here": self.begun[begun:],
                          "left": len(list((RUN / "hermes/plugin-data/ctx_discord_policy/history").glob("*"))),
                          "seconds": round(time.monotonic() - began, 1),
                          "routed": sorted({str(getattr(e.source, "profile", None)) for e in events})}), flush=True)


async def main() -> None:
    gateway = await Gateway.start()
    gateway.asked = Model.seen
    d, tell = gateway.d, gateway.tell
    relay, front = gateway.module("second.relay"), gateway.module("second.front")
    gateway.module("managed.withdraw").INTERVAL = 3600      # what is spoiled below is written again when the test says so
    ann, ben = d.member, d.role_holder
    await tell("the first message", ("one", ann))
    await tell("the second one knows the first", ("two", ann))
    await tell("two members in one conversation with the same text", ("same", ann), ("same", ben))
    await tell("a dropped message between two", ("before", ann), ("see @url:http://127.0.0.1/x", ben), ("after", ben))
    facts = gateway.module("turn.facts")
    for number, name in ((9001, "Ann"), (9002, "Ben"), (9003, "Ann"), (9004, "Ben"), (9005, "Ben"), (9006, "Ann")):
        facts.write(ROOT, str(number), {"message_id": str(number), "quotes_member": f"asked by {name}"})
    gateway.numbers = iter([*range(9001, 9007), *range(9100, 9900)])
    await tell("the author of each is named", ("yes", ann), ("yes", ben))
    await tell("Ann's and Ben's pictures in one", ("mine", ann), ("mine too", ben), attached="a picture", joined=True)
    await tell("Ben's and Ann's pictures in one", ("mine", ben), ("mine too", ann), attached="a picture", joined=True)
    await gateway.meanwhile("while a turn runs", ("SLOW 4", ann), ("meanwhile one", ann), ("meanwhile two", ben),
                            ("meanwhile three", ann), ("meanwhile four", ben))
    declined = gateway.module("policy.hooks", FRONT)._DECLINED         # else the same member is told once a minute
    for name, text in (("a turn in the background", "/bg do it"), ("the same by its long name", "/background do it"),
                       ("a side question", "/btw do it")):
        declined.clear()
        await tell(name, (text, ann))
    for what in ("a picture", "two pictures", "a text file", "a document"):
        await tell(what, ("what is this", ann), attached=what)
    took = gateway.module("second.attachments")
    taken = took.taken

    def gone(files, homes, room):                       # after the front has noted them, and before the relay opens them
        for file in files:
            (homes[file.home] / file.place / file.file).unlink()
        return taken(files, homes, room)
    took.taken = gone
    await tell("a picture that is gone", ("what is this", ann), attached="a picture")
    took.taken = taken

    # The channel's history: the tool in the second Hermes, called by the model
    history = {"available": True, "denied": False, "reason": "", "max_limit": 50, "messages": [
        {"id": str(9 * 10 ** 17 + n), "author": "Ben", "at": "2026-12-25T10:00Z", "text": f"line {n}", "attachments": []}
        for n in (3, 2, 1)]}
    here = {"guild_id": GUILD, "channel_id": str(d.channel.id), "parent_channel_id": None, "history": history}
    call = 'CALL policy_channel_history {"limit": 2}'
    gateway.numbers = iter([9950, 9951, 9952, 9953, 9954, *range(9960, 9999)])
    facts.write(ROOT, "9950", {**here, "author_id": MEMBER})
    facts.write(ROOT, "9952", {**here, "author_id": MEMBER, "channel_id": "970000000000009999"})
    facts.write(ROOT, "9953", {**here, "author_id": ROLE_HOLDER, "history": {
        "available": False, "denied": True, "reason": "not everybody here may read it", "max_limit": 50, "messages": []}})
    await tell("the history", (call, ann))
    await tell("the history, and nothing written down", (call, ann))
    await tell("the history, of another channel", (call, ann))
    await tell("the history, and Ben may not read it", (call, ben))
    # Both files gone, and Hermes loads the plugins of that profile anew before the gateway has written them again
    kept = {name: (FRONT / name).read_bytes() for name in ("config.yaml", ".env")}
    for name in kept:
        (FRONT / name).unlink()
    load_in(FRONT)
    await tell("its plugins loaded anew, neither", ("hello", ann))
    print(json.dumps({"name": "after that", "same": {name: (FRONT / name).read_bytes() == was for name, was in kept.items()}}),
          flush=True)
    declined = gateway.module("policy.hooks", FRONT)._DECLINED

    relay.stop(ROOT)
    relay._RELAYS.clear()
    await asyncio.sleep(1.5)
    declined.clear()
    await tell("no relay", ("hello", ann))

    kept = {name: (FRONT / name).read_bytes() for name in ("config.yaml", ".env")}

    def spoil(*names, key: bool = False):
        for name in names:
            (FRONT / name).unlink()
        if key:
            (FRONT / ".env").write_bytes(re.sub(rb"KEY=\w+", b"KEY=wrong", kept[".env"]))

    def unload():
        """Hermes looked for the front's plugins and found none, and the copy that was there could not write them again. The
        files are all there."""
        if there := gateway.module("second.front", FRONT):
            there.last_look = lambda *_: None
        link = FRONT / "plugins" / "ctx_discord_policy"
        target = os.readlink(link)
        link.unlink()
        load_in(FRONT)
        link.symlink_to(target)

    def restore():
        for name, content in kept.items():
            (FRONT / name).write_bytes(content)

    # A gateway that starts with a front in which nothing was loaded yet, and whose files go before anybody has written there
    unload()
    gateway.connect()
    spoil("config.yaml", ".env")
    for more, text in (("", "hello"), (", in the background", "/bg do it"), (", a picture", "what is this")):
        if copy := gateway.module("policy.hooks", FRONT):
            copy._DECLINED.clear()
        await tell("nothing but the connection loaded it, neither" + more, (text, ann),
                   attached="a picture" if "picture" in more else "")
    restore()

    # The files of the front, one after the other, with the plugin's copy loaded and then without it
    load_in(FRONT)
    declined = gateway.module("policy.hooks", FRONT)._DECLINED
    await tell("the relay is back", ("hello again", ann))
    changes = {"no config.yaml": lambda: spoil("config.yaml"), "no .env": lambda: spoil(".env"),
               "neither": lambda: spoil("config.yaml", ".env"), "a wrong key": lambda: spoil(key=True)}
    for name, change in changes.items():
        change()
        declined.clear()
        await tell(f"loaded, {name}", ("hello", ann))
        restore()
    unload()
    await tell("not loaded", ("hello", ann))
    for name, change in changes.items():
        if name != "neither":                       # nothing says any more that this is a front: below
            change()
            await tell(f"not loaded, {name}", ("hello", ann))
            restore()
    changes["neither"]()
    front.mend(ROOT)                                # as the gateway does every half minute
    await tell("written again, and loaded with it", ("hello", ann))
    unload()
    await tell("not loaded, in the background", ("/bg do it", ann))         # its agent begins whenever Hermes comes to it
    await tell("not loaded, a side question", ("/btw do it", ann))
    await tell("not loaded, a picture", ("what is this", ann), attached="a picture")
    front.mend(ROOT)
    print(json.dumps({"name": "the front", "problems": front.problems("members", ROOT)}), flush=True)
    status = gateway.module("second.needs").said(ROOT, os.getpid())
    print(json.dumps({"name": "status", "state": status, "lines": gateway.module("second.needs").lines(ROOT, os.getpid())}),
          flush=True)
    broker = relay._RELAYS[str(ROOT)].hold.broker.process
    relay.stop(ROOT)
    await stacks.within(60, asyncio.to_thread(broker.wait), "the broker's end, after that of its second Hermes", ROOT)


class Model(standin_model.Model):
    seen: list = []

    def do_POST(self):  # noqa: N802
        size = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(size)
        request = json.loads(body or b"{}")
        said = request.get("messages") or []
        self.seen.append({
            "key": self.headers.get("Authorization", "").removeprefix("Bearer "),
            "system": "\n".join(str(m.get("content")) for m in said if m.get("role") == "system"),
            "users": [m["content"] if isinstance(m["content"], str) else json.dumps(m["content"]) for m in said
                      if m.get("role") == "user"], "tools": [t["function"]["name"] for t in request.get("tools") or []],
            "results": [m["content"] if isinstance(m["content"], str) else json.dumps(m["content"]) for m in said
                        if m.get("role") == "tool"]})
        import io
        self.rfile = io.BytesIO(body)
        super().do_POST()


if __name__ == "__main__":
    os.environ.update(HERMES_HOME=str(ROOT), HERMES_DISCORD_TEXT_BATCH_DELAY_SECONDS="0", DISCORD_BOT_TOKEN="",
                      HOME=str(FOLDER / "home"), HERMES_DISABLE_LAZY_INSTALLS="1")
    (FOLDER / "home").mkdir(exist_ok=True)
    stacks.of_this_one()
    if sys.argv[2] == "build":
        build(int(sys.argv[3]))
    else:
        import logging
        logging.basicConfig(level=logging.INFO, filename=str(FOLDER / "gateway.log"))
        standin_model.Model = Model
        server = standin_model._Server(("127.0.0.1", int(sys.argv[3])), Model)
        import threading
        threading.Thread(target=server.serve_forever, daemon=True).start()
        asyncio.run(main())
        sys.stdout.flush()
    os._exit(0)
