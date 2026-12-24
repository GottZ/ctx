"""The checker in the test's own process: the same orders, the same function (``dsp.managed.examine``) and the same way
through JSON, without a process, so a test can put a stand-in in the place of what the check asks. What only a process can
show (limits, an end from outside, the code it gets) is tested with the real one (``tests/*/test_checker*.py``)."""

from __future__ import annotations

import functools
import importlib
import json
from pathlib import Path
from typing import Any


ANEW = 1e6                   # seconds: every file counts as written just now


class Here:
    asked: list = []                     # the profile of every check that ran, since :func:`install`
    before: Any = None                   # called with the question before each check (a slow one, a change meanwhile)

    def __init__(self, bound: Any, root: Any, checker: Any = None) -> None:
        self.bound = bound
        self.checker = checker           # of the plugin copy that asks; the tests' own package without one

    def ask(self, asked: Any) -> Any:
        from dsp.managed import checker as own

        checker = self.checker or own
        examine, seen, hermes_api = (importlib.import_module(name, checker.__package__)
                                     for name in (".examine", ".seen", "..hermes_api"))
        Here.asked.append(asked.profile)
        if Here.before is not None:
            Here.before(asked)
        order = json.loads(json.dumps(asked.order(1.0)))
        hermes_api.registered_toolsets(order["toolsets"])
        try:
            answer = self._examine(examine, seen, hermes_api, asked, order)
        finally:
            hermes_api.registered_toolsets(None)
        return checker._read_answer(asked, json.loads(json.dumps(answer)), 0.0)

    @staticmethod
    def _examine(examine: Any, seen: Any, hermes_api: Any, asked: Any, order: Any) -> dict:
        if seen.TICK >= ANEW:                 # no answer is used again: what the check looked at is not asked for
            return examine.examine(order)
        with seen.noting([str(Path(asked.root) / "plugin-data" / hermes_api.PLUGIN)]) as notes:
            answer = examine.examine(order)
        answer["seen"] = notes.seen().plain()
        return answer

    def end(self) -> None:
        return None


def install(monkeypatch: Any) -> None:
    """Every question is asked anew: a test changes what a check reads by putting functions in the place of others, which no
    signature shows. The tests about answers used again set ``seen.TICK`` themselves."""
    from dsp.managed import checker, seen

    monkeypatch.setattr(seen, "TICK", ANEW)
    checker.forget()
    monkeypatch.setattr(Here, "asked", [])
    monkeypatch.setattr(Here, "before", None)
    monkeypatch.setattr(checker, "start", Here)


def install_in(manager: Any, monkeypatch: Any) -> None:
    """The same for the plugin copy Hermes loaded into ``manager`` (a module of its own for each profile)."""
    for hook in manager._hooks.get("pre_llm_call") or []:
        checker = getattr(hook, "__globals__", {}).get("checker")
        if checker is not None:
            monkeypatch.setattr(checker, "start", functools.partial(Here, checker=checker))


def real_process(monkeypatch: Any, checker: Any) -> None:
    """The process again, for the plugin copy ``checker`` is of: a test builds its world without one, which takes longer."""
    checker.forget()
    monkeypatch.setattr(checker, "start", checker.Process)


def slow_down(monkeypatch: Any, checker: Any, seconds: float, asked: list) -> None:
    """The checker of the plugin copy ``checker`` is of, each of its checks ``seconds`` longer; who is asked about goes into
    ``asked``."""
    import time

    real = checker.start

    def start(bound: Any, root: Any) -> Any:
        process = real(bound, root)
        ask = process.ask

        def slow(question: Any) -> Any:
            asked.append(question.profile)
            time.sleep(seconds)
            return ask(question)

        process.ask = slow
        return process

    monkeypatch.setattr(checker, "start", start)
    checker.forget()
