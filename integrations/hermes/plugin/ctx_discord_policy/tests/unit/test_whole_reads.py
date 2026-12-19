"""4.2.6: what Hermes reads of a member profile's home in a member's routed turn is bounded in kind, size and link,
and so is what the YAML it loads there costs (#738 points 1 and 2, each as a class).

Point 1: Hermes reads its own state in the home whole while it prepares and runs such a turn (``.managed``, the
models.dev registry, the plugins' install record, JSON under ``cache/``, the desktop launcher's state under
``bot-desktop/``), without looking at what a file is; a FIFO at any of them held the turn while the check passed
(executed by the review of 4.2.5 on main, 1.0.6 and 0.23.2). ``tests/contract/test_turn_reads.py`` records every file a
real Hermes opens then. Point 2: one YAML 1.1 sexagesimal number of many parts costs Hermes' loader time that grows with
the square of its parts, and the YAML Hermes loads in every routed turn costs time for each of its values. No Hermes
needed here: PyYAML's two parsers stand in for ruamel's (``hermes_api._yaml_parsers``).
"""

from __future__ import annotations

import os
import shutil
import socket
import tempfile
import types
from pathlib import Path

import pytest
from unit.test_manage import world  # noqa: F401  (fixture)

from dsp import hermes_api
from dsp.managed import restricted

MIB = 1 << 20
# Each file of Hermes' state the look bounds, with the most it lets Hermes read whole there (the models.dev registry
# and the live plugin catalog are kept larger by Hermes; everything else is small).
STATE = {".managed": MIB, "models_dev_cache.json": 16 * MIB, "models_dev_cache.etag": MIB,
         "plugins/.install-metadata.json": MIB, "bot-desktop/launcher.pid": MIB, "bot-desktop/lease.json": MIB,
         "bot-desktop/sandbox.json": MIB, "cache/plugin-catalog.json": 16 * MIB,
         "cache/prompt_cache_routes.json": MIB, "cache/local_endpoint_probes.json": MIB,
         "cache/image_token_costs.json": MIB, "cache/tool_discovery_cache.json": MIB,
         "cache/model_metadata_of_a_later_release.json": MIB, ".skills_prompt_snapshot.json": MIB}


def _spoil(path, spoil: str, limit: int) -> str:
    """``path`` made into a FIFO, a link to /dev/zero or a file one byte above ``limit``; what the look names."""
    path.parent.mkdir(parents=True, exist_ok=True)
    if spoil == "fifo":
        os.mkfifo(path)
        return "a FIFO"
    if spoil == "zero":
        if not os.path.exists("/dev/zero"):
            pytest.skip("no /dev/zero")
        path.symlink_to("/dev/zero")
        return "a character device"
    with open(path, "wb") as out:
        out.truncate(limit + 1)
    return hermes_api.TOO_LARGE


