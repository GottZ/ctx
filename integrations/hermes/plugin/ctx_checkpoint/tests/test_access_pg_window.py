"""P-G (design 02 §7.3, CC-7): the chain's writes per rate window follow the write limit the
server reports for the key (``whoami.rate_limit_write``). Red on S1: ``window_writes`` ignores it."""

from __future__ import annotations

import datetime as _dt
import json
import threading

import pytest
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-G")

_PKG = ah.load_plugin("ctx_checkpoint_access_pg")
cp = ah.plugin_module(_PKG, "memory.checkpoint")


def test_reported_limit_bounds_the_window():
    assert cp.window_writes(cp.MAX_PARTS_CEILING, 40) <= 40
    assert cp.window_writes(10, 40) == 12


@pytest.mark.s1_green
def test_server_without_the_field_keeps_todays_window():
    assert cp.window_writes(cp.MAX_PARTS_CEILING, None) == cp.MAX_PARTS_CEILING + 2
    assert cp.window_writes(10) == 12


@pytest.mark.s1_green
def test_reported_limit_over_100_never_raises_the_window():
    assert cp.window_writes(500, 1000) == min(500, cp.MAX_PARTS_CEILING) + 2
    assert cp.window_writes(cp.MAX_PARTS_CEILING, 101) == cp.MAX_PARTS_CEILING + 2


# -- S2: the window below a reported limit -----------------------------------------------------

# The window without a reported limit, as 0.19.1 computes it.
_TODAY = {max_parts: max(1, min(max_parts, cp.MAX_PARTS_CEILING)) + 2 for max_parts in (1, 3, 10, 80, 95, 96, 500)}


def test_the_headroom_is_what_todays_window_leaves_of_the_default_limit():
    """ctx's default write limit (query.rate_limit_write, go/internal/config/config.go:900) less the
    most a chain plans per window today: the writes a window leaves to the key's other writers."""
    assert cp.RATE_LIMIT_WRITE_DEFAULT == 100
    assert cp.RATE_WINDOW_HEADROOM == cp.RATE_LIMIT_WRITE_DEFAULT - (cp.MAX_PARTS_CEILING + 2) == 3
    assert cp.window_writes(cp.MAX_PARTS_CEILING, cp.RATE_LIMIT_WRITE_DEFAULT) == cp.MAX_PARTS_CEILING + 2


def test_a_reported_limit_of_40_keeps_the_chain_below_it_with_the_headroom():
    assert cp.window_writes(cp.MAX_PARTS_CEILING, 40) == 37
    assert cp.window_writes(cp.DEFAULT_MAX_PARTS, 40) == 37
    assert cp.window_writes(35, 40) == 37
    assert cp.window_writes(34, 40) == 36


@pytest.mark.parametrize("limit", [1, 2, 3, 4])
def test_a_limit_with_no_room_beyond_the_headroom_leaves_one_write_per_window(limit):
    """A chain cannot plan fewer than one write per window (it would never end); one write never
    exceeds a positive limit."""
    assert cp.window_writes(cp.MAX_PARTS_CEILING, limit) == 1


def test_no_reported_limit_gets_a_window_over_it_or_over_todays():
    for max_parts, today in _TODAY.items():
        for limit in range(1, 301):
            window = cp.window_writes(max_parts, limit)
            assert 1 <= window <= today, (max_parts, limit, window)
            assert window <= limit, (max_parts, limit, window)
            if limit > cp.RATE_WINDOW_HEADROOM:
                assert window <= limit - cp.RATE_WINDOW_HEADROOM, (max_parts, limit, window)
            if limit >= cp.RATE_LIMIT_WRITE_DEFAULT:
                assert window == today, (max_parts, limit, window)


@pytest.mark.s1_green
@pytest.mark.parametrize("reported", [None, 0, -1, -100, True, False, "40", 40.0, 40.5, [40], {"limit": 40}])
def test_a_limit_that_is_absent_unlimited_or_not_an_int_leaves_todays_window(reported):
    """ctx answers 0 for an unlimited key (store.WriteBudget, stage gates: ``<= 0`` = off); a bool is
    no limit even though Python counts it as an int; any other form is not a reported limit."""
    for max_parts, today in _TODAY.items():
        assert cp.window_writes(max_parts, reported) == today, (max_parts, reported)


