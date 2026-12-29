"""The open review points of the group binding (GottZ/ctx#600): each test builds the interleaving, the
input or the state one point names and shows what is recorded, sent or told. The interleavings are made
with event barriers at the named points, never by guessing with sleeps."""

from __future__ import annotations

import asyncio
import json
import time

import pytest
import test_access_pc_binding as pc
import test_access_review_r3 as r3
import test_access_review_r4a as r4a
import test_access_review_r4b as r4b
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-C")

world = pc.world  # the P-C world: fake ctx, host with the core PR's surface, a profile home
WAIT_S = r4a.WAIT_S
_run, _joined, _pause_once = r4a._run, r4a._joined, r4a._pause_once
_st = ah.plugin_module(pc._PKG, "memory.status")
_cp = ah.plugin_module(pc._PKG, "memory.checkpoint")
_nar = ah.plugin_module(pc._PKG, "memory.narrowing")
_bb = ah.plugin_module(pc._PKG, "memory.base_blocks")
FULL_WINDOW = _cp.MAX_PARTS_CEILING + 2


@pytest.fixture(autouse=True)
def _no_compaction_wait(monkeypatch):
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    _nar.reset_proofs()
    yield
    _nar.reset_proofs()


def _profile_session(home, **init):
    """A CLI session on the profile's own connection (REST, memory features on)."""
    provider = pc.Provider(config={"transport": "rest", "memory": True})
    _init(provider, home, **init)
    return provider


def _init(provider, home, session="s-1", **init):
    kwargs = {"platform": "cli", "agent_context": "primary", **ah.v5_kwargs(), **init}
    provider.initialize(session, hermes_home=str(home), **kwargs)
    assert provider._active, provider._access_off


def _head_blocks(fake, scope=None):
    title = "Compaction checkpoint head"
    return [b for b in fake.blocks.values() if b["title"].startswith(title) and scope in (None, b["scope"])]


def _checkpoint(provider, tag="cp"):
    """The head id a required checkpoint of a transcript marked ``tag`` published."""
    provider.on_pre_compress(pc._messages(tag=tag), require_checkpoint=True)
    pc._settle(provider)
    return provider._last_chain_receipt.head_id


# -- the write limit a profile connection reports is as old as its answer (r4819817488) -------------


def test_a_profile_connection_does_not_replace_a_lower_limit_seen_after_its_own_answer(world):
    """The profile's ``whoami`` names 40 writes; before the connection reports it, another reader of the
    same key gets the newer answer: 10. The key's entry keeps 10."""
    fake, _host, home = world
    fake.rate_limit_write = 40
    provider = pc.Provider(config={"transport": "rest", "memory": True})
    real = provider._report_write_limit

    def report(raw):
        _cp.entry_state(provider._entry_key()).report_write_limit(10, time.monotonic())
        return real(raw)

    provider._report_write_limit = report
    _init(provider, home)
    entry = _cp.entry_state(provider._entry_key())
    assert entry.capped(FULL_WINDOW) == 10 - _cp.RATE_WINDOW_HEADROOM, "the older answer lifted the window to 37"


def test_the_base_block_hook_reports_the_write_limit_its_proof_reads(world):
    """Group ops is bound at the default limit; the tenant's limit is lowered to 10 and the base-block hook
    is the first to ask ctx again. The checkpoints of the process that write with ops' key plan below it."""
    fake, _host, home = world
    provider = r4a._ops(home)
    entry = _cp.entry_state(provider._entry_key())
    assert entry.capped(FULL_WINDOW) == FULL_WINDOW, "guard: the default limit leaves the window as it is"
    fake.rate_limit_write = 10
    _nar.reset_proofs()
    _bb.reset_state()
    block = fake.add_block(pc.A_K, "House rules", "Be kind.")
    fields = {"ctx_checkpoint": {**pc.OPS_FIELDS, "base_blocks": [block]}}
    kwargs = ah.hook_kwargs(fields=fields, restricted=False, scope_id="111", group="ops")
    outcome = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    _bb.reset_state()
    assert outcome.answered and "Be kind." in str(outcome.result), outcome
    assert entry.capped(FULL_WINDOW) == 10 - _cp.RATE_WINDOW_HEADROOM


# -- the head recorded last is the one ctx took last (r4819817484, r4816707253) ---------------------


