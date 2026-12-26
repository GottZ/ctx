"""Who Hermes lets into the bot by a configuration of its profile that is not written yet: asked of Hermes itself.

Taking the last role out of ``discord.allowed_roles`` lets everybody in where allow-all or allowed channels are set:
Hermes reads them only while no user and no role is on its list. What is on that list is more than the file says (``.env``,
a ``${VAR}``, the administrator's configuration, which of two keys counts, what counts as a role at all), so no rule of the
plugin answers it. Hermes does, with the functions its gateway runs (:func:`dsp.hermes_api.who_gets_in`).

In a process of its own (:class:`.checker.Process`), because the way there writes what it reads into the environment of the
process, and in a folder of its own. Asked once for each state the answer can depend on (:func:`dsp.hermes_api.views`): of
the gateway that runs, by what it has (:func:`.running.known`), and of the one that starts next. A role goes only where
nobody gets in anew by any of them.

Where Hermes gives no answer (:attr:`Answer.unknown`), or it is not known what the running gateway goes by, nothing is taken
out, and whoever asked says so. The same for the last role where it is not known what the next one is started with
(:attr:`.running.Known.unsure`).

A question takes seconds, and one Hermes hangs on as long as a check of a member profile may (``member_check_seconds``).
Whoever holds the configuration lock therefore does not wait for it (:func:`unlocked`): it lets the lock go, asks, and starts
again under the lock, where the answer holds as long as the question is the same.
"""

from __future__ import annotations

import contextlib
import hashlib
import sys
import threading
import time
from contextvars import ContextVar
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Optional, TypeVar

from .. import hermes_api


@dataclass(frozen=True)
class Answer:
    """Who gets in once the change is written. ``anew``: the setting by which someone without a role and on no list does who
    did not before; ``everyone``: the one by which such a person does, before or not; ``roles``: the ids of the roles left on
    Hermes' list; ``unknown``: why there is no answer."""
    anew: Optional[str] = None
    everyone: Optional[str] = None
    roles: frozenset[str] = frozenset()
    unknown: Optional[str] = None

    @property
    def opens(self) -> Optional[str]:
        """Why the change must not be written, and what to do, as the end of a text; None where it lets nobody in anew."""
        if self.unknown is not None:
            return f"it cannot be said whether Hermes would then let everyone in: {self.unknown}"
        if self.anew is not None:
            return ("it would leave Hermes' Discord allowlist without users and roles, and Hermes would then let everyone in "
                    f"by {self.anew}. {REMEDY}")
        return None


REMEDY = ("Name at least one user by id in discord.allow_from (in DISCORD_ALLOWED_USERS where .env sets that: it goes first; a "
          "name counts only while Discord knows it), or remove what lets everyone in, and do it again")


def ask(root: Path, after: Any) -> Answer:
    """Who gets in by the bot profile's ``config.yaml`` as it is, and once it holds ``after``. Raises nothing but
    :class:`Unasked`, under :func:`unlocked`."""
    if not hermes_api.hermes_available():
        return _by_rule(root, after)
    try:
        return _ask(Path(root), after)
    except hermes_api.HermesUnavailable as exc:
        return Answer(unknown=str(exc))
    except Exception as exc:  # noqa: BLE001 -- no answer is an answer: nothing is taken out
        return Answer(unknown=f"{type(exc).__name__}: {exc}")


def _by_rule(root: Path, after: Any) -> Answer:
    """Without Hermes there is no bot, only the plugin's unit tests: the rule as the plugin knows it."""
    from .. import manage
    from . import docpath
    from .apply import allowlist_roles

    env = manage.admission_env(root)
    before, everyone = (manage.opened_without_lists(doc, env) for doc in (hermes_api.read_config_raw(root), after))
    return Answer(None if before else everyone, everyone,
                  frozenset(allowlist_roles(after) | set(docpath.read_list(env.get("DISCORD_ALLOWED_ROLES"))[0])))