def test_the_writer_plans_its_runs_with_the_reported_limit():
    writer = cp.ChainWriter(client=None, rate_limit_write=40)
    run = writer.new_run(started=0.0, deadline=20.0, budget_s=20.0, planned_writes=82)
    assert run.window_writes == 37
    assert run.planned_windows == 3
    for writer in (cp.ChainWriter(client=None), cp.ChainWriter(client=None, rate_limit_write=0)):
        run = writer.new_run(started=0.0, deadline=20.0, budget_s=20.0, planned_writes=82)
        assert run.window_writes == cp.DEFAULT_MAX_PARTS + 2


# -- S2: the real chain write path (provider → ChainWriter → server entry) ----------------------

_CALL_LATENCY_S = 0.05
_STORE_ANSWERS = json.loads((ah.PLUGIN_DIR / "memory" / "tests" / "mcp_answers.json").read_text(encoding="utf-8"))[
    "store"
]


class _Clock:
    def __init__(self) -> None:
        self.now = 1_000.0
        self.slept: list[float] = []


class _CtxDouble:
    """One ctx MCP server behind Hermes' dispatch (as ``tests/test_paced_idempotent_chain.py``):
    ctx's write limit per key over a sliding 60 s window (``count >= limit`` refuses,
    ``go/internal/handler/stage_gates.go``), an identical store books nothing, one call at a time."""

    def __init__(self, clock: _Clock, *, write_limit: int) -> None:
        self.clock = clock
        self.write_limit = write_limit
        self.rpc_lock = threading.Lock()
        self.blocks: dict[tuple[str, str], dict] = {}
        self.window: list[float] = []
        self.booked: list[float] = []  # every booking, never pruned
        self.counter = 0
        self.refused = 0
        self.calls: list[str] = []  # every call as the JSON text of its tool and arguments

    def dispatch(self, name: str, args: dict, **_kwargs) -> str:
        with self.rpc_lock:
            self.clock.now += _CALL_LATENCY_S
            tool = name.rsplit("__", 1)[-1]
            self.calls.append(json.dumps([tool, args], ensure_ascii=False))
            answer = getattr(self, f"_{tool}")(args)
        if "error" in answer:
            return json.dumps({"error": answer["error"]})
        return json.dumps({"result": answer["result"]})

    def _store(self, args: dict) -> dict:
        key = (args["category"], args["title"])
        incoming = {"content": args["content"], "tags": list(args.get("tags") or []), "type": args.get("type")}
        metadata = dict(args.get("metadata") or {})
        stored = self.blocks.get(key)
        if stored is not None and all(stored[k] == v for k, v in incoming.items()) and stored["metadata"] == metadata:
            return {"result": _STORE_ANSWERS["no_change"].format(title=args["title"], id=stored["id"], category=key[0])}
        self.window = [t for t in self.window if t > self.clock.now - 60.0]
        if len(self.window) >= self.write_limit:
            self.refused += 1
            return {"error": f"Rate limit exceeded: max {self.write_limit} writes per 60 seconds"}
        self.window.append(self.clock.now)
        self.booked.append(self.clock.now)
        if stored is None:
            self.counter += 1
            stored = self.blocks[key] = {"id": f"019f7000-0000-7000-8000-{self.counter:012d}"}
        stored.update(incoming, metadata=metadata, title=args["title"], category=args["category"])
        return {
            "result": _STORE_ANSWERS["stored"].format(title=args["title"], id=stored["id"], category=args["category"])
        }

    def _search(self, args: dict) -> dict:
        tags = set(args.get("tags") or [])
        rows = [
            {"id": b["id"], "title": b["title"], "category": b["category"], "type": "checkpoint", "untrusted": True}
            for b in self.blocks.values()
            if args.get("title", b["title"]) == b["title"]
            and args.get("query", "") in b["title"]
            and tags <= set(b["tags"])
        ]
        return {"result": json.dumps(rows[: int(args.get("limit") or 10)])}

    def _get(self, args: dict) -> dict:
        for b in self.blocks.values():
            if b["id"] == args["id"]:
                return {"result": json.dumps({k: b[k] for k in ("id", "title", "category", "content", "metadata")})}
        return {"error": f"block not found: {args['id']}"}

    def parts(self) -> list[dict]:
        return [b for b in self.blocks.values() if " part " in b["title"]]

    def busiest_window(self) -> int:
        """Most writes ctx booked inside any 60 s window."""
        return max((sum(1 for t in self.booked if start - 60.0 < t <= start) for start in self.booked), default=0)


