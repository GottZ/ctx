"""The third review round of the group binding (GottZ/ctx#596): each test builds the input or the
interleaving one finding names — a proof that judges a stale answer, a marker that is not explicitly
on disk, a cache entry used for a binding it did not come from, a writer that reports an older limit —
and shows that nothing is sent, served or planned on it.

The interleavings are made with event barriers at the named points, never by guessing with sleeps."""

from __future__ import annotations

import pytest
import test_access_pc_binding as pc
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-C")

world = pc.world  # the P-C world: fake ctx, host with the core PR's surface, a profile home
_nar = ah.plugin_module(pc._PKG, "memory.narrowing")

K, M = pc.A_K, pc.A_MEMBERS
WAIT_S = 20.0  # a barrier that is not reached within this fails the test (no hang)


# -- E2: a restricted proof needs scope_narrowing required in both answers (#4816373553) ----------


def _member_expect(**overrides):
    values = {
        "narrowing": _nar.Narrowing(read=(K,)),
        "strict": True,
        "tenant": "t",
        "label": pc.MEMBER_LABEL,
        "env_names": ("CTX_KEY_111_MEMBERS",),
        "platform_toolsets": ("web",),
        "scope_id": "111",
        "write": M,
    }
    values.update(overrides)
    return _nar.Expect(**values)


def test_a_restricted_proof_fails_when_the_narrowed_answer_reports_optional_narrowing(fake_ctx):
    """The two answers live in separate slots of the proof store: the unnarrowed one can still say
    ``required`` (remembered) while a fresh narrowed one already says ``optional`` (the key was changed).
    Both answers report the field; a restricted proof takes neither alone."""
    fake_ctx.add_key(
        secret=pc.MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=pc.MEMBER_LABEL
    )
    narrowed, key = fake_ctx.whoami_answer(pc.MEMBER_KEY, (K,), ""), fake_ctx.whoami_answer(pc.MEMBER_KEY)
    assert _nar.evaluate(narrowed, key, _member_expect()).ok, "guard: both answers say required"
    fresh = dict(narrowed, scope_narrowing="optional")
    verdict = _nar.evaluate(fresh, key, _member_expect())
    assert not verdict.ok and verdict.failed == ("E2",), verdict
    assert "scope_narrowing required" in verdict.detail["E2"]
    unrestricted = _member_expect(strict=False, tenant=None, label=None, env_names=(), platform_toolsets=(), write=None)
    assert _nar.evaluate(fresh, None, unrestricted).ok, "an unrestricted proof does not ask for the field"


# -- a 5xx with a code is a failure of the server, asked again, never a refusal (#4816373556) -------

_prov = ah.plugin_module(pc._PKG, "memory.provider")
_bb = ah.plugin_module(pc._PKG, "memory.base_blocks")


def _ops(home, fields=None):
    v5 = ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields or pc.OPS_FIELDS)
    return pc._provider(home, **v5)


def _server_error(monkeypatch, fake, route: str, times: int) -> dict:
    """The next ``times`` requests to ``route`` get ctx's answer to an internal failure: HTTP 500 with
    ``{"success": false, "code": "internal"}`` (go:errcode.go ``classInternal``)."""
    state = {"left": times}
    real = fake._answer

    def answer(method, path, action, body, secret, read_values, write_values):
        if path == route and state["left"] > 0:
            state["left"] -= 1
            return 500, {"success": False, "error": "internal error", "code": "internal"}, None
        return real(method, path, action, body, secret, read_values, write_values)

    monkeypatch.setattr(fake, "_answer", answer)
    return state


def test_a_group_proof_that_meets_a_coded_5xx_stays_pending_and_binds_once_the_server_answers(world, monkeypatch):
    fake, _host, home = world
    clock = [1000.0]
    monkeypatch.setattr(pc._PKG, "_monotonic", lambda: clock[0])
    _nar.reset_proofs()
    _server_error(monkeypatch, fake, "/api/whoami", 1)
    provider = _ops(home)
    assert provider._access_off == "", f"a server failure turned the group off: {provider._access_off}"
    assert provider._group is not None and "group" not in provider._group.proven
    _nar.reset_proofs()  # the failure the proof store keeps 15 s
    clock[0] += _prov.PROOF_RETRY_S + 1
    provider.queue_prefetch("plans?")
    pc._settle(provider)
    assert provider._active and "alpha knowledge" in provider.prefetch("plans?")


def test_a_store_client_proof_that_meets_a_coded_5xx_is_asked_again(world, monkeypatch):
    fake, _host, home = world
    clock = [1000.0]
    monkeypatch.setattr(pc._PKG, "_monotonic", lambda: clock[0])
    fields = {**pc.OPS_FIELDS, "store": K}
    provider = pc._provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields))
    assert provider._active
    _nar.reset_proofs()
    _server_error(monkeypatch, fake, "/api/whoami", 1)
    assert '"error"' in provider.handle_tool_call("ctx_store", {"category": "c", "title": "t", "content": "x"})
    assert "store" not in provider._group.refused, provider._group.refused
    _nar.reset_proofs()
    clock[0] += _prov.PROOF_RETRY_S + 1
    assert '"error"' not in provider.handle_tool_call("ctx_store", {"category": "c", "title": "t", "content": "x"})


