"""What a check looked at (``dsp.managed.seen``): every way of asking the system about a path is noted, and a change of what
it answered shows."""

from __future__ import annotations

import glob
import os
import socket
import threading
import time
from pathlib import Path

import pytest

from dsp import hermes_api
from dsp.managed import seen


@pytest.fixture(autouse=True)
def old(monkeypatch):
    """The files count as written long ago."""
    monkeypatch.setattr(seen, "TICK", 0.0)


def look(ask, leave_out=()) -> seen.Seen:
    with seen.noting(leave_out) as notes:
        ask()
    return seen.Seen.of(notes.seen().plain())


def _write(path: Path, text: str = "x") -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


READS = {
    "open": lambda p: p.exists() and open(p, encoding="utf-8").close(),
    "os.open": lambda p: os.close(os.open(p, os.O_RDONLY)),
    "Path.read_text": lambda p: p.read_text(encoding="utf-8"),
    "os.stat": lambda p: os.stat(p), "Path.is_file": lambda p: p.is_file(), "os.path.isfile": os.path.isfile,
    "os.path.getsize": os.path.getsize, "Path.stat": lambda p: p.stat(), "os.path.realpath and stat": lambda p: os.stat(
        os.path.realpath(p)), "os.access": lambda p: os.access(p, os.R_OK),
}


@pytest.mark.parametrize("how", sorted(READS))
@pytest.mark.parametrize("change", ["written", "gone", "another in its place", "closed to reading"])
def test_a_file_read_in_any_way_is_noted(tmp_path, how, change):
    path = tmp_path / "home" / "file"
    _write(path)
    found = look(lambda: READS[how](path))
    assert found.same()
    if change == "written":
        _write(path, "y")
    elif change == "gone":
        path.unlink()
    elif change == "closed to reading":
        path.chmod(0)
    else:
        _write(tmp_path / "home" / "other", "z")
        os.replace(tmp_path / "home" / "other", path)
    assert not found.same()


ABSENT = {"Path.exists": lambda p: p.exists(), "os.path.exists": os.path.exists, "os.path.isdir": os.path.isdir,
          "Path.is_dir": lambda p: p.is_dir(), "os.path.lexists": os.path.lexists, "os.path.islink": os.path.islink,
          "open": lambda p: _fails(lambda: open(p, encoding="utf-8")), "os.listdir": lambda p: _fails(lambda: os.listdir(p))}


def _fails(ask) -> None:
    with pytest.raises(OSError):
        ask()


@pytest.mark.parametrize("how", sorted(ABSENT))
def test_what_was_not_there_shows_when_it_comes(tmp_path, how):
    path = tmp_path / "home" / "later"
    path.parent.mkdir()
    found = look(lambda: ABSENT[how](path))
    assert found.same()
    path.mkdir()
    assert not found.same()


LISTS = {"os.listdir": os.listdir, "os.scandir": lambda p: list(os.scandir(p)), "Path.iterdir": lambda p: list(p.iterdir()),
         "Path.glob": lambda p: list(p.glob("*.yaml")), "glob.glob": lambda p: glob.glob(f"{p}/*.yaml"),
         "os.walk": lambda p: list(os.walk(p)), "Path.rglob": lambda p: list(p.rglob("SKILL.md"))}


@pytest.mark.parametrize("how", sorted(LISTS))
@pytest.mark.parametrize("change", ["a file more", "a folder more", "a file gone", "a file became a folder", "a file became a FIFO"])
def test_a_folder_listed_in_any_way_is_noted(tmp_path, how, change):
    folder = tmp_path / "home"
    _write(folder / "a.yaml")
    found = look(lambda: LISTS[how](folder))
    assert found.same()
    if change == "a file more":
        _write(folder / "b.yaml")
    elif change == "a folder more":
        (folder / "b").mkdir()
    else:
        (folder / "a.yaml").unlink()
        if change == "a file became a folder":
            (folder / "a.yaml").mkdir()
        elif change == "a file became a FIFO":
            os.mkfifo(folder / "a.yaml")
    assert not found.same()


