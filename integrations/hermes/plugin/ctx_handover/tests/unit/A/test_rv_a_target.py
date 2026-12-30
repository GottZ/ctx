"""First review round, target findings in ``engine/local_target.py``: M7 (the model-history hash was always a gate at
the target and overruled the version rule of the import), M8-A (a process that died inside the hidden import left the
sessions already written behind — the planned ids are journaled before the first write now and discarded on abort)
and the hand-over (the workspace transaction's warnings — conflict fallbacks, git-lfs — never reached the
``CommitAck`` and so the final message)."""

from __future__ import annotations

import dataclasses
import shutil
from types import SimpleNamespace

import pytest

from ctx_handover.engine import jobs, materialize
from ctx_handover.engine.errors import ConflictError, HandoverError, InvalidState
from ctx_handover.engine.ids import ulid
from ctx_handover.engine.local_target import LocalTarget
from ctx_handover.engine.model import DestMode, ItemKind, MapRow, OpState, Role, TargetDecision
from ctx_handover.tests.fakes.apis_fake import SimulatedCrash
from ctx_handover.tests.unit.A import standins
from ctx_handover.tests.unit.A.test_local_target import WorkspaceTxn, env  # noqa: F401  (fixture)


def test_rv_a_m7_model_hash_follows_the_import_version_rule(env):  # noqa: F811
    """Different Hermes versions repair the alternation differently: the import reports a different ``h_model`` with
    a warning (``session_import.import_hidden`` raises only for equal versions). The target must not overrule that
    with a gate of its own; ``h_all``/``h_rows`` stay the gate."""
    real = env.target.ports.session_import.import_hidden

    def other_version(*args, **kw):
        prepared = real(*args, **kw)
        warning = "model history hash differs (different Hermes versions repair alternation differently)"
        return dataclasses.replace(prepared, h_model="other-version-model-hash", warnings=(warning,))

    env.target.ports.session_import.import_hidden = other_version
    prepared = env.prepared()

    assert env.ledger.job(env.job.job_id, Role.TARGET)["state"] == "prepared"
    assert any("model history hash differs" in w for w in prepared.warnings)


def test_rv_a_m7_rows_hash_is_still_the_gate(env):  # noqa: F811
    real = env.target.ports.session_import.import_hidden

    def wrong_rows(*args, **kw):
        return dataclasses.replace(real(*args, **kw), h_rows="not-the-capsule")

    env.target.ports.session_import.import_hidden = wrong_rows
    with pytest.raises(AssertionError, match="verify_failed"):
        env.prepared()


def test_rv_a_workspace_warnings_reach_the_commit_ack(env):  # noqa: F811
    """A fallback the workspace transaction took (conflict ⇒ fresh directory, no git-lfs …) is part of what the user
    is told at the end: ``CommitAck.warnings``."""

    class WarningTxn(WorkspaceTxn):
        def prepare_item(self, item, decision, pack_item, *, out_row, in_row=None) -> None:
            super().prepare_item(item, decision, pack_item, out_row=out_row)
            self.warnings = [
                *getattr(self, "warnings", []),
                f"{decision.dest}: conflict; the copy went to a new folder instead: /x",
            ]

    env.target.ports.materialize.WorkspaceTxn = WarningTxn
    prepared = env.prepared()
    assert any("went to a new folder" in w for w in prepared.warnings)
    st = env.wait(env.target.start_commit(env.job))
    assert st.state is OpState.DONE, st.error
    assert any("went to a new folder" in w for w in st.result["warnings"])


