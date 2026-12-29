"""From Hermes' proxy mode to the broker and back: what ``gateway.proxy_url`` of every front leads to.

It runs in the bot profile's copy of the plugin, on a thread and an event loop of its own, and holds the broker. Hermes
hands it the text of a turn of a front; it answers with the text Hermes sends to Discord. In between:

1. whose turn is it: the profile by its key, the messages by their marks (:mod:`.mark`). No mark, or one seen before: no
   answer;
2. may it run now: the same questions ``pre_llm_call`` asks a member's turn in the gateway, as that hook never runs where
   Hermes hands a turn on (the member profile passes its check, the front is what the plugin wrote, the server is let in, no
   reference to host content);
3. does the broker serve the profile as it is configured now: started, or started anew, when it does not;
4. the turn: the server's guidance as instructions, what the sender's message refers to only where the whole turn is that
   one person's; Hermes' own description of the chat is not passed on, as it names people by the session. The pictures
   attached to its messages go with it (:mod:`.attachments`), and for as long as it runs the channel's history lies there for
   the tool that reads it, as the message's sender may see it (:mod:`.history`);
5. the answer goes through the filter every member's answer goes through.

Whatever fails here ends in the sentence members get when their profile is not available. Nothing falls back to a turn in
the gateway: the front has nothing to run one with.
"""

from __future__ import annotations

import asyncio
import collections
import functools
import hashlib
import hmac
import itertools
import json
import logging
import os
import threading
import time
from pathlib import Path
from typing import Any, Mapping, NamedTuple, Optional

from .. import config, hermes_api, manage
from ..managed import withdraw
from ..turn import answer as answer_filter
from . import attachments, front, history, leftovers, mark, needs, profiles

logger = logging.getLogger("ctx_discord_policy")

AGAIN = 5.0                         # seconds between two tries to open the port somebody else has
BEAT = b": the second Hermes is at it\n\n"
SEEN = 100_000                      # marks remembered; what fell out was answered as many messages ago
WITHHELD = "(The answer could not be checked and was withheld.)"


class GivenUp(Exception):
    """Hermes no longer waits for the answer."""


class Looked(NamedTuple):
    """What :meth:`Relay._look` found out about a turn."""
    refused: Optional[str] = None           # why it gets no answer
    instructions: str = ""
    asker: str = ""                         # empty where the turn is several people's
    history: Optional[dict[str, Any]] = None        # what the channel-history tool answers from
    until: float = 0.0                      # and for how long


def _member_key(key: str) -> str:
    """The profile's key at the broker: made from the one in the front, which never leaves the gateway."""
    return hmac.new(key.encode(), b"ctx_discord_policy broker", hashlib.sha256).hexdigest()


def proof(key: str, asked: str) -> str:
    """What only this relay can say to ``asked``: the front asks before it lets a message through to the port."""
    return hmac.new(key.encode(), b"ctx_discord_policy relay " + asked.encode(), hashlib.sha256).hexdigest()


def broker_settings(root: Any) -> dict[str, Any]:
    """What the operator set for the second Hermes, as the broker reads it."""
    from ..broker.settings import Settings

    said = hermes_api.plugin_settings(root) or {}
    return {name: said[name] for name in Settings.__dataclass_fields__ if name in said}


class Line:
    """The turns with pictures of one profile, in the order they came: as many at a time as together carry no more than one
    request may (or one alone). The broker writes every open request down at each step and Hermes keeps several copies of it,
    so many large ones at once would hold everybody's answers up. Of the relay's loop only."""

    def __init__(self) -> None:
        self.carried = 0
        self.waiting: collections.deque[tuple[int, asyncio.Future]] = collections.deque()

    def _on(self) -> None:
        while self.waiting and (not self.carried or self.carried + self.waiting[0][0] <= attachments.REQUEST_BYTES):
            size, go = self.waiting.popleft()
            self.carried += size
            go.set_result(None)

    async def enter(self, size: int, beat: Any) -> None:
        """Returns when it is this one's turn. ``beat``: called every second until then; what it raises ends the waiting."""
        from ..broker.server import BEAT as SECONDS

        place = size, asyncio.get_running_loop().create_future()
        self.waiting.append(place)
        self._on()
        try:
            while not place[1].done():
                await asyncio.wait({place[1]}, timeout=SECONDS)
                if not place[1].done():
                    await beat()
        except BaseException:
            if place[1].done():
                self.leave(size)
            else:
                self.waiting.remove(place)
                self._on()
            raise

    def leave(self, size: int) -> None:
        self.carried -= size
        self._on()