def test_a_base_block_proof_that_meets_a_coded_5xx_is_unavailable_not_none(world, monkeypatch):
    """``None`` is kept by the core for the whole session; a failure of the server must leave it asking."""
    import asyncio

    fake, _host, _home = world
    _bb.reset_state()
    _nar.reset_proofs()
    block = fake.add_block(K, "House rules", "Be kind.")
    fields = {"ctx_checkpoint": {**pc.OPS_FIELDS, "base_blocks": [block]}}
    _server_error(monkeypatch, fake, "/api/whoami", 1)
    kwargs = ah.hook_kwargs(fields=fields, restricted=False, scope_id="111", group="ops")
    outcome = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    assert not outcome.answered and isinstance(outcome.error, _bb.BaseBlocksUnavailable), outcome
    _nar.reset_proofs()
    outcome = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    assert outcome.answered and "House rules" in outcome.result["prompt"], outcome
    _bb.reset_state()


# -- markers on disk: each marker a session needs is an explicit true in the file (#4816373536) -----

_acc = ah.plugin_module(pc._PKG, "memory.access")
NOT_EXPLICIT = {
    "empty-object": "{}",
    "malformed": "{not json",
    "not-an-object": "[]",
    "not-true": '{"restricted_seen": false, "governed_seen": "yes"}',
}


def _marker_file(home, text: str):
    path = home / _acc.MARKERS_FILE
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    return path


def _full_disk(monkeypatch) -> dict:
    state = {"full": True}
    real = _acc._write_markers

    def write(path, markers):
        if state["full"]:
            raise OSError(28, "No space left on device")
        return real(path, markers)

    monkeypatch.setattr(_acc, "_write_markers", write)
    return state


@pytest.mark.parametrize("text", NOT_EXPLICIT.values(), ids=NOT_EXPLICIT.keys())
def test_a_group_is_not_served_on_a_marker_file_without_an_explicit_true_it_cannot_write(world, monkeypatch, text):
    """Read for a decision, such a file counts as both markers set (the guard at the end); as proof that
    a governed session's marker is on disk it holds none, and the marker cannot be written."""
    fake, _host, home = world
    _marker_file(home, text)
    read = _acc.read_markers(str(home))
    assert read.governed_seen, "guard: a decision reads the governed marker as set"
    _full_disk(monkeypatch)
    provider = _ops(home)
    assert provider._decision.kind == "off", provider._decision
    assert provider.prefetch("plans?") == "" and fake.count() == 0
    assert _acc.read_markers(str(home)) == read, "the decisions' reading is unchanged"


@pytest.mark.parametrize("text", NOT_EXPLICIT.values(), ids=NOT_EXPLICIT.keys())
def test_a_marker_without_an_explicit_true_is_written_before_its_group_is_served(world, text):
    import json

    _fake, _host, home = world
    path = _marker_file(home, text)
    read = _acc.read_markers(str(home))
    assert "alpha knowledge" in _ops(home).prefetch("plans?")
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except ValueError:
        data = None
    # Raised over what a decision read: every marker it read as set stays set, now explicitly.
    explicit = (
        isinstance(data, dict)
        and data.get("governed_seen") is True
        and data.get("restricted_seen") is read.restricted_seen
    )
    assert explicit, f"the marker file was served without an explicit true: {path.read_text(encoding='utf-8')!r}"


def test_the_base_block_hook_gives_no_text_on_a_marker_file_without_an_explicit_true(world, monkeypatch):
    import asyncio

    fake, _host, _home = world
    _bb.reset_state()
    hook_home = ah_home()
    _marker_file(hook_home, "{}")
    _full_disk(monkeypatch)
    block = fake.add_block(K, "House rules", "Be kind.")
    fields = {"ctx_checkpoint": {**pc.OPS_FIELDS, "base_blocks": [block]}}
    kwargs = ah.hook_kwargs(fields=fields, restricted=False, scope_id="111", group="ops")
    fake.reset_counters()
    outcome = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    assert not outcome.answered and isinstance(outcome.error, _bb.BaseBlocksUnavailable), outcome
    assert fake.count() == 0
    _bb.reset_state()


# -- the hook's reuse of a markers check reads them back every call (#4816373540) -------------------


