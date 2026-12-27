"""What a member's turn takes along into the second Hermes: the channel's history for the tool that reads it there
(``dsp.second.history``, ``dsp.second.history_tool``) and what is attached to the message (``dsp.second.attachments``). The
broker is stood in for; with a real gateway and a real second Hermes: ``tests/second_hermes/test_members_turn.py``."""

from __future__ import annotations

import ast
import asyncio
import base64
import contextlib
import json
import os
import sys
import threading
import time
from pathlib import Path
from types import ModuleType, SimpleNamespace

import pytest
from unit.test_second_hermes import (  # noqa: F401  (fixtures)
    ANN,
    BEN,
    CHAN,
    GUILD,
    KEY,
    applied,
    dispatch,
    message,
    running,
    said,
    world,
)

from dsp import hermes_api, tools
from dsp.instance import Instance
from dsp.managed import withdraw
from dsp.policy import hooks
from dsp.second import attachments, front, history, history_tool, home, mark, profiles, relay
from dsp.second.attachments import File

THREAD, OTHER = "400000000000000002", "400000000000000009"
PNG = b"\x89PNG\r\n\x1a\n" + b"p" * 40
JPEG = b"\xff\xd8\xff" + b"j" * 60
posix = pytest.mark.skipif(os.name != "posix", reason="links and FIFOs as POSIX has them")


def marked(text, user=ANN, id="m1", key=KEY, channel=CHAN, files=()):
    return mark.add(text, key, message=id, user=user, guild=GUILD, channel=channel, files=files)


# ── the tool in the second Hermes ────────────────────────────────────────────────────────────────────

@pytest.fixture
def second(running, monkeypatch, tmp_path):  # noqa: F811
    """The tool as the second Hermes runs it: its files alone, called while the broker is asked. ``session`` is what Hermes
    knows the conversation by; the relay's is ``s1``."""
    there = profiles.member_folder(running.world.root, "members") / "run"
    there.mkdir(parents=True)

    @contextlib.contextmanager
    def in_hermes(session="s1", platform="api_server"):
        env = {"HERMES_SESSION_CHAT_ID": session, "HERMES_SESSION_PLATFORM": platform}
        context, constants = ModuleType("gateway.session_context"), ModuleType("hermes_constants")
        context.get_session_env = lambda name, default="": env.get(name, default)
        constants.get_hermes_home = lambda: there / "hermes"
        with monkeypatch.context() as hermes:       # for the tool alone: the relay must not take this for Hermes
            for name, module in {"gateway": ModuleType("gateway"), "gateway.session_context": context,
                                 "hermes_constants": constants}.items():
                hermes.setitem(sys.modules, name, module)
            yield

    handlers, hooks = [], {}
    package = ModuleType("the_plugin")
    package.__path__ = [str(tmp_path / "the_plugin")]
    for name, text in history.plugin_files().items():
        file = tmp_path / "the_plugin" / Path(name).name
        file.parent.mkdir(exist_ok=True)
        file.write_text(text, encoding="utf-8")
    monkeypatch.setitem(sys.modules, "the_plugin", package)
    monkeypatch.delitem(sys.modules, "the_plugin.pictures", raising=False)
    exec(compile((tmp_path / "the_plugin" / "__init__.py").read_text(encoding="utf-8"), "__init__.py", "exec"), package.__dict__)
    with in_hermes():
        package.register(SimpleNamespace(register_tool=lambda **kw: handlers.append(kw), register_middleware=hooks.__setitem__,
                                         register_hook=hooks.__setitem__))
    (tool,) = handlers
    answers = []

    def ask(session="s1", args=None, platform="api_server"):
        with in_hermes(session, platform):
            answers.append(json.loads(tool["handler"]({} if args is None else args, task_id="t")))
    running.broker.meanwhile = ask
    return SimpleNamespace(running=running, ask=ask, answers=answers, run=there, tool=tool, facts=running.world.facts,
                           in_hermes=in_hermes, hooks=hooks,
                           place=there.joinpath("hermes", *history_tool.PLACE),
                           turn=lambda text, session="s1": said(running, text, session=session))


def facts(count=3, channel=CHAN, author=ANN, guild=GUILD, parent=None, word="words of this channel", **more):
    return {"guild_id": guild, "channel_id": channel, "parent_channel_id": parent, "author_id": author,
            "written_at": time.time(), "quotes_operator": "[for operators]", "history": {
                "available": True, "denied": False, "reason": "", "max_limit": 100, "messages": [
                    {"id": f"97000000000000{number:04}", "author": "Ann", "at": "2026-12-25T10:00Z", "text": f"{word} {number}",
                     "attachments": []} for number in range(count, 0, -1)]}, **more}


def test_the_tool_answers_with_the_history_of_the_messages_channel(second):
    second.facts["m1"] = facts()
    assert second.turn(marked("what was said", key=second.running.key)) == "heard: what was said"
    (answer,) = second.answers
    assert answer["channel_id"] == CHAN and answer["count"] == 3
    assert [answer["content"].index(f"> words of this channel {number}") for number in (1, 2, 3)] == sorted(
        answer["content"].index(f"> words of this channel {number}") for number in (1, 2, 3))       # oldest first
    assert "for operators" not in json.dumps(answer)