class Hold:
    """The broker: started, kept, started anew when what it serves changed. Called from the relay's worker threads."""

    def __init__(self, root: Path) -> None:
        self.root = root
        self.broker: Any = None
        self._serves: Any = None
        self._made: dict[str, dict[str, Any]] = {}      # what each profile's second Hermes is made of, as last seen
        self._over = False
        self._lock = threading.Lock()
        self.why: dict[str, str] = {}                   # member profile -> why the broker does not serve it

    def keep(self, asked: Optional[str] = None) -> dict[str, str]:
        """The broker runs and serves every profile that is switched on and can be served; the keys of these, by profile.
        ``asked``: the one a message is for, which is looked at anew (it costs the signatures of its files while nothing
        changed, and its whole check where something did); the others count as they were last seen, so none waits for
        another's check. Raises where no broker can be started."""
        from ..broker.launch import Broker, hermes_code
        from ..broker.second_hermes import Member

        keys = profiles.load(self.root).keys
        names = [name for name in profiles.chosen(self.root) if name in keys]
        code = hermes_code(self.root)
        stops = needs.stops(self.root, code)
        look = [name for name in names if name == asked or asked is None
                or name not in self._made and name not in self.why]
        made = dict(zip(look, manage.second_homes(look, self.root)))
        with self._lock:
            if self._over:
                return {}
            why = {name: "; ".join(stops) or home["why"] for name, home in made.items() if stops or "why" in home}
            why.update({name: said for name, said in self.why.items() if name in names and name not in made})
            # A profile that fails its check gets no answers (it is not in what this returns), and what was made of it before
            # stays with the broker: to take it out would end the answers other profiles are working on.
            self._made = {name: made[name] if name in made and "why" not in made[name] else self._made[name]
                          for name in names if name in made and "why" not in made[name] or name in self._made}
            members = []
            for name, home in ({} if stops else self._made).items():
                members.append(Member(name=name, folder=profiles.member_folder(self.root, name),
                                      key=_member_key(keys[name]), env=home["env"],
                                      files={**home["files"], **history.plugin_files()}, code=code,
                                      keep_out=(str(self.root),)))
            for name in sorted(why):
                if self.why.get(name) != why[name]:
                    logger.warning("ctx_discord_policy: no second Hermes for member profile %r: %s", name, why[name])
            self.why = why
            settings = broker_settings(self.root)
            # A second Hermes has nothing to look for at the port this very relay listens on.
            serves = {"settings": settings, "members": members, "shut": (profiles.load(self.root).port,)}
            if self.broker is not None and serves != self._serves:
                self.broker.change(**serves)
                self.broker.stop()
            if not members:
                self._serves = serves
                return {}
            if self.broker is None:
                self.broker = Broker(port=0, folder=profiles.broker_folder(self.root), **serves)
            self._serves = serves
            self.broker.start()                         # harmless while it runs
            return {m.name: m.key for m in members if m.name not in why} if self.broker.running() else {}

    def running(self) -> bool:
        return self.broker is not None and self.broker.running()

    def close(self) -> None:
        with self._lock:
            self._over = True
            if self.broker is not None:
                self.broker.close()
                self.broker = None


