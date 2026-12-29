"""The fourth review round of the group binding (GottZ/ctx#596), binding and lease: each test builds the
interleaving one finding names — a checkpoint that waits on Hermes before it takes its snapshot, a retry
sent after another client of the binding lost its narrowing, a group that reads nothing whose write
client is refused, a turn of a replaced binding that arms the idle digest — and shows that nothing of
one binding is written, sent or armed through another.

The interleavings are made with event barriers at the named points, never by guessing with sleeps."""

from __future__ import annotations

import threading

import pytest
import test_access_pc_binding as pc
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-C")

world = pc.world  # the P-C world: fake ctx, host with the core PR's surface, a profile home
WAIT_S = 20.0  # a barrier that is not reached within this fails the test (no hang)
CtxCheckpointError = pc.CtxCheckpointError

A_MODS = "t:d111-mods"
MODS_KEY = "ctx_mods_r4a"
MODS_FIELDS = {"key": "CTX_KEY_111_MODS", "read": [pc.B_K], "write": A_MODS}


def _ops(home, fields=None):
    v5 = ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields or pc.OPS_FIELDS)
    return pc._provider(home, **v5)


def _add_mods(fake, host):
    """A second unrestricted group of server 111 with its own key, reading server B's knowledge."""
    fake.add_key(secret=MODS_KEY, tenant="t", home=A_MODS, allowed=(pc.B_K,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_MODS": MODS_KEY})


def _reinit_mods(provider, home, session="s-1"):
    provider.initialize(
        session,
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="mods", group_restricted=False, fields=MODS_FIELDS),
    )
    assert provider._active, provider._access_off


def _run(target, name="race-t1"):
    box: dict = {}

    def body():
        try:
            box["result"] = target()
        except BaseException as exc:  # reported to the test
            box["error"] = exc

    thread = threading.Thread(target=body, name=name, daemon=True)
    thread.start()
    return thread, box


def _joined(thread, box):
    thread.join(WAIT_S)
    assert not thread.is_alive(), "the first thread did not finish"
    if "error" in box:
        raise box["error"]
    return box.get("result")


def _pause_once(name="race-t1"):
    """(arrived, go, pause): ``pause()`` stops the first call on thread ``name`` until ``go``."""
    arrived, go = threading.Event(), threading.Event()

    def pause():
        if threading.current_thread().name == name and not arrived.is_set():
            arrived.set()
            assert go.wait(WAIT_S)

    return arrived, go, pause


def _blocks_with(fake, text: str, scope: str | None = None) -> list[str]:
    return [
        b["title"] for b in fake.blocks.values() if text in str(b["content"]) and (scope is None or b["scope"] == scope)
    ]


# -- a checkpoint takes its snapshot when it is handed the transcript (#4816707290) -----------------
# Before it writes, a checkpoint reads the operator's MCP grant (umbrella), Hermes' wait for a
# compaction and Hermes' checkpoint API (each loads Hermes' modules or config). A re-initialization
# for another group while one of them waits must never lend the transcript that group's client.

ENTRY_STEPS = ("grant", "host_wait", "host_api")


def _entry_barrier(monkeypatch, provider, step):
    """Stop thread ``race-t1``'s checkpoint in ``step``, one of the reads it makes before it writes.
    Returns (arrived, go)."""
    arrived, go, pause = _pause_once()
    if step == "grant":
        real_grant = provider._read_mcp_grant

        def grant():
            pause()
            return real_grant()

        provider._read_mcp_grant = grant
    elif step == "host_wait":

        def host_wait():
            pause()

        monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", host_wait, raising=False)
    else:
        real_probe = provider._probe_host_api

        def probe():
            pause()
            return real_probe()

        provider._probe_host_api = probe
    return arrived, go


@pytest.mark.parametrize("step", ENTRY_STEPS)
def test_a_checkpoint_writes_its_transcript_only_through_the_binding_it_was_handed_it_under(world, monkeypatch, step):
    """The ops checkpoint is handed the ops transcript and waits in ``step``; the instance is built again
    for group mods (no ambient access context: the trip wire has nothing to compare). The ops transcript
    must not go through the mods write client into the mods scope; the ops binding is gone, so the
    checkpoint stops."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = _entry_barrier(monkeypatch, provider, step)
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="o"), require_checkpoint=False))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    go.set()
    receipt = _joined(t1, box)
    pc._settle(provider)
    assert _blocks_with(fake, "o line", A_MODS) == [], "the ops transcript went into the mods scope"
    assert _blocks_with(fake, "o line") == [] and receipt == "", "the checkpoint of the replaced binding wrote on"


def test_a_required_checkpoint_whose_binding_was_replaced_while_it_waited_fails_and_writes_nothing(world, monkeypatch):
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = _entry_barrier(monkeypatch, provider, "host_wait")
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="o"), require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    go.set()
    with pytest.raises(CtxCheckpointError, match="the binding changed"):
        _joined(t1, box)
    pc._settle(provider)
    assert _blocks_with(fake, "o line") == [], "the required checkpoint wrote through the mods binding"


def test_a_checkpoint_that_waited_across_a_reinitialize_never_names_the_next_bindings_session_end_a_compaction(
    world, monkeypatch
):
    """The compaction a checkpoint announces (the session end Hermes calls after it is its segment) is
    the one of the binding it was handed the transcript under, never the binding built while it waited."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = _entry_barrier(monkeypatch, provider, "grant")
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="o"), require_checkpoint=False))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home, session="s-2")
    go.set()
    _joined(t1, box)
    provider.on_session_end(pc._messages(12, tag="mm"))
    pc._settle(provider)
    digests = [b for b in fake.blocks.values() if b["scope"] == A_MODS and "mm line" in str(b["content"])]
    assert digests, "the mods session's end digest is stored"
    assert [d["metadata"].get("trigger") for d in digests] == ["end"], [d["metadata"] for d in digests]


