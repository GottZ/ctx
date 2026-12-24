"""A gateway for one test run, as a process of its own: ``python gateway.py <folder> <what>``. Hermes' own
``GatewayRunner`` and Discord adapter without a connection, the plugin installed in the bot's profile and in a member
profile that is switched on for a second Hermes, an apply before the start, and a stand-in for the model.

``build``: the Hermes root as an operator leaves it. ``run``: the messages of :func:`main`, sent through the handler Hermes
gives its Discord adapter; what came of each is printed as one line of JSON (``name``, ``said``: what the member read,
``asked``: the calls the model got meanwhile, ``here``: how often an agent was begun in this process)."""

from __future__ import annotations

import asyncio
import base64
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
from fakes import standin_model  # noqa: E402
from fakes.hermes_homes import edit_config, install_plugin, load_in  # noqa: E402

FOLDER = Path(sys.argv[1])
ROOT = FOLDER / "root"
FRONT = ROOT / "profiles" / "members-front"
KEY = "sk-of-the-member-profile"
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
        "default": "test-model", "provider": "custom", "base_url": f"http://127.0.0.1:{port}/v1", "api_key": KEY}))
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
    def __init__(self) -> None:
        from gateway.config import Platform, load_gateway_config
        from gateway.platforms.base import SendResult
        from gateway.platforms.helpers import MessageDeduplicator
        from gateway.run import GatewayRunner
        from plugins.platforms.discord.adapter import DiscordAdapter
        from run_agent import AIAgent

        self.asked: list[dict] = []
        self.begun: list[str] = []
        self.sent: list[str] = []
        self.numbers = iter(range(700, 9000))
        self.managers = {ROOT: load_in(ROOT)}
        for home in (FRONT, ROOT / "profiles" / "members"):
            self.managers[home] = load_in(home)
        begin = AIAgent.run_conversation

        def counted(agent, *args, **kwargs):
            self.begun.append("an agent")
            return begin(agent, *args, **kwargs)
        AIAgent.run_conversation = counted
        config = load_gateway_config()
        self.runner = runner = GatewayRunner(config)
        self.adapter = adapter = DiscordAdapter(config.platforms[Platform.DISCORD])
        runner.adapters = {Platform.DISCORD: adapter}
        adapter.gateway_runner = runner
        adapter._dedup = getattr(adapter, "_dedup", None) or MessageDeduplicator()
        self.d = d = _discord_objects()
        adapter._client = self.native = SimpleNamespace(user=d.client.user, application_id=int(BOT),
                                                        get_guild=d.client.get_guild, get_channel=d.client.get_channel)
        adapter._derive_connect_gates()
        self.events: list = []

        async def capture(event):
            self.events.append(event)

        async def no_media(_attachments, files_only=()):
            return [], [], [], None

        async def send(chat_id, content=None, reply_to=None, metadata=None, **_):
            self.sent.append(str(content))
            return SendResult(success=True, message_id=str(8 * 10 ** 17 + len(self.sent)))

        async def nothing(*_args, **_kwargs):
            return None

        adapter.handle_message, adapter._collect_attachment_media, adapter.send = capture, no_media, send
        adapter.send_typing = adapter.stop_typing = nothing
        adapter.set_message_handler(runner._primary_message_handler())

    @staticmethod
    def _modules(name: str) -> list:
        """A module of each loaded copy of the plugin, in the order they were loaded: the bot profile's, the front's."""
        place = str((ROOT / "plugins" / "ctx_discord_policy" / "dsp" / (name.replace(".", "/") + ".py")).resolve())
        return [m for key, m in list(sys.modules.items()) if key.endswith(f"dsp.{name}")
                and os.path.realpath(str(getattr(m, "__file__", ""))) == place]

    def module(self, name: str):
        return self._modules(name)[0]

    def front_module(self, name: str):
        return self._modules(name)[-1]

    def connect(self) -> None:
        """What Hermes does with the platform handler of the bot profile's copy when the bot connects."""
        register, instance = self.module("register"), self.module("instance")
        register.platform_handler(instance.Instance("ctx_discord_policy", "default", ROOT, ROOT))(self.native, self.adapter)

    async def event(self, text: str, author=None, mention: bool = True):
        msg = message(SimpleNamespace(d=self.d), author or self.d.member, self.d.channel, next(self.numbers), text,
                      mention=mention)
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
        await self._told(name, events, [all_of_them()])

    async def tell(self, name: str, *messages, limit: float = 120, picture: bool = False) -> None:
        events = [await self.event(text, author) for text, author in messages]
        for event in events if picture else ():
            from gateway.platforms.base import MessageType

            file = FOLDER / "picture.png"
            file.write_bytes(PICTURE)
            event.media_urls, event.media_types, event.message_type = [str(file)], ["image/png"], MessageType.PHOTO
        await self._told(name, events, [asyncio.wait_for(self.adapter._message_handler(event), limit) for event in events])

    async def _told(self, name: str, events: list, turns: list) -> None:
        asked, begun, sent = len(self.asked), len(self.begun), len(self.sent)
        began = time.monotonic()
        answers = [await turn for turn in turns]
        await asyncio.sleep(0.3)
        print(json.dumps({"name": name, "said": [str(a) for a in answers if a is not None] + self.sent[sent:],
                          "asked": self.asked[asked:], "here": len(self.begun) - begun,
                          "seconds": round(time.monotonic() - began, 1),
                          "routed": sorted({str(getattr(e.source, "profile", None)) for e in events})}), flush=True)


