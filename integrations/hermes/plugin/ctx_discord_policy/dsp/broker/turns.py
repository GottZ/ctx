"""One member's turn, from the message to an answer or a refusal, over Hermes' runs API (``/v1/runs``).

Every turn ends in one of the two, within ``member_start_seconds`` (waiting for a second Hermes) plus
``member_turn_seconds`` plus ``member_stop_seconds``. A turn at its time limit is asked to stop first; only where that
does nothing is the whole second Hermes ended, and the other turns in it end with a refusal too. That is the price of
one process per member profile instead of one per answer; which it is, is decided in :meth:`Turns.place` alone.

``/v1/runs`` and not ``/v1/chat/completions``: only there does a run have an id, by which it can be stopped, and by
which its conversation is let go after its process was killed (:mod:`dsp.broker.runs`).
"""

from __future__ import annotations

import asyncio
import logging
import time
import uuid
from dataclasses import dataclass, field
from typing import Any, Mapping, NamedTuple, Optional

from .second_hermes import Ended, Life, NoAnswer, SecondHermes, Work, key_mark

logger = logging.getLogger("ctx_discord_policy.broker")

REFUSALS = {
    "too_long": "This answer took too long. Please try again.",
    "not_ready": "I am not available right now. Please try again in a minute.",
    "ended": "This answer was interrupted. Please try again.",
    "failed": "I could not answer this. Please try again later.",
}
DONE = ("completed", "failed", "cancelled", "interrupted")
FULL = "all the places Hermes has for answers were taken"


@dataclass(frozen=True)
class Turn:
    member: str
    session: str
    text: str
    instructions: str = ""
    key: str = field(default_factory=lambda: uuid.uuid4().hex)

    def body(self, session: str) -> dict[str, Any]:
        body = {"input": self.text, "session_id": session}
        return {**body, "instructions": self.instructions} if self.instructions else body


@dataclass(frozen=True)
class Answer:
    """``refused`` is empty for the model's answer, else the key of :data:`REFUSALS`; ``why`` is for the log."""

    text: str
    refused: str = ""
    why: str = ""


def refusal(kind: str, why: str) -> Answer:
    return Answer(REFUSALS[kind], kind, why)


class Handed(NamedTuple):
    """What became of handing a message over: a run, or why there is none (empty: no answer in time), and whether
    Hermes certainly made none of it. Where that is open, the run stays written down and is looked for later."""

    run_id: str = ""
    why: str = ""
    no_run: bool = False


class Hung(Exception):
    """The second Hermes answers nothing and does nothing."""