@pytest.mark.parametrize("held", ["the notice after the head", "the answer of the head's store"])
def test_a_head_ctx_took_earlier_never_replaces_a_later_one(world, monkeypatch, held):
    """Checkpoint A publishes head H1 and is held before it can say so: ctx's answer is still on its way, or
    the receiver of A's notice blocks (H1 follows a head without a valid manifest id). Meanwhile H1 is
    archived, checkpoint B publishes H2 and records it. When A goes on, the prompt still names H2."""
    fake, _host, home = world
    arrived, go, pause = _pause_once()
    notice = held == "the notice after the head"
    first = _profile_session(home, warning_callback=lambda message: pause() if notice else None)
    second = _profile_session(home)
    if notice:
        _checkpoint(second, "earlier")
        broken = _head_blocks(fake)[0]
        broken["metadata"].pop("latest_manifest_id")
    else:
        real = first._client.store

        def store(*args, **kwargs):
            answer = real(*args, **kwargs)
            if "checkpoint-head" in (kwargs.get("tags") or []):
                pause()  # ctx has written the head; its answer is late
            return answer

        monkeypatch.setattr(first._client, "store", store)
    before = {block["id"] for block in _head_blocks(fake)}
    t1, box = _run(lambda: _checkpoint(first, "a"))
    assert arrived.wait(WAIT_S)
    (h1,) = [block for block in _head_blocks(fake) if block["id"] not in before]
    for block in _head_blocks(fake):
        block["archived"] = True
    h2 = _checkpoint(second, "b")
    binding = first._pointer_binding()
    assert h2 != h1["id"] and _st.known_head(str(home), "s-1", binding=binding) == h2
    go.set()
    assert _joined(t1, box) == h1["id"]
    assert _st.known_head(str(home), "s-1", binding=binding) == h2, "the prompt names the archived head again"


V7 = "019f7000-0000-7000-8000-00000000000{}"


def _record(home, head, at, *, root="r", binding="b", **more):
    _st.record_checkpoint(home, r4b._outcome(head), root=root, head_id=head, binding=binding, published_at=at, **more)


@pytest.mark.parametrize(
    ("first", "then", "kept"),
    [
        ((1, 1.0, 2.0), (2, 3.0, 4.0), 2),  # one after the other
        ((2, 3.0, 4.0), (1, 1.0, 2.0), 2),  # recorded in the other order
        ((2, 3.0, 4.0), (1, 1.0, 9.0), 2),  # the earlier one's answer came last: the older block loses
        ((1, 1.0, 9.0), (2, 3.0, 4.0), 2),  # and the other way round
        ((2, 1.0, 2.0), (1, 3.0, 4.0), 1),  # a block made earlier, taken again later (another scope's head)
    ],
)
def test_two_heads_of_one_root_and_binding_are_ordered_by_when_ctx_took_them(tmp_path, first, then, kept):
    for number, sent, at in (first, then):
        _record(str(tmp_path), V7.format(number), at, published_from=sent)
    assert _st.known_head(str(tmp_path), "r", binding="b") == V7.format(kept)


def test_overlapping_heads_without_a_time_in_their_id_go_by_their_answers(tmp_path):
    home, one, two = str(tmp_path), "b" * 8 + V7.format(1)[8:], "a" * 8 + V7.format(2)[8:]
    one, two = (head.replace("-7000-", "-4000-") for head in (one, two))
    _record(home, one, 5.0, published_from=1.0)
    _record(home, two, 4.0, published_from=2.0)
    assert _st.known_head(home, "r", binding="b") == one
    _record(home, two, 6.0, published_from=2.0)
    assert _st.known_head(home, "r", binding="b") == two


# -- a head is written under the lock only, and per root and binding (r4819817498, r4819817500) -----


def _held_lock(home):
    """The outcome file's lock, held by another writer (a process of its own holds it the same way)."""
    import fcntl

    path = home / "ctx_state" / _st.STATE_LOCK_FILE
    path.parent.mkdir(parents=True, exist_ok=True)
    handle = path.open("a+")
    fcntl.flock(handle, fcntl.LOCK_EX)
    return handle


