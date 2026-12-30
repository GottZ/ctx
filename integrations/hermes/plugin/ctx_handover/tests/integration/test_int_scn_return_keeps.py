"""The way back over the real transport deletes only what the other machine deleted (0.1.9): laptop → server → laptop
with ``--include-secret .env`` on the way there and without it on the way back, and with files that the server ignores
or that grew over its size limit. The final message names what stayed on the laptop."""

from __future__ import annotations

import json
import os
import shutil

import pytest

from ctx_handover.engine import exchange, materialize
from ctx_handover.engine.errors import HandoverError
from ctx_handover.engine.model import Mode, Options, PlanHints, Role, SessionRef
from ctx_handover.tests.fakes.repo_builder import RepoBuilder
from ctx_handover.tests.integration._int3_helpers import arrival, run_job, session_in, surface
from ctx_handover.tests.integration.conftest import builder
from ctx_handover.tests.integration.harness import session_marks
from ctx_handover.tests.unit.E.test_folders_that_are_closed import NAMED, _fixed, _refused

MINE = "only on the laptop\n"


@pytest.mark.parametrize("git", [True, False], ids=["repository", "folder"])
def test_int_a_file_the_server_does_not_send_back_stays_on_the_laptop(online, git):
    server, laptop, _listener, peer = online
    server.write_settings({"max_file_mb": 1})  # the machine that sends decides what is too large
    origin = laptop.home / "proj"
    if git:
        repo = RepoBuilder.init(origin)
        repo.write("w.txt", "committed\n")
        repo.write("edit.txt", "committed\n")
        repo.commit_all("one")
        repo.write("edit.txt", "long ago\n")  # an old stash entry with a secret in it never travels
        repo.write("old.pem", "-----BEGIN PRIVATE KEY-----\n")
        repo.stash("long ago", untracked=True)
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

    back = run_job(laptop, Mode.PULL, peer, SessionRef(id=tip))
    assert back.rc == 0, back.why()
    assert not list(laptop.home.glob("proj-handover-*")), "the way back updates the folder in place"
    assert (origin / "edit.txt").read_text() == "edited on the server\n"
    assert not (origin / "gone.txt").exists(), "what the server deleted goes"
    warnings = "\n".join(back.row["result"]["ack"]["warnings"])
    for name in (".env", "w.txt", "big.txt", "ignored.txt"):
        assert (origin / name).read_text() == MINE, name
        assert f"{name} (" in warnings, name
    assert "kept here, the other machine did not send it" in warnings and "gone.txt" not in warnings
    if not git:
        return

    # and there again, over the state both ledgers hold: the server's own versions stay, the project lands in place
    (origin / "edit.txt").write_text("edited on the laptop\n")
    tip = arrival(laptop, back.job_id)["session_id"]
    again = run_job(laptop, Mode.PUSH, peer, SessionRef(id=tip), confirm=lambda q: "yes")
    assert again.rc == 0, again.why()
    warnings = "\n".join(again.row["result"]["ack"]["warnings"])
    assert not list(dest.parent.glob("proj-handover-*")), warnings
    assert (dest / "edit.txt").read_text() == "edited on the laptop\n"
    assert (dest / "w.txt").read_text().startswith("-----BEGIN") and (dest / "big.txt").stat().st_size > 1_000_000
    assert "as this machine has it" in warnings and "w.txt" in warnings and "big.txt" in warnings


def _rows_of_an_older_version(*homes) -> None:
    """The workspace maps as a plugin before 0.1.9 leaves them: no word on what was put in place there, nor on how the
    state was read. The session was locked long after the files were last saved: a file saved while they are packed is
    another matter (``test_return_keeps.py``), and how fast a test runs must not make it one."""
    for home in homes:
        with home.ledger()._w() as c:
            for key, raw in c.execute("SELECT rowid, state FROM workspace_map").fetchall():
                state = json.loads(raw)
                state.pop("checked_out", None)
                state.pop("inode", None)
                if "tree" in state:
                    state["tree"].pop("packed", None)
                c.execute("UPDATE workspace_map SET state=? WHERE rowid=?", (json.dumps(state), key))
            c.execute("UPDATE source_handovers SET at = at + 3600")


def _no_rows(home) -> None:
    """The ledger of a machine that went back to a backup from before the handover."""
    with home.ledger()._w() as c:
        assert c.execute("DELETE FROM workspace_map").rowcount