def test_a_reused_markers_check_gives_no_text_once_ctx_state_became_unreadable(world, monkeypatch):
    """The first call raises and confirms the markers; ``ctx_state`` then becomes unreadable (here: a
    file), within the check's reuse and the text's cache life: the hook's clock stands still across both
    calls, so the second call takes the reuse path however long the drain between them takes (#4816707298).
    The provider refuses such a session; the hook must not serve it from its cache either, and says the
    markers are why."""
    import asyncio
    import shutil

    fake, _host, _home = world
    _bb.reset_state()
    frozen = _bb._now()
    monkeypatch.setattr(_bb, "_now", lambda: frozen)
    block = fake.add_block(K, "House rules", "Be kind.")
    fields = {"ctx_checkpoint": {**pc.OPS_FIELDS, "base_blocks": [block]}}
    kwargs = ah.hook_kwargs(fields=fields, restricted=False, scope_id="111", group="ops")
    first = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    assert first.answered and "House rules" in first.result["prompt"], first
    if _bb._REPORTS is not None:  # the outcome file of the first call is written: ctx_state is ours now
        _bb._REPORTS.submit(lambda: None).result(WAIT_S)
    assert any(until > _bb._now() for until in _bb._MARKERS_HELD.values()), "guard: the check is reused"
    state = ah_home() / "ctx_state"
    shutil.rmtree(state)
    state.write_text("not a directory\n", encoding="utf-8")
    steps: list[str] = []  # the second call's marker steps, in order
    real_on_disk, real_held = _acc.markers_on_disk, _acc.markers_held

    def on_disk(home, needed):
        steps.append("read back")
        return real_on_disk(home, needed)

    def held(home, needed, **kwargs):
        steps.append("full check")
        return real_held(home, needed, **kwargs)

    monkeypatch.setattr(_acc, "markers_on_disk", on_disk)
    monkeypatch.setattr(_acc, "markers_held", held)
    fake.reset_counters()
    second = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    assert not second.answered and isinstance(second.error, _bb.BaseBlocksUnavailable), second
    assert "access-group markers" in str(second.error), f"not the markers' failure: {second.error}"
    assert steps[:2] == ["read back", "full check"], f"the reuse path was not taken first: {steps}"
    assert fake.count() == 0
    _bb.reset_state()


# -- a group without read reads the key's read set without its home scope and its write scope ------
# (#4816373544, #4816373559)

GH, GW, GO = "t:d111-gh", "t:d111-gw", "t:d111-go"
GH_KEY = "ctx_gh_key"
GH_FIELDS = {"key": "CTX_KEY_111_GH", "write": GW, "capture": False}


def _home_layout(fake, host):
    """A key homed in ``GH`` that also reads ``GW`` and ``GO``; a group of it names ``write: GW`` and no
    ``read`` (capture off: its write scope is not checked against the home)."""
    fake.add_key(secret=GH_KEY, tenant="t", home=GH, allowed=(GW, GO))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_GH": GH_KEY})
    return {
        "home": fake.add_block(GH, "home notes", "homed knowledge"),
        "write": fake.add_block(GW, "written notes", "written knowledge"),
        "other": fake.add_block(GO, "other notes", "other knowledge"),
    }


def test_a_group_without_read_never_reads_the_keys_home_scope(world):
    fake, host, home = world
    _home_layout(fake, host)
    provider = _ops(home, GH_FIELDS)
    assert provider._active, provider._access_off
    assert provider._group.read == (GO,), provider._group.read
    text = provider.prefetch("notes?")
    assert "other knowledge" in text
    assert "homed knowledge" not in text and "written knowledge" not in text


def test_the_base_block_hook_reads_no_block_of_the_keys_home_scope_for_a_group_without_read(world):
    """Guard (the hook's side of the same layout): its proof checks ``write`` against the key's home
    for every group that names one (E3), so a group whose ``write`` is not the home gets no text and no
    block is fetched; without ``write`` the home is the write scope and is left out of the read set."""
    import asyncio

    fake, host, _home = world
    _bb.reset_state()
    _nar.reset_proofs()
    ids = _home_layout(fake, host)
    fields = {"ctx_checkpoint": {**GH_FIELDS, "base_blocks": [ids["home"], ids["other"]]}}
    kwargs = ah.hook_kwargs(fields=fields, restricted=False, scope_id="111", group="ops")
    fake.reset_counters()
    outcome = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    assert outcome.answered and outcome.result is None, outcome
    assert fake.count("/api/manage", "get") == 0
    _bb.reset_state()
    without_write = {"ctx_checkpoint": {"key": GH_FIELDS["key"], "base_blocks": [ids["home"], ids["other"]]}}
    kwargs = ah.hook_kwargs(fields=without_write, restricted=False, scope_id="111", group="ops")
    outcome = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    assert outcome.answered and "other notes" in outcome.result["prompt"], outcome
    assert "home notes" not in outcome.result["prompt"]
    _bb.reset_state()


# -- a superseded base-block fetch never replaces the text of a newer one (#4816373547) -------------


