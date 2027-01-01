"""A picture that the model's provider does not take, with Hermes' own gateway and a real second Hermes: the folder of that one
does not grow with every message that follows, nor does its memory, and the conversation goes on, for everybody in it
(``refusing.py`` beside this file runs it once; every test reads what came of it). A second Hermes that is held, or has no memory
left, answers nobody of the profile."""

from __future__ import annotations

import base64
import io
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

from dsp.broker.turns import REFUSALS
from fakes import marked, stacks

HERE = Path(__file__).resolve().parent
TEXTS = 20                      # after one picture, and after five
FEW = 2
LEFT_OUT = "left out from now on"
FOR_NOW = "This answer is without"
SCENARIOS = {"refused": TEXTS, "refused, five": TEXTS, "one of two": FEW, "too long": 4, "moderated": FEW,
             "an error of its own": FEW, "filtered": FEW, "filtered later": 4, "broken off": FEW, "too large": FEW,
             "one of three is spoiled": FEW, "an outage": 0, "down": FEW, "a wrong key": FEW}
# What a member can do with a text to a conversation that has another one's picture in it, and what can befall the provider
# meanwhile: how many requests that turn takes, and whether it is answered (without the picture).
BENS = {"it writes until the limit": False, "it thinks until the limit": False, "it calls a tool until the limit": False,
        "he stops it": False, "his text is too long": True, "his text is too large": True, "his text is said back to him": True,
        "a filter refuses his text": False, "a filter ends the answer": False, "nothing until the limit, twice": False, "too many requests, twice": True,
        "a wrong key, once": True, "no answer five times": True}
SCENARIOS.update(dict.fromkeys(BENS, FEW))
EVIL = ("he writes on and on", "a filter ends his answers")
SCENARIOS.update(dict.fromkeys(EVIL, 4))
FULL = "no memory left"
PIXELS = "too many pixels"
# What a message and its answer take in Hermes' database, however it writes it (pages of 4 KiB, a journal beside it). Measured
# at the four Hermes this runs with: 0.02 MB, now and then 0.5; a picture takes 4, and 5.3 as text in a request.
A_MESSAGE = 1_000_000
# What the second Hermes keeps for itself, by the names ``OWN`` in ``refusing.py`` has for it.
OWN = ("plugins", "models")


@pytest.fixture(scope="module")
def run(turns):
    return {scenario: [turn for turn in turns if turn["scenario"] == scenario] for scenario in SCENARIOS}


@pytest.fixture(scope="module")
def turns(source):
    """One after the other in one gateway and one second Hermes, and at the end what becomes of that when it is full."""
    folder = Path(tempfile.mkdtemp(prefix="dsp-", dir=os.environ.get("TMPDIR")))
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = str(sock.getsockname()[1])
    env = {name: os.environ[name] for name in ("PATH", "LANG", "PYTHONPATH", "TMPDIR") if name in os.environ}

    def python(script: str, *what: str) -> str:
        done = stacks.run([sys.executable, str(HERE / script), str(folder), *what], 1200, {
            **env, "HERMES_SRC": str(source), "PYTHONDONTWRITEBYTECODE": "1"}, folder / "root")
        if done.returncode:                             # how far it came, and where it stood then
            pytest.fail(f"{script} ended with {done.returncode}:\n{done.stdout[-3000:]}\n{done.stderr[-60_000:]}", pytrace=False)
        return done.stdout
    python("gateway.py", "build", port)
    said = python("refusing.py", "run", port, *(f"{scenario}:{SCENARIOS[scenario]}" for scenario in SCENARIOS), PIXELS, FULL)
    turns = [json.loads(line) for line in said.splitlines() if line[:1] == "{"]
    for before, turn in zip(turns, turns[1:]):
        turn["grew"] = turn["size"] - before["size"]
        print(turn["scenario"], turn["turn"], turn["grew"], turn["requests"], turn["seconds"], turn["memory"], turn["said"][:60])
    unasked = [turn for turn in turns if not turn["requests"] and turn["scenario"] not in (FULL, PIXELS)]     # nothing to do with pictures
    logs = [f"== {log}\n" + "\n".join([line[:400] for line in log.read_text(encoding="utf-8", errors="replace").splitlines()
                                       if "INFO" not in line[:60]][-25:])
            for log in ([*folder.rglob("*.log*")] if unasked else [])]
    assert not unasked, "\n".join([*map(str, unasked[:3]), *logs])
    shutil.rmtree(folder, ignore_errors=True)
    return turns