def test_a_session_end_digests_its_messages_only_through_the_binding_it_was_handed_them_under(world):
    """``on_session_end`` of group ops is handed the ops messages and waits for the idle lock before it
    takes its snapshot; the instance is built again for group mods meanwhile. The ops exchanges must not
    be digested through the mods write client."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go, pause = _pause_once()
    real_cancel = provider._cancel_idle_timer

    def cancel(*args, **kwargs):
        pause()
        return real_cancel(*args, **kwargs)

    provider._cancel_idle_timer = cancel
    t1, box = _run(lambda: provider.on_session_end(pc._messages(12, tag="opsx")))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    go.set()
    _joined(t1, box)
    pc._settle(provider)
    assert _blocks_with(fake, "opsx", A_MODS) == [], "the ops exchanges were digested into the mods scope"


# -- a request of a binding goes out only while no client of that binding lost its narrowing ------
# (#4816707278)

_client = ah.plugin_module(pc._PKG, "memory.client")


def _lost_read_client_while_a_write_waits(fake, provider, monkeypatch, write):
    """``write()`` starts a write of group ops through its write client; its store meets a 429 and waits
    to send again. Meanwhile the group's read client gets an answer without the narrowing's echo (a
    recall). Returns the pause's ``go`` once both happened."""
    arrived, go, pause = _pause_once("ctx-write")
    monkeypatch.setattr(_client, "_sleep", lambda seconds: pause())
    fake.reset_counters()
    fake.throttle["/api/store"] = 1
    write()
    assert arrived.wait(WAIT_S), "the write waits to send again"
    fake.echo_missing = True
    assert provider.prefetch("plans?") == ""
    fake.echo_missing = False
    assert provider._group.read_client.narrowing_lost and not provider._group.write_client.narrowing_lost
    return go


def test_a_write_retry_after_a_429_is_not_sent_once_another_client_of_its_binding_lost_its_narrowing(
    world, monkeypatch
):
    """The memory mirror of group ops waits to send its store again after a 429; the group's read client
    loses its narrowing meanwhile. The binding has lost its proof: the retry must not go out."""
    fake, _host, home = world
    provider = _ops(home)
    go = _lost_read_client_while_a_write_waits(
        fake, provider, monkeypatch, lambda: provider.on_memory_write("add", "memory", "a remembered fact rx")
    )
    worker = provider._write_thread
    go.set()
    worker.join(WAIT_S)
    assert not worker.is_alive(), "the mirror's worker has to end before its requests are counted"
    assert fake.count("/api/store") == 1, "the retry went out after the read client lost its narrowing"
    assert _blocks_with(fake, "remembered fact rx") == []


def test_a_call_through_a_client_of_a_binding_that_lost_its_narrowing_sends_nothing(world, monkeypatch):
    """A client a call took before another client of its binding lost its narrowing (here the mirror's
    write client, held across the loss) sends nothing more: neither a new call nor a proof."""
    fake, _host, home = world
    provider = _ops(home)
    writer = provider._group.write_client
    go = _lost_read_client_while_a_write_waits(
        fake, provider, monkeypatch, lambda: provider.on_memory_write("add", "memory", "a first fact")
    )
    go.set()
    pc._settle(provider)
    fake.reset_counters()
    with pytest.raises(_client.CtxApiError):
        writer.store(category="c", title="held", content="sent after the loss")
    assert fake.count() == 0, [(r.path, r.action) for r in fake.requests()]
    assert not provider._client_proven("write", writer, provider._group) and fake.count() == 0


