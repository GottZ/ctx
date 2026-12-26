"""A picture the model's provider does not take, inside of the second Hermes: it is left out, and the conversation goes on.

Hermes keeps a picture with its conversation and sends it along with every message that follows. So one that the provider
refuses made every later message fail as well, and Hermes 0.23 and 1.0 wrote each of these requests down, picture and all.
This file is the second one of the plugin that :mod:`.history_tool` is (:mod:`dsp.second.history` puts both there), and like that
one it imports nothing of the plugin. Hermes asks it at four places:

* before a request goes out (:meth:`Pictures.request`): a picture that is out is taken from it, and the model reads that instead;
* around the request (:meth:`Pictures.execution`): what came of it;
* when it failed (:meth:`Pictures.classify`): one with pictures in it that would fail for good is sent once more without any, as
  Hermes does by itself for a picture it knows to be broken. Where that gets an answer, it was the pictures, and they are out;
  where that fails too, it was not. No list of what providers say is needed for it, nor which status they say it with. Should
  Hermes have given up on one all the same, the first failure in the next turn is enough;
* when the answer is there (:meth:`Pictures.answer`): whoever wrote reads below it that a picture was left out.

Whether a picture is taken is found out in the turn it came with. Where that ended without a word from the provider, as it kept
silent until the time limit or this Hermes ended in the middle, the picture is out as well; the gateway says so with the next
message (``silent``). That is why a picture is written down before it goes out. Somebody who sends that one again has it tried
again. Nothing but that and what was refused is kept, by a hash of the picture and of the model that was asked: another model
gets it anyway. Hermes' own copy of the conversation is not touched."""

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
ACCOUNT = (401, 402)                # a wrong key, no credit left: said of whoever asks, not of what is asked
PASSING = (408, 409, 425, 429)      # and, with every 5xx and with no status at all, what may be over with the next attempt
DECLINED = ("content_filter", "refusal", "content_filtered", "guardrail_intervened")   # how an answer ends that is none

OUT = "[A picture was here. The provider of the model did not accept it, so it is left out.]"
WITHOUT = "[The provider of the model did not accept this request with the pictures in it. You are asked without them.]"
NO_ROOM = "[A picture was here. There is no room to send it along at the moment.]"


def told(number: int) -> str:
    """What the member reads below the answer."""
    which, they = ("A picture", "it is") if number == 1 else (f"{number} pictures", "they are")
    return (f"({which} in this conversation could not be processed by the model, so {they} left out from now on. Everything else "
            "goes on as before.)")


# What is known of a picture: it was sent, and nothing was heard yet; the turn it came with ended that way; it was refused.
SENT, SILENT, REFUSED = "sent", "silent", "refused"


class Turn:
    """The requests to the model for one message, one after the other."""

    def __init__(self, session: str, suspect: bool) -> None:
        self.session = session
        self.suspect = suspect                  # the turn before it failed for good with pictures in its last request
        self.tried: set[str] = set()            # pictures that came with this message, or that this turn found out about
        self.failed: list[str] = []             # the pictures in the last request, where that failed
        self.error = 0                          # and which exception that was
        self.failures = 0                       # in a row, of the same request
        self.call: Any = None                   # which request of the turn that is
        self.tell: set[str] = set()             # what the member has to be told of