class Relay:
    """One per gateway process and Hermes root (:func:`start`)."""

    def __init__(self, root: Path) -> None:
        self.root, self.hold = Path(root), Hold(Path(root))
        self.port = 0
        self._seen: collections.OrderedDict[str, None] = collections.OrderedDict()
        self._told: dict[str, Any] = {}
        self._full: set[str] = set()                    # profiles whose pictures are left out, and the operators know it
        self._lines: dict[str, Line] = {}
        self._at_work: collections.Counter[str] = collections.Counter()         # turns with the second Hermes, by profile
        self._clearing: dict[str, asyncio.Lock] = {}    # no turn begins while what turns leave is taken away
        self._unanswered: dict[str, str] = {}           # conversations whose last turn ended at its limit or with that Hermes: whose
        # Of a conversation since its last answer, as Hermes puts what had none to the next message: who wrote that, and whose
        # turns had come to nothing, but for those somebody stopped.
        self._joined: dict[str, set[str]] = {}
        self._failed: dict[str, list[str]] = {}
        self._turns = itertools.count(1)
        self._loop: Optional[asyncio.AbstractEventLoop] = None
        self._over: Optional[asyncio.Event] = None
        self._up = threading.Event()
        self._ended = threading.Event()
        self.failed = ""                                # why it could not listen, the last time it tried
        self.thread = threading.Thread(target=self._run, name="ctx-discord-policy-relay", daemon=True)

    # ── its thread ───────────────────────────────────────────────────────────────────────────────────

    def _run(self) -> None:
        try:
            while not self._ended.is_set():
                try:
                    asyncio.run(self._serve())
                except Exception as exc:  # health: allow BLE001 -- a thread of its own: said here or nowhere
                    if repr(exc) != self.failed:
                        logger.warning("ctx_discord_policy: the relay for members' turns cannot listen on its port; members "
                                       "of the profiles in %s get no answer until it can, which is tried again every %.0f s",
                                       profiles.SETTING, AGAIN, exc_info=True)
                    self.failed = repr(exc)
                    self._ended.wait(AGAIN)
        finally:
            self.port = 0
            self.hold.close()

    async def _serve(self) -> None:
        from aiohttp import web

        from ..broker.launch import _listen             # for this process alone, on Windows too

        self._loop, self._over = asyncio.get_running_loop(), asyncio.Event()
        self._clearing, self._at_work = {}, collections.Counter()               # of a loop before this one nothing goes on
        record = profiles.load(self.root)
        app = web.Application(client_max_size=0)        # only the gateway gets this far
        app.router.add_post("/v1/chat/completions", self._chat)
        app.router.add_get("/ready", self._ready)
        runner = web.AppRunner(app, access_log=None, shutdown_timeout=0.1)
        await runner.setup()
        try:
            await web.SockSite(runner, _listen(record.port)).start()
            self.port, self.failed = record.port, ""
            self._up.set()
            if self._ended.is_set():                    # told to end while it began
                return
            await self._clear()                         # before it is weighed: that may be what holds it
            await asyncio.to_thread(self._warm)
            while not self._over.is_set():
                try:
                    await asyncio.wait_for(self._over.wait(), withdraw.INTERVAL)
                except asyncio.TimeoutError:
                    await asyncio.to_thread(front.mend, self.root)
                    await self._clear()
                    await asyncio.to_thread(self._tell_held)
        finally:
            await runner.cleanup()

    def _warm(self) -> None:
        """So that the first message does not wait for a start."""
        try:
            self.hold.keep()
        except Exception:  # health: allow BLE001 -- asked again with the first message
            logger.exception("ctx_discord_policy: the second Hermes for members could not be started; the next message tries "
                             "again")

    async def _clear(self) -> None:
        """What a turn left that nobody waited for any more, or a gateway that was killed."""
        for name in profiles.chosen(self.root):
            await self._tidy(name)

    async def _tidy(self, name: str, begins: int = 0) -> None:
        """What turns left in the folder of the second Hermes of ``name`` is taken away: before a turn begins (``begins``: 1),
        after one, and now and then. One that Hermes gave up counts no more, and may go on for a moment."""
        async with self._clearing.setdefault(name, asyncio.Lock()):
            await asyncio.to_thread(leftovers.clear, profiles.member_folder(self.root, name) / "run", not self._at_work[name])
            self._at_work[name] += begins

    def _tell_held(self) -> None:
        """A profile nothing is started for until the operator has made room: said once for each time it comes to that."""
        try:
            members = self.hold.broker.status().get("members") or {} if self.hold.broker is not None else {}
            for name, state in members.items():
                since = state.get("since") if state.get("state") == "held" else None
                if since and self._told.get(name) != since:
                    withdraw.tell_operators(self.root, needs.held_notice(name, state),
                                            f"profile {name}, which is held")
                self._told[name] = since
        except Exception:
            logger.warning("ctx_discord_policy: the state of the second Hermes cannot be read", exc_info=True)

    def up(self, seconds: float) -> bool:
        return self._up.wait(seconds) and self.port != 0

    def stop(self) -> None:
        self._ended.set()
        if self._loop is not None and self._over is not None:
            try:
                self._loop.call_soon_threadsafe(self._over.set)
            except RuntimeError:                        # over already
                pass

    # ── what it is asked ─────────────────────────────────────────────────────────────────────────────

    def _whose(self, request: Any) -> tuple[Optional[str], str]:
        """The member profile whose key the request shows, and the key."""
        shown = request.headers.get("Authorization", "").removeprefix("Bearer ").encode()
        found: tuple[Optional[str], str] = (None, "")
        for name, key in profiles.load(self.root).keys.items():
            if hmac.compare_digest(shown, key.encode()):
                found = name, key
        return found

    async def _ready(self, request: Any) -> Any:
        from aiohttp import web

        name = request.query.get("profile", "")
        key = (await asyncio.to_thread(profiles.load, self.root)).keys.get(name, "")
        serving = await asyncio.to_thread(self._serving, name) if key else False
        return web.json_response({"ready": serving, "proof": proof(key, request.query.get("ask", ""))} if key else {})

    def _serving(self, name: str) -> bool:
        try:
            return name in self.hold.keep(name)
        except Exception:
            logger.warning("ctx_discord_policy: no broker for members' turns now", exc_info=True)
            return False

    async def _chat(self, request: Any) -> Any:
        from aiohttp import web

        from ..policy.hooks import TURN_REFUSED

        name, key = await asyncio.to_thread(self._whose, request)
        if name is None:
            logger.warning("ctx_discord_policy: a turn reached the relay with a key that is no member profile's")
        response = web.StreamResponse(headers={"Content-Type": "text/event-stream", "Cache-Control": "no-store"})
        try:
            # Only the gateway's text is read, however long it is; what comes with a wrong key is not.
            text = None if name is None else await asyncio.to_thread(_said, await request.read())
            await response.prepare(request)
            try:
                text = TURN_REFUSED if text is None else await self._turn(
                    name, key, request.headers.get("X-Hermes-Session-Id", ""), text, response)
            except GivenUp:
                raise
            except Exception:
                logger.exception("ctx_discord_policy: a member's turn in the second Hermes failed")
                text = TURN_REFUSED
            for event in ({"delta": {"content": text}, "finish_reason": None}, {"delta": {}, "finish_reason": "stop"}):
                said = {"object": "chat.completion.chunk", "choices": [{"index": 0, **event}]}
                await response.write(f"data: {json.dumps(said)}\n\n".encode())
            await response.write(b"data: [DONE]\n\n")
            await response.write_eof()
        except (GivenUp, ConnectionError):
            logger.info("ctx_discord_policy: Hermes gave a member's turn up; the second Hermes was told to stop")
        return response

    async def _turn(self, name: str, key: str, session: str, sent: str, response: Any) -> str:
        from ..policy.hooks import TURN_REFUSED

        number = next(self._turns)
        text, marks = await asyncio.to_thread(mark.take, sent, key)
        if not session or not marks or not self._first_time(marks):
            logger.warning("ctx_discord_policy: a turn of profile %r reached the relay without having passed its front's "
                           "check; it gets no answer", profiles.front_name(name))
            return TURN_REFUSED
        files = [file for m in marks for file in m.files]
        size = attachments.carried(files)
        if not size:
            return await self._tidy_turn(name, session, text, marks, files, number, response)
        line = self._lines.setdefault(name, Line())
        await line.enter(size, functools.partial(_beat, response))
        try:
            return await self._tidy_turn(name, session, text, marks, files, number, response)
        finally:
            line.leave(size)

    async def _tidy_turn(self, name: str, *turn: Any) -> str:
        await self._tidy(name, 1)
        try:
            return await self._run_turn(name, *turn)
        finally:
            self._at_work[name] -= 1
            await self._tidy(name)

    async def _run_turn(self, name: str, session: str, text: str, marks: list[mark.Mark], files: list[attachments.File],
                        number: int, response: Any) -> str:
        from ..broker.settings import read as read_settings
        from ..broker.turns import REFUSALS
        from ..policy.hooks import TURN_REFUSED

        run = profiles.member_folder(self.root, name) / "run"
        space = await asyncio.to_thread(attachments.space, run)
        attached = await asyncio.to_thread(self._attached, name, run, files, space) if files else []
        looked = await asyncio.to_thread(self._look, name, attachments.longest(text, attached), marks)
        if looked.refused is not None:
            logger.info("ctx_discord_policy: a member's turn for the second Hermes of %r was ended", name)
            return looked.refused
        member = (await asyncio.to_thread(self.hold.keep, name)).get(name)
        if member is None:
            return TURN_REFUSED
        # Who wrote what the model is asked now, each under a name that is of use to nobody.
        before = self._joined.get(session, set())
        authors = before | {hmac.new(member.encode(), b"who wrote " + m.user.encode(), hashlib.sha256).hexdigest()[:16]
                            for m in marks}
        by = " ".join(sorted(authors))
        # A conversation the broker has to begin anew gets a longer name.
        beside = {"session_id": f"{session}~{'0' * 8}", "instructions": looked.instructions}
        said = await asyncio.to_thread(attachments.content, text, attached, beside)
        snapshot = history.Snapshot(run, session, looked.history, looked.until, number, {
            "room": None if space is None else space.spare, "by": by, "along": list(self._failed.get(session, ())),
            "unanswered": self._unanswered.get(session, ""), "pictures": attachments.pictures_in(said),
            "seconds": read_settings(broker_settings(self.root))[0].member_turn_seconds})
        try:
            await asyncio.to_thread(snapshot.begin)
            await asyncio.to_thread(snapshot.write)
            self._joined[session] = authors
            self._unanswered[session] = by              # whether a word came until then is known there (.pictures)
            answer = await self._ask(self.hold.broker.port, member, session, looked.instructions, said, response,
                                     snapshot.write)
            if answer not in (REFUSALS["too_long"], REFUSALS["ended"]):
                self._unanswered.pop(session, None)
            if answer not in REFUSALS.values():
                self._joined.pop(session, None)
                self._failed.pop(session, None)
            elif answer == REFUSALS["not_ready"]:       # then Hermes has not got it, and puts nothing to the next (turns.py)
                self._joined[session] = before
            else:
                self._failed.setdefault(session, []).append(by)
        except (GivenUp, asyncio.CancelledError):       # by whoever asked: that says nothing about the model
            self._unanswered.pop(session, None)
            raise
        finally:
            await asyncio.to_thread(snapshot.end)
        for folder in {f"{run}{os.sep}", f"{os.path.realpath(run)}{os.sep}"}:       # Hermes tells the model where it keeps
            answer = answer.replace(folder, "")                                     # a picture, and that is nobody's business
        try:
            return await asyncio.to_thread(answer_filter.member_answer, answer, looked.asker) or WITHHELD
        except Exception:
            logger.exception("ctx_discord_policy: a member's answer could not be filtered; it is withheld")
            return WITHHELD

    def _attached(self, name: str, run: Path, files: list[attachments.File],
                  space: Optional[attachments.Space]) -> list[attachments.Taken]:
        room = space.room if space is not None and any(file.picture for file in files) else None
        attached = attachments.taken(files, front.homes_of_pictures(name, self.root), room)
        if not any(one.why == attachments.NO_ROOM for one in attached):
            if room:
                self._full.discard(name)
        elif name not in self._full:
            self._full.add(name)
            logger.warning("ctx_discord_policy: %s is more than half full; members' pictures are left out", run)
            withdraw.tell_operators(self.root, needs.full_notice(name, run), f"profile {name}, whose pictures are left out")
        return attached

    def _first_time(self, marks: list[mark.Mark]) -> bool:
        """A mark is good for one turn: a text with a mark in it that somebody got hold of says nothing about who sends it."""
        new = [m.once for m in marks]
        if len(set(new)) != len(new) or any(once in self._seen for once in new):
            return False
        self._seen.update(dict.fromkeys(new))
        while len(self._seen) > SEEN:
            self._seen.popitem(last=False)
        return True

    def _look(self, name: str, text: str, marks: list[mark.Mark]) -> Looked:
        """Whether the turn may run now, and what goes with it. Hermes joins what it was sent while a turn ran: what the
        message of one person replied to is not the others', nor is what that person may read."""
        from .. import tools
        from ..instance import Instance
        from ..policy import hooks
        from ..turn import context, facts

        instance = Instance(hermes_api.PLUGIN, profiles.front_name(name), front.home(name, self.root), self.root)
        last = marks[-1]
        if len({(m.guild, m.channel) for m in marks}) != 1:
            logger.warning("ctx_discord_policy: a turn of messages from several channels gets no answer")
            return Looked(hooks.TURN_REFUSED)
        refused = hooks.member_turn_refusal(instance, text, guild_id=last.guild or None, wait=None)
        if refused is not None:
            return Looked(refused)
        asker = last.user if len({m.user for m in marks}) == 1 else ""
        messages = {m.message or m.once for m in marks}             # one that passed the front twice is still one
        guild = manage.configured_guilds(self.root).get(last.guild) if last.guild else None
        if guild is None:
            return Looked(asker=asker)
        about = facts.read(self.root, last.message, wait=2.0) if asker and last.message else None
        text = context.build(guild, lane="public", facts=about if len(messages) == 1 else None, channel_id=last.channel,
                             root=self.root, history_tool=tools.HISTORY_TOOL)
        written = (about or {}).get("written_at") or time.time()
        return Looked(None, text, asker, _history(about, last), written + facts.TTL_SECONDS)

    async def _ask(self, port: int, key: str, session: str, instructions: str, said: Any, response: Any,
                   meanwhile: Any) -> str:
        """The broker's answer. Its signs of life are passed on: a request Hermes has given up breaks off here, and with it
        the turn. ``meanwhile`` is done at each of them, in a thread: with the first message of all there is a second Hermes'
        folder only once it is being started. ``said`` is what Hermes' ``/v1/runs`` takes as ``input``; the broker hands it on
        as it is."""
        from aiohttp import ClientSession, ClientTimeout

        from ..broker.settings import read as read_settings

        body = {"messages": ([{"role": "system", "content": instructions}] if instructions else [])
                + [{"role": "user", "content": said}]}
        # The answer is one line; written as JSON a byte of it takes six at most.
        longest = 6 * read_settings(broker_settings(self.root))[0].member_answer_bytes + (1 << 16)
        parts: list[str] = []
        done = False
        async with ClientSession(timeout=ClientTimeout(total=None, sock_connect=10)) as http:
            async with http.post(f"http://127.0.0.1:{port}/v1/chat/completions", json=body, headers={
                    "Authorization": f"Bearer {key}", "X-Hermes-Session-Id": session}, read_bufsize=longest) as heard:
                if heard.status != 200:
                    raise RuntimeError(f"the broker said {heard.status}")
                async for line in heard.content:
                    if line.startswith(b":"):
                        await _beat(response)
                        await asyncio.to_thread(meanwhile)
                    elif line.startswith(b"data: [DONE]"):
                        done = True
                        break
                    elif line.startswith(b"data: "):
                        parts.append(_delta(line[6:]))
        if not done or not "".join(parts).strip():
            raise RuntimeError("the broker ended in the middle of an answer" if not done else "an empty answer")
        return "".join(parts)


