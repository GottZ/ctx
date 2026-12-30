"""The conductor: drives one handover job against a ``SourceAPI`` and a ``TargetAPI`` (layer L7, stdlib only;
DESIGN §3, INTERFACES §4.5).

The conductor runs in the dialer's process. It is a state machine over ``ConductorState`` (DESIGN §3.2) whose
every transition is a compare-and-set on state and owner epoch in the ledger, and whose every participant side
effect is journaled as ``intent`` before and ``done`` after the call. Its working data (facts, plans, capsule,
pack, prepared info, ACK) lives in the journal (``ctx`` entries of the events), so another process can adopt a
stalled job and continue from the journal alone (``recover``/``resume``).

The two promises of the plugin are carried here:

* **Complete at the target or nothing at the target.** The target activates only in its commit operation
  (two-phase commit, §3.4); the conductor journals ``intent: commit`` (serialised with cancel) before it starts
  that operation, and before that point every failure aborts: the target discards its staging, the source is
  released and is unchanged.
* **The source is never damaged and never left locked by a failure, and two copies are never active
  unnoticed.** The source is locked only after the user confirmed the plan, prepared (primary lock) only after
  the target voted prepared, and retired only after the target's ACK. A commit whose outcome is unknown is
  ``IN_DOUBT``: the conductor polls the target until it reports a terminal state and never releases the source
  while the target says ``committing``. After the commit point it only drives forward (retire with retries); a
  pull whose remote source cannot be reached stays ``RETIRING`` and the janitor retries — the remote source keeps
  its primary lock meanwhile (fail-closed).

Transcript rows appended during the handover come back from the source's prepare re-check as an append-only
``delta`` (applied to the hidden import, re-verified); any other change restarts the export
(``TARGET_RESETTING``) and a changed work tree re-packs, both bounded by the restart counter (≤ 3) [R3, SK H2].

Planning helpers of cluster D (confirmation reasons, choices, pre-send summary, plan id, instruction files, note
parts) are reached through a ``planning`` port (default: the real ``plan`` module, imported lazily); a fake must
offer the same functions. The confirmed FinalPlan is what the whole job uses: ``plan.apply_choice`` runs on every
``yes``/``no_proposed`` (R25), and when that changed the plan the target negotiates it again, so the target holds
exactly the plan the source packs (contract X02, X06). An import takes the bundle's FinalPlan over instead of
negotiating a new one (X02).

Every object the conductor reads from a source goes through ``VerifiedBlocks``: each manifest is checked against
the id it was asked for (contract K-1, ``jsonutil.check_object_manifest``) before a document is parsed or a block
is moved.
"""

from __future__ import annotations

import collections
import contextlib
import contextvars
import dataclasses
import logging
import threading
import time
from collections.abc import Callable, Sequence
from concurrent.futures import Future, ThreadPoolExecutor
from dataclasses import dataclass, replace

from . import WIRE_MAJOR, envfacts
from .contracts import BlockSink, BlockSource, JobContext, Reporter, SourceAPI, TargetAPI
from .errors import (
    BadRequest,
    BlockCorrupt,
    Cancelled,
    CapabilityMissing,
    HandoverError,
    InDoubt,
    InvalidState,
    LeaseLost,
    NotFound,
    PayloadTooLarge,
    PeerUnreachable,
    PolicyDenied,
    RateLimited,
    RestartLimit,
    SessionBusy,
    StaleSession,
    VerifyFailed,
    VersionUnsupported,
    WaitTimeout,
    error_class,
)
from .jsonutil import (
    check_object_manifest,
    from_wire,
    loads_bounded,
    object_manifest_doc,
    sha256_hex,
    to_wire,
)
from .ledger import STALE_OWNER_S, Fenced, Ledger, process_owner
from .local_source import LocalSource
from .model import (
    CapsuleInfo,
    CommitAck,
    ConductorState,
    ContinueResult,
    DeltaInfo,
    EnvFacts,
    FinalPlan,
    Hello,
    Include,
    ItemKind,
    Mode,
    ObjectManifest,
    OpState,
    OpStatus,
    PackInfo,
    PreparedInfo,
    PrepareOutcome,
    PrepareRequest,
    PrepareResult,
    Progress,
    ResourcePlan,
    Role,
    SessionInfo,
    SessionRef,
)
from .ops import object_closure, read_object
from .plan import CONFIRM_PROPOSED, CONFIRM_REPOS_LEFT, CONFIRM_WORKSPACE_DIFFERS, SUSPECTED_SECRET, yes_exempt

S = ConductorState
log = logging.getLogger("ctx_handover.conductor")
MiB = 1024 * 1024

STOP_STATES = frozenset({S.DONE, S.ABORTED, S.SUSPENDED})
PLANNING_STATES = frozenset({S.CREATED, S.HELLO, S.FACTS, S.PLANNING, S.NEGOTIATED})
SUSPENDABLE = frozenset(
    {
        S.LOCKING,
        S.LOCKED,
        S.EXPORTING,
        S.CONTEXT_STAGED,
        S.PACKING,
        S.DATA_STAGED,
        S.TARGET_PREPARING,
        S.TARGET_PREPARED,
    }
)
PREPARE_PHASE = frozenset({S.SOURCE_PREPARING, S.DELTA_APPLYING, S.TARGET_RESETTING, S.SOURCE_PREPARED})
CANCELLABLE = PLANNING_STATES | SUSPENDABLE | PREPARE_PHASE
LEASE_STATES = (SUSPENDABLE - {S.LOCKING}) | PREPARE_PHASE | {S.COMMITTING, S.IN_DOUBT, S.COMMITTED, S.RETIRING}
FORWARD_STATES = frozenset({S.COMMITTING, S.IN_DOUBT, S.COMMITTED, S.RETIRING, S.RETIRED, S.CONTINUING})

RETIRE_CONFIRMED = frozenset({"retired", "imported"})
"""Source states that confirm a retirement explicitly (contract V37): ``retired`` (DESIGN §7.5 r5) and ``imported``
(a bundle source, which holds no active session). Only these let a job go RETIRED and then DONE."""
SOURCE_GIVEN_BACK = frozenset({"released", "reclaimed"})
"""Source states that say explicitly that the session is active on the source again: ``source.retire`` refused with
one of them ends the job DONE with the warning that the copies are independent (DESIGN §3.7); a release confirms
with one of them."""
TARGET_PRE_COMMIT = frozenset(
    {"open", "context_staged", "negotiated", "data_staged", "preparing", "prepared", "delta_applying", "resetting"}
)
"""Target states before ``committing`` (DESIGN §3.3): the target has not entered its commit."""
_LOST = {
    "size": "too large",
    "special": "special file",
    "unreadable": "unreadable",
    "unwatched": "git is told not to look at its changes",
    "partner": "one database with a file that was held back",
}
"""Reasons of a pack item's ``skipped`` list that name a file the user has and the copy lacks, in the words of the plan.
The others are no loss: ignored by the project's rules, or gone while the folder was read."""
BUSY_ELSEWHERE = "busy_elsewhere"
"""``InvalidState.details.reason`` of a participant whose job row another process owns (``_epoch``)."""
PEER_SIDE = {Mode.PUSH: "target", Mode.PULL: "source"}
"""The side of a job that runs on the peer (push: the target, pull: the source); an export and an import have both
sides on this host. Only this side may stay unconfirmed when ``cancel --force`` ends a job (``force_abort``)."""

_SIDE_WORD = {"source": "from", "target": "to"}
"""The word after "the machine you hand over" for a side in a user text."""
_CONFIRM_WORD = {"retired": "handed over", "released": "free again"}
"""The plain words for the source state a conductor waits for (``_unconfirmed``)."""

REQUIRED_CAPS = ("session.v1", "blocks.v1")
ANSWERS = frozenset({"yes", "no_proposed", "show_plan", "cancel"})
"""The answers ``confirm(info)`` may give (DESIGN §14.1, W112); anything else ends the job like ``cancel``."""
IMPORT_CONFIRMED = frozenset({CONFIRM_PROPOSED, CONFIRM_WORKSPACE_DIFFERS, CONFIRM_REPOS_LEFT})
"""Reasons a bundle import does not ask again (integrator decision on R36a): the export settled them and the bundle
holds the result — the proposed items it packed (X02), the workspace it sent (reason (j): ``--yes`` never answers it
at the export, so this plugin writes such a bundle only after a person answered; the files are in the bundle either way
and leave no other machine at the import) and the repositories it left behind (reason (k) ``repos_left``: also
exempt from ``--yes``, answered at the export; nothing at the import changes what the bundle holds). Every other reason
— an unverified bundle's instruction files, a session over the target window, … — is asked at the import as
anywhere."""


@dataclass(frozen=True)
class PollPolicy:
    """Timing of polls, retries and limits (DESIGN §3.2, §4.5, §4.6). Tests shrink nothing but the clock."""

    op_first_s: float = 1.0
    op_max_s: float = 5.0
    in_doubt_first_s: float = 1.0
    in_doubt_max_s: float = 300.0
    retry_attempts: int = 5
    retry_first_s: float = 0.5
    retry_max_s: float = 60.0
    retire_attempts: int = 8
    owner_heartbeat_s: float = 10.0
    wait_retry_s: float = 2.0
    max_restarts: int = 3
    max_deltas: int = 10
    max_doc_bytes: int = 64 * MiB
    request_bytes: int = 4 * MiB
    keepalive_s: float = 5.0
    busy_wait_s: float = STALE_OWNER_S + 15.0
    """How long a participant row held by another process is waited for: a restarted participant's dead
    predecessor holds it until its owner is stale (DESIGN §3.1, 60 s), then the row can be adopted (V38)."""
    busy_retry_s: float = 5.0


class _Park(Exception):
    """Stop the runner and leave the job in its state for the janitor (retire/abort retries exhausted)."""


def unexpected(exc: BaseException) -> HandoverError:
    """A failure outside the error model as a non-retryable ``internal`` error (type and a short text, no
    traceback): repeating the same step does not help a full disk or a bug."""
    text = f"{type(exc).__name__}: {exc}"
    return HandoverError(text[:300], retryable=False, exception=type(exc).__name__)


def is_busy_elsewhere(err: BaseException) -> bool:
    """A participant refused because another process owns its job row — after a restart of the participant's
    process that is its dead predecessor until the stale window passes (contract V38). Recognised by
    ``details.reason``, which crosses the wire unchanged (a peer's ``retryable`` flag may not)."""
    return isinstance(err, InvalidState) and (err.details or {}).get("reason") == BUSY_ELSEWHERE


