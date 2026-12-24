"""The checker in the test's own process: the same orders, the same function (``dsp.managed.examine``) and the same way
through JSON, without a process, so a test can put a stand-in in the place of what the check asks. What only a process can
show (limits, an end from outside, the code it gets) is tested with the real one (``tests/*/test_checker*.py``)."""

from __future__ import annotations

import json
from typing import Any


class Here:
    asked: list = []                     # the profile of every check that ran, since :func:`install`
    before: Any = None                   # called with the question before each check (a slow one, a change meanwhile)

    def __init__(self, bound: Any, root: Any) -> None:
        self.bound = bound

    def ask(self, asked: Any) -> Any:
        from dsp.managed import checker, examine, seen

        Here.asked.append(asked.profile)
        if Here.before is not None:
            Here.before(asked)
        order = json.loads(json.dumps(asked.order(1.0)))
        with seen.noting([str(root_data(asked.root))]) as notes:
            answer = examine.examine(order)
        answer["seen"] = seen.seen(notes).plain()
        return checker._read_answer(asked, json.loads(json.dumps(answer)), 0.0)

    def end(self) -> None:
        return None


def root_data(root: str) -> Any:
    from pathlib import Path

    from dsp import hermes_api

    return Path(root) / "plugin-data" / hermes_api.PLUGIN


def install(monkeypatch: Any) -> None:
    from dsp.managed import checker

    checker.forget()
    monkeypatch.setattr(Here, "asked", [])
    monkeypatch.setattr(Here, "before", None)
    monkeypatch.setattr(checker, "start", Here)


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