async def _beat(response: Any) -> None:
    try:
        await response.write(BEAT)
    except ConnectionError as exc:
        raise GivenUp from exc


def _history(about: Optional[Mapping[str, Any]], of: mark.Mark) -> dict[str, Any]:
    """What the channel-history tool answers from: what the bot's listener wrote down of exactly this message, if it was in
    this server and channel (or in a thread of it) and this person's."""
    from .. import tools

    if about is None:
        return {"refusal": tools.history_tool.refusal("unavailable", "The channel history is not available for this message: "
                                                      "it was not prepared, or several people wrote it.")}
    place = {str(about.get(name) or "") for name in ("channel_id", "parent_channel_id")}
    if of.channel not in place or str(about.get("guild_id") or "") != of.guild or str(about.get("author_id") or "") != of.user:
        logger.warning("ctx_discord_policy: what was written down of message %s is of another channel or person; no channel "
                       "history for it", of.message)
        return {"refusal": tools.history_tool.refusal("unavailable", "The channel history is not available: this turn's channel "
                                                      "is not the channel of its message.")}
    return tools.prepared(about)


def _delta(data: bytes) -> str:
    try:
        return str(json.loads(data)["choices"][0]["delta"].get("content") or "")
    except (ValueError, KeyError, IndexError, TypeError, AttributeError):
        return ""