class Unasked(BaseException):
    """The question has to be asked of Hermes first, without the configuration lock (:func:`unlocked` does). No ``Exception``:
    whoever tells an operator of a failure on the way must not take it for one. ``done``: what the run has done by then, for
    the one that starts again (:func:`done_before`)."""

    def __init__(self, root: Path, after: Any) -> None:
        super().__init__("a question to Hermes is to be asked first")
        self.root, self.after = root, after
        self.done: Any = None


Result = TypeVar("Result")
ROUNDS = 3                          # as often as ``apply.write_default`` reads a file someone else keeps writing


@dataclass
class _Round:
    """What :func:`unlocked` hands to the next round of a run: the answers by their digest, the one to every question in the
    round that asks no more, and what the round before had done."""
    answers: dict[str, Answer] = field(default_factory=dict)
    otherwise: Optional[Answer] = None
    done: Any = None


_ROUND: ContextVar[Optional[_Round]] = ContextVar("_ROUND", default=None)     # not set: ask, and wait


def done_before() -> Any:
    """:attr:`Unasked.done` of the round before, None in the first."""
    current = _ROUND.get()
    return None if current is None else current.done


def unlocked(run: Callable[[], Result]) -> Result:
    """``run()``, which takes the configuration lock and may ask who gets in while it holds it. A question whose answer is not
    known ends it (:class:`Unasked`) before it wrote anything that hangs on the answer; it is asked here, without the lock, and
    ``run`` starts again. The answer counts there only for the very same question: what someone else changed meanwhile is
    asked anew, and after :data:`ROUNDS` times there is no answer."""
    if _ROUND.get() is not None:                            # within another run
        return run()
    current = _Round()
    token = _ROUND.set(current)
    try:
        for _ in range(ROUNDS):
            try:
                return run()
            except Unasked as asked:
                question, current.done = asked, asked.done
            with contextlib.suppress(Exception):              # what fails here fails under the lock, too: no answer
                answer, digest = _asked(question.root, question.after)
                current.answers[digest] = answer
        current.otherwise = Answer(unknown="config.yaml, .env or the running gateway changed each time Hermes was asked; do it again")
        return run()
    finally:
        _ROUND.reset(token)


_LOCK = threading.Lock()
# root -> (what the last question was made of, its answer, how often in a row there was none, not asked again before). The
# timer asks every 30 seconds while a server cannot be taken out: the same question has the same answer.
_LAST: dict[str, tuple[str, Answer, int, float]] = {}


@dataclass(frozen=True)
class _Question:
    files: dict[str, bytes]
    names: frozenset[str]                       # the variables they let people in by, as ${NAME}
    views: list[hermes_api.View]
    digest: str
    unsure: Optional[str] = None                # what is not known of the gateway that starts next (:class:`.running.Known`)


_HOMES = frozenset({"HOME", "LOCALAPPDATA", "HERMES_HOME"})          # the folder of the question's there


def _question(root: Path, after: Any) -> _Question:
    """What is asked, and all its answer hangs on. Reads files and environments, and starts nothing."""
    from . import running
    from .liveness import gateway_start

    try:
        now = hermes_api.read_small(hermes_api.config_path(root), limit=sys.maxsize)
    except FileNotFoundError:
        now = b""
    files = {hermes_api.NOW: now, hermes_api.THEN: hermes_api.config_as_written(root, after)}
    start = gateway_start(root)
    folders = running.folders(root, start)
    beside = hermes_api.files_beside_config(root, folders)
    for name, content in beside:
        if content is None:             # the gateway may read it, as another user: what stands there may let people in
            raise hermes_api.HermesUnavailable(f"{name} cannot be read here: do this as the gateway's user, or in /policy")
        if Path(name) == root / hermes_api.LEGACY_CONFIG:
            files[hermes_api.LEGACY_CONFIG] = content
    settings = [*files.values(), *(content for name, content in beside if not name.endswith(".env"))]
    names = frozenset(hermes_api.named_by_gates(settings) - _HOMES)
    on_the_way = {name: outside for name, outside in hermes_api.named_on_the_way(root, names, beside).items() if name not in _HOMES}
    laid_over = sorted((names | set(on_the_way)) & (hermes_api.names_in_op_env(root) or set()))
    if laid_over:
        raise hermes_api.HermesUnavailable(f"its .op.env sets {', '.join(laid_over)}, which config.yaml or .env names where it lets "
                                           "people in, and Hermes reads that file only at times: move it to .env")
    has = running.known(root, start, names, on_the_way)
    if has is None:
        # what .env and config.yaml said when that gateway started is still in its environment
        if hermes_api.environment_written_since(root, start.started_at, folders):
            raise hermes_api.HermesUnavailable(".env or config.yaml was changed since the gateway started, and it has not said "
                                               "what it goes by: restart the gateway first")
        has = running.Known()
    views = hermes_api.views(root, start.pid, has.held, has.settled, names, has.given, on_the_way)
    parts = files, beside, start.pid, start.started_at, [view.key(names) for view in views], has.unsure
    return _Question(files, names, views, hashlib.sha256(repr(parts).encode()).hexdigest(), has.unsure)