@pytest.mark.parametrize("act", ["", "add"], ids=["untouched", "file-added"])
@pytest.mark.parametrize("sent_by", ["this version", "0.1.8", "0.1.8, nobody knows it any more"])
@pytest.mark.parametrize("git", [True, False], ids=["repository", "folder"])
def test_int_a_name_the_server_does_not_take_deletes_nothing_on_the_laptop(online, git, sent_by, act):
    """One name with a control character (an umlaut read as Latin-1 once): the server leaves the file out, or checks the
    whole repository out not at all. Nothing of that was deleted there, whatever somebody does with the folder there and
    whichever version handed it over. Both notes say what is there."""
    server, laptop, _listener, peer = online
    origin = laptop.home / "proj"
    if git:
        repo = RepoBuilder.init(origin)
        repo.write("w.txt", "committed\n")
        repo.commit_all("one")
    else:
        origin.mkdir()
    names = ("w.txt", "new.txt", "\u00c3\u0084nderung.txt")
    for name in names:
        (origin / name).write_text(MINE)
    sid = session_in(laptop, origin, "Names")
    there = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid), confirm=lambda q: "yes")
    assert there.rc == 0, there.why()
    said = "\n".join(there.row["result"]["ack"]["warnings"])
    assert "not put here" in said or "not checked out" in said
    tip = arrival(server, there.job_id)["session_id"]
    dest = server.home / "hermes-handover" / "proj"
    if git:
        note = arrival(server, there.job_id)["note"]
        assert sorted(p.name for p in dest.iterdir()) == [".git"]
        assert "only the history is here and no files" in note and "restored" not in note
        assert "uncommitted changes and untracked files are only on the previous machine" in note
    if act:
        (dest / "agent.txt").write_text("made there\n")
        if git:
            RepoBuilder(dest).add("agent.txt")
    if sent_by != "this version":
        _rows_of_an_older_version(laptop, server)
    if "nobody" in sent_by:
        _no_rows(server)
        with laptop.ledger()._w() as c:
            assert c.execute("UPDATE source_handovers SET ack=NULL").rowcount
    sb = builder(server)
    sb.user(tip, "work on")
    sb.assistant(tip, "done")
    back = run_job(laptop, Mode.PULL, peer, SessionRef(id=tip), confirm=lambda q: "yes")
    assert back.rc == 0, back.why()
    for name in names:
        assert (origin / name).read_text() == MINE, ascii(name)
    said = "\n".join(back.row["result"]["ack"]["warnings"])
    aside = list(laptop.home.rglob("proj-handover-*"))
    assert len(aside) == int(git or sent_by != "this version")
    assert aside or "may not have been accepted there" in said
    if act:
        assert ((aside or [origin])[0] / "agent.txt").read_text() == "made there\n", "what was made there arrives"
    if git:
        assert f"what was here before is untouched in {origin}" in arrival(laptop, back.job_id)["note"]


@pytest.mark.parametrize("git", [True, False], ids=["repository", "folder"])
def test_int_a_second_session_of_the_project_does_not_make_the_first_one_delete(online, git):
    """Two sessions of one project go to the server one after the other. The first copy was worked on there, so the
    second one lands beside it. When the first comes back, it says nothing about what only the second one took along."""
    server, laptop, _listener, peer = online
    origin = laptop.home / "proj"
    if git:
        repo = RepoBuilder.init(origin)
        repo.write("w.txt", "committed\n")
        repo.commit_all("one")
    else:
        origin.mkdir()
    for name in ("w.txt", "a.txt"):
        (origin / name).write_text("in the morning\n")

    def push(title: str) -> str:
        ref = SessionRef(id=session_in(laptop, origin, title))
        job = run_job(laptop, Mode.PUSH, peer, ref, confirm=lambda q: "yes")
        assert job.rc == 0, job.why()
        return arrival(server, job.job_id)["session_id"]

    def pull(tip: str) -> list[str]:
        sb = builder(server)
        sb.user(tip, "work on")
        sb.assistant(tip, "done")
        job = run_job(laptop, Mode.PULL, peer, SessionRef(id=tip), confirm=lambda q: "yes")
        assert job.rc == 0, job.why()
        return [e["target"] for e in job.row["result"]["ack"]["path_map"] if e["kind"] == "workspace"]

    first = push("Morning")
    there = server.home / "hermes-handover"
    (there / "proj" / "a.txt").write_text("edited there\n")
    (origin / "w.txt").write_text("in the afternoon\n")
    (origin / "new.txt").write_text("in the afternoon\n")
    second = push("Afternoon")
    (beside,) = there.glob("proj-handover-*")
    (beside / "a.txt").unlink()

    (landed,) = pull(first)
    assert landed != str(origin)
    assert (origin / "w.txt").read_text() == (origin / "new.txt").read_text() == "in the afternoon\n"
    assert (origin / "a.txt").read_text() == "in the morning\n"
    assert pull(second) == [str(origin)], "this one is the way back of what lies here"
    assert not (origin / "a.txt").exists() and (origin / "new.txt").read_text() == "in the afternoon\n"


