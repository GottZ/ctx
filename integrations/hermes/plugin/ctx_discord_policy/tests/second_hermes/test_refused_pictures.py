"""A picture that the model's provider does not take, with Hermes' own gateway and a real second Hermes: the folder of that one
does not grow with every message that follows, and the conversation goes on, for everybody in it (``refusing.py`` beside this
file runs it once; every test reads what came of it). A second Hermes that is held answers nobody of the profile."""

from __future__ import annotations

import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
from pathlib import Path

import pytest

HERE = Path(__file__).resolve().parent
TEXTS = 20                      # after one picture, and after five
FEW = 2
LEFT_OUT = "left out from now on"
FOR_NOW = "just now, so this answer is without"
SCENARIOS = {"refused": TEXTS, "refused, five": TEXTS, "one of two": FEW, "too long": FEW, "moderated": FEW,
             "an error of its own": FEW, "filtered": FEW, "filtered later": 4, "broken off": FEW, "too large": FEW,
             "an outage": 0, "down": FEW, "a wrong key": FEW}
# What a message and its answer take in Hermes' database, however it writes it (pages of 4 KiB, a journal beside it). Measured
# at the four Hermes this runs with: 0.02 MB, now and then 0.5; a picture takes 4, and 5.3 as text in a request.
A_MESSAGE = 1_000_000


@pytest.fixture(scope="module")
def run(source):
    folder = Path(tempfile.mkdtemp(prefix="dsp-", dir=os.environ.get("TMPDIR")))
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = str(sock.getsockname()[1])
    env = {name: os.environ[name] for name in ("PATH", "LANG", "PYTHONPATH", "TMPDIR") if name in os.environ}

    def python(script: str, *what: str) -> str:
        done = subprocess.run([sys.executable, str(HERE / script), str(folder), *what], capture_output=True, text=True,
                              timeout=1200, env={**env, "HERMES_SRC": str(source), "PYTHONDONTWRITEBYTECODE": "1"})
        assert done.returncode == 0, done.stdout[-3000:] + done.stderr[-3000:]
        return done.stdout
    python("gateway.py", "build", port)
    said = python("refusing.py", "run", port, *(f"{scenario}:{texts}" for scenario, texts in SCENARIOS.items()))
    turns = [json.loads(line) for line in said.splitlines() if line[:1] == "{"]
    for before, turn in zip(turns, turns[1:]):
        turn["grew"] = turn["size"] - before["size"]
        print(turn["scenario"], turn["turn"], turn["grew"], turn["requests"], turn["seconds"], turn["said"][:60])
    yield {scenario: [turn for turn in turns if turn["scenario"] == scenario] for scenario in SCENARIOS}
    shutil.rmtree(folder, ignore_errors=True)


def texts(run, scenario):
    found = [turn for turn in run[scenario] if turn["turn"].startswith("text")]
    assert len(found) == SCENARIOS[scenario]
    return found


@pytest.mark.parametrize("scenario", SCENARIOS)
def test_a_message_after_it_takes_no_more_room_than_a_message(run, scenario):
    assert [turn["turn"] for turn in texts(run, scenario) if turn["grew"] > A_MESSAGE] == []


@pytest.mark.parametrize("scenario", SCENARIOS)
def test_no_turn_leaves_anything_that_nobody_reads(run, scenario):
    assert [(turn["turn"], turn["left"]) for turn in run[scenario] if turn["left"]] == []


def test_the_profile_is_never_held(run):
    assert {turn["state"] for turns in run.values() for turn in turns} == {"up"}


@pytest.mark.parametrize("scenario", ["refused", "refused, five", "one of two", "too long", "moderated", "an error of its own",
                                      "broken off"])
def test_whoever_wrote_is_told_once_and_everybody_goes_on(run, scenario):
    """The answer to the message at which it came out is one, and it says what became of the picture; the two members are
    answered after that as if there had been none."""
    said = [turn["said"] for turn in run[scenario]]
    assert all("heard" in answer for answer in said) and sum(LEFT_OUT in answer for answer in said) == 1
    first = next(turn for turn in run[scenario] if LEFT_OUT in turn["said"])
    assert first["requests"][-1] == 0
    if scenario != "broken off":                # there Hermes asks the model to go on, in words of its own
        assert "You are asked without them" in first["last"]
    after = run[scenario][run[scenario].index(first) + 1:]
    assert after and all(turn["requests"] == [int(scenario == "one of two")] for turn in after)


def test_five_that_were_taken_until_then_are_left_out_together(run):
    first = texts(run, "refused, five")[0]
    assert first["requests"] == [5, 0] and first["said"].startswith("heard") and "5 pictures" in first["said"]


def test_one_that_the_providers_filter_answers_is_said_to_be_the_reason(run):
    first = next(turn for turn in run["filtered"] if turn["turn"] == "look at this")
    assert first["said"].startswith("(A picture") and LEFT_OUT in first["said"] and first["requests"] == [1]
    assert all(turn["said"].startswith("heard") and turn["requests"] == [0] and LEFT_OUT not in turn["said"]
               for turn in texts(run, "filtered"))


def test_one_that_was_taken_before_is_left_out_after_two_answers_that_were_none(run):
    said = [turn["said"] for turn in texts(run, "filtered later")]
    assert [answer.startswith("heard") for answer in said] == [False, False, True, True]
    assert [LEFT_OUT in answer for answer in said] == [False, False, True, False]


def test_one_that_is_too_large_is_made_smaller_as_hermes_does(run):
    """With each message anew before Hermes 1.0; since then it keeps the smaller one."""
    assert run["too large"][0]["requests"] == [1, 1]
    assert all(turn["said"].startswith("heard") and turn["requests"][-1] == 1 and LEFT_OUT not in turn["said"]
               for turn in run["too large"])


def test_an_outage_of_a_few_seconds_costs_one_answer_its_pictures_and_no_more(run):
    _first, second, after = run["an outage"]
    assert second["said"].startswith("heard") and FOR_NOW in second["said"] and second["requests"][-1] == 0
    assert after["requests"] == [2] and FOR_NOW not in after["said"] and LEFT_OUT not in after["said"]


@pytest.mark.parametrize("scenario", ["down", "a wrong key"])
def test_a_provider_that_takes_nothing_does_not_cost_the_pictures(run, scenario):
    """They are there again once it is back, and nobody was told that they are not."""
    assert run[scenario][-1]["requests"] == [2] and run[scenario][-1]["said"].startswith("heard")
    assert not [turn for turn in run[scenario] if LEFT_OUT in turn["said"]]


def test_what_the_plugin_knows_of_hermes_is_so(source):
    from dsp.second import pictures

    def text(file):
        return (source / file).read_text(encoding="utf-8")
    assert int(re.search(r'"api_max_retries": (\d+)', text("hermes_cli/config_defaults.py"))[1]) == pictures.ATTEMPTS
    assert f'PARTIAL_STREAM_STUB_ID = "{pictures.CUT_OFF}"' in text("hermes_constants.py")
    reasons = set(re.findall(r'^    (\w+) = "\1"', text("agent/error_classifier.py"), re.MULTILINE))
    assert pictures.GIVES_UP - reasons <= {"region_blocked"}            # which there is since 1.1
