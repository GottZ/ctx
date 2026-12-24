"""The broker's parts without a process: settings, when a second Hermes counts as hung, what is written into its folder,
what it may reach, which key it has."""

import json
import os
import stat
from pathlib import Path

import pytest
from dsp.broker import confine, launch, second_hermes
from dsp.broker.runs import Runs
from dsp.broker.settings import LEAST, Settings, read


# ── settings ──────────────────────────────────────────────────────────────────────────────────────

def test_every_setting_has_a_least_value_and_a_default_above_it():
    for name, value in Settings().__dict__.items():
        assert isinstance(value, bool) or value >= LEAST[name], name


def test_the_settings_as_written():
    settings, wrong = read({"member_turn_seconds": 90, "member_idle_minutes": 0, "member_confinement_required": True,
                            "member_lives_before_new_folder": 2.0, "operators": "1"})
    assert not wrong
    assert (settings.member_turn_seconds, settings.member_idle_minutes) == (90, 0)
    assert settings.member_confinement_required is True and settings.member_lives_before_new_folder == 2
    assert settings.member_start_seconds == Settings().member_start_seconds


@pytest.mark.parametrize("name,value", [
    ("member_turn_seconds", 0), ("member_turn_seconds", -3), ("member_turn_seconds", "300"),
    ("member_turn_seconds", True), ("member_turn_seconds", float("nan")), ("member_turn_seconds", float("inf")),
    ("member_silence_seconds", 0), ("member_confinement_required", "yes"), ("member_answer_bytes", 10)])
def test_a_value_that_says_nothing_counts_as_the_default_and_is_named(name, value):
    settings, wrong = read({name: value})
    assert settings == Settings() and len(wrong) == 1 and wrong[0].startswith(name)


# ── hung ──────────────────────────────────────────────────────────────────────────────────────────

class Play:
    """A clock and a processor time, both moved by the test."""

    def __init__(self, wants=0.0):
        self.now, self.wanted, self.wants = 100.0, 5.0, wants

    def __call__(self):
        return self.now

    def go(self, seconds):
        self.now += seconds
        self.wanted += self.wants * seconds

    def watch(self, silence=30.0):
        return second_hermes.Watch(1, silence, self, lambda pid: self.wanted)


def silent_for(play, watch, seconds, step=5.0):
    until = play.now + seconds
    while play.now < until:
        asked = play.now
        play.go(step)
        watch.not_heard(asked)
        if watch.hung():
            return True
    return False


def test_silence_without_work_is_hung_and_not_before_its_time():
    play = Play()
    watch = play.watch()
    assert not silent_for(play, watch, 25)
    assert silent_for(play, watch, 10)


def test_one_question_says_nothing_however_long_it_took():
    play = Play()
    watch = play.watch()
    watch.not_heard(play.now)
    play.go(1000)
    assert not watch.hung()


def test_an_answer_begins_the_silence_anew():
    play = Play()
    watch = play.watch()
    assert not silent_for(play, watch, 25)
    watch.heard()
    assert not silent_for(play, watch, 25)


def test_one_that_works_is_not_hung_and_is_once_it_stands_still():
    play = Play(wants=0.5)
    watch = play.watch()
    assert not silent_for(play, watch, 300)
    play.wants = 0.02                                   # what an idle one uses
    assert silent_for(play, watch, 70)


def test_where_the_system_says_nothing_about_work_silence_alone_counts():
    play = Play()
    watch = second_hermes.Watch(1, 30, play, lambda pid: None)
    assert silent_for(play, watch, 40)


def test_what_this_process_wanted():
    before = second_hermes.wanted_seconds(os.getpid())
    if before is None:
        pytest.skip("no /proc")
    while second_hermes.wanted_seconds(os.getpid()) - before < 0.05:
        pass
    assert second_hermes.wanted_seconds(2 ** 22 + 1) is None


# ── its folder, its key ───────────────────────────────────────────────────────────────────────────

def test_files_are_written_whole_and_nothing_in_their_place_is_followed(tmp_path):
    home, outside = tmp_path / "home", tmp_path / "outside"
    home.mkdir()
    outside.mkdir()
    (outside / "file").write_text("untouched")
    (home / "config.yaml").symlink_to(outside / "file")
    second_hermes.put(home, "config.yaml", "a: 1\n")
    second_hermes.put(home, "plugins/x/plugin.yaml", "name: x\n")
    assert (home / "config.yaml").read_text() == "a: 1\n" and not (home / "config.yaml").is_symlink()
    assert (home / "plugins/x/plugin.yaml").read_text() == "name: x\n"
    assert stat.S_IMODE((home / "config.yaml").stat().st_mode) == 0o600
    assert (outside / "file").read_text() == "untouched"
    os.unlink(home / "config.yaml")
    os.mkfifo(home / "config.yaml")
    second_hermes.put(home, "config.yaml", "a: 2\n")
    assert (home / "config.yaml").read_text() == "a: 2\n"


