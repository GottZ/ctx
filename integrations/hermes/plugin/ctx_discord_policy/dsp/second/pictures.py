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
* where it makes pictures smaller (:meth:`Pictures.smaller`), each in a process of its own (:mod:`.smaller`): one that cannot be made
  smaller is left out, and the others are there;
* when the answer is there (:meth:`Pictures.answer`): whoever wrote reads below it that it is without pictures.

A conversation can be several people's, and what one of them writes can make a request fail that has the others' pictures in it:
a text that is too long, one the model works on until the time limit, one the provider's filter stops at. So what counts is
whether the provider has taken the picture in this conversation before, which an answer to a request with it shows:

* One it has never taken is out where, for the message it came with, a request with it was refused and the same one without it
  was not, or nothing at all was heard, or its filter ended the answer. It is until somebody sends it again.
* One it has taken stays. It is missing in the answer that was only to be had without it; and where requests with it go on coming
  to nothing, message after message of the same person, in more and more of the answers that one gets after that (:func:`rests`).
  Then it is there again by itself. Nobody else's answers are without it: what a text brings about is held against the picture
  for whoever wrote that text (``by``), and for everybody only at the message a picture came with, before it was ever taken.
* What says nothing about a picture (:data:`ABOUT_IT`, :data:`PASSING`: too many requests, a wrong key, no money, too long a text,
  a provider that is down) takes none out that was taken before, however often it comes, and any other for some answers at most.
  Nor does a model that was still writing at the time limit; one it has never taken is held to have kept it at it, as it may.

Blamed are those the provider has never taken, and of these the ones that came with the message; the others only where there are
none. A provider that keeps silent until the time limit ends the turn, or this Hermes with it: the gateway says so with the next
message (``unanswered``), and what was on its way then is what that is held against. So it is written down before it goes
out. All of it is known by a hash of the picture, the conversation and the model: another conversation or another model gets it
anyway. Hermes' own copy of the conversation is not touched."""

from __future__ import annotations

import contextlib
import hashlib
import json
import logging
import math
import os
import re
import threading
import time
from pathlib import Path
from typing import Any, Callable, Iterable, Iterator, Mapping, NamedTuple, Optional

from .memory import Memory, cut, is_so, ran_out, tidy, unpacks, weight
from .smaller import Apart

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
SMALLER = frozenset(("image_too_large", "payload_too_large"))           # and for these it makes the pictures smaller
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
_ELSEWHERE = re.compile(rb"https?:", re.IGNORECASE)
MARK = "_ctx_discord_policy_failed"     # on a failure: which one it is. The turn does not keep it, as it holds the whole request.


class Count(NamedTuple):
    """What requests with a picture came to, for the messages of one member (or of several, where Hermes made one of theirs)."""
    failed: int = 0                 # how often in a row one came to nothing, with nothing else to explain it
    rests: int = 0                  # how many answers it is still left out of; UNTIL_SENT: of all, until it is sent again
    told: bool = False              # somebody has read that it is


class State(NamedTuple):
    """What is known of a picture in a conversation. ``failed``, ``rests``, ``told``: as in :class:`Count`, for everybody."""
    taken: bool = False             # a request with it was answered
    failed: int = 0
    rests: int = 0
    told: bool = False
    of: Mapping[str, Count] = {}    # and for those who wrote, one or several

    def count(self, whose: Iterable[str]) -> Count:
        """For a message: what came of those of ``whose`` (see :attr:`Turn.whose`), and nothing of anybody else's."""
        all_ = [Count(*self[1:4]), *(self.of[who] for who in {*whose} & self.of.keys())]
        out = UNTIL_SENT if self.rests == UNTIL_SENT else max(one.rests for one in all_)
        return Count(sum(one.failed for one in all_), out, all(one.told for one in all_ if one.rests))

    def set(self, by: str, count: Count) -> "State":
        """``by``: empty for everybody."""
        others = {who: said for who, said in self.of.items() if who != by}
        return State(self.taken, *(count if not by else self[1:4]), others if not by or count == Count() else {**others, by: count})


def rests(failed: int) -> int:
    """How many answers a picture is left out of, after that which came to nothing with it: none the first time, then 1, 3, 7:
    as many as there have been since the first. One that is not the reason is back soon, and one that is costs less and less. It
    is whoever's messages come to nothing that goes without it, so nobody can bring that about for anybody else."""
    return 2 ** (failed - 1) - 1