def test_it_says_what_the_tool_in_the_gateway_says(second, monkeypatch):
    """The same limits, the same words, the same refusals."""
    env = {"HERMES_SESSION_PLATFORM": "discord", "HERMES_SESSION_MESSAGE_ID": "970000000000000001"}
    monkeypatch.setattr(tools.hermes_api, "session_env", lambda name: env.get(name, ""))
    root = second.running.world.root
    known = facts(count=30)
    known["history"]["max_limit"] = 25
    denied = facts()
    denied["history"].update(available=False, denied=True, reason="switched off in this server")
    for found, args in ((known, {}), (known, {"limit": 3}), (known, {"limit": 100}), (known, {"limit": 101}),
                        (known, {"channel": OTHER}), (denied, {}), (facts(count=0), {})):
        second.facts["m1"] = second.facts["970000000000000001"] = found
        second.running.broker.meanwhile = lambda args=args: second.ask(args=args)
        second.turn(marked("hello", key=second.running.key))
        assert second.answers[-1] == json.loads(tools.history_answer(root, args))
    assert len(second.answers) == 7


def test_nobody_in_another_conversation_gets_it_and_it_is_gone_with_the_turn(second):
    second.facts["m1"] = facts()
    second.running.broker.meanwhile = lambda: [second.ask(session=other) for other in ("s2", "", "s1 ", "../s1", "s1~deadbeef")]
    second.turn(marked("hello", key=second.running.key))
    assert [answer.get("status") for answer in second.answers] == ["unavailable"] * 4 + [None]      # begun anew: the same one
    second.ask()
    assert second.answers[-1]["status"] == "unavailable" and list(second.place.iterdir()) == []


def test_two_conversations_at_once_get_their_own(second):
    second.facts.update(m1=facts(word="of the one"), m2=facts(channel=OTHER, author=BEN, word="of the other"))
    there, asked = threading.Barrier(3), threading.Event()
    second.running.broker.meanwhile = lambda: (there.wait(30), asked.wait(60))
    turns = [threading.Thread(target=second.turn, args=(text, session)) for text, session in (
        (marked("a", key=second.running.key), "s1"), (marked("b", user=BEN, id="m2", channel=OTHER, key=second.running.key), "s2"))]
    for turn in turns:
        turn.start()
    there.wait(30)
    second.ask(session="s1")
    second.ask(session="s2")
    asked.set()
    for turn in turns:
        turn.join(60)
    assert ["of the one" in second.answers[0]["content"], "of the other" in second.answers[0]["content"]] == [True, False]
    assert ["of the one" in second.answers[1]["content"], "of the other" in second.answers[1]["content"]] == [False, True]


@pytest.mark.parametrize("what, changed", [
    ("another channel", {"channel": OTHER}), ("another server", {"guild": "200000000000000009"}),
    ("another person", {"author": BEN}), ("no channel", {"channel": None}), ("a thread of another channel", {
        "channel": THREAD, "parent": OTHER})])
def test_what_was_written_down_of_something_else_is_not_used(second, what, changed):
    second.facts["m1"] = facts(**changed)
    second.turn(marked("hello", key=second.running.key))
    assert second.answers[0]["status"] == "unavailable" and "words of" not in json.dumps(second.answers)


def test_in_a_thread_it_is_the_threads(second):
    """The mark names the parent, whose route it is; the listener writes down both."""
    second.facts["m1"] = facts(channel=THREAD, parent=CHAN)
    second.turn(marked("hello", key=second.running.key))
    assert second.answers[0]["channel_id"] == THREAD and second.answers[0]["count"] == 3


@pytest.mark.parametrize("how", ["several people", "nothing written down", "too old", "a message of nobody"])
def test_without_a_snapshot_the_tool_says_so(second, how):
    key = second.running.key
    second.facts["m1"] = facts(written_at=time.time() - 901) if how == "too old" else facts()
    text = marked("hello", key=key)
    if how == "several people":
        second.facts["m2"] = facts(author=BEN)
        text += marked("hello", user=BEN, id="m2", key=key)
    elif how == "nothing written down":
        second.facts.clear()
    elif how == "a message of nobody":
        text = marked("hello", user="", id="", key=key)
    assert second.turn(text).startswith("heard")
    assert second.answers[0]["status"] == "unavailable" and "words of" not in json.dumps(second.answers)


def test_of_two_messages_of_one_person_the_last_ones_counts(second):
    second.facts.update(m1=facts(count=1, quotes_member="[of one]"), m2=facts(count=2, quotes_member="[of two]"))
    second.turn(marked("one", key=second.running.key) + "\n" + marked("two", id="m2", key=second.running.key))
    assert second.answers[0]["count"] == 2
    assert "[of " not in second.running.broker.asked[0]["system"]           # which of them quoted it, nobody could tell


