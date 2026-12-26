"""A folder without git with something held back in it (``.env``, ``node_modules``, a file over the limit) goes to the
server and comes back to its place, again and again, over the real transport (0.1.11, issue #888). When it does go to a
new folder, the final message names the entry and says why."""

from __future__ import annotations

import contextlib
import json
import sqlite3
from pathlib import Path

import pytest

from ctx_handover.engine.model import Mode, SessionRef
from ctx_handover.tests.fakes.repo_builder import RepoBuilder
from ctx_handover.tests.integration._int3_helpers import arrival, run_job, session_in
from ctx_handover.tests.integration.conftest import builder

MINE = "only on the laptop\n"
HELD = (".env", "sub/.env", "id_rsa", "node_modules/x.js", "build/out.bin", "big.bin")


def _project(laptop):
    laptop.write_settings({"max_file_mb": 1})
    origin = laptop.home / "proj"
    for rel in ("w.txt", *HELD):
        path = origin / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(MINE if rel != "big.bin" else "x" * 2_000_000)
    return origin


def _push(laptop, peer, sid):
    there = run_job(laptop, Mode.PUSH, peer, SessionRef(id=sid), confirm=lambda q: "yes")
    assert there.rc == 0, there.why()
    return there


def _pull(laptop, peer, tip):
    back = run_job(laptop, Mode.PULL, peer, SessionRef(id=tip), confirm=lambda q: "yes")
    assert back.rc == 0, back.why()
    return back, "\n".join(back.row["result"]["ack"]["warnings"])


def _aside(laptop):
    """Beside the project, or in the folder for received ones."""
    return [*laptop.home.glob("proj-handover-*"), *laptop.home.glob("hermes-handover/proj*")]


def test_int_two_round_trips_of_a_folder_with_held_back_files(online):
    server, laptop, _listener, peer = online
    origin = _project(laptop)
    dest = server.home / "hermes-handover" / "proj"
    sid = session_in(laptop, origin, "Held")
    for n in range(2):
        there = _push(laptop, peer, sid)
        assert not list(dest.parent.glob("proj-handover-*")), "the way there finds its place too"
        assert (dest / "w.txt").read_text() == (origin / "w.txt").read_text()
        (origin / ".env").write_text(f"edited on the laptop {n}\n")
        (origin / "node_modules" / f"new-{n}.js").write_text(MINE)
        (dest / ".env").write_text(f"the server's own {n}\n")
        (dest / "w.txt").write_text(f"edited on the server {n}\n")
        tip = arrival(server, there.job_id)["session_id"]
        sb = builder(server)
        sb.user(tip, "work on")
        sb.assistant(tip, "done")
        back, warnings = _pull(laptop, peer, tip)
        assert not _aside(laptop), warnings
        assert (origin / "w.txt").read_text() == f"edited on the server {n}\n"
        assert (origin / ".env").read_text() == f"edited on the laptop {n}\n"
        for rel in HELD[1:]:
            assert (origin / rel).stat().st_size in (len(MINE), 2_000_000), rel
        (origin / "w.txt").write_text(f"edited on the laptop {n}\n")
        sid = arrival(laptop, back.job_id)["session_id"]


def _made_since(origin, dest):
    (origin / "notes.txt").write_text(MINE)


def _sent_as_well(origin, dest):
    (dest / "big.bin").write_text("the server's own\n")


@pytest.mark.parametrize(
    ("change", "says"),
    [
        (_made_since, "new file notes.txt"),
        (_sent_as_well, "'big.bin' was held back here"),
        ("0.1.10", "older version of the plugin held back"),
    ],
    ids=["a new file", "the server sends its own", "handed over by 0.1.10"],
)
def test_int_a_new_folder_is_explained(online, change, says):
    server, laptop, _listener, peer = online
    origin = _project(laptop)
    there = _push(laptop, peer, session_in(laptop, origin, "Why"))
    dest = server.home / "hermes-handover" / "proj"
    if callable(change):
        change(origin, dest)
    else:
        with laptop.ledger()._w() as c:
            for key, raw in c.execute("SELECT rowid, state FROM workspace_map").fetchall():
                state = json.loads(raw)
                assert state["tree"].pop("held")
                c.execute("UPDATE workspace_map SET state=? WHERE rowid=?", (json.dumps(state), key))
    (dest / "w.txt").write_text("edited on the server\n")
    tip = arrival(server, there.job_id)["session_id"]
    warnings = _pull(laptop, peer, tip)[1]
    (aside,) = _aside(laptop)
    assert (aside / "w.txt").read_text() == "edited on the server\n"
    assert (origin / "w.txt").read_text() == (origin / ".env").read_text() == MINE
    assert (origin / "big.bin").stat().st_size == 2_000_000
    assert says in warnings and str(origin) in warnings and str(aside) in warnings, warnings


