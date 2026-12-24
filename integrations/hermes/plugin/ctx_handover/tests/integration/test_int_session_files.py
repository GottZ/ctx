"""The files a conversation points at travel, whatever this Hermes calls them and wherever it keeps them; its goal too.

A push of a session whose side files the core itself wrote (its own writers, no paths of ours): after the handover the
server holds each of them, byte for byte, where the conversation looks for it once the Hermes home is exchanged. And
what is a credential of the Hermes home does not travel under another name.
"""

from __future__ import annotations

import json
import os
from pathlib import Path

import pytest

from ctx_handover.engine.model import Mode, Options, PlanHints, SessionRef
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


SESSION_FOLDERS = {
    "cache/spillover": ("result-{n}.txt", "Full output saved to: {path}"),
    "cache/terminal-output": ("out-{n}.log", '{{"output": "x", "full_output_path": "{path}"}}'),
    "cache/pruned": ("s_{n}_read_ab.txt", "[read_file] read /x — full result: {path}"),
    "cache/exec": ("stdout-{n}.txt", '{{"output": "x", "stdout_spill_path": "{path}"}}'),
    "cache/delegation": ("subagent-summary-{n}.txt", "Full subagent output saved to: {path}"),
}
"""Each folder of session files with a name Hermes gives a file there and the sentence that names it."""


@pytest.mark.parametrize("mode", [Mode.PUSH, Mode.PULL])
def test_int_a_credential_does_not_leave_by_a_second_name_in_a_session_folder(online, mode):
    """★ Four credentials, each hard-linked into all five folders whose files travel with a session, and named by the
    conversation as Hermes names its own files there. Before: all twenty arrived, and nothing was said."""
    server, laptop, _listener, peer = online
    here, there = (laptop, server) if mode is Mode.PUSH else (server, laptop)
    secret = b"SECOND-NAME-"
    places = {
        "proxy_token": here.hermes_home / "proxy_token",
        "auth.json": here.hermes_home / "auth.json",
        ".env": here.hermes_home / ".env",
        "id_ed25519": here.home / ".ssh" / "id_ed25519",
    }
    links: list[Path] = []
    plain: list[Path] = []
    results: list[str] = []
    for n, (name, place) in enumerate(places.items()):
        place.parent.mkdir(parents=True, exist_ok=True)
        before = place.read_bytes() if place.exists() else b""
        value = {"x": "SECOND-NAME-" + name} if name == "auth.json" and not before else None
        place.write_bytes(json.dumps(value).encode() if value else before + b"\n#" + secret + name.encode() + b"\n")
        for folder, (pattern, marker) in SESSION_FOLDERS.items():
            link = here.hermes_home / folder / pattern.format(n=n)
            link.parent.mkdir(parents=True, exist_ok=True)
            os.link(place, link)
            links.append(link)
            results.append(marker.format(path=link))
    for folder, (pattern, marker) in SESSION_FOLDERS.items():
        path = here.hermes_home / folder / pattern.format(n="plain")
        path.write_text(f"ordinary output of {folder}\n", encoding="utf-8")
        os.link(path, path.with_name("other-" + path.name))
        plain.append(path)
        results.append(marker.format(path=path))

    def extra(b, sid: str) -> None:
        for i, result in enumerate(results):
            b.assistant(sid, "", tool_calls=[b.tool_call("terminal", {}, call_id=f"h{i}")])
            b.tool(sid, f"h{i}", result, name="terminal")

    work = here.home / "work"
    work.mkdir()
    (work / "notes.txt").write_text("notes\n", encoding="utf-8")
    ref = SessionRef(id=session_in(here, work, "Second names", extra=extra))
    job = run_job(laptop, mode, peer, ref)
    assert job.row.get("state") == "done", job.why()
    arrived = [p for root in {there.home, there.hermes_home} for p in root.rglob("*") if p.is_file()]
    assert [p for p in arrived if secret in p.read_bytes()] == []
    named = {n.path: n.why for n in job.final.plan.not_transferred}
    assert {str(p) for p in links} <= set(named)
    assert {named[str(p)] for p in links} == {"hermes", "secret"}
    for path in plain:  # two names in the same folder: an ordinary file, it travels
        copy = there.hermes_home / path.relative_to(here.hermes_home)
        assert copy.read_bytes() == path.read_bytes()