def test_what_an_earlier_turn_left_is_taken_away_first(second):
    """A gateway that was killed took nothing away, and the next message may be of somebody else, or of nobody."""
    left = {"until": time.time() + 900, "channel_id": CHAN, "max_limit": 100, "entries": ["> words of the turn before"]}
    second.place.mkdir(parents=True)
    for session in ("s1", "of nobody any more"):
        (second.place / history_tool.file_name(session)).write_text(json.dumps(left), encoding="utf-8")
    second.ask()
    assert "words of the turn before" in second.answers.pop()["content"]                    # it would be read
    second.turn(marked("hello", key=second.running.key))
    assert second.answers[0]["status"] == "unavailable"
    until = time.monotonic() + 20
    while list(second.place.iterdir()) and time.monotonic() < until:        # the others' beside the turn
        time.sleep(0.01)
    assert list(second.place.iterdir()) == []
    (second.place / history_tool.file_name("s1")).write_text(json.dumps(left), encoding="utf-8")
    second.turn(marked("hello again", id="m2", key=second.running.key))                     # and not only the first time
    assert second.answers[1]["status"] == "unavailable"


def test_what_cannot_be_taken_away_ends_the_turn(second, monkeypatch):
    def refused(run, name):
        raise PermissionError(name)
    monkeypatch.setattr(history, "_remove", refused)
    assert second.turn(marked("hello", key=second.running.key)) == hooks.TURN_REFUSED and second.running.broker.asked == []


@pytest.mark.parametrize("written", [True, False])
def test_the_next_turns_snapshot_stays_when_the_one_before_ends_late(tmp_path, written):
    """Hermes gives a turn up and begins the next one of the conversation, while the relay still ends the first."""
    (tmp_path / "run").mkdir()
    until = time.time() + 900
    first, second = (history.Snapshot(tmp_path / "run", "s1", {"refusal": word}, until) for word in ("one", "two"))
    folder = tmp_path.joinpath("run", "hermes", *history_tool.PLACE)
    first.begin()
    if written:
        first.write()
    second.begin()
    assert list(folder.iterdir()) == []
    first.write()                                       # its last sign of life
    assert list(folder.iterdir()) == []
    second.write()
    first.end()
    assert json.loads((folder / history_tool.file_name("s1")).read_text(encoding="utf-8"))["refusal"] == "two"
    second.end()
    assert list(folder.iterdir()) == []


def test_a_turn_that_was_given_up_and_comes_late_leaves_the_place_to_the_next_one(tmp_path):
    """The later message may be of somebody who may not read what the earlier one's sender may."""
    (tmp_path / "run").mkdir()
    folder, until = tmp_path.joinpath("run", "hermes", *history_tool.PLACE), time.time() + 900
    earlier, later = (history.Snapshot(tmp_path / "run", "s1", {"refusal": str(n)}, until, n) for n in (1, 2))
    later.begin()
    later.write()
    earlier.begin()
    earlier.write()
    earlier.end()
    assert json.loads((folder / history_tool.file_name("s1")).read_text(encoding="utf-8"))["refusal"] == "2"


def test_however_much_lies_there_no_turn_waits_for_it(tmp_path, monkeypatch):
    """How much that is, is up to the second Hermes. What the turns of this process put there stays."""
    run = tmp_path / "run"
    folder = run.joinpath("hermes", *history_tool.PLACE)
    folder.mkdir(parents=True)
    for number in range(50):
        (folder / f"{number}.json").touch()
    (folder / "a folder").mkdir()
    going, sweep, scandir = threading.Event(), history._sweep, os.scandir

    def seen_and_gone(where):
        entries = list(scandir(where))
        os.unlink(folder / next(entry.name for entry in entries if entry.name.endswith("7.json")))
        return contextlib.nullcontext(entries)
    monkeypatch.setattr(history, "os", SimpleNamespace(**{**vars(os), "scandir": seen_and_gone}))
    monkeypatch.setattr(history, "_sweep", lambda *args: (going.wait(30), sweep(*args)))
    turn = history.Snapshot(run, "s1", {"refusal": "one"}, time.time() + 900)
    turn.begin()
    turn.write()
    assert len(list(folder.iterdir())) == 52            # it did not wait
    going.set()
    until = time.monotonic() + 20
    while len(list(folder.iterdir())) > 2 and time.monotonic() < until:
        time.sleep(0.01)
    assert {file.name for file in folder.iterdir()} == {"a folder", history_tool.file_name("s1")}


def test_a_disk_that_is_full_costs_the_history_and_not_the_answer(second, monkeypatch):
    from dsp.broker import second_hermes

    def full(*_):
        raise OSError(28, "No space left on device")
    monkeypatch.setattr(second_hermes, "put", full)
    second.facts["m1"] = facts()
    assert second.turn(marked("hello", key=second.running.key)) == "heard: hello"
    assert second.answers[0]["status"] == "unavailable"


def test_with_the_very_first_message_it_comes_once_there_is_a_folder(second):
    """The broker makes it when it starts the second Hermes, which is while the message waits."""
    second.facts["m1"] = facts()
    second.run.rmdir()
    second.running.broker.first = second.run.mkdir

    def meanwhile():
        until = time.monotonic() + 30
        while not list(second.place.glob("*.json")) and time.monotonic() < until:
            time.sleep(0.01)
        second.ask()
    second.running.broker.meanwhile = meanwhile
    second.turn(marked("hello", key=second.running.key))
    assert second.answers[0]["count"] == 3