@pytest.mark.parametrize("spoil", ["fifo", "zero", "large"])
@pytest.mark.parametrize("where", sorted(STATE))
def test_hermes_state_read_whole_in_a_members_turn_is_bounded(world, where, spoil):
    """#738 point 1: a file of Hermes' state it reads whole in a member's turn, spoiled, is named, and the check fails
    before the turn. Red on 4.2.5: no finding."""
    home = world.home("members")
    path = home / where
    expected = _spoil(path, spoil, STATE[where])
    assert (path, expected) in hermes_api.home_unreadable(home)
    assert not restricted.check("members", world.root).ok
    os.unlink(path)
    path.write_text("{}", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


@pytest.mark.parametrize("where", ["models_dev_cache.json", "cache/plugin-catalog.json"])
def test_the_large_state_hermes_keeps_passes_up_to_its_bound(world, where):
    """The models.dev registry (3.2 to 7.1 MB in the homes of a gateway in use) and the live plugin catalog (6.5 MB;
    Hermes refuses a download beyond 16 MiB) pass up to 16 MiB each."""
    home = world.home("members")
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    with open(path, "wb") as out:
        out.truncate(16 * MIB)
    assert hermes_api.home_unreadable(home) == []


@pytest.mark.parametrize("where", ["cache/a_cache_of_a_later_release", "bot-desktop/env", "log_hash_salt",
                                   "a_file_of_a_later_release", "logs/agent.log", "logs/errors.log",
                                   "cache/scratch/.last_prune"])
def test_a_fifo_or_device_among_hermes_state_is_named_by_any_name(world, where):
    """Hermes opens files at the top of the home, in ``cache/`` and ``bot-desktop/`` by names that change from release
    to release, and writes the logs of a member's turn and its scratch marker by name (a FIFO holds a writer as it
    holds a reader): a FIFO or a device there is named whatever its name. Red on 4.2.5: no finding."""
    home = world.home("members")
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    os.mkfifo(path)
    assert hermes_api.home_unreadable(home) == [(path, "a FIFO")]
    os.unlink(path)
    if os.path.exists("/dev/zero"):
        path.symlink_to("/dev/zero")
        assert hermes_api.home_unreadable(home) == [(path, "a character device")]


def test_what_hermes_keeps_there_and_does_not_read_whole_passes(world):
    """A socket (the desktop's ``rfb.sock``; an open of one fails at once), folders, a log that grows, a notice log of
    JSON lines and the shared metrics database (SQLite reads it in pages) are no findings by their size. Holds on
    4.2.5 too."""
    home = world.home("members")
    for folder in ("cache/scratch", "bot-desktop/xdg", "telemetry/shared_metrics"):
        (home / folder).mkdir(parents=True)
    for where in ("bot-desktop/launcher.log", "cache/left-core-notices.jsonl", "telemetry/shared_metrics/metrics.sqlite3"):
        with open(home / where, "wb") as out:
            out.truncate(2 * MIB)
    short = Path(tempfile.mkdtemp(prefix="dsp-"))   # a socket's path must be short: bound here, linked from the home
    server = socket.socket(socket.AF_UNIX)
    try:
        server.bind(str(short / "rfb.sock"))
        (home / "bot-desktop" / "rfb.sock").symlink_to(short / "rfb.sock")
        assert hermes_api.home_unreadable(home) == []
    finally:
        server.close()
        shutil.rmtree(short)


def test_the_shared_metrics_database_is_bounded_in_kind(world):
    """Hermes opens ``telemetry/shared_metrics/metrics.sqlite3`` in a member's turn (recorded on main): a FIFO there is
    named. Red on 4.2.5: no finding."""
    home = world.home("members")
    path = home / "telemetry" / "shared_metrics" / "metrics.sqlite3"
    path.parent.mkdir(parents=True)
    os.mkfifo(path)
    assert hermes_api.home_unreadable(home) == [(path, "a FIFO")]


def test_hermes_state_counts_toward_what_the_look_lets_hermes_read_whole(world):
    """The state Hermes reads whole counts toward the bytes the look lets Hermes read whole together: two large files,
    each within its own bound, beyond it together are named. Red on 4.2.5: no finding."""
    home = world.home("members")
    for where in ("models_dev_cache.json", "cache/plugin-catalog.json", "cache/router_catalog.json"):
        (home / where).parent.mkdir(parents=True, exist_ok=True)
        with open(home / where, "wb") as out:
            out.truncate(16 * MIB if "cache/router" not in where else MIB)
    assert [what for _path, what in hermes_api.home_unreadable(home)] == [hermes_api.TOO_MUCH]


def test_the_runtime_check_sees_a_fifo_put_among_hermes_state_and_not_hermes_own_rewrites(world):
    """The runtime hook reuses a check while its inputs' signature stands: a FIFO or a link put into ``cache/`` or
    ``bot-desktop/`` changes it at once; Hermes rewriting a cache there (a new regular file in place of the old) does
    not, nor a turn's scratch file or log, so a member's turn costs the next message no new check. Red on 4.2.5: the FIFO
    left the signature as it was."""
    from dsp.policy import hooks

    home = world.home("members")
    (home / "cache").mkdir()
    path = home / "cache" / "prompt_cache_routes.json"
    path.write_text("{}", encoding="utf-8")
    (home / "cache" / "scratch").mkdir()
    (home / "logs").mkdir()
    before = hooks.check_inputs("members", world.root)
    spare = home / "cache" / ".tmp-write"
    spare.write_text('{"route": "longer than before"}', encoding="utf-8")
    os.replace(spare, path)
    (home / "cache" / "scratch" / "turn-1").write_text("x", encoding="utf-8")       # a turn's scratch file, a log
    (home / "logs" / "agent.log").write_text("a line\n", encoding="utf-8")
    assert hooks.check_inputs("members", world.root) == before
    os.unlink(path)
    os.mkfifo(path)
    assert hooks.check_inputs("members", world.root) != before


# ── point 2: what the YAML Hermes loads costs ──────────────────────────────────────────────────────────────────────

def _sexagesimal(parts: int, head: str = "x: ") -> str:
    return head + "1" + ":00" * (parts - 1) + "\n"


@pytest.mark.parametrize("where", ["config.yaml", "status_phrases.yaml", "status_phrases/more.yaml",
                                   "skins/default.yaml", "plugins/other/plugin.yaml", "skills/notes/SKILL.md"])
@pytest.mark.parametrize("form", ["plain", "tagged int", "quoted with an int tag", "a key", "underscores and sign",
                                  "a sign in each part", "a space in each part", "Arabic-Indic digits",
                                  "a verbatim tag", "a %TAG handle"])
def test_a_sexagesimal_number_of_many_parts_is_named(world, where, form):
    """#738 point 2 (executed on main, 1.0.6 and 0.23.2): Hermes' loader computes a YAML 1.1 sexagesimal integer part
    by part with a growing base, in time that grows with the square of its parts: 524 313 bytes of ``1:00:00…`` in
    ``status_phrases.yaml`` cost every routed turn 3.8 to 8.5 s, within every bound of 4.2.5. A scalar of more than 64
    such parts is named wherever the look parses YAML, in any style an int tag reads; with a tag, whatever its parts
    hold, since the constructor reads each with ``int()`` (the independent review of 4.2.6, executed on main: a sign
    or a space in each part, or Arabic-Indic digits, passed the first build and cost a turn 7 to 20 s more). Red on
    4.2.5: no finding."""
    home = world.home("members")
    body = {"plain": _sexagesimal(65), "tagged int": "x: !!int " + _sexagesimal(65, ""),
            "quoted with an int tag": 'x: !!int "' + _sexagesimal(65, "").strip() + '"\n',
            "a key": _sexagesimal(65, "").strip() + ": 1\n",
            "underscores and sign": "x: -1_0" + ":0_0" * 64 + "\n",
            "a sign in each part": "x: !!int 1" + ":+0" * 64 + "\n",
            "a space in each part": 'x: !!int "1' + ": 0" * 64 + '"\n',
            "Arabic-Indic digits": "x: !!int 1" + ":\u0660" * 64 + "\n",
            "a verbatim tag": "x: !<tag:yaml.org,2002:int> " + _sexagesimal(65, ""),
            "a %TAG handle": "%TAG !e! tag:yaml.org,2002:\n---\nx: !e!int " + _sexagesimal(65, "")}[form]
    if form == "a %TAG handle" and where in ("config.yaml", "skills/notes/SKILL.md"):
        pytest.skip("a directive stands before the document, not inside config.yaml's or a frontmatter's text")
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    text = "---\n" + body + "---\nbody\n" if where.endswith("SKILL.md") else body
    if where == "config.yaml":
        text = path.read_text(encoding="utf-8") + body.replace("x:", "x_extra:", 1)
    path.write_text(text, encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [path], found        # on 4.2.5: [] (the finding before its name)
    assert found[0][1] == hermes_api.TOO_COSTLY
    result = restricted.check("members", world.root)
    assert any("64 parts" in problem for problem in result.problems), result.problems


def test_a_time_of_a_few_parts_passes(world):
    """What a real profile writes (``1:30``, ``12:30:45``) and 64 parts pass; so does a string of colons that is no
    number. Holds on 4.2.5 too."""
    home = world.home("members")
    (home / "status_phrases.yaml").write_text("a: 1:30\nb: 12:30:45\n" + _sexagesimal(64, "c: ")
                                              + "d: '" + "a:" * 200 + "'\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


def _values(count: int, key: str = "thinking") -> str:
    """A status phrase file of about ``count`` values (a list of short phrases)."""
    return f"{key}: [" + ", ".join(["p"] * (count - 2)) + "]\n"


def test_the_yaml_hermes_loads_in_every_turn_is_bounded_in_values_together(world):
    """#738 point 2, the cost per value: Hermes' loader took about 16 us a value with its C parser and 44 us with its
    pure one (main), and Hermes loads ``config.yaml``, the status phrases, locales and skins of a member's home in
    every routed turn; each file within the bound of one document (100 000 values) cost a turn 1.6 to 4.4 s, and
    ``status_phrases/`` holds as many files as the bytes allow. Together they are bounded by 20 000 values, 30 times
    what the homes of a gateway in use held. Red on 4.2.5: no finding."""
    home = world.home("members")
    (home / "status_phrases").mkdir()
    for number in range(2):
        (home / "status_phrases" / f"p{number}.yaml").write_text(_values(9_000), encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []
    third = home / "status_phrases" / "p2.yaml"
    third.write_text(_values(9_000), encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [third], found       # on 4.2.5: [] (the finding before its name)
    assert found[0][1] == hermes_api.TURN_VALUES
    assert not restricted.check("members", world.root).ok


def test_yaml_hermes_does_not_load_in_a_turn_is_not_counted_toward_it(world):
    """A skill's frontmatter, a plugin's manifest and Hermes' copies of config.yaml are not loaded in every routed turn:
    their values are bounded per document, not toward the turn's. Holds on 4.2.5 too."""
    home = world.home("members")
    for where in ("plugins/other/plugin.yaml", "backups/config/config.yaml.good.20261219-101742"):
        (home / where).parent.mkdir(parents=True, exist_ok=True)
        (home / where).write_text(_values(7_000, "name"), encoding="utf-8")
    (home / "skills" / "notes").mkdir(parents=True)
    (home / "skills" / "notes" / "SKILL.md").write_text("---\n" + _values(7_000, "name") + "---\nbody\n",
                                                         encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


# ── #738 point 4 (b): the copies of config.yaml Hermes loads, and no others ────────────────────────────────────

_BOMB = "a0: &a0 [x, x, x, x, x, x, x, x, x, x]\n" + "".join(
    f"a{i}: &a{i} [" + ", ".join([f"*a{i - 1}"] * 10) + "]\n" for i in range(1, 8))


@pytest.mark.parametrize("where", ["backups/config/config.yaml.corrupt.20261219-090000",
                                   "backups/config/config.yaml.pre-setup.20261219-090000",
                                   "backups/config/config.yaml.bak.1", "config.yaml.bak",
                                   "config.yaml.pre-dsp424-20261218T225704Z"])
@pytest.mark.parametrize("text", ["model: [unclosed\n" + "x: [" * 1100 + "\n", _BOMB])
def test_a_copy_of_config_yaml_hermes_never_loads_is_no_finding(world, where, text):
    """(b) Hermes parses one copy of config.yaml: its newest good one under ``backups/config/``
    (``config_backups.load_newest_good_backup``, 0.23.2, 1.0.6 and main), never one of another reason or one beside the
    file. Such a copy, broken or full of aliases, is no finding. Red on 4.2.5: "write it flatter", "write it without
    such aliases"."""
    home = world.home("members")
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


def test_a_good_copy_beyond_a_bound_is_named_with_its_remedy(world):
    """(b) A good copy Hermes may load, beyond a bound, is still a finding; the remedy is to remove it, not to rewrite
    a file Hermes wrote. Red on 4.2.5: "write it without such aliases"."""
    home = world.home("members")
    path = home / "backups" / "config" / "config.yaml.good.20261219-090000"
    path.parent.mkdir(parents=True)
    path.write_text(_BOMB, encoding="utf-8")
    problems = restricted.check("members", world.root).problems
    assert len(problems) == 1 and str(path) in problems[0], problems
    assert problems[0].endswith("; " + "remove that copy (Hermes loads its newest good copy of config.yaml when the "
                                "file breaks, and writes a new one the next time it loads the file)"), problems



def test_values_read_before_a_parser_stops_count_toward_the_turn(world):
    """The independent review of 4.2.6 (executed on main): a status phrase file without its closing bracket reads to
    its end in neither parser, and the values read until then counted 0, while Hermes' loader reads them in every turn
    (twice: C, then pure) before it fails: ten such files passed and cost a turn 45 s more, the check itself 97 s. Those
    values count now, and the file where they pass the turn's bound is named (the look reads no further). Red on 4.2.5:
    no finding."""
    home = world.home("members")
    (home / "status_phrases").mkdir()
    first = home / "status_phrases" / "p0.yaml"
    first.write_text("thinking: [" + "p, " * 12_000 + "\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []
    second = home / "status_phrases" / "p1.yaml"
    second.write_text("thinking: [" + "p, " * 12_000 + "\n", encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [second], found       # on 4.2.5: []
    assert found[0][1] == hermes_api.TURN_VALUES


@pytest.mark.parametrize("folder", ["", "cache", "bot-desktop", "skins", "locales", "status_phrases"])
def test_a_folder_hermes_opens_files_in_by_name_that_cannot_be_listed_is_named(world, monkeypatch, folder):
    """The independent review of 4.2.6 (executed on main, a gateway without root's rights): ``cache/`` of mode 0311 let
    Hermes open ``cache/prompt_cache_routes.json`` by its name, a FIFO, while the look could not list the folder and
    passed; the turn hung. Such a folder of the home (the top, its YAML and state folders) is a finding, as a saved
    logins' folder is. Listing is stood in for (the tests run as root). Red on 4.2.5: no finding."""
    home = world.home("members")
    target = home / folder if folder else home
    target.mkdir(parents=True, exist_ok=True)
    real = os.scandir

    def scandir(path="."):
        if os.fspath(path) == os.fspath(target):
            raise PermissionError(13, "Permission denied", os.fspath(path))
        return real(path)
    monkeypatch.setattr(os, "scandir", scandir)
    found = hermes_api.home_unreadable(home)
    assert (target, "a folder the check cannot list") in found, found


@pytest.mark.parametrize("where", ["cache/left-core-agent-importers.failed", "cache/a_state_file_of_a_later_release"])
def test_every_file_directly_in_cache_is_bounded_in_size(world, where):
    """Hermes 0.23.2 reads ``cache/left-core-<plugin>.failed`` whole in a member's turn (recorded by the contract test):
    every regular file directly in ``cache/`` is bounded like the JSON there. Red on 4.2.5: no finding."""
    home = world.home("members")
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    with open(path, "wb") as out:
        out.truncate(MIB + 1)
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [path], found
    assert found[0][1] == hermes_api.TOO_LARGE


def test_a_fifo_beside_the_shared_metrics_database_is_named(world):
    """SQLite opens the database's journal and WAL beside it by itself: a FIFO there is named. Red on 4.2.5: no
    finding."""
    home = world.home("members")
    folder = home / "telemetry" / "shared_metrics"
    folder.mkdir(parents=True)
    os.mkfifo(folder / "metrics.sqlite3-wal")
    assert hermes_api.home_unreadable(home) == [(folder / "metrics.sqlite3-wal", "a FIFO")]


# ── the independent review's second round ─────────────────────────────────────────────────────────────────────

_P = (1 << 61) - 1       # every multiple of it has Python's hash 0: the hash of a number is not salted


@pytest.mark.parametrize("form", ["a mapping", "a mapping in hex", "merged from anchors", "an ordered map",
                                  "keys that are lists", "base-60 keys"])
def test_keys_hermes_reads_into_one_dict_with_one_hash_are_named(world, form):
    """The independent review of 4.2.6, second round (executed on main): 9 943 int keys of one hash in
    ``model.extra_body`` (an allowed key) held every member's turn beyond 150 s; ruamel checks each key against those
    before it and Hermes deep-copies the configuration at every ``load_config()``. Keys Hermes reads as numbers are
    counted by hash in each document, also where an alias merges or repeats them and across an ``!!omap``, and keys that
    are collections: more than 64 of one hash is a finding. Red on 4.2.5: no finding."""
    home = world.home("members")
    keys = [_P * i for i in range(1, 70)]
    body = {"a mapping": "x: {" + ", ".join(f"{k}: 1" for k in keys) + "}\n",
            "a mapping in hex": "x: {" + ", ".join(f"0x{k:x}: 1" for k in keys) + "}\n",
            "merged from anchors": "".join(f"a{j}: &a{j} {{" + ", ".join(f"{k}: 1" for k in keys[j * 23:j * 23 + 23])
                                           + "}\n" for j in range(3)) + "m:\n  <<: [*a0, *a1, *a2]\n",
            "an ordered map": "x: !!omap [" + ", ".join(f"{{{k}: 1}}" for k in keys) + "]\n",
            "keys that are lists": "x: {" + ", ".join(f"? [{k}]: 1" for k in keys) + "}\n",
            "base-60 keys": "x: {" + ", ".join(f"{k // 60}:{k % 60}: 1" for k in keys) + "}\n"}[form]
    path = home / "status_phrases.yaml"
    path.write_text(body, encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [path], found        # on 4.2.5: []
    assert found[0][1] == hermes_api.COLLIDES
    assert "keys that Hermes reads as numbers with one hash" in restricted._blocked_text(path, found[0][1], "")


def test_keys_of_one_text_or_of_real_ids_pass(world):
    """Strings (their hash is salted per process), Discord ids as keys, and a key repeated in a few mappings pass.
    Holds on 4.2.5 too."""
    home = world.home("members")
    (home / "status_phrases.yaml").write_text(
        "x: {" + ", ".join(f"'{_P * i}': 1" for i in range(1, 200)) + "}\n"
        + "y: {" + ", ".join(f"{1200000000000000000 + i}: 1" for i in range(500)) + "}\n"
        + "".join(f"z{j}: {{1200000000000000001: a}}\n" for j in range(10)), encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


def test_the_yaml_of_a_turn_is_bounded_in_bytes_and_all_yaml_the_check_reads_in_values(world):
    """Second round: four status phrase files of comments with one error at the end (0 values) cost a turn's reader
    3 to 4.5 s (Hermes reads a file that fails twice, C then pure) and the check 16 s; good copies of many documents
    each took the check 106 s. The YAML Hermes loads in every turn is bounded in bytes (128 KiB together), and all YAML
    the check reads in values (25 000 together). Red on 4.2.5: no finding."""
    home = world.home("members")
    (home / "status_phrases").mkdir()
    comments = home / "status_phrases" / "p0.yaml"
    comments.write_text("#\n" * (70 << 10) + "]\n", encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [comments], found     # on 4.2.5: []
    assert found[0][1] == hermes_api.TOO_MUCH
    comments.unlink()
    copies = home / "backups" / "config"
    copies.mkdir(parents=True)
    for number in range(3):
        (copies / f"config.yaml.good.2026121{number}-090000").write_text(
            "".join("---\nx: [" + ", ".join(["p"] * 3_000) + "]\n" for _ in range(3)), encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [what for _named, what in found] == [hermes_api.LOOK_VALUES], found


def test_a_check_longer_than_its_reuse_is_reused(world, monkeypatch):
    """Second round (executed): the runtime hook stamped a check with the time before it, so one longer than
    ``CHECK_TTL`` was never reused and every member's message ran it again. It is stamped when it is done. Red on
    4.2.5: the second message checked again."""
    from dsp.policy import hooks

    clock = [1000.0]
    runs = []

    def slow_check(name, root):
        runs.append(name)
        clock[0] += hooks.CHECK_TTL + 5            # the check takes longer than the reuse
        return types.SimpleNamespace(ok=True)
    monkeypatch.setattr(hooks.time, "monotonic", lambda: clock[0])
    monkeypatch.setattr(hooks.manage, "serves_members", lambda name, root: True)
    monkeypatch.setattr(hooks.manage, "check_member_profile", slow_check)
    hooks._CHECKS.pop("members", None)
    assert hooks.member_profile_ok("members", world.root)
    clock[0] += 1
    assert hooks.member_profile_ok("members", world.root)
    assert runs == ["members"], runs


def test_a_member_profiles_config_yaml_is_bounded_in_values_and_its_extra_body_in_size(world):
    """Second round (executed on main): Hermes loads a member profile's ``config.yaml`` several times in a routed turn
    and deep-copies it at every load; 2 000 values more in ``model.extra_body`` (an allowed key) took a turn 8 s more,
    5 000 13 s, the check 2.6 and 4.5 s. ``config.yaml`` holds 1 000 values at most (real member profiles: 163 to
    457), and any ``extra_body`` 64 (Hermes adds it to every model call). Red on 4.2.5: no finding."""
    home = world.home("members")
    path = home / "config.yaml"
    text = path.read_text(encoding="utf-8")
    path.write_text(text + "x_many:\n" + "".join(f"  k{i}: v\n" for i in range(600)), encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [path], found         # on 4.2.5: []
    assert found[0][1] == hermes_api.CONFIG_VALUES
    path.write_text(text, encoding="utf-8")
    config = world.read("members")
    config.setdefault("model", {})["extra_body"] = {f"option_{i}": i for i in range(40)}
    world.write("members", config)
    problems = restricted.check("members", world.root).problems
    assert any(p.startswith("model.extra_body holds more than 64 values") for p in problems), problems
    config["model"]["extra_body"] = {"reasoning": {"effort": "high"}, "provider": {"order": ["a", "b"]}}
    world.write("members", config)
    assert not any("extra_body" in p for p in restricted.check("members", world.root).problems)


@pytest.mark.parametrize("where", ["status_phrases.yaml", "locales/en.yaml", "skins/default.yaml"])
@pytest.mark.parametrize("form", ["a text repeated by alias", "a long key repeated down a path"])
def test_yaml_whose_text_grows_with_its_aliases_is_named(world, where, form):
    """The independent review of 4.2.6, third round (executed at Hermes' readers on main): Hermes' readers build text
    from what they load, an alias is one value and its anchor's whole text: 12 000 aliases of an 82 KB text in
    ``status_phrases.yaml`` took the turn's phrases 3.8 s and 959 MB, a 20 000-character key repeated down 64 levels of
    ``locales/en.yaml`` gave each leaf a key of 1.28 MB. A document is bounded in the text it grows to with its aliases
    written out (1 MiB) and in the characters of the keys along a path (1 KiB). Red on 4.2.5: no finding."""
    home = world.home("members")
    body = {"a text repeated by alias": "s: &s " + "x" * 20_000 + "\nstatus: [[" + ", ".join(["*s"] * 60) + "]]\n",
            "a long key repeated down a path": "k: &k " + "a" * 400 + "\nm:\n" + "".join(
                "  " * (i + 1) + "*k :\n" for i in range(3)) + "        leaf: x\n"}[form]
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(body, encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [path], found        # on 4.2.5: []
    assert found[0][1] == hermes_api.EXPANDS


def test_text_and_key_paths_of_real_size_pass(world):
    """A long text once, a mapping of long texts as a value, keys of real length down a deep path, an alias of a short
    text a few times: no finding (a value is no key, however long). Holds on 4.2.5 too."""
    home = world.home("members")
    (home / "status_phrases.yaml").write_text(
        "status: [" + "x" * 60_000 + "]\n" + "a: &a short\nb: [*a, *a, *a]\n"
        + "big:\n  text: " + "y" * 3_000 + "\n  more: {inner: " + "z" * 3_000 + "}\n"
        + "".join("  " * i + f"level_{i}_with_a_name:\n" for i in range(12)) + "  " * 12 + "leaf: x\n",
        encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


@pytest.mark.parametrize("encode", ["utf-8", "utf-16", "a NUL inside each reference"])
@pytest.mark.parametrize("name", [".env", ".op.env"])
def test_a_dotenv_whose_values_grow_with_their_references_is_named(world, name, encode):
    """The independent review of 4.2.6, fourth round (executed on main): Hermes fills in ``${NAME}`` in each value of a
    profile's ``.env`` from the lines before it, each time it reads the file; 2 498 bytes whose lines each named the one
    before ten times grew to 10^9 characters, took the check 16 to 21 s and 1.2 GB, and one line more ended it out of
    memory. The look bounds what the values grow to, without building them. Red on 4.2.5: no finding."""
    home = world.home("members")
    path = home / name
    reference = "$\x00{ANTHROPIC_API_KEY}" if encode.startswith("a NUL") else "${ANTHROPIC_API_KEY}"
    text = ("ANTHROPIC_API_KEY=" + "a" * 1000 + "\n"
            + "".join("ANTHROPIC_API_KEY=" + reference * 10 + "\n" for _ in range(6)))
    path.write_bytes(text.encode("utf-16" if encode == "utf-16" else "utf-8"))
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [path], found        # on 4.2.5: []
    assert found[0][1] == hermes_api.GROWS


def test_references_of_config_yaml_behind_an_anchor_count_each_time_they_stand(world):
    """The fifth round (executed on main): behind a YAML anchor, 900 references passed a count of the text, and
    Hermes fills in each where it stands. Red on 4.2.5: no finding."""
    home = world.home("members")
    path = home / "config.yaml"
    path.write_text(path.read_text(encoding="utf-8") + "x_ref: &r '${A}'\nx_refs: [" + ", ".join(["*r"] * 20)
                    + "]\n", encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [path], found        # on 4.2.5: []
    assert found[0][1] == hermes_api.GROWS


def test_a_config_yaml_with_many_references_is_named_and_a_few_pass(world):
    """Hermes fills in the references of ``config.yaml`` from those values at every load: more than 16 are a finding;
    a few (an api_key, a base_url, a header) and a ``.env`` that names the environment pass. Red on 4.2.5: no finding."""
    home = world.home("members")
    (home / ".env").write_text("A=x\nB=${A}\nC=${HOME}/bin\n", encoding="utf-8")
    path = home / "config.yaml"
    text = path.read_text(encoding="utf-8")
    path.write_text(text + "x_refs: [" + ", ".join(["'${A}'"] * 3) + "]\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []
    path.write_text(text + "x_refs: [" + ", ".join(["'${A}'"] * 17) + "]\n", encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [path], found        # on 4.2.5: []
    assert found[0][1] == hermes_api.GROWS
