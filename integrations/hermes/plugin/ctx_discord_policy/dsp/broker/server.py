"""What the broker listens to: Hermes' proxy mode (``gateway.proxy_url``), on 127.0.0.1 only.

``POST /v1/chat/completions`` with the member profile's key: the last user message is the turn, the system message its
instructions, ``X-Hermes-Session-Id`` its conversation. Earlier messages in the request are not used: the conversation
is kept by the second Hermes. The answer comes as one event once it is there; until then a comment line goes out every
second, by which the gateway sees that the broker lives, and the broker that the gateway still waits: a request that
was given up stops its run.
"""

from __future__ import annotations

import asyncio
import hmac
import json
from typing import Any, Mapping, Optional

from aiohttp import web

from .second_hermes import Member
from .turns import Answer, Turn, Turns

BEAT = 1.0              # seconds between two signs of life; also how fast a given-up request is noticed


def _event(text: str, end: Optional[str]) -> bytes:
    choice = {"index": 0, "delta": {"content": text} if text else {}, "finish_reason": end}
    return f"data: {json.dumps({'object': 'chat.completion.chunk', 'choices': [choice]})}\n\n".encode()


def outgoing(member: str, answer: Answer) -> str:
    """The text that goes to the gateway. The one place for what may not leave (the answer filter of ``dsp.turn.answer``
    belongs here once this is switched on)."""
    return answer.text


class Server:
    def __init__(self, members: Mapping[str, Member], turns: Turns) -> None:
        self.members, self.turns = dict(members), turns
        # Without a size limit of its own: only the gateway gets this far, and an image is large.
        self.app = web.Application(client_max_size=0)
        self.app.router.add_post("/v1/chat/completions", self.chat)
        self.app.router.add_get("/health", self.health)
        self._runner: Optional[web.AppRunner] = None

    async def listen(self, port: int) -> int:
        """Returns the port. Raises ``OSError`` while another process has it."""
        # Not 0, which means "however long": a request in the middle of an answer does not hold up the end.
        self._runner = web.AppRunner(self.app, access_log=None, shutdown_timeout=0.1)
        await self._runner.setup()
        site = web.TCPSite(self._runner, "127.0.0.1", port)
        try:
            await site.start()
        except OSError:
            await self.close()
            raise
        return int(self._runner.addresses[0][1])

    async def close(self) -> None:
        if self._runner is not None:
            await self._runner.cleanup()
            self._runner = None

    async def health(self, request: web.Request) -> web.Response:
        return web.json_response({"status": "ok"})

    def _member(self, request: web.Request) -> Optional[str]:
        shown = request.headers.get("Authorization", "").removeprefix("Bearer ").encode()
        found = None
        for name, member in self.members.items():
            if hmac.compare_digest(shown, member.key.encode()):
                found = name
        return found

    async def chat(self, request: web.Request) -> web.StreamResponse:
        member = self._member(request)
        if member is None:
            return web.json_response({"error": {"message": "wrong key"}}, status=401)
        turn = _turn(member, request.headers.get("X-Hermes-Session-Id", ""), await _json(request))
        if turn is None:
            return web.json_response({"error": {"message": "no conversation or no message"}}, status=400)
        response = web.StreamResponse(headers={"Content-Type": "text/event-stream", "Cache-Control": "no-store"})
        await response.prepare(request)
        work = asyncio.ensure_future(self.turns.run(turn))
        try:
            while not work.done():
                await asyncio.wait({work}, timeout=BEAT)
                if not work.done():
                    await response.write(b": the second Hermes is at it\n\n")
            await response.write(_event(outgoing(member, work.result()), None))
            await response.write(_event("", "stop"))
            await response.write(b"data: [DONE]\n\n")
            await response.write_eof()
        except (ConnectionError, asyncio.CancelledError):
            work.cancel()
            raise
        return response


async def _json(request: web.Request) -> Any:
    try:
        return await request.json()
    except ValueError:
        return None


def _turn(member: str, session: str, body: Any) -> Optional[Turn]:
    messages = body.get("messages") if isinstance(body, dict) else None
    if not session or not isinstance(messages, list):
        return None
    said = [m for m in messages if isinstance(m, dict)]
    text = next((m.get("content") for m in reversed(said) if m.get("role") == "user"), None)
    rules = next((m.get("content") for m in said if m.get("role") == "system"), "")
    if not text:
        return None
    return Turn(member=member, session=session, text=text, instructions=str(rules or ""))