@pytest.mark.parametrize("there", ["", "half", "[1]", '{"until": "soon"}', '{"until": 9e12}', '{"until": 9e12, "entries": 5}', None])
def test_the_tool_never_raises(second, there):
    file = second.place / history_tool.file_name("s1")
    second.place.mkdir(parents=True)
    file.mkdir() if there is None else file.write_text(there, encoding="utf-8")
    second.ask()
    assert second.answers[0]["status"] == "unavailable" and second.answers[0]["error"]


def test_the_tool_is_for_the_conversations_of_its_api_alone(second):
    second.place.mkdir(parents=True)
    (second.place / history_tool.file_name("s1")).write_text(json.dumps({
        "until": time.time() + 900, "channel_id": CHAN, "max_limit": 100, "entries": ["> words"]}), encoding="utf-8")
    second.ask()
    assert second.answers[-1]["count"] == 1
    for platform in ("", "discord", "cron", "cli"):
        second.ask(platform=platform)
        assert second.answers[-1]["status"] == "unavailable"


@posix
@pytest.mark.parametrize("which", ["plugin-data", "plugin-data/ctx_discord_policy", "plugin-data/ctx_discord_policy/history"])
def test_a_link_in_the_second_hermes_folder_leads_the_gateway_nowhere(second, tmp_path, which):
    outside = tmp_path / "outside"
    outside.mkdir()
    (outside / history_tool.file_name("s1")).write_text("the operator's", encoding="utf-8")
    link = second.run / "hermes" / which
    link.parent.mkdir(parents=True)
    link.symlink_to(outside)
    second.facts["m1"] = facts()
    second.turn(marked("hello", key=second.running.key))
    assert [file.name for file in outside.iterdir()] == [history_tool.file_name("s1")]
    assert (outside / history_tool.file_name("s1")).read_text(encoding="utf-8") == "the operator's"


def test_the_plugin_in_the_second_hermes_is_four_files_that_need_nothing_of_this_one(world):  # noqa: F811
    files = {**home.make(world.home("members"))["files"], **history.plugin_files()}
    assert f"name: {history.NAME}\n" in files[f"plugins/{history.NAME}/plugin.yaml"]
    assert home.make(world.home("members"))["env"]["HERMES_VISION_MAX_CONCURRENCY"] == "1"
    ours = json.loads(files["config.yaml"])
    assert ours["plugins"]["enabled"] == [history.NAME] and history_tool.TOOLSET in ours["platform_toolsets"]["api_server"]
    assert {Path(name).name for name in history.plugin_files()} == {"plugin.yaml", "__init__.py", "pictures.py", "memory.py", "smaller.py"}
    # What each takes from elsewhere: the first reads, and no more, the second keeps a file of its own beside that, the third
    # can end the process, the fourth begins others. No connection.
    for name, hermes, beside in (("__init__.py", {"gateway", "hermes_constants"}, {"pictures"}),
                                 ("pictures.py", {"agent"}, {"Apart", "Memory", "cut", "is_so", "ran_out", "tidy", "unpacks", "weight"}),
                                 ("memory.py", {"PIL"}, set()), ("smaller.py", set(), set())):
        nodes = [node for node in ast.walk(ast.parse(files[f"plugins/{history.NAME}/{name}"]))
                 if isinstance(node, (ast.Import, ast.ImportFrom))]
        here = [node for node in nodes if isinstance(node, ast.ImportFrom) and node.level]
        assert {alias.name for node in here for alias in node.names} == beside and all(node.level == 1 for node in here)
        taken = {(node.module if isinstance(node, ast.ImportFrom) else alias.name).split(".")[0]
                 for node in nodes if node not in here for alias in node.names}
        assert taken - set(sys.stdlib_module_names) == hermes
        assert not taken & {"socket", "subprocess", "urllib", "http", "ctypes", "shutil", *(("os",) if name == "__init__.py" else ())} - {"subprocess" if name == "smaller.py" else ""}
    # And the process that makes the configuration has nothing of this package but the one file.
    made_by = ast.parse(Path(home.__file__).read_text(encoding="utf-8"))
    assert {node.level for node in ast.walk(made_by) if isinstance(node, ast.ImportFrom) and node.level} == {2}


# ── attachments: in the front ────────────────────────────────────────────────────────────────────────

@pytest.fixture
def cache(world):  # noqa: F811
    folder = world.root / "cache" / "images"
    folder.mkdir(parents=True)
    return folder


def homes(world):  # noqa: F811
    return front.homes_of_pictures("members", world.root)


def picture(folder, name="img_0123456789ab.png", data=PNG):
    (folder / name).write_bytes(data)
    return str(folder / name)


def event_with(urls, kinds, quoted=None, names=None):
    event = message("look")
    event.media_urls, event.media_types = list(urls), list(kinds)
    event.media_text_inlined, event.media_filenames = list(quoted or [False] * len(urls)), list(names or [])
    return event