def test_a_socket_that_became_a_fifo_shows(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    with socket.socket(socket.AF_UNIX) as s:
        s.bind("s")
    found = look(lambda: os.listdir("."))
    assert found.same()
    os.unlink("s")
    os.mkfifo("s")
    assert not found.same()


def test_a_json_file_that_grew_past_what_hermes_may_read_shows_and_one_that_only_changed_does_not(tmp_path):
    """The look takes the size of Hermes' state files from the listing; Hermes writes them at every turn."""
    path = tmp_path / "state.json"
    _write(path, "{}")
    found = look(lambda: os.listdir(tmp_path))
    _write(path, "{\"a\": 1}")
    assert found.same()
    with open(path, "wb") as f:
        f.truncate(hermes_api.HOME_READ_BYTES)
    assert found.same()                                          # as much as the look allows
    with open(path, "wb") as f:
        f.truncate(hermes_api.HOME_READ_BYTES + 1)
    assert not found.same()


@pytest.mark.parametrize("link", ["to a file", "to a folder"])
def test_a_link_led_elsewhere_shows(tmp_path, link):
    for name in ("one", "two"):
        _write(tmp_path / name / "file")
    target = (lambda n: tmp_path / n) if link == "to a folder" else (lambda n: tmp_path / n / "file")
    at = tmp_path / "home"
    at.symlink_to(target("one"))
    found = look(lambda: (at / "file" if link == "to a folder" else at).read_text(encoding="utf-8"))
    assert found.same()
    at.unlink()
    at.symlink_to(target("two"))
    assert not found.same()


def test_a_folder_with_more_entries_than_the_look_takes_is_the_same_only_while_nothing_moved_in_it(tmp_path, monkeypatch):
    """The review bot: one more entry changed nothing in what was kept of such a folder, a FIFO among Hermes' caches say."""
    monkeypatch.setattr(seen, "MOST", 5)
    for i in range(9):
        _write(tmp_path / "cache" / f"f{i}.txt")
    found = look(lambda: os.listdir(tmp_path / "cache"))
    assert found.same()
    os.mkfifo(tmp_path / "cache" / "new.txt")
    assert not found.same()


@pytest.mark.parametrize("relative", [False, True])
def test_a_path_up_from_a_link_is_the_one_the_system_reads(tmp_path, monkeypatch, relative):
    """The review bot: ``link/../bundles`` is beside what the link leads to, not beside the link."""
    (tmp_path / "b" / "inner").mkdir(parents=True)
    (tmp_path / "b" / "bundles").mkdir()
    (tmp_path / "a" / "bundles").mkdir(parents=True)
    (tmp_path / "a" / "link").symlink_to(tmp_path / "b" / "inner")
    monkeypatch.chdir(tmp_path / "a")
    folder = "link/../bundles" if relative else f"{tmp_path}/a/link/../bundles"
    found = look(lambda: os.listdir(folder), leave_out=[tmp_path / "a"])       # and not left out for its first letters
    assert found.same()
    _write(tmp_path / "b" / "bundles" / "new.yaml")
    assert not found.same()


def test_what_other_threads_read_is_noted_too(tmp_path):
    """Hermes loads a profile's plugins in threads."""
    paths = [tmp_path / f"p{i}" / f"f{j}" for i in range(16) for j in range(40)]
    for path in paths:
        _write(path)

    def ask():
        start = threading.Barrier(16)

        def read(i):
            start.wait()
            for path in paths[i::16]:
                path.read_text(encoding="utf-8")
        threads = [threading.Thread(target=read, args=(i,)) for i in range(16)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()

    found = look(ask)
    assert {str(p) for p in paths} <= set(found.paths)


def test_a_change_while_the_check_runs_shows(tmp_path):
    path = tmp_path / "file"
    _write(path)

    def ask():
        path.read_text(encoding="utf-8")
        time.sleep(0.02)
        _write(path, "y")
    assert not look(ask).same()


def test_a_file_written_right_before_makes_no_lasting_answer_and_a_folder_is_listed_again(tmp_path, monkeypatch):
    monkeypatch.setattr(seen, "TICK", 60.0)
    _write(tmp_path / "home" / "file")
    assert not look(lambda: (tmp_path / "home" / "file").read_text(encoding="utf-8")).same()
    found = look(lambda: os.listdir(tmp_path / "home"))
    assert found.folders[str(tmp_path / "home")][0] is None and found.same()       # by its names, not by its times
    _write(tmp_path / "home" / "more")
    assert not found.same()


def test_a_file_dated_into_the_future_is_an_ordinary_one(tmp_path, monkeypatch):
    """A time set by hand would else keep every answer from being used again."""
    path = tmp_path / "file"
    _write(path)
    ahead = time.time() + 86_400
    os.utime(path, (ahead, ahead))
    monkeypatch.setattr(seen, "TICK", 0.2)
    time.sleep(0.3)
    found = look(lambda: path.read_text(encoding="utf-8"))
    assert found.same()
    _write(path, "y")
    os.utime(path, (ahead, ahead))
    assert not found.same()


def test_nothing_is_noted_outside_the_block_or_of_what_is_left_out(tmp_path):
    _write(tmp_path / "code" / "a")
    _write(tmp_path / "home" / "b")
    real = os.stat
    found = look(lambda: [(tmp_path / n).read_text(encoding="utf-8") for n in ("code/a", "home/b")], [tmp_path / "code"])
    assert os.stat is real
    assert str(tmp_path / "home" / "b") in found.paths and str(tmp_path / "code" / "a") not in found.paths
    (tmp_path / "home" / "c").exists()
    assert str(tmp_path / "home" / "c") not in found.paths