@pytest.mark.parametrize("what", ["link", "fifo", "file"])
def test_a_folder_that_is_none_is_refused_and_not_waited_for(tmp_path, what):
    home, outside = tmp_path / "home", tmp_path / "outside"
    home.mkdir()
    outside.mkdir()
    place = home / "plugins"
    {"link": lambda: place.symlink_to(outside), "fifo": lambda: os.mkfifo(place),
     "file": lambda: place.write_text("")}[what]()
    with pytest.raises(OSError):
        second_hermes.put(home, "plugins/plugin.yaml", "x")
    assert not list(outside.iterdir())


@pytest.mark.parametrize("name", ["/etc/x", "../x", "a/../../x", ""])
def test_a_name_that_leads_out_is_refused(tmp_path, name):
    with pytest.raises(ValueError):
        second_hermes.put(tmp_path, name, "x")


def test_its_key_is_its_own_and_always_the_same():
    """A run can only be settled with the key that started it."""
    assert second_hermes.second_key("a") == second_hermes.second_key("a") != second_hermes.second_key("b")
    assert "a-long-key" not in second_hermes.second_key("a-long-key") and len(second_hermes.second_key("a")) == 64


def test_the_memory_it_gets(monkeypatch):
    gib = 1 << 30
    assert second_hermes.memory_bytes(Settings(member_memory_mb=700)) == 700 << 20
    for machine, given in ((1, 2), (8, 2), (16, 4), (64, 6)):
        monkeypatch.setattr(os, "sysconf", lambda name, m=machine: m * gib if name == "SC_PHYS_PAGES" else 1)
        monkeypatch.setattr(Path, "read_text", lambda *a, **k: "max")
        assert second_hermes.memory_bytes(Settings()) == given * gib, machine


# ── the runs it left ──────────────────────────────────────────────────────────────────────────────

def test_the_message_is_kept_only_until_hermes_has_named_the_run(tmp_path):
    runs = Runs(tmp_path / "runs.json")
    runs.handing_over("k1", "s1", {"input": "a private word", "session_id": "s1"})
    assert Runs(tmp_path / "runs.json").left("s1")["k1"]["body"]["input"] == "a private word"
    runs.accepted("k1", "run_1")
    assert "a private word" not in (tmp_path / "runs.json").read_text()
    runs.handing_over("k2", "s2", {"input": "b"})
    assert set(runs.left()) == {"k1", "k2"} and set(runs.left("s1")) == {"k1"}
    runs.settled("k1")
    runs.settled("k1")
    assert set(Runs(tmp_path / "runs.json").left()) == {"k2"}
    assert stat.S_IMODE((tmp_path / "runs.json").stat().st_mode) == 0o600
    assert [p.name for p in tmp_path.iterdir()] == ["runs.json"]


@pytest.mark.parametrize("content", ["", "[]", "{", '{"k": 1}'])
def test_a_damaged_file_stops_nothing(tmp_path, content):
    (tmp_path / "runs.json").write_text(content)
    runs = Runs(tmp_path / "runs.json")
    runs.handing_over("k", "s", {})
    assert "k" in json.loads((tmp_path / "runs.json").read_text())


# ── what it may reach, where Hermes is ────────────────────────────────────────────────────────────

def test_a_root_below_what_it_may_read_stays_open(tmp_path):
    code, root = tmp_path / "root" / "hermes-agent", tmp_path / "root"
    code.mkdir(parents=True)
    assert confine.left_open([str(code)], [str(root)]) == []            # Hermes' code in the root: the usual install
    assert confine.left_open([str(root)], [str(code)]) == [str(code)]
    assert confine.left_open([str(tmp_path / "ro")], [str(root)]) == []


def test_etc_as_a_whole_is_not_given():
    assert "/etc" not in confine.SYSTEM_READS and "/etc/shadow" not in confine.SYSTEM_READS
    assert not [p for p in confine.SYSTEM_WRITES if not p.startswith("/dev/")]


def test_hermes_code_is_found_and_the_root_is_not_on_the_path(tmp_path, monkeypatch):
    root, code = tmp_path / "root", tmp_path / "code"
    (code / "hermes_cli").mkdir(parents=True)
    (code / "hermes_cli" / "__init__.py").write_text("")
    (root / "plugins" / "x").mkdir(parents=True)
    monkeypatch.syspath_prepend(str(root / "plugins" / "x"))
    monkeypatch.syspath_prepend(str(code))
    monkeypatch.delitem(__import__("sys").modules, "hermes_cli", raising=False)
    found = launch.hermes_code(root)
    assert found[0] == str(code) and str(root / "plugins" / "x") not in found