def is_transient(err: BaseException) -> bool:
    """Transport-level failures worth repeating the same idempotent step for, and a participant row another process
    holds (V38). An integrity failure (``BlockCorrupt``) is not: it gets exactly one refetch (V23,
    ``Conductor._on_error``)."""
    if isinstance(err, (PeerUnreachable, RateLimited)) or is_busy_elsewhere(err):
        return True
    return type(err) is HandoverError and bool(err.retryable)


def source_state_of(value: object) -> str | None:
    """The source state a retire/release answer names: ``{"state": …}`` of the operation's result, or
    ``details.state`` of a refusal; None when it names none."""
    if isinstance(value, HandoverError):
        state = (value.details or {}).get("state")
    elif isinstance(value, dict):
        state = value.get("state")
    else:
        state = None
    return state if isinstance(state, str) and state else None


def error_from(err: dict | None) -> HandoverError:
    """Rebuild a ``HandoverError`` from an operation's error dict (our own participant or a decoded peer one)."""
    err = err or {}
    code = str(err.get("code") or "internal")
    klass = error_class(code) or HandoverError
    exc = klass(str(err.get("message") or code), details=dict(err.get("details") or {}))
    if isinstance(err.get("retryable"), bool):
        exc.retryable = err["retryable"]
    return exc


def _encode(value: object) -> object:
    if dataclasses.is_dataclass(value) and not isinstance(value, type):
        return to_wire(value)
    return value


# ---------------------------------------------------------------------------------------------------------
# object closure and block mover (DESIGN §4.6)
# ---------------------------------------------------------------------------------------------------------


class VerifiedBlocks:
    """A ``BlockSource`` view that checks every manifest against the id it was asked for (contract K-1).

    Exactly one manifest per requested id, in request order; each must be a v1 ``ctxh.object`` manifest with block
    size 524 288 whose recomputed ``object_id`` equals the requested id (``jsonutil.check_object_manifest``:
    ``BadRequest`` for a malformed manifest, ``BlockCorrupt`` for an id mismatch). Blocks are passed through; the
    readers verify each block's sha256 and the content hash."""

    def __init__(self, src: BlockSource) -> None:
        self._src = src

    def manifests(self, object_ids: Sequence[str]) -> list[ObjectManifest]:
        ids = list(object_ids)
        got = list(self._src.manifests(ids))
        if len(got) != len(ids):
            raise BlockCorrupt(
                "the machine you hand over from did not describe all requested data", asked=len(ids), got=len(got)
            )
        out: list[ObjectManifest] = []
        for oid, m in zip(ids, got, strict=True):
            check_object_manifest(object_manifest_doc(m.sha256, m.size, m.block_size, m.blocks, m.media), oid)
            out.append(m if m.object_id == oid else replace(m, object_id=oid))
        return out

    def read_blocks(self, ids: Sequence[str]):
        return self._src.read_blocks(ids)


def _block_sizes(m: ObjectManifest) -> list[tuple[str, int]]:
    n = len(m.blocks)
    bs = m.block_size or 524_288
    return [(b, bs if i < n - 1 else max(0, m.size - bs * (n - 1))) for i, b in enumerate(m.blocks)]