def told(number: int) -> str:
    """What the member reads below the answer."""
    which, they, them = ("A picture", "it is", "it") if number == 1 else (f"{number} pictures", "they are", "them")
    return (f"({which} in this conversation could not be processed by the model, so {they} left out from now on, until somebody "
            f"sends {them} again. Everything else goes on as before.)")


def too_large(number: int) -> str:
    """The same where the model takes them smaller, and they could not be made so: too much memory, too much time, or a spoiled file."""
    which, they, again = ("A picture in this conversation is", "it is", "it again with fewer pixels") if number == 1 else (
        f"{number} pictures in this conversation are", "they are", "them again with fewer pixels")
    return (f"({which} too large for the model and could not be made smaller here, so {they} left out from now on. You can send "
            f"{again}. Everything else goes on as before.)")


def for_now(number: int, more: int = 0) -> str:
    """The same where they are there again without that. ``more``: after how many answers besides this one."""
    which = "a picture" if number == 1 else f"{number} pictures"
    after = "" if not more else ", and so is the next one to you" if more == 1 else f", and so are the next {more} to you"
    return f"(This answer is without {which} of this conversation, which the model could not be given just now{after}.)"


def _signed(keys: Iterable[str], signs: str = NEW + OLD + LEFT_OUT + BEGUN) -> set[str]:
    return {sign + key for key in keys for sign in signs}


class Turn:
    """The requests to the model for one message, one after the other."""

    def __init__(self, session: str) -> None:
        self.session = session
        self.said: Optional[Mapping[str, Any]] = None       # what the gateway says of it, once it has been asked
        self.by = ""                            # who wrote its message, as the gateway calls them
        self.whose = ("",)                      # that, and who wrote what goes along with it, as it came to nothing just before
        self.stuck = False                      # their turn before it failed for good with pictures in its last request
        self.hasty = False                      # or got its answer only without them
        self.came: set[str] = set()             # pictures that came with this message, as each model was sent them
        self.new: set[str] = set()              # those of them for which it says what becomes of them, and see _begin
        self.missing: set[str] = set()          # pictures the answer is without, and nobody has been told yet
        self.unseen = 0                         # and how many of the new ones Hermes took out before anybody asked
        self.out: set[str] = set()              # those left out of it by what was known before
        self.against: set[str] = set()          # those something in this turn has been held against
        self.without: set[str] = set()          # it got an answer only without these, and is not sent them again
        self.sent: list[str] = []               # the pictures of its last request, in their order
        self.sent_to = ""                       # and where that went
        self.began, self.thread = time.monotonic(), 0           # and the thread Hermes works in
        self.too_large: set[str] = set()        # those that could not be made smaller
        self.crowded: set[str] = set()          # and those for which others had the room, which says nothing about them
        self.also: dict[str, set[str]] = {}     # what one of them was called before: at another model, or before it was smaller
        self.answered = False                   # the last request has an answer
        self.failed_at: set[str] = set()        # the models a request failed with for good
        self.on_the_way: set[str] = set()       # what is written down of the request it is at
        self.call: Any = None                   # which request of the turn it is at
        self.again()

    def names(self, keys: Iterable[str]) -> set[str]:
        """These pictures, by every name they have had in this turn."""
        return {name for key in keys for name in self.also.get(key, set()) | {key}}

    def again(self) -> None:
        """What is known of the request it is at, as long as that has no answer."""
        self.failed: list[str] = []             # the pictures in it, the last time it was sent and failed
        self.error: Any = None                  # and the mark on why
        self.failures = 0                       # in a row
        self.remedies: set[str] = set()         # reasons for which Hermes has tried what it knows
        self.omitted = 0                        # pictures there was no room for
        self.about_it, self.heard_of_it = True, True        # can what it failed with be about a picture, and was it a word at all
        self.asked = False                      # and has Hermes asked about it: else nobody knows


