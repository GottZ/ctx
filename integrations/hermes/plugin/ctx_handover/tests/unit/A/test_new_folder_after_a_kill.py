"""★ The process that takes a handover back is killed (``SIGKILL``), and somebody works in the new folder until the next
start. The import runs in a process of its own and dies right after c1; another one takes it back, because a later step
fails, and dies too, at each point of the way; the next one ends it (``test_l2_target_resume``).

Run as ``python -m ctx_handover.tests.unit.A.test_new_folder_after_a_kill <base> <home> import <bundle>`` or ``… undo
<job id> <where it dies>`` (the child side)."""

from __future__ import annotations

import os
import re
import signal
import sys
from pathlib import Path

import pytest

from ctx_handover.engine import filetree, gitapply, materialize, newfolder
from ctx_handover.engine.errors import ConflictError
from ctx_handover.engine.ledger import Ledger
from ctx_handover.engine.model import Role
from ctx_handover.tests.integration.harness import Home
from ctx_handover.tests.unit.A import test_l2_target_resume as resume
from ctx_handover.tests.unit.A.test_l2_target_import import make_bundle
from ctx_handover.tests.unit.A.test_l2_target_resume import homes3  # noqa: F401

CHILD = "ctx_handover.tests.unit.A.test_new_folder_after_a_kill"


def _die() -> None:
    os.kill(os.getpid(), signal.SIGKILL)


def _dies(where: str) -> None:
    """``undo``: before the folder leaves its place; ``undone``: after; ``noted``: that is in the journal; ``deletion``:
    when it has begun; ``back``: before the folder goes back to its place; ``there``: after; ``-`` and ``marked``:
    nowhere."""
    if where in ("undo", "undone"):
        for module in (gitapply, filetree):
            real = module.rollback

            def rollback(*args, real=real, **kwargs):
                if where == "undone":
                    real(*args, **kwargs)
                _die()

            module.rollback = rollback
    if where == "noted":
        event = Ledger.event

        def noted(self, job_id, role, kind, data, *, epoch):
            event(self, job_id, role, kind, data, epoch=epoch)
            if kind == "done" and (data or {}).get("direction") == "rollback" and data["step"].startswith("c1:"):
                _die()

        Ledger.event = noted
    if where == "deletion":
        rmdir = os.rmdir
        newfolder.os.rmdir = lambda path, **where: _die() if where else rmdir(path)
    if where in ("back", "there"):
        put = os.rename

        def rename(a, b, **at):
            there = b"ctxh" in os.fsencode(a) and str(b).endswith("proj")
            if not there or where == "there":
                put(a, b, **at)
            if there:
                _die()

        newfolder.os.rename = rename


def main(argv: list[str]) -> int:
    base, name, verb, *rest = argv
    home = Home(Path(base), name)
    if verb == "import":
        return resume._child_import(home, rest[0], "c1:", False)
    _dies(rest[1])

    def steps(self, files):
        def fails() -> None:
            marked = {"needs_attention": True} if rest[1] == "marked" else {}
            raise ConflictError("something later went wrong", kind="foreign", **marked)

        return fails, lambda: None

    materialize.WorkspaceTxn.place_hermes_files = steps
    return resume._child_resume(home, rest[0])


def _in(folder: Path) -> dict[str, bytes]:
    return {str(p.relative_to(folder)): p.read_bytes() for p in folder.rglob("*") if p.is_file()}


OFTEN = [
    ("never", ["undone"]),
    ("never", ["deletion"]),
    ("before", []),
    ("then", ["undone"]),
    ("then", ["noted"]),
    ("then", ["undone", "there"]),
    ("then", ["deletion", "back"]),
]
RARE = [  # the same code: with CTXH_ALL_MOVES
    *(("never", d) for d in ([], ["undo"], ["noted"], ["undone", "deletion"])),
    *(("before", d) for d in (["undo"], ["noted"])),
    *(("then", d) for d in (["undo"], ["deletion"], ["undone", "back"], ["deletion", "there"])),
]


