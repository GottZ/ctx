"""A picture the model's provider does not take, inside of the second Hermes: it is left out, and the conversation goes on.

Hermes keeps a picture with its conversation and sends it along with every message that follows. So one that the provider
refuses made every later message fail as well, and Hermes 0.23 and 1.0 wrote each of these requests down, picture and all.
This file is the second one of the plugin that :mod:`.history_tool` is (:mod:`dsp.second.history` puts both there), and like that
one it imports nothing of the plugin. Hermes asks it at four places:

* before a request goes out (:meth:`Pictures.request`): a picture that is out is taken from it, and the model reads that instead;
* around the request (:meth:`Pictures.execution`): what came of it;
* when it failed (:meth:`Pictures.classify`): one with pictures in it that would fail for good is sent once more without any, as
  Hermes does by itself for a picture it knows to be broken. Where that gets an answer, it was the pictures, and they are out;
  where that fails too, it was not. No list of what providers say is needed for it. First comes what Hermes knows to do about
  a failure: make pictures smaller, wait and try again, ask another model. Should it have given up on a request with pictures
  all the same, the first failure in the next turn is enough;
* when the answer is there (:meth:`Pictures.answer`): whoever wrote reads below it that a picture was left out.

Blamed are the pictures that came with the message; those that were there before only where there is no new one. And twice
where it can have been something else as well: trouble that passes, or an answer that is none; the second time the one that was
there the first time as well. A provider that keeps silent
until the time limit ends the turn, or this Hermes with it: the gateway says so with the next message (``silent``), and what was
on its way then is out. That is why a request's pictures are written down before it goes out. Somebody who sends such a one
again has it tried again; one that was refused is not. All of it is known by a hash of the picture, the conversation and the
model: another conversation or another model gets it anyway. Hermes' own copy of the conversation is not touched."""

from __future__ import annotations

import hashlib
import json
import logging
import os
import threading
from pathlib import Path
from typing import Any, Callable, Iterator, Mapping, Optional

logger = logging.getLogger("ctx_discord_policy")

PLACE = ("plugin-data", "ctx_discord_policy", "pictures.json")          # below Hermes' home
ATTEMPTS = 3                        # how often Hermes sends a request unless it is told otherwise (agent.api_max_retries)
PASSING = (408, 409, 425, 429)      # and every 5xx, and no status at all: it may be over with the next attempt
# What Hermes knows nothing to do about, as it calls it (``agent/error_classifier.py:FailoverReason``). For every other failure
# it has a remedy of its own that it tries once in a request, as it makes a picture smaller for ``image_too_large``.
GIVES_UP = frozenset((
    "format_error", "unknown", "image_corrupt", "context_overflow", "payload_too_large", "content_policy_blocked",
    "guardrail_blocked", "data_policy_denied", "provider_policy_blocked", "upstream_blocked", "region_blocked", "auth",
    "auth_permanent", "billing", "model_not_found", "model_entitlement"))
DECLINED = ("content_filter", "refusal", "content_filtered", "guardrail_intervened")   # how an answer ends that is none
CUT_OFF = "partial-stream-stub"     # what Hermes calls an answer that broke off in the middle (``PARTIAL_STREAM_STUB_ID``)

OUT = "[A picture was here. The provider of the model did not accept it, so it is left out.]"
WITHOUT = "[The provider of the model did not accept this request with the pictures in it. You are asked without them.]"
NO_ROOM = "[A picture was here. There is no room to send it along at the moment.]"

# What is known of a picture that is not simply good: a request with it came to nothing, for which there can be another
# reason; out, as nothing was heard; out, as it was refused.
DOUBT, SILENT, REFUSED = "doubt", "silent", "refused"


def told(number: int) -> str:
    """What the member reads below the answer."""
    which, they = ("A picture", "it is") if number == 1 else (f"{number} pictures", "they are")
    return (f"({which} in this conversation could not be processed by the model, so {they} left out from now on. Everything else "
            "goes on as before.)")


def for_now(number: int) -> str:
    """The same where the next message has them again."""
    return (f"(The model could not be reached with the {'picture' if number == 1 else f'{number} pictures'} of this conversation "
            "just now, so this answer is without.)")


class Turn:
    """The requests to the model for one message, one after the other."""

    def __init__(self, session: str, suspect: bool) -> None:
        self.session = session
        self.suspect = suspect                  # the turn before it failed for good with pictures in its last request
        self.said: Optional[Mapping[str, Any]] = None       # what the gateway says of it, once it has been asked
        self.new: set[str] = set()              # pictures that came with this message, as each model was sent them
        self.tell: set[str] = set()             # what the member has to be told of
        self.unseen = 0                         # and how many of its pictures Hermes took out before anybody asked
        self.spared = 0                         # and how many were left out for this answer only
        self.struck = False                     # an answer that is none has been held against those there were before
        self.failed_at: set[str] = set()        # the models a request failed with for good
        self.call: Any = None                   # which request of the turn it is at
        self.again()

    def again(self) -> None:
        """What is known of the request it is at, as long as that has no answer."""
        self.failed: list[str] = []             # the pictures in it, the last time it was sent and failed
        self.error: Any = None                  # and why
        self.failures = 0                       # in a row
        self.remedies: set[str] = set()         # reasons for which Hermes has tried what it knows
        self.omitted = 0                        # pictures there was no room for
        self.passing = False                    # it goes without pictures after something that may have passed


class Pictures:
    """All methods may be called from several threads: each conversation has one of its own."""

    def __init__(self, home: Path, said: Callable[[], Mapping[str, Any]] = dict) -> None:
        """``said``: what the gateway says of the turn that asks. ``conversation``: its name there. ``room``: how many bytes of
        pictures all requests together may carry (None: nobody knows), as one that fails for good may be written down as it is.
        ``silent``: the turn before this one ended without a word from the provider. ``pictures``: how many came with the
        message of this turn."""
        self.home, self.said, self.file = Path(home), said, Path(home).joinpath(*PLACE)
        self.attempts, self.others = _of_the_configuration(self.home)
        self._lock = threading.Lock()
        self._turns: dict[str, Turn] = {}
        self._suspect: set[str] = set()         # conversations: see Turn.suspect
        self._blind: set[str] = set()           # models and conversations for which Hermes may take pictures out by itself
        self._asked: list[Any] = []             # failures Hermes is being asked about
        self._carried = 0                       # bytes of pictures on their way to a provider
        self._known: dict[str, tuple[str, bool]] = {}       # see DOUBT, and whether somebody was told that it is out
        self._on_the_way: set[str] = set()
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
            new = self._new(turn, found) - turn.new             # another model, or made smaller: under another name
            turn.new |= new
            for key in new:
                if self._known.get(key, ("",))[0] == SILENT:
                    del self._known[key]
            notes = {}
            for picture in found:
                state, somebody_knows = self._known.get(picture.key, ("", False))
                if state in (SILENT, REFUSED):
                    notes[id(picture.part)] = OUT
                    if not somebody_knows or picture.key in new:
                        turn.tell.add(picture.key)
            # Newest first: the one somebody has just sent is what the message is about.
            room = turn.said.get("room")
            left, turn.omitted = room - self._carried if isinstance(room, int) else None, 0
            for picture in reversed(found):
                if left is not None and id(picture.part) not in notes:
                    left -= len(picture.data)
                    if left < 0:
                        notes[id(picture.part)] = NO_ROOM
                        turn.omitted += 1
            self._keep(before)
            without = not found and (turn.failed or begins and turn.unseen)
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
            self._on_the_way.update(turn.new & set(keys) or keys)
            self._keep(before)
            self._carried += size
        try:
            answer = next_call(request)
        except Exception as exc:
            error = exc.__cause__ or exc        # Hermes puts what the provider said into one of its own
            if not isinstance(error, InterruptedError):             # that is the member, who stopped it
                with self._lock:
                    self._failed(turn, keys, error, where)
            raise
        finally:
            with self._lock:
                self._carried -= size
        with self._lock:
            before = dict(self._known), set(self._on_the_way)
            self._on_the_way.difference_update(keys)
            self._answered(turn, keys, answer, where)
            self._keep(before)
        return answer

    def classify(self, error: Any = None, status_code: Any = None, **about: Any) -> Optional[dict[str, Any]]:
        with self._lock:
            turn = next((t for t in self._turns.values() if t.error is error), None) if error is not None else None
            if turn is None or not turn.failed or any(asked is error for asked in self._asked):
                return None
        reason, retryable = self._hermes_says(error, about)
        with self._lock:
            passing = retryable and (not isinstance(status_code, int) or status_code >= 500 or status_code in PASSING)
            if not turn.suspect:
                if passing and turn.failures < self.attempts:
                    return None
                if not passing and reason not in GIVES_UP and reason not in turn.remedies:
                    turn.remedies.add(reason)
                    return None
                if len(turn.failed_at) <= self.others:
                    return None                 # another model is asked, and may take them
            turn.passing, number = passing, len(turn.failed)
        logger.info("ctx_discord_policy: a request with %d pictures failed (%s); it is sent once more without them", number,
                    status_code or type(error).__name__)
        return {"reason": "image_corrupt"}

    def answer(self, response_text: Any = None, turn_id: str = "", **_: Any) -> Optional[str]:
        with self._lock:
            turn = self._turns.get(turn_id)
            if turn is None or not isinstance(response_text, str) or not response_text.strip():
                return None
            number, spared = len(turn.tell) + turn.unseen, turn.spared
            before = dict(self._known), set(self._on_the_way)
            self._known.update({key: (self._known[key][0], True) for key in turn.tell if key in self._known})
            turn.tell, turn.unseen, turn.spared = set(), 0, 0
            self._keep(before)
        said = [told(number)] * bool(number) + [for_now(spared)] * bool(spared)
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
            self._turns[turn_id] = Turn(session, session in self._suspect)
        return self._turns[turn_id]

    def _over(self, turn: Optional[Turn]) -> None:
        if turn is not None:
            (self._suspect.add if turn.failed else self._suspect.discard)(turn.session)

    def _begin(self, turn: Turn, found: "list[_Picture]", where: str) -> None:
        """The first request of a turn: what the turn before it says about the pictures."""
        said = turn.said or {}
        came = said.get("pictures")
        turn.unseen = came if isinstance(came, int) and not found and where in self._blind else 0
        old = {picture.key for picture in found}
        lost = old & self._on_the_way
        self._on_the_way -= old
        if said.get("silent") and lost:
            self._known.update(dict.fromkeys(lost, (SILENT, False)))
        elif said.get("silent"):                # it had gone without these, and nothing was heard all the same
            for key in old & self._known.keys():
                if self._known[key] == (SILENT, False):
                    del self._known[key]

    @staticmethod
    def _new(turn: Turn, found: "list[_Picture]") -> set[str]:
        """Those of a request that came with the message. The gateway has counted them, as Hermes joins a message to the one
        before it where that got no answer."""
        came = (turn.said or {}).get("pictures")
        if isinstance(came, int):
            return {picture.key for picture in found[max(0, len(found) - came):]} if came else set()
        return {picture.key for picture in found if picture.newest}

    def _fewer(self, turn: Turn, keys: list[str]) -> bool:
        """Whether this request has gone without pictures that were in it when it failed. As many, and some look different:
        Hermes has made them smaller."""
        return len(keys) + turn.omitted < len(turn.failed)

    def _failed(self, turn: Turn, keys: list[str], error: BaseException, where: str) -> None:
        before = dict(self._known), set(self._on_the_way)
        if self._fewer(turn, keys):             # without them it fails as well: it was not the pictures
            self._on_the_way.difference_update(turn.failed)
        if isinstance(getattr(error, "status_code", None), int):    # that is a word from the provider
            self._on_the_way.difference_update(keys)
        self._keep(before)
        turn.failed, turn.error, turn.failures = keys, error, turn.failures + 1
        turn.failed_at.add(where)

    def _answered(self, turn: Turn, keys: list[str], answer: Any, where: str) -> None:
        fewer, failed, passing = self._fewer(turn, keys), set(turn.failed), turn.passing
        turn.again()
        if ends := _is_none(answer):
            self._came_to_nothing(turn, set(keys), ends in DECLINED)
            if (new := turn.new & set(keys)) and not self.others and _said_instead(answer, told(len(new))):
                self._known.update(dict.fromkeys(new, (SILENT, True)))
            return
        for key in keys if fewer else failed.union(keys):
            self._known.pop(key, None)
        if not fewer:
            return
        gone = failed - set(keys)
        doubted = {key for key in gone if self._known.get(key, ("",))[0] == DOUBT}
        gone = passing and doubted or gone & turn.new or gone
        self._blind.add(where)                  # it may have been Hermes that took them out, and then it goes on doing so
        if passing and not doubted:
            self._known.update(dict.fromkeys(gone, (DOUBT, False)))
            turn.spared = len(gone)
            return
        self._known.update(dict.fromkeys(gone, (REFUSED, False)))
        turn.tell |= gone
        logger.warning("ctx_discord_policy: the provider of the model did not accept %d pictures of a conversation; they are left "
                       "out from now on", len(gone))

    def _came_to_nothing(self, turn: Turn, keys: set[str], declined: bool) -> None:
        """There is an answer, and nothing in it. Of a message with new pictures the provider's filter means these; else it takes
        two: in one turn for those that came with it, in two turns for the others."""
        new = turn.new & keys
        if not new and turn.struck:
            return
        turn.struck = True
        for key in new or keys:
            twice = self._known.get(key, ("",))[0] == DOUBT
            self._known[key] = (SILENT if twice or new and declined else DOUBT), False

    def _read(self) -> None:
        try:
            said = json.loads(self.file.read_text(encoding="utf-8"))
            self._known = {str(key): (str(state), knows is True) for key, (state, knows) in said["known"].items()}
            self._on_the_way = set(map(str, said["on_the_way"]))
        except FileNotFoundError:
            pass
        except (OSError, ValueError, AttributeError, TypeError, KeyError):
            logger.warning("ctx_discord_policy: which pictures were not accepted cannot be read", exc_info=True)

    def _keep(self, before: tuple[dict[str, tuple[str, bool]], set[str]]) -> None:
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

    if of(answer, "id") == CUT_OFF:
        return CUT_OFF
    choices = of(answer, "choices")
    first = choices[0] if isinstance(choices, (list, tuple)) and choices else None
    for ends in (of(answer, "stop_reason"), of(answer, "stopReason"), of(first, "finish_reason")):
        if ends in DECLINED:
            return str(ends)
    said = of(first, "message")
    return "empty" if said is not None and not any(
        of(said, name) for name in ("content", "tool_calls", "reasoning_content", "reasoning")) else ""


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
    ctx.register_hook("transform_api_error_classification", here.classify)
    ctx.register_hook("transform_llm_output", here.answer)
    ctx.register_hook("on_session_end", here.end)
    return here