class Pictures:
    """All methods may be called from several threads: each conversation has one of its own."""

    def __init__(self, home: Path, said: Callable[[], Mapping[str, Any]] = dict) -> None:
        """``said``: what the gateway says of the turn that asks. ``conversation``: its name there. ``room``: how many bytes of
        pictures all requests together may carry (None: nobody knows), as one that fails for good may be written down as it is.
        ``by``: who wrote the message of this turn, by a name that says nothing, or several with a space between. ``along``: the
        same of each turn that failed since the last answer, as Hermes puts their messages to this one. ``unanswered``: the turn
        before this one ended at its time limit, or with this Hermes: who wrote that one's. ``pictures``: how many came with the
        message of this turn. ``seconds``: how long a turn may take."""
        self.home, self.said, self.file = Path(home), said, Path(home).joinpath(*PLACE)
        self.attempts, self.others = _of_the_configuration(self.home)
        self._lock = threading.Lock()
        self._turns: dict[str, Turn] = {}
        self.memory = Memory(self.lost)
        self.apart = Apart(self.memory, unpacks)
        self._stuck: dict[tuple[str, str], dict[str, str]] = {}     # conversation, who: see Turn.stuck, and _against
        self._hasty: set[tuple[str, str]] = set()       # conversation, who: see Turn.hasty
        self._blind: set[str] = set()           # models and conversations for which Hermes may take pictures out by itself
        self._asked: list[Any] = []             # failures Hermes is being asked about
        self._carried = 0                       # bytes of pictures on their way to a provider
        self._known: dict[str, State] = {}
        self._takes: set[str] = set()           # models that have taken one, in whatever conversation
        self._on_the_way: dict[str, str] = {}   # what is blamed where nothing is heard of a request, after its sign: whose it is
        self._read()

    # ── what Hermes calls ────────────────────────────────────────────────────────────────────────────

    def request(self, request: Any = None, turn_id: str = "", session_id: str = "", **route: Any) -> Optional[dict[str, Any]]:
        with self._lock:
            turn = self._turn(turn_id, session_id)
            begins = turn.said is None
        if begins:
            turn.said = self.said()
            still = turn.said.get("still")
            self.memory.begins(turn, still if callable(still) else lambda: True)
        where = _where(route, turn.said)
        found = list(_pictures(request, where))
        with self._lock:
            before = self._now()
            if begins:
                self._begin(turn, found, where)
            self._called(turn, [picture.key for picture in found], where)
            came = self._new(turn, found) - turn.came           # another model, or made smaller: under another name
            turn.came |= came
            # Not one whose sender has not heard of it yet (_begin), and none in a message of several: it may be another's text.
            if len(turn.by.split()) < 2:
                turn.new |= {key for key in came if self._on_the_way.get(NEW + key, turn.by) == turn.by}
            for key in came:                                    # somebody sends it again: it is tried again
                if key in self._known and any(one.rests for one in (self._known[key], *self._known[key].of.values())):
                    self._clear(key)
            notes = {}
            for picture in found:
                count = self._state(picture.key).count(turn.whose)
                if count.rests:
                    turn.out.add(picture.key)
                    if not count.told:
                        turn.missing.add(picture.key)
                if count.rests or picture.key in turn.without:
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

    def execution(self, request: Any = None, next_call: Any = None, **asked: Any) -> Any:
        failed, size = None, weight(request)
        with self._lock:
            turn = self._turn(str(asked.get("turn_id") or ""), str(asked.get("session_id") or ""))
        self.memory.begins(turn)
        try:
            return self._execution(turn, request, next_call, **asked)
        except Exception as exc:
            failed = ran_out(exc)
            raise
        finally:
            try:
                tidy()
            except MemoryError as exc:
                failed = failed or exc
            self.memory.sent(turn, failed, size)
            del failed                          # it can hold this very call

    def _execution(self, turn: Turn, request: Any, next_call: Any, api_call_count: Any = None, **route: Any) -> Any:
        where = _where(route, turn.said or {})
        carried = [(picture.key, len(picture.data)) for picture in _pictures(request, where)]       # and no copy of them
        keys, size = [key for key, _ in carried], sum(length for _, length in carried)
        with self._lock:
            if turn.call != api_call_count:
                turn.call = api_call_count
                turn.again()
            before = self._now()
            turn.answered = False
            turn.on_the_way = _signed(turn.out, LEFT_OUT) | {
                (NEW if key in turn.new else OLD) + key for key in self._blamed(turn, keys)}
            self._on_the_way.update(dict.fromkeys(turn.on_the_way, turn.by))
            self._keep(before)
            self._carried += size
        try:
            answer = next_call(request)
        except Exception as exc:
            error = exc.__cause__ or exc        # Hermes puts what the provider said into one of its own
            if not isinstance(error, InterruptedError):             # that is the member, who stopped it, or the time limit
                with self._lock:
                    _of_no_blindness(error, not keys or _where(route, {}) in self._takes, request)
                    self._failed(turn, keys, error, where)
            del error                           # it holds this very call, and with that the request
            raise
        finally:
            cut(next_call)                      # and not where it was not used: then Hermes goes on by itself
            with self._lock:
                self._carried -= size
        with self._lock:
            before = self._now()
            self._came(turn, keys)
            self._answered(turn, keys, answer, where)
            if keys and turn.answered:
                self._takes.add(_where(route, {}))
            self._keep(before)
        return answer

    def heard(self, turn_id: str = "", iteration: Any = None, **_: Any) -> None:
        """The model has begun to write. How long it goes on is up to what it was asked, not to a picture that it takes."""
        with self._lock:
            turn = self._turns.get(turn_id)
            if turn is None or not turn.on_the_way or iteration != turn.call:
                return
            before = self._now()
            self._heard_of(turn.on_the_way, turn.by)
            self._on_the_way.update({(BEGUN if sign[0] == NEW else OLD) + sign[1:]: turn.by for sign in turn.on_the_way
                                     if sign[0] in NEW + OLD and not self._state(sign[1:]).taken})
            turn.on_the_way = set()
            self._keep(before)

    def classify(self, error: Any = None, status_code: Any = None, **about: Any) -> Optional[dict[str, Any]]:
        with self._lock:
            mark = getattr(error, MARK, None)
            turn = next((t for t in self._turns.values() if t.error is mark), None) if mark is not None else None
            if turn is None or not turn.failed or any(asked is error for asked in self._asked):
                return None
        reason, retryable = self._hermes_says(error, about)
        with self._lock:
            a_word = isinstance(status_code, int)
            passing = retryable and (not a_word or status_code >= 500 or status_code in PASSING)
            turn.about_it, turn.heard_of_it, turn.asked = not passing and reason in ABOUT_IT, a_word or not passing, True
            turn.thread = threading.get_ident()
            if self._knows(turn, reason, passing) and (reason not in SMALLER or self.apart.there):
                return None
            if reason in SMALLER and not self.apart.there:
                turn.too_large |= set(turn.failed)
            number = len(turn.failed)
        logger.info("ctx_discord_policy: a request with %d pictures failed (%s); it is sent once more without them", number,
                    status_code or type(error).__name__)
        return {"reason": "image_corrupt"}

    def _knows(self, turn: Turn, reason: str, passing: bool) -> bool:
        """Whether Hermes gets to do what it knows about a failure."""
        if turn.stuck:
            return False
        if reason == "image_too_large" and self.apart.there and reason not in turn.remedies:
            turn.remedies.add(reason)           # what comes of it is said of each picture by itself, however often that was
            return True
        doubted = turn.hasty or any(self._state(key).count(turn.whose).failed for key in turn.failed)
        if passing and turn.failures < self.attempts and not doubted:
            return True
        if not passing and reason not in GIVES_UP and reason not in turn.remedies and not doubted:
            turn.remedies.add(reason)
            return True
        return len(turn.failed_at) <= self.others and reason not in TOO_LONG        # another model is asked, and may take them

    def smaller(self, *asked: Any, **how: Any) -> bool:
        """In the place of Hermes' own function (:meth:`.smaller.Apart.take_over`). Whether there is anything to be sent now: a picture
        that looks different, or one less. Whatever goes wrong here ends no turn, as where Hermes asks in another way than the plugin
        knows: the next request is without the pictures that are still as they were."""
        with self._lock:
            turn = next((turn for turn in self._turns.values() if turn.failed and turn.thread == threading.get_ident()), None)
        try:
            return self._smaller(turn, *asked, **how)
        except Exception as exc:  # noqa: BLE001
            logger.error("ctx_discord_policy: pictures could not be made smaller; the request goes without them", exc_info=True)
            if turn:
                with self._lock:
                    turn.without |= set(turn.failed)
                    (turn.crowded if ran_out(exc) else turn.too_large).update(turn.failed)
            return bool(turn)

    def _smaller(self, turn: Optional[Turn], api_messages: list[Any], **how: Any) -> bool:
        """The pictures of the request that was just refused, each made smaller by itself. One that cannot be is not in the next request,
        nor in any other of this turn. Where all are as they should be and refused all the same, none is, unless there is another
        model to be asked."""
        with self._lock:
            sent, asked = (turn.sent, set(turn.failed)) if turn else ([], set())
        found = list(_pictures({"messages": api_messages}, ""))
        known = len(sent) == len(found)                 # which of them is which
        said = turn.said or {} if turn else self.said()
        over, until = self._half_of_the_time(said, turn.began if turn else time.monotonic())
        at = [number for number in range(len(found)) if not known or sent[number] in asked]
        changed = False
        for left, number in zip(range(len(at), 0, -1), at):
            picture = found[number]
            if _ELSEWHERE.match(picture.data):          # its provider fetches that one by itself
                continue
            done = self.apart.smaller(picture.part, picture.data, how, over, (until - time.monotonic()) / left)
            if over():
                if turn:
                    turn.failed = []                    # that says nothing about them
                return False
            if done.made is not None:
                picture.message["content"] = [done.made if part is picture.part else part for part in picture.message["content"]]
                changed = True
            elif done.failed and turn:
                with self._lock:
                    keys = {sent[number]} if known else asked
                    turn.without |= keys
                    (turn.crowded if done.crowded else turn.too_large).update(keys)
                changed = True
        if turn and not changed and not self.others:
            turn.without |= asked
        return changed or bool(turn and not self.others)

    def as_png(self, *asked: Any, **how: Any) -> Optional[bytes]:
        """The same for one that Hermes writes as a PNG on its way in, before there is a request. None: it does not go along."""
        try:
            over, until = self._half_of_the_time(self.said(), time.monotonic())
            return self.apart.as_png(*asked, over, until - time.monotonic(), **how)
        except Exception:  # noqa: BLE001
            logger.error("ctx_discord_policy: a picture could not be made a PNG; it does not go along", exc_info=True)
            return None

    @staticmethod
    def _half_of_the_time(said: Mapping[str, Any], began: float) -> tuple[Callable[[], bool], float]:
        """Whether nobody waits for a turn any more, and until when it can be about its pictures: half of what is left of it, as
        there is an answer to be written after that."""
        still, seconds, now = said.get("still"), said.get("seconds"), time.monotonic()
        left = max(0.0, began + seconds - now) if isinstance(seconds, (int, float)) else math.inf

        def over() -> bool:
            return callable(still) and not is_so(still)
        return over, now + left / 2

    def answer(self, response_text: Any = None, turn_id: str = "", **_: Any) -> Optional[str]:
        with self._lock:
            turn = self._turns.get(turn_id)
            if turn is None or not turn.answered or not isinstance(response_text, str) or not response_text.strip():
                return None                     # without an answer to the last request it is a word of Hermes' own
            before = self._now()
            for key in turn.out - turn.against:
                self._each(key, turn.whose, lambda one: one._replace(rests=one.rests - (one.rests > 0)))
            counts = [self._state(key).count(turn.whose) for key in turn.missing]
            for key in turn.names(turn.missing):        # also as it was before it was smaller: that is how it comes next time
                self._each(key, turn.whose, lambda one: one._replace(told=True))
            large = sum(count.rests == UNTIL_SENT for key, count in zip(turn.missing, counts) if key in turn.too_large)
            number = sum(count.rests == UNTIL_SENT for count in counts) - large
            others = [count.rests for count in counts if count.rests != UNTIL_SENT] + [0] * turn.unseen
            turn.missing, turn.out, turn.unseen = set(), set(), 0
            self._keep(before)
        said = [told(number)] * bool(number) + [too_large(large)] * bool(large) + [for_now(others.count(more), more) for more in sorted(set(others))]
        return "\n\n".join([response_text, *said]) if said else None

    def end(self, turn_id: str = "", **_: Any) -> None:
        with self._lock:
            turn = self._turns.pop(turn_id, None)
            self._over(turn)
        if turn is not None:
            self.memory.ends(turn)

    def lost(self) -> None:
        """This Hermes ends in the middle of what it is at, for want of memory. What is on its way did not bring that about by
        itself: where the next turn hears that this one got no answer, that takes no picture out for good."""
        if self._lock.acquire(blocking=False):          # else this very thread may have it
            before = self._now()
            self._on_the_way = {(BEGUN if sign[0] == NEW else sign[0]) + sign[1:]: by for sign, by in self._on_the_way.items()}
            self._keep(before)
            self._lock.release()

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
                self._over(before := self._turns.pop(name))
                self.memory.forget(before)
            self._turns[turn_id] = Turn(session)
        return self._turns[turn_id]

    def _now(self) -> tuple[dict[str, State], dict[str, str]]:
        return dict(self._known), dict(self._on_the_way)

    def _state(self, key: str) -> State:
        return self._known.get(key, State())

    def _each(self, key: str, whose: Iterable[str], change: Callable[[Count], Count]) -> None:
        """What a picture is left out of an answer for: for everybody's messages, and for those of ``whose``."""
        for who in ["", *({*whose} & self._state(key).of.keys())]:
            state = self._state(key)
            count = state.of.get(who, Count(*state[1:4]))
            if count.rests:
                self._known[key] = state.set(who, change(count))

    def _heard_of(self, signed: Iterable[str], by: Optional[str] = None) -> None:
        """Nobody waits any more to hear something of these; ``by``: of one member's."""
        for sign in signed:
            if by is None or self._on_the_way.get(sign) == by:
                self._on_the_way.pop(sign, None)

    def _came(self, turn: Turn, keys: Iterable[str]) -> None:
        """There is an answer to the request with these, or a word from the provider: none is on its way any more. Hermes tells what
        the model wrote in a thread of its own, and that can be later than this: then :meth:`heard` has nothing to enter."""
        self._heard_of(_signed(keys) | turn.on_the_way, turn.by)
        turn.on_the_way = set()

    def _over(self, turn: Optional[Turn]) -> None:
        if turn is None:
            return
        whose = turn.session, turn.by
        (self._hasty.add if turn.without - turn.crowded - turn.too_large else self._hasty.discard)(whose)
        self._stuck.pop(whose, None)
        if turn.failed:                         # Hermes has given up, with these in its last request
            before, against = self._now(), self._against(turn, self._blamed(turn, turn.failed) - turn.against)
            known = turn.asked and turn.about_it        # as with one it cannot make any smaller
            self._hold_against(against if known else {}, turn.whose)
            self._stuck[whose] = {} if known else against
            self._keep(before)

    def _begin(self, turn: Turn, found: "list[_Picture]", where: str) -> None:
        """The first request of a turn: what the turn before it says about the pictures."""
        said = turn.said or {}
        turn.by, along = str(said.get("by") or ""), tuple(map(str, said.get("along") or ()))
        turn.whose = (turn.by, *along)
        turn.stuck, turn.hasty = (turn.session, turn.by) in self._stuck, (turn.session, turn.by) in self._hasty
        came = said.get("pictures")
        turn.unseen = came if isinstance(came, int) and not found and where in self._blind else 0
        old = {picture.key for picture in found}
        # A picture whose sender stopped the turn it came with: nobody knows yet whether it is taken. It is new in that one's next.
        stopped = {key: self._on_the_way[NEW + key] for key in old if NEW + key in self._on_the_way}
        before = said.get("unanswered")
        if before:
            by = before if isinstance(before, str) else ""
            whose_ = by, *along[:along.index(by) if by in along else 0]
            new, others, without, begun = ({key for key in old if self._on_the_way.get(sign + key) == by}
                                           for sign in (NEW, OLD, LEFT_OUT, BEGUN))
            stopped = {key: whose for key, whose in stopped.items() if whose != by}
            if new or others or begun:
                self._hold_against({key: by if key in others or self._state(key).taken else ""
                                    for key in new | begun | others}, whose_, new)
            elif (stuck := self._stuck.get((turn.session, by))) is not None and (not stuck or stuck.keys() & old):
                # It was heard, and tried again until the time limit.
                self._hold_against({key: whose for key, whose in stuck.items() if key in old}, whose_)
            else:                                   # it had gone without these, and nothing was heard all the same
                for key in without:
                    count = self._state(key).count(whose_)
                    if count.rests > 0 or count.rests and not count.told:
                        self._clear(key, whose_)
                        if not self._state(key).taken:
                            stopped[key] = by
        self._heard_of(_signed(old))
        turn.new |= {key for key, whose in stopped.items() if whose == turn.by}
        self._on_the_way.update({NEW + key: whose for key, whose in stopped.items() if whose != turn.by})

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
        never = {key for key in keys if not self._state(key).taken}
        return never & turn.new or never or set(keys)

    def _against(self, turn: Turn, keys: Iterable[str]) -> dict[str, str]:
        """For whose messages a turn is held against each of these. One that came with it and was never taken before: for
        everybody's, as whoever sent it wrote the text as well. Any other: for those of whoever wrote this one."""
        return {key: "" if key in turn.new and not self._state(key).taken else turn.by for key in keys}

    def _called(self, turn: Turn, keys: list[str], where: str) -> None:
        """The same request again, with pictures that look different or for another model: which of them is which."""
        if len(keys) == len(turn.sent):
            for before, now in zip(turn.sent, keys):
                if before != now:
                    turn.also[now] = turn.also.get(before, set()) | {before}
                    if where == turn.sent_to and before in self._known:         # made smaller: what is known of it is still so
                        self._known.setdefault(now, self._known[before])
        turn.sent, turn.sent_to = keys, where

    def _hold_against(self, keys: Mapping[str, str], whose: Iterable[str], for_good: Iterable[str] = ()) -> None:
        """A request with these came to nothing: see :meth:`_against`. ``whose``: of the turn it was in. ``for_good``: those of them
        that are out with that, where they were never taken before."""
        for key, by in keys.items():
            state, failed = self._state(key), self._state(key).count(whose).failed + 1
            if key in for_good and not state.taken:
                self._known[key] = state.set("", Count(failed, UNTIL_SENT))
            else:
                own = state.failed if not by else state.of.get(by, Count()).failed
                self._known[key] = state.set(by, Count(own + 1, rests(failed)))

    def _clear(self, key: str, whose: Optional[Iterable[str]] = None) -> None:
        """Nothing is held against it any more; ``whose``: for the messages of these."""
        state = self._known.pop(key, State())
        state = State(state.taken, of={} if whose is None else {
            who: count for who, count in state.of.items() if who not in {*whose}})
        if state != State():
            self._known[key] = state

    def _fewer(self, turn: Turn, keys: list[str]) -> bool:
        """Whether this request has gone without pictures that were in it when it failed. As many, and some look different:
        Hermes has made them smaller."""
        return len(keys) + turn.omitted < len(turn.failed)

    def _failed(self, turn: Turn, keys: list[str], error: BaseException, where: str) -> None:
        before = self._now()
        if self._fewer(turn, keys):             # without them it fails as well: it was not the pictures
            self._heard_of(_signed(turn.failed), turn.by)
            self._blind.add(where)
            turn.missing |= set(turn.failed) - turn.names(keys)
        if isinstance(getattr(error, "status_code", None), int):    # that is a word from the provider
            self._came(turn, keys)
        self._keep(before)
        turn.failed, turn.error, turn.failures = keys, object(), turn.failures + 1
        turn.failed_at.add(where)
        with contextlib.suppress(AttributeError, TypeError):    # one that takes none is Hermes' alone
            setattr(error, MARK, turn.error)

    def _answered(self, turn: Turn, keys: list[str], answer: Any, where: str) -> None:
        fewer, failed, about_it, heard_of_it = self._fewer(turn, keys), set(turn.failed), turn.about_it, turn.heard_of_it
        smaller = failed if len(keys) >= len(turn.failed) else failed & turn.names(keys)       # what they were before is the same picture
        turn.again()
        if ends := _is_none(answer):
            return self._came_to_nothing(turn, keys, answer, ends in DECLINED)
        turn.answered = True
        gone = (failed | turn.too_large - turn.against) - turn.names(keys) if fewer else set()
        blamed = self._blamed(turn, gone - turn.crowded)
        self._heard_of(_signed(smaller.union(keys)))
        for key in smaller.union(keys):
            self._clear(key, turn.whose)
            self._known[key] = self._state(key)._replace(taken=True)
        turn.missing = turn.missing - set(keys) | gone
        if not fewer:
            return
        self._blind.add(where)                  # it may have been Hermes that took them out, and then it goes on doing so
        blamed = {also for key in blamed for also in turn.also.get(key, set()) | {key}} - turn.against
        turn.without |= gone
        if not gone - turn.crowded:
            return
        if heard_of_it and not about_it:
            blamed = {key for key in blamed if not self._state(key).taken}
        self._hold_against(self._against(turn, blamed), turn.whose, blamed & turn.new if about_it else ())
        turn.against |= blamed
        logger.warning("ctx_discord_policy: a request with %d pictures was answered only without them; the next ones of whoever "
                       "wrote go without %d of them", len(gone), sum(self._state(key).count(turn.whose).rests != 0 for key in gone))

    def _came_to_nothing(self, turn: Turn, keys: list[str], answer: Any, declined: bool) -> None:
        """There is an answer, and nothing in it. One that was taken before is not blamed twice for the same message, as Hermes
        asks again by itself."""
        blamed = {key for key in self._blamed(turn, keys)
                  if key not in turn.against or not self._state(key).taken}
        new = blamed & turn.new if declined else set()
        self._hold_against(self._against(turn, blamed), turn.whose, new)
        turn.against |= blamed
        out = {key for key in new if self._known[key].rests == UNTIL_SENT}
        if out and not self.others and _said_instead(answer, told(len(out))):
            self._known.update({key: self._known[key]._replace(told=True) for key in out})
            turn.answered = True

    def _read(self) -> None:
        try:
            said = json.loads(self.file.read_text(encoding="utf-8"))
            self._known = {str(key): State(taken is True, int(failed), int(rests_), knows is True, {
                str(who): Count(int(count[0]), int(count[1]), count[2] is True) for who, count in of.items()})
                for key, (taken, failed, rests_, knows, of) in said["known"].items()}
            self._on_the_way = {str(sign): str(by) for sign, by in said["on_the_way"].items()}
            self._takes = set(map(str, said["takes"]))
        except FileNotFoundError:
            pass
        except (OSError, ValueError, AttributeError, TypeError, KeyError):
            logger.warning("ctx_discord_policy: which pictures were not accepted cannot be read", exc_info=True)

    def _keep(self, before: tuple[dict[str, State], dict[str, str]]) -> None:
        """Written down where it changed. Where that fails, a Hermes that starts later finds out again."""
        if before == (self._known, self._on_the_way):
            return
        fresh = self.file.with_name(f"{self.file.name}.new")
        try:
            self.file.parent.mkdir(parents=True, exist_ok=True)
            fresh.write_text(json.dumps({
                "known": self._known, "on_the_way": self._on_the_way, "takes": sorted(self._takes)}), encoding="utf-8")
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