def test_a_late_base_block_fetch_does_not_replace_the_text_of_the_fetch_that_superseded_it(world, monkeypatch):
    """Fetch A reads the block and stops before it publishes; its call's budget ends, so the next call
    for the same key fetches anew (B) and reads the edited block. When A goes on, its older text must
    not replace B's in the render cache."""
    import asyncio
    import threading

    fake, _host, _home = world
    _bb.reset_state()
    (ah_home() / "config.yaml").write_text("memory:\n  ctx_checkpoint:\n    base_timeout_s: 1\n", encoding="utf-8")
    block = fake.add_block(K, "House rules", "the old rules")
    fields = {"ctx_checkpoint": {**pc.OPS_FIELDS, "base_blocks": [block]}}
    kwargs = ah.hook_kwargs(fields=fields, restricted=False, scope_id="111", group="ops")
    rendered, go = threading.Event(), threading.Event()
    real = _bb.render

    def render(blocks, max_chars, *, redact=()):
        text = real(blocks, max_chars, redact=redact)
        if not rendered.is_set():  # fetch A: stop between reading the blocks and publishing them
            rendered.set()
            assert go.wait(WAIT_S)
        return text

    monkeypatch.setattr(_bb, "render", render)
    ended: list = []
    both_ended = threading.Event()
    real_done = _bb._done

    def done(key, future):
        real_done(key, future)
        ended.append(future)
        if len(ended) == 2:
            both_ended.set()

    monkeypatch.setattr(_bb, "_done", done)
    box: dict = {}
    first = threading.Thread(
        target=lambda: box.setdefault("a", asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))),
        daemon=True,
    )
    first.start()
    assert rendered.wait(WAIT_S)
    first.join(WAIT_S)  # A's call gives up at its budget; its fetch still waits in render
    assert not first.is_alive() and not box["a"].answered, box
    fake.blocks[block]["content"] = "the new rules"
    second = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    assert second.answered and "the new rules" in second.result["prompt"], second
    go.set()
    assert both_ended.wait(WAIT_S), "fetch A has ended (B ended before it)"
    fake.reset_counters()
    third = asyncio.run(ah.ainvoke_hook_callback(_bb.on_access_group_fields, **kwargs))
    assert third.answered and "the new rules" in third.result["prompt"], third
    assert fake.count("/api/manage", "get") == 0, "a cache hit"
    _bb.reset_state()


# -- a client that lost its narrowing sends no retry either (#4816373550) --------------------------

_client = ah.plugin_module(pc._PKG, "memory.client")


def test_the_retry_after_a_429_is_not_sent_once_another_call_of_the_client_lost_its_narrowing(world, monkeypatch):
    """Call A meets a 429 and waits to send again; call B of the same client gets an answer without the
    narrowing's echo (the client is off from then on). A's second attempt must not go out."""
    import threading

    fake, _host, _home = world
    client = _client.CtxClient(fake.url, pc.OPS_A_KEY, narrowing=_nar.Narrowing(read=(K,)))
    waiting, go = threading.Event(), threading.Event()

    def sleep(seconds):
        waiting.set()
        assert go.wait(WAIT_S)

    monkeypatch.setattr(_client, "_sleep", sleep)
    fake.reset_counters()
    fake.throttle["/api/search"] = 1
    box: dict = {}

    def call_a():
        try:
            box["result"] = client.search("plans")
        except _client.CtxApiError as exc:
            box["error"] = exc

    first = threading.Thread(target=call_a, daemon=True)
    first.start()
    assert waiting.wait(WAIT_S), "A waits before its retry"
    fake.echo_missing = True
    with pytest.raises(_client.CtxApiError) as lost:
        client.search("plans")
    assert lost.value.code == "narrowing_lost" and client.narrowing_lost
    fake.echo_missing = False
    go.set()
    first.join(WAIT_S)
    assert not first.is_alive()
    assert "result" not in box, f"A's retry was sent and answered: {box}"
    assert box["error"].code == "narrowing_lost"
    assert fake.count("/api/search") == 2, "A's first attempt and B's, no retry"


# -- a group that reads nothing is bound only on a narrowed proof of the client it writes with -----
# (#4816373564)

SOLO = "t:d111-solo"
SOLO_KEY = "ctx_solo_key"


def _solo(fake, host, home, **fields):
    """An unrestricted group whose key reads only its home scope and names no read or write: its read
    set is empty, so it has no read client."""
    fake.add_key(secret=SOLO_KEY, tenant="t", home=SOLO)
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_SOLO": SOLO_KEY})
    return _ops(home, {"key": "CTX_KEY_111_SOLO", **fields})


def test_a_group_that_reads_nothing_is_not_bound_on_a_server_without_narrowing(world):
    fake, host, home = world
    fake.without_c1 = True
    provider = _solo(fake, host, home)
    assert provider._group is None or provider._group.read_client is None
    assert not provider._active, "bound without any narrowed answer"
    assert provider.get_tool_schemas() == [] and provider.system_prompt_block() == ""
    assert provider._access_off.startswith("group binding refused"), provider._access_off


