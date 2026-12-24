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
from typing import Any, Mapping, Optional

from .second_hermes import Ended, Life, NoAnswer, SecondHermes, Work, key_mark

logger = logging.getLogger("ctx_discord_policy.broker")

REFUSALS = {
    "too_long": "This answer took too long and was stopped. Please try again.",
    "not_ready": "I am not available right now. Please try again in a minute.",
    "ended": "This answer was interrupted. Please try again.",
    "failed": "I could not answer this. Please try again later.",
}
DONE = ("completed", "failed", "cancelled", "interrupted")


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


class Hung(Exception):
    """The second Hermes answers nothing and does nothing."""


class Turns:
    def __init__(self, seconds: Mapping[str, SecondHermes]) -> None:
        self.seconds = dict(seconds)
        self._active: set[str] = set()                  # keys of the turns running now
        self._after: set[asyncio.Task] = set()

    def place(self, turn: Turn) -> SecondHermes:
        """Which second Hermes a turn runs in: the one of its member profile. The one place that says so."""
        return self.seconds[turn.member]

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
        run_id: Optional[str] = None
        try:
            try:
                await asyncio.wait_for(self.settle(second, life, turn.session), settings.member_turn_seconds)
            except asyncio.TimeoutError:
                return refusal("too_long", "a run an ended process left could not be settled in time")
            body = turn.body(second.runs.name(turn.session))
            second.runs.handing_over(turn.key, turn.session, body, key_mark(second.member.key))
            run_id, refused = await self._hand_over(life, turn.key, body, until)
            if refused:                                 # Hermes took no run
                second.runs.settled(turn.key)
                return refusal("failed", refused)
            if run_id is not None:
                second.runs.accepted(turn.key, run_id)
                status = await self._result(life, run_id, until)
                if status is not None:
                    return self._outcome(second, life, turn, run_id, status)
            elif life.watch.since is None:              # it answers, and had no place for this one
                second.runs.settled(turn.key)
                return refusal("not_ready", "all the places Hermes has for answers were taken")
            work = Work(life.pid)
            stopped = await self._stop(life, run_id, settings.member_stop_seconds, work)
            if stopped is not None:
                second.runs.settled(turn.key)
                if stopped.get("status") == "completed":        # it was done in the meantime
                    return self._outcome(second, life, turn, run_id, stopped)
                return refusal("too_long", f"stopped after {settings.member_turn_seconds:g} s")
            self._keep(self._make_it_stop(second, life, turn, run_id, work))
            return refusal("too_long", "it did not stop when asked")
        except Hung:
            self._hung(second, life)
            return refusal("too_long", life.why)
        except Ended as exc:
            return refusal("ended", str(exc))
        except asyncio.CancelledError:
            self._keep(self._make_it_stop(second, life, turn, run_id, None))
            raise

    # ── the steps ─────────────────────────────────────────────────────────────────────────────────

    async def _hand_over(self, life: Life, key: str, body: Mapping[str, Any],
                         until: float, wait_for_a_place: bool = True) -> tuple[Optional[str], str]:
        """``(run id, "")``, ``(None, why)`` where Hermes refused, ``(None, "")`` at the time limit. Asked again with
        the same key until there is an answer: Hermes makes one run of one key, however often it is asked."""
        while (left := until - time.monotonic()) > 0:
            try:
                status, said = await life.ask("POST", "/v1/runs", body, headers={"Idempotency-Key": key}, seconds=left)
            except NoAnswer:
                self._still_there(life)
                await life.pause(0.2)
                continue
            if said.get("run_id") and status < 300:
                return str(said["run_id"]), ""
            if status not in (429, 503) or not wait_for_a_place:        # its places are taken, or it starts or ends
                return None, f"HTTP {status}: {_error(said)}"
            await life.pause(min(1.0, max(0.0, until - time.monotonic())))
        return None, ""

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
                if status >= 400 and status not in (429, 503):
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
            self._keep(self._make_it_stop(second, life, turn, run_id, None))
            return refusal("failed", "the run waits for a person")
        if state != "unknown":                          # an unknown one still holds its conversation: settled next time
            second.runs.settled(turn.key)
        second.answered(life)                           # Hermes itself works: it said what became of the run
        return refusal("failed" if state == "failed" else "ended", f"{state}: {_error(status)}")

    async def _stop(self, life: Life, run_id: Optional[str], seconds: float,
                    work: Optional[Work] = None) -> Optional[dict[str, Any]]:
        """Ask a run to stop: its last state, or None where it goes on (or nothing is known of it)."""
        if run_id is None:
            return None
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

    async def _make_it_stop(self, second: SecondHermes, life: Life, turn: Turn, run_id: Optional[str],
                            asked: Optional[Work]) -> None:
        """After a turn nobody waits for any more: stop what became of it, however far it had come. Where it goes on
        although it was asked to stop, the second Hermes goes with it: at once where that answers and does nothing
        (a thread of it waits for something that does not come), else after ``member_silence_seconds`` more. That is
        time for a machine under load to get to it, and for the other answers in it to end.

        ``asked``: how much the process has worked since it was asked; None: it is not asked yet."""
        settings, key = second.settings, turn.key
        left = second.runs.left(turn.session).get(key)
        if left is None:                                # it had not been handed over, or is settled
            return
        second.at_work += 1
        self._active.add(key)
        try:
            if run_id is None:                          # did Hermes take it? A question or two without an answer
                until = time.monotonic() + settings.member_silence_seconds      # do not say, and end nothing
                run_id, refused = await self._hand_over(life, key, left["body"], until, wait_for_a_place=False)
                if refused:
                    return second.runs.settled(key)
                if run_id is None:
                    return second.end(life, "it did not answer, long after the time limit of an answer", hard=True)
                second.runs.accepted(key, run_id)
            if asked is None:
                asked = Work(life.pid)
                if await self._stop(life, run_id, settings.member_stop_seconds, asked) is not None:
                    return second.runs.settled(key)
            if asked.enough() or life.watch.since is not None:
                if await self._stop(life, run_id, settings.member_silence_seconds) is not None:
                    return second.runs.settled(key)
            return second.end(life, "an answer went on after its time limit and did not stop when asked", hard=True)
        except Ended:
            return None                                 # its next life settles it
        except Hung:
            return self._hung(second, life)
        finally:
            self._active.discard(key)
            second.at_work -= 1

    def _hung(self, second: SecondHermes, life: Life) -> None:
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
                if key in self._active:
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
                    logger.warning("%s: %s: a run an ended process left is not settled yet", second.member.name, name)

    async def _settle(self, second: SecondHermes, life: Life, key: str, left: Mapping[str, Any]) -> Optional[bool]:
        """Whether it is settled; None where it never can be."""
        run_id, ours = left.get("run_id"), left.get("by") == key_mark(second.member.key)
        if run_id is None and not ours:                 # another key makes another run of it
            return None
        if run_id is None:
            status, said = await life.ask("POST", "/v1/runs", left.get("body"), headers={"Idempotency-Key": key})
            run_id = said.get("run_id")
            if not run_id:
                return status not in (429, 503)         # else Hermes knows no such run and wants none
        status, said = await life.ask("GET", f"/v1/runs/{run_id}")
        if status == 404:                               # Hermes shows a run to the key that started it, to no other
            return True if ours else None
        if said.get("status") in DONE:
            return True
        if said.get("status") == "unknown":
            status, _ = await life.ask("POST", f"/v1/runs/{run_id}/resolve-unknown", {
                "admission_id": said.get("admission_id"), "execution_generation": said.get("execution_generation")})
            if status < 300:
                return True
            _, said = await life.ask("GET", f"/v1/runs/{run_id}")           # or its answer to that was lost once
            return True if said.get("status") in DONE else False if status in (429, 503) else None
        return await self._stop(life, run_id, life.settings.member_stop_seconds) is not None

    def _keep(self, work: Any) -> None:
        task = asyncio.ensure_future(work)
        self._after.add(task)
        task.add_done_callback(self._after.discard)


def _asks_somebody(said: Mapping[str, Any]) -> bool:
    """Whether the run waits for an approval or an answer to a question of its own: nobody can give one here."""
    return said.get("status") == "waiting_for_approval" or bool(said.get("pending_controls"))


def _error(said: Mapping[str, Any]) -> str:
    error = said.get("error")
    if isinstance(error, Mapping):
        error = error.get("code") or error.get("message")
    return str(error or said.get("turn_exit_reason") or "no reason given")[:300]
