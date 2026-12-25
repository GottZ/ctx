"""Who Hermes lets into the bot by a configuration of its profile that is not written yet: asked of Hermes itself.

Taking the last role out of ``discord.allowed_roles`` lets everybody in where allow-all or allowed channels are set:
Hermes reads them only while no user and no role is on its list. What is on that list is more than the file says (``.env``,
a ``${VAR}``, the administrator's configuration, which of two keys counts, what counts as a role at all), so no rule of the
plugin answers it. Hermes does, with the functions its gateway runs (:func:`dsp.hermes_api.who_gets_in`): the file as it is
in a folder of its own, a Discord adapter made from it as at a gateway's start, the file as it would be in its place, and
the adapter asked about someone without a role and on no list.

In a process of its own (:class:`.checker.Process`), because the way there writes what it reads into the environment of the
process. Asked once for each environment the answer can depend on (:func:`dsp.hermes_api.gateway_environments`): the running
gateway's, which still has what ``.env`` said when it started, and the one the next gateway starts with. A role goes only
where nobody gets in anew by either.

Where Hermes gives no answer (:attr:`Answer.unknown`), nothing is taken out, and whoever asked says so.
"""

from __future__ import annotations

import hashlib
import os
import sys
import threading
import time
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Optional

from .. import hermes_api


@dataclass(frozen=True)
class Answer:
    """Who gets in once the change is written. ``anew``: the setting by which someone without a role and on no list does who
    did not before; ``everyone``: the one by which such a person does, before or not; ``roles``: the ids of the roles left on
    Hermes' list; ``listed``: whether any user or role is left on it; ``unknown``: why Hermes gave no answer."""
    anew: Optional[str] = None
    everyone: Optional[str] = None
    roles: frozenset[str] = frozenset()
    listed: bool = False
    unknown: Optional[str] = None

    @property
    def opens(self) -> Optional[str]:
        """Why the change must not be written, as the end of a sentence; None where it lets nobody in anew."""
        if self.unknown is not None:
            return f"it cannot be said whether Hermes would then let everyone in: {self.unknown}"
        if self.anew is not None:
            return ("it would leave Hermes' Discord allowlist without users and roles, and Hermes would then let everyone in "
                    f"by {self.anew}")
        return None


REMEDY = ("Name at least one user by id in discord.allow_from (in DISCORD_ALLOWED_USERS where .env sets that: it goes first; a "
          "name counts only while Discord knows it), or remove what lets everyone in")


def ask(root: Path, after: Any) -> Answer:
    """Who gets in by the bot profile's ``config.yaml`` as it is, and once it holds ``after``. Never raises."""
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


_LOCK = threading.Lock()
# root -> (what the last question was made of, its answer, how often in a row there was none, not asked again before). The
# timer asks every 30 seconds while a server cannot be taken out: the same question has the same answer.
_LAST: dict[str, tuple[str, Answer, int, float]] = {}


def _ask(root: Path, after: Any) -> Answer:
    from .liveness import gateway_start

    path = hermes_api.config_path(root)
    now = hermes_api.read_small(path, limit=sys.maxsize) if path.is_file() else b""
    then = hermes_api.config_as_written(root, after)
    start = gateway_start(root)
    environments = hermes_api.gateway_environments(root, start.pid)
    files = {path.name: now, hermes_api.THEN: then}
    beside = hermes_api.files_beside_config(root)
    for name, content in beside:
        if Path(name) == root / hermes_api.LEGACY_CONFIG:
            if content is None:
                return Answer(unknown=f"{hermes_api.LEGACY_CONFIG} cannot be read")
            files[hermes_api.LEGACY_CONFIG] = content
    asked = hashlib.sha256(repr((files, beside, start.pid, start.started_at, [(sorted(e.items()), lines) for e, lines in environments])).encode()).hexdigest()
    with _LOCK:
        digest, answer, tries, again = _LAST.get(str(root), ("", Answer(), 0, 0.0))
    if digest == asked and (answer.unknown is None or time.monotonic() < again):
        return answer
    began = time.monotonic()
    answer = _answers(root, files, environments)
    if answer.opens is None and not answer.listed and start.pid not in (None, os.getpid()) \
            and hermes_api.environment_written_since(root, start.started_at):
        # what .env said when that gateway started is still in its environment, and nothing outside it can read that
        answer = Answer(unknown="no user would be left on Hermes' list, and .env or config.yaml was changed since the gateway "
                                "started: do this in /policy, or restart the gateway first")
    tries = 0 if answer.unknown is None else (tries if digest == asked else 0) + 1
    again = time.monotonic() + (time.monotonic() - began) * 2 ** min(tries, 5)
    with _LOCK:
        _LAST[str(root)] = asked, answer, tries, again
    return answer


def _answers(root: Path, files: dict[str, bytes], environments: list[tuple[dict[str, str], bytes]]) -> Answer:
    """One process after the other (each has Hermes in memory, about 200 MB), until one says that somebody gets in anew or gives
    no answer."""
    from . import checker

    states: list[dict[str, Any]] = []
    with hermes_api.as_written_folder() as folder:
        for number, (environment, dotenv) in enumerate(environments):
            home = folder / str(number)
            home.mkdir()
            for name, content in {**files, ".env": dotenv}.items():
                (home / name).write_bytes(content)
            # Hermes takes a folder below its usual place (``~/.hermes``) for a part of the home there
            elsewhere = {name: str(home) for name in ("HOME", "LOCALAPPDATA")}
            process = checker.Process(checker.limits(root), root, home=home, environment={**environment, **elsewhere})
            try:
                told = process.tell({"admission": str(home)})
            finally:
                process.end()
            if told.answer is None:
                return Answer(unknown=str(told.why).replace(str(home), "its folder"))
            states += told.answer["after"]
            anew = next((s["everyone"] for s in told.answer["after"] if s["everyone"]), None)
            if anew and not told.answer["before"]["everyone"]:
                return Answer(anew, anew)
    return Answer(None, next((s["everyone"] for s in states if s["everyone"]), None),
                  frozenset(str(role) for s in states for role in s["roles"]), all(s["listed"] for s in states))


def answer(order: dict[str, Any]) -> dict[str, Any]:
    """In the process of its own (:mod:`.worker`)."""
    return hermes_api.who_gets_in(Path(order["admission"]))
