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
import time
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
         "cache/model_metadata_of_a_later_release.json": MIB, ".skills_prompt_snapshot.json": MIB,
         # what the gateway reads whole in a member's dispatch (the class review of 4.2.6, recorded on Hermes' own
         # dispatch path by tests/contract/test_dispatch_reads.py)
         "runtime/active_sessions.json": MIB, "state/rich_sent_index.json": MIB, "log_hash_salt": MIB, "ESTOP": MIB,
         "cache/left-core-notices.jsonl": MIB, "rate_limits/nous.json": MIB, "sessions/sessions.json": MIB,
         "skills/SKILL.md": MIB, "pending_messages/pending-0123abcd.json": MIB,
         # what the commands an operator lets members run read whole on the gateway's event loop or in its threads
         # (the second review of 4.2.6, NB3, recorded on main, 1.0.6 and 0.23.2 by dispatching each command)
         "cron/suggestions.json": MIB, "memories/MEMORY.md": MIB, "memories/USER.md": MIB,
         "pending/memory/abcdef01.json": MIB, "pending/skills/abcdef02.json": MIB, "proxy/iron-proxy.pid": MIB,
         "proxy/mappings.json": MIB, "pastes/pending.json": MIB}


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
                                   "cache/scratch/.last_prune",
                                   # the folders the gateway touches in a member's dispatch (the class review of 4.2.6),
                                   # by a name no list holds
                                   "runtime/a_file_of_a_later_release", "state/a_file_of_a_later_release",
                                   "backups/config/config.yaml.next.20261219-090000",
                                   "sessions/20261219_000000_0123abcd.jsonl", "rate_limits/another_provider.json",
                                   # the folders of the commands an operator lets members run (NB3)
                                   "cron/a_file_of_a_later_release", "memories/a_file_of_a_later_release",
                                   "pending/memory/a_file_of_a_later_release", "pending/skills/abcdef02.json.tmp",
                                   "pastes/a_file_of_a_later_release", "proxy/a_file_of_a_later_release"])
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
    """A socket (the desktop's ``rfb.sock``; an open of one fails at once), folders, logs that grow, the session
    database with its WAL and the shared metrics database (SQLite reads them in pages) are no findings by their size.
    (The notice log of plugins that left the core, ``cache/left-core-notices.jsonl``, was here until the class review of
    4.2.6: Hermes reads it whole, recorded on its dispatch path.) Holds on 4.2.5 too."""
    home = world.home("members")
    for folder in ("cache/scratch", "bot-desktop/xdg", "telemetry/shared_metrics", "logs"):
        (home / folder).mkdir(parents=True, exist_ok=True)
    for where in ("bot-desktop/launcher.log", "logs/agent.log", "state.db", "state.db-wal",
                  "telemetry/shared_metrics/metrics.sqlite3"):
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


# ── the class review of 4.2.6 ─────────────────────────────────────────────────────────────────────────────────