def test_a_write_retry_after_a_429_goes_out_while_every_client_of_its_binding_has_its_narrowing(world, monkeypatch):
    """Guard: without a lost echo the group's write is sent again once after a 429, as before."""
    fake, _host, home = world
    provider = _ops(home)
    slept: list[float] = []
    monkeypatch.setattr(_client, "_sleep", slept.append)
    fake.reset_counters()
    fake.throttle["/api/store"] = 1
    provider.on_memory_write("add", "memory", "a remembered fact ok")
    pc._settle(provider)
    assert fake.count("/api/store") == 2 and slept == [_client.RATE_RETRY_WAIT_S]
    assert _blocks_with(fake, "remembered fact ok", pc.A_OPS)


# -- a group that reads nothing keeps its store client when its write client is refused ----------
# (#4816707283)

_st = ah.plugin_module(pc._PKG, "memory.status")
_nar = ah.plugin_module(pc._PKG, "memory.narrowing")
_prov = ah.plugin_module(pc._PKG, "memory.provider")
PRIV, ARCH = "t:d111-priv", "t:d111-arch"
ARCH_KEY = "ctx_arch_r4a"


def _archive_group(fake, host, **fields):
    """The fields of an unrestricted group without read whose key is homed in PRIV and reads and writes
    ARCH: its write scope ARCH is not the key's home (its write client fails E3), its store scope PRIV
    is, and with the home left out its read set is empty."""
    fake.add_key(secret=ARCH_KEY, tenant="t", home=PRIV, allowed=(ARCH,), write_scopes=(ARCH,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_ARCH": ARCH_KEY})
    return {"key": "CTX_KEY_111_ARCH", "write": ARCH, "store": PRIV, **fields}


def _status_row(home):
    (row,) = [r for r in _st.read_access(str(home)) if (r["platform"], r["scope_id"]) == ("discord", "111")]
    return row


def test_a_group_that_reads_nothing_keeps_its_store_client_when_ctx_refuses_its_write_client(world):
    """As for a group that reads: a refused write client turns capture off, and the group stays bound on
    the store client's own proof, with ``ctx_store`` into its store scope."""
    fake, host, home = world
    provider = _ops(home, _archive_group(fake, host))
    assert provider._active, provider._access_off
    group = provider._group
    assert group.read == () and group.read_client is None
    assert "E3" in group.refused.get("write", ""), group.refused
    assert "store" in group.proven and "write" not in group.proven
    assert [s["name"] for s in provider.get_tool_schemas()] == ["ctx_store"]
    row = _status_row(home)
    assert row["state"].startswith("bound; write client off: E3"), row
    assert "write client E3" in row["rules"], row
    out = provider.handle_tool_call("ctx_store", {"category": "c", "title": "stored note", "content": "x"})
    assert '"error"' not in out, out
    assert [b["scope"] for b in fake.blocks.values() if b["title"] == "stored note"] == [PRIV]
    with pytest.raises(CtxCheckpointError, match="write client"):
        provider.on_pre_compress(pc._messages(tag="w"), require_checkpoint=True)
    provider.on_memory_write("add", "memory", "a mirrored fact w")
    pc._settle(provider)
    assert _blocks_with(fake, "w line") == [] and _blocks_with(fake, "mirrored fact w") == [], "capture is off"


def test_a_group_that_reads_nothing_is_off_when_neither_its_write_nor_its_store_client_proves_itself(world):
    """The store scope is one the key may not write: its narrowing is refused too, and the group binds on
    no proof (both refusals named)."""
    fake, host, home = world
    provider = _ops(home, _archive_group(fake, host, store="t:d111-nowhere"))
    assert not provider._active
    assert provider._access_off.startswith("group binding refused"), provider._access_off
    assert "write client" in provider._access_off and "store client" in provider._access_off, provider._access_off
    assert provider.get_tool_schemas() == [] and provider.system_prompt_block() == ""


def test_a_write_client_proof_that_meets_a_server_failure_leaves_a_group_that_reads_nothing_pending(world, monkeypatch):
    """Guard: only a refusal of the write client moves the proof on to the store client. A 5xx of the write
    client's narrowed whoami keeps the group pending (asked again later, no client refused); the retry
    then meets the refusal and binds on the store client."""
    fake, host, home = world
    clock = [1000.0]
    monkeypatch.setattr(pc._PKG, "_monotonic", lambda: clock[0])
    fields = _archive_group(fake, host)
    _nar.reset_proofs()
    seen = {"whoami": 0}
    real = fake._answer

    def answer(method, path, action, body, secret, read_values, write_values):
        if path == "/api/whoami":
            seen["whoami"] += 1
            if seen["whoami"] == 2:  # the first is the key's unnarrowed one, the second the write client's
                return 500, {"success": False, "error": "internal error", "code": "internal"}, None
        return real(method, path, action, body, secret, read_values, write_values)

    monkeypatch.setattr(fake, "_answer", answer)
    provider = _ops(home, fields)
    group = provider._group
    assert provider._access_off == "" and not provider._active, provider._access_off
    assert "group" not in group.proven and group.refused == {}, (group.proven, group.refused)
    assert seen["whoami"] == 2, "the store client was asked after a server failure of the write client"
    _nar.reset_proofs()
    clock[0] += _prov.PROOF_RETRY_S + 1
    provider.queue_prefetch("plans?")
    pc._settle(provider)
    assert provider._active and "E3" in group.refused.get("write", "") and "store" in group.proven


# -- a call of a replaced binding leaves the idle digest of the next one alone (#4816707300) -------


def _paused_method(provider, name):
    """Stop the first call of ``provider.<name>`` on thread ``race-t1`` before it runs. Returns (arrived, go)."""
    arrived, go, pause = _pause_once()
    real = getattr(provider, name)

    def paused(*args, **kwargs):
        pause()
        return real(*args, **kwargs)

    setattr(provider, name, paused)
    return arrived, go


def _mods_turn_arms_its_idle_digest(provider, home):
    """Build the instance again for group mods and let a mods turn arm its idle digest; returns its timer."""
    _reinit_mods(provider, home)
    provider.sync_turn("q", "a", messages=pc._messages(12, tag="mm"))
    timer = provider._idle_timer
    assert timer is not None and timer.args[2] == provider._binding_generation, "the mods turn armed its idle digest"
    return timer


def _cancel_timers(*timers):
    for timer in timers:
        if timer is not None:
            timer.cancel()


def test_a_turn_of_a_replaced_binding_never_replaces_the_idle_digest_of_the_next(world):
    """``sync_turn`` of group ops passes its second gate and stops before it arms the idle digest; the
    instance is built again for group mods, and a mods turn arms its own. The ops turn must leave the mods
    timer in place: one the ops call put there would be thrown away when it fires (another generation)."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = _paused_method(provider, "_arm_idle_timer")
    t1, box = _run(lambda: provider.sync_turn("q", "a", messages=pc._messages(12, tag="opsx")))
    assert arrived.wait(WAIT_S)
    mods_timer = _mods_turn_arms_its_idle_digest(provider, home)
    go.set()
    try:
        _joined(t1, box)
        assert provider._idle_timer is mods_timer, "the ops turn replaced the mods binding's idle digest"
        assert not mods_timer.finished.is_set(), "the ops turn cancelled the mods binding's idle digest"
    finally:
        _cancel_timers(mods_timer, provider._idle_timer)


def test_a_session_end_of_a_replaced_binding_never_cancels_the_idle_digest_of_the_next(world):
    """``on_session_end`` of group ops took its snapshot and stops before it cancels the idle digest; the
    instance is built again for group mods, and a mods turn arms its own. The ops session end must leave
    the mods timer armed."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = _paused_method(provider, "_cancel_idle_timer")
    t1, box = _run(lambda: provider.on_session_end(pc._messages(12, tag="opsx")))
    assert arrived.wait(WAIT_S)
    mods_timer = _mods_turn_arms_its_idle_digest(provider, home)
    go.set()
    try:
        _joined(t1, box)
        assert provider._idle_timer is mods_timer and not mods_timer.finished.is_set(), "the ops end cancelled it"
    finally:
        _cancel_timers(mods_timer, provider._idle_timer)


class _PausingLock:
    """The idle lock, with the first acquisition on thread ``race-t1`` stopped before it waits for it."""

    def __init__(self, inner, pause):
        self._inner, self._pause = inner, pause

    def __enter__(self):
        self._pause()
        return self._inner.__enter__()

    def __exit__(self, *exc):
        return self._inner.__exit__(*exc)


def test_an_idle_digest_of_a_replaced_binding_that_fires_never_forgets_the_timer_of_the_next(world):
    """The ops idle digest fires and stops before it takes the idle lock; the instance is built again for
    group mods, and a mods turn arms its own. The fired ops timer must not clear the slot that now holds
    the mods timer (a re-initialization, session switch or session end could no longer cancel it)."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    provider.sync_turn("q", "a", messages=pc._messages(12, tag="opsx"))
    ops_timer = provider._idle_timer
    assert ops_timer is not None
    ops_timer.cancel()  # fired by hand below, on the barrier's thread
    arrived, go, pause = _pause_once()
    provider._idle_lock = _PausingLock(provider._idle_lock, pause)
    t1, box = _run(lambda: provider._on_idle(*ops_timer.args))
    assert arrived.wait(WAIT_S)
    mods_timer = _mods_turn_arms_its_idle_digest(provider, home)
    go.set()
    try:
        _joined(t1, box)
        assert provider._idle_timer is mods_timer, "the fired ops timer cleared the mods binding's timer"
    finally:
        _cancel_timers(mods_timer, provider._idle_timer)
