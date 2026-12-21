"""4.2.6, after the second review (NB3): every command an operator may let members run opens only files of the member
profile's home the look bounds, and each of them spoiled is named.

Hermes lets a member who is no admin run ``/help`` and ``/whoami``; an operator may let them run more
(``discord.group_user_allowed_commands``, ``discord.user_allowed_commands``: ``gateway/slash_access.py``), and the
plugin leaves those lists to the operator. The second review (executed on main) let 37 commands run and found
``/suggestions`` reading ``cron/suggestions.json`` and ``/memory`` reading ``memories/MEMORY.md`` and ``USER.md`` on
the gateway's event loop, outside the look: a FIFO there passed the check and stopped the loop. Recorded since for
every command (main, 1.0.6, 0.23.2): ``/memory`` and ``/skills`` read every record of ``pending/memory/`` and
``pending/skills/`` there too, ``/status`` (in a thread) and, on 0.23.2, ``/egress`` (on the loop) the egress proxy's
pid and mappings under ``proxy/``.

Here every command Hermes' gateway knows (its registry, as the release at hand has it) runs once, plain, with every
one of them allowed, the folded permission forms beside them, and records of both approval queues seeded; the
dispatch is recorded and candidates are put where Hermes asked, as for a member's message
(``test_dispatch_reads.py``). The rule is the same: every file read is named by the look, every folder of a file
touched is swept or the file named, every lock without a time limit is one the look asks, and each such file made a
FIFO is named. A command a later Hermes adds runs here first.
"""

from __future__ import annotations

import json
import os
import subprocess
import sys
from pathlib import Path, PurePosixPath

import pytest

from contract.test_dispatch_reads import (CANDIDATE_TEXT, PLUGIN_ROOT, PROBE, TESTS, _candidates, _model_server, _own,
                                          _world)
from contract.test_without_plugin import _forget_plugin_modules

# Commands not run, each for its reason (their files are read in Hermes' code, and the README names them under what
# the plugin does not cover where they reach the member's home).
EXCLUDED = {
    "restart": "ends the gateway's process (request_restart); it writes its markers to the process's own home",
    "update": "starts `hermes update` detached, over the network; its markers are the process's own home's",
    "debug": "uploads the profile's logs to a paste service (/debug upload), which reads logs/agent.log, "
             "logs/errors.log and .install_method whole",
    "billing": "asks the Nous portal over the network",
    "topup": "asks the Nous portal over the network (0.23.2)",
    "login": "a provider's sign-in over the network (in a server's channel it answers that it runs in a DM only)",
    "moa": "asks the configured providers over the network",
}
# Run last, as each changes what follows: /pause writes ESTOP (every later message is paused), /stop and /new end the
# session.
LAST = ("pause", "stop", "new")
# The folded permission forms (main, 1.0.6: gateway/slash_access.py:invocation_keys), each a key of its own.
FOLDED = ("/help 2", "/goal add c1", "/reload mcp", "/reload skills")
# Files the commands touch that no writer of the home can spoil before Hermes opens them: Hermes makes the folder
# itself, refusing one that is there (``mkdir(exist_ok=False)``), and writes into it at once: the live log of a
# delegated task (``agent/subagents/live_log.py``, /review) and a curator run's report (``agent/curator.py``).
FRESH_FOLDERS = ("cache/delegation/live/deleg_", "logs/curator/")
# Locks without a time limit the commands take outside a member's message, on a thread of their own, not the gateway's
# event loop: the curator's record of skill use (/curator pin, unpin). Named in the README under what is not covered.
THREAD_LOCKS = {"skills/.usage.json.lock": "/curator pin and unpin, on the curator's thread"}
KEYS = ("opened", "written", "locked", "tried", "sqlite")
ROUNDS = 6
# Names that change with the clock (Hermes' good copies of config.yaml, in a swept folder): a new one each round, so
# they do not keep the rounds going.
CLOCK_NAMED = ("backups/config/config.yaml.good.",)


def _record(pending_id: str, subsystem: str, payload: dict) -> str:
    """A record of Hermes' approval queue (``approval/write_approval.py``: ``pending/<subsystem>/<8 hex>.json``)."""
    return json.dumps({"id": pending_id, "subsystem": subsystem, "action": payload.get("action", ""),
                       "summary": "a member's wish", "origin": "foreground", "created_at": 1.0, "payload": payload})