def _aliases_of_an_earlier_document(n: int) -> str:
    """The class review's file (executed on main: 127 KB took the look 515 s, 4.2.5 1.2 s): an anchor of 800 number
    keys, one of 60 aliases of it, and as many documents ``--- *b`` as the bytes hold."""
    head = "a: &a {" + ", ".join(f"{i}: 0" for i in range(800)) + "}\nb: &b [" + ", ".join(["*a"] * 60) + "]\n"
    return head + "--- *b\n" * max(0, (n - len(head)) // 7)


def _anchors_of_each_document(n: int) -> str:
    doc = "a: &a {" + ", ".join(f"{i}: 0" for i in range(300)) + "}\nb: [" + ", ".join(["*a"] * 60) + "]\n---\n"
    return doc * max(1, n // len(doc))


def _a_mapping_merged_again_and_again(n: int) -> str:
    head = "a: &a {" + ", ".join(f"k{i}: {i}" for i in range(40)) + "}\nl:\n"
    return head + "- {<<: *a}\n" * max(0, (n - len(head)) // 11)


def _anchors_in_anchors(n: int) -> str:
    text = "a0: &a0 {" + ", ".join(f"{i}: 0" for i in range(60)) + "}\n"
    level = 1
    while len(text) < n:
        text += f"a{level}: &a{level} [" + ", ".join([f"*a{level - 1}"] * 2) + "]\n"
        level += 1
    return text


def _plain_list(n: int) -> str:
    return "x: [" + ", ".join(["p"] * (n // 3)) + "]\n"


def _anchors_nested_deep(n: int) -> str:
    """97 levels of anchored mappings, inside them 60 aliases of an anchor of 800 number keys (the class review's
    second look: 12 KB took ``_yaml_shape`` 1.77 s, a plain list 0.12 s; each key was counted in every open anchor)."""
    head = "".join("  " * i + f"k{i}: &n{i}\n" for i in range(97))
    pad = "  " * 97
    body = (pad + "a: &a {" + ", ".join(f"{i}: 0" for i in range(800)) + "}\n" + pad + "b: ["
            + ", ".join(["*a"] * 60) + "]\n")
    text = head + body
    return text + "".join(pad + f"x{i}: y\n" for i in range(max(0, (n - len(text)) // (len(pad) + 9))))


_LOOK_COST_FORMS = {"aliases of an earlier document's anchor": _aliases_of_an_earlier_document,
                    "anchors of each document repeated": _anchors_of_each_document,
                    "a mapping merged again and again": _a_mapping_merged_again_and_again,
                    "anchors in anchors": _anchors_in_anchors,
                    "anchors nested deep": _anchors_nested_deep}


def _look_seconds(home: Path, runs: int = 3) -> float:
    best = None
    for _ in range(runs):
        started = time.perf_counter()
        hermes_api.home_unreadable(home)
        took = time.perf_counter() - started
        best = took if best is None else min(best, took)
    return best


@pytest.mark.parametrize("where", ["status_phrases.yaml", "backups/config/config.yaml.good.20261219-090000"])
@pytest.mark.parametrize("form", sorted(_LOOK_COST_FORMS))
def test_the_looks_own_time_grows_with_what_it_reads_and_no_faster(world, where, form):
    """The class review of 4.2.6 (executed on main): the look's own count of key hashes replayed every key of an
    anchor at each of its aliases, also of an anchor of an earlier document, and counted the values of a file only after
    the file: 127 KB at the top of a member's home took the look 515 s before it named the file (4.2.5: 1.2 s), and the
    check of every member's message waited for it. The look at a file of 16 KiB in each form of aliases, where Hermes
    reads it in a turn and as a good copy of config.yaml, takes at most four times what it takes for a plain list of the
    same size (the shortest of three runs each), and the look still names the file where it holds more than its bounds
    let Hermes load. Red on 4.2.6 before the class review: the first form took about 230 times as long at 13 KB."""
    home = world.home("members")
    plain = home.parent / "plain-control"
    shutil.copytree(home, plain, symlinks=True)
    path, beside = home / where, plain / where
    for target, text in ((path, _LOOK_COST_FORMS[form](16 << 10)), (beside, _plain_list(16 << 10))):
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text, encoding="utf-8")
    took, control = _look_seconds(home), _look_seconds(plain)
    assert took <= 4 * control + 0.05, (form, round(took, 3), round(control, 3))
    assert [named for named, _what in hermes_api.home_unreadable(home)] == [path]


def test_keys_an_alias_merges_are_counted_each_time_it_merges_them(world):
    """An anchored mapping of 40 keys of one hash costs nothing much once; merged into two more mappings, Hermes' loader
    checks 120 such keys (the look counts a document's keys of one hash wherever an alias merges them: mutant M11 of the
    class review, which dropped that count, passed every test). Two merges are named, the anchor alone passes."""
    home = world.home("members")
    anchor = "a: &a {" + ", ".join(f"{_P * i}: 1" for i in range(1, 41)) + "}\n"
    path = home / "status_phrases.yaml"
    path.write_text(anchor, encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []
    path.write_text(anchor + "b: {<<: *a}\nc: {<<: *a}\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [(path, hermes_api.COLLIDES)]


@pytest.mark.parametrize("value", ["", "x"])
def test_a_dotenv_of_more_names_than_hermes_fills_in_cheaply_is_named(world, value):
    """The class review of 4.2.6 (executed on main): Hermes fills in each line of ``.env`` from a copy of every name
    set before it, so 19 349 names with empty values (128 KiB, no reference) passed the look and took the check 138 s.
    ``.env`` and ``.op.env`` may set 1 024 values together; one more is named, in either file. Red on 4.2.6 before the
    class review: no finding."""
    home = world.home("members")
    names = "".join(f"A{i:x}={value}\n" for i in range(1_024))
    (home / ".env").write_text(names, encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []
    (home / ".env").write_text(names + f"B={value}\n", encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [home / ".env"], found  # first the finding, then its name
    assert found[0][1] == hermes_api.ENV_NAMES and hermes_api.HOME_ENV_NAMES == 1_024
    (home / ".env").write_text(names[: len(names) // 2], encoding="utf-8")
    (home / ".op.env").write_text(names[len(names) // 2:] + f"B={value}\n" + f"C={value}\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [(home / ".op.env", hermes_api.ENV_NAMES)]
    assert "more than 1024 values together" in restricted._blocked_text(home / ".op.env", hermes_api.ENV_NAMES, "")


def test_a_dotenv_that_repeats_its_names_is_counted_by_line(world):
    """Hermes copies every name set before a line at each line with a value, a name set again too: the class review's
    second look (executed on main) passed 1 024 names over 177 249 lines (6.4 s a reading) and one name over 262 128
    lines (0.54 s a reading, the look itself 5.8 s). Lines with a value count, each time; a file of more than 16 384
    lines is named before it is parsed; 1 024 lines of ten names pass."""
    home = world.home("members")
    (home / ".env").write_text("".join(f"A{i % 10}=x\n" for i in range(hermes_api.HOME_ENV_NAMES)), encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []
    (home / ".env").write_text("".join(f"A{i % 10}=x\n" for i in range(5_000)), encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [(home / ".env", hermes_api.ENV_NAMES)]
    (home / ".env").write_text("A=x\n" + "# a comment\n" * (hermes_api.HOME_ENV_LINES + 1), encoding="utf-8")
    parsed = []
    real = hermes_api._dotenv_readings
    hermes_api._dotenv_readings = lambda raw: (parsed.append(1), real(raw))[1]
    try:
        assert hermes_api.home_unreadable(home) == [(home / ".env", hermes_api.ENV_NAMES)]
    finally:
        hermes_api._dotenv_readings = real
    assert parsed == []                                       # named before the look parsed it


@pytest.mark.parametrize("encoding", ["utf-8", "utf-16"])
@pytest.mark.parametrize("end", ["\n", "\r\n", "\r"], ids=["LF", "CRLF", "CR"])
def test_a_dotenv_is_counted_by_the_lines_hermes_parser_reads(world, end, encoding):
    """The second review of 4.2.6 (NB2, executed on main, 1.0.6 and 0.23.2): Hermes' parser (python-dotenv's on every
    release) ends a line at CR, at LF and at CR LF, and no other character (a form feed, a vertical tab, NEL, U+2028
    end none); 500 000 bare names in 1.0 MB of CR lines passed the look, which counted LF bytes, took the check 158.6 s
    and a member's turn 148.9 s, and the look itself 5 to 12 s. Lines count as the parser reads them, in UTF-16 too: a
    file of more than HOME_ENV_LINES is named before it is parsed, in each form; one of as many lines passes. Red
    before: the CR forms passed."""
    home = world.home("members")
    path = home / ".env"
    path.write_bytes((("A" + end) * hermes_api.HOME_ENV_LINES).encode(encoding))
    assert hermes_api.home_unreadable(home) == []
    path.write_bytes((("A" + end) * (hermes_api.HOME_ENV_LINES + 1)).encode(encoding))
    parsed = []
    real = hermes_api._dotenv_readings
    hermes_api._dotenv_readings = lambda raw: (parsed.append(1), real(raw))[1]
    try:
        found = hermes_api.home_unreadable(home)
    finally:
        hermes_api._dotenv_readings = real
    assert [named for named, _what in found] == [path], found   # first the finding, then its name
    assert found[0][1] == hermes_api.ENV_NAMES
    assert parsed == []                                       # named before the look parsed it
    # a last line without an end is a line too (the review bot on PR #759): as many lines with it pass, one more not
    path.write_bytes((("A" + end) * (hermes_api.HOME_ENV_LINES - 1) + "# a last line").encode(encoding))
    assert hermes_api.home_unreadable(home) == []
    path.write_bytes((("A" + end) * hermes_api.HOME_ENV_LINES + "# a last line").encode(encoding))
    assert hermes_api.home_unreadable(home) == [(path, hermes_api.ENV_NAMES)]


@pytest.mark.parametrize("end", ["\r", "\n", "\r\n"], ids=["CR", "LF", "CRLF"])
def test_the_looks_own_reading_of_a_dotenv_of_a_mebibyte_of_lines_is_bounded(world, end):
    """The second review's file: ``A`` and a line end, up to a mebibyte (500 000 lines in CR form): the look names it
    without parsing it, in well under a second (the look took 5 to 12 s over it before, Hermes' check 158.6 s). Red
    before: the CR form passed after the look's parse."""
    home = world.home("members")
    (home / ".env").write_bytes(("A" + end).encode() * ((1 << 20) // len(("A" + end).encode())))
    started = time.monotonic()
    found = hermes_api._dotenv_grows(home)
    took = time.monotonic() - started
    assert found == [(home / ".env", hermes_api.ENV_NAMES)], found
    assert took < 0.5, took


@pytest.mark.parametrize("field", ["{minutes:>1000000000}", "{minutes:.65}", "{detail:>{minutes}}",
                                   "{minutes:>\u0661\u0660\u0660}", "{minutes:>99999999999999999999}",
                                   "{detail}" * 13, "x" * 4_097 + "{minutes}"],
                         ids=["width 10^9", "precision 65", "width from a field", "Arabic-Indic width",
                              "width of 20 digits", "13 fields", "4 097 characters"])
def test_a_locale_text_whose_format_field_asks_for_a_large_width_is_named(world, field):
    """The class review of 4.2.6 (executed on main): Hermes fills in its language overlay with ``str.format`` and
    catches no ``MemoryError``; ``{minutes:>1000000000}`` in ``locales/en.yaml`` made a long turn's progress notice
    1 GB. A width or precision above 64 (any Unicode digits), or one from another field, is named; Hermes' own widths
    (``{verb:9}``) and fields without one pass. Red on 4.2.6 before the class review: no finding."""
    home = world.home("members")
    path = home / "locales" / "en.yaml"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("gateway:\n  progress:\n    working_heartbeat: \"" + field + " min {detail}\"\n", encoding="utf-8")
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [path], found          # first the finding, then its name
    assert found[0][1] == hermes_api.WIDE
    assert "format fields" in restricted._blocked_text(path, hermes_api.WIDE, "")
    path.write_text("gateway:\n  progress:\n    working_heartbeat: \"{verb:9} {minutes:>64} min {detail!r}\"\n"
                    "    broken: \"{unclosed\"\n    many: \"" + "{detail}" * 12 + "\"\n"
                    "    long: \"" + "x" * 4_000 + "{minutes}\"\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


def test_a_wide_format_field_outside_the_language_overlay_is_no_finding(world):
    """Hermes formats no other YAML of the home (the class review's sweep): a status phrase may hold such a text."""
    home = world.home("members")
    (home / "status_phrases.yaml").write_text("status: [\"{x:>1000000000}\"]\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


_PROC_FILE = "/proc/version"     # regular to stat, size 0: what a read of it gives is no file of the home


@pytest.mark.skipif(not os.path.isfile(_PROC_FILE), reason="no /proc here")
@pytest.mark.parametrize("where", ["logs/agent.log", "runtime/active_sessions.lock", "cache/scratch/.last_prune"])
def test_a_link_to_a_regular_file_of_proc_in_a_swept_folder_is_named(world, where):
    """Files the look sweeps by their kind only (the gateway writes or locks them by name): a link there to a file of
    /proc, which looks regular, is named by the sweep alone (mutant M02 of the class review of 4.2.6, which dropped
    that branch of the sweep, passed every test: they linked only /dev/zero, which a device test names)."""
    home = world.home("members")
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    path.symlink_to(_PROC_FILE)
    assert (path, hermes_api.VIRTUAL) in hermes_api.home_unreadable(home)


@pytest.mark.skipif(not os.path.isfile(_PROC_FILE), reason="no /proc here")
@pytest.mark.parametrize("where", ["cron/jobs.json", "skills/one/SKILL.md"])
def test_a_link_to_a_regular_file_of_proc_where_hermes_reads_a_file_whole_is_named(world, where):
    """Files Hermes reads whole outside every swept folder: a link to a file of /proc is named by the look's bound on
    whole reads alone (mutant M26 of the class review, which dropped that branch, passed every test)."""
    home = world.home("members")
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.exists():
        path.unlink()
    path.symlink_to(_PROC_FILE)
    assert (path, hermes_api.VIRTUAL) in hermes_api.home_unreadable(home)


def test_a_dotenv_in_utf_16_is_read_as_utf_16_where_hermes_decoder_is_not_there(world):
    """Without Hermes' decoder (0.23.2, and the plugin's unit tests) a UTF-16 ``.env`` is read as UTF-16 too: read as
    UTF-8, its byte order mark garbles the first name, and a chain through it counted as a name the file does not set
    (mutant M18 of the class review, which dropped the UTF-16 reading, passed every test). A first value of 150 000
    characters named twice by the next line grows past 256 KiB."""
    home = world.home("members")
    (home / ".env").write_bytes(("A=" + "x" * 150_000 + "\nB=${A}${A}\n").encode("utf-16"))
    assert hermes_api.home_unreadable(home) == [(home / ".env", hermes_api.GROWS)]


def _holding(path: Path, how: str):
    """A process of its own that holds ``path``'s ``flock`` (``LOCK_EX`` or ``LOCK_SH``) until it is killed."""
    import subprocess
    import sys

    holder = subprocess.Popen([sys.executable, "-c", "import fcntl, sys, time; f = open(sys.argv[1], 'a+b'); "
                               f"fcntl.flock(f, fcntl.{how}); print('held', flush=True); time.sleep(600)", str(path)],
                              stdout=subprocess.PIPE, text=True)
    assert holder.stdout.readline().strip() == "held"
    return holder


@pytest.mark.skipif(not hasattr(os, "O_NONBLOCK"), reason="no flock here")
@pytest.mark.parametrize("how", ["LOCK_EX", "LOCK_SH"])
def test_the_lock_of_the_session_registry_held_by_another_process_is_named(world, monkeypatch, how):
    """The class review of 4.2.6 (executed on main, 1.0.6 and 0.23.2): the gateway takes ``flock(LOCK_EX)`` of
    ``runtime/active_sessions.lock`` without a time limit on its event loop at every message that starts a turn; a lock
    another process holds there, exclusive or shared (either keeps an exclusive one out), stopped the loop while the
    check passed. The look asks the lock without waiting. Let go, the profile passes. Red on 4.2.6 before the class
    review: no finding."""
    monkeypatch.setattr(hermes_api, "HELD_AFTER_OTHER", 2.0, raising=False)  # how long it must last: test_registry_lock
    home = world.home("members")
    path = home / "runtime" / "active_sessions.lock"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(b"")
    holder = _holding(path, how)
    try:
        found = hermes_api.home_unreadable(home)
        assert [named for named, _what in found] == [path], found      # first the finding, then its name
        assert found[0][1] == hermes_api.HELD
        assert "end the process that holds it" in restricted._blocked_text(path, hermes_api.HELD, "")
    finally:
        holder.kill()
        holder.wait()
    assert hermes_api.home_unreadable(home) == []


def test_a_write_lease_on_a_file_hermes_reads_is_named(world):
    """A write lease another process holds on a file Hermes reads in a member's turn holds Hermes' open 45 s at a time
    (the class review, executed on main at ``SOUL.md``): the look opens it without waiting and names it."""
    import fcntl
    import subprocess
    import sys

    if not hasattr(fcntl, "F_SETLEASE"):
        pytest.skip("no leases here")
    home = world.home("members")
    path = home / "SOUL.md"
    path.write_text("x\n", encoding="utf-8")
    holder = subprocess.Popen([sys.executable, "-c", "import fcntl, os, signal, sys, time; "
                               "signal.signal(signal.SIGIO, signal.SIG_IGN); fd = os.open(sys.argv[1], os.O_WRONLY); "
                               "fcntl.fcntl(fd, fcntl.F_SETLEASE, fcntl.F_WRLCK); print('held', flush=True); "
                               "time.sleep(600)", str(path)], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    try:
        if holder.stdout.readline().strip() != "held":
            pytest.skip("the kernel grants no lease here")
        found = hermes_api.home_unreadable(home)
        assert path in [named for named, _what in found], found        # first the finding, then its name
        assert (path, hermes_api.HELD) in found
    finally:
        holder.kill()
        holder.wait()


def test_the_shape_of_aliases_of_an_earlier_document_is_linear_without_a_limit(tmp_path):
    """The plugin's own readers ask ``_yaml_shape`` without a bound on values (before they hand a file to Hermes'
    loader): an anchor counts in its own document only, so aliases of an earlier document's anchor cost nothing more
    than their text (the class review's file took the look 515 s at 127 KB)."""
    text, plain = _aliases_of_an_earlier_document(16 << 10), _plain_list(16 << 10)

    def seconds(body):
        best = None
        for _ in range(3):
            started = time.perf_counter()
            hermes_api._yaml_shape(body)
            took = time.perf_counter() - started
            best = took if best is None else min(best, took)
        return best
    took, control = seconds(text), seconds(plain)
    assert took <= 4 * control + 0.05, (round(took, 3), round(control, 3))


def test_the_looks_work_on_key_hashes_is_bounded_by_the_values_it_may_count(world, monkeypatch):
    """Each document may repeat its own anchor's number keys up to its bound of values (100 000), and a good copy of
    config.yaml may hold many documents: the look stops counting after the document where the YAML passes the values it
    lets Hermes load, so the key hashes it adds stay within that and one document more, whatever the file's size."""
    calls = []
    real = hermes_api._collides
    monkeypatch.setattr(hermes_api, "_collides", lambda *args: (calls.append(1), real(*args))[1])
    home = world.home("members")
    # 800 number keys repeated 60 times a document: 97 700 values, each key's hash 61 times (within 64)
    doc = "a: &a {" + ", ".join(f"{i}: 0" for i in range(800)) + "}\nb: [" + ", ".join(["*a"] * 60) + "]\n---\n"
    path = home / "backups" / "config" / "config.yaml.good.20261219-090000"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(doc * (400_000 // len(doc)), encoding="utf-8")
    assert [named for named, _what in hermes_api.home_unreadable(home)] == [path]
    assert len(calls) <= 2 * (hermes_api.HOME_VALUES + hermes_api.HOME_LOOK_VALUES), len(calls)
    # the plugin's own readers ask without a bound: they stop after the document that passes one document's bound
    calls.clear()
    assert hermes_api._yaml_shape(path.read_text(encoding="utf-8")) is None
    assert len(calls) <= 2 * 2 * hermes_api.HOME_VALUES, len(calls)


def test_a_busy_profile_with_many_entries_in_the_swept_folders_passes_and_a_bound_holds(world, monkeypatch):
    """The folders the look lists only to sweep them by kind (``sessions/``, ``logs/``, ``runtime/``, ...) hold what a
    busy profile piles up: 12 000 old session transcripts in ``sessions/`` (Hermes' layout where its session database
    cannot be opened) pass, beside the home's own budget of 10 000 entries; past the sweep's own bound the folder is
    named, with its remedy. Red before the swept folders had their own budget: too many entries."""
    home = world.home("members")
    (home / "sessions").mkdir(exist_ok=True)
    for number in range(12_000):
        (home / "sessions" / f"2026121{number % 10}_{number:06d}.jsonl").touch()
    assert hermes_api.home_unreadable(home) == []
    monkeypatch.setattr(hermes_api, "SWEPT_ENTRIES", 11_000, raising=False)
    found = hermes_api.home_unreadable(home)
    assert [named for named, _what in found] == [home / "sessions"], found   # first the finding, then its name
    assert found[0][1] == hermes_api.SWEPT_MANY
    assert "remove old entries" in restricted._blocked_text(home / "sessions", hermes_api.SWEPT_MANY, "")


def _best(fn, times: int = 5) -> float:
    best = None
    for _ in range(times):
        started = time.perf_counter()
        fn()
        took = time.perf_counter() - started
        best = took if best is None else min(best, took)
    return best


def _request_dumps(folder: Path, count: int) -> None:
    folder.mkdir(parents=True, exist_ok=True)
    for number in range(count):
        (folder / f"request_dump_20261219_{number:06d}_120000_000000.json").touch()


def test_the_signature_of_a_members_message_does_not_grow_with_the_profiles_sessions(world):
    """The second review of 4.2.6 (NB4, executed): the runtime hook's signature, taken at every member's message,
    listed the first 10 000 entries of ``sessions/`` with a stat each: 0.3 ms a message on 4.2.5, 32 to 35 ms with
    10 000 request dumps or more there (Hermes writes one at every failed model call and never removes it without
    ``sessions.auto_prune``, which is off by default); under CPU load in the gateway's process each listed entry waits
    for the interpreter lock besides (10 000 entries listed took 6.3 s beside one thread of CPU work, measured). The
    signature lists no folder whose entries grow with the use of the profile: with 20 000 request dumps it costs at
    most 1.5 times what it costs without (and 2 ms). Red before: it listed them."""
    from dsp.policy import hooks

    home = world.home("members")
    (home / "sessions").mkdir()
    without = _best(lambda: hooks.check_inputs("members", world.root))
    _request_dumps(home / "sessions", 20_000)
    with_dumps = _best(lambda: hooks.check_inputs("members", world.root))
    assert with_dumps <= 1.5 * without + 0.002, (round(without * 1000, 2), round(with_dumps * 1000, 2))


def test_a_spoiled_file_among_the_sessions_is_seen_by_the_signature_where_named_and_by_the_check(world):
    """``sessions/`` is no longer listed at every message: its named file (the legacy index ``sessions/sessions.json``,
    which the dispatch reads) made a FIFO changes the signature at once, and a FIFO among the request dumps (where
    Hermes appends a session's transcript when its session database was replaced, ``<id>.jsonl``) is named by the
    check, which the hook asks again within ``CHECK_TTL``."""
    from dsp.policy import hooks

    home = world.home("members")
    _request_dumps(home / "sessions", 50)
    before = hooks.check_inputs("members", world.root)
    os.mkfifo(home / "sessions" / "sessions.json")
    assert hooks.check_inputs("members", world.root) != before
    os.unlink(home / "sessions" / "sessions.json")
    os.mkfifo(home / "sessions" / "20261219_120000_abcdef.jsonl")
    assert (home / "sessions" / "20261219_120000_abcdef.jsonl", "a FIFO") in hermes_api.home_unreadable(home)


def test_the_looks_sweep_of_the_request_dumps_costs_about_their_listing(world):
    """NB4: the look looked at every entry of its swept folders (a stat, and a resolved path for each regular file):
    42 µs an entry measured, 4.2 s a check with 99 900 request dumps. A regular file or a folder now costs it what the
    listing tells; only a link, a FIFO, a device or a socket is looked at. With 20 000 request dumps the look costs at
    most four times a bare listing of them more than without (and 20 ms). Red before: a stat and a resolved path
    each."""
    home = world.home("members")
    (home / "sessions").mkdir()
    without = _best(lambda: hermes_api.home_unreadable(home), 3)
    _request_dumps(home / "sessions", 20_000)
    listing = _best(lambda: sum(1 for _entry in os.scandir(home / "sessions")), 3)
    with_dumps = _best(lambda: hermes_api.home_unreadable(home), 3)
    assert hermes_api.home_unreadable(home) == []
    assert with_dumps - without <= 4 * listing + 0.02, (round(without, 3), round(with_dumps, 3), round(listing, 3))


@pytest.mark.skipif(not os.path.isdir("/proc/sys/kernel"), reason="no /proc here")
def test_a_swept_folder_that_leads_into_proc_is_named(world):
    """A swept folder that is a link into ``/proc`` holds files that look regular and read without end: the sweep,
    which takes a regular file from the listing without a call of its own, resolves the folder's own path once and
    names it. Red before: each file named (one call each)."""
    home = world.home("members")
    (home / "logs").symlink_to("/proc/sys/kernel")
    found = hermes_api.home_unreadable(home)
    assert any(path in (home / "logs", ) or path.parent == home / "logs" for path, what in found
               if what == hermes_api.VIRTUAL), found[:3]


def test_a_long_used_profile_of_more_than_a_hundred_thousand_request_dumps_passes(world):
    """NB4: past 100 000 entries in the swept folders the look named ``sessions/`` and failed the profile, while
    Hermes keeps every request dump of a profile without ``sessions.auto_prune``: a healthy profile in long use. Each
    dump holds a whole request (in the contract world's member profile a system prompt of about 1 150 tokens and tools
    of about 550, some 7 KB at the least), so the bound of the swept folders is a million entries, gigabytes of
    dumps. 100 001 pass. Red before: too many entries to sweep."""
    home = world.home("members")
    _request_dumps(home / "sessions", 100_001)
    assert hermes_api.home_unreadable(home) == []
    assert hermes_api.SWEPT_ENTRIES >= 1_000_000


def test_a_lease_on_a_file_hermes_does_not_open_is_no_finding(world):
    """A skill's other files (its references, scripts, assets) Hermes does not open: a lease there holds nothing, and
    the look does not ask it (the class review's second look: on a network file system every open counts)."""
    import fcntl
    import subprocess
    import sys

    if not hasattr(fcntl, "F_SETLEASE"):
        pytest.skip("no leases here")
    home = world.home("members")
    path = home / "skills" / "one" / "assets" / "picture.txt"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("x\n", encoding="utf-8")
    holder = subprocess.Popen([sys.executable, "-c", "import fcntl, os, signal, sys, time; "
                               "signal.signal(signal.SIGIO, signal.SIG_IGN); fd = os.open(sys.argv[1], os.O_WRONLY); "
                               "fcntl.fcntl(fd, fcntl.F_SETLEASE, fcntl.F_WRLCK); print('held', flush=True); "
                               "time.sleep(600)", str(path)], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    try:
        if holder.stdout.readline().strip() != "held":
            pytest.skip("the kernel grants no lease here")
        assert hermes_api.home_unreadable(home) == []
    finally:
        holder.kill()
        holder.wait()


def test_the_runtime_check_asks_the_registry_lock_at_every_message(world, monkeypatch):
    """The check is reused for 10 s while the home's signature stands, and a lock holds no signature: the class
    review's second look found that a lock taken right after a passing check held the next member's message. The
    runtime hook asks the lock at every message, even with a check to reuse."""
    from dsp.policy import hooks

    home = world.home("members")
    path = home / "runtime" / "active_sessions.lock"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(b"")
    monkeypatch.setattr(hooks.manage, "serves_members", lambda name, root=None: True)
    monkeypatch.setattr(hermes_api, "HELD_AFTER_OTHER", 2.0, raising=False)  # how long it must last: test_registry_lock
    hooks._CHECKS.clear()
    assert hooks.member_profile_ok("members", world.root)
    holder = _holding(path, "LOCK_EX")
    try:
        assert not hooks.member_profile_ok("members", world.root)          # within the 10 s of reuse
    finally:
        holder.kill()
        holder.wait()
    assert hooks.member_profile_ok("members", world.root)



def test_an_alias_of_an_earlier_documents_anchor_counts_as_a_composer_reads_it(world):
    """A YAML composer forgets the anchors at the end of each document (an alias to an earlier one fails Hermes' load),
    and the look counts so: four aliases in a second document of an anchor of 5 000 values in the first add nothing,
    and the file passes (counted with the anchor, 25 000 values, it would pass the 20 000 a turn may load)."""
    home = world.home("members")
    (home / "status_phrases.yaml").write_text(
        "a: &a [" + ", ".join(["p"] * 4_999) + "]\n---\nb: [*a, *a, *a, *a]\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []
