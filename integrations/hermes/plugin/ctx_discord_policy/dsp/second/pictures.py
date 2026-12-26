"""A picture the model's provider does not take, inside of the second Hermes: it is left out, and the conversation goes on.

Hermes keeps a picture with its conversation and sends it along with every message that follows. So one that the provider
refuses made every later message fail as well, and Hermes 0.23 and 1.0 wrote each of these requests down, picture and all.
This file is the second one of the plugin that :mod:`.history_tool` is (:mod:`dsp.second.history` puts both there), and like that
one it imports nothing of the plugin. Hermes asks it at five places:

* before a request goes out (:meth:`Pictures.request`): a picture that is out is taken from it, and the model reads that instead;
* around the request (:meth:`Pictures.execution`): what came of it;
* while the model writes (:meth:`Pictures.heard`): it did not keep silent;
* when it failed (:meth:`Pictures.classify`): one with pictures in it that would fail for good is sent once more without any, as
  Hermes does by itself for a picture it knows to be broken. Where that fails too, it was not the pictures. First comes what
  Hermes knows to do about a failure: make pictures smaller, wait and try again, ask another model. Should it have given up on
  a request with pictures all the same, the first failure in the next turn is enough;
* when the answer is there (:meth:`Pictures.answer`): whoever wrote reads below it that it is without pictures.

A conversation can be several people's, and what one of them writes can make a request fail that has the others' pictures in it:
a text that is too long, one the model works on until the time limit, one the provider's filter stops at. So what counts is
whether the provider has taken the picture in this conversation before, which an answer to a request with it shows:

* One it has never taken is out where, for the message it came with, a request with it was refused and the same one without it
  was not, or nothing at all was heard, or its filter ended the answer. It is until somebody sends it again.
* One it has taken stays. It is missing in the answer that was only to be had without it; and where requests with it go on coming
  to nothing, message after message, in more and more answers after that (:func:`rests`). Then it is there again by itself.
* What says nothing about a picture (:data:`ABOUT_IT`, :data:`PASSING`: too many requests, a wrong key, no money, too long a text,
  a provider that is down) takes none out that was taken before, however often it comes, and any other for some answers at most.
  Nor does a model that was still writing at the time limit; one it has never taken is held to have kept it at it, as it may.

Blamed are those the provider has never taken, and of these the ones that came with the message; the others only where there are
none. A provider that keeps silent until the time limit ends the turn, or this Hermes with it: the gateway says so with the next
message (``unanswered``), and what was on its way then is what that is held against. So it is written down before it goes
out. All of it is known by a hash of the picture, the conversation and the model: another conversation or another model gets it
anyway. Hermes' own copy of the conversation is not touched."""

from __future__ import annotations

import hashlib
import json
import logging
import os
import threading
from pathlib import Path
from typing import Any, Callable, Iterable, Iterator, Mapping, NamedTuple, Optional

logger = logging.getLogger("ctx_discord_policy")

PLACE = ("plugin-data", "ctx_discord_policy", "pictures.json")          # below Hermes' home
ATTEMPTS = 3                        # how often Hermes sends a request unless it is told otherwise (agent.api_max_retries)
PASSING = (408, 409, 425, 429)      # and every 5xx, and no status at all: it may be over with the next attempt
# What Hermes knows nothing to do about, as it calls it (``agent/error_classifier.py:FailoverReason``). For every other failure
# it has a remedy of its own that it tries once in a request, as it makes a picture smaller for ``image_too_large``. For a request
# that is too long it has one too, a summary in the place of the conversation; but where that is no shorter it ends the turn
# without another question (``agent/turn_overflow.py:fail_turn``), and what somebody wrote gets no answer. So the pictures go
# first, for this one answer, and Hermes shortens the conversation where it is too long without them as well.
GIVES_UP = frozenset((
    "format_error", "unknown", "image_corrupt", "context_overflow", "payload_too_large", "content_policy_blocked",
    "guardrail_blocked", "data_policy_denied", "provider_policy_blocked", "upstream_blocked", "region_blocked", "auth",
    "auth_permanent", "billing", "model_not_found", "model_entitlement"))
TOO_LONG = frozenset(("context_overflow", "payload_too_large"))         # and it asks no other model about these
# What can be about a picture, of all it calls a failure. What is not among them is about something else.
ABOUT_IT = frozenset((
    "format_error", "unknown", "image_corrupt", "image_too_large", "multimodal_tool_content_unsupported",
    "content_policy_blocked", "guardrail_blocked"))
DECLINED = ("content_filter", "refusal", "content_filtered", "guardrail_intervened")   # how an answer ends that is none
CUT_OFF = "partial-stream-stub"     # what Hermes calls an answer that broke off in the middle (``PARTIAL_STREAM_STUB_ID``)

OUT = "[A picture was here. The provider of the model did not take a request with it, so it is left out.]"
WITHOUT = "[The provider of the model did not take this request with the pictures in it. You are asked without them.]"
NO_ROOM = "[A picture was here. There is no room to send it along at the moment.]"

UNTIL_SENT = -1                     # see State.rests
# Before a picture on its way: it came with the message; it did not; it is not in the request; the model has begun to write.
NEW, OLD, LEFT_OUT, BEGUN = "+", "=", "-", "~"


class State(NamedTuple):
    """What is known of a picture in a conversation."""
    taken: bool = False             # a request with it was answered
    failed: int = 0                 # how often in a row one came to nothing since, with nothing else to explain it
    rests: int = 0                  # how many answers it is still left out of; UNTIL_SENT: of all, until it is sent again
    told: bool = False              # somebody has read that it is


def rests(failed: int) -> int:
    """How many answers a picture is left out of, after that which came to nothing with it: none the first time, then 1, 3, 7:
    as many as there have been since the first. So one that is not the reason is back soon, and one that is costs less and less."""
    return 2 ** (failed - 1) - 1


def told(number: int) -> str:
    """What the member reads below the answer."""
    which, they, them = ("A picture", "it is", "it") if number == 1 else (f"{number} pictures", "they are", "them")
    return (f"({which} in this conversation could not be processed by the model, so {they} left out from now on, until somebody "
            f"sends {them} again. Everything else goes on as before.)")


def for_now(number: int, more: int = 0) -> str:
    """The same where they are there again without that. ``more``: after how many answers besides this one."""
    which = "a picture" if number == 1 else f"{number} pictures"
    after = "" if not more else ", and so is the next one" if more == 1 else f", and so are the next {more}"
    return f"(This answer is without {which} of this conversation, which the model could not be given just now{after}.)"


def _signed(keys: Iterable[str], signs: str = NEW + OLD + LEFT_OUT + BEGUN) -> set[str]:
    return {sign + key for key in keys for sign in signs}


class Turn:
    """The requests to the model for one message, one after the other."""

    def __init__(self, session: str, stuck: bool, hasty: bool) -> None:
        self.session = session
        self.stuck = stuck                      # the turn before it failed for good with pictures in its last request
        self.hasty = hasty                      # or got its answer only without them
        self.said: Optional[Mapping[str, Any]] = None       # what the gateway says of it, once it has been asked
        self.new: set[str] = set()              # pictures that came with this message, as each model was sent them
        self.missing: set[str] = set()          # pictures the answer is without, and nobody has been told yet
        self.unseen = 0                         # and how many of the new ones Hermes took out before anybody asked
        self.out: set[str] = set()              # those left out of it by what was known before
        self.against: set[str] = set()          # those something in this turn has been held against
        self.without: set[str] = set()          # it got an answer only without these, and is not sent them again
        self.sent: list[str] = []               # the pictures of its last request, in their order
        self.sent_to = ""                       # and where that went
        self.also: dict[str, set[str]] = {}     # what one of them was called before: at another model, or before it was smaller
        self.answered = False                   # the last request has an answer
        self.failed_at: set[str] = set()        # the models a request failed with for good
        self.on_the_way: set[str] = set()       # what is written down of the request it is at
        self.call: Any = None                   # which request of the turn it is at
        self.again()

    def again(self) -> None:
        """What is known of the request it is at, as long as that has no answer."""
        self.failed: list[str] = []             # the pictures in it, the last time it was sent and failed
        self.error: Any = None                  # and why
        self.failures = 0                       # in a row
        self.remedies: set[str] = set()         # reasons for which Hermes has tried what it knows
        self.omitted = 0                        # pictures there was no room for
        self.about_it, self.heard_of_it = True, True        # can what it failed with be about a picture, and was it a word at all