def _said(sent: bytes) -> str:
    """The last message of the user in what Hermes sends: the turn's. What it sends before that is the front's own
    history, and the second Hermes keeps its own."""
    try:
        body = json.loads(sent)
    except ValueError:
        return ""
    messages: Any = body.get("messages") if isinstance(body, Mapping) else None
    for message in reversed(messages if isinstance(messages, list) else []):
        if isinstance(message, dict) and message.get("role") == "user":
            return message["content"] if isinstance(message.get("content"), str) else ""
    return ""


# ── one per process and root ─────────────────────────────────────────────────────────────────────────

_RELAYS: dict[str, Relay] = {}
_GUARD = threading.Lock()


def start(root: Path) -> Optional[Relay]:
    """The relay of ``root``, started when some profile is switched on and an apply has set its front up; else None, and no
    thread, no port, no process. A second call keeps the running one. Called when the bot connects, on the gateway's loop and
    before that takes a message: the fronts are what they should be and have the plugin loaded when this returns."""
    with _GUARD:
        relay = _RELAYS.get(str(root))
        if relay is not None and relay.thread.is_alive():
            front.mend(root)
            front.load(root)
            return relay
        names = profiles.chosen(root)
        if not names:
            return None
        record = profiles.load(root)
        if not record.port or not set(names) & set(record.keys):
            logger.warning("ctx_discord_policy: %s names %s, and no operator has applied it yet", profiles.SETTING,
                           ", ".join(names))
            return None
        front.mend(root)
        front.load(root)
        relay = _RELAYS[str(root)] = Relay(Path(root))
        relay.thread.start()
        return relay