@pytest.mark.parametrize(("capture", "kind"), [(None, "write"), (False, "store")])
def test_a_group_that_reads_nothing_is_bound_on_the_proof_of_its_write_or_store_client(world, capture, kind):
    fake, host, home = world
    fields = {} if capture is None else {"capture": capture}
    provider = _solo(fake, host, home, **fields)
    assert provider._active and provider._group.read_client is None
    assert kind in provider._group.proven, "the client's own proof is the group's"
    assert [s["name"] for s in provider.get_tool_schemas()] == ["ctx_store"]


# -- one snapshot per call: caches and writers carry the binding they came from (#4816373569,
# #4816373573, #4816373577, #4816373521) -----------------------------------------------------------

A_MODS = "t:d111-mods"
MODS_KEY = "ctx_mods_a"
MODS_FIELDS = {"key": "CTX_KEY_111_MODS", "read": [pc.B_K], "write": A_MODS}


def _add_mods(fake, host):
    """A second unrestricted group of server 111 with its own key, reading server B's knowledge."""
    fake.add_key(secret=MODS_KEY, tenant="t", home=A_MODS, allowed=(pc.B_K,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_MODS": MODS_KEY})


def _reinit_mods(provider, home, session="s-1", fields=None):
    provider.initialize(
        session,
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="mods", group_restricted=False, fields=fields or MODS_FIELDS),
    )
    assert provider._active, provider._access_off


def _run(target, name="race-t1"):
    import threading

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


def _gate_barrier(monkeypatch):
    """Stop the first gate of thread ``race-t1`` right after it took its snapshot (in the trip-wire
    read of the turn's access group). Returns (arrived, go)."""
    import threading

    arrived, go = threading.Event(), threading.Event()
    real = _acc.current_access

    def current_access():
        if threading.current_thread().name == "race-t1" and not arrived.is_set():
            arrived.set()
            assert go.wait(WAIT_S)
        return real()

    monkeypatch.setattr(_acc, "current_access", current_access)
    return arrived, go


def test_a_recall_never_takes_the_warmed_text_of_the_binding_a_reinitialize_put_in_place(world, monkeypatch):
    """Group ops' recall passes its gate and stops before it reads the warm cache; the instance is
    built again for group mods, which warms the same question with its key (server B's knowledge).
    The ops call must not return the mods text."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = _gate_barrier(monkeypatch)
    t1, box = _run(lambda: provider.prefetch("plans?"))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    provider.queue_prefetch("plans?")
    pc._settle(provider)
    assert provider._prefetch_cache is not None and "bravo knowledge" in provider._prefetch_cache[1]
    go.set()
    text = _joined(t1, box)
    assert "bravo knowledge" not in text, "the ops call got the mods binding's recall"
    assert "bravo knowledge" in provider.prefetch("plans?"), "the mods binding keeps its own recall"


def _retry_barrier(provider):
    """Stop the proof retry of thread ``race-t1`` (between the gate and the call's work). Returns
    (arrived, go)."""
    import threading

    arrived, go = threading.Event(), threading.Event()
    real = provider._retry_group_proof

    def retry():
        if threading.current_thread().name == "race-t1" and not arrived.is_set():
            arrived.set()
            assert go.wait(WAIT_S)
        return real()

    provider._retry_group_proof = retry
    return arrived, go


def test_a_turn_counted_under_one_binding_never_arms_the_idle_digest_of_the_next(world):
    """``sync_turn`` of group ops passes its gate; while it asks a pending proof again, the instance is
    built again for group mods. The ops exchanges must not be digested through the mods writer (here:
    the idle digest it arms)."""
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = _retry_barrier(provider)
    t1, box = _run(lambda: provider.sync_turn("q", "a", messages=pc._messages(12, tag="opsx")))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    generation = provider._binding_generation
    go.set()
    _joined(t1, box)
    timer = provider._idle_timer
    if timer is not None:
        timer.cancel()
        assert timer.args[2] != generation, "the ops turn armed the mods binding's idle digest"
        fake.reset_counters()
        provider._on_idle(*timer.args)
        pc._settle(provider)
        assert fake.count("/api/store") == 0
    assert all("opsx" not in block["content"] for block in fake.blocks.values() if block["scope"] == A_MODS)


def test_a_warm_up_queued_under_one_binding_never_queries_through_the_next(world):
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = _retry_barrier(provider)
    t1, box = _run(lambda: provider.queue_prefetch("the ops question"))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    fake.reset_counters()
    go.set()
    _joined(t1, box)
    pc._settle(provider)
    assert fake.count("/api/query") == 0 and fake.count("/api/search") == 0, "the ops question went to mods"
    assert provider._prefetch_cache is None


_cp = ah.plugin_module(pc._PKG, "memory.checkpoint")


def _writer_barrier(monkeypatch):
    """Chain writers whose write limit, set by the provider after it built (and published) one, stops
    the first such set on thread ``race-t1``. Returns (arrived, go)."""
    import threading

    arrived, go = threading.Event(), threading.Event()

    class _StoppingWriter(_cp.ChainWriter):
        @property
        def rate_limit_write(self):
            return self.__dict__.get("_limit")

        @rate_limit_write.setter
        def rate_limit_write(self, value):
            again = "_limit" in self.__dict__  # the dataclass __init__ sets it first
            self.__dict__["_limit"] = value
            if again and threading.current_thread().name == "race-t1" and not arrived.is_set():
                arrived.set()
                assert go.wait(WAIT_S)

    monkeypatch.setattr(_prov, "ChainWriter", _StoppingWriter)
    return arrived, go


def _mods_blocks_with(fake, text: str) -> list[str]:
    return [b["title"] for b in fake.blocks.values() if b["scope"] == A_MODS and text in str(b["content"])]


def test_a_checkpoint_writes_only_through_the_chain_writer_it_built_for_its_binding(world, monkeypatch):
    """The ops checkpoint builds its writer and stops before it returns it; the instance is built again
    for group mods, whose checkpoint puts the mods writer in place. The ops transcript must not go
    through the mods writer into the mods scope."""
    fake, host, home = world
    _add_mods(fake, host)
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    provider = _ops(home)
    arrived, go = _writer_barrier(monkeypatch)
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="o"), require_checkpoint=False))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    assert provider.on_pre_compress(pc._messages(tag="m"), require_checkpoint=True), "mods checkpoints"
    mods_writer = provider._chain_writer
    go.set()
    _joined(t1, box)
    pc._settle(provider)
    assert _mods_blocks_with(fake, "o line") == [], "the ops transcript went into the mods scope"
    assert provider._chain_writer is mods_writer, "a stale call never puts its writer in place"


def _checkpoint(provider, tag):
    return provider.on_pre_compress(pc._messages(tag=tag), require_checkpoint=False)


def test_a_checkpoint_reports_its_write_limit_to_its_own_server_entry_only(world, monkeypatch):
    """The ops checkpoint (its key reports 40) stops after it built its writer; the instance is built
    again for group mods (another key, which reports 10). The ops run must not report its limit to
    the mods key's entry, whose windows would then plan 37 writes against a limit of 10.

    Each key has its own limit, as in ctx (the setting of its home scope): every proof reports its
    key's limit to that key's entry, so a limit changed for all keys between the two bindings would
    reach the mods entry through the mods proof itself. The ops write client's proof is the newest
    answer (its first); the mods binding built again takes its remembered proof, older than that, so
    a report of the ops run to the mods entry would be taken there."""
    fake, host, home = world
    _add_mods(fake, host)
    fake.keys[pc.OPS_A_KEY].rate_limit_write = 40
    fake.keys[MODS_KEY].rate_limit_write = 10
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    provider = _ops(home)
    _reinit_mods(provider, home)
    assert _checkpoint(provider, "m"), "mods checkpoints"
    mods_entry = _cp.entry_state(provider._entry_key())
    assert mods_entry.capped(97) == 7
    pc._settle(provider)
    provider.initialize(
        "s-1",
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=pc.OPS_FIELDS),
    )
    arrived, go = _writer_barrier(monkeypatch)
    t1, box = _run(lambda: _checkpoint(provider, "o"))
    assert arrived.wait(WAIT_S)
    asked = fake.count("/api/whoami")
    _reinit_mods(provider, home)
    assert fake.count("/api/whoami") == asked, "guard: the mods binding takes its remembered proof"
    go.set()
    _joined(t1, box)
    pc._settle(provider)
    assert mods_entry.capped(97) == 7, "another key's limit was reported to the mods entry"
    ops_entry = _cp.entry_state(("rest", fake.url, _sha(pc.OPS_A_KEY)))
    assert ops_entry is not mods_entry and ops_entry.capped(97) == 37, "the ops run reports the ops key's limit"


def test_a_writer_does_not_report_a_limit_older_than_the_one_its_entry_holds(world, monkeypatch):
    """Two sessions of one group key: the first proved its write client while the key's limit was 40,
    the second after it went down to 10. The first session's next checkpoint must not lift the entry's
    plan back to 37 writes a window."""
    fake, _host, home = world
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    clock = [1000.0]  # the chains' pacing clock: a wait for the next rate window passes at once

    def sleep(seconds):
        clock[0] += seconds

    monkeypatch.setattr(pc._PKG, "_monotonic", lambda: clock[0])
    monkeypatch.setattr(pc._PKG, "_sleep", sleep)
    fake.rate_limit_write = 40
    first = _ops(home)
    assert _checkpoint(first, "a")
    entry = _cp.entry_state(first._entry_key())
    assert entry.capped(97) == 37
    fake.rate_limit_write = 10
    _nar.reset_proofs()
    second = _ops(home)
    assert _checkpoint(second, "b")
    assert _cp.entry_state(second._entry_key()) is entry and entry.capped(97) == 7
    assert _checkpoint(first, "c")
    assert entry.capped(97) == 7, "a writer reported the older limit 40 over the newer 10"


_st = ah.plugin_module(pc._PKG, "memory.status")


def _outcome_barrier(provider):
    """Stop thread ``race-t1``'s checkpoint after it ended and before it records its outcome (the
    umbrella's ``_record_outcome``). Returns (arrived, go)."""
    import threading

    arrived, go = threading.Event(), threading.Event()
    real = provider._record_outcome

    def record_outcome(*args, **kwargs):
        if threading.current_thread().name == "race-t1" and not arrived.is_set():
            arrived.set()
            assert go.wait(WAIT_S)
        return real(*args, **kwargs)

    provider._record_outcome = record_outcome
    return arrived, go


@pytest.mark.parametrize("change", ["root", "home"])
def test_a_checkpoint_records_its_head_under_its_own_root_and_home(world, monkeypatch, tmp_path, change):
    """The ops checkpoint of session s-1 has written its head and stops before it records it; the
    instance is built again for session s-2 (``root``) or in another profile home (``home``), and that
    session checkpoints too. The first head is recorded under s-1 in the first home, the receipt the
    first call wrote, never the second call's."""
    _fake, _host, home = world
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    provider = _ops(home)
    binding = provider._pointer_binding()
    arrived, go = _outcome_barrier(provider)
    t1, box = _run(lambda: provider.on_pre_compress(pc._messages(tag="o"), require_checkpoint=True))
    assert arrived.wait(WAIT_S)
    other = home if change == "root" else tmp_path / "profiles" / "other"
    other.mkdir(parents=True, exist_ok=True)
    provider.initialize(
        "s-2",
        hermes_home=str(other),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=pc.OPS_FIELDS),
    )
    assert provider._active, provider._access_off
    second = provider.on_pre_compress(pc._messages(tag="n"), require_checkpoint=True).split("`")[1]
    go.set()
    first = _joined(t1, box).split("`")[1]
    assert first != second
    assert _st.known_head(str(home), "s-1", binding=binding) == first, _st.read_state(str(home)).get("heads")
    heads = _st.read_state(str(other)).get("heads") or {}
    assert {root: entry["head_id"] for root, entry in heads.items()}.get("s-2") == second, heads


# -- the sweep: the manifest cache belongs to one binding -----------------------------------------


def test_a_chain_written_under_one_binding_is_never_the_cached_parent_of_the_next(world, monkeypatch):
    """The ops chain is written and stops before the instance keeps its manifest in the process cache;
    the instance is built again for group mods in the same session (the cache is emptied: another
    binding). The ops manifest must not land in the cache the mods binding then reads: the first mods
    chain, whose head search finds none, would take it as its parent."""
    import threading

    fake, host, home = world
    _add_mods(fake, host)
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    provider = _ops(home)
    written, go = threading.Event(), threading.Event()
    ops: list = []

    class _PausingWriter(_cp.ChainWriter):
        def write(self, *args, **kwargs):
            receipt = super().write(*args, **kwargs)
            if threading.current_thread().name == "race-t1" and not written.is_set():
                ops.append(receipt.manifest_id)
                written.set()
                assert go.wait(WAIT_S)
            return receipt

    monkeypatch.setattr(_prov, "ChainWriter", _PausingWriter)
    t1, box = _run(lambda: _checkpoint(provider, "o"))
    assert written.wait(WAIT_S)
    ops_manifest = ops[0]
    _reinit_mods(provider, home, fields={**MODS_FIELDS, "read": [pc.B_K, A_MODS]})
    go.set()
    _joined(t1, box)
    assert ops_manifest not in provider._last_manifest_by_root.values(), provider._last_manifest_by_root
    assert _checkpoint(provider, "m")
    receipt = provider._last_chain_receipt
    assert receipt.parent_manifest_id != ops_manifest and receipt.lookup != "cache", receipt


def test_a_tool_store_carries_the_tags_of_the_binding_its_client_came_from(world, monkeypatch):
    """A ``ctx_store`` on the profile connection passes its gate; the instance is built again for
    group ops. The profile client stores as 0.19.1 did, but the block must not carry the ops group's
    ``server:``/``group:`` tags (the plugin's provenance of a group write)."""
    fake, _host, home = world
    provider = pc._provider(home, platform="cli", **ah.v5_kwargs())
    assert provider._decision.kind == "profile" and provider._group is None
    arrived, go = _gate_barrier(monkeypatch)
    args = {"category": "c", "title": "profile note", "content": "x"}
    t1, box = _run(lambda: provider.handle_tool_call("ctx_store", args))
    assert arrived.wait(WAIT_S)
    _ops(home)  # warm the proof store: the instance below binds ops at once
    provider.initialize(
        "s-1",
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=pc.OPS_FIELDS),
    )
    assert provider._active and provider._group is not None
    go.set()
    _joined(t1, box)
    stored = [b for b in fake.blocks.values() if b["title"] == "profile note"]
    assert stored and stored[0]["scope"] == "t:main", stored
    assert not [t for t in stored[0]["tags"] if t.startswith(("server:", "group:"))], stored[0]["tags"]