@pytest.mark.parametrize("git", [True, False], ids=["repo", "folder"])
def test_int_a_database_whose_log_stayed_on_the_laptop(online, git):
    """The program on the laptop has the database open; what it wrote last is in a log that git ignores (0.1.12)."""
    server, laptop, _listener, peer = online
    origin = laptop.home / "proj"
    origin.mkdir()
    (origin / ".gitignore").write_text("*-wal\n*-shm\n")
    if git:
        RepoBuilder.init(origin).commit_all("one")
    program = sqlite3.connect(origin / "app.db", isolation_level=None)
    for line in (
        "pragma journal_mode=wal",
        "create table t(v)",
        "pragma wal_checkpoint",
        "insert into t values('late')",
    ):
        program.execute(line).fetchall()
    there = _push(laptop, peer, session_in(laptop, origin, "Database"))
    dest = server.home / "hermes-handover" / "proj"
    assert (dest / "app.db").exists() and not (dest / "app.db-wal").exists()
    with contextlib.closing(sqlite3.connect(dest / "app.db", isolation_level=None)) as other:
        other.execute("insert into t values('there')")
    warnings = _pull(laptop, peer, arrival(server, there.job_id)["session_id"])[1]
    (aside,) = _aside(laptop)
    assert f"{origin}: 'app.db-wal' of this machine lies beside 'app.db'" in warnings and str(aside) in warnings
    for where, value in ((origin, "late"), (aside, "there")):
        with contextlib.closing(sqlite3.connect(where / "app.db")) as con:
            assert con.execute("select v from t").fetchall() == [(value,)]
    program.close()


def _searched(*folders):
    def extra(b, sid):
        for n, folder in enumerate(folders):
            call = b.tool_call("search_files", {"pattern": "x", "path": str(folder)}, call_id=f"s{n}-{sid[:4]}")
            b.assistant(sid, "", tool_calls=[call])
            b.tool(sid, f"s{n}-{sid[:4]}", json.dumps({"matches": []}), name="search_files")
        b.assistant(sid, "searched")

    return extra


def test_int_two_folders_in_each_other_do_not_take_each_others_files(online):
    """The conversation searched ``ext`` and ``ext/sub``: both travel, and both would go back to their place."""
    server, laptop, _listener, peer = online
    origin = _project(laptop)
    ext = laptop.home / "ext"
    (ext / "sub").mkdir(parents=True)
    (ext / ".env").write_text(MINE)
    (ext / "top.txt").write_text(MINE)
    (ext / "sub" / "g.txt").write_text(MINE)
    sid = session_in(laptop, origin, "Nested", extra=_searched(ext, ext / "sub"))
    there = _push(laptop, peer, sid)
    with laptop.ledger()._w() as c:
        rows = dict(c.execute("SELECT local_path, remote_path FROM workspace_map").fetchall())
    copies = [Path(rows[str(ext)]), Path(rows[str(ext / "sub")])]
    (copies[0] / "sub" / "g.txt").write_text("edited in the copy of ext\n")
    (copies[1] / "g.txt").write_text("edited in the copy of ext/sub\n")
    tip = arrival(server, there.job_id)["session_id"]
    sb = builder(server)
    sb.user(tip, "work on")
    _searched(*copies)(sb, tip)
    back, warnings = _pull(laptop, peer, tip)
    dests = [d for _i, d, _m in back.row["result"]["ack"]["dests"]]
    assert str(ext) in dests and str(ext / "sub") not in dests, dests
    assert f"{ext / 'sub'}: another folder of this handover" in warnings, warnings
    assert (ext / "sub" / "g.txt").read_text() == "edited in the copy of ext\n" and (ext / ".env").read_text() == MINE
    assert "edited in the copy of ext/sub\n" in {p.read_text() for p in laptop.home.rglob("g.txt")}