def texts(run, scenario):
    found = [turn for turn in run[scenario] if turn["turn"].startswith("text")]
    assert len(found) == SCENARIOS[scenario]
    return found


@pytest.mark.parametrize("scenario", SCENARIOS)
def test_a_message_after_it_takes_no_more_room_than_a_message(run, scenario):
    assert [turn["turn"] for turn in texts(run, scenario) if turn["grew"] > A_MESSAGE] == []


@pytest.mark.parametrize("what", OWN)
def test_what_it_keeps_for_itself_it_writes_once(turns, what):
    """What the test above does not count, each file by itself. It may come at any message, or be there before the first; from then
    on it is as large as it was, whatever is written and whichever picture is refused. (The turn at which it comes can see half of
    it.) How large that is says nothing, but there is no picture in it at any turn, nor a piece of one."""
    assert {*turns[0]["own"]} == {*OWN}
    own = [turn["own"][what] for turn in turns if turn["scenario"] not in (FULL, PIXELS)]
    there = [size for size in own if size]
    assert own == [0] * (len(own) - len(there)) + there and len({*there[1:]}) <= 1, own
    assert [(turn["scenario"], turn["turn"]) for turn in turns if what in turn["seen"]] == []


def test_a_picture_in_a_file_is_seen(run):
    """That the test above sees none is because there is none: at the same turns the same look finds one in what the second Hermes
    keeps of them, and it finds a piece of one wherever that begins, by its bytes and as text."""
    kept = [turn for turn in run["refused"] if turn["pictures"]]
    assert kept and all("pictures" in turn["seen"] for turn in kept), run["refused"]
    sent, around = marked.picture(100_000), os.urandom(10_000)
    forms = [sent, *(base64.b64encode(b"head"[:more] + sent) for more in range(3))]
    for at in (0, 1, 2, 3_333, 50_000):
        assert all(marked.is_in(around + form[at:at + 5_000] + around) for form in forms), at
    assert marked.is_in(base64.encodebytes(sent)) and not marked.is_in(around)
    made = os.urandom(100_001)                  # as the smaller one is that Hermes makes of one
    assert not marked.is_in(made)
    marked.know(made)
    assert marked.is_in(around + made + around) and marked.is_in(base64.b64encode(made)) and not marked.is_in(around)


@pytest.mark.parametrize("scenario", SCENARIOS)
def test_no_turn_leaves_anything_that_nobody_reads(run, scenario):
    assert [(turn["turn"], turn["left"]) for turn in run[scenario] if turn["left"]] == []