@pytest.mark.parametrize("marked", [True, False, "a folder was closed meanwhile"])
@pytest.mark.parametrize("ends", ["commit", "abort"])
def test_rv_a_the_staging_stays_while_it_has_the_only_copy_of_a_file(env, ends, marked):  # noqa: F811
    """The workspace transaction cannot put back what it moved aside. Until 0.1.8 the staging went all the same. What
    lies in the folder decides, also when the failure does not carry the mark; the job says where the file is, and
    ``gc`` does not take the folder with it."""

    class HoldingTxn(WorkspaceTxn):
        def discard(self) -> None:
            details = {"needs_attention": True} if marked else {}
            details |= {"reason": "permissions"} if marked not in (True, False) else {}
            raise ConflictError("the file from before is in the staging", kind="foreign", **details)

        def commit_steps(self):
            def fails() -> None:
                raise ConflictError("a file at the destination changed", kind="foreign")

            return [("c1:w0", fails, lambda *_: None)]

    env.target.ports.materialize.WorkspaceTxn = HoldingTxn
    env.target.ports.materialize.only_copies = materialize.only_copies
    env.prepared()
    staging = env.target.data_dir / "staging" / env.job.job_id
    shutil.rmtree(staging / "partial")  # a folder of the stand-in's own
    copy = staging / "tree-backup" / "w0" / "b0000001"
    copy.parent.mkdir(parents=True)
    copy.write_text("from before")
    if ends == "commit":
        assert env.wait(env.target.start_commit(env.job)).state is OpState.FAILED
    else:
        env.target.abort(env.job, "cancelled")
    row = env.ledger.job(env.job.job_id, Role.TARGET)
    assert row["state"] == "aborted" and staging.is_dir()
    assert [a["step"] for a in row["last_error"]["needs_attention"]] == ["discard"]
    assert "the file from before is in the staging" in row["last_error"]["message"]
    with pytest.raises(InvalidState, match="only its folder") as kept:
        jobs.gc_job(env.ledger, env.job.job_id, data_dir=env.target.data_dir)
    assert kept.value.details["files"] == [str(copy)] and copy.read_text() == "from before"
    copy.rename(staging / "of a kind this version does not know")
    with pytest.raises(InvalidState):
        jobs.gc_job(env.ledger, env.job.job_id, data_dir=env.target.data_dir)
    (staging / "of a kind this version does not know").unlink()
    assert jobs.gc_job(env.ledger, env.job.job_id, data_dir=env.target.data_dir) == [] and not staging.exists()


@pytest.mark.parametrize("ends", ["commit", "abort"])
def test_rv_a_a_folder_that_is_closed_holds_up_the_end_and_not_for_good(env, ends):  # noqa: F811
    """Nothing can be dropped while Hermes may not look into the project. The handover says which folder it is, keeps
    everything, the files from before too, and ends by itself at the next try when the folder is open again. It needs
    nobody for that, so it is not marked."""
    closed = [True]

    class ClosedTxn(WorkspaceTxn):
        def discard(self) -> None:
            if closed:
                raise HandoverError("the handover cannot read or change what is in /p", reason="permissions", path="/p")
            super().discard()

        def commit_steps(self):
            def fails() -> None:
                raise ConflictError("a file at the destination changed", kind="foreign")

            return [("c1:w0", fails, lambda *_: None)]

    env.target.ports.materialize.WorkspaceTxn = ClosedTxn
    env.target.ports.materialize.only_copies = materialize.only_copies
    env.prepared()
    staging = env.target.data_dir / "staging" / env.job.job_id
    copy = staging / "tree-backup" / "w0" / "b0000001"
    copy.parent.mkdir(parents=True)
    copy.write_text("from before")
    for _ in range(2):
        if ends == "commit":
            first = env.target.start_commit(env.job) if len(closed) == 1 else env.target.recover(env.job)
            closed.append(True)
            told = env.wait(first).error
            assert "is in /p" in told["message"] and told["retryable"] is True, told
        else:
            with pytest.raises(HandoverError, match="is in /p"):
                env.target.abort(env.job, "cancelled")
        row = env.ledger.job(env.job.job_id, Role.TARGET)
        assert row["state"] == ("committing" if ends == "commit" else "aborting") and copy.exists()
        assert "is in /p" in row["last_error"]["message"] and "needs_attention" not in row["last_error"]
    closed.clear()
    if ends == "commit":
        assert "changed" in env.wait(env.target.recover(env.job)).error["message"]
    else:
        env.target.abort(env.job, "cancelled")
    row = env.ledger.job(env.job.job_id, Role.TARGET)
    assert row["state"] == "aborted" and not staging.exists()
    told = (row["last_error"] or {"message": None})["message"]  # the folder can be used again: nothing of it is left
    assert told == ("a file at the destination changed" if ends == "commit" else None), told
    assert not [e for e in env.ledger.events(env.job.job_id, Role.TARGET) if e["kind"] == "needs_attention"]


