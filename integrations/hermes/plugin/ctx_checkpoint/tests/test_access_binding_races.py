"""The group binding under concurrency and failure (GottZ/ctx#596 review): every path that sends for
a group works on one snapshot of the binding the gate checked, and a stale snapshot sends nothing;
a governed session is served only once its markers are on disk; a proof that ran out of a short
caller budget is no answer for a caller with time left.

The interleavings are made with event barriers at the named points (a blocked call, a lock that
signals when a second thread has to wait for it), never by guessing with sleeps."""

from __future__ import annotations

import errno
import threading

import pytest
import test_access_pc_binding as pc
from fakes import access_host as ah
from fakes.ctx_server import digest

pytestmark = pytest.mark.access_cluster("P-C")

world = pc.world  # the P-C world: fake ctx, host with the core PR's surface, a profile home
_acc = ah.plugin_module(pc._PKG, "memory.access")
_nar = ah.plugin_module(pc._PKG, "memory.narrowing")
_client = ah.plugin_module(pc._PKG, "memory.client")

A_MODS = "t:d111-mods"
MODS_KEY = "ctx_mods_a"
MODS_FIELDS = {"key": "CTX_KEY_111_MODS", "read": [pc.B_K], "write": A_MODS}
WAIT_S = 20.0  # a barrier that is not reached within this fails the test (no hang)


def _add_mods(fake, host):
    """A second unrestricted group of server 111 with its own key, reading server B's knowledge."""
    fake.add_key(secret=MODS_KEY, tenant="t", home=A_MODS, allowed=(pc.B_K,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_MODS": MODS_KEY})


def _ops(home):
    return pc._provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=pc.OPS_FIELDS))


def _reinit_mods(provider, home):
    provider.initialize(
        "s-1",
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="mods", group_restricted=False, fields=MODS_FIELDS),
    )


def _run(target):
    """``target`` on a thread of its own; returns (thread, box) with the result or the error in ``box``."""
    box: dict = {}

    def body():
        try:
            box["result"] = target()
        except BaseException as exc:  # reported to the test
            box["error"] = exc

    thread = threading.Thread(target=body, name="race-t1", daemon=True)
    thread.start()
    return thread, box


def _joined(thread, box):
    thread.join(WAIT_S)
    assert not thread.is_alive(), "the first thread did not finish"
    if "error" in box:
        raise box["error"]
    return box.get("result")


class _SignallingLock:
    """A lock that sets ``waiting`` when a caller has to wait for it (another thread holds it)."""

    def __init__(self, inner, waiting: threading.Event) -> None:
        self._inner = inner
        self._waiting = waiting

    def acquire(self, blocking: bool = True, timeout: float = -1) -> bool:
        if self._inner.acquire(False):
            return True
        if not blocking:
            return False
        self._waiting.set()
        return self._inner.acquire(True, timeout)

    def release(self) -> None:
        self._inner.release()

    def __enter__(self):
        self.acquire()
        return self

    def __exit__(self, *exc) -> None:
        self.release()


# -- markers: a governed session is served only once its markers are on disk (#4815624943, #4815624958)


def _disk(monkeypatch, *, another_writer_first: bool = False) -> dict:
    """``ctx_state`` cannot be written (no space left) while ``state["full"]``; with
    ``another_writer_first`` another process writes the same markers just before our write fails."""
    state = {"full": True}
    real = _acc._write_markers

    def write(path, markers):
        if not state["full"]:
            return real(path, markers)
        if another_writer_first:
            real(path, markers)
        raise OSError(errno.ENOSPC, "No space left on device")

    monkeypatch.setattr(_acc, "_write_markers", write)
    return state


def test_a_governed_group_is_not_served_while_its_markers_cannot_be_written(world, monkeypatch):
    fake, _host, home = world
    disk = _disk(monkeypatch)
    provider = _ops(home)
    assert provider.prefetch("plans?") == "" and provider.get_tool_schemas() == []
    assert '"error"' in provider.handle_tool_call("ctx_query", {"text": "plans?"})
    assert fake.count() == 0 and _acc.read_markers(str(home)) == _acc.Markers(False, False)
    disk["full"] = False  # the next initialize tries again
    again = _ops(home)
    assert "alpha knowledge" in again.prefetch("plans?")
    assert _acc.read_markers(str(home)).governed_seen is True


def test_a_restricted_group_is_not_served_while_its_markers_cannot_be_written(world, monkeypatch):
    fake, _host, home = world
    pc._config(home, settings="    restricted_allow: [recall]\n")
    _disk(monkeypatch)
    provider = pc._member(home, {**pc.MEMBER_FIELDS, "recall": True})
    assert provider.prefetch("rules?") == "" and fake.count() == 0