def test_a_compaction_of_one_binding_never_names_the_next_bindings_session_end_a_compaction(world, monkeypatch):
    """The ops session compacts; the instance is built again for group mods before Hermes ends that
    session. The mods session's end digest is no compaction segment of the ops chain."""
    fake, host, home = world
    _add_mods(fake, host)
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    provider = _ops(home)
    assert _checkpoint(provider, "o")
    _reinit_mods(provider, home, session="s-2")
    provider.on_session_end(pc._messages(12, tag="mm"))
    pc._settle(provider)
    digests = [b for b in fake.blocks.values() if b["scope"] == A_MODS and "mm line" in str(b["content"])]
    assert digests, "the mods session's end digest is stored"
    assert [d["metadata"].get("trigger") for d in digests] == ["end"], [d["metadata"] for d in digests]


def test_a_checkpoint_of_a_replaced_profile_connection_keeps_its_own_writer_and_limit(world, monkeypatch):
    """A checkpoint on the profile connection (its key reported 40) passes its gate; the instance is
    built again for group mods, which checkpoints. The profile client writes on as in 0.19.1 — its chain
    and head in the profile's home scope — with its own key's limit on its own entry and in its plan,
    and its writer never replaces the one the mods binding keeps."""
    import threading

    fake, host, home = world
    _add_mods(fake, host)
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    plans: list = []
    real_new_run = _cp.ChainWriter.new_run

    def new_run(self, **kwargs):
        run = real_new_run(self, **kwargs)
        plans.append((threading.current_thread().name, run.window_writes))
        return run

    monkeypatch.setattr(_cp.ChainWriter, "new_run", new_run)
    fake.rate_limit_write = 40
    provider = pc._provider(home, platform="cli", **ah.v5_kwargs())
    assert provider._decision.kind == "profile" and provider._group is None
    arrived, go = _gate_barrier(monkeypatch)
    t1, box = _run(lambda: _checkpoint(provider, "p"))
    assert arrived.wait(WAIT_S)
    fake.rate_limit_write = 10  # what the mods key's write client proof reads
    _reinit_mods(provider, home)
    assert _checkpoint(provider, "m")
    mods_writer = provider._chain_writer
    go.set()
    receipt = _joined(t1, box)
    assert receipt, "the resumed profile checkpoint wrote no chain"
    head = receipt.split("`")[1]
    assert head in fake.blocks and fake.blocks[head]["scope"] == "t:main", fake.blocks.get(head)
    assert provider._chain_writer is mods_writer, "a call of the replaced binding put its writer in place"
    profile_entry = _cp.entry_state(("rest", fake.url, _sha(pc.PROFILE_KEY)))
    assert profile_entry.capped(97) == 37, "the profile chain planned without its key's limit"
    assert [window for thread, window in plans if thread == "race-t1"] == [37], plans