def stop(root: Path) -> None:
    with _GUARD:
        relay = _RELAYS.pop(str(root), None)
    if relay is not None:
        relay.stop()


async def ready(profile: str, root: Any) -> bool:
    """Asked by the front before it lets a message through to the port: whether the relay of this gateway answers there and
    the profile is served. Whoever else has the port cannot say so."""
    import secrets

    from aiohttp import ClientSession, ClientTimeout

    record = await asyncio.to_thread(profiles.load, root)
    key = record.keys.get(profile, "")
    if not key or not record.port:
        return False
    asked = secrets.token_hex(16)
    # A look at a profile that changed waits for the check of it, which has its own limit.
    seconds = await asyncio.to_thread(config.setting, root, "member_check_seconds")
    limit = ClientTimeout(total=2 * float(seconds), sock_connect=2)
    try:
        async with ClientSession(timeout=limit) as http:
            async with http.get(f"{profiles.url(record)}/ready", params={"profile": profile, "ask": asked}) as said:
                told = await said.json()
    except Exception as exc:  # noqa: BLE001 -- nobody there, or somebody else
        logger.warning("ctx_discord_policy: the relay for members' turns does not answer (%s)", type(exc).__name__)
        return False
    return isinstance(told, dict) and told.get("ready") is True and \
        hmac.compare_digest(str(told.get("proof")), proof(key, asked))