def test_markers_another_writer_raised_meanwhile_count(world, monkeypatch):
    """Guard: our write fails, but a re-read finds the markers another process wrote just before."""
    _fake, _host, home = world
    _disk(monkeypatch, another_writer_first=True)
    assert "alpha knowledge" in _ops(home).prefetch("plans?")


def test_a_group_session_is_not_served_while_ctx_state_is_unreadable(world):
    """``ctx_state`` is a file: the markers can be neither written nor read back. For a decision that
    reads as both set (the guard below); for serving a group it is no marker on disk: off, nothing sent."""
    fake, _host, home = world
    (home / "ctx_state").write_text("not a directory\n", encoding="utf-8")
    provider = _ops(home)
    assert provider._decision.kind == "off", provider._decision
    assert provider._decision.reason.startswith("the access-group markers could not be written to ctx_state")
    assert provider.prefetch("plans?") == "" and provider.get_tool_schemas() == []
    assert fake.count() == 0


@pytest.mark.parametrize("platform", ["cli", "discord"])
def test_an_unreadable_ctx_state_keeps_a_session_without_a_group_off(world, monkeypatch, platform):
    """Guard: unreadable markers count as both set for every session without a group; under the default
    ``ungoverned: auto`` it stays off (row 6), as before."""
    fake, _host, home = world
    (home / "ctx_state").write_text("not a directory\n", encoding="utf-8")
    provider = pc.Provider(config={"transport": "rest", "memory": True})
    provider.initialize("s-1", hermes_home=str(home), platform=platform, agent_context="primary", **ah.v5_kwargs())
    decision = provider._decision
    assert (decision.kind, decision.reason) == ("off", "row 6: a restricted group ran in this profile")
    assert provider.prefetch("plans?") == "" and fake.count() == 0


@pytest.mark.parametrize("v8", [False, True], ids=["hermes-without-access-groups", "no-group-session"])
def test_a_full_disk_changes_nothing_without_access_groups(world, monkeypatch, v8):
    """Guard: with no access group in play no marker is needed; the profile's connection is 0.19.1's."""
    fake, _host, home = world
    ah.install(monkeypatch, v8=v8, secrets={"CTX_KEY": pc.PROFILE_KEY, "CTX_BASE_URL": fake.url})
    _disk(monkeypatch)
    provider = pc.Provider(config={"transport": "rest", "memory": True})
    kwargs = ah.v5_kwargs() if v8 else {}
    provider.initialize("s-1", hermes_home=str(home), platform="cli", agent_context="primary", **kwargs)
    text = provider.prefetch("plans?")
    assert "alpha knowledge" in text and "bravo knowledge" in text
    assert {r.key_digest for r in fake.requests()} == {digest(pc.PROFILE_KEY)}


# -- a proof that ran out of a short caller budget (#4815624953) ------------------------------------


def test_a_proof_that_ran_out_of_a_short_budget_is_no_answer_for_a_caller_with_time(fake_ctx):
    _nar.reset_proofs()
    fake_ctx.add_key(secret=pc.OPS_A_KEY, tenant="t", home=pc.A_OPS, allowed=(pc.A_K,))
    client = _client.CtxClient(fake_ctx.url, pc.OPS_A_KEY, narrowing=_nar.Narrowing(read=(pc.A_K,)))
    fake_ctx.latency["/api/whoami"] = 0.5
    with pytest.raises(_client.CtxApiError):
        _nar.whoami_raw(client, narrowed=True, budget_s=0.05)
    answer = _nar.whoami_raw(client, narrowed=True, budget_s=5.0)
    assert answer["narrowed"]["read"] == [pc.A_K]


def test_an_http_refusal_is_remembered_for_every_caller(fake_ctx):
    """Guard: a refusal the server answered is a state of the key, whatever the caller's budget."""
    _nar.reset_proofs()
    key = fake_ctx.add_key(secret=pc.OPS_A_KEY, tenant="t", home=pc.A_OPS, allowed=(pc.A_K,))
    client = _client.CtxClient(fake_ctx.url, pc.OPS_A_KEY, narrowing=_nar.Narrowing(read=(pc.A_K,)))
    key.active = False
    with pytest.raises(_client.CtxApiError):
        _nar.whoami_raw(client, narrowed=True, budget_s=0.5)
    key.active = True
    fake_ctx.reset_counters()
    with pytest.raises(_client.CtxApiError):
        _nar.whoami_raw(client, narrowed=True, budget_s=5.0)
    assert fake_ctx.count() == 0


