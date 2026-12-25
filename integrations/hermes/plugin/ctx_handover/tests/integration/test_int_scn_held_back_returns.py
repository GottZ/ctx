"""A folder without git with something held back in it (``.env``, ``node_modules``, a file over the limit) goes to the
server and comes back to its place, again and again, over the real transport (0.1.11, issue #888). When it does go to a
new folder, the final message names the entry and says why."""

from __future__ import annotations

import json

import pytest

from ctx_handover.engine.model import Mode, SessionRef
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