SEEDED = {"pending/memory/abcdef01.json": _record("abcdef01", "memory", {"action": "add", "target": "memory",
                                                                          "content": "a note"}),
          "pending/skills/abcdef02.json": _record("abcdef02", "skills", {"action": "create", "name": "notes",
                                                                          "content": "x"})}


def _set(home: Path, values: dict) -> None:
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    try:
        doc = read_user_config_raw(home / "config.yaml")
        for dotted, value in values.items():
            node = doc
            *parents, last = dotted.split(".")
            for part in parents:
                node = node.setdefault(part, {})
            node[last] = value
        atomic_config_replace(home / "config.yaml", doc)
    finally:
        reset_hermes_home_override(token)


def _commands() -> tuple[list[str], list[str]]:
    """``(the commands to run, every permission key to allow)``: each command the gateway knows by the registry of the
    Hermes at hand but those of EXCLUDED, those of LAST at the end, and the folded forms where they are keys."""
    from hermes_cli import commands

    known = sorted(set(commands.GATEWAY_KNOWN_COMMANDS) - {"help", "whoami"})
    folded = sorted(getattr(commands, "FOLDED_PERMISSION_FORMS", {}) or {})
    run = [name for name in known if name not in EXCLUDED and name not in LAST]
    texts = ["hello there", "/help", "/whoami"] + [f"/{name}" for name in run]
    texts += list(FOLDED) if folded else []
    texts += [f"/{name}" for name in LAST if name in known]
    return texts, known + folded


def _run(hermes, root: Path, member: Path, out: Path, port: int, texts: list[str]) -> dict:
    env = {**os.environ, "HERMES_HOME": str(root), "DISPATCH_TEXTS": "\x1f".join(texts),
           "PYTHONPATH": os.pathsep.join((str(hermes.src), str(PLUGIN_ROOT), str(TESTS))),
           "HERMES_DISABLE_LAZY_INSTALLS": "1"}
    try:
        proc = subprocess.run([sys.executable, str(PROBE), str(member), str(out), str(port), "off"], env=env,
                              capture_output=True, text=True, timeout=1800, check=False)
    except subprocess.TimeoutExpired:
        return {"hung": True}
    assert proc.returncode == 0 and out.exists(), (proc.stdout[-2000:], proc.stderr[-4000:])
    data = json.loads(out.read_text(encoding="utf-8"))
    data["stderr"] = proc.stderr[-6000:]
    return data


@pytest.fixture(scope="module")
def commanded(hermes, tmp_path_factory):
    """``(root, member home, {"opened", "written", "locked", "tried", "sqlite": sets of paths}, texts)``: every command
    an operator may let members run, dispatched as a member's on Hermes' own path with all of them allowed, recorded
    until no new place is asked about."""
    tmp_path = tmp_path_factory.mktemp("command-reads")
    server = _model_server()
    port = server.server_address[1]
    with pytest.MonkeyPatch.context() as monkeypatch:
        root, member = _world(hermes, tmp_path, monkeypatch, port)
        texts, allowed = _commands()
        _set(root, {"discord.group_user_allowed_commands": allowed, "discord.user_allowed_commands": allowed})
        # the queues /memory and /skills read only with approval on, and /new, /undo without a question (as after a
        # click on "confirm"): settings a member profile may carry
        _set(member, {"memory.write_approval": True, "skills.write_approval": True,
                      "approvals.destructive_slash_confirm": False})
        for where, text in SEEDED.items():
            (member / where).parent.mkdir(parents=True, exist_ok=True)
            (member / where).write_text(text, encoding="utf-8")
        found: dict[str, set] = {key: set() for key in KEYS}
        placed: set[str] = set()
        rounds = []
        for number in range(ROUNDS):
            data = _run(hermes, root, member, tmp_path / f"round-{number}.json", port, texts)
            assert not data.get("hung") and data["error"] is None, data
            for key in KEYS:
                found[key] |= set(data[key])
            put = {where: text for where, text in _candidates(member, data).items()
                   if not where.startswith(FRESH_FOLDERS)}
            rounds.append({key: data[key] for key in KEYS} | {"failures": data.get("failures"),
                                                              "candidates": sorted(put)})
            if not {where for where in put if not where.startswith(CLOCK_NAMED)} - placed:
                break
            placed |= set(put)
            for where, text in put.items():
                (member / where).parent.mkdir(parents=True, exist_ok=True)
                (member / where).write_text(text or CANDIDATE_TEXT.get(PurePosixPath(where).suffix, ""),
                                            encoding="utf-8")
        else:
            pytest.fail(f"Hermes asked about new places in each of {ROUNDS} rounds: {rounds[-1]['candidates']}")
        hermes.write_report("command-reads", {key: sorted(value) for key, value in found.items()}
                            | {"texts": texts, "rounds": rounds})
        yield root, member, found, texts
        _forget_plugin_modules()
    server.shutdown()