@pytest.mark.parametrize("waits", [True, False], ids=["waits", "marked"])
@pytest.mark.parametrize("ends", ["commit", "abort"])
def test_rv_a_a_new_folder_under_its_hidden_name_is_named(env, ends, waits):  # noqa: F811
    """★ What holds the end up is somewhere else. Until then, or for good, the new folder is not at its place: the
    message says where, and once. Mutant: the message is only that of what holds it up."""

    class StoppedTxn(WorkspaceTxn):
        def discard(self) -> None:
            self.warnings = ["/other stays"]
            why = {"reason": "permissions"} if waits else {"needs_attention": True}
            raise ConflictError("the handover cannot read or change what is in /p", kind="foreign", **why)

        def aside(self, said: str = "", *, waits: bool = False) -> list[str]:
            assert "/other stays" in said and "is in /p" in said
            return [f"it is in /hidden ({waits})"]

        def commit_steps(self):
            def fails() -> None:
                raise ConflictError("a file at the destination changed", kind="foreign")

            return [("c1:w0", fails, lambda *_: None)]

    env.target.ports.materialize.WorkspaceTxn = StoppedTxn
    env.target.ports.materialize.only_copies = materialize.only_copies
    env.prepared()
    if ends == "commit":
        told = env.wait(env.target.start_commit(env.job)).error["message"]
    elif waits:
        with pytest.raises(ConflictError, match="is in /p") as got:
            env.target.abort(env.job, "cancelled")
        told = got.value.message
    else:
        env.target.abort(env.job, "cancelled")
        told = env.ledger.job(env.job.job_id, Role.TARGET)["last_error"]["message"]
    row = env.ledger.job(env.job.job_id, Role.TARGET)
    assert row["last_error"]["message"] == told and told.count(f"it is in /hidden ({waits})") == 1, told
    assert "is in /p" in told and ("/other stays" in told) is not waits
    assert row["state"] == ({"commit": "committing", "abort": "aborting"}[ends] if waits else "aborted")


def test_rv_a_the_base_of_a_return_is_the_folder_it_comes_from(env):  # noqa: F811
    """One folder here went into two folders there. What comes back from one is compared with what went into that one,
    and what a row of an older plugin leaves open is read from the hold of its handover."""
    env.target.ports.materialize.older_out_state = materialize.older_out_state
    state = {"head": "", "index_tree": "1" * 40, "worktree_tree": "1" * 40}
    item = dataclasses.replace(env.plan().items[0], source_path="/there/one")
    other = dataclasses.replace(item, source_path="/there/three")
    peer = env.target._peer_key()

    def row(remote: str, direction: str, job: str, said: str) -> None:
        kept = {**state, "branch": said, "worktree_tree": ("1" if said == "first" else "2") * 40}
        env.ledger.map_put(MapRow("/here", peer, remote, direction, state=kept, last_job_id=job))

    ack = {"dests": [["w0", "/there/one", "no_checkout"]]}
    session = SimpleNamespace(root_id="root", tip_id="tip", lineage_ids=("tip",), title=None)
    job = ulid()
    env.ledger.source_lock(job, session, "h", None)
    env.ledger.source_set(job, "retired", ack=ack)
    for direction in ("out", "in"):
        row("/there/one", direction, job, "first")
        row("/there/two", direction, ulid(), "second")
    out_row, in_row = env.target._map_rows("/here", item)
    assert (out_row.state["branch"], in_row.state["branch"]) == ("first", "first")
    assert out_row.state["checked_out"] is False and "checked_out" not in in_row.state
    assert env.target._map_rows("/here", other) == (None, None)
    # the folder there can be the other copy by now, put in the place of this one
    unsure = materialize.ANOTHER_COPY
    assert out_row.state["unsure"] == unsure, "the later copy has another content"
    env.clock.advance(1)
    row("/there/one", "out", job, "first")
    for pack, said in (
        (None, None),  # the plan: the pack is not here yet
        ({}, None),  # a sender before 0.1.9 does not say it
        ({"left": None, "copy_of": [job]}, None),
        ({"left": None, "copy_of": [ulid()]}, unsure),
        ({"left": None, "copy_of": []}, unsure),
        ({"left": None}, unsure),  # 0.1.9 left it out where it could not tell
        ({"left": None, "copy_of": job}, unsure),
        ({"left": None, "copy_of": [], "folder": "f" * 64}, unsure),
    ):
        assert env.target._map_rows("/here", item, pack)[0].state.get("unsure") == said, pack


