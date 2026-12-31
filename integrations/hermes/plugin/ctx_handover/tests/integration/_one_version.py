"""One machine of a handover between two versions of the plugin (``test_int_versions.py``), in a process of its own:
``ctx_handover`` is the version that ``PYTHONPATH`` names, its test harness included, so a home is only ever touched by
the version it belongs to. ``python _one_version.py <job as JSON>`` answers with one line of JSON."""

from __future__ import annotations

import json
import sys
from pathlib import Path

from ctx_handover.engine import hostcompat, jobs, pairing, wire
from ctx_handover.engine.conductor import PollPolicy
from ctx_handover.engine.errors import HandoverError
from ctx_handover.engine.model import GateAuth, GateMode, Mode, Options, PlanHints, Right, SessionRef
from ctx_handover.tests.fakes.repo_builder import RepoBuilder
from ctx_handover.tests.integration._int3_helpers import run_job, session_in
from ctx_handover.tests.integration.harness import FAST_POLL, GATE_ENV, Home, Listener


def lay(home: Home, kinds: list[str]) -> dict[str, str]:
    """A project with a session per kind; the conversation read a file beside the project, and for ".ssh" a key, which
    the plan leaves out. "sub": the session works in a folder of the project."""
    sessions = {}
    for n, kind in enumerate(kinds):
        root, read, key = home.home / f"p{n}", home.home / f"p{n}.txt", home.home / ".ssh" / f"k{n}"
        cwd = root / "sub" if "sub" in kind else root
        for folder in (cwd, key.parent):
            folder.mkdir(parents=True, exist_ok=True)
        if kind.startswith("git"):
            (cwd / "committed").write_text(f"MARK {kind}: committed", encoding="utf-8")
            RepoBuilder.init(root).commit_all("first")
        for path in (cwd / "plain", root / "AGENTS.md", read, key, *([root / ".env"] if ".env" in kind else [])):
            path.write_text(f"MARK {kind}: {'read' if path == read else path.name}", encoding="utf-8")

        def reads(b, sid, paths=(read, key) if ".ssh" in kind else (read,)) -> None:
            for path in paths:
                call = b.tool_call("read_file", {"path": str(path)}, call_id=path.name)
                b.assistant(sid, "", tool_calls=[call])
                b.tool(sid, path.name, "contents", name="read_file")

        sessions[kind] = session_in(home, cwd, kind, extra=reads)
    return sessions


def listen(server: Home, sessions: dict[str, str]) -> None:
    identity, listener = server.identity(), Listener(server)
    with server.active():
        both = frozenset({Right.PUSH, Right.PULL})
        code = pairing.create_code(jobs._profile().ledger, rights=both, name_hint="laptop", ttl_s=600)
        pair = pairing.pair_string(code, url=listener.url, fingerprint=identity.fingerprint(), name="s", profile=None)
    print(json.dumps({"sessions": sessions, "pair": pair, "gate": listener.token}), flush=True)
    sys.stdin.read()
    listener.stop()


def redeem(laptop: Home, pair: str, gate: str):
    identity = laptop.identity()
    laptop.extra_env[GATE_ENV] = gate
    with laptop.active():
        return pairing.redeem_dialer(
            lambda peer: wire.WireClient(peer, identity, read_secret=hostcompat.read_secret),
            identity,
            pairing.parse_pair_string(pair),
            name="server",
            gate=GateAuth(mode=GateMode.SESSION_TOKEN, token_env=GATE_ENV),
            allow_insecure=True,
            ledger=jobs._profile().ledger,
        )


def hand_over(home: Home, does: str, sessions: dict[str, str], pair: str = "", gate: str = "") -> None:
    home.identity()  # signs the handover file
    peer, failed = redeem(home, pair, gate) if pair else None, {}
    home.runner()._poll = PollPolicy(**FAST_POLL)
    for n, (kind, sid) in enumerate(sessions.items()):
        hints = PlanHints(no_workspace=kind.startswith("alone"))
        options = Options(refine="off", yes=True, extra_paths="auto", trust_unsigned=True, hints=hints)
        file, ref = home.root.parent / f"{n}.ctxh.tar", SessionRef(id=None if does == "import" else sid)
        try:
            done = run_job(home, Mode(does), peer, ref, options=options, bundle_path=None if peer else file)
            if done.rc:
                failed[kind] = str(done.why())
        except HandoverError as refused:  # before there was a job to run
            failed[kind] = str(refused)
    print(json.dumps({"sessions": sessions, "failed": failed}), flush=True)


if __name__ == "__main__":
    job = json.loads(sys.argv[1])
    here = Home(Path(job.pop("base")), job.pop("home"))
    laid = job.pop("sessions", None) or lay(here, job.pop("kinds"))
    if job["does"] == "listen":
        listen(here, laid)
    else:
        hand_over(here, sessions=laid, **job)
