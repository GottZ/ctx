"""The way back over the real transport deletes only what the other machine deleted (0.1.9): laptop → server → laptop
with ``--include-secret .env`` on the way there and without it on the way back, and with files that the server ignores
or that grew over its size limit. The final message names what stayed on the laptop."""

from __future__ import annotations

import pytest

from ctx_handover.engine.model import Mode, Options, SessionRef
from ctx_handover.tests.fakes.repo_builder import RepoBuilder
from ctx_handover.tests.integration._int3_helpers import arrival, run_job, session_in
from ctx_handover.tests.integration.conftest import builder

MINE = "only on the laptop\n"


@pytest.mark.parametrize("git", [True, False], ids=["repository", "folder"])
def test_int_a_file_the_server_does_not_send_back_stays_on_the_laptop(online, git):
    server, laptop, _listener, peer = online
    origin = laptop.home / "proj"
    if git:
        repo = RepoBuilder.init(origin)
        repo.write("w.txt", "committed\n")
        repo.commit_all("one")
    else:
        origin.mkdir()
    for name in (".env", "w.txt", "big.txt", "ignored.txt", "gone.txt", "edit.txt"):
        (origin / name).write_text(MINE)
    sid = session_in(laptop, origin, "Keeps")
    there = run_job(
        laptop, Mode.PUSH, peer, SessionRef(id=sid), include_secret=(str(origin / ".env"),), confirm=lambda q: "yes"
    )
    assert there.rc == 0, there.why()
    tip = arrival(server, there.job_id)["session_id"]
    dest = server.home / "hermes-handover" / "proj"
    assert (dest / ".env").read_text() == MINE, "the secret was released on the way there"

    (dest / "big.txt").write_text(MINE + "x" * 2_000_000)
    (dest / "w.txt").write_text("-----BEGIN PRIVATE KEY-----\nMIIEfake\n")
    (dest / ".gitignore").write_text("ignored.txt\n")
    (dest / "gone.txt").unlink()
    (dest / "edit.txt").write_text("edited on the server\n")
    sb = builder(server)
    sb.user(tip, "work on")
    sb.assistant(tip, "done")

    options = Options(refine="off", yes=True, max_file_bytes=1_000_000)
    back = run_job(laptop, Mode.PULL, peer, SessionRef(id=tip), options=options)
    assert back.rc == 0, back.why()
    assert not list(laptop.home.glob("proj-handover-*")), "the way back updates the folder in place"
    assert (origin / "edit.txt").read_text() == "edited on the server\n"
    assert not (origin / "gone.txt").exists(), "what the server deleted goes"
    warnings = "\n".join(back.row["result"]["ack"]["warnings"])
    for name in (".env", "w.txt", "big.txt", "ignored.txt"):
        assert (origin / name).read_text() == MINE, name
        assert f"{name} (" in warnings, name
    assert "kept here, the other machine did not send it" in warnings and "gone.txt" not in warnings