def test_a_writer_that_does_not_get_the_lock_records_its_outcome_and_no_head(tmp_path, monkeypatch):
    """Another writer holds the lock past the wait. What it will write holds the heads it read before, so a
    head written meanwhile would be gone again after its checkpoint already relied on it. The outcome is
    kept; the checkpoint sees that its head is not recorded and returns its receipt."""
    home, h1, h2 = str(tmp_path), V7.format(1), V7.format(2)
    monkeypatch.setattr(_st, "STATE_LOCK_WAIT_S", 0.05)
    _record(home, h1, 2.0)
    with _held_lock(tmp_path):
        _record(home, h2, 4.0)
        _st.record_prompt_head(home, "r", h2, binding="b")
    assert _st.read_state(home)["last_checkpoint"]["head_id"] == h2
    assert _st.known_head(home, "r", binding="b") == h1
    assert _st.prompt_head(home, "r", binding="b") == ""
    _record(home, h2, 4.0)
    assert _st.known_head(home, "r", binding="b") == h2


def test_an_outcome_written_without_the_lock_puts_no_older_heads_back(tmp_path, monkeypatch):
    """Writer A has the lock. Writer B gave up waiting, has read the state, and writes its outcome after A
    recorded head H1: B's write leaves H1 in place."""
    home, h1, h2 = str(tmp_path), V7.format(1), V7.format(2)
    monkeypatch.setattr(_st, "STATE_LOCK_WAIT_S", 0.05)
    _record(home, h2, 2.0, root="other")
    arrived, go, pause = _pause_once("writer-b")
    real = _st._write_state

    def write(path, state):
        pause()
        real(path, state)

    monkeypatch.setattr(_st, "_write_state", write)
    with _held_lock(tmp_path):
        b, box = _run(lambda: _record(home, h2, 2.0, root="other"), name="writer-b")
        assert arrived.wait(WAIT_S)
    _record(home, h1, 4.0)
    go.set()
    _joined(b, box)
    assert _st.known_head(home, "r", binding="b") == h1, _st.read_state(home)


def test_a_late_outcome_of_one_binding_leaves_the_head_of_another_binding_of_its_root(world):
    """Checkpoint A of category ``archive-a`` has published its head and is held before it records it; the
    session is built again with ``archive-b`` and B publishes and records its own. A's late record takes
    nothing from B: each binding's prompt names its own head."""
    _fake, _host, home = world
    r4b._category(home, "archive-a")
    provider = _profile_session(home)
    binding_a = provider._pointer_binding()
    arrived, go = r3._outcome_barrier(provider)
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="a"), require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    r4b._rebuilt_for(provider, home, "archive-b")
    h2 = _checkpoint(provider, "b")
    binding_b = provider._pointer_binding()
    go.set()
    h1 = _joined(t1, box).split("`")[1]
    assert binding_a != binding_b and h1 != h2
    assert _st.known_head(str(home), "s-1", binding=binding_b) == h2 and h2 in provider.system_prompt_block()
    assert _st.known_head(str(home), "s-1", binding=binding_a) == h1


def _older_version_records(home, root, head, at, *, prompt=None):
    """What a process of 0.21.0 writes: one head per root and the prompt heads, in the outcome file, which it
    replaces with what it read there."""
    path = _st.status_path(home)
    path.parent.mkdir(parents=True, exist_ok=True)
    held = json.loads(path.read_text(encoding="utf-8")) if path.exists() else {}
    now = time.time()
    held.setdefault("heads", {})[root] = {"head_id": head, "binding": "b", "at": now, "published_at": at}
    if prompt:
        held.setdefault("prompt_heads", {})[root] = {"head_id": prompt, "binding": "b", "at": now}
    path.write_text(json.dumps({**held, "last_checkpoint": r4b._outcome(head)}), encoding="utf-8")


def _older_version_reads(home, root):
    return (json.loads(_st.status_path(home).read_text(encoding="utf-8")).get("heads") or {}).get(root, {})


def test_the_heads_of_an_older_version_are_named_until_a_later_one_is_recorded(tmp_path):
    """Up to 0.21.0 the heads stood in the outcome file, one per root."""
    home, old, new = str(tmp_path), V7.format(1), V7.format(2)
    for root in ("r", "s"):
        _older_version_records(home, root, old, 1.0, prompt=old)
    assert _st.known_head(home, "r", binding="b") == old == _st.prompt_head(home, "r", binding="b")
    _record(home, new, 3.0, binding="c")
    assert _st.known_head(home, "r", binding="b") == old and _st.known_head(home, "r", binding="c") == new
    _record(home, new, 3.0)
    assert _st.known_head(home, "r", binding="b") == new and _st.known_head(home, "s", binding="b") == old
    _st.record_prompt_head(home, "r", new, binding="b")
    assert _st.prompt_head(home, "r", binding="b") == new and _st.prompt_head(home, "s", binding="b") == old