def test_rv_a_an_update_starts_from_the_copy_it_belongs_to(env):  # noqa: F811
    """The same for what was delivered here. The id of an import is this machine's own: the exporter cannot name it, so
    the row keeps the folder it came from."""
    came = ulid()
    peer, item = env.target._peer_key(), dataclasses.replace(env.plan().items[0], source_path="/there/one")
    tree = {"v": 1, "files": {"a": ["file", 1, 5, "x"]}}
    one, two = "1" * 64, "2" * 64
    for kept, pack, sure in (
        (None, None, True),
        (None, {"folder": one}, True),  # a sender before 0.1.9
        (None, {"left": None, "copy_of": [came]}, True),
        (None, {"left": None, "copy_of": [ulid()], "folder": one}, False),  # a row of 0.1.9
        (None, {"left": None, "copy_of": [ulid()]}, False),
        (one, {"left": None, "copy_of": [ulid()], "folder": one}, True),
        (one, {"left": None, "copy_of": [ulid()], "folder": two}, False),
        (one, {"left": None, "copy_of": [ulid()]}, False),
    ):
        state = {"tree": tree} if kept is None else {"tree": tree, "from": kept}
        env.ledger.map_put(MapRow("/here", peer, "/there/one", "in", state=state, last_job_id=came))
        _, in_row = env.target._map_rows("/here", item, pack)
        assert ("unsure" not in in_row.state) is sure, (kept, pack)
    # two handover files of one folder, the later one first
    state = {"tree": tree, "from": one, "packed_at": 100.0}
    env.ledger.map_put(MapRow("/here", peer, "/there/one", "in", state=state, last_job_id=came))
    pack = {"left": None, "copy_of": [], "folder": one}
    for at, said in ((101.0, None), (100.0, None), (99.0, materialize.AN_OLDER_ONE), (None, materialize.AN_OLDER_ONE)):
        _, in_row = env.target._map_rows("/here", item, {**pack, "packed_at": at})
        assert in_row.state.get("unsure") == said, at
    # the same when this folder went out from here before
    env.ledger.map_put(MapRow("/here", peer, "/there/one", "out", state={"tree": tree}, last_job_id=came))
    for at, said in ((101.0, None), (99.0, materialize.AN_OLDER_ONE)):
        out_row, _ = env.target._map_rows("/here", item, {**pack, "copy_of": [came], "packed_at": at})
        assert out_row.direction == "out" and out_row.state.get("unsure") == said, at
    with env.ledger._w() as c:
        c.execute("DELETE FROM workspace_map WHERE direction='out'")
    env.ledger.map_put(MapRow("/other", peer, "/there/none", "in", state=None, last_job_id=came))
    lost = dataclasses.replace(item, source_path="/there/none")
    assert env.target._map_rows("/other", lost, {"left": None})[1].state == {"unsure": materialize.ANOTHER_COPY}
    env.ledger.map_put(MapRow("/here", peer, "/there/one", "in", state={"tree": tree}, last_job_id=came))
    # sent back since, without a file that was held back: a later handover may bring the folder that never had it
    less = {"v": 1, "files": {}}
    env.ledger.map_put(MapRow("/here", peer, "/there/new", "out", state={"tree": less}, last_job_id=ulid()))
    assert "unsure" in env.target._map_rows("/here", item)[1].state
    same = {"v": 1, "files": {"a": ["file", 1, 9, "x"]}, "packed": True}
    env.ledger.map_put(MapRow("/here", peer, "/there/new", "out", state={"tree": same}, last_job_id=ulid()))
    assert "unsure" not in env.target._map_rows("/here", item)[1].state, "the same content, whatever its time"