def _relevant(where: str) -> bool:
    return not _own(where) and not where.startswith(FRESH_FOLDERS)


def test_every_command_an_operator_may_allow_runs(commanded):
    """The recording ran the commands: more than 50 of them (main and 1.0.6 know 63 an operator may allow, 0.23.2
    69), and the files the second review found among what they opened."""
    _root, _member, found, texts = commanded
    assert len(texts) > 50, texts
    assert {"cron/suggestions.json", "memories/MEMORY.md", "pending/memory/abcdef01.json"} <= found["opened"], \
        sorted(found["opened"])


def test_every_file_a_command_reads_is_one_the_look_names(commanded):
    """Every file a command opens for reading is one the look lists, so its kind, size and link are bounded. Red
    before: ``cron/suggestions.json``, ``memories/MEMORY.md``, ``memories/USER.md``, the records of
    ``pending/memory/`` and ``pending/skills/``, ``proxy/iron-proxy.pid``."""
    from dsp import hermes_api

    _root, member, found, _texts = commanded
    named = {str(path.relative_to(member)) for path in hermes_api.home_paths(member)}
    # the look names every good copy of config.yaml there is; Hermes keeps five, so one read in an earlier round may
    # be gone by now (the FIFO test below puts each back)
    missed = sorted(where for where in found["opened"] | found["sqlite"]
                    if _relevant(where) and where not in named and not where.startswith(CLOCK_NAMED))
    assert not missed, missed


def test_every_folder_a_command_touches_is_swept_or_its_files_named(commanded):
    """The rule of the look for the commands: a folder in which a command opens, writes by its name or locks a file is
    swept, or the file is named. Red before: ``cron``, ``memories``, ``pending/memory``, ``pending/skills``,
    ``proxy``."""
    from dsp import hermes_api

    _root, member, found, _texts = commanded
    swept = {"."} | set(hermes_api.STATE_FOLDERS)
    named = {str(path.relative_to(member)) for path in hermes_api.home_paths(member)}
    touched = {where for key in ("opened", "written", "locked", "sqlite") for where in found[key] if _relevant(where)}
    missed = sorted(where for where in touched if str(PurePosixPath(where).parent) not in swept and where not in named)
    assert not missed, missed


def test_every_blocking_lock_of_a_command_is_one_the_look_asks_or_on_a_thread_of_its_own(commanded):
    """A lock a command takes without a time limit is one of ``hermes_api.LOCKED_FILES``, or one of
    ``THREAD_LOCKS`` (taken on a thread of its own, outside the gateway's event loop; the README names it)."""
    from dsp import hermes_api

    _root, _member, found, _texts = commanded
    allowed = set(hermes_api.LOCKED_FILES) | set(THREAD_LOCKS)
    assert not sorted(set(found["locked"]) - allowed), sorted(found["locked"])


def test_the_look_names_each_file_a_command_touches_made_a_fifo(commanded):
    """At every file a command touched, a FIFO is named by the look, so the check fails before the command opens it
    (the second review: a FIFO at ``cron/suggestions.json`` or ``memories/MEMORY.md`` passed and stopped the event
    loop)."""
    from dsp import hermes_api

    _root, member, found, _texts = commanded
    missed = []
    for where in sorted(w for key in ("opened", "written", "locked", "sqlite") for w in found[key] if _relevant(w)):
        path = member / where
        if path.is_dir():
            continue
        saved = None
        if path.is_symlink() or path.exists():
            saved = path.with_name(path.name + ".saved-by-test")
            os.replace(path, saved)
        path.parent.mkdir(parents=True, exist_ok=True)
        try:
            os.mkfifo(path)
            if (path, "a FIFO") not in hermes_api.home_unreadable(member):
                missed.append(where)
        finally:
            os.unlink(path)
            if saved is not None:
                os.replace(saved, path)
    assert not missed, missed