def test_a_process_of_an_older_version_beside_this_one_keeps_its_heads_and_is_heard(tmp_path):
    """A gateway that has not restarted since the update writes and reads the outcome file. This version's
    records take nothing from it, and what it records later is named by this version too."""
    home = str(tmp_path)
    _older_version_records(home, "gateway", V7.format(1), 1.0)
    _st.record_prompt_head(home, "gateway", V7.format(1), binding="b")
    _record(home, V7.format(2), 2.0, root="cli")
    assert _older_version_reads(home, "gateway").get("head_id") == V7.format(1)
    _older_version_records(home, "gateway", V7.format(3), 3.0, prompt=V7.format(3))
    assert _st.known_head(home, "gateway", binding="b") == V7.format(3) == _st.prompt_head(home, "gateway", binding="b")
    assert _st.known_head(home, "cli", binding="b") == V7.format(2)
    _record(home, V7.format(4), 4.0, root="gateway")
    assert _st.known_head(home, "gateway", binding="b") == V7.format(4)


# -- the pointer of a profile whose key was moved to another scope ----------------------------------


def test_the_prompt_names_no_head_the_profile_s_new_key_cannot_read(world):
    """The profile's key is replaced by one of another scope: the head the old one published is not there.
    A key of the same scope (a rotation) keeps it."""
    fake, host, home = world
    head = _checkpoint(_profile_session(home))
    fake.add_key(secret="ctx_profile_rotated", tenant="t", home="t:main", allowed=(pc.A_K,))
    fake.add_key(secret="ctx_profile_moved", tenant="t", home="t:elsewhere", allowed=(pc.A_K,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY": "ctx_profile_rotated"})
    assert head in _profile_session(home).system_prompt_block()
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY": "ctx_profile_moved"})
    moved = _profile_session(home)
    assert head not in moved.system_prompt_block()
    assert _checkpoint(moved, "moved") in moved.system_prompt_block()


# -- a checkpoint of a replaced binding (r4819817497, independent review) ---------------------------


def test_a_checkpoint_of_a_replaced_binding_leaves_the_next_binding_s_compaction_marked(world):
    """Checkpoint A of group ops took its snapshot and waits for the grant's config read; the instance is
    built for group mods, whose checkpoint B completes. A goes on and is refused. The session end Hermes
    calls after B's compaction is still digested as that compaction, with B's manifest."""
    fake, host, home = world
    provider = r4a._ops(home)
    r4a._add_mods(fake, host)
    arrived, go = r4a._entry_barrier(None, provider, "grant")
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(12, tag="opsx")))
    assert arrived.wait(WAIT_S)
    r4a._reinit_mods(provider, home)
    messages = pc._messages(12, tag="modsx")
    provider.on_pre_compress(messages, require_checkpoint=True)
    manifest = provider._last_chain_receipt.manifest_id
    go.set()
    _joined(t1, box)
    provider.on_session_end(messages)
    pc._settle(provider)
    (digest,) = [
        b
        for b in fake.blocks.values()
        if b["type"] == "session-digest" and "modsx" in b["content"] and b["category"] == "agent-briefing"
    ]
    assert digest["metadata"].get("trigger") == "compaction" and digest["metadata"].get("manifest_id") == manifest


def _policy(home, **settings):
    (home / "ctx.json").write_text(json.dumps(settings), encoding="utf-8")


FACT = "We decided that the billing database moves to the new cluster on Friday after the restore drill passed."


@pytest.fixture
def two_policies(world, tmp_path):
    """Profile a stores its transcripts as ``credentials`` and the rest as ``personal``; profile b stores
    everything as ``public``, has a small budget and switches the checkpoint, the facts and the digests'
    threshold otherwise. A provider of a, its stores recorded, and the home of b."""
    _fake, _host, home = world
    other = tmp_path / "profiles" / "b"
    other.mkdir(parents=True)
    _policy(home, checkpoint_sensitivity="credentials", sensitivity_default="personal", checkpoint_budget_s=77)
    off = {"checkpoint_mode": "off", "checkpoint_chain": False, "auto_compress_extract": False}
    _policy(
        other,
        checkpoint_sensitivity="public",
        sensitivity_default="public",
        checkpoint_budget_s=5,
        digest_min_exchanges=1_000,
        **off,
    )
    provider = _profile_session(home)
    stored: list[dict] = []
    real = provider._client.store
    provider._client.store = lambda *args, **kwargs: stored.append(kwargs) or real(*args, **kwargs)
    return provider, other, stored