class Pictures:
    """All methods may be called from several threads: each conversation has one of its own."""

    def __init__(self, home: Path, said: Callable[[], Mapping[str, Any]] = dict) -> None:
        """``said``: what the gateway says of the turn that asks. ``room``: how many bytes of pictures all requests together may
        carry (None: nobody knows), as one that fails for good may be written down as it is. ``silent``: the turn before this
        one ended without a word from the provider. ``pictures``: how many came with the message of this turn."""
        self.home, self.said, self.file = Path(home), said, Path(home).joinpath(*PLACE)
        self.attempts, self.fallback = _of_the_configuration(self.home)
        self._lock = threading.Lock()
        self._turns: dict[str, Turn] = {}
        self._suspect: set[str] = set()         # conversations: see Turn.suspect
        self._asked: set[int] = set()           # failures Hermes is being asked about
        self._carried = 0                       # bytes of pictures on their way to a provider
        self._known = self._read()              # by the hash of a picture; and whether somebody was told that it is out

    # ── what Hermes calls ────────────────────────────────────────────────────────────────────────────

    def request(self, request: Any = None, turn_id: str = "", session_id: str = "", **route: Any) -> Optional[dict[str, Any]]:
        found = list(_pictures(request, _route(route)))
        said = self.said() if found else {}
        room, came = said.get("room"), said.get("pictures")
        if isinstance(came, int):               # Hermes joins a message to the one before it where that got no answer
            for number, picture in enumerate(found):
                picture.newest = number >= len(found) - came
        with self._lock:
            turn = self._turn(turn_id, session_id)
            if not found and not turn.failed:
                return None
            before, notes = dict(self._known), {}
            for picture in found:
                if picture.key in turn.tried:
                    continue
                known, somebody_knows = self._known.get(picture.key, ("", False))
                if known == SENT and said.get("silent"):
                    known = SILENT
                if known == REFUSED or known == SILENT and not picture.newest:
                    notes[id(picture.part)] = OUT
                    self._known[picture.key] = known, somebody_knows
                    if picture.newest or not somebody_knows:
                        turn.tell.add(picture.key)
                elif picture.newest or known:
                    turn.tried.add(picture.key)
                    self._known[picture.key] = SENT, False
            # Newest first: the one somebody has just sent is what the message is about.
            left = room - self._carried if isinstance(room, int) else None
            for picture in reversed(found):
                if left is not None and id(picture.part) not in notes:
                    left -= len(picture.data)
                    if left < 0:
                        notes[id(picture.part)] = NO_ROOM
            if self._known != before:
                self._write()
        if not found:                           # Hermes sends it once more, without them
            if not _say(_newest(request), WITHOUT):
                return None
        elif not notes:
            return None
        for picture in found:
            if id(picture.part) in notes:
                picture.message["content"] = [part for part in picture.message["content"] if part is not picture.part]
                _say(picture.message, notes[id(picture.part)])
        return {"request": request, "source": "ctx_discord_policy", "reason": "pictures left out"}

    def execution(self, request: Any = None, next_call: Any = None, turn_id: str = "", session_id: str = "",
                  api_call_count: Any = None, **route: Any) -> Any:
        found = list(_pictures(request, _route(route)))
        keys, size = [picture.key for picture in found], sum(len(picture.data) for picture in found)
        with self._lock:
            turn = self._turn(turn_id, session_id)
            if turn.call != api_call_count:
                turn.call, turn.failed, turn.failures = api_call_count, [], 0
            self._carried += size
        try:
            answer = next_call(request)
        except Exception as exc:
            error = exc.__cause__ or exc        # Hermes puts what the provider said into one of its own
            if not isinstance(error, InterruptedError):             # that is the member, who stopped it
                with self._lock:
                    self._failed(turn, keys, error)
            raise
        finally:
            with self._lock:
                self._carried -= size
        with self._lock:
            self._answered(turn, keys, answer)
            new = turn.tried & set(keys)
            if new and not self.fallback and _said_instead(answer, told(len(new))):
                self._known.update(dict.fromkeys(new, (REFUSED, True)))
                turn.tried -= new
                self._write()
        return answer

    def classify(self, error: Any = None, status_code: Any = None, **about: Any) -> Optional[dict[str, Any]]:
        with self._lock:
            turn = next((t for t in self._turns.values() if t.error == id(error)), None)
            if turn is None or not turn.failed or id(error) in self._asked:
                return None
            if status_code in ACCOUNT:
                self._not_the_pictures(turn)
                turn.failed = []
                return None
            passing = not isinstance(status_code, int) or status_code >= 500 or status_code in PASSING
            again = passing and turn.failures < self.attempts and not turn.suspect
        if again and self._tries_again(error, about):
            return None
        logger.info("ctx_discord_policy: a request with %d pictures failed (%s); it is sent once more without them",
                    len(turn.failed), status_code or type(error).__name__)
        return {"reason": "image_corrupt"}

    def answer(self, response_text: Any = None, turn_id: str = "", **_: Any) -> Optional[str]:
        with self._lock:
            turn = self._turns.get(turn_id)
            if turn is None or not turn.tell or not isinstance(response_text, str) or not response_text.strip():
                return None
            number = len(turn.tell)
            self._known.update({key: (self._known[key][0], True) for key in turn.tell if key in self._known})
            turn.tell = set()
            self._write()
        return f"{response_text}\n\n{told(number)}"

    def end(self, turn_id: str = "", **_: Any) -> None:
        with self._lock:
            self._over(self._turns.pop(turn_id, None))

    def _tries_again(self, error: Any, about: Mapping[str, Any]) -> bool:
        """Whether Hermes itself would send the request once more: what it makes of the failure when nobody else says."""
        with self._lock:
            self._asked.add(id(error))
        try:
            from agent.error_classifier import classify_api_error

            known = {name: about[name] for name in ("provider", "model", "approx_tokens", "context_length", "num_messages")
                     if name in about}
            return bool(classify_api_error(error, **known).retryable)
        except Exception:                       # noqa: BLE001 -- another Hermes than those this was written for
            return True
        finally:
            with self._lock:
                self._asked.discard(id(error))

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

    def _failed(self, turn: Turn, keys: list[str], error: BaseException) -> None:
        if len(keys) < len(turn.failed):        # without them it fails as well
            self._not_the_pictures(turn)
        turn.failed, turn.error, turn.failures = keys, id(error), turn.failures + 1

    def _answered(self, turn: Turn, keys: list[str], answer: Any) -> None:
        failed, turn.failed, turn.error, turn.failures = turn.failed, [], 0, 0
        good = set(keys)
        if _declined(answer):                   # by nothing that Hermes would call a failure; it may ask once more
            if new := good & turn.tried:
                self._known.update(dict.fromkeys(new, (SILENT, False)))
                self._write()
            return
        if len(keys) < len(failed):             # fewer than in the one before, and that one failed
            refused = set(failed) - good
            refused = refused & turn.tried or refused           # one that had been taken before is not the first to blame
            self._known.update(dict.fromkeys(refused, (REFUSED, False)))
            turn.tried -= refused
            turn.tell |= refused
            logger.warning("ctx_discord_policy: the provider of the model did not accept %d pictures of a conversation; they are "
                           "left out from now on", len(refused))
        else:
            good |= set(failed)                 # as many, and some look different: Hermes has made them smaller
        turn.tell -= good
        if [self._known.pop(key) for key in good if key in self._known] or len(keys) < len(failed):
            self._write()

    def _not_the_pictures(self, turn: Turn) -> None:
        if [self._known.pop(key) for key in turn.failed if key in self._known and key in turn.tried]:
            self._write()
        turn.tried -= set(turn.failed)          # the next request with them is as good as the first

    def _read(self) -> dict[str, tuple[str, bool]]:
        try:
            said = json.loads(self.file.read_text(encoding="utf-8"))
            return {str(key): (str(known), told is True) for key, (known, told) in said.items()}
        except FileNotFoundError:
            return {}
        except (OSError, ValueError, AttributeError, TypeError):
            logger.warning("ctx_discord_policy: which pictures were not accepted cannot be read", exc_info=True)
            return {}

    def _write(self) -> None:
        """Where it fails, a Hermes that starts later sends such a picture once more, and finds out again."""
        fresh = self.file.with_name(f"{self.file.name}.new")
        try:
            self.file.parent.mkdir(parents=True, exist_ok=True)
            fresh.write_text(json.dumps(self._known), encoding="utf-8")
            os.replace(fresh, self.file)
        except OSError:
            logger.warning("ctx_discord_policy: which pictures were not accepted cannot be written down", exc_info=True)


# ── what a request is made of, whatever provider it is for ───────────────────────────────────────────

class _Picture:
    def __init__(self, message: dict[str, Any], part: dict[str, Any], data: Any, newest: bool, route: str) -> None:
        self.message, self.part, self.newest = message, part, newest
        self.data = data if isinstance(data, bytes) else str(data).encode("utf-8", "surrogatepass")
        self.key = hashlib.sha256(route.encode("utf-8", "surrogatepass") + b"\0" + self.data).hexdigest()


def _route(said: Mapping[str, Any]) -> str:
    return json.dumps([str(said.get(name) or "") for name in ("provider", "base_url", "model")])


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


def _declined(answer: Any) -> bool:
    """An answer that is none: the provider's filter ended it, or there is nothing in it."""
    def of(thing: Any, name: str) -> Any:
        return thing.get(name) if isinstance(thing, Mapping) else getattr(thing, name, None)

    if of(answer, "stop_reason") in DECLINED or of(answer, "stopReason") in DECLINED:
        return True
    choices = of(answer, "choices")
    if not isinstance(choices, (list, tuple)) or not choices:
        return False
    said = of(choices[0], "message")
    return of(choices[0], "finish_reason") in DECLINED or said is not None and not (
        of(said, "content") or of(said, "tool_calls") or of(said, "reasoning_content") or of(said, "reasoning"))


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


def _of_the_configuration(home: Path) -> tuple[int, bool]:
    """How often Hermes sends a request, and whether another model is asked after this one: of the ``config.yaml`` that the
    gateway wrote there, as JSON (:mod:`dsp.second.home`)."""
    try:
        said = json.loads((home / "config.yaml").read_text(encoding="utf-8"))
        agent = said.get("agent") if isinstance(said.get("agent"), dict) else {}
        return max(1, int(agent.get("api_max_retries") or ATTEMPTS)), \
            any(said.get(name) for name in ("fallback", "fallback_model", "fallback_providers"))
    except (OSError, ValueError, AttributeError, TypeError):
        return ATTEMPTS, False


def register(ctx: Any, home: Path, said: Callable[[], Mapping[str, Any]]) -> Pictures:
    here = Pictures(home, said)
    ctx.register_middleware("llm_request", here.request)
    ctx.register_middleware("llm_execution", here.execution)
    ctx.register_hook("transform_api_error_classification", here.classify)
    ctx.register_hook("transform_llm_output", here.answer)
    ctx.register_hook("on_session_end", here.end)
    return here
