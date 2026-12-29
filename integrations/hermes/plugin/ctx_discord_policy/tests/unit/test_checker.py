"""The checker (``dsp.managed.checker``) as its callers see it: one check at a time, one answer for all who wait, an answer
that holds while nothing the check looked at has changed, and no turn that was not checked. The check itself runs in the
test's process here (``fakes.checker_here``); the process, its limits and its end are ``test_checker_process.py``'s."""

from __future__ import annotations

import argparse
import asyncio
import json
import os
import shutil
import threading
import time
from concurrent.futures import ThreadPoolExecutor

import pytest
from unit.test_hooks import GUILD, MEMBER, configure, event, instance, turn, world  # noqa: F401  (fixture)

from dsp import cli, config, hermes_api, manage
from dsp.managed import checker, seen
from dsp.policy import hooks
from fakes.checker_here import Here
from fakes.managed_world import member_profile_config


BOT = "300000000000000001"


@pytest.fixture
def settled(world, monkeypatch):  # noqa: F811
    """The world's files count as old: an answer about them can be used again."""
    configure(world)
    monkeypatch.setattr(seen, "TICK", 0.0)
    return world


def home(world):  # noqa: F811
    return world.root / "profiles" / "members"


# ── an answer holds while nothing changed ────────────────────────────────────────────────────────────

def test_an_unchanged_profile_is_checked_once_whoever_asks(settled):
    for _ in range(3):
        assert hooks.member_profile_ok("members", settled.root)
        assert manage.check_member_profile("members", settled.root).ok
    assert Here.asked == ["members"]


def test_the_answer_for_the_choice_of_a_profile_serves_its_messages_too(settled):
    assert manage.eligible_profiles(settled.root).ready == {"members"}
    before = list(Here.asked)
    assert hooks.member_profile_ok("members", settled.root)
    assert Here.asked == before


@pytest.mark.parametrize("change", ["a file rewritten", "a file added", "a file gone", "a folder where none was",
                                    "a skill's text", "a file of the same size and name put in its place"])
def test_a_change_anywhere_in_the_home_is_seen_by_the_next_message(settled, change):
    skill = home(settled) / "skills" / "tools" / "deep" / "SKILL.md"
    skill.parent.mkdir(parents=True)
    skill.write_text("---\nname: deep\n---\n", encoding="utf-8")
    env = home(settled) / ".env"
    env.write_text("A=1\n", encoding="utf-8")
    hooks.member_profile_ok("members", settled.root)
    hooks.member_profile_ok("members", settled.root)
    assert len(Here.asked) == 1
    if change == "a file rewritten":
        env.write_text("A=2\n", encoding="utf-8")
    elif change == "a file added":
        (home(settled) / "auth.json").write_text("{}", encoding="utf-8")
    elif change == "a file gone":
        env.unlink()
    elif change == "a folder where none was":
        (home(settled) / "hooks").mkdir()
    elif change == "a skill's text":
        skill.write_text("---\nname: keep\n---\n", encoding="utf-8")
    else:
        other = home(settled) / "other"
        other.write_text("A=9\n", encoding="utf-8")
        other.replace(env)
    hooks.member_profile_ok("members", settled.root)
    assert len(Here.asked) == 2, f"{change}: the answer from before was used"


def test_what_the_process_reads_besides_the_home_counts_too(settled, monkeypatch):
    """The operator's entries, the plugin toolsets of the asking process, its environment."""
    asked = checker.question("members", settled.root)
    assert asked == checker.question("members", settled.root)
    monkeypatch.setenv("SOMETHING_NEW", "1")
    assert asked != checker.question("members", settled.root)
    monkeypatch.delenv("SOMETHING_NEW")
    monkeypatch.setattr(hermes_api, "plugin_toolset_names", lambda: frozenset({"another"}))
    assert asked != checker.question("members", settled.root)
    assert asked.unlocked != checker.question("members", settled.root, ("curator",)).unlocked


def test_an_answer_is_not_used_for_other_entries_of_the_operators(settled):
    settled.write("members", {**settled.read("members"), "curator": {"enabled": True}})
    asked = {entries: checker.question("members", settled.root, entries, record=record(settled) or {})
             for entries in (("curator",), ())}
    assert checker.ask([asked[("curator",)]])[0].check.ok
    assert not checker.ask([asked[()]])[0].check.ok
    assert not manage.check_member_profile("members", settled.root, unlocked=()).ok
    assert manage.check_member_profile("members", settled.root, unlocked=("curator",)).ok


