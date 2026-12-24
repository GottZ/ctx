"""The files a conversation points at travel, whatever this Hermes calls them and wherever it keeps them; its goal too.

A push of a session whose side files the core itself wrote (its own writers, no paths of ours): after the handover the
server holds each of them, byte for byte, where the conversation looks for it once the Hermes home is exchanged. And
what is a credential of the Hermes home does not travel under another name.
"""

from __future__ import annotations

import json
import os
from pathlib import Path

from ctx_handover.engine.model import Mode, SessionRef
from ctx_handover.tests.integration._int3_helpers import run_job, session_in
from ctx_handover.tests.unit.B import support


def _write_side_files(laptop, monkeypatch) -> tuple[dict[str, Path], list[tuple[str, str, str]]]:
    """``({case: file}, [(call id, tool, result), …])`` of a home whose tools ran over every limit."""
    files: dict[str, Path] = {}
    results: list[tuple[str, str, str]] = []

    def made(case: str, content: bytes, call_id: str, tool: str, call) -> None:
        before = set(laptop.hermes_home.rglob("*"))
        result = call()
        if result is None:
            return
        new = [p for p in laptop.hermes_home.rglob("*") if p not in before and p.is_file()]
        (files[case],) = [p for p in new if content in p.read_bytes()]
        results.append((call_id, tool, result))

    with laptop.active():
        made("tool result", b"A" * 5000, "c1", "read_file", lambda: support.persist_tool_result("A" * 5000, "c1"))
        made("hook output", b"H" * 5000, "c2", "read_file", lambda: support.hook_spill("H" * 5000, "S"))
        made("script", b"E" * 200_000, "c3", "execute_code", lambda: support.exec_spill("E" * 200_000))
        made("subagent", b"S " * 4000, "c4", "delegate_task", lambda: support.subagent_spill("S " * 4000))
        report = "background"
        made(report, b"B " * 4000, "c7", "", lambda: support.background_subagent_spill("B " * 4000))
        made("shortened", b"P" * 5000, "c5", "read_file", lambda: support.prune_original("P" * 5000, "S", "c5"))
        made("terminal", b"tail_marker", "c6", "terminal", lambda: support.spill_terminal_output(monkeypatch, "t-int"))
    return files, results


def test_int_every_file_the_conversation_points_at_arrives(online, monkeypatch):
    """★ At Hermes v1.1.0 the plugin before 0.1.8 left five of these seven behind (hook output, script output, both
    subagent outputs, the original of a shortened result) and said nothing."""
    server, laptop, _listener, peer = online
    files, results = _write_side_files(laptop, monkeypatch)
    work = laptop.home / "work"
    work.mkdir()
    (work / "notes.txt").write_text("notes\n", encoding="utf-8")
    token = laptop.hermes_home / "proxy_token"
    token.write_text("the token of hermes proxy\n", encoding="utf-8")
    os.link(token, work / "settings.txt")

    def extra(b, sid: str) -> None:
        for call_id, tool, result in results:
            if not tool:
                b.user(sid, result)
                continue
            b.assistant(sid, "", tool_calls=[b.tool_call(tool, {}, call_id=call_id)])
            b.tool(sid, call_id, result, name=tool)

    sid = session_in(laptop, work, "Side files", extra=extra)
    job = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid))
    assert job.row.get("state") == "done", job.why()
    old_style = laptop.hermes_home / "hook_outputs"
    for case, path in files.items():
        there = server.hermes_home / path.relative_to(laptop.hermes_home)
        if path.is_relative_to(old_style):  # before v1.1.0: a folder per session, named after the new one there
            (there,) = (server.hermes_home / "hook_outputs").rglob(path.name)
        assert there.is_file(), (case, there)
        assert there.read_bytes() == path.read_bytes(), case
    arrived = server.home / "hermes-handover" / "work"
    assert (arrived / "notes.txt").read_text(encoding="utf-8") == "notes\n"
    assert not (arrived / "settings.txt").exists()
    assert not any(b"the token of hermes proxy" in p.read_bytes() for p in server.home.rglob("*") if p.is_file())


def test_int_a_goal_arrives_with_the_turns_the_other_machine_allows(online):
    """★ The cap on a goal's turns is the receiving machine's own ``goals.max_turns`` (Hermes' default: 20, since v1.0.4
    250), read from its configuration at the commit. Mutant: ``LocalTarget`` leaves ``goal_max_turns`` out."""
    server, laptop, _listener, peer = online
    server.write_settings({"refine": "off"}, goals={"max_turns": 45})
    goal = {"goal": "ship it", "status": "active", "turns_used": 7, "max_turns": 60}

    def extra(b, sid: str) -> None:
        b.db.set_meta(f"goal:{sid}", json.dumps(goal))

    work = laptop.home / "work"
    work.mkdir()
    sid = session_in(laptop, work, "With a goal", extra=extra)
    job = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid))
    assert job.row.get("state") == "done", job.why()
    (tip,) = [r["session_id"] for r in server.ledger().arrival_rows()]
    there = json.loads(server.db().get_meta(f"goal:{tip}"))
    assert (there["max_turns"], there["turns_used"], there["status"]) == (45, 7, "paused")


def test_int_a_file_that_never_left_is_not_reported_missing(online):
    """★ Server → laptop → server: the long result lies on the server, under the very path the conversation names. The
    laptop does not send it back (its name is not unique, so it says so), and the note on the server does not call it
    missing. What really stayed on the laptop is still named."""
    server, laptop, _listener, peer = online
    with server.active():
        stored = support.persist_tool_result("A" * 5000, "call_0")
    (there,) = (server.hermes_home / "cache" / "spillover").iterdir()
    lost = laptop.hermes_home / "cache" / "moved" / "lost.txt"
    lost.parent.mkdir(parents=True)
    lost.write_text("only here", encoding="utf-8")

    def extra(b, sid: str) -> None:
        for call_id, result in (("call_0", stored), ("call_1", f"Full output saved to: {lost}")):
            b.assistant(sid, "", tool_calls=[b.tool_call("read_file", {}, call_id=call_id)])
            b.tool(sid, call_id, result, name="read_file")

    work = laptop.home / "work"
    work.mkdir()
    job = run_job(laptop, Mode.PUSH, peer, SessionRef(id=session_in(laptop, work, "Back again", extra=extra)))
    assert job.row.get("state") == "done", job.why()
    named = {n.path for n in job.final.plan.not_transferred}
    assert {str(there), str(lost)} <= named
    (report,) = (server.data_dir() / "reports").glob(f"{job.job_id}*.md")
    text = report.read_text(encoding="utf-8")
    assert str(lost) in text and str(there) not in text