# -- one snapshot of the binding per call (#4815624950, #4815624963, #4815624964, #4815624967) ------


def test_a_binding_published_while_it_is_turned_off_stays_off(world, monkeypatch):
    """The proof publishes the binding; a turn-off between its check and its publication must win."""
    fake, _host, home = world
    fake.throttle["/api/whoami"] = 4  # the first proof gets no answer: the binding stays pending
    provider = _ops(home)
    assert not provider._active and provider._group is not None
    fake.throttle.clear()
    _nar.reset_proofs()
    group = provider._group
    arrived = threading.Event()
    # Set when the turn-off has run, or when it has to wait for a lock the publication holds.
    turned_off_or_waiting = threading.Event()

    class _Proven(set):
        def add(self, item):
            if item == "group":
                arrived.set()
                assert turned_off_or_waiting.wait(WAIT_S)
            super().add(item)

    group.proven = _Proven(group.proven)
    for name in ("_off_lock", "_binding_lock"):
        if hasattr(provider, name):
            setattr(provider, name, _SignallingLock(getattr(provider, name), turned_off_or_waiting))
    t1, box = _run(lambda: provider._prove_group(group))
    assert arrived.wait(WAIT_S)

    def turn_off():
        provider._turn_off("trip wire: a turn of another group")
        turned_off_or_waiting.set()

    t2 = threading.Thread(target=turn_off, daemon=True)
    t2.start()
    _joined(t1, box)
    t2.join(WAIT_S)
    assert not t2.is_alive()
    assert provider._access_off and not provider._active and provider._client is None
    fake.reset_counters()
    assert provider.prefetch("plans?") == "" and fake.count() == 0


def test_a_store_proof_that_ends_after_a_turn_off_sends_nothing(world, monkeypatch):
    fake, _host, home = world
    fields = {**pc.OPS_FIELDS, "store": pc.A_K}
    provider = pc._provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields))
    arrived, go = threading.Event(), threading.Event()
    real = _nar.whoami_raw

    def whoami_raw(client, *, narrowed, budget_s):
        narrowing = getattr(client, "narrowing", None)
        if narrowed and narrowing is not None and narrowing.write == pc.A_K:  # the store client's proof
            arrived.set()
            assert go.wait(WAIT_S)
        return real(client, narrowed=narrowed, budget_s=budget_s)

    monkeypatch.setattr(_nar, "whoami_raw", whoami_raw)
    fake.reset_counters()
    t1, box = _run(lambda: provider.handle_tool_call("ctx_store", {"category": "c", "title": "t", "content": "x"}))
    assert arrived.wait(WAIT_S)
    provider._turn_off("narrowing_lost: an answer without the echo")
    go.set()
    result = _joined(t1, box)
    assert '"error"' in result
    assert fake.count("/api/store") == 0
    assert "store" not in provider._group.refused, "a proof the turn-off cut short is no refusal of the client"


def test_a_read_tool_never_answers_from_the_binding_a_reinitialize_put_in_place(world, monkeypatch):
    """A tool call passes the gate under group ops, the instance is built again for group mods: the
    call must not query with the mods binding (whose key reads server B) for the ops caller."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = threading.Event(), threading.Event()
    real = _acc.current_access

    def current_access():
        if threading.current_thread().name == "race-t1" and not arrived.is_set():
            arrived.set()
            assert go.wait(WAIT_S)
        return real()

    monkeypatch.setattr(_acc, "current_access", current_access)
    t1, box = _run(lambda: provider.handle_tool_call("ctx_search", {"query": "plans"}))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    assert provider._active, "mods is bound"
    fake.reset_counters()
    go.set()
    result = _joined(t1, box)
    assert "bravo knowledge" not in result and '"error"' in result
    assert fake.count("/api/search") == 0


def test_an_idle_digest_writes_only_through_the_binding_it_was_armed_under(world):
    """The idle timer passes its generation check under group ops, the instance is built again for
    group mods with the same session: the ops exchanges must not be stored through the mods writer."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    provider.sync_turn("q", "a", messages=pc._messages(12, tag="opsx"))
    timer = provider._idle_timer
    assert timer is not None, "the idle timer is armed"
    timer.cancel()
    arrived, go = threading.Event(), threading.Event()
    real = provider._digest_state

    def digest_state(root, *home):
        if not arrived.is_set():
            arrived.set()
            assert go.wait(WAIT_S)
        return real(root, *home)

    provider._digest_state = digest_state
    t1, box = _run(lambda: provider._on_idle(*timer.args))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    fake.reset_counters()
    go.set()
    _joined(t1, box)
    pc._settle(provider)
    assert fake.count("/api/store") == 0
    assert all(block["scope"] != A_MODS for block in fake.blocks.values())