def test_a_checkpoint_keeps_the_write_policy_of_the_session_it_was_handed_under(two_policies, monkeypatch):
    """The checkpoint of a took its snapshot and waits for the grant's config read, before it reads any
    setting; the instance is built for profile b meanwhile. It goes on through a's client with a's mode,
    budget, sensitivity, chain and facts, tagged with a's profile."""
    provider, other, stored = two_policies
    budgets = []
    write = _cp.ChainWriter.write

    def recorded(self, *args, **kwargs):
        budgets.append(kwargs["budget_s"])
        return write(self, *args, **kwargs)

    monkeypatch.setattr(_cp.ChainWriter, "write", recorded)
    arrived, go = r4a._entry_barrier(None, provider, "grant")
    messages = [*pc._messages(tag="pol"), {"role": "assistant", "content": FACT}]
    t1, box = _run(lambda: provider.on_pre_compress(messages, require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    _init(provider, other, "s-2")
    go.set()
    assert "ctx checkpoint head:" in _joined(t1, box)
    assert budgets == [77.0]
    chain = [row for row in stored if row.get("type") == "checkpoint"]
    facts = [row for row in stored if row.get("type") != "checkpoint"]
    assert {row["sensitivity"] for row in chain} == {"credentials"}, "the transcript was stored as b stores its own"
    assert facts and {row["sensitivity"] for row in facts} == {"personal"}, "the facts policy of b was taken"
    profiles = {tag for row in stored for tag in row["tags"] if tag.startswith("profile:")}
    assert profiles == {"profile:members"}, profiles


def test_a_digest_keeps_the_policy_of_the_session_it_was_handed_under(two_policies):
    """The session end of a waits for the idle lock while the instance is built for b."""
    provider, other, stored = two_policies
    arrived, go, pause = _pause_once()
    real = provider._cancel_idle_timer
    provider._cancel_idle_timer = lambda *args, **kwargs: (pause(), real(*args, **kwargs))[1]
    t1, box = _run(lambda: provider.on_session_end(pc._messages(12, tag="dig")))
    assert arrived.wait(WAIT_S)
    _init(provider, other, "s-2")
    go.set()
    _joined(t1, box)
    pc._settle(provider)
    (digest,) = stored
    assert digest["sensitivity"] == "personal" and "profile:members" in digest["tags"], digest


def test_a_checkpoint_tells_its_own_session_why_it_failed(world, tmp_path):
    """The checkpoint of session s-1 fails after the instance was built for s-2: s-1's user is told, not
    s-2's."""
    fake, _host, home = world
    told: dict[str, list[str]] = {"s-1": [], "s-2": []}
    provider = _profile_session(home, warning_callback=told["s-1"].append)
    arrived, go = r4b._ready_writer_barrier(provider)
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="x"), require_checkpoint=False))
    assert arrived.wait(WAIT_S)
    _init(provider, home, "s-2", warning_callback=told["s-2"].append)
    real = fake._answer

    def answer(method, path, *rest):
        if path == "/api/store":
            return 403, {"success": False, "error": "Cannot write", "code": "scope_denied"}, None
        return real(method, path, *rest)

    fake._answer = answer
    go.set()
    _joined(t1, box)
    assert told["s-2"] == [], told
    assert len(told["s-1"]) == 1 and "ctx checkpoint failed" in told["s-1"][0], told


def test_the_reason_a_checkpoint_was_skipped_is_that_of_its_own_session(world):
    """s-1 has ``checkpoint_mode: off``; its checkpoint waits while the instance is built without it."""
    _fake, _host, home = world
    _policy(home, checkpoint_mode="off", auto_compress_extract=False)
    provider = _profile_session(home)
    arrived, go = r4a._entry_barrier(None, provider, "grant")
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="off")))
    assert arrived.wait(WAIT_S)
    _policy(home)
    _init(provider, home, "s-2")
    go.set()
    assert _joined(t1, box) == ""
    assert _st.read_state(str(home))["last_checkpoint"]["skipped"] == "checkpoint_mode: off"