class _FrozenDatetime(_dt.datetime):
    """The chain stamps its head with the wall clock; two runs compare byte for byte only without it."""

    @classmethod
    def now(cls, tz=None):
        return cls(2026, 12, 6, 12, 0, 0, tzinfo=tz)


def _transcript(n_messages: int, tag: str = "m") -> list[dict]:
    return [
        {"role": "user" if i % 2 == 0 else "assistant", "content": f"{tag}{i:04d} " + "w" * 900}
        for i in range(n_messages)
    ]


def _server(monkeypatch, *, write_limit: int) -> tuple[_CtxDouble, _Clock]:
    """A fresh process (no server entry state yet) and one ctx double on a fake clock."""
    cp.reset_entry_states()
    clock = _Clock()

    def sleep(seconds: float) -> None:
        clock.slept.append(seconds)
        clock.now += seconds

    monkeypatch.setattr(_PKG, "_monotonic", lambda: clock.now)
    monkeypatch.setattr(_PKG, "_sleep", sleep)
    monkeypatch.setattr(cp, "datetime", _FrozenDatetime)
    return _CtxDouble(clock, write_limit=write_limit), clock


def _checkpoint(
    server: _CtxDouble, session: str, reported, messages: int, notices: list[str], *, tag: str = "m", **config
):
    """One checkpoint of ``messages`` one-part messages through an umbrella provider of the double's
    key, its chain writer bound to the limit the server reported (``ChainWriter.rate_limit_write``,
    set by the group binding; None: a writer that knows none). Returns the provider and the error."""
    provider = _PKG.CtxCheckpointMemoryProvider(config={"chunk_chars": 1_000, **config}, dispatch=server.dispatch)
    provider.initialize(session, platform="cli", warning_callback=notices.append)
    chain = provider._chain

    def bound_chain(*args, **kwargs):
        # The binding sets the limit on the writer each checkpoint uses; so does the test, whatever
        # builds or rebinds the writer in between (the checkpoint passes its snapshot's client).
        writer = chain(*args, **kwargs)
        writer.rate_limit_write = reported
        return writer

    provider._chain = bound_chain
    try:
        provider.on_pre_compress(_transcript(messages, tag), require_checkpoint=True)
    except _PKG.CtxCheckpointError as exc:
        return provider, exc
    return provider, None


def _chain_against(monkeypatch, *, write_limit: int, reported, messages: int, **config) -> tuple:
    """One checkpoint in a fresh process. Returns the server double, the waits, the notices and the
    error (or None)."""
    server, clock = _server(monkeypatch, write_limit=write_limit)
    notices: list[str] = []
    _, error = _checkpoint(server, "session-pg", reported, messages, notices, **config)
    return server, clock.slept, notices, error


@pytest.mark.parametrize(("limit", "messages"), [(40, 60), (10, 12)])
def test_a_chain_bound_to_a_reported_limit_stays_below_it_in_every_window(monkeypatch, limit, messages):
    """Server reports 40 (a tenant's overlay below the default): the chain used to plan up to 97
    writes a window, ran into ctx's refusals — error answers Hermes' breaker counts — and stopped
    after two in a row. Bound to the limit it is paced below it and never refused."""
    server, slept, notices, error = _chain_against(monkeypatch, write_limit=limit, reported=limit, messages=messages)
    assert server.refused == 0, f"ctx refused {server.refused} write(s) of the chain"
    assert error is None, error
    assert len(server.parts()) == messages
    planned = limit - cp.RATE_WINDOW_HEADROOM
    assert server.busiest_window() <= planned < limit
    assert slept, "the chain did not wait for the next window"
    assert notices and f"{planned} per minute" in notices[0], notices