def _ask(root: Path, after: Any) -> Answer:
    current = _ROUND.get()
    if current is None:
        return _asked(root, after)[0]
    question = _question(root, after)
    known = current.answers.get(question.digest) or _known(root, question.digest) or current.otherwise
    if known is None:
        raise Unasked(root, after)
    return known


def _known(root: Path, digest: str) -> Optional[Answer]:
    with _LOCK:
        last, answer, _tries, again = _LAST.get(str(root), ("", Answer(), 0, 0.0))
    return answer if last == digest and (answer.unknown is None or time.monotonic() < again) else None


def _asked(root: Path, after: Any) -> tuple[Answer, str]:
    """The answer to a question, and its digest."""
    question = _question(root, after)
    answer = _known(root, question.digest)
    if answer is None:
        began = time.monotonic()
        answer = _answers(root, question)
        with _LOCK:
            last, _answer, tries, _again = _LAST.get(str(root), ("", Answer(), 0, 0.0))
            tries = 0 if answer.unknown is None else (tries if last == question.digest else 0) + 1
            again = time.monotonic() + (time.monotonic() - began) * 2 ** min(tries, 5)
            _LAST[str(root)] = question.digest, answer, tries, again
    return answer, question.digest


def _answers(root: Path, question: _Question) -> Answer:
    """One process after the other (each has Hermes in memory, about 200 MB), until one says that somebody gets in anew or gives
    no answer."""
    from . import checker

    states: list[dict[str, Any]] = []
    with hermes_api.as_written_folder() as folder:
        for number, view in enumerate(question.views):
            home = folder / str(number)
            home.mkdir()
            dotenv = {} if view.dotenv is None else {".env": hermes_api.gate_lines(view.dotenv)}
            for name, content in {**question.files, **dotenv}.items():
                (home / name).write_bytes(content)
            # Hermes takes a folder below its usual place (``~/.hermes``) for a part of the home there
            elsewhere = {name: str(home) for name in ("HOME", "LOCALAPPDATA")}
            process = checker.Process(checker.limits(root), root, home=home, environment={**view.environment, **elsewhere})
            try:
                told = process.tell({"admission": str(home), "running": view.running, "has": view.counts(question.names)})
            finally:
                process.end()
            if told.answer is None:
                why = str(told.why).replace(str(home), "its folder")
                return Answer(unknown=f"{why}. Do it again. {hermes_api.BY_HAND}")
            states.append(told.answer["after"])
            anew = told.answer["after"]["everyone"]
            if anew and not (view.as_connected and told.answer["before"]["everyone"]):
                return Answer(anew, anew)
            if question.unsure and not told.answer["after"]["roles"]:
                return Answer(unknown=question.unsure)
    return Answer(None, next((s["everyone"] for s in states if s["everyone"]), None),
                  frozenset(str(role) for s in states for role in s["roles"]))


def answer(order: dict[str, Any]) -> dict[str, Any]:
    """In the process of its own (:mod:`.worker`)."""
    return hermes_api.who_gets_in(Path(order["admission"]), order["running"], order["has"])
