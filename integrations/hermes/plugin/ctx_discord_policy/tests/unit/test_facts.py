"""Per-message facts on disk (``dsp.turn.facts``): atomic 0600 files under the default home, read by message id,
gone after their time to live, never trusted when broken, never named by anything but a Discord id."""

from __future__ import annotations

import json
import os
import stat
import threading
import time

import pytest

from dsp.turn import facts

MID = "960000000000000001"
OTHER = "960000000000000002"


@pytest.fixture
def root(tmp_path):
    path = tmp_path / "root"
    path.mkdir()
    return path


@pytest.fixture(autouse=True)
def _prune_every_write(monkeypatch):
    monkeypatch.setattr(facts, "_last_prune", 0.0)


def sample(**changes):
    data = {"guild_id": "960000000000000100", "channel_id": "960000000000000200", "parent_channel_id": None,
            "author_id": "960000000000000300", "author_is_operator": False, "addressed": True, "ambient": False,
            "quotes_member": "", "quotes_operator": "",
            "history": {"available": False, "denied": True, "reason": "off", "max_limit": 100, "messages": []}}
    data.update(changes)
    return data


def test_write_then_read_round_trip(root):
    facts.write(root, MID, sample())
    got = facts.read(root, MID)
    assert got is not None and got["version"] == facts.VERSION and got["message_id"] == MID
    assert got["addressed"] is True and isinstance(got["written_at"], float)
    path = root / "plugin-data" / "ctx_discord_policy" / facts.FACTS_DIR / f"{MID}.json"
    assert path.is_file() and facts.path_for(root, MID) == path


def test_files_are_private_and_written_atomically(root):
    old = os.umask(0)
    try:
        facts.write(root, MID, sample())
    finally:
        os.umask(old)
    path = facts.path_for(root, MID)
    assert stat.S_IMODE(path.stat().st_mode) == 0o600
    assert stat.S_IMODE(path.parent.stat().st_mode) == 0o700
    assert [p.name for p in path.parent.iterdir()] == [f"{MID}.json"]      # no temporary file left behind


def test_the_message_id_in_the_file_is_the_one_it_is_named_by(root):
    facts.write(root, MID, sample(message_id=OTHER))
    assert facts.read(root, MID)["message_id"] == MID
    # a file whose content names another message is not this message's facts
    path = facts.path_for(root, MID)
    data = json.loads(path.read_text())
    data["message_id"] = OTHER
    path.write_text(json.dumps(data))
    assert facts.read(root, MID) is None


@pytest.mark.parametrize("bad", ["../policy", "960000000000000001/../../x", "", "0", "abc", None, True, 1.5,
                                 "-960000000000000001", "1" * 21])
def test_nothing_but_a_discord_id_names_a_file(root, bad):
    assert facts.path_for(root, bad) is None and facts.read(root, bad) is None
    with pytest.raises(ValueError):
        facts.write(root, bad, sample())
    assert not (root / "plugin-data" / "ctx_discord_policy" / "policy").exists()


def test_facts_must_be_a_mapping(root):
    with pytest.raises(ValueError):
        facts.write(root, MID, ["not", "a", "mapping"])


def test_expired_facts_read_as_none(root):
    facts.write(root, MID, sample(written_at=time.time() - facts.TTL_SECONDS - 1))
    assert facts.read(root, MID) is None
    facts.write(root, MID, sample(written_at=time.time() - facts.TTL_SECONDS + 30))
    assert facts.read(root, MID) is not None
    facts.write(root, MID, sample(written_at=time.time() + 3600))              # from the future: not trusted
    assert facts.read(root, MID) is None


@pytest.mark.parametrize("content", ["{not json", "[]", "null", json.dumps({"version": 2, "message_id": MID,
                                                                              "written_at": 1e12}),
                                     json.dumps({"version": 1, "message_id": MID, "written_at": "now"}),
                                     json.dumps({"version": 1, "message_id": MID, "written_at": True}),
                                     json.dumps({"version": 1, "message_id": MID})])
def test_broken_files_read_as_none(root, content):
    path = facts.path_for(root, MID)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content)
    start = time.monotonic()
    assert facts.read(root, MID, wait=1.0) is None
    assert time.monotonic() - start < 0.5                       # a broken file is not waited on


def test_read_waits_for_a_file_that_comes(root):
    timer = threading.Timer(0.2, facts.write, args=(root, MID, sample()))
    timer.start()
    try:
        start = time.monotonic()
        got = facts.read(root, MID, wait=2.0)
        took = time.monotonic() - start
    finally:
        timer.cancel()
    assert got is not None and 0.15 <= took < 1.5


def test_read_gives_up_after_wait(root):
    start = time.monotonic()
    assert facts.read(root, OTHER, wait=0.3) is None
    took = time.monotonic() - start
    assert 0.25 <= took < 1.0
    start = time.monotonic()
    assert facts.read(root, OTHER) is None and time.monotonic() - start < 0.1   # no wait by default


def test_writing_removes_expired_files(root, monkeypatch):
    facts.write(root, OTHER, sample())
    monkeypatch.setattr(facts, "_last_prune", 0.0)              # the next write scans again
    old = facts.path_for(root, OTHER)
    stale_tmp = old.with_name(f".{MID}.json.1.2.tmp")
    stale_tmp.write_text("{}")
    long_ago = time.time() - facts.TTL_SECONDS - 5
    os.utime(old, (long_ago, long_ago))
    os.utime(stale_tmp, (long_ago, long_ago))
    unrelated = old.with_name("README")
    unrelated.write_text("kept")
    os.utime(unrelated, (long_ago, long_ago))
    facts.write(root, MID, sample())
    assert not old.exists() and not stale_tmp.exists()
    assert facts.path_for(root, MID).exists() and unrelated.exists()


def test_pruning_runs_at_most_once_per_interval(root, monkeypatch):
    facts.write(root, MID, sample())                           # prunes, starts the interval
    old = facts.path_for(root, OTHER)
    facts.write(root, OTHER, sample())
    long_ago = time.time() - facts.TTL_SECONDS - 5
    os.utime(old, (long_ago, long_ago))
    facts.write(root, "960000000000000003", sample())
    assert old.exists()                                       # within the interval: not scanned again
    monkeypatch.setattr(facts, "_last_prune", time.monotonic() - facts.PRUNE_SECONDS - 1)
    facts.write(root, "960000000000000004", sample())
    assert not old.exists()


def test_prune_counts_what_it_removed(root):
    facts.write(root, MID, sample())
    assert facts.prune(root, now=time.time() + facts.TTL_SECONDS + 10) == 1
    assert facts.read(root, MID) is None