@pytest.mark.parametrize(
    "how", ["other copy", "other copy, rows of 0.1.8", "made anew", "made anew, rows of 0.1.8", "made anew, no rows"]
)
@pytest.mark.parametrize("git", [True, False], ids=["repository", "folder"])
def test_int_another_folder_in_the_place_of_the_copy_there_deletes_nothing(online, git, how):
    """The path is the one the project went to, the folder is not: somebody put the second copy there, which never got
    the secret of the first, or made the folder anew. What it lacks was not deleted in the copy that was handed over."""
    server, laptop, _listener, peer = online
    origin, there = laptop.home / "proj", server.home / "hermes-handover" / "proj"
    if git:
        repo = RepoBuilder.init(origin)
        repo.write("c.txt", "committed\n")
        repo.commit_all("one")
    else:
        origin.mkdir()
    for name in ("w.txt", ".env"):
        (origin / name).write_text(MINE)

    def push(title: str, **kw) -> None:
        job = run_job(
            laptop, Mode.PUSH, peer, SessionRef(id=session_in(laptop, origin, title)), confirm=lambda q: "yes", **kw
        )
        assert job.rc == 0, job.why()

    push("One", include_secret=(str(origin / ".env"),))
    assert (there / ".env").exists()
    if how.startswith("made anew"):
        anew = there.parent / "anew"
        if git:
            shutil.copytree(there, anew)  # a new clone
            for name in ("w.txt", ".env"):
                (anew / name).unlink()
        else:
            anew.mkdir()
        shutil.rmtree(there)
        os.rename(anew, there)
    else:
        (there / "w.txt").write_text("worked on\n")
        push("Two")
        (beside,) = there.parent.glob("proj-handover-*")
        shutil.rmtree(there)
        os.rename(beside, there)
    if how.endswith("0.1.8"):
        _rows_of_an_older_version(laptop, server)
    if how.endswith("no rows"):
        _no_rows(server)
    (there / "s.txt").write_text("made there\n")
    tip = session_in(server, there, "Three")
    back = run_job(laptop, Mode.PULL, peer, SessionRef(id=tip), confirm=lambda q: "yes")
    assert back.rc == 0, back.why()
    assert {n: (origin / n).read_text() for n in ("w.txt", ".env")} == {"w.txt": MINE, ".env": MINE}
    (aside,) = laptop.home.rglob("proj-handover-*")
    assert (aside / "s.txt").read_text() == "made there\n"
    result = back.row["result"]  # the plan knows it already when a later copy went there, else the pack says it
    said = [
        *result["ack"]["warnings"],
        *(d["conflict"]["detail"] for d in result["plan"]["decisions"] if d["conflict"]),
    ]
    assert "cannot say that its folder is the copy that belongs to this one" in "\n".join(said), "somebody is told why"