@pytest.mark.parametrize(
    ("acts", "died"),
    [*OFTEN, *(RARE if os.environ.get("CTXH_ALL_MOVES") else ())],
    ids=lambda x: x if isinstance(x, str) else " and ".join(x) or "nothing died",
)
def test_what_was_done_until_the_next_start_stays(homes3, monkeypatch, acts, died):  # noqa: F811
    """``acts``: when somebody works in the folder. Before the undo, or after the first undo died."""
    monkeypatch.setattr(resume, "CHILD", CHILD)
    laptop, server, _control = homes3
    _sid, _root, bundle, _digest = make_bundle(laptop)
    first = resume._run_child(server, "import", str(bundle))
    assert first.returncode == -signal.SIGKILL, first.stderr.decode()[-3000:]
    job = resume._job_of(first)
    place = server.home / "hermes-handover"
    dest = place / "proj"
    assert os.listdir(place) == ["proj"]
    kept: dict[str, bytes] = {}

    def act() -> None:
        (at,) = place.iterdir()  # a program that is in the folder stays in it, whatever it is called now
        (at / "mine.txt").write_text("mine\n")
        kept.update(_in(at))

    if acts == "before":
        act()
    for n, where in enumerate(died):
        dead = resume._run_child(server, "undo", job, where)
        assert dead.returncode == -signal.SIGKILL, dead.stderr.decode()[-3000:]
        if acts == "then" and n == 0:
            act()
    last = resume._run_child(server, "undo", job, "-")
    row = server.ledger().job(job, Role.TARGET)
    assert row["state"] == "aborted" and "needs_attention" not in row["last_error"], last.stderr.decode()[-2000:]
    message = row["last_error"]["message"]
    assert "something later went wrong" in message
    if acts == "never":
        assert not place.exists() and "stays" not in message, message  # the handover had made that one too
        return
    assert os.listdir(place) == ["proj"], message
    assert _in(dest) == kept
    assert message.count(f"{dest} stays") == 1 and "mine.txt (new)" in message, message


def _arrived(homes3, monkeypatch):  # noqa: F811
    """The import has died right after c1; the server, the job, and the folder that holds the new one."""
    monkeypatch.setattr(resume, "CHILD", CHILD)
    laptop, server, _control = homes3
    _sid, _root, bundle, _digest = make_bundle(laptop)
    first = resume._run_child(server, "import", str(bundle))
    assert first.returncode == -signal.SIGKILL, first.stderr.decode()[-3000:]
    return server, resume._job_of(first), server.home / "hermes-handover"


def _notes(server, job: str, name: str) -> list[Path]:
    return [p for p in (server.root).rglob(name) if job in str(p)]


@pytest.mark.parametrize("when", ["before the undo", "before it is dropped"])
def test_a_damaged_number_in_the_list_does_not_hold_the_handover_up(homes3, monkeypatch, when):  # noqa: F811
    """★ The first try ends it. The folder is at its place, and named: nothing shows what the handover had put there.
    Mutant: the number is taken as it is; then the handover ends never, each try with the error of Python."""
    server, job, place = _arrived(homes3, monkeypatch)
    before = _in(place / "proj")
    if when == "before it is dropped":
        assert resume._run_child(server, "undo", job, "noted").returncode == -signal.SIGKILL
        assert os.listdir(place) != ["proj"]
    (laid,) = _notes(server, job, "*.long")
    text = laid.read_text()
    laid.write_text(re.sub(r'\["file", \d+', '["file", 1e1000', text, count=1))
    assert laid.read_text() != text
    last = resume._run_child(server, "undo", job, "-")
    row = server.ledger().job(job, Role.TARGET)
    assert row["state"] == "aborted" and "needs_attention" not in row["last_error"], last.stderr.decode()[-2000:]
    message = row["last_error"]["message"]
    assert f"{place / 'proj'} stays" in message and "nothing shows any more" in message, message
    assert "Error" not in message and os.listdir(place) == ["proj"] and _in(place / "proj") == before


def test_a_new_folder_that_stays_is_named_also_when_another_note_is_damaged(homes3, monkeypatch):  # noqa: F811
    """★ The handover ends, marked, and says both. Mutant: what ``discard`` had to say is lost when it stops."""
    server, job, place = _arrived(homes3, monkeypatch)
    assert resume._run_child(server, "undo", job, "noted").returncode == -signal.SIGKILL
    (at,) = place.iterdir()
    (at / "mine.txt").write_text("mine\n")
    (record,) = [p for p in _notes(server, job, "*.json") if b'"partial:' in p.read_bytes()]
    record.write_text(re.sub(r'"ino": \d+', '"ino": 1e1000', record.read_text()))
    last = resume._run_child(server, "undo", job, "-")
    row = server.ledger().job(job, Role.TARGET)
    assert row["state"] == "aborted" and row["last_error"]["needs_attention"], last.stderr.decode()[-2000:]
    message = row["last_error"]["message"]
    assert str(record) in message and f"{place / 'proj'} stays" in message and "mine.txt (new)" in message, message
    assert (place / "proj/mine.txt").read_text() == "mine\n"


def test_a_new_folder_that_is_not_dropped_is_named(homes3, monkeypatch):  # noqa: F811
    """★ A step that needs somebody keeps the staging folder, and with it the new one, under its hidden name: the
    message says where. Mutant: nobody asks for it."""
    server, job, place = _arrived(homes3, monkeypatch)
    last = resume._run_child(server, "undo", job, "marked")
    row = server.ledger().job(job, Role.TARGET)
    assert row["state"] == "aborted" and row["last_error"]["needs_attention"], last.stderr.decode()[-2000:]
    (at,) = place.iterdir()
    message = row["last_error"]["message"]
    assert at.name.startswith(".ctxh-") and f"new folder {place / 'proj'} is in {at} (delete it" in message, message


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