def move_object(
    src: BlockSource,
    dst: BlockSink,
    object_ids: Sequence[str],
    *,
    reporter: Reporter,
    cancelled: Callable[[], bool],
    hosted: bool,
    request_bytes: int = 4 * MiB,
    max_request_bytes: int | None = None,
    max_ids: int = 4096,
    on_batch: Callable[[], None] | None = None,
    prefetched: dict[str, bytes] | None = None,
    clock: Callable[[], float] = time.monotonic,
) -> None:
    """Move objects (manifests + missing blocks) from ``src`` to ``dst`` (DESIGN §4.6).

    Push and pull use the same loop: manifests first, then the need-set (blocks the sink does not have — verified
    blocks are never resent, I9), then batches of blocks bounded by the adaptive request size (413 halves down to
    one block, > 20 s halves, three batches < 5 s double up to the peer's maximum). With ``hosted`` one request is
    in flight; otherwise reading the next batch overlaps writing the previous one (two in flight)."""
    ids = list(dict.fromkeys(object_ids))
    manifests: list[ObjectManifest] = []
    for start in range(0, len(ids), 64):
        manifests.extend(src.manifests(ids[start : start + 64]))
    batch: list[ObjectManifest] = []
    budget = 0
    for m in manifests:
        cost = 256 + 70 * len(m.blocks)
        if batch and budget + cost > 2 * MiB:
            dst.put_manifests(batch)
            batch, budget = [], 0
        batch.append(m)
        budget += cost
    if batch:
        dst.put_manifests(batch)

    sizes: dict[str, int] = {}
    floor = 1
    for m in manifests:
        for bid, size in _block_sizes(m):
            sizes.setdefault(bid, size)
        floor = max(floor, m.block_size or 1)
    order = list(sizes)
    total = sum(sizes.values())
    missing: list[str] = []
    for start in range(0, len(order), max_ids):
        missing.extend(dst.missing(order[start : start + max_ids]))
    state = {
        "limit": max(floor, int(request_bytes)),
        "max": max(floor, int(max_request_bytes or request_bytes)),
        "fast": 0,
        "done": total - sum(sizes[b] for b in missing),
    }
    cache = prefetched or {}

    def report() -> None:
        reporter.progress(Progress(step="transfer", bytes_done=state["done"], bytes_total=total))

    report()
    inflight = 1 if hosted else 2
    for _round in range(4):
        if not missing:
            break
        retry: list[str] = []
        pending = collections.deque(missing)
        outstanding: collections.deque[tuple[Future, list[str], int, float]] = collections.deque()

        def settle(item: tuple[Future, list[str], int, float], retry: list[str] = retry) -> None:
            fut, ids_, nbytes, t0 = item
            try:
                _ok, rejected = fut.result()
            except PayloadTooLarge:
                if len(ids_) <= 1:  # one block does not fit: a proxy limits bodies below a block
                    raise
                state["limit"] = max(floor, min(state["limit"], nbytes) // 2)
                state["fast"] = 0
                retry.extend(ids_)
                return
            elapsed = clock() - t0
            if elapsed > 20:
                state["limit"] = max(floor, state["limit"] // 2)
                state["fast"] = 0
            elif elapsed < 5:
                state["fast"] += 1
                if state["fast"] >= 3:
                    state["limit"] = min(state["max"], state["limit"] * 2)
                    state["fast"] = 0
            bad = [bid for bid, _ in rejected]
            retry.extend(bad)
            state["done"] += nbytes - sum(sizes.get(b, 0) for b in bad)
            report()

        with ThreadPoolExecutor(max_workers=inflight, thread_name_prefix="ctxh-move") as pool:
            try:
                while pending:
                    if cancelled():
                        raise Cancelled("cancelled by the user")
                    if on_batch is not None:
                        on_batch()
                    take: list[str] = []
                    est = 0
                    while pending and len(take) < max_ids and (not take or est + sizes[pending[0]] <= state["limit"]):
                        bid = pending.popleft()
                        take.append(bid)
                        est += sizes[bid]
                    frames = [(b, cache[b]) for b in take if b in cache]
                    rest = [b for b in take if b not in cache]
                    if rest:
                        frames.extend((bid, raw) for bid, raw in src.read_blocks(rest) if sha256_hex(raw) == bid)
                    got = {bid for bid, _ in frames}
                    retry.extend(b for b in take if b not in got)
                    if not frames:
                        continue
                    while len(outstanding) >= inflight:
                        settle(outstanding.popleft())
                    nbytes = sum(len(raw) for _, raw in frames)
                    # the writer runs in a copy of the caller's context (profile scope, secrets; contract V33) — a
                    # fresh copy per batch: one context cannot be entered by two threads at once
                    run = contextvars.copy_context().run
                    fut = pool.submit(run, dst.write_blocks, frames)
                    outstanding.append((fut, [b for b, _ in frames], nbytes, clock()))
                while outstanding:
                    settle(outstanding.popleft())
            except BaseException:
                for fut, *_ in outstanding:
                    fut.cancel()
                raise
        missing = list(dict.fromkeys(retry))
    still: list[str] = []
    for start in range(0, len(order), max_ids):
        still.extend(dst.missing(order[start : start + max_ids]))
    if still:
        raise BlockCorrupt(f"{len(still)} pieces of the data could not be transferred", missing=len(still))
    state["done"] = total
    report()


# ---------------------------------------------------------------------------------------------------------
# the conductor
# ---------------------------------------------------------------------------------------------------------


def suspected_secrets(final: FinalPlan) -> list[str]:
    """Source paths of proposals the policy flagged as suspected secrets (``plan.SUSPECTED_SECRET`` in reasons)."""
    return [i.source_path for i in final.plan.items if i.include is Include.PROPOSED and SUSPECTED_SECRET in i.reasons]


def _default_planning():
    from . import plan as planning

    return planning


class Conductor:
    """One job's state machine (see module docstring). Not thread-safe: one runner thread per job."""

    def __init__(
        self,
        ledger: Ledger,
        job: JobContext,
        source: SourceAPI,
        target: TargetAPI,
        *,
        confirm: Callable[[dict], str | None] | None,
        continue_prompt: str | None,
        planning=None,
        owner: str | None = None,
        clock: Callable[[], float] | None = None,
        sleep: Callable[[float], None] | None = None,
        poll: PollPolicy | None = None,
        keepalive: bool = True,
    ) -> None:
        self.ledger = ledger
        self.job = job
        self.source = source
        self.target = target
        self.confirm = confirm
        self.continue_prompt = continue_prompt
        self._planning = planning
        self.owner = owner or process_owner()
        self._clock = clock or time.time
        self._sleep_fn = sleep or time.sleep
        self.poll = poll or PollPolicy()
        self._keepalive = keepalive
        self._ctx: dict = {}
        self._state: S = S.CREATED
        self._attempts = 0
        self._fenced = False
        self._lease_lost = False
        self._busy_since: float | None = None
        self._in_doubt_since: float | None = None
        self._forced = False
        """``force_abort`` runs: the peer's side of the abort may stay unconfirmed (``_leave_on_peer``)."""
        """First IN_DOUBT entry of this run: ``stall_timeout_s`` counts from here, commit retries do not restart it
        (contract V39, L3-F06); a new run (janitor, resume, adoption) starts a new resolution round."""
        self._beat_lock = threading.Lock()
        now = self._clock()
        self._last_owner_hb = now
        self._last_lease_hb = now
        self._refresh_s = max(5.0, float(job.options.lease_ttl_s) / 4.0)
        row = ledger.job(job.job_id, Role.CONDUCTOR)
        if row is None:
            raise NotFound(f"handover {job.job_id} not found on this machine")
        params = row["params"] or {}
        self._session_ref = from_wire(SessionRef, params.get("session_ref") or {})
        # ``start_job(include_secret=…)`` keeps these in the row, never in ``Options`` (X07)
        self._include_secret = tuple(str(p) for p in params.get("include_secret") or () if isinstance(p, str))
        if self.continue_prompt is None:
            self.continue_prompt = params.get("continue_prompt")
        self._handlers: dict[S, Callable[[], None]] = {
            S.CREATED: self._created,
            S.HELLO: self._hello,
            S.FACTS: self._facts,
            S.PLANNING: self._planning_step,
            S.NEGOTIATED: self._negotiated,
            S.LOCKING: self._locking,
            S.LOCKED: self._locked,
            S.EXPORTING: self._exporting,
            S.CONTEXT_STAGED: self._context_staged,
            S.PACKING: self._packing,
            S.DATA_STAGED: self._data_staged,
            S.TARGET_PREPARING: self._target_preparing,
            S.TARGET_PREPARED: self._target_prepared,
            S.SOURCE_PREPARING: self._source_preparing,
            S.DELTA_APPLYING: self._delta_applying,
            S.TARGET_RESETTING: self._target_resetting,
            S.SOURCE_PREPARED: self._source_prepared,
            S.COMMITTING: self._committing,
            S.IN_DOUBT: self._in_doubt,
            S.COMMITTED: self._committed,
            S.RETIRING: self._retiring,
            S.RETIRED: self._retired,
            S.CONTINUING: self._continuing,
            S.ABORTING: self._aborting,
        }

    # ======================================================================================================
    # public entry points
    # ======================================================================================================
    def run_until_negotiated(self) -> FinalPlan:
        """Synchronous part (slash handler): CREATED … NEGOTIATED including the confirmation.

        Returns the confirmed ``FinalPlan``. When the user chooses ``show_plan``/``cancel`` (or a timeout with a
        reason other than proposed items) the job ends ABORTED with nothing locked and ``Cancelled`` is raised;
        any other failure aborts the job and is raised as well. The owner heartbeat runs throughout (review M3): a
        confirmation the user reads for longer than the stale window (the gateway's clarify timeout is 90 s, the
        CLI has none) must not let a janitor of another process adopt and abort the job."""
        self._load()
        with self._keepalive_thread():
            while self._state in PLANNING_STATES - {S.NEGOTIATED}:
                if not self._step():
                    break
            if self._state is S.NEGOTIATED:
                try:
                    return self._confirm(interactive=True)
                except Cancelled:
                    raise
                except Fenced:
                    raise
                except HandoverError as err:
                    self._fail(err)
                except Exception as exc:  # the surface's confirmation failed: nothing is locked yet, end the job
                    log.warning("ctx_handover job %s: confirmation failed", self.job.job_id, exc_info=True)
                    self._fail(unexpected(exc))
            if self._state is S.ABORTING:
                self._drain_abort()
        raise self._last_error_exc()

    def run(self) -> CommitAck | None:
        """Run from the journaled state until DONE, ABORTED or SUSPENDED (or a parked RETIRING/ABORTING)."""
        self._load()
        with self._keepalive_thread():
            while self._state not in STOP_STATES:
                if not self._step():
                    break
        if self._state not in STOP_STATES:
            # parked for the janitor (in_doubt, retiring, aborting): the last report names that state (W111)
            self._report(Progress(step=str(self._state)))
        return self._ack()

    def resume(self) -> CommitAck | None:
        """``/handover resume``: a SUSPENDED job locks again (re-planning if the session moved), others continue."""
        self._load()
        if self._state is S.SUSPENDED:
            self._go(
                S.LOCKING,
                resumed=True,
                replanned=False,
                capsule=None,
                staged=None,
                prepared=None,
                info=None,
            )
        return self.run()

    def recover(self) -> CommitAck | None:
        """Janitor action for a job whose owner died (DESIGN §3.6), then continue where that leads. A job the user
        cancelled is aborted instead of parked: a SUSPENDED one (nobody drives it — ``/handover cancel`` only sets
        the flag, L3-F07) and one whose runner died before the commit point (DESIGN §3.8)."""
        self._load()
        st = self._state
        if st is S.SUSPENDED and self.ledger.cancel_requested(self.job.job_id):
            self._fail(Cancelled("cancelled by the user"))
            return self.run()
        if st in STOP_STATES:
            return self._ack()
        if st is S.IN_DOUBT:
            self._note(commit_retries=0)  # a new resolution round may restart a never-started commit again
        elif self._commit_intended() and st in PREPARE_PHASE | {S.COMMITTING}:
            self._go(S.IN_DOUBT, recovered=True, commit_retries=0)
        elif st in PLANNING_STATES:
            self._go(S.ABORTING, abort_reason="owner_died")
            self.ledger.job_update(
                self.job.job_id,
                Role.CONDUCTOR,
                epoch=self.job.epoch,
                last_error={"code": "internal", "message": "the process running this handover stopped"},
            )
        elif st in SUSPENDABLE and self.ledger.cancel_requested(self.job.job_id):
            self._fail(Cancelled("cancelled by the user"))
        elif st in SUSPENDABLE:
            self._go(S.SUSPENDED, recovered=True)
            return None
        elif st in PREPARE_PHASE:
            self._go(S.ABORTING, abort_reason="owner_died")
        return self.run()

    def force_abort(self) -> CommitAck | None:
        """``/handover cancel --force`` of a job stuck in ABORTING (the peer does not confirm its abort or release:
        unreachable, removed, or it no longer knows the job after a new pairing). One more abort round in which the
        side on this host takes its normal path — the local source's release (leases, marks, veto) or the local
        target's abort, a failure there stays an error — and the side on the peer may stay unconfirmed: the job ends
        ABORTED with a warning that names what may remain there (``_leave_on_peer``). A target that may have
        committed is never left (never two active copies): without the target's confirmation the job stays as it is.
        Any other state is left alone."""
        self._load()
        if self._state is not S.ABORTING:
            return self._ack()
        self._forced = True
        self._info("abort_forced")
        with self._keepalive_thread():
            self._drain_abort()
        if self._state not in STOP_STATES:
            self._report(Progress(step=str(self._state)))
        return self._ack()

    def resolve_in_doubt(self) -> str:
        """Poll the target until the commit outcome is terminal; returns the state the job is in then: ``"committed"``,
        ``"aborting"`` (the target aborted; ``run`` gives the source back — ``"aborted"`` only once both confirmed,
        V37) or ``"in_doubt"`` (stall timeout, parked for the janitor)."""
        self._load()
        if self._state not in (S.IN_DOUBT, S.COMMITTING):
            return str(self._state)
        if self._state is S.COMMITTING:
            self._go(S.IN_DOUBT)
        with contextlib.suppress(_Park):
            self._in_doubt()
        return str(self._state)

    @property
    def state(self) -> S:
        return self._state

    # ======================================================================================================
    # journal helpers
    # ======================================================================================================
    def _load(self) -> None:
        row = self.ledger.job(self.job.job_id, Role.CONDUCTOR)
        if row is None:
            raise NotFound(f"handover {self.job.job_id} not found on this machine")
        ctx: dict = {}
        for ev in self.ledger.events(self.job.job_id, Role.CONDUCTOR):
            data = ev["data"] or {}
            if isinstance(data.get("ctx"), dict):
                ctx.update(data["ctx"])
        self._ctx = ctx
        self._state = S(row["state"])
        self._attempts = 0

    def _get(self, key: str, cls=None):
        value = self._ctx.get(key)
        if value is None or cls is None:
            return value
        return from_wire(cls, value)

    def _go(self, to: S, **ctx: object) -> None:
        """Journal the transition and report it. A stop state (DONE, ABORTED, SUSPENDED) carries the job's result in
        the same ledger transaction: whoever hears the step — the gateway's final text reads the status at that
        moment — finds the target's ack, the warnings and the lists already recorded (contract V42, L3-F03)."""
        enc = {k: _encode(v) for k, v in ctx.items()}
        result = self._result_doc(to, {**self._ctx, **enc}, {}) if to in STOP_STATES else None
        self.ledger.transition(
            self.job.job_id,
            Role.CONDUCTOR,
            str(self._state),
            str(to),
            {"ctx": enc} if enc else {},
            epoch=self.job.epoch,
            result=result,
        )
        self._ctx.update(enc)
        self._state = to
        self._attempts = 0
        self._busy_since = None
        self._report(Progress(step=str(to)))

    def _note(self, **ctx: object) -> None:
        enc = {k: _encode(v) for k, v in ctx.items()}
        self.ledger.event(self.job.job_id, Role.CONDUCTOR, "ctx", {"ctx": enc}, epoch=self.job.epoch)
        self._ctx.update(enc)

    def _info(self, event: str, **data: object) -> None:
        self.ledger.event(
            self.job.job_id,
            Role.CONDUCTOR,
            "info",
            {"event": event, **{k: _encode(v) for k, v in data.items()}},
            epoch=self.job.epoch,
        )

    def _intended(self, step: str) -> bool:
        """True when the journal holds an ``intent`` for ``step`` (the call may have reached the other side)."""
        return any(
            e["kind"] == "intent" and (e["data"] or {}).get("step") == step
            for e in self.ledger.events(self.job.job_id, Role.CONDUCTOR)
        )

    def _intent(self, step: str) -> None:
        self.ledger.event(self.job.job_id, Role.CONDUCTOR, "intent", {"step": step}, epoch=self.job.epoch)

    def _done(self, step: str, **data: object) -> None:
        self.ledger.event(
            self.job.job_id,
            Role.CONDUCTOR,
            "done",
            {"step": step, **{k: _encode(v) for k, v in data.items()}},
            epoch=self.job.epoch,
        )

    def _side_effect(self, step: str, fn: Callable[[], object]) -> object:
        """``intent`` → call → ``done`` (DESIGN §3.1: every external side effect is bracketed in the journal)."""
        self._intent(step)
        result = fn()
        self._done(step)
        return result

    def _commit_intended(self) -> bool:
        return any(
            e["kind"] == "intent" and (e["data"] or {}).get("step") == "commit"
            for e in self.ledger.events(self.job.job_id, Role.CONDUCTOR)
        )

    def _report(self, p: Progress) -> None:
        with contextlib.suppress(Exception):  # progress is best effort (DESIGN §2.1 consequence 5)
            self.job.reporter.progress(p)

    def _ack(self) -> CommitAck | None:
        return self._get("ack", CommitAck)

    def _last_error_exc(self) -> HandoverError:
        row = self.ledger.job(self.job.job_id, Role.CONDUCTOR)
        return error_from((row or {}).get("last_error"))

    def _result_doc(self, st: S, ctx: dict, extra: dict) -> dict:
        """The job's ``result`` for state ``st`` from the journaled context ``ctx`` (``outcome`` from ``extra`` for
        a parked, non-stop state)."""
        extra = dict(extra)
        if st is S.DONE:
            outcome = "done"
        elif st is S.ABORTED:
            outcome = "aborted"
        elif st is S.SUSPENDED:
            outcome = "suspended"
        else:
            outcome = str(extra.pop("outcome", st))
        result = {"outcome": outcome, "mode": str(self.job.mode)}
        keys = (
            "ack",
            "final_plan",
            "continue",
            "warnings",
            "ended_by",
            "left_behind",
            "source_kept",
            "withheld",
            "forced",
        )
        for key in keys:
            if ctx.get(key) is not None:
                result["plan" if key == "final_plan" else key] = ctx[key]
        result.update({k: _encode(v) for k, v in extra.items()})
        return result

    def _finish_result(self, **extra: object) -> None:
        """Record the result of a parked job (IN_DOUBT, RETIRING); stop states write theirs with the transition."""
        result = self._result_doc(self._state, self._ctx, extra)
        self.ledger.job_update(self.job.job_id, Role.CONDUCTOR, epoch=self.job.epoch, result=result)

    # ======================================================================================================
    # driving loop, errors, liveness
    # ======================================================================================================
    def _step(self) -> bool:
        """Run the handler of the current state once; returns False when the runner must stop. A failure outside the
        error model (``OSError`` of a full disk, a bug in a port) is a non-retryable ``internal`` error of this step
        (``unexpected``) and takes the same path as any other: before the commit point ABORTING, while committing
        IN_DOUBT, after it the job parks — it never leaves the runner's thread with the job left as it was."""
        self._check_fenced()
        handler = self._handlers[self._state]
        try:
            handler()
        except Fenced:
            raise
        except _Park:
            return False
        except HandoverError as err:
            return self._handle(err)
        except Exception as exc:
            log.warning("ctx_handover job %s: unexpected failure in %s", self.job.job_id, self._state, exc_info=True)
            return self._handle(unexpected(exc))
        self._busy_since = None
        return True

    def _handle(self, err: HandoverError) -> bool:
        try:
            return self._on_error(err)
        except Fenced:
            raise
        except HandoverError as during:  # the pause itself failed (e.g. the lease was lost while waiting)
            return self._on_error(during)

    def _on_error(self, err: HandoverError) -> bool:
        st = self._state
        if is_busy_elsewhere(err) and self._wait_busy():
            return True
        if isinstance(err, BlockCorrupt):
            if self._refetch(err):
                return True
            if st in CANCELLABLE:  # before the commit point an integrity failure ends the job, source free (V23)
                self._attempts = 0
                self._fail(err)
                return True
        if is_transient(err) and self._attempts < self.poll.retry_attempts:
            self._attempts += 1
            self._backoff(self._attempts)
            return True
        self._attempts = 0
        if st is S.ABORTING:
            self._record_error(err)
            return False  # parked: the janitor retries the abort
        if st in (S.COMMITTING,):
            self._record_error(err)
            # a commit the target refused for good (not transient) is remembered: IN_DOUBT then aborts as soon as
            # the target says it never entered its commit (V24, ``_in_doubt``)
            self._go(S.IN_DOUBT, commit_failed=not is_transient(err))
            return True
        if st in (S.RETIRED, S.CONTINUING):
            self._warn(f"the session was handed over, but no turn was started there: {err}")
            self._go(S.DONE)
            return True
        if st in FORWARD_STATES:
            self._record_error(err)
            return False
        if st in SUSPENDABLE and is_transient(err):
            self._record_error(err)
            self._go(S.SUSPENDED)
            return True
        self._fail(err)
        return True

    def _wait_busy(self) -> bool:
        """Contract V38: a participant row another process holds — normally the dead predecessor of a restarted
        participant process — can be adopted once its owner is stale (DESIGN §3.1). Wait for that window
        (``PollPolicy.busy_wait_s`` from the first refusal in this state) and repeat the step; False once it has
        passed (the refusal then counts like any other transient failure)."""
        now = self._clock()
        if self._busy_since is None:
            self._busy_since = now
        if now - self._busy_since >= self.poll.busy_wait_s:
            return False
        self._sleep(self.poll.busy_retry_s)
        return True

    def _refetch(self, err: BlockCorrupt) -> bool:
        """Contract V23: an object or block that does not match its id is fetched once more; a second mismatch of the
        same one is an integrity failure, not a transport hiccup. The counts are journaled (``corrupt``), so an
        adopting process does not grant another refetch."""
        d = err.details or {}
        key = str(d.get("object") or d.get("object_id") or d.get("block_id") or d.get("block") or self._state)
        seen = {str(k): int(v) for k, v in dict(self._ctx.get("corrupt") or {}).items()}
        seen[key] = seen.get(key, 0) + 1
        self._note(corrupt=seen)
        return seen[key] < 2

    def _fail(self, err: HandoverError) -> None:
        """Before the commit point: record the error and go ABORTING (DESIGN §3.2, I2)."""
        if self._state in (S.ABORTING, S.ABORTED):
            return
        self._record_error(err)
        self._go(S.ABORTING, abort_reason=err.code)

    def _record_error(self, err: HandoverError) -> None:
        self.ledger.job_update(self.job.job_id, Role.CONDUCTOR, epoch=self.job.epoch, last_error=err.to_wire()["error"])
        self.ledger.event(
            self.job.job_id,
            Role.CONDUCTOR,
            "error",
            {"state": str(self._state), "error": err.to_wire()["error"]},
            epoch=self.job.epoch,
        )

    def _warn(self, text: str) -> None:
        warnings = [*list(self._ctx.get("warnings") or []), text]
        self._note(warnings=warnings)
        with contextlib.suppress(Exception):
            self.job.reporter.warn(text)

    def _drain_abort(self) -> None:
        while self._state is S.ABORTING:
            if not self._step():
                break

    def _backoff(self, attempt: int) -> None:
        delay = min(self.poll.retry_max_s, self.poll.retry_first_s * (2 ** (attempt - 1)))
        self._sleep(delay)

    def _sleep(self, seconds: float) -> None:
        self._sleep_fn(seconds)
        self._pulse()

    def _check_fenced(self) -> None:
        if self._fenced:
            raise Fenced(
                "another process on this machine took over this handover", reason="stale_epoch", epoch=self.job.epoch
            )

    def _check_cancel(self) -> None:
        if self._state in CANCELLABLE and (self.ledger.cancel_requested(self.job.job_id) or self.job.cancelled()):
            raise Cancelled("cancelled by the user")

    def _cancelled(self) -> bool:
        return self._state in CANCELLABLE and (self.ledger.cancel_requested(self.job.job_id) or self.job.cancelled())

    def _pulse(self) -> None:
        """Owner heartbeat and lease refresh by the job clock; raises when fenced or the lease is gone early."""
        now = self._clock()
        with self._beat_lock:
            if now - self._last_owner_hb >= self.poll.owner_heartbeat_s:
                self._owner_beat(now)
            if self._state in LEASE_STATES and now - self._last_lease_hb >= self._refresh_s:
                self._lease_beat(now)
        self._check_fenced()
        if self._lease_lost and self._state in SUSPENDABLE | PREPARE_PHASE - {S.SOURCE_PREPARED}:
            raise LeaseLost("the session could not stay locked for the handover, so nothing was handed over")

    def _owner_beat(self, now: float) -> None:
        self._last_owner_hb = now
        if not self.ledger.heartbeat(self.job.job_id, Role.CONDUCTOR, self.owner, self.job.epoch):
            self._fenced = True

    def _lease_beat(self, now: float) -> None:
        self._last_lease_hb = now
        try:
            self.source.heartbeat(self.job)
        except LeaseLost:
            self._lease_lost = True
        except Fenced:
            raise
        except HandoverError:
            pass

    def _keepalive_thread(self):
        conductor = self

        class _Keep:
            def __enter__(self_inner):
                self_inner.stop = threading.Event()
                self_inner.thread = None
                if conductor._keepalive:
                    import contextvars

                    ctx = contextvars.copy_context()
                    self_inner.thread = threading.Thread(
                        target=ctx.run, args=(self_inner.loop,), name="ctxh-keepalive", daemon=True
                    )
                    self_inner.thread.start()
                return self_inner

            def loop(self_inner) -> None:
                while not self_inner.stop.wait(conductor.poll.keepalive_s):
                    now = conductor._clock()
                    try:
                        with conductor._beat_lock:
                            if now - conductor._last_owner_hb >= conductor.poll.owner_heartbeat_s:
                                conductor._owner_beat(now)
                            if (
                                conductor._state in LEASE_STATES
                                and now - conductor._last_lease_hb >= conductor._refresh_s
                            ):
                                conductor._lease_beat(now)
                    except Exception:  # noqa: S110 - keepalive is best effort; the main loop decides
                        pass

            def __exit__(self_inner, *exc):
                self_inner.stop.set()
                if self_inner.thread is not None:
                    self_inner.thread.join(timeout=10)
                return False

        return _Keep()

    def _await(self, api, st: OpStatus, *, cancellable: bool = True) -> dict:
        """Poll an operation until it leaves ``running`` (1 s backing off to 5 s, DESIGN §4.5)."""
        delay = self.poll.op_first_s
        while st.state is OpState.RUNNING:
            self._sleep(delay)
            delay = min(self.poll.op_max_s, delay * 1.5)
            if cancellable:
                self._check_cancel()
            st = api.op_status(self.job, st.op_id)
            if st.state is OpState.RUNNING and st.progress is not None and st.progress.message:
                self._report(st.progress)
        if st.state is not OpState.DONE:  # only an operation that says ``done`` succeeded
            raise error_from(st.error)
        return dict(st.result or {})

    def _hello_of(self, side: str) -> Hello | None:
        return self._get(f"hello_{side}", Hello)

    def _remote_limits(self, side: str) -> tuple[bool, int, int]:
        h = self._hello_of(side)
        if h is None:
            return False, self.poll.request_bytes, self.poll.request_bytes
        peer_max = max(h.limits.block_size, int(h.limits.max_request_bytes))
        return bool(h.limits.hosted), min(self.poll.request_bytes, peer_max), peer_max

    def _move(self, root_id: str, *, src_side: str = "source") -> None:
        src = VerifiedBlocks(self._side_blocks(self.source))
        dst = self._side_blocks(self.target)
        cache: dict[str, bytes] = {}
        ids = object_closure(src, root_id, max_doc_bytes=self.poll.max_doc_bytes, cache=cache)
        hosted_s, req_s, max_s = self._remote_limits("source")
        hosted_t, req_t, max_t = self._remote_limits("target")
        move_object(
            src,
            dst,
            ids,
            reporter=self.job.reporter,
            cancelled=self._cancelled,
            hosted=hosted_s or hosted_t,
            request_bytes=min(req_s, req_t),
            max_request_bytes=min(max_s, max_t),
            on_batch=self._pulse,
            prefetched=cache,
        )

    def _side_blocks(self, api):
        """``api.blocks_for(job)`` when the participant offers it (job-bound remote blocks, the target's quota sink),
        else ``api.blocks()``."""
        blocks_for = getattr(api, "blocks_for", None)
        return blocks_for(self.job) if callable(blocks_for) else api.blocks()

    def _planner(self):
        if self._planning is None:
            self._planning = _default_planning()
        return self._planning

    # ======================================================================================================
    # state handlers
    # ======================================================================================================
    def _created(self) -> None:
        self._go(S.HELLO)

    def _hello(self) -> None:
        self._check_cancel()
        hs = self.source.hello()
        ht = self.target.hello()
        for side, h in (("source", hs), ("target", ht)):
            if WIRE_MAJOR not in tuple(h.majors):
                raise VersionUnsupported(
                    f"the machine you hand over {_SIDE_WORD[side]} uses an incompatible version of ctx_handover "
                    f"(protocol {list(h.majors)}, this machine {WIRE_MAJOR}); update the plugin on both machines"
                )
            for cap in REQUIRED_CAPS:
                if cap not in h.capabilities:
                    raise CapabilityMissing(
                        f"the machine you hand over {_SIDE_WORD[side]} lacks the {cap} feature; update ctx_handover",
                        capability=cap,
                        side=side,
                    )
        if self.continue_prompt and "continue.v1" not in ht.capabilities:
            raise CapabilityMissing(
                "the machine you hand over to cannot start a turn on its own; update the plugin there",
                capability="continue.v1",
                side="target",
            )
        self._side_effect("target.open_job", lambda: self.target.open_job(self.job))
        self._go(S.FACTS, hello_source=hs, hello_target=ht)

    def _facts(self) -> None:
        self._check_cancel()
        sf = self.source.facts(self.job)
        tf = self.target.facts(self.job, sf)
        if self.job.mode is Mode.PUSH and self.job.peer is not None:
            self._remember_peer_facts(tf)
        self._check_workspace_root(tf)
        self._go(S.PLANNING, source_facts=sf, target_facts=tf)

    def _check_workspace_root(self, facts: EnvFacts) -> None:
        """R29 (contract V40, L3-F01): the receiving host checked its write root when it probed its facts; an
        unusable one (``workspace_root_ok is False``) ends the job here — before the lock and before any transfer —
        with a message naming the setting ``workspace_root``. ``None`` (not checked: an older peer, a stand-in) does
        not stop it; neither does an export, whose facts describe an importer not known yet (it checks its own root
        when it imports)."""
        if self.job.mode is Mode.EXPORT or getattr(facts, "workspace_root_ok", None) is not False:
            return
        problem = str(getattr(facts, "workspace_root_problem", "") or "check_failed")
        message = envfacts.workspace_root_message(facts) or (
            f"the folder where {facts.instance_name} places handed-over projects ({facts.workspace_root}) cannot be "
            f"used ({problem}); set workspace_root in the ctx_handover settings there"
        )
        raise PolicyDenied(
            message,
            reason="workspace_root",
            setting="workspace_root",
            problem=problem,
            path=facts.workspace_root,
            side="target",
            host=facts.instance_name,
        )

    def _remember_peer_facts(self, facts: EnvFacts) -> None:
        """Contract V28: the target facts a paired peer sent last are kept per peer (``export --for <peer>``
        negotiates with them, DESIGN §5.4). Best effort: a failed write never stops the handover."""
        with contextlib.suppress(HandoverError, TypeError, ValueError, OSError):
            self.ledger.peer_facts_set(self.job.peer.peer_id, to_wire(facts))

    def _planning_step(self) -> None:
        self._check_cancel()
        tf = self._get("target_facts", EnvFacts)
        st = self.source.start_plan(self.job, tf, self._session_ref)
        plan = from_wire(ResourcePlan, self._await(self.source, st))
        if self.job.mode is Mode.IMPORT:
            # contract X02: no new plan — the bundle's FinalPlan (id checked against the bundle manifest) is the
            # plan of record; the target only decides where things go here (its decisions never change that id)
            bundle = self._bundle_final()
            final = self.target.negotiate(self.job, bundle.plan)
            if to_wire(final.plan) != to_wire(bundle.plan):
                raise VerifyFailed("the import here changed the plan stored in the handover file", which="plan")
            self._go(S.NEGOTIATED, plan=bundle.plan, final_plan=final, bundle_plan_id=bundle.plan_id, confirmed=False)
            return
        users: list[str] = []
        if self.job.mode is Mode.PULL:
            plan, users = self._with_user_items(plan)
        final = self.target.negotiate(self.job, plan)
        self._go(S.NEGOTIATED, plan=plan, final_plan=final, confirmed=False, user_items=users)

    def _with_user_items(self, plan: ResourcePlan) -> tuple[ResourcePlan, list[str]]:
        """Contract V29 / R18: a pull's local ``--include`` asks the remote source for more — as conductor items
        (``plan.user_item``, ids ``u<n>``) that the source releases only under its ``export_roots``
        (``restrict_to_releasable``); what it refuses is withheld, not the whole plan (``_start_pack``). A path the
        source's own plan already holds is not added again. A trailing separator marks a directory."""
        have = {i.source_path for i in plan.items}
        ids = {i.item_id for i in plan.items}
        added = []
        n = 0
        for raw in self.job.options.hints.include:
            path = str(raw)
            bare = path.rstrip("/\\") or path
            if not bare or bare in have:
                continue
            while f"u{n}" in ids:
                n += 1
            kind = ItemKind.EXTRA_DIR if path.endswith(("/", "\\")) else ItemKind.EXTRA_FILE
            item = self._planner().user_item(f"u{n}", bare, kind)
            ids.add(item.item_id)
            have.add(bare)
            added.append(item)
        if not added:
            return plan, []
        return replace(plan, items=(*plan.items, *added)), [i.item_id for i in added]

    def _start_pack(self, final: FinalPlan) -> tuple[OpStatus, FinalPlan]:
        """``source.start_pack`` with the release rule of V29: a ``policy_denied`` that names only conductor items
        (``details.items`` ⊆ ``user_items``) withholds them — they leave the plan, the target negotiates the rest
        again (it holds exactly the plan the source packs, X02/X06) and the pack starts once more. Any other
        refusal ends the job as before."""
        while True:
            try:
                return self.source.start_pack(self.job, final), final
            except PolicyDenied as err:
                final = self._withhold(final, err)

    def _withhold(self, final: FinalPlan, err: PolicyDenied) -> FinalPlan:
        users = {str(u) for u in self._ctx.get("user_items") or ()}
        refused = [str(i) for i in (err.details or {}).get("items") or ()]
        if not refused or (err.details or {}).get("items_total") or not set(refused) <= users:
            raise err
        gone = set(refused)
        paths = [i.source_path for i in final.plan.items if i.item_id in gone]
        items = tuple(i for i in final.plan.items if i.item_id not in gone)
        decisions = tuple(d for d in final.decisions if d.item_id not in gone)
        reduced = replace(final.plan, items=items)
        again = self.target.negotiate(self.job, reduced)
        if to_wire(again.plan) != to_wire(reduced) or {d.item_id for d in again.decisions} - {
            d.item_id for d in decisions
        }:
            raise VerifyFailed(
                "the machine you hand over to changed the plan again after some items were withheld",
                which="plan",
            )
        withheld = [*[str(p) for p in self._ctx.get("withheld") or ()], *paths]
        self._info("withheld_by_source", items=refused, reason=(err.details or {}).get("reason"))
        self._note(final_plan=again, withheld=withheld, user_items=sorted(users - gone))
        return again

    def _bundle_final(self) -> FinalPlan:
        """The FinalPlan an import bundle carries, read through ``VerifiedBlocks`` (size-capped, id-checked) from the
        bundle source (``BundleSource.manifest``/``blocks()``), its ``plan_id`` recomputed by the one rule (DESIGN
        §8.6) and compared with the bundle manifest's ``plan_id``."""
        manifest = self.source.manifest
        blocks = VerifiedBlocks(self.source.blocks())
        raw = read_object(blocks, str(manifest["final_plan_id"]), max_bytes=self.poll.max_doc_bytes)
        final = from_wire(FinalPlan, loads_bounded(raw, max_bytes=self.poll.max_doc_bytes))
        doc = to_wire(final)
        doc.pop("plan_id", None)
        computed = self._planner().plan_id(doc)
        if computed != final.plan_id or computed != manifest.get("plan_id"):
            raise VerifyFailed(
                "the handover file is inconsistent: its plan does not match its contents list", which="final_plan_id"
            )
        return final

    def _confirm(self, *, interactive: bool) -> FinalPlan:
        """Confirmation after NEGOTIATED (DESIGN §14.1): ``yes`` / ``no_proposed`` / ``show_plan`` / ``cancel``;
        ``None`` (timeout or no interactive surface) continues without proposed items only when proposals are
        the sole reason, otherwise the job ends with nothing locked [BX L5]. ``--yes`` answers every reason except
        those ``plan.yes_exempt`` names (R30: the session's working directory is left out; R32: the session is larger
        than the target model's window) — for them the user is asked even with ``--yes``, and without an answer the
        job ends before the lock. D compares the session with the window from the facts of both sides
        (``target_facts``, ``source_facts``), which the reasons and the question's summary get."""
        final = self._get("final_plan", FinalPlan)
        if self._ctx.get("confirmed"):
            return final
        sf = self._get("source_facts", EnvFacts)
        tf = self._get("target_facts", EnvFacts)
        planner = self._planner()
        instructions = self._instruction_files(final)
        offline = bool(sf and sf.offline_capable)
        # reason (d) only from the local source's own policy (X07): a local --include-secret is in its
        # PolicyConfig; a remote or bundle source releases no secret on this side's word
        cfg = self.source.policy if isinstance(self.source, LocalSource) else None
        reasons = list(
            planner.confirmation_reasons(
                final,
                self.job.options,
                offline,
                instructions=instructions,
                cfg=cfg,
                target_facts=tf,
                source_facts=sf,
            )
        )
        importing = self.job.mode is Mode.IMPORT
        if importing:  # the pack holds what the export confirmed; nothing is left to choose here (X02, R36a)
            reasons = [r for r in reasons if r not in IMPORT_CONFIRMED]
        choice: str | None = "yes"
        exempt = yes_exempt(reasons)
        if reasons and (not self.job.options.yes or exempt):
            choice = None
            if interactive and self.confirm is not None:
                summary = self._presend(final, instructions)
                choice = self.confirm(
                    {
                        "reasons": reasons,
                        "yes_exempt": exempt,
                        "summary": summary,
                        "final_plan": final,
                        "suspected_secrets": suspected_secrets(final),
                        "instruction_files": instructions,
                    }
                )
            if choice is None:
                choice = "no_proposed" if set(reasons) <= {CONFIRM_PROPOSED} else "cancel"
            elif choice not in ANSWERS:
                choice = "cancel"  # an answer outside yes/no_proposed/show_plan/cancel never goes ahead (W112)
        if self.job.options.dry_run and choice not in ("show_plan", "cancel"):
            choice = "dry_run"  # the plan is shown, nothing is locked (W113)
        if choice in ("show_plan", "cancel", "dry_run"):
            self._info("planning_ended", ended_by=choice, reasons=reasons)
            self._note(ended_by=choice, presend=self._presend(final, instructions))
            err = Cancelled(
                "stopped after the plan was shown; the session was not locked and nothing was sent", ended_by=choice
            )
            self._fail(err)
            self._drain_abort()
            raise err
        if not importing:
            # always (X06): "yes" takes proposals along except suspected secrets (R25), "no_proposed" drops them
            final = self._settle(final, choice)
        # the first message is written before the job goes on (``commands``), so the summary is there by now
        presend = self._presend(final, instructions)
        self._note(
            final_plan=final,
            confirmed=True,
            choice=choice,
            reasons=reasons,
            instructions=instructions,
            presend=presend,
        )
        return final

    def _presend(self, final: FinalPlan, instructions: Sequence[dict]) -> dict:
        """``plan.presend_summary`` with what this side knows of both machines."""
        return dict(
            self._planner().presend_summary(
                final,
                instructions=instructions,
                target_facts=self._get("target_facts", EnvFacts),
                source_facts=self._get("source_facts", EnvFacts),
                include=self._includes(),
                hellos=(self._hello_of("source"), self._hello_of("target")),
            )
        )

    def _settle(self, negotiated: FinalPlan, choice: str, drop: frozenset[str] = frozenset()) -> FinalPlan:
        """The confirmed FinalPlan: ``drop`` items excluded, ``plan.apply_choice(choice)`` applied — and when that
        changed the plan, the target negotiates the confirmed plan again so it holds exactly the plan the source
        packs (a bundle stores it, X02; the staging quota covers only what was confirmed, R28)."""
        final = self._drop_items(negotiated, set(drop)) if drop else negotiated
        final = self._planner().apply_choice(final, choice)
        if final.plan_id == negotiated.plan_id:
            return final
        again = self.target.negotiate(self.job, final.plan)
        if to_wire(again.plan) != to_wire(final.plan):
            raise VerifyFailed("the machine you hand over to changed the plan you confirmed", which="plan")
        return again

    def _instruction_files(self, final: FinalPlan) -> list[dict]:
        """Instruction files new or different here that arrive from an unverified source — a pull from a remote
        source or an unverified bundle (DESIGN §8.7, SEC 4.3, reason g). Read on the target, i.e. here."""
        mode = self.job.mode
        if mode is Mode.PULL or (mode is Mode.IMPORT and not self.source.verified):
            dests = {d.item_id: d.dest for d in final.decisions}
            try:
                return list(self._planner().instruction_files(final.plan.items, lambda item_id: dests.get(item_id)))
            except HandoverError:
                return []
        return []

    def _negotiated(self) -> None:
        """After the confirmation: the pre-send summary (DESIGN §8.7, SEC 5.8) is journaled as the structured
        ``plan.presend_summary`` document (ctx ``presend``, with the facts of both sides so it names a session larger
        than the target model's window, R32); the surfaces render it — no text line from here."""
        self._check_cancel()
        final = self._confirm(interactive=False)
        self._go(S.LOCKING, presend=self._presend(final, self._ctx.get("instructions") or ()))

    def _includes(self) -> tuple[str, ...]:
        """The paths this job's user named to be included here: ``--include`` and ``--include-secret`` (L3-F24). Both
        pre-send summaries name those the plan refused (``plan.include_refused``)."""
        return (*(str(p) for p in self.job.options.hints.include), *self._include_secret)

    def _locking(self) -> None:
        self._check_cancel()
        final = self._get("final_plan", FinalPlan)
        deadline: float | None = None
        while True:
            try:
                info = self._side_effect(
                    "source.lock", lambda: self.source.lock(self.job, self._session_ref, tuple(final.plan.revision))
                )
                break
            except SessionBusy:
                if not self.job.options.wait:
                    raise
                if deadline is None:
                    deadline = self._clock() + float(self.job.options.wait_timeout_s)
                if self._clock() >= deadline:
                    raise WaitTimeout(
                        f"The running turn did not finish within {int(self.job.options.wait_timeout_s // 60)} min. "
                        "Nothing was changed.",
                        wait_s=self.job.options.wait_timeout_s,
                    ) from None
                self._sleep(self.poll.wait_retry_s)
                self._check_cancel()
        self._last_lease_hb = self._clock()
        self._lease_lost = False
        self._go(S.LOCKED, info=info)

    def _locked(self) -> None:
        self._check_cancel()
        info = self._get("info", SessionInfo)
        if info is not None and info.revision_changed and not self._ctx.get("replanned"):
            self._replan()
        self._go(S.EXPORTING)

    def _replan(self) -> None:
        """Revision moved between plan and lock: deterministic re-plan (refine off) and re-negotiation; new
        proposals are excluded in this non-interactive part (DESIGN §3.2 LOCKED)."""
        old = self._get("plan", ResourcePlan)  # the plan the user confirmed proposals of (before the choice)
        old_final = self._get("final_plan", FinalPlan)
        # matched by what an item is, not by its id: ``plan`` numbers extras by position, so a file mentioned after
        # the confirmation can take the id of the proposal the user said yes to (review M18)
        old_proposed = {(i.kind, i.source_path) for i in old.items if i.include is Include.PROPOSED}
        job_off = replace(self.job, options=replace(self.job.options, refine="off"))
        tf = self._get("target_facts", EnvFacts)
        plan = from_wire(ResourcePlan, self._await(self.source, self.source.start_plan(job_off, tf, self._session_ref)))
        users: list[str] = []
        if self.job.mode is Mode.PULL:
            plan, users = self._with_user_items(plan)
        negotiated = self.target.negotiate(self.job, plan)
        excluded = sorted(
            i.item_id
            for i in negotiated.plan.items
            if i.include is Include.PROPOSED and (i.kind, i.source_path) not in old_proposed
        )
        choice = self._ctx.get("choice") if self._ctx.get("choice") in ("yes", "no_proposed") else "no_proposed"
        final = self._settle(negotiated, choice, frozenset(excluded))
        self._info("replanned", excluded_proposed=excluded, revision=list(plan.revision))
        repack: dict = {}
        if old_final is None or final.plan_id != old_final.plan_id:
            # a pack belongs to one final plan: the old plan's pack (a job resumed after the session moved) is no
            # pack of this one — pack anew (review M1)
            repack = {"pack": None, "pack_moved": False, "left_behind": None}
        self._note(plan=plan, final_plan=final, replanned=True, user_items=users, **repack)

    def _drop_items(self, final: FinalPlan, ids: set[str]) -> FinalPlan:
        items = tuple(replace(i, include=Include.NO) if i.item_id in ids else i for i in final.plan.items)
        plan = replace(final.plan, items=items)
        decisions = tuple(d for d in final.decisions if d.item_id not in ids)
        out = replace(final, plan=plan, decisions=decisions, plan_id="")
        doc = to_wire(out)
        doc.pop("plan_id", None)
        return replace(out, plan_id=self._planner().plan_id(doc))

    def _exporting(self) -> None:
        """Export ∥ pack: both operations start here; this state ends when the capsule is staged on the target."""
        self._check_cancel()
        final = self._get("final_plan", FinalPlan)
        self._intent("source.export")
        export = self.source.start_export(self.job)
        pack = None
        if self._ctx.get("pack") is None:
            self._intent("source.pack")
            pack, final = self._start_pack(final)
        delay = self.poll.op_first_s
        while export.state is OpState.RUNNING:
            self._sleep(delay)
            delay = min(self.poll.op_max_s, delay * 1.5)
            self._check_cancel()
            export = self.source.op_status(self.job, export.op_id)
            if pack is not None and pack.state is OpState.RUNNING:
                pack = self.source.op_status(self.job, pack.op_id)
        if export.state is not OpState.DONE:
            err = error_from(export.error)
            if isinstance(err, StaleSession):
                self._restart("export_revision_moved")
                return
            raise err
        capsule = from_wire(CapsuleInfo, export.result or {})
        self._done("source.export", capsule_id=capsule.capsule_id)
        if pack is not None and pack.state is OpState.DONE:
            self._done("source.pack")
            self._note(pack=from_wire(PackInfo, pack.result or {}), pack_moved=False)
        self._side_effect("move.capsule", lambda: self._move(capsule.capsule_id))
        staged = self._side_effect(
            "target.stage_context",
            lambda: self._await(self.target, self.target.start_stage_context(self.job, capsule)),
        )
        self._go(S.CONTEXT_STAGED, capsule=capsule, staged=staged)

    def _context_staged(self) -> None:
        self._go(S.DATA_STAGED if self._ctx.get("pack_moved") else S.PACKING)

    def _packing(self) -> None:
        self._check_cancel()
        final = self._get("final_plan", FinalPlan)
        pack = self._get("pack", PackInfo)
        if pack is None:
            self._intent("source.pack")
            started, final = self._start_pack(final)
            pack = from_wire(PackInfo, self._await(self.source, started))
            self._done("source.pack")
            self._note(pack=pack, pack_moved=False, pack_time=self._clock())
        self._side_effect("move.pack", lambda: self._move(pack.pack_id))
        self._go(
            S.DATA_STAGED,
            pack_moved=True,
            pack_time=self._ctx.get("pack_time") or self._clock(),
            left_behind=self._left_behind(pack.pack_id, final),
        )

    def _left_behind(self, pack_id: str, final: FinalPlan) -> list[dict]:
        """What stays behind although the plan includes its item (contracts V34, V09; R23): every pack item's
        ``excluded`` entries — secrets, stash entries withheld as a whole (``why == "stash_secret"``) and what the
        source's policy refused —, the files of a folder that did not travel for what they are (``_LOST``; not the
        ignored ones), every single file (an extra, a session file) that was not packed after all, with its
        ``skipped`` reason, plus the suspected secrets a blanket *yes* dropped (R25), each ``{"path", "why",
        "item_id"}``. The pack document is read through ``VerifiedBlocks`` (id-checked, size-capped); a path inside a
        work tree is named below the item's directory name (``proj/.env`` — short enough that every name fits the
        note's lines), stash entries keep E's text."""
        raw = read_object(VerifiedBlocks(self._side_blocks(self.source)), pack_id, max_bytes=self.poll.max_doc_bytes)
        doc = loads_bounded(raw, max_bytes=self.poll.max_doc_bytes)
        roots = {i.item_id: i.source_path for i in final.plan.items}
        out: list[dict] = []
        for item in (doc.get("items") if isinstance(doc, dict) else None) or ():
            if not isinstance(item, dict):
                continue
            item_id = str(item.get("item_id") or "")
            why = item.get("skipped")
            if isinstance(why, str) and not item.get("object") and roots.get(item_id):
                out.append({"path": roots[item_id], "why": _LOST.get(why, why), "item_id": item_id})
                continue
            lost = [e for e in item.get("skipped") or () if isinstance(e, dict) and e.get("why") in _LOST]
            for entry in (*(item.get("excluded") or ()), *lost):
                if not isinstance(entry, dict) or not isinstance(entry.get("path"), str):
                    continue
                why = str(entry.get("why") or "excluded")
                why = _LOST.get(why, why)
                path = entry["path"]
                root = (roots.get(item_id) or "").rstrip("/\\")
                name = root.replace("\\", "/").rsplit("/", 1)[-1]
                if why != "stash_secret" and name and not path.startswith(("/", "\\")):
                    path = f"{name}/{path}"
                out.append({"path": path, "why": why, "item_id": item_id})
        for item in final.plan.items:
            if item.include is Include.NO and SUSPECTED_SECRET in item.reasons:
                out.append({"path": item.source_path, "why": "suspected_secret", "item_id": item.item_id})
        return out

    def _data_staged(self) -> None:
        self._go(S.TARGET_PREPARING)

    def _note_parts(self) -> dict:
        """``PrepareRequest.note_parts`` (contract X16): exactly ``plan.note_parts_from`` — lists and flags only, every
        key one ``note.compose`` renders: ``source_kept`` when an imported bundle is a copy (O3), the instruction
        files of the confirmation, ``pack_time`` ("Workspace snapshot taken …", DESIGN §11.3) and the session title
        (also the bundle's title). Conductor facts the note does not render (mode, deltas, restarts, free-text
        warnings) are not sent; the plan's free text travels in the FinalPlan the target holds."""
        final = self._get("final_plan", FinalPlan)
        info = self._get("info", SessionInfo)
        kept = (self.job.mode is Mode.IMPORT and bool(self.source.is_copy)) or self._keeps_source()
        left = [e for e in self._ctx.get("left_behind") or () if isinstance(e, dict)]
        stash = [str(e.get("path")) for e in left if e.get("why") == "stash_secret"]
        secrets = [str(e.get("path")) for e in left if e.get("why") in ("secret", "suspected_secret")]
        other = [
            {"path": str(e.get("path")), "why": str(e.get("why"))}
            for e in left
            if e.get("why") not in ("stash_secret", "secret", "suspected_secret")
        ]
        other += [{"path": str(p), "why": "withheld by source policy"} for p in self._ctx.get("withheld") or ()]
        extra: dict = {}
        if secrets:
            extra["secrets_excluded"] = secrets
        if other:
            extra["not_transferred"] = other
        return dict(
            self._planner().note_parts_from(
                final,
                withheld_stash=stash,
                source_kept=kept,
                instruction=self._ctx.get("instructions") or (),
                pack_time=self._ctx.get("pack_time"),
                title=info.title if info is not None else None,
                extra=extra or None,
            )
        )

    def _keeps_source(self) -> bool:
        """``export --keep`` (O3, contract V36): the bundle is a copy — the source gets no primary lock and is not
        retired; it is released after the bundle is written."""
        return self.job.mode is Mode.EXPORT and bool(getattr(self.job.options, "keep_source", False))

    def _target_preparing(self) -> None:
        self._check_cancel()
        final = self._get("final_plan", FinalPlan)
        req = PrepareRequest(
            capsule=self._get("capsule", CapsuleInfo),
            pack=self._get("pack", PackInfo),
            final_plan_id=self._ctx.get("bundle_plan_id") or final.plan_id,
            source_facts=self._get("source_facts", EnvFacts),
            note_parts=self._note_parts(),
            continue_requested=bool(self.continue_prompt),
        )
        prepared = self._side_effect(
            "target.prepare", lambda: self._await(self.target, self.target.start_prepare(self.job, req))
        )
        self._go(S.TARGET_PREPARED, prepared=from_wire(PreparedInfo, prepared))

    def _target_prepared(self) -> None:
        self._go(S.SOURCE_PREPARING)

    def _restart(self, why: str) -> None:
        row = self.ledger.job(self.job.job_id, Role.CONDUCTOR) or {}
        restarts = int(row.get("restarts") or 0) + 1
        if restarts > self.poll.max_restarts:
            raise RestartLimit(
                "The session kept changing during the handover (3 restarts). Pause work on it and try again.",
                restarts=restarts - 1,
            )
        self.ledger.job_update(self.job.job_id, Role.CONDUCTOR, epoch=self.job.epoch, restarts=restarts)
        self._info("restart", why=why, restarts=restarts)

    def _source_preparing(self) -> None:
        self._check_cancel()
        if self._keeps_source():  # a copy: no primary lock (V36); the leases keep turns out until the release
            self._info("source_kept")
            self._go(S.SOURCE_PREPARED, source_kept=True)
            return
        prepared = self._get("prepared", PreparedInfo)
        raw = self._side_effect(
            "source.prepare", lambda: self._await(self.source, self.source.start_prepare(self.job, prepared))
        )
        res = from_wire(PrepareResult, raw)
        if res.outcome is PrepareOutcome.OK:
            self._go(S.SOURCE_PREPARED)
        elif res.outcome is PrepareOutcome.DELTA:
            if res.delta is None:
                raise BadRequest(
                    "the machine you hand over from reported new messages but did not send them", field="delta"
                )
            deltas = int(self._ctx.get("deltas") or 0) + 1
            if deltas > self.poll.max_deltas:
                raise RestartLimit(
                    "The session kept growing during the handover. Pause work on it and try again.", deltas=deltas - 1
                )
            self._go(S.DELTA_APPLYING, delta=res.delta, deltas=deltas)
        elif res.outcome is PrepareOutcome.STALE_SESSION:
            self._restart("stale_session")
            self._go(S.TARGET_RESETTING)
        elif res.outcome is PrepareOutcome.STALE_WORKTREE:
            self._restart("stale_worktree")
            self._go(S.PACKING, pack=None, pack_moved=False)
        else:  # pragma: no cover - PrepareOutcome has no other member; never read an unknown answer as success
            raise BadRequest(
                f"the machine you hand over from gave an unknown answer ({res.outcome!r})", field="outcome"
            )

    def _delta_applying(self) -> None:
        self._check_cancel()
        delta = self._get("delta", DeltaInfo)
        self._side_effect("move.delta", lambda: self._move(delta.delta_id))
        prepared = self._side_effect(
            "target.apply_delta", lambda: self._await(self.target, self.target.start_apply_delta(self.job, delta))
        )
        self._go(S.SOURCE_PREPARING, prepared=from_wire(PreparedInfo, prepared))

    def _target_resetting(self) -> None:
        self._check_cancel()
        self._side_effect(
            "target.reset_session", lambda: self._await(self.target, self.target.start_reset_session(self.job))
        )
        self._go(S.EXPORTING, capsule=None, staged=None, prepared=None)

    def _source_prepared(self) -> None:
        if not self.ledger.intent_commit(self.job.job_id, self.job.epoch):
            raise Cancelled("cancelled by the user")
        self._go(S.COMMITTING)

    def _committing(self) -> None:
        self._intent("target.commit")
        result = self._await(self.target, self.target.start_commit(self.job), cancellable=False)
        ack = from_wire(CommitAck, result)
        self._done("target.commit", session_id=ack.session_id)
        self._go(S.COMMITTED, ack=ack)

    def _in_doubt(self) -> None:
        """Only terminal target states end IN_DOUBT; ``committing`` keeps the source locked [SK H5].

        ``stall_timeout_s`` bounds the wait from the first IN_DOUBT entry of this run — a commit restarted from here
        and refused again re-enters without restarting the clock (contract V39). An export (the target is a bundle
        on this host, nothing is active anywhere before its commit) is aborted once the user took the session back
        (``reclaim``): a bundle is never written behind that reclaim (R1/D8); its local status is polled at most
        every ``op_max_s``."""
        delay = self.poll.in_doubt_first_s
        if self._in_doubt_since is None:
            self._in_doubt_since = self._clock()
        started = self._in_doubt_since
        bundle = self.job.mode is Mode.EXPORT
        max_delay = min(self.poll.in_doubt_max_s, self.poll.op_max_s) if bundle else self.poll.in_doubt_max_s
        while True:
            if self._clock() - started > float(self.job.options.stall_timeout_s):
                self._record_error(
                    InDoubt(
                        "It is unclear whether the machine you hand over to already took over the session; the "
                        "session stays locked where it came from until that is clear.",
                        waited_s=int(self._clock() - started),
                    )
                )
                self._finish_result(outcome="in_doubt")
                raise _Park()  # the janitor resumes the resolution on the next start (DESIGN §3.6)
            try:
                st = self.target.status(self.job)
                if st.state == "committed":
                    op = (st.ops or {}).get("commit")
                    if op is not None and op.state is OpState.DONE and op.result:
                        result = dict(op.result)
                    else:
                        result = self._await(self.target, self.target.start_commit(self.job), cancellable=False)
                    ack = from_wire(CommitAck, result)
                    self._done("target.commit", session_id=ack.session_id, resolved="in_doubt")
                    self._go(S.COMMITTED, ack=ack)
                    return
                if st.state in ("aborted", "expired"):
                    self._info("in_doubt_resolved", target_state=st.state)
                    self._go(S.ABORTING, abort_reason=f"target_{st.state}")
                    return
                if st.state in TARGET_PRE_COMMIT and self._ctx.get("commit_failed"):
                    # V24: the target never entered its commit and refused it for good — starting it again cannot
                    # succeed. ABORTING asks the target to abort first, which it refuses once it commits.
                    self._info("in_doubt_resolved", target_state=st.state, commit_failed=True)
                    self._go(S.ABORTING, abort_reason="commit_failed")
                    return
                if bundle and st.state in TARGET_PRE_COMMIT and self._source_given_back():
                    # V39: the user reclaimed the session of an export that never committed — abort it (the
                    # bundle's ``abort`` removes the ``.partial``; the release confirms ``reclaimed``)
                    self._info("in_doubt_resolved", target_state=st.state, source="reclaimed")
                    self._go(S.ABORTING, abort_reason="source_reclaimed")
                    return
                if st.state == "prepared":
                    # the commit never started there (lost request): start it again (idempotent), bounded
                    tries = int(self._ctx.get("commit_retries") or 0) + 1
                    if tries <= self.poll.retry_attempts:
                        self._go(S.COMMITTING, commit_retries=tries)
                        return
            except Fenced:
                raise
            except HandoverError:
                pass
            self._sleep(delay)
            delay = min(max_delay, delay * 2)

    def _source_given_back(self) -> bool:
        """The source reports explicitly that its session is active again (``released``/``reclaimed``); any error or
        other state is not that."""
        try:
            return self.source.status(self.job).state in SOURCE_GIVEN_BACK
        except Fenced:
            raise
        except HandoverError:
            return False

    def _committed(self) -> None:
        self._go(S.RETIRING)

    def _retiring(self) -> None:
        """After the commit point only forward (DESIGN §3.4 point 4, §7.5). RETIRED — and so DONE — only on an
        explicit confirmation (contract V37): the retire operation reports a state in ``RETIRE_CONFIRMED``. A
        refusal naming ``released``/``reclaimed`` (the session is active on the source again, DESIGN §3.7) ends
        with the warning that the copies are independent. Everything else — a row another process holds (waited
        out for the stale window), an error, no state or another state — parks the job RETIRING for the janitor;
        the source keeps its primary lock meanwhile (fail-closed). ``export --keep`` releases the source instead."""
        if self._keeps_source():
            raw = self._source_step("source.release", lambda: self.source.start_release(self.job, "kept"))
            if source_state_of(raw) not in SOURCE_GIVEN_BACK:
                self._park_retire(self._unconfirmed("released", raw))
            self._go(S.RETIRED, retire=raw, source_kept=True)
            return
        ack = self._get("ack", CommitAck)
        try:
            raw = self._source_step("source.retire", lambda: self.source.start_retire(self.job, ack))
        except Fenced:
            raise
        except InvalidState as err:
            state = source_state_of(err)
            if state not in SOURCE_GIVEN_BACK or err.details.get("reason") == "stale_epoch":
                self._park_retire(err)
            self._warn(
                f"the session became active again where it came from ({state}) before the handover finished; the "
                "two copies are independent now"
            )
            self._go(S.RETIRED, retire={"state": state})
            return
        state = source_state_of(raw)
        if state in RETIRE_CONFIRMED:
            self._go(S.RETIRED, retire=raw)
            return
        if state in SOURCE_GIVEN_BACK:
            self._warn(
                f"the session became active again where it came from ({state}) before the handover finished; the "
                "two copies are independent now"
            )
            self._go(S.RETIRED, retire=raw)
            return
        self._park_retire(self._unconfirmed("retired", raw))

    def _source_step(self, step: str, start: Callable[[], OpStatus]) -> dict:
        """One source operation after the commit point (retire, or the release of a kept source), journaled and
        retried: a row another process holds is waited out for the stale window (V38), transient failures are
        repeated ``retire_attempts`` times; then — or on any other failure — the job parks (``_park_retire``).
        Raises ``Fenced`` and refusals (``InvalidState``) for the caller to judge."""
        attempt = 0
        while True:
            try:
                return self._side_effect(step, lambda: self._await(self.source, start(), cancellable=False))
            except Fenced:
                raise
            except InvalidState as err:
                if not is_busy_elsewhere(err):
                    raise
                if self._wait_busy():
                    continue
                attempt += 1
                if attempt >= self.poll.retire_attempts:
                    self._park_retire(err)
                self._backoff(attempt)
            except HandoverError as err:
                attempt += 1
                if attempt >= self.poll.retire_attempts or not is_transient(err):
                    self._park_retire(err)
                self._backoff(attempt)

    def _unconfirmed(self, expected: str, raw: object) -> InvalidState:
        state = source_state_of(raw)
        return InvalidState(
            f"the machine you hand over from did not confirm that the session is "
            f"{_CONFIRM_WORD.get(expected, expected)} there (it reports {state or 'no state'})",
            reason="not_confirmed",
            state=state,
            expected=expected,
        )

    def _park_retire(self, err: HandoverError) -> None:
        """Leave the job RETIRING for the janitor (DESIGN §3.6 row COMMITTED/RETIRING): never DONE without the
        source's confirmation (V37)."""
        self._record_error(err)
        self._finish_result(outcome="active_source_pending")
        raise _Park() from err

    def _retired(self) -> None:
        """CONTINUING only when the source confirmed its retirement (``RETIRE_CONFIRMED``): a source that took the
        session back during the retire (``released``/``reclaimed``) is active again, and an unattended turn on the
        target would make two working copies (R10, review M27). The job ends DONE and says why nothing started."""
        if not self.continue_prompt:
            self._go(S.DONE)
            return
        state = source_state_of(self._ctx.get("retire"))
        if state in RETIRE_CONFIRMED:
            self._go(S.CONTINUING)
            return
        message = (
            f"the session was taken back where it came from ({state or 'not handed over'}), so no turn starts on the "
            "machine it was handed over to"
        )
        self._warn(f"no turn was started: {message}")
        error = {"code": "continue_refused", "message": message, "details": {"reason": "source_given_back"}}
        self._note(**{"continue": to_wire(ContinueResult(started=False)) | {"error": error}})
        self._go(S.DONE)

    def _continuing(self) -> None:
        if self._ctx.get("continue") is None:
            try:
                res = self.target.continue_session(self.job, self.continue_prompt or "")
                self._note(**{"continue": to_wire(res)})
            except Fenced:
                raise
            except HandoverError as err:
                self._warn(f"the session was handed over, but no turn was started there ({err.code})")
                error = {"code": err.code, "message": err.message, "details": dict(err.details)}
                self._note(**{"continue": to_wire(ContinueResult(started=False)) | {"error": error}})
        self._go(S.DONE)

    def _aborting(self) -> None:
        """``target.abort``, then ``source.release`` (DESIGN §3.2). ABORTED only when both confirm explicitly: the
        target returned (or does not know the job) and the release reports ``released``/``reclaimed``. A target
        that is committing or committed sends the job back to IN_DOUBT; every other refusal (a row another process
        holds, a stale epoch, …) is raised — retried, then parked for the janitor — and never a reason to release
        the source behind the target's back (V37).

        A side the job never reached holds nothing for it (review M2, L3-F11 at the root): without a journaled
        ``target.open_job`` intent the target never saw the job, without ``source.lock`` the source was never
        locked. Their abort/release is still tried once (it tidies a local participant row), but its failure — an
        unreachable peer, a gateway without the routes — is no reason to keep the job ``aborting`` for ever. A pull
        source that opened the job at FACTS keeps its participant row then; that side's registry stops counting it
        after ``participant_idle_timeout`` and ends it after ``staging_ttl`` (review R2-M1).

        ``cancel --force`` (``force_abort``) lets the side on the peer stay unconfirmed (``_leave_on_peer``); the side
        on this host never does."""
        reason = str(self._ctx.get("abort_reason") or "aborted")
        target_seen = self._intended("target.open_job")
        try:
            self._side_effect("target.abort", lambda: self.target.abort(self.job, reason))
        except Fenced:
            raise
        except InvalidState as err:
            if err.details.get("state") in ("committing", "committed"):
                self._info("abort_refused_by_target", target_state=err.details.get("state"))
                self._go(S.IN_DOUBT)
                return
            if target_seen:
                self._leave_on_peer("target", err)
            else:
                self._done("target.abort", target="never_opened", error=err.code)
        except NotFound:
            pass
        except HandoverError as err:
            if target_seen:
                self._leave_on_peer("target", err)
            else:
                self._done("target.abort", target="never_opened", error=err.code)
        locked = self._intended("source.lock")
        self._intent("source.release")
        raw: object = None
        try:
            started = self.source.start_release(self.job, reason)
        except Fenced:
            raise
        except NotFound as err:
            # L3-F11: the source does not know the job — it never opened it (it refused at FACTS, e.g.
            # ``rate_limited``), so it holds nothing for it, which is what a release confirms. Only the refusal of
            # the release request counts; a lost operation while polling it stays an error. The job's error stays
            # the cause, not "not found". A job that asked the source to lock was opened there: "not found" then
            # says nothing about its session (a new pairing of the device, a lost ledger) — no confirmation (V37).
            if locked:
                self._leave_on_peer("source", err)
            else:
                self._done("source.release", source="not_found")
                raw = {"state": "released"}
        except HandoverError as err:
            if locked:
                self._leave_on_peer("source", err)
            else:
                self._done("source.release", source="never_locked", error=err.code)
                raw = {"state": "released"}
        else:
            try:
                raw = self._await(self.source, started, cancellable=False)
            except Fenced:
                raise
            except HandoverError as err:
                if locked:
                    self._leave_on_peer("source", err)
                else:
                    self._done("source.release", source="never_locked", error=err.code)
                    raw = {"state": "released"}
            else:
                self._done("source.release")
        if raw is not None and source_state_of(raw) not in SOURCE_GIVEN_BACK:
            if locked:
                self._leave_on_peer("source", self._unconfirmed("released", raw))
            else:
                self._info("release_unconfirmed_never_locked", state=source_state_of(raw))
        for warning in (raw.get("warnings") if isinstance(raw, dict) else None) or ():
            self._warn(f"on the machine you hand over from: {str(warning)[:300]}")
        self._go(S.ABORTED)

    def _leave_on_peer(self, side: str, err: HandoverError) -> None:
        """The abort (``side="target"``) or release (``"source"``) of a side the job reached did not confirm: raise
        ``err`` (retried, then parked for the janitor) — unless ``cancel --force`` runs (``force_abort``) and ``side``
        is the one on the peer (``PEER_SIDE``). A side on this host never stays unconfirmed, and a target only while it
        cannot hold an active copy: no ``intent: commit`` was journaled (never two active copies). Then the job goes on
        to ABORTED and the warning names what may remain on the peer; ``result.forced`` lists the sides left
        unconfirmed."""
        if not self._forced or PEER_SIDE.get(self.job.mode) != side:
            raise err
        if side == "target" and self._commit_intended():
            raise err
        peer = self.job.peer.name if self.job.peer is not None else "the other machine"
        if side == "target":
            text = (
                f"{peer} did not confirm the cancel ({err.code}): what it already received for this handover may stay "
                f"there, hidden, until its time limit for unfinished handovers runs out; /handover status on {peer} "
                "shows it."
            )
        else:
            text = (
                f"{peer} did not confirm that it gave the session back ({err.code}): if the session is still locked "
                f"there, /handover reclaim on {peer} takes it back (add --force if it says a handover is finishing)."
            )
        entry = {"side": side, "code": err.code, "message": err.message[:300], "note": text}
        left = [*list(self._ctx.get("forced") or []), entry]
        self._info("abort_left_on_peer", side=side, error=err.code)
        self._note(forced=left)
        self._warn(text)