class Turns:
    def __init__(self, helpers: Mapping[str, SecondHermes]) -> None:
        self.helpers = dict(helpers)
        self._active: set[str] = set()                  # keys of the turns running now
        self._stopping: set[str] = set()                # and of runs being stopped
        self._after: set[asyncio.Task] = set()

    def place(self, turn: Turn) -> SecondHermes:
        """Which second Hermes a turn runs in: the one of its member profile. The one place that says so."""
        return self.helpers[turn.member]

    async def run(self, turn: Turn) -> Answer:
        """Never raises but for a cancellation (whoever waited has gone): the run is then stopped as well."""
        second, began = self.place(turn), time.monotonic()
        second.at_work += 1
        self._active.add(turn.key)
        try:
            answer = await self._run(second, turn)
        except asyncio.CancelledError:
            logger.info("%s: %s: nobody waits for this answer any more", turn.member, turn.session)
            raise
        except Exception as exc:                        # health: allow BLE001 -- a turn always ends in an answer
            logger.exception("%s: %s: a turn failed", turn.member, turn.session)
            answer = refusal("failed", f"{type(exc).__name__}: {exc}")
        finally:
            self._active.discard(turn.key)
            second.at_work -= 1
            second.quiet_since = time.monotonic()
        logger.log(logging.WARNING if answer.refused else logging.INFO, "%s: %s: %s after %.1f s%s", turn.member,
                   turn.session, answer.refused or "answered", time.monotonic() - began,
                   f": {answer.why}" if answer.why else "")
        return answer

    async def _run(self, second: SecondHermes, turn: Turn) -> Answer:
        life = await second.ready()
        if life is None:
            return refusal("not_ready", f"{second.state}: {second.why}")
        life.asked += 1
        settings, until = second.settings, time.monotonic() + second.settings.member_turn_seconds
        run_id = ""
        try:
            try:
                await asyncio.wait_for(self.settle(second, life, turn.session), settings.member_turn_seconds)
            except asyncio.TimeoutError:
                return refusal("too_long", "a run an ended process left could not be settled in time")
            if life.ended.is_set():                     # what is written down from here on is the next one's
                raise Ended(life.why)
            body = turn.body(second.runs.name(turn.session))
            try:
                second.runs.handing_over(turn.key, turn.session, body, key_mark(second.member.key))
            except OSError as exc:
                return refusal("not_ready", f"it cannot be written down, so Hermes is not asked: {exc}")
            handed = await self._hand_over(life, turn.key, body, until)
            run_id = handed.run_id
            if handed.no_run:
                second.runs.settled(turn.key)
            if handed.why:
                return refusal("not_ready" if handed.why == FULL else "failed", handed.why)
            if run_id:
                second.runs.accepted(turn.key, run_id)
                status = await self._result(life, run_id, until)
                if status is not None:
                    return self._outcome(second, life, turn, run_id, status)
            work = Work(life.pid)
            stopped = await self._stop(life, run_id, settings.member_stop_seconds, work) if run_id else None
            if stopped is not None:
                second.runs.settled(turn.key)
                if stopped.get("status") == "completed":        # it was done in the meantime
                    return self._outcome(second, life, turn, run_id, stopped)
                return refusal("too_long", f"stopped after {settings.member_turn_seconds:g} s")
            self._keep(self._make_it_stop(second, life, turn.session, turn.key, run_id, work))
            return refusal("too_long", "it did not stop when asked")
        except Hung:
            self._hung(second, life)
            return refusal("too_long", life.why)
        except Ended as exc:
            return refusal("ended", str(exc))
        except asyncio.CancelledError:
            self._keep(self._make_it_stop(second, life, turn.session, turn.key, run_id, None))
            raise

    # ── the steps ─────────────────────────────────────────────────────────────────────────────────

    async def _hand_over(self, life: Life, key: str, body: Mapping[str, Any], until: float,
                         wait_for_a_place: bool = True) -> Handed:
        """Asked again with the same key until there is an answer: Hermes makes one run of one key, however often it is
        asked, and says which before it looks whether it has a place."""
        full = False                                    # its last answer; none at all may mean that it took the run
        while (left := until - time.monotonic()) > 0:
            try:
                status, said = await life.ask("POST", "/v1/runs", body, headers={"Idempotency-Key": key}, seconds=left)
            except NoAnswer:
                full = False
                self._still_there(life)
                await life.pause(0.2)
                continue
            if said.get("run_id") and status < 300:
                return Handed(run_id=str(said["run_id"]))
            full = status in (429, 503)
            if not full:
                return Handed(why=f"HTTP {status}: {_error(said)}", no_run=_refused(status))
            if not wait_for_a_place:
                break
            await life.pause(min(1.0, max(0.0, until - time.monotonic())))
        return Handed(why=FULL, no_run=True) if full else Handed()

    async def _result(self, life: Life, run_id: str, until: float) -> Optional[dict[str, Any]]:
        """The run's last state, or None at the time limit."""
        waited, began = 0.0, time.monotonic()
        while (left := until - time.monotonic()) > 0:
            try:
                status, said = await life.ask("GET", f"/v1/runs/{run_id}", seconds=left)
            except NoAnswer:
                self._still_there(life)
            else:
                if status < 300 and (said.get("status") in (*DONE, "unknown") or _asks_somebody(said)):
                    return said
                if _refused(status):                    # not a 5xx: that is trouble of the moment, asked again
                    return {"status": "failed", "error": f"HTTP {status}: {_error(said)}"}
            waited = time.monotonic() - began
            await life.pause(min(0.05 + waited / 20, 1.0, max(0.0, until - time.monotonic())))
        return None

    def _outcome(self, second: SecondHermes, life: Life, turn: Turn, run_id: str, status: dict[str, Any]) -> Answer:
        state = status.get("status")
        if state == "completed":
            second.runs.settled(turn.key)
            second.answered(life)
            return Answer(str(status.get("output") or ""))
        if _asks_somebody(status):
            self._keep(self._make_it_stop(second, life, turn.session, turn.key, run_id, None))
            return refusal("failed", "the run waits for a person")
        if state != "unknown":                          # an unknown one still holds its conversation: settled next time
            second.runs.settled(turn.key)
        second.answered(life)                           # Hermes itself works: it said what became of the run
        return refusal("failed" if state == "failed" else "ended", f"{state}: {_error(status)}")

    async def _stop(self, life: Life, run_id: str, seconds: float,
                    work: Optional[Work] = None) -> Optional[dict[str, Any]]:
        """Ask a run to stop: its last state, or None where it goes on."""
        until, asked = time.monotonic() + seconds, False
        while (left := until - time.monotonic()) > 0:
            try:
                if not asked:
                    status, _ = await life.ask("POST", f"/v1/runs/{run_id}/stop", {}, seconds=left / 2)
                    asked = status < 300 or status == 409           # 409: nothing of it is running any more
                status, said = await life.ask("GET", f"/v1/runs/{run_id}", seconds=left / 2)
                if said.get("status") in DONE:
                    return said
            except NoAnswer:
                pass
            if work is not None:
                work.look()
            await life.pause(min(0.1, left / 2))
        return None

    async def _make_it_stop(self, second: SecondHermes, life: Life, session: str, key: str, run_id: str,
                            asked: Optional[Work]) -> None:
        """After a run nobody waits for any more: stop it, however far it had come. Where it goes on although it was
        asked to stop, the second Hermes goes with it: at once where that answers and does nothing (a thread of it waits
        for something that does not come), else after ``member_silence_seconds`` more. That is time for a machine under
        load to get to it, and for the other answers in it to end. One that answers and computes, as Hermes does while it makes
        pictures smaller, holds up nobody else: for as long as it does, it has as long again as an answer may take, and by then every other
        that runs now has ended.

        ``asked``: how much the process has worked since it was asked; None: it is not asked yet."""
        settings, left = second.settings, second.runs.left(session).get(key)
        if left is None or key in self._stopping:       # it had not been handed over, or is settled, or seen to
            return
        second.at_work += 1
        self._stopping.add(key)
        try:
            if not run_id:                              # did Hermes take it? A question or two without an answer
                until = time.monotonic() + settings.member_silence_seconds      # do not say, and end nothing
                handed = await self._hand_over(life, key, left["body"], until, wait_for_a_place=False)
                if handed.no_run:
                    return second.runs.settled(key)
                if handed.why:                          # trouble of its own: the next turn of the conversation asks
                    return None
                if not handed.run_id:
                    return second.end(life, "it did not answer, long after the time limit of an answer", hard=True)
                run_id, asked = handed.run_id, None
                second.runs.accepted(key, run_id)
            if asked is None:
                asked = Work(life.pid)
                if await self._stop(life, run_id, settings.member_stop_seconds, asked) is not None:
                    return second.runs.settled(key)
            if asked.enough() or life.watch.since is not None:
                until = time.monotonic() + settings.member_silence_seconds + settings.member_turn_seconds
                while (left_ := until - time.monotonic()) > 0:
                    if await self._stop(life, run_id, min(settings.member_silence_seconds, left_), asked) is not None:
                        return second.runs.settled(key)
                    if life.watch.since is not None or not asked.computes():
                        break
                    asked = Work(life.pid)              # and does it still, the next time it is looked
            return second.end(life, "an answer went on after its time limit and did not stop when asked", hard=True)
        except Ended:
            return None                                 # its next life settles it
        except Hung:
            return self._hung(second, life)
        finally:
            self._stopping.discard(key)
            second.at_work -= 1

    def _hung(self, second: SecondHermes, life: Life) -> None:
        if life.watch.replaced:
            return second.end(life, "another process has its port", hard=True, from_outside=True)
        second.end(life, f"it neither answered nor worked for {second.settings.member_silence_seconds:g} s", hard=True)

    def _still_there(self, life: Life) -> None:
        if life.watch.hung():
            raise Hung

    # ── runs an earlier second Hermes left ────────────────────────────────────────────────────────

    async def settle(self, second: SecondHermes, life: Life, session: Optional[str] = None) -> None:
        """Say of each run a killed process left that it will not finish, so that its conversation goes on; stop one
        Hermes took up again by itself, as nobody waits for it. Of one conversation, or of all."""
        async with second.settling:                     # a turn and the start of its second Hermes may both want to
            for key, left in second.runs.left(session).items():
                if key in self._active or key in self._stopping:
                    continue
                try:
                    settled = await self._settle(second, life, key, left)
                except NoAnswer:
                    return                              # the next turn of that conversation tries again
                name = str(left.get("session"))
                if settled:
                    second.runs.settled(key)
                elif settled is None:
                    second.runs.begin_anew(name)
                    logger.warning("%s: %s: nobody can say any more that a run an ended process left will not finish; "
                                   "the conversation begins anew", second.member.name, name)
                else:
                    logger.info("%s: %s: a run an ended process left is not settled yet", second.member.name, name)

    async def _settle(self, second: SecondHermes, life: Life, key: str, left: Mapping[str, Any]) -> Optional[bool]:
        """Whether it is settled; None where it never can be."""
        run_id, ours = left.get("run_id"), left.get("by") == key_mark(second.member.key)
        if run_id is None and not ours:                 # another key makes another run of it
            return None
        if run_id is None:
            status, said = await life.ask("POST", "/v1/runs", left.get("body"), headers={"Idempotency-Key": key})
            run_id = said.get("run_id")
            if not run_id:
                return _refused(status)                 # then Hermes knows no such run and wants none
            second.runs.accepted(key, str(run_id))
        status, said = await life.ask("GET", f"/v1/runs/{run_id}")
        if status == 404:                               # Hermes shows a run to the key that started it, to no other
            return True if ours else None
        if said.get("status") == "unknown":
            which = {name: said.get(name) for name in ("admission_id", "execution_generation")}
            refused, _ = await life.ask("POST", f"/v1/runs/{run_id}/resolve-unknown", which)
            if refused < 300:
                return True
            _, said = await life.ask("GET", f"/v1/runs/{run_id}")           # or its answer to that was lost once
            if _refused(refused) and said.get("status") == "unknown" and which.items() <= said.items():
                return None                             # it says no to exactly this, and would again
        if said.get("status") in DONE:
            return True
        if status < 300 and said.get("status") not in (None, "unknown"):    # this Hermes took it up, for nobody
            self._keep(self._make_it_stop(second, life, str(left.get("session")), key, str(run_id), None))
        return False

    def _keep(self, work: Any) -> None:
        task = asyncio.ensure_future(work)
        self._after.add(task)
        task.add_done_callback(self._after.discard)


def _refused(status: int) -> bool:
    """Hermes says no to this, and would say it again. All its places taken (429) or trouble of its own (5xx) is not."""
    return 400 <= status < 500 and status != 429


def _asks_somebody(said: Mapping[str, Any]) -> bool:
    """Whether the run waits for an approval or an answer to a question of its own: nobody can give one here."""
    return said.get("status") == "waiting_for_approval" or bool(said.get("pending_controls"))


def _error(said: Mapping[str, Any]) -> str:
    error = said.get("error")
    if isinstance(error, Mapping):
        error = error.get("code") or error.get("message")
    return str(error or said.get("turn_exit_reason") or "no reason given")[:300]
