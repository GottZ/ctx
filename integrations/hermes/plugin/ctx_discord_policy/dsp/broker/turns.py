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

from .second_hermes import AT_WORK, Ended, Life, NoAnswer, SecondHermes, wanted_seconds

logger = logging.getLogger("ctx_discord_policy.broker")

REFUSALS = {
    "too_long": "This answer took too long and was stopped. Please try again.",
    "not_ready": "I am not available right now. Please try again in a minute.",
    "ended": "This answer was interrupted. Please try again.",
    "failed": "I could not answer this. Please try again later.",
}
DONE = ("completed", "failed", "cancelled", "interrupted")
NEEDS_A_PERSON = ("waiting_for_approval", "waiting_for_clarify")   # nobody can answer such a question here


@dataclass(frozen=True)
class Turn:
    member: str
    session: str
    text: str
    instructions: str = ""
    key: str = field(default_factory=lambda: uuid.uuid4().hex)

    def body(self) -> dict[str, Any]:
        body = {"input": self.text, "session_id": self.session}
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
        settings, until = second.settings, time.monotonic() + second.settings.member_turn_seconds
        run_id: Optional[str] = None
        try:
            await self.settle(second, life, turn.session)
            second.runs.handing_over(turn.key, turn.session, turn.body())
            run_id, refused = await self._hand_over(life, turn, until)
            if run_id is None:
                if refused:                             # Hermes took no run
                    second.runs.settled(turn.key)
                    return refusal("failed", refused)
            else:
                second.runs.accepted(turn.key, run_id)
                status = await self._result(life, run_id, until)
                if status is not None:
                    return self._outcome(second, life, turn, run_id, status)
            if run_id is None and life.watch.since is None:     # it answers, and had no place for this one
                second.runs.settled(turn.key)
                return refusal("not_ready", "all the places Hermes has for answers were taken")
            before = wanted_seconds(life.pid)
            stopped = await self._stop(life, run_id, settings.member_stop_seconds)
            if stopped is not None:
                second.runs.settled(turn.key)
                if stopped.get("status") == "completed":        # it was done in the meantime
                    return self._outcome(second, life, turn, run_id, stopped)
                return refusal("too_long", f"stopped after {settings.member_turn_seconds:g} s")
            self._keep(self._make_it_stop(second, life, turn, run_id, before))
            return refusal("too_long", "it did not stop when asked")
        except Hung:
            self._hung(second, life)
            return refusal("too_long", life.why)
        except Ended as exc:
            return refusal("ended", str(exc))
        except asyncio.CancelledError:
            self._keep(self._abandon(second, life, turn, run_id))
            raise

    # ── the steps ─────────────────────────────────────────────────────────────────────────────────

    async def _hand_over(self, life: Life, turn: Turn, until: float) -> tuple[Optional[str], str]:
        """``(run id, "")``, ``(None, why)`` where Hermes refused, ``(None, "")`` at the time limit. Asked again with
        the same key until there is an answer: Hermes makes one run of one key, however often it is asked."""
        while time.monotonic() < until:
            try:
                status, said = await life.ask("POST", "/v1/runs", turn.body(), headers={"Idempotency-Key": turn.key})
            except NoAnswer:
                self._still_there(life)
                await life.pause(0.2)
                continue
            if said.get("run_id") and status < 300:
                return str(said["run_id"]), ""
            if status not in (429, 503):                # all its places taken, or it is just starting or ending
                return None, f"HTTP {status}: {_error(said)}"
            await life.pause(1.0)
        return None, ""

    async def _result(self, life: Life, run_id: str, until: float) -> Optional[dict[str, Any]]:
        """The run's last state, or None at the time limit."""
        waited, began = 0.0, time.monotonic()
        while time.monotonic() < until:
            try:
                status, said = await life.ask("GET", f"/v1/runs/{run_id}")
            except NoAnswer:
                self._still_there(life)
            else:
                state = said.get("status")
                if status < 300 and (state in DONE or state == "unknown" or state in NEEDS_A_PERSON):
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
        if state in NEEDS_A_PERSON:
            self._keep(self._abandon(second, life, turn, run_id))
            return refusal("failed", f"the run waits for a person ({state})")
        if state != "unknown":                          # an unknown one still holds its conversation: settled next time
            second.runs.settled(turn.key)
        second.answered(life)                           # Hermes itself works: it said what became of the run
        return refusal("failed" if state == "failed" else "ended", f"{state}: {_error(status)}")

    async def _stop(self, life: Life, run_id: Optional[str], seconds: float) -> Optional[dict[str, Any]]:
        """Ask a run to stop: its last state, or None where it goes on (or nothing is known of it)."""
        if run_id is None:
            return None
        until, asked = time.monotonic() + seconds, False
        while time.monotonic() < until:
            left = max(0.1, until - time.monotonic())
            try:
                if not asked:
                    status, _ = await life.ask("POST", f"/v1/runs/{run_id}/stop", {}, seconds=left)
                    asked = status < 300 or status == 409           # 409: nothing of it is running any more
                status, said = await life.ask("GET", f"/v1/runs/{run_id}", seconds=left)
                if said.get("status") in DONE:
                    return said
            except NoAnswer:
                pass
            await life.pause(min(0.1, left))
        return None

    async def _abandon(self, second: SecondHermes, life: Life, turn: Turn, run_id: Optional[str]) -> None:
        """Nobody waits for this turn any more: stop what became of it, however far it had come."""
        if turn.key not in second.runs.left(turn.session):          # it had not been handed over, or is settled
            return
        second.at_work += 1
        try:
            if run_id is None:
                until = time.monotonic() + second.settings.member_stop_seconds
                run_id, refused = await self._hand_over(life, turn, until)
                if refused:
                    second.runs.settled(turn.key)
                    return
            await self._make_it_stop(second, life, turn, run_id, None)
        except Ended:
            pass                                        # its next life settles it
        except Hung:
            self._hung(second, life)
        finally:
            second.at_work -= 1

    async def _make_it_stop(self, second: SecondHermes, life: Life, turn: Turn, run_id: Optional[str],
                            before: Optional[float]) -> None:
        """An answer that did not stop when asked (``before``: the processor time wanted up to then) takes the second
        Hermes with it: at once where that does nothing, else after ``member_silence_seconds`` more, which is time for
        a machine under load to get to it, and for the other answers in it to end."""
        settings, seconds = second.settings, second.settings.member_stop_seconds
        try:
            if before is None:
                before = wanted_seconds(life.pid)
                if await self._stop(life, run_id, seconds) is not None:
                    return second.runs.settled(turn.key)
            now = wanted_seconds(life.pid)
            if before is not None and now is not None and now - before >= AT_WORK * seconds:
                if await self._stop(life, run_id, settings.member_silence_seconds) is not None:
                    return second.runs.settled(turn.key)
        except Ended:
            return None
        return second.end(life, "an answer went on after its time limit and did not stop when asked", hard=True)

    def _hung(self, second: SecondHermes, life: Life) -> None:
        second.end(life, f"it neither answered nor worked for {second.settings.member_silence_seconds:g} s", hard=True)

    def _still_there(self, life: Life) -> None:
        if life.watch.hung():
            raise Hung

    # ── runs an earlier second Hermes left ────────────────────────────────────────────────────────

    async def settle(self, second: SecondHermes, life: Life, session: Optional[str] = None) -> None:
        """Say of each run a killed process left that it will not finish, so that its conversation goes on; stop one
        Hermes took up again by itself, as nobody waits for it. Of one conversation, or of all."""
        for key, left in second.runs.left(session).items():
            if key in self._active:
                continue
            try:
                if await self._settle(life, key, left):
                    second.runs.settled(key)
                else:
                    logger.warning("%s: %s: a run an ended process left is not settled", second.member.name,
                                   left.get("session"))
            except NoAnswer:
                return                                  # the next turn of that conversation tries again

    async def _settle(self, life: Life, key: str, left: Mapping[str, Any]) -> bool:
        run_id = left.get("run_id")
        if run_id is None:
            status, said = await life.ask("POST", "/v1/runs", left.get("body"), headers={"Idempotency-Key": key})
            run_id = said.get("run_id")
            if not run_id:
                return 400 <= status < 500 and status != 429        # Hermes knows no such run and wants none
        status, said = await life.ask("GET", f"/v1/runs/{run_id}")
        if status == 404 or said.get("status") in DONE:
            return True
        if said.get("status") == "unknown":
            status, _ = await life.ask("POST", f"/v1/runs/{run_id}/resolve-unknown", {
                "admission_id": said.get("admission_id"), "execution_generation": said.get("execution_generation")})
            return status < 300
        return await self._stop(life, run_id, life.settings.member_stop_seconds) is not None

    def _keep(self, work: Any) -> None:
        task = asyncio.ensure_future(work)
        self._after.add(task)
        task.add_done_callback(self._after.discard)


def _error(said: Mapping[str, Any]) -> str:
    error = said.get("error")
    if isinstance(error, Mapping):
        error = error.get("code") or error.get("message")
    return str(error or said.get("turn_exit_reason") or "no reason given")[:300]