def test_a_store_proof_answered_after_a_turn_off_counts_for_nothing(world, monkeypatch):
    """The whoami is sent and answered, the turn-off comes before the proof is entered: the store
    client stays unproven and nothing is stored."""
    fake, _host, home = world
    fields = {**pc.OPS_FIELDS, "store": pc.A_K}
    provider = pc._provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields))
    group = provider._group
    answered, go = threading.Event(), threading.Event()
    real = _nar.whoami_raw

    def whoami_raw(client, *, narrowed, budget_s):
        answer = real(client, narrowed=narrowed, budget_s=budget_s)
        narrowing = getattr(client, "narrowing", None)
        if narrowed and narrowing is not None and narrowing.write == pc.A_K:
            answered.set()
            assert go.wait(WAIT_S)
        return answer

    monkeypatch.setattr(_nar, "whoami_raw", whoami_raw)
    fake.reset_counters()
    t1, box = _run(lambda: provider.handle_tool_call("ctx_store", {"category": "c", "title": "t", "content": "x"}))
    assert answered.wait(WAIT_S)
    provider._turn_off("trip wire: a turn of another group")
    go.set()
    assert '"error"' in _joined(t1, box)
    assert "store" not in group.proven and fake.count("/api/store") == 0


def test_a_client_that_refused_itself_leaves_the_proof_store_alone(world):
    """A group client of a binding no longer current refuses before it sends; that refusal is the
    caller's and never answers the next binding's proof with the same key and narrowing."""
    fake, _host, home = world
    provider = _ops(home)
    stale = provider._group.read_client
    _nar.reset_proofs()
    provider.initialize(
        "s-2",
        hermes_home=str(home),
        platform="discord",
        **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=pc.OPS_FIELDS),
    )
    _nar.reset_proofs()
    with pytest.raises(_client.CtxApiError) as refused:
        _nar.whoami_raw(stale, narrowed=True, budget_s=3.0)
    assert refused.value.code == "binding_stale"
    fake.reset_counters()
    # A caller with less time than the refused one had: a remembered refusal would answer it.
    assert _nar.whoami_raw(provider._group.read_client, narrowed=True, budget_s=1.0)["narrowed"]["read"] == [pc.A_K]
    assert fake.count("/api/whoami") == 1


def test_a_trip_found_on_an_old_snapshot_never_turns_off_the_binding_built_since(world, monkeypatch):
    """A call of group ops runs in a turn of group mods: its gate finds the mismatch only after the
    instance was built again for mods — the old snapshot is refused, the mods binding stays."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = threading.Event(), threading.Event()
    real = _acc.current_access

    def current_access():
        if threading.current_thread().name == "race-t1" and not arrived.is_set():
            arrived.set()
            assert go.wait(WAIT_S)
        return real()

    monkeypatch.setattr(_acc, "current_access", current_access)
    mods_turn = ah.make_access(group="mods", profile="members", restricted=False, fields=MODS_FIELDS)

    def call_in_a_mods_turn():
        with ah.turn(mods_turn):
            return provider.handle_tool_call("ctx_search", {"query": "plans"})

    t1, box = _run(call_in_a_mods_turn)
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    go.set()
    assert '"error"' in _joined(t1, box)
    assert provider._active and not provider._access_off, "the mods binding stands"
    with ah.turn(mods_turn):
        assert "bravo knowledge" in provider.handle_tool_call("ctx_search", {"query": "plans"})


def test_a_checkpoint_records_its_head_under_the_binding_it_started_under(world, monkeypatch):
    """The instance is built again for group mods while an ops checkpoint ends: the ops head is never
    named to mods (whose read tools read its own chain)."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    status = ah.plugin_module(pc._PKG, "memory.status")
    arrived, go = threading.Event(), threading.Event()
    real = status.checkpoint_outcome

    def checkpoint_outcome(**kwargs):
        if not arrived.is_set():
            arrived.set()
            assert go.wait(WAIT_S)
        return real(**kwargs)

    monkeypatch.setattr(status, "checkpoint_outcome", checkpoint_outcome)
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="o"), require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    provider.initialize(
        "s-1",
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(
            scope_id="111", group="mods", group_restricted=False, fields={**MODS_FIELDS, "read": [pc.B_K, A_MODS]}
        ),
    )
    go.set()
    head = _joined(t1, box).split("`")[1]
    assert provider._active and head not in provider.system_prompt_block()


# -- every HTTP attempt of a group client checks its binding, not only the first (#4816055502) -----


