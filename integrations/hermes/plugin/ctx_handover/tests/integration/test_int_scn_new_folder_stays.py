"""A handover that puts the project into a new folder fails after that, over the real transport: the way back, when the
folder is gone at home. What somebody did in the new folder meanwhile stays, with the whole folder; the handover ends,
the session at its source is free again, the message names the folder, and the next handover goes beside it. (The way
there, and a process that dies: ``unit/A/test_new_folder_after_a_kill``.)"""

from __future__ import annotations

import os
import shutil

import pytest

from ctx_handover.engine import materialize
from ctx_handover.engine.errors import ConflictError
from ctx_handover.engine.model import Mode, Role, SessionRef
from ctx_handover.tests.fakes.repo_builder import RepoBuilder
from ctx_handover.tests.integration._int3_helpers import arrival, run_job, session_in
from ctx_handover.tests.integration.conftest import builder
from ctx_handover.tests.integration.harness import session_marks


def _project(root, git: bool) -> None:
    root.mkdir(parents=True)
    (root / "w.txt").write_text("from the laptop\n")
    (root / "empty").mkdir()
    if git:
        repo = RepoBuilder.init(root)
        repo.commit_all("one")
        repo.write("edit.txt", "not committed\n")


def _fails_after_c1(monkeypatch, meanwhile) -> None:
    """The step after the folder is at its place: ``meanwhile``, then it fails."""

    def steps(self, files):
        def fails() -> None:
            meanwhile()
            raise ConflictError("something later went wrong", kind="foreign")

        return fails, lambda: None

    monkeypatch.setattr(materialize.WorkspaceTxn, "place_hermes_files", steps)


@pytest.mark.parametrize("did", ["nothing", "a file", "a changed file", "another folder"])
@pytest.mark.parametrize("git", [True, False], ids=["repository", "folder"])
def test_int_a_new_folder_somebody_works_in_stays(online, monkeypatch, git, did):
    server, laptop, _listener, peer = online
    origin = laptop.home / "proj"
    _project(origin, git)
    sid = session_in(laptop, origin, "New folder")
    there = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid))
    assert there.rc == 0, there.why()
    tip = arrival(server, there.job_id)["session_id"]
    sb = builder(server)
    sb.user(tip, "work on")
    sb.assistant(tip, "done")
    dest = origin
    shutil.rmtree(dest)
    before = session_marks(server.db(), tip)
    acted = []

    def act() -> None:
        acted.append(did)
        assert (dest / "w.txt").read_text() == "from the laptop\n", "it is at its place"
        if did == "another folder":
            shutil.rmtree(dest)
            dest.mkdir()
        if did in ("a file", "another folder"):
            (dest / "mine.txt").write_text("mine\n")
        if did == "a changed file":
            (dest / "w.txt").write_text("mine, not theirs\n")

    with monkeypatch.context() as m:
        _fails_after_c1(m, act)
        job = run_job(laptop, Mode.PULL, peer, SessionRef(id=tip))
    assert acted and job.rc != 0 and job.row["state"] == "aborted", job.why()
    row = laptop.ledger().job(job.job_id, Role.TARGET)
    assert row["state"] == "aborted" and "needs_attention" not in row["last_error"], row["last_error"]
    assert session_marks(server.db(), tip) == before, "the session is free again where it came from"
    assert not [name for name in os.listdir(dest.parent) if ".ctxh" in name]
    said = [row["last_error"]["message"], job.row["last_error"]["message"]]
    if did == "nothing":
        assert not dest.exists()
        assert not any("stays" in text for text in said), said
        return
    held = {"a changed file": ("w.txt", "mine, not theirs\n")}.get(did, ("mine.txt", "mine\n"))
    assert (dest / held[0]).read_text() == held[1]
    if did != "another folder":
        assert (dest / "empty").is_dir() != git and (dest / "w.txt").exists(), "the whole folder stays"
    assert all(f"{dest} stays" in text for text in said), said
    kept = {str(p.relative_to(dest)): p.read_bytes() for p in dest.rglob("*") if p.is_file()}

    again = run_job(laptop, Mode.PULL, peer, SessionRef(id=tip))
    assert again.rc == 0, again.why()
    ((_item, landed, _mode), *_) = again.row["result"]["ack"]["dests"]
    assert landed != str(dest) and (type(dest)(landed) / "w.txt").read_text() == "from the laptop\n"
    assert {str(p.relative_to(dest)): p.read_bytes() for p in dest.rglob("*") if p.is_file()} == kept