def test_a_notice_of_the_running_chain_goes_to_the_session_it_runs_for(world):
    """The chain of s-1 publishes over a broken head and says so, after the instance was built for s-2."""
    fake, _host, home = world
    told: dict[str, list[str]] = {"s-1": [], "s-2": []}
    provider = _profile_session(home, warning_callback=told["s-1"].append)
    _checkpoint(provider, "earlier")
    _head_blocks(fake)[0]["metadata"].pop("latest_manifest_id")
    provider = _profile_session(home, warning_callback=told["s-1"].append)
    arrived, go = r4b._ready_writer_barrier(provider)
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="n"), require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    _init(provider, home, "s-2", warning_callback=told["s-2"].append)
    go.set()
    _joined(t1, box)
    assert told["s-2"] == [] and any("no valid latest_manifest_id" in text for text in told["s-1"]), told


# -- an answer without the narrowing's echo ends the group's binding at once (r4819817493) ----------


def _states(home):
    return [row["state"] for row in _st.read_access(str(home))]


def test_a_write_proof_without_the_echo_is_no_refusal_that_permits_the_store_client(world):
    """A group that reads nothing, writes ARCH and stores into its key's home was bound before (on its store
    client). Now the ``whoami`` of its write client comes back without the narrowing's echo: the group is
    off with that reason, nothing goes through the store client, and the status does not say ``bound``
    any more."""
    fake, host, home = world
    solo, arch = r3.SOLO, "t:d111-arch"
    fake.add_key(secret=r3.SOLO_KEY, tenant="t", home=solo, allowed=(arch,), write_scopes=(arch,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_SOLO": r3.SOLO_KEY})
    fields = {"key": "CTX_KEY_111_SOLO", "write": arch, "store": solo}
    before = r4a._ops(home, fields)
    assert before._active and before._group.read_client is None and _states(home)[0].startswith("bound")
    _nar.reset_proofs()
    real = fake._answer
    seen = []

    def answer(method, path, action, body, secret, read_values, write_values):
        narrowed = path == "/api/whoami" and bool(read_values)
        fake.echo_missing = narrowed and not seen
        seen.extend(["proof"] if narrowed else [])
        return real(method, path, action, body, secret, read_values, write_values)

    fake._answer = answer
    provider = r4a._ops(home, fields)
    assert not provider._active and len(seen) == 1, seen
    (state,) = _states(home)
    assert state.startswith("off: ") and "narrowing_lost" in state, state


def test_a_lost_echo_at_the_writers_own_proof_shows_in_the_status_at_once(world):
    """Group ops reads; its write client proves itself before the first write and gets an answer without
    the echo. Not ``bound; write client off`` until some later turn: the binding is off now."""
    fake, _host, home = world
    provider = r4a._ops(home)
    assert _states(home) == ["bound"]
    fake.echo_missing = True
    assert provider._ready_writer() is None
    fake.echo_missing = False
    (state,) = _states(home)
    assert state.startswith("off: narrowing_lost"), state


def test_a_lost_echo_of_a_replaced_binding_leaves_the_next_one_bound(world):
    fake, host, home = world
    provider = r4a._ops(home)
    ops = provider._group
    r4a._add_mods(fake, host)
    r4a._reinit_mods(provider, home)
    provider._group_lost_narrowing(ops)
    assert provider._active and not provider._access_off


# -- a status folder that cannot be listed ------------------------------------------------------------


def test_the_status_is_not_ok_while_the_access_folder_cannot_be_listed(tmp_path, capsys):
    """Whatever binding the folder holds may be off. No folder at all is a profile without groups."""
    home, ok = str(tmp_path), {"summary": "✓ Connected", "ok": True}
    assert _st.access_status(dict(ok), home) == ok
    folder = tmp_path / "ctx_state" / "access"
    folder.parent.mkdir(parents=True)
    folder.write_text("not a folder", encoding="utf-8")  # iterdir: NotADirectoryError, also for root
    status = _st.access_status(dict(ok), home)
    assert status["ok"] is False and "ctx_state/access" in status["access_unreadable"], status
    cli = ah.plugin_module(pc._PKG, "memory.access_cli")
    assert cli.run_access(["status"], hermes_home=home) == 0
    assert "ctx_state/access cannot be read" in capsys.readouterr().out


# -- a chain lives in one scope ----------------------------------------------------------------------


def _hashes(fake, scope):
    return {key for b in fake.blocks.values() if b["scope"] == scope for key in b["metadata"].get("fact_hashes") or []}


@pytest.mark.parametrize("earlier", [False, True], ids=["first-checkpoint", "own-chain-exists"])
def test_the_profile_connection_does_not_continue_the_chain_of_a_group_it_can_read(world, earlier):
    """The operator's key reads group ops' write scope. ops checkpoints session s-1; the operator resumes it
    on the profile's connection. The operator's chain is its own: no manifest and no fact key of ops in
    the operator's scope, and an own chain it had goes on."""
    fake, _host, home = world
    own = None
    if earlier:
        operator = _profile_session(home)
        _checkpoint(operator, "op1")
        own = operator._last_chain_receipt.manifest_id
    ops = r4a._ops(home)
    import test_access_review_r4e as r4e

    r4e._checkpoint(ops, r4e.A_FACT)
    ops_manifest = ops._last_chain_receipt.manifest_id
    operator = _profile_session(home)
    r4e._checkpoint(operator, r4e.B_FACT)
    receipt = operator._last_chain_receipt
    assert receipt.parent_manifest_id == own != ops_manifest
    assert not set(r4e._cfg.fact_keys(r4e.A_FACT)) & _hashes(fake, "t:main")


MAIN, OPS_SCOPE, MODS_SCOPE = "t:main", "t:d111-ops", "t:d111-mods"


def _access(group):
    return {"platform": "discord", "scope_id": "111", "group": group, "profile": "members"}


class _McpStore:
    """What the chain writer asks of a client over MCP: the store answers name no scope, ``get`` and the
    search rows do. As ctx, one block per title and scope."""

    def __init__(self, scope):
        self.scope, self.blocks, self.unreadable = scope, {}, ()

    def head(self, scope, manifest, group=None, digest="other", **metadata):
        title = _cp.head_title_for("s-1")
        meta = {"latest_manifest_id": manifest, "root_session_id": "s-1", "checkpoint_id": digest, **metadata}
        meta["ctx_plugin"] = {"access": _access(group)} if group else {}
        return self._keep(title, scope, meta)

    def _keep(self, title, scope, metadata):
        for block in self.blocks.values():
            if (block["title"], block["scope"]) == (title, scope):
                block["metadata"] = metadata
                return block["id"]
        block_id = f"019f7000-0000-7000-8000-{len(self.blocks) + 1:012d}"
        self.blocks[block_id] = {"id": block_id, "title": title, "scope": scope, "metadata": metadata}
        return block_id

    def search(self, *, text, timeout=None, **kwargs):
        rows = [{k: b[k] for k in ("id", "title", "scope")} for b in self.blocks.values() if b["title"] == text]
        return {"results": rows}

    def get_block(self, *, block_id, timeout=None, fields=None):
        block = self.blocks[block_id]
        if self.unreadable and block["title"].startswith(self.unreadable):
            raise pc._PKG.CtxApiError("connection error: reset by peer")
        return block

    def store(self, *, title, content, metadata, tags, timeout=None, **kwargs):
        return {"success": True, "id": self._keep(title, self.scope, metadata)}

    def write(self, access=None):
        writer = _cp.ChainWriter(client=self, access=access)
        return writer.write(pc._messages(), root_session_id="s-1", session_id="s-1")


@pytest.mark.parametrize("access", [None, _access("ops")], ids=["no-group", "a-group-on-the-profile-connection"])
@pytest.mark.parametrize(
    ("heads", "parent"),
    [
        ([(OPS_SCOPE, "ops")], None),  # a group's head in its own scope is none of this chain
        ([(MAIN, "ops")], 0),  # a group that writes where this connection writes: the head is replaced
        ([(OPS_SCOPE, "ops"), (MAIN, None)], 1),  # an own head beside it, whatever ctx lists first
        ([(MAIN, None), (OPS_SCOPE, "ops")], 0),
        ([(OPS_SCOPE, "ops"), (MAIN, "mods"), (MODS_SCOPE, "mods")], 1),
        ([(MAIN, None)], 0),
        ([], None),
    ],
)
def test_over_mcp_a_chain_continues_only_the_head_of_the_scope_it_is_written_to(access, heads, parent):
    """Over MCP the connection does not know its scope before a block is stored."""
    client = _McpStore(MAIN)
    for number, (scope, group) in enumerate(heads):
        client.head(scope, V7.format(number + 1), group, fact_hashes=[f"f{number}"])
    receipt = client.write(access)
    assert receipt.parent_manifest_id == (None if parent is None else V7.format(parent + 1))
    assert receipt.previous_fact_hashes == ([] if parent is None else [f"f{parent}"])
    assert receipt.lookup == ("none" if parent is None else "server")


def test_over_mcp_a_repeated_checkpoint_beside_a_group_s_head_is_not_its_own_parent():
    """The same transcript again: the manifest is written in place and keeps the parent it had."""
    client = _McpStore(MAIN)
    client.head(OPS_SCOPE, V7.format(1), "ops")
    first, again = client.write(), client.write()
    assert (again.manifest_id, again.parent_manifest_id) == (first.manifest_id, None)


def test_over_mcp_a_checkpoint_that_cannot_tell_its_own_head_publishes_none():
    """Which head is this chain's own cannot be told while the stored part does not read: the checkpoint
    fails, as when a head does not read, and the head keeps its manifest."""
    client = _McpStore(MAIN)
    own = client.head(MAIN, V7.format(1))
    client.head(OPS_SCOPE, V7.format(2), "ops")
    client.unreadable = "Compaction source part"
    with pytest.raises(pc.CtxCheckpointError, match="part read"):
        client.write()
    assert client.blocks[own]["metadata"]["latest_manifest_id"] == V7.format(1)


# -- one entry state per connection Hermes opens (the identity header) --------------------------------


@pytest.mark.parametrize(
    ("header", "own_header", "shared"),
    [
        ({"name": "X-Agent", "value_from": "profile"}, None, False),
        ({"name": "X-Agent", "value_from": "profile"}, {"x-agent": "fixed"}, True),
        ({"name": "X-Agent", "value": "one"}, None, True),
        (None, None, True),
    ],
)
def test_two_profiles_share_an_entry_s_state_exactly_when_hermes_lends_the_connection(
    monkeypatch, tmp_path, header, own_header, shared
):
    """Two profiles name the same MCP server entry. With ``identity_header: value_from: profile`` each opens
    its own connection (its breaker and its RPC lock), as Hermes' own digest of what a connection is
    opened with says; the plugin's state follows it."""
    import importlib

    entry = {"url": "https://ctx.example/mcp", "identity_header": header, "headers": own_header}
    entry = {key: value for key, value in entry.items() if value}
    monkeypatch.setattr(pc._PKG, "_effective_config", lambda: {"mcp_servers": {"ctx": entry}})
    digest = None
    for name in ("tools.mcp.handlers", "tools.mcp.registration", "tools.mcp_tool_registration"):
        try:
            digest = importlib.import_module(name)._adopter_identity_digest
            break
        except (ImportError, AttributeError):
            continue
    assert digest is not None, "this Hermes keeps _adopter_identity_digest elsewhere"
    keys, hermes = [], []
    for profile in ("a", "b"):
        home = tmp_path / "profiles" / profile
        home.mkdir(parents=True)
        monkeypatch.setattr("hermes_cli.profiles.get_active_profile_name", lambda profile=profile: profile)
        hermes.append(digest("ctx", entry))
        provider = pc.Provider(config={"transport": "mcp"}, dispatch=lambda *a, **k: "{}")
        provider._hermes_home = str(home)
        keys.append(provider._entry_key())
    assert None not in hermes and (hermes[0] == hermes[1]) is shared
    assert (keys[0] == keys[1]) is shared, keys


# -- the form of Hermes Desktop never touches a serving instance -------------------------------------


def test_hermes_loads_a_provider_of_its_own_for_every_form(_isolated_hermes_home):
    """``read_config_fields`` reads the section again into its instance. Hermes' form routes get theirs from
    ``load_memory_provider`` (``web_routers/memory_providers.py`` ``_provider_instance``), which builds a new
    one per call, so no serving instance changes its transport or server under a checkpoint."""
    from plugins.memory import load_memory_provider

    plugins = _isolated_hermes_home / "plugins"
    plugins.mkdir()
    (plugins / "ctx_checkpoint").symlink_to(ah.PLUGIN_DIR, target_is_directory=True)
    one, two = (load_memory_provider("ctx_checkpoint", register_skills=False) for _ in range(2))
    assert one is not None and two is not None and one is not two
    assert one._section is not two._section