def test_its_memory_does_not_grow_with_the_messages(turns):
    """One second Hermes for all of them. It may have a quarter of the machine's memory, but no less than 2 GB: after a request it
    is where it was before that, however many went before. Without that one of Hermes 0.23 was at 4 GB with these."""
    of_one = [turn for turn in turns if turn["scenario"] not in (FULL, PIXELS)]
    assert {turn["starts"] for turn in of_one} == {1}
    sizes = [turn["memory"][0] for turn in of_one if turn["memory"]]
    assert len(sizes) == len(of_one)
    first, last = sizes[:len(sizes) // 3], sizes[-len(sizes) // 3:]
    assert max(last) < 1.5 * max(first), [size >> 20 for size in sizes]


def test_nobodys_pictures_end_it_for_everybody(turns):
    """Small files with so many pixels that Hermes, to make them smaller in three conversations at once, would take all the memory there
    is: four in a message. Each is answered, and says so where it is without one, for want of time or of room beside the others; one
    alone Hermes makes smaller. It is the same second Hermes all the time, and Ann, who writes meanwhile, has her answers."""
    said = [turn for turn in turns if turn["scenario"] == PIXELS]
    assert len({turn["starts"] for turn in said}) == 1 and {turn["state"] for turn in said} == {"up"}, said
    assert all(turn["said"].startswith("heard") for turn in said), said
    bens = [turn["said"] for turn in said if turn["turn"].startswith("Ben")]
    assert len(bens) == 9 and all("(" not in answer or LEFT_OUT in answer or FOR_NOW in answer for answer in bens), bens
    alone = [turn for turn in said if turn["turn"].startswith(("one", "and later"))]
    assert len(alone) == 6 and not [turn for turn in alone if "(" in turn["said"]], alone
    assert all(turn["requests"] == [1, 1] for turn in alone if turn["turn"].startswith("one")), alone


def test_a_jpeg_that_goes_through_its_picture_without_end_is_not_unpacked():
    """A pass that says nothing takes 200 bytes, and as long as any other, in which nobody can stop Hermes."""
    from PIL import Image

    from dsp.second import memory

    Image.new("RGB", (640, 640)).save(out := io.BytesIO(), "JPEG", progressive=True)
    jpeg = out.getvalue()
    first, second, third = [found.start() for found in re.finditer(b"\xff\xda", jpeg)][:3]

    def with_more(number):
        return memory.unpacks(jpeg[:second] + jpeg[second:third] * number + jpeg[second:])
    assert first < second and with_more(memory.PASSES) == float("inf")
    assert 640 * 640 * memory.IN_PASSES < with_more(5) < 640 * 640 * memory.IN_PASSES + (1 << 20)


@pytest.mark.parametrize("kind", ["png, transparent", "png", "gif", "jpeg", "jpeg, four colours", "jpeg, in passes", "webp",
                                  "webp, transparent", "thin", "half as thin", "gif, a larger one behind it", "png, packed texts",
                                  "gif, very many words", "jpeg, called a png", "gif, transparent", "gif, transparent, few pixels",
                                  "webp, transparent, a plain shape", "webp, transparent, few pixels", "webp, exact, all edges"])
def test_hermes_takes_no_more_to_make_a_picture_smaller_than_the_plugin_says(source, tmp_path, kind):
    """As its own function does it, with the Pillow it comes with, and the worst picture of each kind. And so much is enough for the
    process that does it in the second Hermes, which has no more than that."""
    def run(*what, **more):
        done = subprocess.run([sys.executable, str(HERE / "unpacking.py"), kind, *what], capture_output=True, timeout=300, cwd=source, env={
            **os.environ, "HERMES_SRC": str(source), "HERMES_HOME": str(tmp_path / "home")}, **more)
        assert done.returncode == 0, done.stderr.decode(errors="replace")[-3000:]
        return done.stdout
    run(str(tmp_path / "picture"))
    seen = json.loads(run(input=(tmp_path / "picture").read_bytes()).splitlines()[-1])
    print(kind, {name: value >> 20 if name in ("said", "took", "file") else value for name, value in seen.items()})
    assert seen["done"] is (kind not in ("thin", "half as thin", "gif, very many words")) and seen["took"] <= seen["said"], seen
    assert "few pixels" in kind or seen["said"] < 4 * seen["took"], seen        # by how much a process grows for little goes by what it had free
    assert seen["apart"] == [seen["done"], seen["fails"]], seen


def test_no_picture_is_said_to_be_smaller_than_the_pillow_of_this_hermes_opens_it():
    """What ``tests/unit/test_second_measure.py`` holds, with another of the many heads."""
    from dsp.second import memory
    from fakes import heads

    seen = heads.compare(40_000, seed=2)
    assert seen.short == [] and seen.bare == [] and min(seen.measured[kind] for kind in memory.FORMATS) > 500, seen
    for name, data in heads.hidden().items():
        assert memory.unpacks(data) == float("inf"), name


def test_one_that_is_full_is_started_anew(turns):
    """All of its memory is taken, twice. The message that finds that out gets an honest word, and at once, and it is not a picture
    that is to blame. One that has room again once that message is gone goes on; where that is too little for the next one, that
    gets an honest word as well, and then it ends, by itself or, where it cannot even do that, by its broker at the time limit. So
    the one after that is answered whatever came before. And however each of them ended, by its own exit, by one of a library that
    got no memory or by the broker, it is counted as one that ended for want of memory; where one is not, this says how it did."""
    said = [turn for turn in turns if turn["scenario"] == FULL]
    ends = said[-1]["ends"]
    print(*ends, sep="\n")                              # to be read wherever this fails
    assert len(said) == 8
    for before, during, after, later in (said[:4], said[4:]):
        assert before["said"].startswith("heard") and before["state"] == "up"
        for turn in (during, after):
            assert turn["said"].startswith(("heard", REFUSALS["ended"], REFUSALS["failed"], REFUSALS["too_long"])), turn
        if during["said"].startswith(REFUSALS["ended"]):
            assert after["said"].startswith("heard") and after["starts"] == before["starts"] + 1, (during, after)
        assert later["said"].startswith("heard") and later["state"] == "up", (during, after, later)
        assert LEFT_OUT not in later["said"]
    assert said[-1]["starts"] > said[0]["starts"]
    counted, ended = said[-1]["ran_out"], said[-1]["starts"] - said[0]["starts"]
    assert turns[0]["ran_out"] == said[0]["ran_out"] == 0
    assert counted == ended == len(ends), f"{counted} of {ended} were counted, and they ended like this:\n" + "\n".join(ends)


@pytest.mark.parametrize("next_one, second_log, before", [
    ("has not begun a log yet", (19, "of the second"), (9, "of the first")), ("has", (21, "of the third"), (19, "of the second")),
    # Each wrote until it was gone, in the same millisecond, of which the broker's log has no fraction; and the third one in the next one.
    ("has not begun a log yet", (20.0004, "of the second"), (10.0004, "of the first")),
    ("has", (20.0014, "of the third"), (20.0004, "of the second"))])
def test_what_one_printed_last_is_read_from_its_own_log(source, tmp_path, next_one, second_log, before):
    """What the test above says where it fails: two are gone, the first after 10 seconds and the second after 20."""
    script = """
import datetime, importlib.util, json, os, sys
from pathlib import Path
spec = importlib.util.spec_from_file_location("refusing", sys.argv[2])
spec.loader.exec_module(refusing := importlib.util.module_from_spec(spec))
broker, logs, began = refusing.whole.ROOT / "plugin-data/ctx_discord_policy/broker", refusing.whole.RUN.parent, 1_800_000_000
broker.mkdir(parents=True)
logs.mkdir(parents=True)
(broker / "broker.log").write_text("".join(
    f"{datetime.datetime.fromtimestamp(began + after):%Y-%m-%d %H:%M:%S},000 INFO members: process {after} is gone: why\\n" for after in (10, 20)))
for name, (after, text) in zip(("second.log", "second.log.1"), json.loads(sys.argv[3])):
    (logs / name).write_text(text)
    os.utime(logs / name, (began + after,) * 2)
print(json.dumps([end.split("\\n")[1] for end in refusing.ends()]))
"""
    done = subprocess.run([sys.executable, "-c", script, str(tmp_path), str(HERE / "refusing.py"), json.dumps([second_log, before])],
                          capture_output=True, text=True, timeout=120, env={**os.environ, "HERMES_SRC": str(source)})
    assert done.returncode == 0, done.stderr[-3000:]
    first, second = json.loads(done.stdout.splitlines()[-1])
    assert second == "of the second" and first == ("(no log of it)" if next_one == "has" else "of the first")


def test_hermes_own_function_around_the_plugins_holds_no_request(source, tmp_path):
    """What of Hermes ``dsp.second.memory`` takes apart, by Hermes' own code: with the collector off, the request is gone."""
    script = """
import gc, sys, weakref
from pathlib import Path
from types import SimpleNamespace
from hermes_cli import middleware, plugins
from dsp.second import memory, pictures
class Request(dict): pass
here = pictures.Pictures(Path(sys.argv[1]))
manager = plugins._delivery_manager()
manager._middleware["llm_execution"] = [here.execution]
memory.gc = SimpleNamespace(collect=lambda: 0, freeze=lambda: None, unfreeze=lambda: None)
gc.collect(); gc.disable()
for fails in (False, True):                 # one that fails is held by Hermes' failure around the failure as well: once more, with
    if fails: memory.gc = gc                # what the collector takes away
    def call(asked):
        if fails: raise ValueError("no")
        return SimpleNamespace(choices=[])
    request = Request(messages=[]); gone = weakref.ref(request)
    try: middleware.run_llm_execution_middleware(request, call, turn_id="t", session_id="s", api_call_count=1)
    except ValueError: pass
    del request
    if fails: middleware.run_llm_execution_middleware(Request(messages=[]), lambda asked: SimpleNamespace(choices=[]), turn_id="t",
                                                      session_id="s", api_call_count=2)
    print("gone" if gone() is None else "still there")
"""
    done = subprocess.run([sys.executable, "-c", script, str(tmp_path)], capture_output=True, text=True, timeout=120, cwd=source, env={
        **os.environ, "PYTHONPATH": os.pathsep.join([str(source), str(HERE.parents[1])]), "HERMES_HOME": str(tmp_path / "home")})
    assert done.stdout.split("\n")[:2] == ["gone", "gone"], done.stdout + done.stderr[-3000:]


def test_the_profile_is_never_held(run):
    assert {turn["state"] for turns in run.values() for turn in turns} == {"up"}


@pytest.mark.parametrize("scenario", ["refused", "one of two", "an error of its own"])
def test_whoever_wrote_is_told_once_and_everybody_goes_on(run, scenario):
    """The answer to the message at which it came out is one, and it says what became of the picture; the two members are
    answered after that as if there had been none."""
    said = [turn["said"] for turn in run[scenario]]
    assert all("heard" in answer for answer in said) and sum(LEFT_OUT in answer for answer in said) == 1
    first = next(turn for turn in run[scenario] if LEFT_OUT in turn["said"])
    assert first["requests"][-1] == 0 and "You are asked without them" in first["last"]
    after = run[scenario][run[scenario].index(first) + 1:]
    assert after and all(turn["requests"] == [int(scenario == "one of two")] for turn in after)


@pytest.mark.parametrize("scenario, tries", [
    ("refused, five", (0, 1, 2, 3, 6, 7, 14, 15)),      # taken until then: 0, 1, 3, 7 of the messages of each of the two
    ("too long", (0, 1)), ("moderated", (0, 1)),        # never taken, and what the provider says is about the text, or the key
    ("broken off", (1,))])                      # twice with the first message, as Hermes asks again by itself
def test_what_may_be_another_time_is_tried_again_less_and_less_often(run, scenario, tries):
    assert all("heard" in turn["said"] and LEFT_OUT not in turn["said"] for turn in run[scenario])
    tried = tuple(number for number, turn in enumerate(texts(run, scenario)) if turn["requests"][0])
    assert tried == tries
    for number, turn in enumerate(texts(run, scenario)):
        assert (FOR_NOW in turn["said"]) == (number in tried) and turn["requests"][-1] == 0
    if scenario == "refused, five":
        first = texts(run, scenario)[0]
        assert first["requests"] == [5, 0] and "5 pictures" in first["said"] and "You are asked without them" in first["last"]


@pytest.mark.parametrize("scenario", BENS)
def test_what_one_member_writes_costs_the_other_no_picture(run, scenario):
    """Ann's was taken. Whatever comes of Ben's message, hers is in the next request again, and nobody is told that it is out."""
    first, *bens, text, last = run[scenario]
    answered, twice = BENS[scenario], scenario == "nothing until the limit, twice"
    assert first["requests"] == [1] and all(turn["said"].startswith("heard") == answered for turn in bens)
    if answered:                                # and without it: he reads so, and the model too
        assert all(FOR_NOW in turn["said"] and turn["requests"][-1] == 0 and "asked without them" in turn["last"] for turn in bens)
    new = scenario == "a wrong key, once"       # with one of his own
    if twice:                                   # that can be the picture: one answer without, and it is there again
        assert text["requests"] == [0] and FOR_NOW in text["said"]
    else:
        assert text["requests"] == [1 + new] and FOR_NOW not in text["said"]
    assert last["requests"] == [1 + new] and FOR_NOW not in last["said"]
    assert text["said"].startswith("heard") and last["said"].startswith("heard")
    assert not [turn for turn in run[scenario] if LEFT_OUT in turn["said"]]


@pytest.mark.parametrize("scenario, tried", [("he writes on and on", [1, 1, 0, 1, 0, 0, 0, 1]),
                                             ("a filter ends his answers", [1, 1, 1, 0, 0, 0, 1, 0])])
def test_however_often_he_writes_it_is_his_answers_that_are_without_it(run, scenario, tried):
    """Hers have it. But for one: where his second in a row got no answer, Hermes puts that text to her next message, and so
    that comes without the picture instead of not at all."""
    turns = run[scenario]
    assert [turn["requests"][0] for turn in turns if turn["turn"].startswith("Ben")] == tried
    hers = [(before, turn) for before, turn in zip(turns, turns[1:]) if turn["turn"].startswith("text")]
    assert len(hers) == 4 and all(turn["said"].startswith("heard") for _, turn in hers) and LEFT_OUT not in str(turns)
    without = [turn for before, turn in hers if turn["requests"] != [1] or FOR_NOW in turn["said"]]
    assert without == ([hers[0][1]] if scenario == "a filter ends his answers" else [])


@pytest.mark.parametrize("scenario, waits", [("it writes until the limit", 0), ("it thinks until the limit", 0),
                                             ("nothing until the limit, twice", 1)])
def test_a_model_at_work_is_heard(run, scenario, waits):
    assert run[scenario][1]["waits"] == waits


def test_one_that_the_providers_filter_answers_is_said_to_be_the_reason(run):
    first = next(turn for turn in run["filtered"] if turn["turn"] == "look at this")
    assert first["said"].startswith("(A picture") and LEFT_OUT in first["said"] and first["requests"] == [1]
    assert all(turn["said"].startswith("heard") and turn["requests"] == [0] and LEFT_OUT not in turn["said"]
               for turn in texts(run, "filtered"))


def test_one_that_was_taken_before_is_left_out_of_an_answer_after_two_that_were_none(run):
    said = [turn["said"] for turn in texts(run, "filtered later")]
    assert [answer.startswith("heard") for answer in said] == [False, False, True, False]         # by one and the other in turn
    assert [FOR_NOW in answer for answer in said] == [False, False, True, False] and LEFT_OUT not in "".join(said)


def test_one_that_is_too_large_is_made_smaller_as_hermes_does(run):
    """With each message anew before Hermes 1.0; since then it keeps the smaller one."""
    assert run["too large"][0]["requests"] == [1, 1]
    assert all(turn["said"].startswith("heard") and turn["requests"][-1] == 1 and LEFT_OUT not in turn["said"]
               for turn in run["too large"])


def test_one_that_cannot_be_made_smaller_costs_itself_and_no_other(run):
    """The two others are there, smaller, in the same answer and in those after it."""
    first, *later = run["one of three is spoiled"]
    assert first["requests"] == [3, 2] and first["said"].startswith("heard") and "could not be made smaller" in first["said"]
    assert first["said"].count(LEFT_OUT) == 1 and "2 pictures" not in first["said"]
    assert all(turn["said"].startswith("heard") and turn["requests"][-1] == 2 and "(" not in turn["said"] for turn in later), later


def test_hermes_asks_the_plugin_wherever_it_would_unpack_a_picture(source, tmp_path):
    """Its agent, by the name that everything in Hermes calls that makes one smaller; and what makes a PNG of a WebP on its way in, for
    a model on Hermes' own local server, which takes none."""
    done = subprocess.run([sys.executable, "-c", """
import sys
from pathlib import Path
from dsp.second import memory, smaller
from run_agent import AIAgent
from agent import image_routing
apart, asked = smaller.Apart(memory.Memory(), memory.unpacks), []
apart.take_over(lambda messages, **how: asked.append(how) or True, lambda raw: asked.append(raw) or b"png")
assert apart.there and AIAgent._try_shrink_image_parts_in_messages([], max_dimension=5) is True
file = Path(sys.argv[1])
file.write_bytes(b"RIFF" + bytes(4) + b"WEBPVP8 ")
assert image_routing._file_to_data_url(file).startswith("data:image/webp;")
image_routing._accepted_mimes = lambda: frozenset(["image/png"])
assert image_routing._file_to_data_url(file) == "data:image/png;base64,cG5n"
assert asked == [{"max_dimension": 5}, file.read_bytes()]
""", str(tmp_path / "a.webp")], capture_output=True, text=True, timeout=300, cwd=source, env={
        **os.environ, "PYTHONPATH": os.pathsep.join([str(source), str(HERE.parents[1])]), "HERMES_HOME": str(tmp_path / "home")})
    assert done.returncode == 0, done.stderr[-3000:]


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
    from dsp.second import home, memory, pictures

    def text(file):
        return (source / file).read_text(encoding="utf-8")
    assert int(re.search(r'"api_max_retries": (\d+)', text("hermes_cli/config_defaults.py"))[1]) == pictures.ATTEMPTS
    assert f'PARTIAL_STREAM_STUB_ID = "{pictures.CUT_OFF}"' in text("hermes_constants.py")
    reasons = set(re.findall(r'^    (\w+) = "\1"', text("agent/error_classifier.py"), re.MULTILINE))
    assert (pictures.GIVES_UP | pictures.ABOUT_IT) - reasons <= {"region_blocked"}              # which there is since 1.1
    assert '"on_stream_delta"' in text("hermes_cli/plugins.py")
    assert int(re.search(r"^MAX_REQUEST_BYTES = ([\d_]+)", text("gateway/platforms/api_server.py"), re.MULTILINE)[1]) == memory.MOST
    assert "def _looks_like_image_content_rejection(error_body: str)" in text("agent/message_sanitization.py")
    # Where it unpacks pictures to make them smaller, which the plugin does in its place: at these two failures, and nowhere else on the
    # way of a member's message.
    recovers = (text("agent/turn_recovery.py") + (text("agent/turn_overflow.py") if "shrink" in text("agent/turn_overflow.py") else ""))
    flag = "_retry.image_shrink_retry_attempted"                    # once, in the place itself or in a function of its own
    there = [f"FailoverReason.image_too_large and not {flag}:\n        {flag} = True\n"]
    apart = ["FailoverReason.image_too_large and _shrink_oversized_images(", f"    if {flag}:\n        return False\n    {flag} = True\n"]
    assert any(all(part in recovers for part in form) for form in (there, apart))
    assert recovers.count("shrink_image_parts_in_messages(") + recovers.count("shrink_and_cache_image_parts(") <= 2
    assert recovers.count("_shrink_oversized_images(") in (0, 2)            # the function and the one place that calls it
    assert pictures.SMALLER == {"image_too_large", "payload_too_large"} <= reasons
    (one_at_a_time,) = home.ONE_AT_A_TIME               # and where another model describes pictures
    assert f'"{one_at_a_time}", "max_concurrency", int' in text("tools/vision_tools.py")
    assert f"0.5), {memory.LEAST})" in text("tools/vision_tools.py")
    assert pictures.TOO_LONG <= pictures.GIVES_UP and not pictures.TOO_LONG & pictures.ABOUT_IT
    assert '"plugins", "stream_reasoning_deltas"' in text("agent/plugin_stream_hooks.py")