def _end_binding(how, provider, home):
    if how == "turned-off":
        provider._turn_off("trip wire: a turn of another group")
    else:
        _reinit_mods(provider, home)
        assert provider._active, "mods is bound"


@pytest.mark.parametrize("how", ["turned-off", "replaced"])
@pytest.mark.parametrize(
    ("tool", "args", "path"),
    [
        ("ctx_search", {"query": "plans"}, "/api/search"),
        ("ctx_store", {"category": "c", "title": "t", "content": "x"}, "/api/store"),
    ],
    ids=["read", "store"],
)
def test_the_retry_after_a_429_is_not_sent_once_the_binding_ended_in_the_wait(
    world, monkeypatch, how, tool, args, path
):
    """``CtxClient`` sends a call again once after a 429 (or a write_conflict), after a wait. The binding
    ends in that wait (turned off, or replaced by a re-initialization): the second attempt is not sent."""
    fake, host, home = world
    _add_mods(fake, host)
    fields = {**pc.OPS_FIELDS, "store": pc.A_K}
    provider = pc._provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields))
    waiting, go = threading.Event(), threading.Event()

    def sleep(seconds):
        waiting.set()
        assert go.wait(WAIT_S)

    monkeypatch.setattr(_client, "_sleep", sleep)
    fake.reset_counters()
    fake.throttle[path] = 1
    t1, box = _run(lambda: provider.handle_tool_call(tool, args))
    assert waiting.wait(WAIT_S), "the client waits before its retry"
    _end_binding(how, provider, home)
    go.set()
    result = _joined(t1, box)
    assert '"error"' in result and "bravo knowledge" not in result
    assert fake.count(path) == 1, "only the attempt that met the 429"


def test_a_call_of_several_requests_sends_none_after_its_binding_ended(world, monkeypatch):
    """A call that sends more than one request (``query_types``: the type list, then the query; also the
    single-id ``get`` forms): the binding ends between them, the next request is not sent."""
    fake, _host, home = world
    provider = _ops(home)
    client = provider._group.read_client
    arrived, go = threading.Event(), threading.Event()
    sent: list[str] = []
    real = _client._urlopen

    def urlopen(req, *, timeout):
        sent.append(req.full_url)
        answer = real(req, timeout=timeout)
        if len(sent) == 1:
            arrived.set()
            assert go.wait(WAIT_S)
        return answer

    monkeypatch.setattr(_client, "_urlopen", urlopen)
    fake.reset_counters()
    t1, box = _run(lambda: client.query_types("plans", ["session-digest"], limit=3))
    assert arrived.wait(WAIT_S)
    provider._turn_off("trip wire: a turn of another group")
    go.set()
    with pytest.raises(_client.CtxApiError) as refused:
        _joined(t1, box)
    assert refused.value.code == "binding_stale"
    assert fake.count("/api/manage", "type-list") == 1 and fake.count("/api/query") == 0


def test_a_proof_whose_retry_the_turn_off_stopped_keeps_the_turn_off_reason(world, monkeypatch):
    """The group proof's ``whoami`` meets a 429; the binding is turned off in the wait, so the retry is
    not sent (``binding_stale``). That is no refusal of the proof by ctx: the reason stays the turn-off's."""
    fake, _host, home = world
    provider = _ops(home)
    group = provider._group
    _nar.reset_proofs()
    waiting, go = threading.Event(), threading.Event()

    def sleep(seconds):
        waiting.set()
        assert go.wait(WAIT_S)

    monkeypatch.setattr(_client, "_sleep", sleep)
    fake.reset_counters()
    fake.throttle["/api/whoami"] = 1
    t1, box = _run(lambda: provider._prove_group(group))
    assert waiting.wait(WAIT_S), "the proof's client waits before its retry"
    provider._turn_off("trip wire: a turn of another group")
    go.set()
    _joined(t1, box)
    assert provider._access_off == "trip wire: a turn of another group"
    assert fake.count("/api/whoami") == 1


def test_the_profile_connection_retries_after_a_429_as_before(world, monkeypatch):
    """Guard: a client without a binding (the profile's connection) is 0.19.1's: one retry after a 429."""
    fake, _host, home = world
    slept: list[float] = []
    monkeypatch.setattr(_client, "_sleep", slept.append)
    provider = pc._provider(home, platform="cli", **ah.v5_kwargs())
    assert provider._decision.kind == "profile" and provider._group is None
    fake.reset_counters()
    fake.throttle["/api/search"] = 1
    assert "alpha knowledge" in provider.handle_tool_call("ctx_search", {"query": "plans"})
    assert fake.count("/api/search") == 2 and slept == [_client.RATE_RETRY_WAIT_S]