def sent(second, files, text="look", **more):
    """What the second Hermes is asked for a message with ``files``: the text, and the pictures as bytes."""
    answer = second.turn(marked(text, key=second.running.key, files=files, **more))
    if not second.running.broker.asked:
        return answer, []
    user = second.running.broker.asked[-1]["user"]
    if isinstance(user, str):
        return user, []
    (only,) = user
    assert only["role"] == "user" and only["content"][0]["type"] == "text"
    urls = [part["image_url"]["url"] for part in only["content"][1:]]
    assert all(part["type"] == "image_url" for part in only["content"][1:])
    return only["content"][0]["text"], [(url.split(";")[0][5:], base64.b64decode(url.split(",")[1])) for url in urls]


def test_a_picture_goes_from_the_front_to_the_model(second, cache, monkeypatch):
    applied(second.running.world)
    event = event_with([picture(cache)], ["image/png"])
    result, _ = dispatch(second.running.world, event, monkeypatch=monkeypatch)
    assert event.media_urls == [] and "img_" not in result["text"].split("\u27e6")[0]
    second.turn(result["text"])
    (asked,) = second.running.broker.asked[-1]["user"]
    assert [part["type"] for part in asked["content"]] == ["text", "image_url"] and asked["content"][0]["text"] == "look"
    assert asked["content"][1]["image_url"]["url"] == "data:image/png;base64," + base64.b64encode(PNG).decode()
    assert str(cache) not in json.dumps(second.running.broker.asked) and "dsp." not in json.dumps(second.running.broker.asked)


def test_two_attachments_and_what_is_said_of_those_nobody_can_read(second, cache):
    urls = [picture(cache), picture(cache, "img_1.jpg", JPEG), "/c/documents/doc_0123456789ab_plan [v2].pdf",
            "/c/documents/doc_0123456789ab_notes.txt", "/c/audio/audio_1.ogg"]
    files = attachments.noted(event_with(urls, ["image/png", "image/png", "application/pdf", "text/plain", "audio/ogg"],
                                         quoted=[False, False, False, True, False]), homes(second.running.world))
    text, pictures = sent(second, files, "look\n\n[Content of notes.txt]:\nthe notes")
    assert pictures == [("image/png", PNG), ("image/jpeg", JPEG)]           # what they are, not what Discord called them
    assert text.startswith("look\n\n[Content of notes.txt]:\nthe notes\n\n[") and text.count("cannot be read here") == 2
    assert "plan" in text and "application/pdf" in text and "audio/ogg" in text and text.count("notes.txt") == 1
    assert "/c/" not in text and "doc_0123456789ab" not in text


def test_a_picture_that_went_away_between_the_front_and_the_turn(second, cache):
    path = picture(cache)
    files = attachments.noted(event_with([path, picture(cache, "img_2.png")], ["image/png"] * 2), homes(second.running.world))
    os.unlink(path)
    text, pictures = sent(second, files)
    assert pictures == [("image/png", PNG)] and text == f"look\n\n[{attachments.GONE}: image/png.]"


@pytest.mark.parametrize("url", ["https://cdn.example/a.png", "", "img_1.png", "../cache/images/img_1.png"])
def test_only_what_is_in_the_cache_is_noted_as_there(world, cache, url):  # noqa: F811
    picture(cache, "img_1.png")
    outside = world.root / "a.png"
    outside.write_bytes(PNG)
    inner = cache / "deeper"
    inner.mkdir()
    for path in (url, str(outside), picture(inner), f"{cache}/../../a.png", f"{cache}/.."):
        (file,) = attachments.noted(event_with([path], ["image/png"]), homes(world))
        assert file.place == "" and attachments.taken([file], homes(world))[0].data == b""


def _at(world, name, **changed):  # noqa: F811
    """A picture as the front notes it, changed to what no front would write."""
    folder = world.root / "cache" / "images"
    (file,) = attachments.noted(event_with([picture(folder)], ["image/png"]), homes(world))
    secret = world.root / "secret.png"
    secret.write_bytes(PNG)
    itself = attachments._itself(os.lstat(secret))
    return {"..": File("", "image/png", False, "bot", "cache/images", "../../secret.png", itself),
            "an absolute path": File("", "image/png", False, "bot", "cache/images", str(secret), itself),
            "a cache that is none": File("", "image/png", False, "bot", "", "secret.png", itself),
            "a cache above": File("", "image/png", False, "bot", "cache/images/../..", "secret.png", itself),
            "nobody's home": File("", "image/png", False, "members", "cache/images", file.file, file.itself),
            "a name with a zero": File("", "image/png", False, "bot", "cache/images", file.file + "\0", file.itself),
            "the folder itself": File("", "image/png", False, "bot", "cache/images", ".", file.itself),
            "another file's identity": File("", "image/png", False, "bot", "cache/images", file.file, itself),
            "no identity": File("", "image/png", False, "bot", "cache/images", file.file, "")}[name]


@pytest.mark.parametrize("name", ["..", "an absolute path", "a cache that is none", "a cache above", "nobody's home",
                                  "a name with a zero", "the folder itself", "another file's identity", "no identity"])