@pytest.mark.s1_green
@pytest.mark.parametrize("reported", [0, -1, 100, 101, 1_000, True, False, "40", 40.0])
def test_a_chain_without_a_tighter_reported_limit_writes_byte_for_byte_as_without_the_field(monkeypatch, reported):
    """Server without the field (None), an unlimited key (0), a limit at or over the default, or a
    value that is not a limit: the same calls with the same arguments and the same waits as 0.19.1."""
    config = {"max_parts": cp.MAX_PARTS_CEILING}
    base, base_slept, base_notices, base_error = _chain_against(
        monkeypatch, write_limit=1_000, reported=None, messages=120, **config
    )
    assert base_error is None and base_slept and len(base.parts()) == 120
    server, slept, notices, error = _chain_against(
        monkeypatch, write_limit=1_000, reported=reported, messages=120, **config
    )
    assert error is None, error
    assert server.calls == base.calls
    assert server.booked == base.booked
    assert slept == base_slept
    assert notices == base_notices


# -- S2: the limit is the key's, so it is the server entry's ----------------------------------
# ctx counts writes per key; every writer of the process with that key shares one server entry
# (``memory/provider.py`` ``_entry_key``). A writer that knows no limit (the profile's own connection
# on the same key, a writer built anew) and a run that started before the report must not plan the
# entry past the limit another writer of the key reported (fresh review, B-1).


def _writes_admitted(state, window: int) -> int:
    """Writes the entry admits one after the other at one moment, each booked, for a run that
    planned ``window`` writes a window."""
    admitted = 0
    while (ticket := state.admit(write=True, window_writes=window, now=0.0).ticket) is not None:
        state.release(ticket, error=False, booked=True, now=0.0)
        admitted += 1
    return admitted


def test_an_entry_keeps_every_window_below_the_limit_last_reported_for_its_key():
    reported = cp.EntryState()
    reported.report_write_limit(40)
    assert _writes_admitted(reported, cp.MAX_PARTS_CEILING + 2) == 37
    assert _writes_admitted(cp.EntryState(), cp.MAX_PARTS_CEILING + 2) == cp.MAX_PARTS_CEILING + 2

    # A run that registers behind one planned with 0.19.1's window counts that one's slots below the limit.
    state = cp.EntryState()
    state.report_write_limit(40)
    state.register(100, lambda: 30.0, now=0.0, window_writes=cp.MAX_PARTS_CEILING + 2)
    _, ahead = state.register(5, lambda: 1_000.0, now=0.0, window_writes=cp.MAX_PARTS_CEILING + 2)
    assert ahead == 37


def test_the_latest_report_of_a_key_holds_and_a_value_that_is_no_int_changes_nothing():
    state = cp.EntryState()
    state.report_write_limit(40)
    for no_report in (None, True, False, "100", 100.0):
        state.report_write_limit(no_report)
        assert state.capped(97) == 37, no_report
    state.report_write_limit(1_000)  # the tenant's limit went up
    assert state.capped(97) == 97
    state.report_write_limit(10)
    assert state.capped(97) == 7
    state.report_write_limit(0)  # unlimited
    assert state.capped(97) == 97


def test_a_writer_that_knows_no_limit_follows_the_one_its_key_reported():
    entry = cp.EntryState()
    unbound = cp.ChainWriter(client=None, entry=entry)
    assert unbound.new_run(started=0.0, deadline=20.0, budget_s=20.0, planned_writes=10).window_writes == 82
    bound = cp.ChainWriter(client=None, entry=entry, rate_limit_write=40)
    assert bound.new_run(started=0.0, deadline=20.0, budget_s=20.0, planned_writes=10).window_writes == 37
    run = unbound.new_run(started=0.0, deadline=20.0, budget_s=20.0, planned_writes=82)
    assert run.window_writes == 37
    assert run.planned_windows >= 3


def test_two_sessions_of_one_key_stay_below_the_limit_one_of_them_reported(monkeypatch):
    """A session bound with the reported limit 40, then a session of the same key whose writer knows
    none: before, the second planned 82 writes a window on the entry the first had filled to 25 and
    ran into ctx's refusals."""
    server, _ = _server(monkeypatch, write_limit=40)
    notices: list[str] = []
    bound, error = _checkpoint(server, "session-bound", 40, 60, notices)
    assert error is None, error
    unbound, error = _checkpoint(server, "session-unbound", None, 60, notices, tag="u")
    assert bound._chain().entry is unbound._chain().entry
    assert server.refused == 0, f"ctx refused {server.refused} write(s) of the chains"
    assert error is None, error
    assert len(server.parts()) == 120
    assert server.busiest_window() <= 37