class Pictures:
    """All methods may be called from several threads: each conversation has one of its own."""

    def __init__(self, home: Path, said: Callable[[], Mapping[str, Any]] = dict) -> None:
        """``said``: what the gateway says of the turn that asks. ``conversation``: its name there. ``room``: how many bytes of
        pictures all requests together may carry (None: nobody knows), as one that fails for good may be written down as it is.
        ``unanswered``: the turn before this one ended at its time limit, or with this Hermes. ``pictures``: how many came with
        the message of this turn."""
        self.home, self.said, self.file = Path(home), said, Path(home).joinpath(*PLACE)
        self.attempts, self.others = _of_the_configuration(self.home)
        self._lock = threading.Lock()
        self._turns: dict[str, Turn] = {}
        self._stuck: dict[str, set[str]] = {}   # conversations: see Turn.stuck, and with which pictures
        self._hasty: set[str] = set()           # conversations: see Turn.hasty
        self._blind: set[str] = set()           # models and conversations for which Hermes may take pictures out by itself
        self._asked: list[Any] = []             # failures Hermes is being asked about
        self._carried = 0                       # bytes of pictures on their way to a provider
        self._known: dict[str, State] = {}
        self._on_the_way: set[str] = set()      # what is blamed where nothing is heard of a request, each after its sign
        self._read()

    # ── what Hermes calls ────────────────────────────────────────────────────────────────────────────

    def request(self, request: Any = None, turn_id: str = "", session_id: str = "", **route: Any) -> Optional[dict[str, Any]]:
        with self._lock:
            turn = self._turn(turn_id, session_id)
            begins = turn.said is None
        if begins:
            turn.said = self.said()
        where = _where(route, turn.said)
        found = list(_pictures(request, where))
        with self._lock:
            before = dict(self._known), set(self._on_the_way)
            if begins:
                self._begin(turn, found, where)
            self._called(turn, [picture.key for picture in found], where)
            new = self._new(turn, found) - turn.new             # another model, or made smaller: under another name
            turn.new |= new
            for key in new:                                     # somebody sends it again: it is tried again
                if key in self._known and self._known[key].rests:
                    self._clear(key)
            notes = {}
            for picture in found:
                state = self._known.get(picture.key, State())
                if state.rests:
                    turn.out.add(picture.key)
                    if not state.told:
                        turn.missing.add(picture.key)
                if state.rests or picture.key in turn.without:
                    notes[id(picture.part)] = OUT
            # Newest first: the one somebody has just sent is what the message is about.
            room = turn.said.get("room")
            left, turn.omitted = room - self._carried if isinstance(room, int) else None, 0
            for picture in reversed(found):
                if left is not None and id(picture.part) not in notes:
                    left -= len(picture.data)
                    if left < 0:
                        notes[id(picture.part)] = NO_ROOM
                        turn.omitted += 1
                        turn.missing.add(picture.key)
            self._keep(before)
            without = not found and (turn.failed or turn.missing or begins and turn.unseen)
        if not notes and not (without and _say(_newest(request), WITHOUT)):
            return None
        for picture in found:
            if id(picture.part) in notes:
                picture.message["content"] = [part for part in picture.message["content"] if part is not picture.part]
                _say(picture.message, notes[id(picture.part)])
        return {"request": request, "source": "ctx_discord_policy", "reason": "pictures left out"}

    def execution(self, request: Any = None, next_call: Any = None, turn_id: str = "", session_id: str = "",
                  api_call_count: Any = None, **route: Any) -> Any:
        with self._lock:
            turn = self._turn(turn_id, session_id)
        where = _where(route, turn.said or {})
        found = list(_pictures(request, where))
        keys, size = [picture.key for picture in found], sum(len(picture.data) for picture in found)
        with self._lock:
            if turn.call != api_call_count:
                turn.call = api_call_count
                turn.again()
            before = dict(self._known), set(self._on_the_way)
            turn.answered = False
            turn.on_the_way = _signed(turn.out, LEFT_OUT) | {
                (NEW if key in turn.new else OLD) + key for key in self._blamed(turn, keys)}
            self._on_the_way |= turn.on_the_way
            self._keep(before)
            self._carried += size
        try:
            answer = next_call(request)
        except Exception as exc:
            error = exc.__cause__ or exc        # Hermes puts what the provider said into one of its own
            if not isinstance(error, InterruptedError):             # that is the member, who stopped it, or the time limit
                with self._lock:
                    if any(self._known.get(key, State()).taken for key in keys):
                        _of_no_blindness(error)
                    self._failed(turn, keys, error, where)
            raise
        finally:
            with self._lock:
                self._carried -= size
        with self._lock:
            before = dict(self._known), set(self._on_the_way)
            self._on_the_way -= _signed(keys) | turn.on_the_way
            self._answered(turn, keys, answer, where)
            self._keep(before)
        return answer

    def heard(self, turn_id: str = "", iteration: Any = None, **_: Any) -> None:
        """The model has begun to write. How long it goes on is up to what it was asked, not to a picture that it takes."""
        with self._lock:
            turn = self._turns.get(turn_id)
            if turn is None or not turn.on_the_way or iteration != turn.call:
                return
            before = dict(self._known), set(self._on_the_way)
            self._on_the_way -= turn.on_the_way
            self._on_the_way |= {BEGUN + sign[1:] for sign in turn.on_the_way
                                 if sign[0] in NEW + OLD and not self._known.get(sign[1:], State()).taken}
            turn.on_the_way = set()
            self._keep(before)

    def classify(self, error: Any = None, status_code: Any = None, **about: Any) -> Optional[dict[str, Any]]:
        with self._lock:
            turn = next((t for t in self._turns.values() if t.error is error), None) if error is not None else None
            if turn is None or not turn.failed or any(asked is error for asked in self._asked):
                return None
        reason, retryable = self._hermes_says(error, about)
        with self._lock:
            a_word = isinstance(status_code, int)
            passing = retryable and (not a_word or status_code >= 500 or status_code in PASSING)
            if not turn.stuck:
                doubted = turn.hasty or any(self._known.get(key, State()).failed for key in turn.failed)
                if passing and turn.failures < self.attempts and not doubted:
                    return None
                if not passing and reason not in GIVES_UP and reason not in turn.remedies:
                    turn.remedies.add(reason)
                    return None
                if len(turn.failed_at) <= self.others and reason not in TOO_LONG:
                    return None                 # another model is asked, and may take them
            turn.about_it, turn.heard_of_it = not passing and reason in ABOUT_IT, a_word or not passing
            number = len(turn.failed)
        logger.info("ctx_discord_policy: a request with %d pictures failed (%s); it is sent once more without them", number,
                    status_code or type(error).__name__)
        return {"reason": "image_corrupt"}

    def answer(self, response_text: Any = None, turn_id: str = "", **_: Any) -> Optional[str]:
        with self._lock:
            turn = self._turns.get(turn_id)
            if turn is None or not turn.answered or not isinstance(response_text, str) or not response_text.strip():
                return None                     # without an answer to the last request it is a word of Hermes' own
            before = dict(self._known), set(self._on_the_way)
            for key in turn.out - turn.against:
                state = self._known.get(key, State())
                if state.rests > 0:
                    self._known[key] = state._replace(rests=state.rests - 1)
            states = [self._known.get(key, State()) for key in turn.missing]
            self._known.update({key: self._known[key]._replace(told=True) for key in turn.missing if key in self._known})
            number = sum(state.rests == UNTIL_SENT for state in states)
            others = [state.rests for state in states if state.rests != UNTIL_SENT] + [0] * turn.unseen
            turn.missing, turn.out, turn.unseen = set(), set(), 0
            self._keep(before)
        said = [told(number)] * bool(number) + [for_now(others.count(more), more) for more in sorted(set(others))]
        return "\n\n".join([response_text, *said]) if said else None

    def end(self, turn_id: str = "", **_: Any) -> None:
        with self._lock:
            self._over(self._turns.pop(turn_id, None))

    def _hermes_says(self, error: Any, about: Mapping[str, Any]) -> tuple[str, bool]:
        """What Hermes makes of a failure when no plugin says anything: what it calls it, and whether it would send the request
        once more as it is."""
        with self._lock:
            self._asked.append(error)
        try:
            from agent.error_classifier import classify_api_error

            known = {name: about[name] for name in ("provider", "model", "approx_tokens", "context_length", "num_messages")
                     if name in about}
            verdict = classify_api_error(error, **known)
            return str(getattr(verdict.reason, "value", verdict.reason)), bool(verdict.retryable)
        except Exception:                       # noqa: BLE001 -- another Hermes than those this was written for
            return "unknown", True
        finally:
            with self._lock:
                self._asked = [asked for asked in self._asked if asked is not error]

    # ── with the lock held ───────────────────────────────────────────────────────────────────────────

    def _turn(self, turn_id: str, session: str) -> Turn:
        if turn_id not in self._turns:          # one of the conversation before it is over, whether Hermes has said so or not
            for name in [name for name, turn in self._turns.items() if turn.session == session]:
                self._over(self._turns.pop(name))
            self._turns[turn_id] = Turn(session, session in self._stuck, session in self._hasty)
        return self._turns[turn_id]

    def _over(self, turn: Optional[Turn]) -> None:
        if turn is None:
            return
        (self._hasty.add if turn.without else self._hasty.discard)(turn.session)
        self._stuck.pop(turn.session, None)
        if turn.failed:
            self._stuck[turn.session] = self._blamed(turn, turn.failed)

    def _begin(self, turn: Turn, found: "list[_Picture]", where: str) -> None:
        """The first request of a turn: what the turn before it says about the pictures."""
        said = turn.said or {}
        came = said.get("pictures")
        turn.unseen = came if isinstance(came, int) and not found and where in self._blind else 0
        old = {picture.key for picture in found}
        new, others, without, begun = ({key for key in old if sign + key in self._on_the_way}
                                       for sign in (NEW, OLD, LEFT_OUT, BEGUN))
        self._on_the_way -= _signed(old)
        if not said.get("unanswered"):
            turn.new |= new                     # whoever sent it stopped it, and nobody knows yet whether it is taken
            return
        if new or others or begun:
            self._hold_against(new, for_good=True)
            self._hold_against(others | begun)
        elif stuck := old & self._stuck.get(turn.session, set()):   # it was heard, and tried again until the time limit
            self._hold_against(stuck)
        else:                                   # it had gone without these, and nothing was heard all the same
            for key in without:
                if (state := self._known.get(key, State())).rests > 0 or state.rests and not state.told:
                    self._clear(key)
                    if not state.taken:
                        turn.new.add(key)

    @staticmethod
    def _new(turn: Turn, found: "list[_Picture]") -> set[str]:
        """Those of a request that came with the message. The gateway has counted them, as Hermes joins a message to the one
        before it where that got no answer."""
        came = (turn.said or {}).get("pictures")
        if isinstance(came, int):
            return {picture.key for picture in found[max(0, len(found) - came):]} if came else set()
        return {picture.key for picture in found if picture.newest}

    def _blamed(self, turn: Turn, keys: Iterable[str]) -> set[str]:
        """Of the pictures in a request that came to nothing, those that can be the reason: not one that was taken before
        where there is one that was not, and of these those that came with the message."""
        never = {key for key in keys if not self._known.get(key, State()).taken}
        return never & turn.new or never or set(keys)

    def _called(self, turn: Turn, keys: list[str], where: str) -> None:
        """The same request again, with pictures that look different or for another model: which of them is which."""
        if len(keys) == len(turn.sent):
            for before, now in zip(turn.sent, keys):
                if before != now:
                    turn.also[now] = turn.also.get(before, set()) | {before}
                    if where == turn.sent_to and before in self._known:         # made smaller: what is known of it is still so
                        self._known.setdefault(now, self._known[before])
        turn.sent, turn.sent_to = keys, where

    def _hold_against(self, keys: Iterable[str], for_good: bool = False) -> None:
        """A request with these came to nothing. ``for_good``: one that was never taken before is out with that."""
        for key in keys:
            state = self._known.get(key, State())
            out = UNTIL_SENT if for_good and not state.taken else rests(state.failed + 1)
            self._known[key] = State(state.taken, state.failed + 1, out)

    def _clear(self, key: str) -> None:
        """Nothing is held against it any more."""
        if self._known.pop(key, State()).taken:
            self._known[key] = State(taken=True)

    def _fewer(self, turn: Turn, keys: list[str]) -> bool:
        """Whether this request has gone without pictures that were in it when it failed. As many, and some look different:
        Hermes has made them smaller."""
        return len(keys) + turn.omitted < len(turn.failed)

    def _failed(self, turn: Turn, keys: list[str], error: BaseException, where: str) -> None:
        before = dict(self._known), set(self._on_the_way)
        if self._fewer(turn, keys):             # without them it fails as well: it was not the pictures
            self._on_the_way -= _signed(turn.failed)
            self._blind.add(where)
            turn.missing |= set(turn.failed) - set(keys)
        if isinstance(getattr(error, "status_code", None), int):    # that is a word from the provider
            self._on_the_way -= _signed(keys) | turn.on_the_way
        self._keep(before)
        turn.failed, turn.error, turn.failures = keys, error, turn.failures + 1
        turn.failed_at.add(where)

    def _answered(self, turn: Turn, keys: list[str], answer: Any, where: str) -> None:
        fewer, failed, about_it, heard_of_it = self._fewer(turn, keys), set(turn.failed), turn.about_it, turn.heard_of_it
        smaller = failed if len(keys) >= len(turn.failed) else set()        # and what they were before is the same picture
        turn.again()
        if ends := _is_none(answer):
            return self._came_to_nothing(turn, keys, answer, ends in DECLINED)
        turn.answered = True
        gone = failed - set(keys) if fewer else set()
        blamed = self._blamed(turn, gone)
        for key in smaller.union(keys):
            self._known[key] = State(taken=True)
        turn.missing = turn.missing - set(keys) | gone
        if not fewer:
            return
        self._blind.add(where)                  # it may have been Hermes that took them out, and then it goes on doing so
        blamed = {also for key in blamed for also in turn.also.get(key, set()) | {key}} - turn.against
        turn.without |= gone
        if heard_of_it and not about_it:
            blamed = {key for key in blamed if not self._known.get(key, State()).taken}
        self._hold_against(blamed & turn.new, for_good=about_it)
        self._hold_against(blamed - turn.new)
        turn.against |= blamed
        logger.warning("ctx_discord_policy: a request with %d pictures was answered only without them; the next ones go without "
                       "%d of them", len(gone), sum(self._known.get(key, State()).rests != 0 for key in gone))

    def _came_to_nothing(self, turn: Turn, keys: list[str], answer: Any, declined: bool) -> None:
        """There is an answer, and nothing in it. One that was taken before is not blamed twice for the same message, as Hermes
        asks again by itself."""
        blamed = {key for key in self._blamed(turn, keys)
                  if key not in turn.against or not self._known.get(key, State()).taken}
        new = blamed & turn.new if declined else set()
        self._hold_against(new, for_good=True)
        self._hold_against(blamed - new)
        turn.against |= blamed
        out = {key for key in new if self._known[key].rests == UNTIL_SENT}
        if out and not self.others and _said_instead(answer, told(len(out))):
            self._known.update({key: self._known[key]._replace(told=True) for key in out})
            turn.answered = True

    def _read(self) -> None:
        try:
            said = json.loads(self.file.read_text(encoding="utf-8"))
            self._known = {str(key): State(taken is True, int(failed), int(rests_), knows is True)
                           for key, (taken, failed, rests_, knows) in said["known"].items()}
            self._on_the_way = set(map(str, said["on_the_way"]))
        except FileNotFoundError:
            pass
        except (OSError, ValueError, AttributeError, TypeError, KeyError):
            logger.warning("ctx_discord_policy: which pictures were not accepted cannot be read", exc_info=True)

    def _keep(self, before: tuple[dict[str, State], set[str]]) -> None:
        """Written down where it changed. Where that fails, a Hermes that starts later finds out again."""
        if before == (self._known, self._on_the_way):
            return
        fresh = self.file.with_name(f"{self.file.name}.new")
        try:
            self.file.parent.mkdir(parents=True, exist_ok=True)
            fresh.write_text(json.dumps({"known": self._known, "on_the_way": sorted(self._on_the_way)}), encoding="utf-8")
            os.replace(fresh, self.file)
        except OSError:
            logger.warning("ctx_discord_policy: which pictures were not accepted cannot be written down", exc_info=True)