def test_int_a_file_that_becomes_a_credential_after_the_plan_stays_and_is_named(online, monkeypatch):
    """★ The plan accepted three files; before they are packed, one session file and one extra are replaced by links to
    the token of ``hermes proxy``, and one session file is deleted. None of it travels, the report names all three."""
    from ctx_handover.engine import materialize

    server, laptop, _listener, peer = online
    folder = laptop.hermes_home / "cache" / "exec"
    folder.mkdir(parents=True)
    swapped, gone, extra_file = folder / "stdout-1.txt", folder / "stdout-2.txt", laptop.home / "extra.txt"
    for path in (swapped, gone, extra_file):
        path.write_text("ordinary\n", encoding="utf-8")
    token = laptop.hermes_home / "proxy_token"
    token.write_text("the token of hermes proxy\n", encoding="utf-8")
    pack = materialize.pack_plan_item

    def late(item, **kwargs):
        if token.stat().st_nlink == 1:
            for path in (swapped, extra_file):
                path.unlink()
                os.link(token, path)
            gone.unlink()
        return pack(item, **kwargs)

    monkeypatch.setattr(materialize, "pack_plan_item", late)

    def extra(b, sid: str) -> None:
        for i, path in enumerate((swapped, gone)):
            b.assistant(sid, "", tool_calls=[b.tool_call("execute_code", {}, call_id=f"x{i}")])
            b.tool(sid, f"x{i}", json.dumps({"output": "x", "stdout_spill_path": str(path)}), name="execute_code")

    work = laptop.home / "work"
    work.mkdir()
    (work / "notes.txt").write_text("notes\n", encoding="utf-8")
    sid = session_in(laptop, work, "Swapped", extra=extra)
    options = Options(refine="off", yes=True, hints=PlanHints(include=(str(extra_file),)))
    job = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid), options=options)
    assert job.row.get("state") == "done", job.why()
    assert {str(swapped), str(gone), str(extra_file)} <= {i.source_path for i in job.final.plan.items}
    arrived = [p for root in {server.home, server.hermes_home} for p in root.rglob("*") if p.is_file()]
    assert not any(b"the token of hermes proxy" in p.read_bytes() for p in arrived)
    left = {e["path"]: e["why"] for e in job.row["result"]["left_behind"]}
    assert left == {str(swapped): "hermes", str(extra_file): "hermes", str(gone): "missing"}
    (report,) = (server.data_dir() / "reports").glob(f"{job.job_id}*.md")
    text = report.read_text(encoding="utf-8")
    assert all(str(path) in text for path in left)


def test_int_a_file_the_copy_lacks_for_what_it_is_is_named(online):
    """★ Over the size limit, or no regular file: it stayed behind without a word. What the project ignores is no
    loss."""
    server, laptop, _listener, peer = online
    laptop.write_settings({"refine": "off", "max_file_mb": 1})
    work = laptop.home / "work"
    (work / "sub").mkdir(parents=True)
    (work / "notes.txt").write_text("notes\n", encoding="utf-8")
    (work / "sub" / "big.bin").write_bytes(b"x" * (3 << 19))
    os.mkfifo(work / "pipe")
    (work / ".gitignore").write_text("*.log\n", encoding="utf-8")
    (work / "run.log").write_text("ignored\n", encoding="utf-8")
    job = run_job(laptop, Mode.PUSH, peer, SessionRef(id=session_in(laptop, work, "Too large")))
    assert job.row.get("state") == "done", job.why()
    left = {e["path"]: e["why"] for e in job.row["result"]["left_behind"]}
    assert left == {"work/sub/big.bin": "too large", "work/pipe": "special file"}
    (report,) = (server.data_dir() / "reports").glob(f"{job.job_id}*.md")
    text = report.read_text(encoding="utf-8")
    assert "work/sub/big.bin" in text and "run.log" not in text