def test_no_mark_leads_the_relay_to_another_file(second, cache, name):
    text, pictures = sent(second, [_at(second.running.world, name)])
    assert pictures == [] and attachments.GONE in text


@posix
@pytest.mark.parametrize("what", ["a link to it", "a link elsewhere", "another picture", "a FIFO", "a folder", "longer", "shorter"])
def test_another_file_in_the_place_of_the_picture_is_not_read(second, cache, what):
    """As the picture of another channel would be, or one of the operator's files."""
    path = picture(cache)
    files = attachments.noted(event_with([path], ["image/png"]), homes(second.running.world))
    elsewhere = second.running.world.root / "elsewhere.png"
    os.rename(path, elsewhere) if what == "a link to it" else os.unlink(path)
    if what.startswith("a link"):
        if what == "a link elsewhere":
            elsewhere.write_bytes(PNG)
        os.symlink(elsewhere, path)
    elif what == "a FIFO":
        os.mkfifo(path)
    elif what == "a folder":
        os.mkdir(path)
    else:
        Path(path).write_bytes({"another picture": PNG, "longer": PNG + b"more", "shorter": PNG[:-1]}[what])
    text, pictures = sent(second, files)
    assert pictures == [] and attachments.GONE in text


@posix
@pytest.mark.parametrize("what", ["a link to it", "a FIFO"])
def test_what_takes_the_pictures_place_after_the_look_at_it_is_not_read_either(world, cache, monkeypatch, what):  # noqa: F811
    path = picture(cache)
    (file,) = attachments.noted(event_with([path], ["image/png"]), homes(world))
    before = os.lstat(path)
    os.rename(path, world.root / "elsewhere.png")
    os.symlink(world.root / "elsewhere.png", path) if what == "a link to it" else os.mkfifo(path)
    monkeypatch.setattr(attachments, "os", SimpleNamespace(**{**vars(os), "lstat": lambda _: before}))
    read = []
    thread = threading.Thread(target=lambda: read.append(attachments._read(file, homes(world))), daemon=True)
    thread.start()
    thread.join(20)                                     # nobody ever writes into the FIFO
    assert read == [None]


@posix
def test_a_cache_the_operator_put_elsewhere_is_the_cache(second, tmp_path):
    elsewhere = tmp_path / "large disk"
    elsewhere.mkdir()
    (second.running.world.root / "image_cache").symlink_to(elsewhere)
    path = str(second.running.world.root / "image_cache" / "img_1.png")
    Path(path).write_bytes(PNG)
    files = attachments.noted(event_with([path], ["image/png"]), homes(second.running.world))
    assert sent(second, files)[1] == [("image/png", PNG)]


@pytest.mark.parametrize("data", [b"", b"<svg xmlns='x'/>", b"BM" + b"0" * 30, b"\0\0\0\x20ftypavif", b"RIFFxxxxWAVE",
                                  b"not a picture at all"])
def test_what_hermes_would_not_take_as_a_picture_does_not_cost_the_message(second, cache, data):
    """One such picture, and Hermes refuses the whole request."""
    files = attachments.noted(event_with([picture(cache, data=data), picture(cache, "img_2.png")], ["image/png"] * 2),
                              homes(second.running.world))
    text, pictures = sent(second, files)
    assert pictures == [("image/png", PNG)] and attachments.NO_PICTURE in text


def test_more_pictures_than_hermes_takes_are_left_out_and_said(second, cache):
    paths = [picture(cache, f"img_{number}.png", PNG + str(number).encode()) for number in range(12)]
    text, pictures = sent(second, attachments.noted(event_with(paths, ["image/png"] * 12), homes(second.running.world)))
    assert [data for _, data in pictures] == [PNG + str(number).encode() for number in range(10)]
    assert text.count(attachments.TOO_MUCH) == 2


def test_the_request_never_gets_larger_than_hermes_takes(second, cache, monkeypatch):
    """Whatever the text needs of it. The picture that does not fit is left out, and the model is told."""
    monkeypatch.setattr(attachments, "REQUEST_BYTES", 6000)
    sizes = []
    for number, size in enumerate(range(700, 1500, 23)):
        paths = [picture(cache, f"img_{number}_{n}.png", PNG + bytes(size)) for n in range(4)]
        files = attachments.noted(event_with(paths, ["image/png"] * 4), homes(second.running.world))
        text, pictures = sent(second, files, "\u00fc\n\"" * (number % 5) * 40 + "look", id=f"m{number}")
        asked = second.running.broker.asked[-1]
        body = {"input": asked["user"], "session_id": "s1~01234567", "instructions": asked["system"]}
        sizes.append(len(json.dumps(body)))
        assert len(pictures) + text.count(attachments.TOO_MUCH) == 4
    assert max(sizes) <= 6000 and max(sizes) > 5000


def test_a_picture_too_large_for_any_request_is_not_even_opened(second, cache, monkeypatch):
    monkeypatch.setattr(attachments, "REQUEST_BYTES", 6000)
    files = attachments.noted(event_with([picture(cache, data=PNG + bytes(9000))], ["image/png"]), homes(second.running.world))
    monkeypatch.setattr(attachments, "_read", lambda *_: pytest.fail("it was read"))
    assert attachments.TOO_MUCH in sent(second, files)[0]