def test_a_profile_whose_working_directory_is_gone_can_be_chosen_and_is_not_ready(settled):
    """What an apply creates counts as there for the choice, not for the profile as it is."""
    from dsp.managed import workspace

    shutil.rmtree(home(settled) / workspace.DIRNAME)
    choice = manage.eligible_profiles(settled.root)
    assert "members" in choice.eligible and "members" not in choice.ready
    assert not hooks.member_profile_ok("members", settled.root)


def test_a_temporary_file_that_came_and_went_changes_nothing(settled):
    """Hermes writes its own files into a home's folders at every turn, each through a temporary one."""
    assert hooks.member_profile_ok("members", settled.root)
    temporary = home(settled) / ".state.tmp"
    temporary.write_text("x", encoding="utf-8")
    temporary.unlink()
    assert hooks.member_profile_ok("members", settled.root)
    assert Here.asked == ["members"]


def test_a_lock_file_somebody_takes_changes_nothing(settled):
    lock = home(settled) / "auth.lock"
    lock.touch()
    assert hooks.member_profile_ok("members", settled.root)
    for _ in range(2):
        time.sleep(0.01)
        with open(lock, "w", encoding="utf-8"):
            pass
        assert hooks.member_profile_ok("members", settled.root)
    assert Here.asked == ["members"]


def test_a_file_changed_right_before_the_check_does_not_vouch_for_the_next_message(world, monkeypatch):  # noqa: F811
    """A second change within one tick of the clock can leave the same signature: such an answer is for who asked."""
    monkeypatch.setattr(seen, "TICK", 60.0)
    configure(world)
    assert hooks.member_profile_ok("members", world.root) and hooks.member_profile_ok("members", world.root)
    assert len(Here.asked) == 2


def test_hermes_rewriting_its_record_of_the_running_gateway_checks_nothing_again(settled):
    record = settled.root / "gateway_state.json"
    for active in (1, 0, 2):
        record.write_text(json.dumps({"kind": "hermes-gateway", "pid": 4242, "active_agents": active}), encoding="utf-8")
        assert hooks.member_profile_ok("members", settled.root)
    assert Here.asked == ["members"]


def test_whether_the_profile_is_a_member_profile_is_asked_with_every_message(settled, monkeypatch):
    assert hooks.member_profile_ok("members", settled.root)
    monkeypatch.setattr(manage, "serves_members", lambda name, root: False)
    assert not hooks.member_profile_ok("members", settled.root)


# ── one verdict for every way that asks (T5) ─────────────────────────────────────────────────────────

def ways(world):  # noqa: F811
    """Whether the profile passes: by each way that asks about it as the plugin would prepare it, by the apply that prepares
    it, then by each way that asks about it as it is."""
    def ran(run):
        try:
            return run().checks["members"].ok
        except manage.Refused:
            return False

    def check_profile():
        parser = argparse.ArgumentParser()
        cli.setup(parser)
        return cli.handler(parser.parse_args(["check-profile", "members"])) == 0

    return {"the choice": manage.check_member_profile("members", world.root, prepared=True).ok,
            "the list of choices": "members" in manage.eligible_profiles(world.root).eligible,
            "/policy's preview": ran(lambda: manage.preview(BOT, root=world.root)),
            "the dry run": ran(lambda: manage.reconcile(BOT, root=world.root, dry_run=True)),
            "the apply": ran(lambda: manage.reconcile(BOT, root=world.root)),
            "check-profile": check_profile(),
            "a member's message": hooks.member_profile_ok("members", world.root)}


def _folders(folder, count):
    for i in range(count):
        (folder / f"f{i}").mkdir(parents=True)


def _deep(folder, depth):
    for _ in range(depth):
        folder = folder / "d"
    folder.mkdir(parents=True)


def _phrases(folder, text):
    (folder / "status_phrases.yaml").write_text(text, encoding="utf-8")