def _sha(key: str) -> str:
    import hashlib

    return hashlib.sha256(key.encode("utf-8")).hexdigest()


def test_a_remembered_proof_answer_keeps_the_time_of_its_request_for_the_write_limit(world, monkeypatch):
    """A second session's write client proof takes the answer the proof store remembers from the
    first session's (limit 40); another writer of the key has seen 10 since. The remembered answer is
    older than that, so it must not lift the entry's plan."""
    import time

    fake, _host, home = world
    monkeypatch.setattr(pc._PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    fake.rate_limit_write = 40
    first = _ops(home)
    assert _checkpoint(first, "a")
    entry = _cp.entry_state(first._entry_key())
    assert entry.capped(97) == 37
    entry.report_write_limit(10, time.monotonic())  # another writer of the key saw 10 since
    second = _ops(home)
    assert _checkpoint(second, "b")
    assert entry.capped(97) == 7, "the remembered answer of 40 counted as a new one"


def test_a_recall_of_a_replaced_binding_leaves_the_recall_indicator_of_the_current_one(world, monkeypatch):
    fake, host, home = world
    _add_mods(fake, host)
    provider = _ops(home)
    arrived, go = _gate_barrier(monkeypatch)
    t1, box = _run(lambda: provider.prefetch("plans?"))
    assert arrived.wait(WAIT_S)
    _reinit_mods(provider, home)
    assert "bravo knowledge" in provider.prefetch("plans?")
    shown = provider.recall_status()
    assert shown is not None and shown.count >= 1
    go.set()
    assert _joined(t1, box) == ""
    assert provider.recall_status() == shown, "the ops call reset the mods turn's recall indicator"


def ah_home():
    """The serving profile's home the base-block hook reads (``get_hermes_home``: the test's HERMES_HOME)."""
    import os
    from pathlib import Path

    return Path(os.environ["HERMES_HOME"])