@pytest.mark.parametrize("anew", [True, False], ids=["another clone", "the same folder"])
def test_int_another_clone_does_not_update_the_copy_of_the_first(online, anew):
    """The laptop hands a repository over twice. Between the two, another clone took its place there, without a file
    that the first one still has: the server puts it beside the copy it has instead of deleting the file there."""
    server, laptop, _listener, peer = online
    origin, there = laptop.home / "proj", server.home / "hermes-handover" / "proj"
    repo = RepoBuilder.init(origin)
    for name in ("w.txt", "gone.txt"):
        repo.write(name, "committed\n")
    repo.commit_all("one")

    def push(title: str) -> None:
        ref = SessionRef(id=session_in(laptop, origin, title))
        job = run_job(laptop, Mode.PUSH, peer, ref, confirm=lambda q: "yes")
        assert job.rc == 0, job.why()

    push("One")
    if anew:
        shutil.copytree(origin, laptop.home / "clone")
        shutil.rmtree(origin)
        os.rename(laptop.home / "clone", origin)
    (origin / "gone.txt").unlink()
    push("Two")
    beside = list(there.parent.glob("proj-handover-*"))
    assert (there / "gone.txt").exists() is anew and len(beside) == int(anew)
    assert not any((d / "gone.txt").exists() for d in beside)


@pytest.mark.parametrize("anew", [True, False], ids=["another folder", "the same folder"])
@pytest.mark.parametrize("git", [True, False], ids=["repository", "folder"])
def test_int_a_second_handover_file_updates_only_the_copy_of_its_folder(homes, git, anew):
    """Two handover files from a machine that is not paired, and between the two another folder took the place of the
    first there: the files name the folder, so the import does not take the missing file for deleted."""
    server, laptop = homes
    origin, there = laptop.home / "proj", server.home / "hermes-handover" / "proj"
    if git:
        repo = RepoBuilder.init(origin)
    else:
        origin.mkdir()
    for name in ("w.txt", "gone.txt"):
        (origin / name).write_text("one\n")
    if git:
        repo.commit_all("one")

    def carry(title: str) -> None:
        bundle = laptop.home / f"{title}.ctxh.tar"
        sid = session_in(laptop, origin, title)
        call, _ = surface(laptop, f"export {bundle} --session {sid} --yes --json")
        assert call.exit_code == 0, call.out
        call, _ = surface(server, f"import {bundle} --trust-unsigned --yes --json")
        assert call.exit_code == 0, call.out

    carry("one")
    assert (there / "gone.txt").exists()
    if anew:
        shutil.copytree(origin, laptop.home / "other")
        shutil.rmtree(origin)
        os.rename(laptop.home / "other", origin)
    (origin / "gone.txt").unlink()
    carry("two")
    beside = list(there.parent.glob("proj-handover-*"))
    assert (there / "gone.txt").exists() is anew and len(beside) == int(anew)
    assert not any((d / "gone.txt").exists() for d in beside)


def test_int_two_folders_of_one_handover_do_not_stand_in_for_each_other(online):
    """A project and an older copy of it go to the server together, and there the older copy takes the place of the
    project. Both came with the same handover; what the older one never had was not deleted."""
    server, laptop, _listener, peer = online
    origin, old, there = laptop.home / "proj", laptop.home / "proj-old", server.home / "hermes-handover" / "proj"
    for folder in (origin, old):
        folder.mkdir()
        (folder / "x.txt").write_text("both have it\n")
    (origin / "today.txt").write_text(MINE)

    def carry(mode: Mode, sid: str, *include: str) -> None:
        options = Options(refine="off", yes=True, hints=PlanHints(include=include))
        job = run_job(laptop, mode, peer, SessionRef(id=sid), confirm=lambda q: "yes", options=options)
        assert job.rc == 0, job.why()

    carry(Mode.PUSH, session_in(laptop, origin, "There"), str(old))
    (copy,) = (p for p in server.home.rglob("proj-old") if p.is_dir())
    there.rename(there.parent / "parked")
    copy.rename(there)
    carry(Mode.PULL, session_in(server, there, "Back"))
    assert (origin / "today.txt").read_text() == MINE
    assert len(list(laptop.home.rglob("proj-handover-*"))) == 1


@pytest.mark.parametrize("git", [True, False], ids=["repository", "folder"])
def test_int_an_older_handover_file_does_not_undo_a_later_one(homes, git):
    """Two handover files of one folder, the later one is imported first."""
    server, laptop = homes
    origin, there = laptop.home / "proj", server.home / "hermes-handover" / "proj"
    origin.mkdir()
    (origin / "w.txt").write_text("one\n")
    if git:
        RepoBuilder.init(origin).commit_all("one")
    bundles = []
    for title in ("one", "two"):
        bundles.append(laptop.home / f"{title}.ctxh.tar")
        sid = session_in(laptop, origin, title)
        call, _ = surface(laptop, f"export {bundles[-1]} --session {sid} --yes --json")
        assert call.exit_code == 0, call.out
        (origin / "w.txt").write_text("two\n")
        (origin / "new.txt").write_text("made after the first file\n")
    for bundle in reversed(bundles):
        call, _ = surface(server, f"import {bundle} --trust-unsigned --yes --json")
        assert call.exit_code == 0, call.out
    assert (there / "w.txt").read_text() == "two\n" and (there / "new.txt").exists()
    (beside,) = there.parent.glob("proj-handover-*")
    assert (beside / "w.txt").read_text() == "one\n" and not (beside / "new.txt").exists()