def test_rv_a_two_unpaired_machines_are_not_one(env):  # noqa: F811
    """Handover files that no paired device signed: each exporter has its own rows, or a folder of the one is updated
    with the folder of the other."""
    env.target.source_peer_id = None
    assert env.target._peer_key() == "local"
    env.target.exporter_id = "01MACHINEA"
    assert env.target._peer_key() == "file:01MACHINEA"
    env.target.source_peer_id = "PEER1"
    assert env.target._peer_key() == "PEER1"


def test_rv_a_m8_sessions_of_an_interrupted_import_are_discarded_on_abort(env):  # noqa: F811
    """The process dies after the import wrote its first session (Hermes commits every write on its own). The
    journal named the planned ids before that write, so the abort removes what was written; a session that existed
    before under such an id is never touched."""
    real = standins.import_hidden
    written: list[str] = []

    def dies_midway(db, store, capsule_id, plan, **kw):
        sid = plan.segments[0].new_id
        db.create_session(sid, "cli", model="test-model", cwd=plan.cwd)
        written.append(sid)
        raise SimulatedCrash("process died inside import_hidden")

    env.target.ports.session_import.import_hidden = dies_midway
    with pytest.raises(BaseException):  # noqa: B017 - the simulated crash leaves the operation running
        env.prepared()
    assert written and env.db.get_session(written[0]) is not None

    env.target.ports.session_import.import_hidden = real
    env.target.abort(env.job, "owner_died")

    assert env.ledger.job(env.job.job_id, Role.TARGET)["state"] == "aborted"
    assert env.db.get_session(written[0]) is None


# -- M5: the R28 quota through the production wiring -----------------------------------------------------------------


def _listener_over(env, tmp_path):  # noqa: F811
    """The real ``Server`` with the real ``ParticipantRegistry`` serving ``env.target`` (a real ``LocalTarget`` over a
    real ``BlockStore``) on the target's own ledger, and a paired pushing peer."""
    import time as _time

    from ctx_handover.engine.ids import ulid
    from ctx_handover.engine.ledger import Ledger
    from ctx_handover.engine.model import Peer, Right
    from ctx_handover.engine.participant import ParticipantRegistry
    from ctx_handover.engine.server import OperatorSessionAuth, PeerSignatureAuth, Server
    from ctx_handover.tests.unit.C.conftest import new_identity
    from ctx_handover.tests.unit.C.test_server import Dialer

    identity = new_identity(env.ledger, {})
    registry = ParticipantRegistry(env.ledger, lambda role, peer: env.target)
    auths = [OperatorSessionAuth(enabled=False), PeerSignatureAuth(env.ledger, identity)]
    server = Server(env.ledger, identity, registry, {"name": "server"}, auths)
    dialer_ledger = Ledger(tmp_path / "dialer" / "ledger.sqlite3")
    ident = new_identity(dialer_ledger, {})
    peer = Peer(
        name="laptop",
        peer_id=ulid(),
        direction="inbound",
        url=None,
        pubkey=ident.public_b64(),
        rights=frozenset({Right.PUSH}),
        created_at=_time.time(),
    )
    env.ledger.upsert_peer(peer)
    return server, Dialer(ident, peer.peer_id, identity.instance_id), dialer_ledger


def _noise(n: int, seed: int) -> bytes:
    import hashlib

    out, i = bytearray(), 0
    while len(out) < n:
        out += hashlib.sha256(f"{seed}:{i}".encode()).digest()
        i += 1
    return bytes(out[:n])