async def main(gateway: Gateway) -> None:
    d, tell = gateway.d, gateway.tell
    gateway.connect()
    relay, front = gateway.module("second.relay"), gateway.module("second.front")
    ann, ben = d.member, d.role_holder
    await tell("the first message", ("one", ann))
    await tell("the second one knows the first", ("two", ann))
    await tell("two members in one conversation with the same text", ("same", ann), ("same", ben))
    await tell("a dropped message between two", ("before", ann), ("see @url:http://127.0.0.1/x", ben), ("after", ben))
    facts = gateway.module("turn.facts")
    for number, name in ((9001, "Ann"), (9002, "Ben")):
        facts.write(ROOT, str(number), {"message_id": str(number), "quotes_member": f"asked by {name}"})
    gateway.numbers = iter([9001, 9002, *range(9100, 9900)])
    await tell("the author of each is named", ("yes", ann), ("yes", ben))
    await gateway.meanwhile("while a turn runs", ("SLOW 3", ann), ("meanwhile one", ben), ("meanwhile two", ann))
    declined = gateway.front_module("policy.hooks")._DECLINED          # else the same member is told once a minute
    for name, text in (("a turn in the background", "/bg do it"), ("the same by its long name", "/background do it"),
                       ("a side question", "/btw do it")):
        declined.clear()
        await tell(name, (text, ann))
    await tell("a picture", ("what is this", ann), picture=True)

    relay.stop(ROOT)
    relay._RELAYS.clear()
    await asyncio.sleep(1.5)
    declined.clear()
    await tell("no relay", ("hello", ann))

    # The files of the front, one after the other, with the plugin's copy loaded and then without it
    declined.clear()
    kept = {name: (FRONT / name).read_bytes() for name in ("config.yaml", ".env")}

    def spoil(*names, key: bool = False):
        for name in names:
            (FRONT / name).unlink()
        if key:
            (FRONT / ".env").write_bytes(re.sub(rb"KEY=\w+", b"KEY=wrong", kept[".env"]))

    def restore():
        for name, content in kept.items():
            (FRONT / name).write_bytes(content)

    gateway.connect()
    await tell("the relay is back", ("hello again", ann))
    changes = {"no config.yaml": lambda: spoil("config.yaml"), "no .env": lambda: spoil(".env"),
               "neither": lambda: spoil("config.yaml", ".env"), "a wrong key": lambda: spoil(key=True)}
    for name, change in changes.items():
        change()
        declined.clear()
        await tell(f"loaded, {name}", ("hello", ann))
        restore()
    (FRONT / "plugins" / "ctx_discord_policy").unlink()
    load_in(FRONT)
    await tell("not loaded", ("hello", ann))
    for name, change in changes.items():
        change()
        if name == "neither":                       # nothing says any more that this is a front: written again within half
            front.mend(ROOT)                        # a minute, and before the bot connects
        await tell(f"not loaded, {name}", ("hello", ann))
        restore()
    await tell("not loaded, in the background", ("/bg do it", ann))
    await tell("not loaded, a side question", ("/btw do it", ann))
    await tell("not loaded, a picture", ("what is this", ann), picture=True)
    front.mend(ROOT)
    print(json.dumps({"name": "the front", "problems": front.problems("members", ROOT)}), flush=True)
    status = gateway.module("second.needs").said(ROOT, os.getpid())
    print(json.dumps({"name": "status", "state": status, "lines": gateway.module("second.needs").lines(ROOT, os.getpid())}),
          flush=True)
    broker = relay._RELAYS[str(ROOT)].hold.broker.process
    relay.stop(ROOT)
    await asyncio.to_thread(broker.wait, 60)            # it ends after its second Hermes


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
                      if m.get("role") == "user"], "tools": [t["function"]["name"] for t in request.get("tools") or []]})
        import io
        self.rfile = io.BytesIO(body)
        super().do_POST()


if __name__ == "__main__":
    os.environ.update(HERMES_HOME=str(ROOT), HERMES_DISCORD_TEXT_BATCH_DELAY_SECONDS="0", DISCORD_BOT_TOKEN="",
                      HOME=str(FOLDER / "home"), HERMES_DISABLE_LAZY_INSTALLS="1")
    (FOLDER / "home").mkdir(exist_ok=True)
    if sys.argv[2] == "build":
        build(int(sys.argv[3]))
    else:
        import logging
        logging.basicConfig(level=logging.INFO, filename=str(FOLDER / "gateway.log"))
        standin_model.Model = Model
        server = standin_model._Server(("127.0.0.1", int(sys.argv[3])), Model)
        import threading
        threading.Thread(target=server.serve_forever, daemon=True).start()
        here = Gateway()
        here.asked = Model.seen
        asyncio.run(main(here))
        sys.stdout.flush()
    os._exit(0)