def test_int_a_link_on_the_way_to_the_folder_there_does_not_hide_the_way_back(online):
    """The folder for received projects is a link there. The plan of the way back names the folder itself; the answer
    of the way there does so too."""
    server, laptop, _listener, peer = online
    (server.home / "disk").mkdir()
    (server.home / "hermes-handover").symlink_to("disk")
    origin = laptop.home / "proj"
    origin.mkdir()
    (origin / "w.txt").write_text(MINE)
    there = run_job(laptop, Mode.PUSH, peer, SessionRef(id=session_in(laptop, origin, "L")), confirm=lambda q: "yes")
    assert there.rc == 0, there.why()
    tip = arrival(server, there.job_id)["session_id"]
    (server.home / "disk" / "proj" / "w.txt").write_text("edited there\n")
    back = run_job(laptop, Mode.PULL, peer, SessionRef(id=tip), confirm=lambda q: "yes")
    assert back.rc == 0, back.why()
    assert (origin / "w.txt").read_text() == "edited there\n"


@pytest.mark.parametrize("closed", ["for good", "for a moment"])
def test_int_a_return_ends_while_the_folder_of_a_file_from_before_is_closed(online, monkeypatch, closed):
    """The laptop stopped with a file of its own among the backups, and drops the return. When the folder of the file
    can be read and not changed, the handover ends all the same: the session is free where it came from, and the message
    says which folder it is and where the file lies. When the folder is open again by the next try, it goes back."""
    server, laptop, _listener, peer = online
    origin = laptop.home / "proj"
    (origin / "d").mkdir(parents=True)
    (origin / "d" / "edit.txt").write_text(MINE)
    sid = session_in(laptop, origin, "Closed")
    there = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid), confirm=lambda q: "yes")
    assert there.rc == 0, there.why()
    tip = arrival(server, there.job_id)["session_id"]
    (server.home / "hermes-handover" / "proj" / "d" / "edit.txt").write_text("edited on the server\n")
    sb = builder(server)
    sb.user(tip, "work on")
    sb.assistant(tip, "done")
    free, moved = session_marks(server.db(), tip), []
    steps, put = materialize.WorkspaceTxn.commit_steps, exchange.put

    def closed_once(parts):
        monkeypatch.setattr(exchange, "put", put)
        raise _refused(origin / "d" / "edit.txt")

    def stops(txn):
        def step() -> None:
            if not moved:
                ((place, slot),) = [pair for item in txn.items for pair in item.state.backups]
                os.rename(place, slot)
                moved.append(slot)
                if closed == "for good":
                    _fixed(monkeypatch, origin / "d")
                else:
                    monkeypatch.setattr(exchange, "put", closed_once)
            raise HandoverError("stopped here")

        return [(name, step if name.startswith("c1:") else forward, inverse) for name, forward, inverse in steps(txn)]

    monkeypatch.setattr(materialize.WorkspaceTxn, "commit_steps", stops)
    back = run_job(laptop, Mode.PULL, peer, SessionRef(id=tip))
    (slot,) = moved
    row = laptop.ledger().job(back.job_id, Role.TARGET)
    assert (back.row["state"], row["state"]) == ("aborted", "aborted"), back.why()
    assert session_marks(server.db(), tip) == free and server.ledger().source_state(back.job_id)["state"] == "released"
    told = row["last_error"]
    if closed == "for good":
        assert NAMED.format(origin / "d") in told["message"] and str(slot) in told["message"], told
        assert told["needs_attention"] and slot.read_text() == MINE
    else:
        assert exchange.put is put and not told.get("needs_attention"), told
        assert (origin / "d" / "edit.txt").read_text() == MINE and not slot.exists()