def test_rv_a_m5_put_beyond_the_confirmed_plan_is_refused_by_the_real_target(env, tmp_path):  # noqa: F811
    """R28 end to end on the listener: ``PUT …/blocks`` beyond ``need · 1.1`` of the confirmed plan ⇒ 507
    ``insufficient_storage`` (``job_quota``) and no byte of the request in the store. The sink is the target's own
    ``blocks_for`` (a mutant handing out the bare store stores everything)."""
    import asyncio

    from ctx_handover.engine.blocks import BLOCK_SIZE, MEDIA_BLOCKS, BlockStore, encode_frame
    from ctx_handover.tests.fakes.apis_fake import make_facts
    from ctx_handover.tests.unit.C.test_server import body_of

    env.store = BlockStore(env.data, env.ledger)
    env.target = env.make_target()
    server, dialer, dialer_ledger = _listener_over(env, tmp_path)
    job = env.job.job_id
    body = {"job_id": job, "epoch": 1, "role": "target", "mode": "push", "conductor": {"name": "l"}, "options": {}}
    assert asyncio.run(server.handle(dialer.req("POST", "jobs", body))).status == 200
    env.target.facts(env.job, make_facts("server"))
    env.target.negotiate(env.job, env.plan(size=1000))
    quota, _used = env.ledger.quota_get(job, Role.TARGET)
    blocks = []
    while sum(len(raw) for _b, raw in blocks) <= quota:
        raw = _noise(BLOCK_SIZE, len(blocks))
        import hashlib

        blocks.append((hashlib.sha256(raw).hexdigest(), raw))
    frames = b"".join(encode_frame(b, raw, peer_caps=frozenset({"enc.zlib"})) for b, raw in blocks)

    resp = asyncio.run(server.handle(dialer.req("PUT", f"jobs/{job}/blocks", raw=frames, ctype=MEDIA_BLOCKS, epoch=1)))

    assert resp.status == 507, (resp.status, resp.body[:300])
    err = body_of(resp)["error"]
    assert err["code"] == "insufficient_storage" and err["details"]["reason"] == "job_quota"
    assert env.store.missing([b for b, _raw in blocks]) == [b for b, _raw in blocks]
    dialer_ledger.close()


def test_rv_a_m5_a_renegotiated_smaller_plan_lowers_the_quota(env):  # noqa: F811
    """The quota follows the plan confirmed last (``max(used, need · 1.1)``), not the largest proposal ever made — a
    rejected 4 GB proposal does not stay storable after the 1 kB plan was confirmed."""
    from ctx_handover.tests.fakes.apis_fake import make_facts

    env.target.open_job(env.job)
    env.target.facts(env.job, make_facts("server"))
    env.target.negotiate(env.job, env.plan(size=4 * 1024**3))
    big, _ = env.ledger.quota_get(env.job.job_id, Role.TARGET)
    small_final = env.target.negotiate(env.job, env.plan(size=1000))
    small, used = env.ledger.quota_get(env.job.job_id, Role.TARGET)
    assert big > 4 * 1024**3
    assert small == max(used, int(small_final.need_bytes * 1.1)) < 1024**3


@pytest.mark.parametrize(
    ("kinds", "dests", "elsewhere"),
    [
        ("TT", ("/h/ext", "/h/ext/sub"), {1}),
        ("TT", ("/h/ext/sub", "/h/ext"), {1}),
        ("TG", ("/h/ext", "/h/ext/repo"), {0}),
        ("TG", ("/h/repo/docs", "/h/repo"), {0}),
        ("TTG", ("/h/ext", "/h/ext/sub", "/h/ext/sub/repo"), {0, 1}),
        ("TTT", ("/h/ext", "/h/ext/sub", "/h/ext2"), {1}),
        ("GG", ("/h/repo", "/h/repo/inner"), set()),
    ],
)
def test_two_items_never_update_folders_in_each_other_in_place(kinds, dests, elsewhere):
    """0.1.11: the second one took the staged files of the first for its own leftovers and removed them; both the old
    and the new version were gone."""
    kind = {"T": ItemKind.EXTRA_DIR, "G": ItemKind.GIT_REPO}
    items = [SimpleNamespace(kind=kind[k]) for k in kinds]
    decisions = [TargetDecision(f"x{n}", d, DestMode.RETURN, "return-mapping") for n, d in enumerate(dests)]
    target = SimpleNamespace(policy=SimpleNamespace(case_insensitive=False))
    LocalTarget._keep_apart(target, items, decisions, lambda _item, dest: dest + "-new")
    for n, (d, dest) in enumerate(zip(decisions, dests, strict=True)):
        if n in elsewhere:
            assert (d.mode, d.dest, d.conflict.kind) == (DestMode.FRESH, dest + "-new", "overlap")
        else:
            assert (d.mode, d.dest, d.conflict) == (DestMode.RETURN, dest, None)
    fresh = [dataclasses.replace(d, mode=DestMode.FRESH) for d in decisions]
    LocalTarget._keep_apart(target, items, fresh, lambda _item, dest: dest + "-again")
    assert not any(d.dest.endswith("-again") for d in fresh), "a fresh copy is in nobody's way"