def _words(request: Any) -> str:
    """All that is text in it."""
    contents = [message.get("content") for message in _messages(request)]
    return "\n".join([content for content in contents if isinstance(content, str)] + [
        part["text"] for content in contents if isinstance(content, list) for part in content
        if isinstance(part, dict) and isinstance(part.get("text"), str)])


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


def _of_no_blindness(error: BaseException, takes: bool, request: Any) -> None:
    """A model that has taken a picture takes pictures, and of a request without any nobody can say that it takes none (``takes``).
    Hermes sends one none any more, for as long as it has the conversation in mind, once a refusal reads as if it took none; and
    that can be the provider saying back what somebody wrote."""
    try:
        from agent.message_sanitization import _looks_like_image_content_rejection as reads_so

        said = str(getattr(error, "body", None) or getattr(error, "message", None) or error)
        if reads_so(said) and (takes or reads_so(_words(request))):
            logger.warning("ctx_discord_policy: the provider refused a request as if the model took no pictures; it has taken one "
                           "before, or there was none, or somebody wrote so. Hermes gets to read no more than that it was "
                           "refused. What the provider said: %s", said)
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
    here.apart.take_over(here.smaller, here.as_png)
    logging.getLogger().addHandler(here.memory)
    ctx.register_middleware("llm_request", here.request)
    ctx.register_middleware("llm_execution", here.execution)
    ctx.register_hook("on_stream_delta", here.heard)
    ctx.register_hook("transform_api_error_classification", here.classify)
    ctx.register_hook("transform_llm_output", here.answer)
    ctx.register_hook("on_session_end", here.end)
    return here