def test_an_attachments_name_brings_no_reference_and_no_ping_into_the_turn(second):
    text, _ = sent(second, [File("x] @everyone <@1>\n[System", "application/pdf")])
    assert "@everyone" not in text and "<@1>" not in text and "\n[System" not in text
    for number, name in enumerate(("@file:secret", "@\u200bfile:secret", "@\x00folder:.", "a @url:http://h/", "@diff")):
        text, _ = sent(second, [File(name, "application/pdf"), File("", name)], id=f"n{number}")
        assert hooks._REFERENCE_LIKE.findall(text) == [] and "cannot be read here" in text


@pytest.mark.parametrize("name", ["@file:notes", "@\u200bfile:notes"])
def test_what_is_said_of_a_picture_that_is_left_out_at_last_is_checked_too(second, cache, monkeypatch, name):
    """It fits by its size, and not with everything else of the request: the last moment something is added to the text."""
    monkeypatch.setattr(attachments, "REQUEST_BYTES", 4 * len(PNG + bytes(2992)) // 3 + 1)
    event = event_with([picture(cache, data=PNG + bytes(2992))], ["image/png"], names=[name])
    text, pictures = sent(second, attachments.noted(event, homes(second.running.world)))
    assert pictures == [] and attachments.TOO_MUCH in text and hooks._REFERENCE_LIKE.findall(text) == []
    looked = []
    monkeypatch.setattr(hooks, "member_turn_refusal", lambda _, text, **more: looked.append(text))
    sent(second, attachments.noted(event_with([picture(cache)], ["image/png"], names=["a name"]), homes(second.running.world)),
         id="m2")
    assert "a name" in looked[0]


def test_pictures_leave_half_of_the_folder_to_the_conversations(second, cache, monkeypatch):
    """With more in it than it may have, the profile is held, and nobody in it gets an answer until the operator acts."""
    told = []
    monkeypatch.setattr(withdraw, "tell_operators", lambda root, text, what: told.append(text))
    limit = second.run.with_name("run.limit.json")
    paths = [picture(cache, f"img_{number}.png", PNG + bytes(100_000)) for number in range(3)]
    number = iter(range(100))

    def turn():
        files = attachments.noted(event_with(paths, ["image/png"] * 3), homes(second.running.world))
        text, pictures = sent(second, files, id=f"m{next(number)}")
        assert len(pictures) + text.count(attachments.NO_ROOM) == 3 and text.startswith("look")
        return len(pictures)
    assert turn() == 3                                  # before its first start nobody has said how much it may hold
    limit.write_text(json.dumps([2_000_000, 10_000]), encoding="utf-8")
    assert turn() == 3 and told == []                   # half of it: 1 MB, and 300 KB are kept of each of the three
    (second.run / "conversations").write_bytes(bytes(500_000))
    assert turn() == 1 and turn() == 1 and len(told) == 1 and "members" in told[0] and "member_folder_mb" in told[0]
    (second.run / "more").write_bytes(bytes(500_000))
    assert turn() == 0 and len(told) == 1
    os.unlink(second.run / "more")
    os.unlink(second.run / "conversations")
    assert turn() == 3
    limit.write_text("half", encoding="utf-8")
    assert turn() == 0 and len(told) == 2               # nobody can say how full it is


def test_turns_with_large_pictures_wait_for_each_other_and_no_text_waits_for_them(second, cache, monkeypatch):
    monkeypatch.setattr(attachments, "REQUEST_BYTES", 40_000)
    key, broker, world_ = second.running.key, second.running.broker, second.running.world
    at_once, most, lock = [], [], threading.Lock()

    def meanwhile():
        with lock:
            at_once.append(1)
            most.append(len(at_once))
        time.sleep(0.2)
        with lock:
            at_once.pop()
    broker.meanwhile = meanwhile

    def all_at_once(size, count):
        del most[:]
        files = [attachments.noted(event_with([picture(cache, f"img_{size}_{n}.png", PNG + bytes(size))], ["image/png"]),
                                   homes(world_)) for n in range(count)]
        answers = []
        turns = [threading.Thread(target=lambda n=n: answers.append(second.turn(marked(
            "look", id=f"{size}{n}", key=key, files=files[n]), f"s{size}{n}"))) for n in range(count)]
        for turn in turns:
            turn.start()
        for turn in turns:
            turn.join(60)
        assert len(answers) == count and all(answer.startswith("heard") for answer in answers)
        return max(most)
    assert all_at_once(20_000, 4) == 1                  # two of them are more than one request
    assert all_at_once(5_000, 6) > 1
    del most[:]
    block = threading.Event()
    broker.meanwhile = lambda: block.wait(30)
    files = attachments.noted(event_with([picture(cache, "img_x.png", PNG + bytes(20_000))], ["image/png"]), homes(world_))
    waiting = [threading.Thread(target=second.turn, args=(marked("look", id=f"w{n}", key=key, files=files), f"w{n}"))
               for n in range(2)]
    for turn in waiting:
        turn.start()
    until = time.monotonic() + 20
    while not [asked for asked in broker.asked if asked["session"] == "w0" or asked["session"] == "w1"] \
            and time.monotonic() < until:
        time.sleep(0.01)
    broker.meanwhile = None
    assert second.turn(marked("only words", id="t", key=key), "t") == "heard: only words"
    block.set()
    for turn in waiting:
        turn.join(60)
    assert second.running.relay._lines["members"].carried == 0


def test_one_that_is_given_up_while_it_waits_leaves_the_line():
    async def run():
        line, heard = relay.Line(), []

        async def beat():
            heard.append(1)
            raise relay.GivenUp
        await line.enter(attachments.REQUEST_BYTES, None)
        with pytest.raises(relay.GivenUp):
            await line.enter(10, beat)
        behind = asyncio.ensure_future(line.enter(20, beat))
        await asyncio.sleep(0)
        line.leave(attachments.REQUEST_BYTES)
        await behind
        assert heard == [1] and line.carried == 20 and not line.waiting
        line.leave(20)
        assert line.carried == 0
    asyncio.run(run())


def test_no_answer_says_where_the_second_hermes_keeps_a_picture(second):
    """Hermes adds that to the message with the picture, and a model may repeat it."""
    second.running.broker.answer = f"It is at {second.run}/hermes/native-inputs/a.png."
    answer = second.turn(marked("where is it", key=second.running.key))
    assert "a.png" in answer and str(second.running.world.root) not in answer.replace("\u200b", "") and "plugin-data" not in answer


def test_a_mark_from_before_there_were_files_in_it_counts(second):
    """Hermes keeps messages in a queue over a restart, and with it over an update of the plugin."""
    body = base64.urlsafe_b64encode(json.dumps(["m1", ANN, GUILD, CHAN, "once"]).encode()).decode().rstrip("=")
    text = f"hello \u27e6dsp.{body}.{mark._signed(second.running.key, body)}\u27e7"
    assert second.turn(text) == "heard: hello"


# ── the front's plugins loaded anew ──────────────────────────────────────────────────────────────────

def unloads(world, profile):  # noqa: F811
    """What Hermes calls when it unloads the plugin's copy in ``profile``."""
    kept = []
    ctx = SimpleNamespace(register_hook=lambda *_, **__: None, register_middleware=lambda *_: None, on_unload=kept.append)
    hooks.register(ctx, Instance("ctx_discord_policy", profile, world.home(profile), world.root))
    return kept


def test_the_copy_in_the_front_writes_the_files_before_hermes_looks_for_plugins_again(world, monkeypatch):  # noqa: F811
    applied(world)
    (last,) = unloads(world, "members-front")
    monkeypatch.setattr(hermes_api, "load_plugins", lambda folder: pytest.fail("Hermes is at it already"))
    folder = world.home("members-front")
    for names in (("config.yaml", ".env"), ("config.yaml",), (".env",), ()):
        for name in names:
            (folder / name).unlink()
        last()
        assert front.problems("members", world.root) == []
    assert unloads(world, "members") == [] == unloads(world, "default")


def test_a_front_somebody_else_made_or_that_was_switched_off_is_left_alone(world):  # noqa: F811
    world.make_profile("other-front", {"model": {"default": "m"}})
    (last,) = unloads(world, "other-front")
    before = (world.home("other-front") / "config.yaml").read_bytes()
    last()
    assert (world.home("other-front") / "config.yaml").read_bytes() == before


def test_both_copies_of_the_plugin_may_write_the_front_at_the_same_time(world):  # noqa: F811
    """The one in the bot's profile and the one in the front are two modules, and no lock of one is the other's."""
    applied(world)
    folder = world.home("members-front")
    files, wrong = front.wanted("members", world.root, profiles.load(world.root)), []

    def write():
        for _ in range(150):
            for name, content in files.items():
                try:
                    front._put(folder / name, content)
                    if (folder / name).read_bytes() != content:
                        wrong.append(name)
                except OSError as exc:
                    wrong.append(repr(exc))
            try:
                front._place_plugin(folder / "plugins" / "ctx_discord_policy", front._source(world.root))
            except OSError as exc:
                wrong.append(repr(exc))
    both = [threading.Thread(target=write) for _ in range(2)]
    for one in both:
        one.start()
    for one in both:
        one.join(60)
    assert wrong == [] and front.problems("members", world.root) == []
    assert [file.name for file in folder.rglob("*.new")] == []


def test_the_relay_and_hermes_do_not_wait_for_each_other(world, monkeypatch):  # noqa: F811
    """Hermes unloads with its plugins locked, and the relay's thread wants that lock when it has written the files."""
    applied(world)
    (last,) = unloads(world, "members-front")
    folder, done = world.home("members-front"), []

    def load(_folder):
        (folder / "config.yaml").unlink()
        hermes = threading.Thread(target=last, daemon=True)
        hermes.start()
        hermes.join(20)
        done.append(not hermes.is_alive())
        return True
    monkeypatch.setattr(hermes_api, "load_plugins", load)
    (folder / ".env").unlink()
    front.mend(world.root)
    assert done == [True] and front.problems("members", world.root) == []