# ── what a request is made of, whatever provider it is for ───────────────────────────────────────────

class _Picture:
    def __init__(self, message: dict[str, Any], part: dict[str, Any], data: Any, newest: bool, route: str) -> None:
        self.message, self.part, self.newest = message, part, newest
        self.data = data if isinstance(data, bytes) else str(data).encode("utf-8", "surrogatepass")
        self.key = hashlib.sha256(route.encode("utf-8", "surrogatepass") + b"\0" + self.data).hexdigest()


def _where(route: Mapping[str, Any], said: Mapping[str, Any]) -> str:
    """The conversation, and which model is asked."""
    return json.dumps([str(said.get("conversation") or ""),
                       *(str(route.get(name) or "") for name in ("provider", "base_url", "model"))])


def _messages(request: Any) -> list[dict[str, Any]]:
    messages = (request.get("messages") or request.get("input")) if isinstance(request, dict) else None
    return [message for message in messages if isinstance(message, dict)] if isinstance(messages, list) else []


def _newest(request: Any) -> Optional[dict[str, Any]]:
    """The last message of the user."""
    return next((message for message in reversed(_messages(request)) if message.get("role") == "user"), None)


def _pictures(request: Any, route: str) -> Iterator[_Picture]:
    """The pictures in a request as Hermes sends it: chat completions, responses, Anthropic's messages, Bedrock's. ``newest``:
    in the last message of the user, so sent with it."""
    last = _newest(request)
    for message in _messages(request):
        content = message.get("content")
        for part in list(content) if isinstance(content, list) else ():
            data = _data(part)
            if data is not None:
                yield _Picture(message, part, data, message is last, route)