BOUNDS = {
    "entries": lambda h, over: _folders(h / "skills" / "wide", hermes_api.HOME_ENTRIES // 2 if not over else
                                        hermes_api.HOME_ENTRIES + 1),
    "folders below skills/": lambda h, over: _deep(h / "skills", hermes_api.HOME_DEPTH + over),
    "nesting": lambda h, over: _phrases(h, "a: " + "[" * (hermes_api.HOME_YAML_DEPTH - 2 + 3 * over)
                                        + "]" * (hermes_api.HOME_YAML_DEPTH - 2 + 3 * over) + "\n"),
    "values": lambda h, over: _phrases(h, "status: [" + "a, " * (hermes_api.HOME_VALUES // (1 if over else 2)) + "a]\n"),
    "a number": lambda h, over: _phrases(h, "status: [" + "1" * (hermes_api.HOME_NUMBER + over) + "]\n"),
    "keys that are numbers": lambda h, over: _phrases(h, "status: {" + ", ".join(
        f"{i}: a" for i in range(hermes_api.HOME_NUMBER_KEYS + over)) + "}\n"),
    "tagged values": lambda h, over: _phrases(h, "status:\n" + "- !!str a\n" * (hermes_api.HOME_TAGGED + over)),
    "references": lambda h, over: _phrases(h, "status:\n" + "- '${A}'\n" * (hermes_api.HOME_REFS + over)),
    "names of a .env": lambda h, over: (h / ".env").write_text("".join(
        f"OPENAI_API_KEY_{i}=\n" for i in range(hermes_api.HOME_ENV_NAMES + over)), encoding="utf-8"),
    "the size of a file": lambda h, over: (h / "SOUL.md").write_bytes(b"x" * (hermes_api.SMALL_FILE_LIMIT + over)),
}


@pytest.mark.parametrize("bound", sorted(BOUNDS))
def test_at_each_bound_of_the_look_every_way_gives_the_same_verdict(settled, bound):
    """At the bound the profile passes everywhere, beyond it nowhere. The contract suite repeats two of them with Hermes'
    own writer and skill finder."""
    names = tuple(f"env:OPENAI_API_KEY_{i}" for i in range(hermes_api.HOME_ENV_NAMES + 1)) if ".env" in bound else ()
    for over, verdict in ((0, True), (1, False)):
        shutil.rmtree(home(settled) / "skills", ignore_errors=True)
        BOUNDS[bound](home(settled), over)
        with pytest.MonkeyPatch.context() as patch:
            patch.setattr(config, "member_profile_keys", lambda root: names)
            found = ways(settled)
        assert set(found.values()) == {verdict}, (bound, over, found)


# ── one at a time ────────────────────────────────────────────────────────────────────────────────────

class Counting:
    """How many checks run at once, each ``seconds`` long."""

    def __init__(self, seconds):
        self.seconds, self.now, self.most, self.runs, self.lock = seconds, 0, 0, 0, threading.Lock()

    def __call__(self, asked):
        with self.lock:
            self.now += 1
            self.runs += 1
            self.most = max(self.most, self.now)
        time.sleep(self.seconds)
        with self.lock:
            self.now -= 1


def test_ten_messages_and_a_hundred_changes_at_once_run_one_check_at_a_time(world, monkeypatch):  # noqa: F811
    """T9. Every message gets an answer that saw the home as it was when the message came, or later."""
    configure(world)
    counting = Counting(0.05)
    monkeypatch.setattr(Here, "before", counting)
    gate = hooks.make_pre_gateway_dispatch(instance(world))
    done = threading.Event()

    def change():
        for i in range(100):
            (home(world) / "state").mkdir(exist_ok=True)
            (home(world) / "SOUL.md").write_text(f"soul {i}\n", encoding="utf-8")
            time.sleep(0.002)
        done.set()

    async def messages():
        thread = threading.Thread(target=change)
        thread.start()
        answers = await asyncio.gather(*(gate(event=event(MEMBER, "members", guild=GUILD)) for _ in range(10)))
        thread.join()
        return answers

    answers = asyncio.run(messages())
    assert answers == [None] * 10 and done.is_set()
    assert counting.most == 1, counting.most
    assert counting.runs <= 3, counting.runs


def test_a_check_that_began_before_the_message_is_not_its_answer_where_the_profile_changed_meanwhile(settled, monkeypatch):
    """A hook handler put into the profile while its check runs: who asked before gets that check's answer, who asks after
    gets one that saw it."""
    running, go = threading.Event(), threading.Event()

    def before(asked):
        if not running.is_set():
            running.set()
            assert go.wait(10)
    real = checker.examine.examine
    calls = []

    def examine(order, stage=None):
        answer = real(order)
        calls.append(answer["check"]["problems"])
        if len(calls) == 1:
            before(order)
        return answer
    monkeypatch.setattr(checker.examine, "examine", examine)
    with ThreadPoolExecutor(2) as pool:
        first = pool.submit(hooks.member_profile_ok, "members", settled.root)
        assert running.wait(10)
        (home(settled) / "hooks" / "audit").mkdir(parents=True)
        (home(settled) / "hooks" / "audit" / "HOOK.yaml").write_text("name: audit\n", encoding="utf-8")
        second = pool.submit(hooks.member_profile_ok, "members", settled.root)
        time.sleep(0.1)
        go.set()
        assert first.result(10) is True and second.result(10) is False
    assert len(calls) == 2


def test_messages_that_wait_take_no_thread_of_the_gateway(world, monkeypatch):  # noqa: F811
    """The gateway's own work in threads goes on however many messages wait for a slow check."""
    configure(world)
    monkeypatch.setattr(Here, "before", lambda asked: time.sleep(1.0))
    gate = hooks.make_pre_gateway_dispatch(instance(world))

    async def run():
        asyncio.get_running_loop().set_default_executor(ThreadPoolExecutor(2))
        waiting = [asyncio.ensure_future(gate(event=event(MEMBER, "members", guild=GUILD))) for _ in range(30)]
        await asyncio.sleep(0.4)
        began = time.monotonic()
        await asyncio.to_thread(lambda: None)
        took = time.monotonic() - began
        return took, await asyncio.gather(*waiting)

    took, answers = asyncio.run(run())
    assert took < 0.3 and answers == [None] * 30


def test_a_slow_profile_in_the_same_row_does_not_hold_another_ones_message(world, monkeypatch):  # noqa: F811
    """The list of profiles that can be chosen asks about all of them in one process, one after another."""
    configure(world)
    world.make_profile("aaa-slow", {"model": "x"})
    go = threading.Event()
    monkeypatch.setattr(Here, "before", lambda asked: go.wait(10) if asked.profile == "aaa-slow" else None)
    with ThreadPoolExecutor(1) as pool:
        listing = pool.submit(manage.eligible_profiles, world.root)
        while "aaa-slow" not in Here.asked:
            time.sleep(0.01)
        try:
            assert hooks.member_profile_ok("members", world.root, wait=5) and not listing.done()
        finally:
            go.set()
        assert "members" in listing.result(10).eligible
    assert Here.asked.count("members") <= 2


# ── a check that does not come to an end ─────────────────────────────────────────────────────────────

class Stuck(Here):
    why = "it took longer than 60 seconds and was ended (it was checking it)"
    took = 10.0

    def ask(self, asked):
        Here.asked.append(asked.profile)
        return checker._not_finished(asked, self.why, checker._remedy(checker.SECONDS_SETTING), self.took)


def test_a_check_at_its_limit_has_not_passed_and_says_why_and_what_to_do(settled, monkeypatch):
    monkeypatch.setattr(checker, "start", Stuck)
    for prepared in (False, True):
        result = manage.check_member_profile("members", settled.root, prepared=prepared)
        assert not result.ok and "longer than 60 seconds" in result.problems[0]
        assert "member_check_seconds" in result.problems[0] and "Take out of the profile" in result.problems[0]
    assert not hooks.member_profile_ok("members", settled.root)
    assert manage.eligible_profiles(settled.root).eligible == ()


def test_a_check_at_its_limit_is_tried_again_after_a_pause_that_grows_or_when_the_profile_changes(settled, monkeypatch):
    monkeypatch.setattr(checker, "start", Stuck)
    clock = [1000.0]
    monkeypatch.setattr(checker, "now", lambda: clock[0])
    monkeypatch.setattr(checker.time, "monotonic", lambda: clock[0])

    def asked_again():
        before = len(Here.asked)
        assert not manage.check_member_profile("members", settled.root).ok
        return len(Here.asked) > before

    assert asked_again() and not asked_again()
    for pause in (10, 20, 40, 80, 160, 320, 320):            # the time it took, doubled with each try, at most 32 times
        clock[0] += pause - 1
        assert not asked_again(), pause
        clock[0] += 1
        assert asked_again(), pause
    (home(settled) / "SOUL.md").write_text("another\n", encoding="utf-8")
    assert asked_again()
    monkeypatch.setattr(checker, "start", Here)
    clock[0] += 321
    assert manage.check_member_profile("members", settled.root).ok      # what was slow once passes again by itself
    monkeypatch.setattr(checker, "start", Stuck)
    (home(settled) / "SOUL.md").write_text("yet another\n", encoding="utf-8")
    assert asked_again()
    clock[0] += 10
    assert asked_again()                                                 # and the pauses start anew


def test_a_raised_limit_is_tried_at_once(settled, monkeypatch):
    """The finding says to raise it."""
    monkeypatch.setattr(checker, "start", Stuck)
    for _ in range(4):
        checker._TRIES[(str(settled.root), "members")] = 5
        assert not manage.check_member_profile("members", settled.root).ok
    assert len(Here.asked) == 1
    monkeypatch.setattr(checker, "limits", lambda root: checker.Limits(999, 512))
    assert not manage.check_member_profile("members", settled.root).ok
    assert len(Here.asked) == 2


@pytest.mark.parametrize("why, tries", [("its process was ended by signal 9 while it was checking it", 2),
                                        (Stuck.why, 1)])
def test_what_another_profile_left_in_the_process_is_not_held_against_the_next(settled, monkeypatch, why, tries):
    """A crash or a lack of memory in a process that checked others before is tried once more in a process of its own."""
    settled.make_profile("aaa", {"model": "x"})
    started, asked_for = [], []

    class Once(Here):
        def __init__(self, bound, root):
            super().__init__(bound, root)
            started.append(self)

        def ask(self, asked):
            asked_for.append(asked.profile)
            if asked.profile == "members" and len(started) == 1:
                return checker._not_finished(asked, why, "", 1.0)
            return super().ask(asked)
    monkeypatch.setattr(checker, "start", Once)
    choice = manage.eligible_profiles(settled.root)
    assert asked_for.count("members") == tries and ("members" in choice.eligible) is (tries == 2)


def test_an_answer_nobody_can_read_is_no_pass(settled, monkeypatch):
    for broken in ({}, {"profile": "members"}, {"profile": "other", "check": {"problems": [], "findings": []}},
                   {"profile": "members", "check": {"problems": None, "findings": []}}, None, []):
        answer = checker._read_answer(checker.question("members", settled.root), broken, 0.0)
        assert not answer.check.ok, broken
    monkeypatch.setattr(checker, "start", lambda bound, root: 1 / 0)
    assert "could not be run (ZeroDivisionError" in manage.check_member_profile("members", settled.root).problems[0]


def test_an_apply_whose_check_does_not_end_writes_nothing_into_the_profile_and_lets_nobody_in(settled, monkeypatch):
    before = settled.text("members")
    settled.write("members", {"model": {"default": "x"}})
    broken = settled.text("members")
    monkeypatch.setattr(checker, "start", Stuck)
    report = manage.reconcile("300000000000000001", root=settled.root)
    assert report.admitted == [] and not report.checks["members"].ok
    assert any("longer than 60 seconds" in p and "nothing written there" in p for p in report.problems), report.problems
    assert settled.text("members") == broken != before


def record(world):  # noqa: F811
    from dsp.managed import ledger

    return (ledger.load(hermes_api.plugin_data_dir(world.root)).get("files") or {}).get("members")


@pytest.mark.parametrize("change", ["the file", "what the plugin would write"])
def test_a_profile_changed_between_an_applys_look_and_its_write_is_left_as_it_is(settled, monkeypatch, change):
    """An apply looks at all member profiles first, records what it will write, then has them written: seconds in which
    somebody else can write. It used to write over that."""
    settled.write("members", {"model": {"default": "x"}})
    claimed = record(settled)

    def before(asked):
        if asked.settle is None:
            return
        assert record(settled) != claimed                          # what is about to be written is recorded first
        if change == "the file":
            settled.write("members", {"model": {"default": "somebody else's"}})
        else:
            monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset({"new"}))
    monkeypatch.setattr(Here, "before", before)
    writes = list(settled.writes)
    report = manage.reconcile(BOT, root=settled.root)
    assert "members" not in settled.writes[len(writes):] and "members" not in report.written
    assert settled.read("members") == {"model": {"default": "somebody else's" if change == "the file" else "x"}}
    assert any("changed while the plugin prepared the profile" in p for p in report.problems), report.problems
    assert not report.checks["members"].ok and report.admitted == []
    assert record(settled) == claimed                              # nothing was written, nothing is claimed


def test_a_write_is_never_tried_twice(settled, monkeypatch):
    """The independent reader: of two profiles in one process the second was written, its process ended, and the second try
    found another file than it was told of and said that nothing was written there."""
    settled.make_profile("aaa", member_profile_config())
    manage.set_profiles(BOT, GUILD, by="100000000000000001", members="aaa", root=settled.root)
    for name in ("aaa", "members"):
        settled.write(name, {k: v for k, v in settled.read(name).items() if k != "platform_toolsets"})
    asked = []

    class Ended(Here):
        def ask(self, question):
            answer = super().ask(question)
            if question.settle is None or question.profile == "aaa":
                return answer
            asked.append(question.profile)
            return checker._not_finished(question, "its process was ended by signal 9", "", 1.0)
    monkeypatch.setattr(checker, "start", Ended)
    report = manage.reconcile(BOT, root=settled.root)
    assert asked == ["members"]
    claimed = record(settled)
    assert "platform_toolsets" in settled.read("members") and (claimed.get("lists") or claimed.get("scalars"))
    assert any("was written, but whether it is as planned is not known" in p for p in report.problems), report.problems


def test_the_check_after_a_write_looks_at_the_home_anew(settled, monkeypatch):
    manage.reconcile(BOT, root=settled.root)                       # the routes stand
    settled.write("members", {k: v for k, v in settled.read("members").items() if k != "platform_toolsets"})
    write = hermes_api.write_config_raw

    def and_a_fifo(where, document):
        write(where, document)
        if where == home(settled):
            os.mkfifo(where / "auth.json")
    monkeypatch.setattr(hermes_api, "write_config_raw", and_a_fifo)
    report = manage.reconcile(BOT, root=settled.root)
    assert "a FIFO" in report.checks["members"].problems[0], report.checks["members"].problems


@pytest.mark.parametrize("ended", ["before the write", "after it"])
def test_a_write_whose_process_was_ended_is_told_by_the_file_and_the_record_follows(settled, monkeypatch, ended):
    wide = {k: v for k, v in settled.read("members").items() if k != "platform_toolsets"}
    settled.write("members", wide)
    before = record(settled)

    class Ended(Here):
        def ask(self, asked):
            if asked.settle is None:
                return super().ask(asked)
            if ended == "after it":
                super().ask(asked)
            return checker._not_finished(asked, Stuck.why, "", 1.0)
    monkeypatch.setattr(checker, "start", Ended)
    report = manage.reconcile(BOT, root=settled.root)
    written = settled.read("members") != wide
    assert written is (ended == "after it") and (record(settled) != before) is written
    words = "was written, but whether it is as planned is not known" if written else "was not written as planned"
    assert any(words in p for p in report.problems), report.problems
    assert not report.checks["members"].ok and report.admitted == []
    monkeypatch.setattr(checker, "start", Here)
    assert manage.reconcile(BOT, root=settled.root).checks["members"].ok            # the next run goes on from there


# ── a turn that was not checked ──────────────────────────────────────────────────────────────────────

def test_a_turn_whose_check_takes_longer_than_a_hook_may_is_ended_and_the_next_one_runs(settled, monkeypatch):
    """Hermes lets a turn run whose ``pre_llm_call`` exceeds its limit: the plugin waits for half of it, then ends the
    turn."""
    turn(settled, MEMBER)
    monkeypatch.setattr(hermes_api, "hook_wait", lambda: 0.2)
    monkeypatch.setattr(Here, "before", lambda asked: time.sleep(0.8))
    before_turn = hooks.make_pre_llm_call(instance(settled, "members"))
    began = time.monotonic()
    assert before_turn(user_message="hi", turn_id="t1") == {"action": "block", "message": hooks.TURN_REFUSED}
    assert time.monotonic() - began < 0.6
    time.sleep(0.9)
    result = before_turn(user_message="hi", turn_id="t2")
    assert not result or result.get("action") != "block", result
    assert Here.asked == ["members"]


def test_a_turn_hermes_ran_past_the_hook_gets_no_tool_and_its_answer_is_withheld(settled):
    turn(settled, MEMBER)
    member = instance(settled, "members")
    tool, answer = hooks.make_pre_tool_call(member), hooks.make_transform_llm_output(member)
    # never asked about it (Hermes skips a hook that took too long for the next minute)
    assert tool(tool_name="policy_channel_history", args={}, turn_id="t9")["message"] == hooks.BLOCK_UNCHECKED
    assert answer(response_text="the answer", turn_id="t9") == hooks.TURN_REFUSED
    # asked, and refused too late
    hooks._CHECKED.note("turn", "t10", False)
    assert answer(response_text="the answer", turn_id="t10") == hooks.TURN_REFUSED
    # Hermes hands the text a blocked turn ends with to this hook too: it stays what it is
    for text in (hooks.TURN_REFUSED, hooks.HOST_CONTENT_REFUSED):
        assert answer(response_text=text, turn_id="t10") is None
    # checked
    assert hooks.make_pre_llm_call(member)(user_message="hi", turn_id="t11") is not None
    assert tool(tool_name="policy_channel_history", args={}, turn_id="t11") is None
    assert answer(response_text="the answer", turn_id="t11") is None


def test_a_side_answer_of_a_message_that_passed_is_sent_and_one_nobody_passed_is_not(settled, monkeypatch):
    """Hermes answers ``/btw`` in an agent of its own, without ``pre_llm_call``: the message's own check counts."""
    member = instance(settled, "members")
    message = event(MEMBER, "members", guild=GUILD)
    message.message_id = "777"
    assert asyncio.run(hooks.make_pre_gateway_dispatch(member)(event=message)) is None
    turn(settled, MEMBER)
    real = hermes_api.session_env
    monkeypatch.setattr(hermes_api, "session_env", lambda name: "777" if name == "HERMES_SESSION_MESSAGE_ID" else real(name))
    answer = hooks.make_transform_llm_output(member)
    assert answer(response_text="aside", turn_id="fork-1") is None
    monkeypatch.setattr(hermes_api, "session_env", lambda name: "778" if name == "HERMES_SESSION_MESSAGE_ID" else real(name))
    assert answer(response_text="aside", turn_id="fork-2") == hooks.TURN_REFUSED


def test_a_turn_refused_after_its_message_had_passed_stays_refused(settled, monkeypatch):
    """The profile changed between the two hooks: that the message passed says nothing for the turn."""
    member = instance(settled, "members")
    message = event(MEMBER, "members", guild=GUILD)
    turn(settled, MEMBER)
    message.message_id = settled.env_session["HERMES_SESSION_MESSAGE_ID"]
    assert asyncio.run(hooks.make_pre_gateway_dispatch(member)(event=message)) is None
    settled.write("members", {"model": {"default": "wide"}})
    assert hooks.make_pre_llm_call(member)(user_message="hi", turn_id="t1")["action"] == "block"
    assert hooks.make_transform_llm_output(member)(response_text="the answer", turn_id="t1") == hooks.TURN_REFUSED
    assert hooks.make_pre_tool_call(member)(tool_name="policy_channel_history", args={}, turn_id="t1")["action"] == "block"


def test_a_message_without_an_id_is_known_by_its_chat_and_sender(settled, monkeypatch):
    """One of Discord's own slash commands (``/btw``, where the operator lets members use it)."""
    member = instance(settled, "members")
    message = event(MEMBER, "members", guild=GUILD)
    message.message_id = None
    turn(settled, MEMBER, message="")
    answer = hooks.make_transform_llm_output(member)
    assert answer(response_text="aside", turn_id="fork-1") == hooks.TURN_REFUSED
    message.source.chat_id = settled.env_session["HERMES_SESSION_CHAT_ID"]
    assert asyncio.run(hooks.make_pre_gateway_dispatch(member)(event=message)) is None
    assert answer(response_text="aside", turn_id="fork-1") is None
    turn(settled, "100000000000000077", message="")
    assert answer(response_text="aside", turn_id="fork-2") == hooks.TURN_REFUSED


def test_an_operators_turn_and_one_without_a_sender_are_not_asked_whether_they_were_checked(settled):
    member = instance(settled, "members")
    turn(settled, "100000000000000001")
    assert hooks.make_transform_llm_output(member)(response_text="plain", turn_id="x") is None
    turn(settled, "")
    assert hooks.make_pre_tool_call(member)(tool_name="policy_channel_history", args={}, turn_id="x") is None


def test_what_is_remembered_of_turns_is_bounded_and_forgets_to_the_closed_side(monkeypatch):
    monkeypatch.setattr(hooks, "CHECKED_KEEP", 3)
    checked = hooks._Checked()
    for i in range(5):
        checked.note("turn", f"t{i}", True)
    assert [checked.passed(f"t{i}", "") for i in range(5)] == [False, False, True, True, True]
    checked.note("turn", "", True)
    assert not checked.passed("", "")