def _data(part: Any) -> Any:
    """The picture in this part of a message, or where it is; None where it is something else."""
    if not isinstance(part, dict) or part.get("type") not in ("image_url", "input_image", "image", None):
        return None
    at = part.get("image_url") or part.get("source") or part.get("image")
    for name in ("source", "url", "data", "bytes"):
        if isinstance(at, dict):
            at = at.get(name, at)
    return at if isinstance(at, (str, bytes)) else None if at is None else json.dumps(at, default=str, sort_keys=True)


def _say(message: Optional[dict[str, Any]], note: str) -> bool:
    """``note`` put to the text of ``message``: how a text of its own would have to look differs from provider to provider."""
    content = message.get("content") if message is not None else None
    if message is None or not isinstance(content, (str, list)):
        return False
    if isinstance(content, str):
        message["content"] = f"{content}\n\n{note}".strip()
        return True
    text = next((part for part in content if isinstance(part, dict) and isinstance(part.get("text"), str)), None)
    if text is None:
        content.append(text := {"type": "text", "text": ""})
    text["text"] = f"{text['text']}\n\n{note}".strip()
    return True


def _is_none(answer: Any) -> str:
    """How an answer ends that is none: the provider's filter ended it, it broke off, or there is nothing in it. Else empty."""
    def of(thing: Any, name: str) -> Any:
        return thing.get(name) if isinstance(thing, Mapping) else getattr(thing, name, None)

    def says(thing: Any) -> bool:
        """Something to read, or a call of a tool. What the model thought is neither."""
        if isinstance(thing, str):
            return bool(thing.strip())
        if isinstance(thing, (list, tuple)):
            return any(map(says, thing))
        kind = str(of(thing, "type") or "")
        if thing is None or kind in ("thinking", "redacted_thinking", "reasoning"):
            return False
        return kind == "tool_use" or kind.endswith("_call") or bool(of(thing, "tool_calls") or of(thing, "toolUse")) \
            or any(says(of(thing, name)) for name in ("message", "content", "text"))

    if of(answer, "id") == CUT_OFF:
        return CUT_OFF
    choices = of(answer, "choices")
    first = choices[0] if isinstance(choices, (list, tuple)) and choices else None
    for ends in (of(answer, "stop_reason"), of(answer, "stopReason"), of(first, "finish_reason"),
                 of(of(answer, "incomplete_details"), "reason")):
        if ends in DECLINED:
            return str(ends)
    parts = [part for part in (first, of(answer, "content"), of(answer, "output")) if part is not None]
    return "empty" if parts and not says(parts) else ""         # of another kind of answer nobody here knows


def _of_no_blindness(error: BaseException) -> None:
    """A model that has taken a picture takes pictures. Hermes sends one none any more, for as long as it has the conversation in
    mind, once a refusal reads as if it took none; and that can be the provider saying back what somebody wrote."""
    try:
        from agent.message_sanitization import _looks_like_image_content_rejection as reads_so

        if reads_so(str(getattr(error, "body", None) or getattr(error, "message", None) or error)):
            error.body = {"message": "The request was refused."}  # type: ignore[attr-defined]
    except Exception:                           # noqa: BLE001 -- another Hermes, or an error that takes nothing
        logger.debug("ctx_discord_policy: a refusal stays as it is", exc_info=True)


def _said_instead(answer: Any, text: str) -> bool:
    """Puts ``text`` in the place of an answer the provider's filter ended, which Hermes would call a failure, one that is worth
    another try. Only in the kind of answer most providers give; with another the picture is out from the next message on."""
    choices = getattr(answer, "choices", None)
    if not isinstance(choices, (list, tuple)) or not choices or getattr(choices[0], "finish_reason", None) not in DECLINED \
            or getattr(choices[0], "message", None) is None:
        return False
    try:
        choices[0].message.content, choices[0].message.refusal, choices[0].finish_reason = text, None, "stop"
    except (AttributeError, TypeError, ValueError):
        return False
    return True


def _of_the_configuration(home: Path) -> tuple[int, int]:
    """How often Hermes sends a request, and how many models it asks after the first: of the ``config.yaml`` that the gateway
    wrote there, as JSON (:mod:`dsp.second.home`)."""
    try:
        said = json.loads((home / "config.yaml").read_text(encoding="utf-8"))
        agent = said.get("agent") if isinstance(said.get("agent"), dict) else {}
        return max(1, int(agent.get("api_max_retries") or ATTEMPTS)), \
            sum(len(other) if isinstance(other, list) else bool(other)
                for other in map(said.get, ("fallback", "fallback_model", "fallback_providers")))
    except (OSError, ValueError, AttributeError, TypeError):
        return ATTEMPTS, 0


def register(ctx: Any, home: Path, said: Callable[[], Mapping[str, Any]]) -> Pictures:
    here = Pictures(home, said)
    ctx.register_middleware("llm_request", here.request)
    ctx.register_middleware("llm_execution", here.execution)
    ctx.register_hook("on_stream_delta", here.heard)
    ctx.register_hook("transform_api_error_classification", here.classify)
    ctx.register_hook("transform_llm_output", here.answer)
    ctx.register_hook("on_session_end", here.end)
    return here
