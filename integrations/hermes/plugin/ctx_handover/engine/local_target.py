"""The in-process target participant (layer L6, stdlib only; INTERFACES §4.5, DESIGN §3.3–§3.4, §6, §8.6, §9, §11).

``LocalTarget`` implements ``TargetAPI`` on the machine where the session shall continue — called by a local
conductor (pull, import) or through the registry by a remote one (push). Its core is the two-phase commit:

* ``negotiate`` decides destinations and **checks the disk before anything is transferred** (``free < need ×
  1.1`` ⇒ ``insufficient_storage``) [SK M3, BX M3].
* ``start_prepare`` does the heavy, failure-prone work invisibly: workspace items into partial directories /
  namespaced refs (``materialize.WorkspaceTxn``), the session imported **hidden**, hashes verified, the note
  composed. The ``prepared`` vote is the target's prepare point.
* ``start_commit`` is an asynchronous operation of journaled sub-steps, each with an inverse (DESIGN §3.4):
  c1 workspace items → c2 session cwd → c3 HERMES_HOME files → c4 side state → c5 arrival row → c6 **unhide** →
  c7 ``committed`` (point of no return). A failing forward step switches the journal to ``rollback`` and undoes
  the done steps in reverse; the operation ends ``aborted``. A crash continues in the journaled direction
  (``recover``); a rollback step that fails is recorded as ``needs_attention`` and the session stays hidden.
  ``committing`` cannot be aborted from outside [SK H5].

Working data is journaled on the job's ``target`` row. The B/D/E/F functions are reached through ``ports``
(default: the real modules, imported lazily; unit tests may pass stand-ins).

Workspace transaction (contract X11): ``materialize.WorkspaceTxn(…, cfg=, rules=)``; its ``snapshot()`` is journaled
after PREPARE and as the result of every c1/c3 step (forward and inverse). Any process rebuilds the transaction
with ``WorkspaceTxn.restore(snapshot, …)`` and continues the commit in the journaled direction — steps already
journaled ``done`` never run again. Step names come from E (``c1:<item_id>``) unchanged (W021).

Import (contract X02): the target negotiates destinations for the bundle's plan (its decisions, its own id); the
conductor recomputes the bundle FinalPlan's id and sends it as ``PrepareRequest.final_plan_id``; ``prepare``
accepts a pack only when it belongs to that id.
"""

from __future__ import annotations

import contextlib
import dataclasses
import os
import shutil
import stat
import time
from collections.abc import Callable, Mapping, Sequence
from datetime import datetime
from pathlib import Path
from types import SimpleNamespace

from . import CAPABILITIES_V1, PROTOCOL, WIRE_MAJOR, WIRE_MINOR
from .contracts import JobContext
from .errors import (
    HandoverError,
    ImportFailed,
    InsufficientStorage,
    InvalidState,
    NotFound,
    PayloadTooLarge,
    VerifyFailed,
)
from .ids import ULID_RE
from .jsonutil import canonical_bytes, from_wire, loads_bounded, sha256_hex, to_wire
from .ledger import (
    JOURNAL_KEEP_S,
    STALE_OWNER_S,
    TERMINAL,
    Fenced,
    Ledger,
    folder_number,
    private_dir,
    process_owner,
)
from .model import (
    CapsuleInfo,
    CommitAck,
    Conflict,
    ContinueResult,
    DeltaInfo,
    DestMode,
    EnvFacts,
    FinalPlan,
    Hello,
    HermesPaths,
    HostFacts,
    Include,
    ItemKind,
    ItemRole,
    Limits,
    MapRow,
    Mode,
    OpStatus,
    ParticipantStatus,
    PathMapEntry,
    PlanItem,
    PreparedInfo,
    PrepareRequest,
    Progress,
    ResourcePlan,
    Role,
    TargetDecision,
)
from .ops import OpRunner, error_dict
from .paths import expand_handover_root, under_any
from .policy import HERMES_FILE_KINDS, PolicyConfig, check_target_dest

HOOK_KIND = "hook_outputs"
"""``hermes_files.HOOK_OUTPUTS`` (that module is a port, loaded lazily): the session-file kind whose old folders the
path map names (M10)."""
MAX_DOC_BYTES = 64 * 1024 * 1024
DISK_MARGIN = 1.1
QUOTA_MARGIN = 1.1
"""Staging quota per job on the receiving side: ``need_bytes`` + 10 % (DESIGN §4.7, R28), the need capped at this
host's ``max_total_bytes`` + ``max_session_bytes`` (R6-B)."""
STATE_DB_FACTOR = 3.5
"""A capsule needs its blocks plus ≈ 3.5 × its size in ``state.db`` (DESIGN §8.6, [RB §B8])."""

CAPSULE_BYTES_PER_TOKEN = 16
"""Capsule bytes per token of the plan's estimate: ≈ 4 characters per token, × 4 for row metadata, tool calls,
``api_content`` sidecars and JSON framing (DESIGN §6.2 example: 980 k tokens ⇒ 12.8 MB capsule)."""
CAPSULE_FIXED_BYTES = 1024 * 1024


def purge_reports(ledger: Ledger, data_dir: Path, *, keep_s: float = JOURNAL_KEEP_S) -> int:
    """Janitor (BUILD-ORDER §6 Nr. 21 "reports … 30 days", review H4): note reports (``reports/<job>.md``, written by
    ``_compose_note``: paths, file names, the model's text) older than ``keep_s`` whose job has no active row on this
    host. Age is the file's modification time (written at prepare, rewritten with a delta) against the ledger's
    clock; only files named like a report (``<ULID>.md``, never a link) are considered. Returns how many went."""
    cutoff = ledger.now() - float(keep_s)
    try:
        entries = list(os.scandir(Path(data_dir) / "reports"))
    except OSError:
        return 0
    removed = 0
    for entry in entries:
        job_id = entry.name[:-3] if entry.name.endswith(".md") else ""
        if not ULID_RE.match(job_id) or not entry.is_file(follow_symlinks=False):
            continue
        try:
            if entry.stat(follow_symlinks=False).st_mtime >= cutoff:
                continue
        except OSError:
            continue
        rows = [(role, ledger.job(job_id, role)) for role in Role]
        if any(row is not None and row["state"] not in TERMINAL[role] for role, row in rows):
            continue
        with contextlib.suppress(FileNotFoundError):
            os.unlink(entry.path)
            removed += 1
    return removed


def capsule_estimate(approx_tokens: int) -> int:
    """Upper estimate of the capsule's block bytes before it exists (disk check and staging quota, §8.6, R28)."""
    return max(0, int(approx_tokens)) * CAPSULE_BYTES_PER_TOKEN + CAPSULE_FIXED_BYTES


def default_target_ports() -> SimpleNamespace:
    """The real B/D/E/F modules (layer 2 wiring); imported lazily so the module loads without them."""
    from . import (
        ctxrecords,
        envfacts,
        gitops,
        hermes_files,
        materialize,
        note,
        pathmap,
        plan,
        session_export,
        session_import,
    )

    return SimpleNamespace(
        ctxrecords=ctxrecords,
        envfacts=envfacts,
        gitops=gitops,
        hermes_files=hermes_files,
        materialize=materialize,
        note=note,
        pathmap=pathmap,
        plan=plan,
        session_export=session_export,
        session_import=session_import,
    )


def _digest(*parts: object) -> str:
    return sha256_hex(canonical_bytes([p if not dataclasses.is_dataclass(p) else to_wire(p) for p in parts]))


class QuotaSink:
    """The block sink of one target job: every newly stored byte is charged against the job's staging quota
    (``need_bytes`` of the confirmed plan + 10 %, R28); a peer can never store more than the plan allows."""

    def __init__(self, store, ledger: Ledger, job_id: str) -> None:
        self._store, self._ledger, self._job_id = store, ledger, job_id

    def _charge(self, nbytes: int) -> None:
        if nbytes <= 0:
            return
        ok, used, quota = self._ledger.quota_charge(self._job_id, Role.TARGET, nbytes)
        if not ok:
            if quota < 0:
                raise InvalidState(
                    "the machine you hand over to has no confirmed plan for this handover", reason="no_quota"
                )
            raise InsufficientStorage(
                "The machine you hand over from sent more data than the confirmed plan allows.",
                reason="job_quota",
                quota_bytes=quota,
                used_bytes=used,
                request_bytes=nbytes,
            )

    def put_manifests(self, manifests) -> int:
        new = [m for m in manifests if not self._has_manifest(m.object_id)]
        self._charge(sum(256 + 70 * len(m.blocks) for m in new))
        stored = self._store.put_manifests(manifests)
        self._ledger.job_objects_add(self._job_id, [m.object_id for m in manifests])  # GC keeps them (§5.1)
        return stored

    def _has_manifest(self, object_id: str) -> bool:
        try:
            self._store.manifests([object_id])
        except HandoverError:
            return False
        return True

    def missing(self, ids):
        return self._store.missing(ids)

    def write_blocks(self, frames):
        frames = list(frames)
        new_ids = set(self._store.missing([bid for bid, _raw in frames]))
        self._charge(sum(len(raw) for bid, raw in frames if bid in new_ids))
        return self._store.write_blocks(frames)

    def manifests(self, ids):
        return self._store.manifests(ids)

    def read_blocks(self, ids):
        return self._store.read_blocks(ids)


def _no_row(_remote_path: str, _direction: str) -> None:
    return None


def _existing_ancestor(path: Path) -> Path:
    p = path
    while not p.exists():
        if p.parent == p:
            break
        p = p.parent
    return p


class LocalTarget:
    """``TargetAPI`` over this machine's session store and write roots (see module docstring)."""

    def __init__(
        self,
        *,
        ledger: Ledger,
        store,
        db_factory: Callable,
        hermes: HermesPaths,
        host: HostFacts,
        config: dict,
        ops: OpRunner,
        git,
        provider_usable: Callable[[str, dict], bool],
        continuation,
        redact: Callable[[str], str],
        source_peer_id: str | None,
        peer_verified: bool,
        policy: PolicyConfig,
        ports: SimpleNamespace | None = None,
        clock: Callable[[], float] | None = None,
        data_dir: Path | None = None,
        disk_usage: Callable = shutil.disk_usage,
        instance_name: str = "",
        settings: dict | None = None,
        peer_name: str | None = None,
        remote_driven: bool = False,
    ) -> None:
        self.ledger = ledger
        self.store = store
        self.db_factory = db_factory
        self.hermes = hermes
        self.host = host
        self.config = config
        self.ops = ops
        self.git = git
        self.provider_usable = provider_usable
        self.continuation = continuation
        self.redact = redact
        self.source_peer_id = source_peer_id
        self.exporter_id: str | None = None
        """The instance id in an imported handover file that no paired device signed."""
        self.peer_verified = peer_verified
        self.policy = policy
        self._ports = ports
        self._clock = clock or time.time
        self.data_dir = Path(data_dir) if data_dir else Path(hermes.home) / "plugin-data" / "ctx_handover"
        self.disk_usage = disk_usage
        self.instance_name = instance_name or host.profile
        self.settings = dict(settings or {})
        self.peer_name = peer_name
        self.remote_driven = bool(remote_driven)

    # -- plumbing ------------------------------------------------------------------------------------------------
    @property
    def ports(self) -> SimpleNamespace:
        if self._ports is None:
            self._ports = default_target_ports()
        return self._ports

    def _ensure_job(self, job: JobContext) -> None:
        if self.ledger.job(job.job_id, Role.TARGET) is None:
            peer_id = job.peer.peer_id if job.peer is not None else None
            self.ledger.create_job(job.job_id, Role.TARGET, job.mode, peer_id, {"role": "target", "local": True})

    def _epoch(self, job: JobContext) -> int:
        self._ensure_job(job)
        epoch = self.ledger.claim_owner(job.job_id, Role.TARGET, process_owner(), STALE_OWNER_S)
        if epoch is None:
            raise InvalidState(
                "another process on this machine is already working on this handover",
                reason="busy_elsewhere",
                retryable=True,
            )
        return epoch

    def _row(self, job: JobContext) -> dict:
        row = self.ledger.job(job.job_id, Role.TARGET)
        if row is None:
            raise NotFound(f"handover job {job.job_id} not found")
        return row

    def _ctx(self, job_id: str) -> dict:
        out: dict = {}
        for ev in self.ledger.events(job_id, Role.TARGET):
            data = ev["data"] or {}
            if isinstance(data.get("ctx"), dict):
                out.update(data["ctx"])
        return out

    def _remember(self, job: JobContext, **values: object) -> None:
        enc = {k: (to_wire(v) if dataclasses.is_dataclass(v) else v) for k, v in values.items()}
        self.ledger.event(job.job_id, Role.TARGET, "ctx", {"ctx": enc}, epoch=self._epoch(job))

    def _go(self, job: JobContext, expect, to: str, **ctx: object) -> None:
        enc = {k: (to_wire(v) if dataclasses.is_dataclass(v) else v) for k, v in ctx.items()}
        self.ledger.transition(job.job_id, Role.TARGET, expect, to, {"ctx": enc} if enc else {}, epoch=self._epoch(job))

    def _start(
        self, job: JobContext, op: str, digest: str, fn, *, restart_failed: bool = False, exclusive: bool = False
    ) -> OpStatus:
        self._epoch(job)
        return self.ops.start(
            job.job_id, op, _digest(op, digest), fn, restart_failed=restart_failed, exclusive=exclusive
        )

    def _staging(self, job_id: str) -> Path:
        return private_dir(self.data_dir / "staging" / job_id)

    def _read_doc(self, object_id: str) -> dict:
        with self.store.open_object(object_id) as fh:
            data = fh.read(MAX_DOC_BYTES + 1)
        doc = loads_bounded(data, max_bytes=MAX_DOC_BYTES)
        if not isinstance(doc, dict):
            raise VerifyFailed("document is not an object", object_id=object_id)
        return doc

    def _remote_driven(self, job: JobContext) -> bool:
        """Whether a paired device drives this job: this instance serves wire requests (the participant registry's
        factory builds it with ``remote_driven``), or the job's row was opened over the wire — route #7 never records
        ``params.local``, also not in a row written before it checked the mode. Never derived from the mode or
        another field the device sends (review R6-A: a push-only device opened a target as ``pull``)."""
        if self.remote_driven:
            return True
        row = self.ledger.job(job.job_id, Role.TARGET)
        return row is None or (row.get("params") or {}).get("local") is not True

    # -- TargetAPI -----------------------------------------------------------------------------------------------
    def hello(self) -> Hello:
        return Hello(
            protocol=PROTOCOL,
            majors=(WIRE_MAJOR,),
            minor=WIRE_MINOR,
            instance_id=self.ledger.instance_id(),
            listener_pubkey="",
            plugin_version=self.host.plugin_version,
            hermes_version=self.host.hermes_version,
            name=self.instance_name,
            capabilities=frozenset(CAPABILITIES_V1 - {"operator.v1"}),
            limits=Limits(),
        )

    def open_job(self, job: JobContext) -> None:
        self._ensure_job(job)

    def facts(self, job: JobContext, source_facts: EnvFacts) -> EnvFacts:
        """This host's facts; the tool names the source saw in its transcript are looked up here too (W084)."""
        self._ensure_job(job)
        seen = sorted((source_facts.tools_seen or {}) if source_facts is not None else ())
        tf = self.ports.envfacts.probe(
            instance_name=self.instance_name,
            options=job.options,
            host=self.host,
            config=self.config,
            tools_seen=seen,
            capabilities=self.hello().capabilities,
            cfg=self.policy,  # R29: the write-root check runs with this host's own policy
        )
        self._remember(job, source_facts=source_facts, target_facts=tf)
        return tf

    def _facts(self, job: JobContext) -> tuple[EnvFacts | None, EnvFacts | None]:
        ctx = self._ctx(job.job_id)
        sf = from_wire(EnvFacts, ctx["source_facts"]) if ctx.get("source_facts") else None
        tf = from_wire(EnvFacts, ctx["target_facts"]) if ctx.get("target_facts") else None
        return sf, tf

    def _peer_key(self) -> str:
        """The workspace-map peer of this job's source: the paired peer, else the machine that wrote the handover file
        as the file names it (two of them can have a folder of the same path), else ``local``."""
        return self.source_peer_id or (f"file:{self.exporter_id}" if self.exporter_id else "local")

    def _lookup(self) -> Callable[[str, str], MapRow | None]:
        """``pathmap``'s map lookup bound to the job's source peer (contract X10): ``out`` = a path this host handed
        to that peer earlier (return trip), ``in`` = a path received from it before."""
        peer_id = self._peer_key()
        return lambda remote_path, direction: self.ledger.map_find(peer_id, remote_path, direction)

    def _map_rows(self, dest: str, item: PlanItem, pack: dict | None = None) -> tuple[MapRow | None, MapRow | None]:
        """What this host's ``out`` and ``in`` rows say about ``dest`` and the folder ``item`` comes from: the state a
        return or an update starts from. Another folder of the peer that went to or came from ``dest`` is no base.

        A row that a plugin before 0.1.9 wrote does not say everything a return has to know; the ledger does
        (``materialize.older_out_state``): the answer of the peer is kept with the source's hold.

        The peer's folder may have changed places with another copy since. ``pack`` (the pack item) tells: it names the
        handovers the folder there took part in (``copy_of``), and the folder (``folder``, kept in the ``in`` row as
        ``from``: the job of an import is this host's own, the exporter does not know its id). What it does not vouch
        for goes elsewhere (``unsure``); a plugin before 0.1.9 vouches for nothing and is taken at its word. Until the
        pack is here, a later row of another folder there with another content is reason enough."""
        ws, peer_id = self.ports.materialize, self._peer_key()
        out_row = self.ledger.map_out(dest, peer_id, item.source_path)
        in_row = self.ledger.map_in(dest, peer_id, item.source_path)
        base = out_row or in_row
        if base is None:
            return out_row, in_row
        state, said = base.state if isinstance(base.state, dict) else {}, {}
        if out_row is not None:
            hold = self.ledger.source_state(out_row.last_job_id) or {}
            said = ws.older_out_state(out_row, hold.get("ack"), hold.get("at"))
        later = [
            r
            for r in self.ledger.map_by_local(dest)
            if r.peer_id == peer_id and r.remote_path != item.source_path and (r.at or 0) >= (base.at or 0)
        ]
        other = False
        if pack is not None and "left" in pack:
            jobs = pack.get("copy_of")
            came = state.get("from") if base.direction == "in" else None
            other = not (isinstance(jobs, list) and base.last_job_id in jobs) and (
                came is None or came != pack.get("folder")
            )
        if other or not all(ws.same_state(r, base) for r in later):
            said["unsure"] = ws.ANOTHER_COPY
        elif pack is not None and in_row is not None and "packed_at" in (in_row.state or {}):
            at = pack.get("packed_at")  # two handover files can come in the wrong order, and an interrupted job late
            if not isinstance(at, (int, float)) or at < in_row.state["packed_at"]:
                said["unsure"] = ws.AN_OLDER_ONE
        if said:
            base = dataclasses.replace(base, state={**state, **said})
        return (base, in_row) if out_row is not None else (None, base)

    def _fallback_for(self, job: JobContext, item: PlanItem, sf: EnvFacts | None, tf: EnvFacts | None, now):
        """``assess``'s fallback for one item: extras go to ``<workspace_root>/_handover/<job6>/<home-relative>``
        (W102, the extras rule of ``pathmap``), everything else to ``pathmap.fallback_dest``."""
        p = self.ports

        def generic(d: str) -> str:
            return p.pathmap.fallback_dest(  # cfg: this host's home, Hermes home and denylist (V35, R29)
                d,
                now=now,
                workspace_root=job.options.workspace_root,
                allow_roots=job.options.allow_roots,
                cfg=self.policy,
            )

        if item.kind not in (ItemKind.EXTRA_FILE, ItemKind.EXTRA_DIR) or sf is None or tf is None:
            return generic
        extra, _reason = p.pathmap.choose_dest(
            item,
            source_facts=sf,
            target_facts=tf,
            lookup=_no_row,
            options=job.options,
            local_choice=False,
            job_id=job.job_id,
            cfg=self.policy,
        )
        return lambda d: generic(extra) if os.path.lexists(os.path.expanduser(extra)) else extra

    def negotiate(self, job: JobContext, plan: ResourcePlan) -> FinalPlan:
        """Destinations, modes, conflicts and the disk check — before any byte moves (DESIGN §8.6)."""
        p = self.ports
        self._ensure_job(job)
        sf, tf = self._facts(job)
        if tf is None:
            tf = self.facts(job, sf) if sf is not None else None
        tmp = private_dir(self._staging(job.job_id) / "assess")
        now = datetime.fromtimestamp(self._clock())
        decisions: list[TargetDecision] = []
        items = [i for i in plan.items if i.include is not Include.NO]
        local_choice = not self._remote_driven(job)  # destinations a counterpart typed stay inside allow_roots (R19)
        chosen = p.pathmap.choose_all(
            items,
            source_facts=sf,
            target_facts=tf,
            lookup=self._lookup(),
            options=job.options,
            local_choice=local_choice,
            job_id=job.job_id,
            cfg=self.policy,
        )
        probe = p.gitops.GitProbe(self.git, profile="received")
        for item, (dest, reason) in zip(items, chosen, strict=True):
            out_row, in_row = self._map_rows(dest, item)
            a = p.materialize.assess(
                item,
                dest,
                git=self.git,
                probe=probe,
                out_row=out_row,
                tree_fingerprint=in_row.state if in_row is not None and isinstance(in_row.state, dict) else None,
                target_facts=tf,
                fallback=self._fallback_for(job, item, sf, tf, now),
                tmp=tmp,
                cfg=self.policy,
                recorded=out_row is not None or in_row is not None or reason == "return-mapping",
                local_choice=reason == "user" and local_choice,
            )
            final_dest = a.conflict.fallback_dest if a.conflict is not None else dest
            decisions.append(
                TargetDecision(
                    item_id=item.item_id,
                    dest=final_dest,
                    mode=a.mode,
                    reason=reason,
                    conflict=a.conflict,
                    git_have=tuple(a.git_have),
                    need_bytes=int(a.need_bytes),
                    warnings=tuple(a.warnings),
                )
            )
        self._keep_apart(items, decisions, lambda i, d: self._fallback_for(job, i, sf, tf, now)(d))
        self._check_total(job, plan, decisions)
        need, free, short = self._disk_check(decisions, plan)
        if short is not None:
            path, need_b, free_b = short
            raise InsufficientStorage(
                f"{self.instance_name} needs {need_b / 1024**3:.1f} GiB free in {path}, has "
                f"{free_b / 1024**3:.1f} GiB. Nothing was transferred.",
                need_bytes=need_b,
                free_bytes=free_b,
                path=path,
            )
        final = FinalPlan(
            plan_id="",
            plan=plan,
            decisions=tuple(decisions),
            need_bytes=need,
            free_bytes=free,
            model_change=self._model_change(job, sf),
        )
        final = dataclasses.replace(final, plan_id=p.plan.plan_id(p.plan.final_doc(final)))
        self._remember(job, final_plan=final)
        # the sizes behind ``need`` are the counterpart's declaration (``size_estimate``, ``approx_tokens``): staging
        # stays within what this host accepts for one handover, its own ``max_total_gb`` + ``max_session_mb`` (R6-B)
        limit = int(job.options.max_total_bytes) + int(job.options.max_session_bytes)
        self.ledger.quota_set(job.job_id, Role.TARGET, int(min(need, limit) * QUOTA_MARGIN))
        row = self._row(job)
        if row["state"] in ("open", "negotiated"):
            self._go(job, ("open", "negotiated"), "negotiated")
        return final

    def _keep_apart(
        self, items: Sequence[PlanItem], decisions: list[TargetDecision], fallback: Callable[[PlanItem, str], str]
    ) -> None:
        """Two items never update in place where one folder lies in the other (two folders the conversation searched, or
        one with a repository in it): each would take what the other puts there for a change, or for its own. The
        repository keeps its place, of two folders the first; ``decisions`` is changed."""
        kept: list[Path] = []
        ci = self.policy.case_insensitive
        for n in sorted(range(len(items)), key=lambda n: items[n].kind is not ItemKind.GIT_REPO):
            d, dest = decisions[n], Path(decisions[n].dest)
            if d.mode not in (DestMode.UPDATE, DestMode.RETURN):
                continue
            around = [k for k in kept if under_any(k, [dest], case_insensitive=ci)]
            if items[n].kind is ItemKind.GIT_REPO or not (around or under_any(dest, kept, case_insensitive=ci)):
                kept.append(dest)
                continue
            why = "another folder of this handover, in it or around it, goes back to its place"
            alt = fallback(items[n], d.dest)
            decisions[n] = dataclasses.replace(d, dest=alt, mode=DestMode.FRESH, conflict=Conflict("overlap", why, alt))

    def _check_total(self, job: JobContext, plan: ResourcePlan, decisions) -> None:
        """``max_total_gb`` per handover, checked at negotiation (DESIGN §9.4, §10.2; review R6-B), together with
        ``max_session_mb`` for the session: the declared size of every confirmed item that travels plus the capsule
        estimate. Proposals count once they are confirmed (the conductor negotiates the confirmed plan again); a git
        item this host already has commits of (``git_have``) travels as an incremental pack of unknown size and is
        bounded by the staging quota only. A larger handover is refused before a byte moves instead of failing at
        the quota in the middle of the transfer."""
        limit = int(job.options.max_total_bytes) + int(job.options.max_session_bytes)
        sizes = {i.item_id: max(0, int(i.size_estimate)) for i in plan.items if i.include is Include.YES}
        declared = capsule_estimate(plan.approx_tokens) + sum(
            sizes.get(d.item_id, 0) for d in decisions if d.mode is not DestMode.SKIP and not d.git_have
        )
        if declared > limit:
            raise PayloadTooLarge(
                f"This handover is {declared / 1024**3:.1f} GiB, but {self.instance_name} accepts at most "
                f"{job.options.max_total_bytes / 1024**3:.1f} GiB of files (its setting max_total_gb) and "
                f"{job.options.max_session_bytes / 1024**2:.0f} MiB of conversation per handover. Nothing was sent. "
                f"Raise max_total_gb on {self.instance_name}, or hand over less (--exclude, --no-workspace).",
                bytes=declared,
                max_bytes=limit,
                setting="max_total_gb",
            )

    def _disk_check(self, decisions, plan: ResourcePlan) -> tuple[int, dict[str, int], tuple | None]:
        """Need per filesystem: items at their destination, the capsule (blocks + state.db) in the data dir."""
        by_dev: dict[int, dict] = {}

        def add(path: Path, need: int) -> None:
            anchor = _existing_ancestor(path)
            dev = os.stat(anchor).st_dev
            slot = by_dev.setdefault(dev, {"path": str(anchor), "need": 0})
            slot["need"] += max(0, int(need))

        for d in decisions:
            if d.mode is not DestMode.SKIP:
                add(Path(os.path.expanduser(d.dest)), d.need_bytes)
        capsule_bytes = capsule_estimate(plan.approx_tokens)
        add(self.data_dir, int(capsule_bytes * (1 + STATE_DB_FACTOR)))
        free: dict[str, int] = {}
        short = None
        total = 0
        for slot in by_dev.values():
            avail = int(self.disk_usage(slot["path"]).free)
            free[slot["path"]] = avail
            total += slot["need"]
            if short is None and avail < slot["need"] * DISK_MARGIN:
                short = (slot["path"], int(slot["need"] * DISK_MARGIN), avail)
        return total, free, short

    def _model_change(self, job: JobContext, sf: EnvFacts | None) -> dict | None:
        """``model_change`` of the FinalPlan exactly as B's ``map_model`` reports it (contract X04), for the model
        and provider the source reported; the import re-maps the tip row itself (``plan_import``)."""
        if sf is None:
            return None
        row = {"model": sf.host.model, "model_config": {"provider": sf.host.provider} if sf.host.provider else None}
        _fields, change = self.ports.session_import.map_model(
            row, job.options.model_mapping, job.options.model, self.config, self.provider_usable
        )
        return change

    def _final(self, job: JobContext) -> FinalPlan:
        raw = self._ctx(job.job_id).get("final_plan")
        if raw is None:
            raise InvalidState("the plan must be agreed before this step", reason="no_plan")
        return from_wire(FinalPlan, raw)

    def _cwd_for(
        self, final: FinalPlan, workspace_root: str, actual: Mapping[str, str] | None = None
    ) -> Callable[[str | None], str]:
        """Session cwd on this side: the source cwd mapped into the primary item's destination, else the
        handover root (R11: always derived from the session row, never from ``ctx.session_cwd()``). ``actual`` =
        where PREPARE put each item (``WorkspaceTxn.dests``: a conflict found there ⇒ the fallback, L3-F23)."""
        primary: PlanItem | None = next((i for i in final.plan.items if i.role is ItemRole.PRIMARY), None)
        dests = {d.item_id: d.dest for d in final.decisions} | dict(actual or {})

        def cwd_for(source_cwd: str | None) -> str:
            if primary is not None and primary.item_id in dests and source_cwd:
                return self.ports.pathmap.map_cwd(source_cwd, primary, dests[primary.item_id])
            return self._workspace_root(workspace_root)

        return cwd_for

    def _workspace_root(self, spec: str) -> str:
        """The configured ``workspace_root`` as this host writes it — the rule the policy's ``allow_roots`` and the
        facts use (``paths.expand_handover_root``, R29): the default ``~/hermes-handover`` inside the Hermes home
        is ``<HERMES_HOME>/handover-workspaces``. Without a policy (stand-ins) the plain expansion."""
        cfg = self.policy
        if cfg is None:
            return os.path.expanduser(spec)
        try:
            return str(
                expand_handover_root(
                    spec,
                    cfg.home,
                    cfg.hermes_home,
                    hermes_root=cfg.hermes_root,
                    case_insensitive=cfg.case_insensitive,
                )
            )
        except HandoverError:  # a form ``expand_root`` refuses (``~user``): the commit's cwd check reports it
            return os.path.expanduser(spec)

    def _import_plan(self, job: JobContext, capsule_doc: dict, final: FinalPlan, actual=None):
        return self.ports.session_import.plan_import(
            self.db_factory(),
            capsule_doc,
            cwd_for=self._cwd_for(final, job.options.workspace_root, actual),
            model_policy=job.options.model_mapping,
            model_override=job.options.model,
            target_config=self.config,
            provider_usable=self.provider_usable,
            max_session_bytes=job.options.max_session_bytes,
        )

    def start_stage_context(self, job: JobContext, capsule: CapsuleInfo) -> OpStatus:
        def fn(report) -> dict:
            if capsule.size > job.options.max_session_bytes:
                raise PayloadTooLarge(
                    "the session is larger than max_session_mb allows on the machine you hand over to",
                    size=capsule.size,
                    limit=job.options.max_session_bytes,
                )
            doc = self.ports.session_export.read_capsule(self.store, capsule.capsule_id, max_json_bytes=MAX_DOC_BYTES)
            plan = self._import_plan(job, doc, self._final(job))
            path = "B'" if any(getattr(s, "path", "A") != "A" for s in plan.segments) else "A"
            self.ledger.job_object(job.job_id, capsule.capsule_id)
            row = self._row(job)
            if row["state"] in ("open", "negotiated", "context_staged", "resetting", "data_staged"):
                self._go(job, row["state"], "context_staged", capsule=capsule)
            else:
                self._remember(job, capsule=capsule)
            return {"segments": capsule.segments, "rows": capsule.rows, "bytes": capsule.size, "import_path": path}

        return self._start(job, "stage_context", capsule.capsule_id, fn)

    def _journal_fn(self, job: JobContext) -> Callable[[str, str, dict], None]:
        def journal(kind: str, step: str, data: dict) -> None:
            self.ledger.event(
                job.job_id, Role.TARGET, "ws", {"ws_kind": kind, "step": step, "data": data}, epoch=self._epoch(job)
            )

        return journal

    def _latest_snapshot(self, job_id: str) -> dict | None:
        """The newest ``WorkspaceTxn.snapshot()`` in the journal: after PREPARE (ctx ``ws_snapshot``) and after each
        c1/c3 step of the commit, forward or rollback (step ``result.ws``)."""
        snap = None
        for ev in self.ledger.events(job_id, Role.TARGET):
            data = ev["data"] or {}
            ctx = data.get("ctx")
            if isinstance(ctx, dict) and "ws_snapshot" in ctx:
                snap = ctx["ws_snapshot"]
            result = data.get("result")
            if ev["kind"] == "done" and isinstance(result, dict) and "ws" in result:
                snap = result["ws"]
        return snap

    def _txn(self, job: JobContext, *, restore: bool):
        """The job's workspace transaction: new, or rebuilt in this process from the journaled snapshot (E's
        ``WorkspaceTxn.snapshot``/``restore``) — a crashed commit continues in another process."""
        ws = self.ports.materialize.WorkspaceTxn
        staging = self._staging(job.job_id)
        journal = self._journal_fn(job)
        kw = {
            "cfg": self.policy,
            "rules": self.policy.platform_rules(),
            "now": self._clock,
            "cancelled": job.cancelled,
            "workspace_root": job.options.workspace_root,  # L3-F23: the root of every fallback outside allow_roots
        }
        snap = self._latest_snapshot(job.job_id) if restore else None
        if snap is not None:
            return ws.restore(snap, staging, self.git, self.store, journal, **kw)
        return ws(job.job_id, staging, self.git, self.store, journal, **kw)

    def start_prepare(self, job: JobContext, req: PrepareRequest) -> OpStatus:
        def fn(report) -> dict:
            return to_wire(self._prepare(job, req, report))

        return self._start(
            job, "prepare", _digest(req.capsule.capsule_id, req.pack.pack_id, req.final_plan_id), fn, exclusive=True
        )

    def _prepare(self, job: JobContext, req: PrepareRequest, report) -> PreparedInfo:
        p = self.ports
        row = self._row(job)
        if row["state"] in ("committing", "committed", "aborting", "aborted", "expired"):
            raise InvalidState(
                f"the machine you hand over to cannot do this step now ({row['state']})",
                reason="state",
                state=row["state"],
            )
        ctx = self._ctx(job.job_id)
        self._go(job, row["state"], "preparing")
        final = self._final(job)
        db = self.db_factory()
        capsule_doc = p.session_export.read_capsule(self.store, req.capsule.capsule_id, max_json_bytes=MAX_DOC_BYTES)
        pack_doc = self._read_doc(req.pack.pack_id)
        if pack_doc.get("kind") != "ctxh.pack" or pack_doc.get("final_plan_id") != req.final_plan_id:
            raise VerifyFailed("the project files sent do not belong to the confirmed plan", which="final_plan_id")
        self._remember(job, case_pairs=self._case_pairs(pack_doc), paused=self._paused(capsule_doc))
        items = {i.item_id: i for i in final.plan.items}
        decisions = {d.item_id: d for d in final.decisions}
        # workspace: prepare items not yet prepared (a re-pack prepares again from scratch)
        prior_pack = ctx.get("prepared_pack")
        if prior_pack is not None and prior_pack != req.pack.pack_id:
            self._txn(job, restore=True).discard()  # a re-pack prepares the work trees again from scratch
            self._remember(job, ws_snapshot=None, prepared_pack=None)
        hermes_files, planned = [], []
        if prior_pack != req.pack.pack_id:
            txn = self._txn(job, restore=False)
            for pack_item in pack_doc.get("items") or []:
                item = items.get(pack_item.get("item_id"))
                decision = decisions.get(pack_item.get("item_id"))
                if item is None or decision is None:
                    raise VerifyFailed(
                        "a part of the project files is not in the confirmed plan", item=pack_item.get("item_id")
                    )
                if decision.mode is DestMode.SKIP or (
                    not pack_item.get("object") and item.kind in (ItemKind.EXTRA_FILE, ItemKind.HERMES_FILE)
                ):
                    continue
                if item.kind is ItemKind.HERMES_FILE:
                    hermes_files.append(pack_item)
                    continue
                out_row, in_row = self._map_rows(decision.dest, item, pack_item)
                txn.prepare_item(item, decision, pack_item, out_row=out_row or in_row, in_row=in_row)
                before = self._folder_before(item, decision.dest) if decision.conflict is not None else None
                if before is not None:  # decided by the plan; what PREPARE itself finds, the transaction says
                    why = " ".join(decision.conflict.detail.split())[:300]
                    planned.append(f"{before}: {why}; the copy went to a new folder instead: {decision.dest}")
            dests = [list(d) for d in txn.dests()]
            # what the workspace fell back to (a conflict ⇒ fresh directory, no git-lfs …) is told at the end
            ws_warnings = [*planned, *(str(w) for w in getattr(txn, "warnings", ()) or ())]
            self._remember(job, ws_snapshot=txn.snapshot(), ws_warnings=ws_warnings)
        else:
            dests = ctx.get("dests") or []
            hermes_files = ctx.get("hermes_files") or []
            ws_warnings = [str(w) for w in ctx.get("ws_warnings") or ()]
        # session: reuse a hidden import of the same capsule, otherwise import hidden now
        prepared_raw = ctx.get("prepared")
        if prepared_raw is not None and ctx.get("prepared_capsule") == req.capsule.capsule_id:
            prepared = from_wire(PreparedInfo, prepared_raw)
        else:
            # an earlier attempt that did not finish (the process died inside the import, the prepare operation runs
            # again and mints new ids) left what it wrote: it goes first; what could not be removed stays journaled
            # next to the new ids, so an abort tries it again (review M8, restart)
            earlier = [str(i) for i in ctx.get("planned_ids") or () if isinstance(i, str) and i]
            if earlier:
                self._discard_planned(ctx)
                earlier = [i for i in earlier if db.get_session(i) is not None]
            import_plan = self._import_plan(job, capsule_doc, final, {d[0]: d[1] for d in dests})
            # every write of the import commits on its own: the ids it is going to create — those free now — are
            # journaled first, so an abort after a process died inside the import removes what was written (M8)
            planned = earlier + [s.new_id for s in import_plan.segments if db.get_session(s.new_id) is None]
            self._remember(job, planned_ids=planned)
            prepared = p.session_import.import_hidden(
                db,
                self.store,
                req.capsule.capsule_id,
                import_plan,
                cancelled=job.cancelled,
                local_hermes_version=self.host.hermes_version,
                max_session_bytes=job.options.max_session_bytes,
            )
            # ``h_model`` is the import's to judge (``session_import``: a gate for equal Hermes versions, a warning for
            # different ones — loaders repair the alternation differently); here the transcript decides (review M7)
            if (prepared.h_all, prepared.h_rows) != (req.capsule.h_all, req.capsule.h_rows):
                p.session_import.discard(db, prepared)
                raise VerifyFailed("The imported conversation did not match. Nothing was activated.", which="hashes")
            tip = import_plan.segments[-1] if import_plan.segments else None
            session = capsule_doc.get("session") if isinstance(capsule_doc.get("session"), dict) else {}
            self._remember(
                job,
                new_ids=[s.new_id for s in import_plan.segments],
                cwd=import_plan.cwd,
                model_change=import_plan.model_change,
                tip_model=tip.model if tip is not None else None,
                tip_model_config=(tip.model_config if tip is not None else None) or {},
                source_session={
                    "root_id": str(session.get("root_id") or ""),
                    "tip_id": str(session.get("tip_id") or ""),
                },
            )
        placed, skipped = self._hermes_placement(hermes_files, items, prepared.tip_id)
        prepared = dataclasses.replace(
            prepared,
            dests=tuple((a, b, DestMode(c)) for a, b, c in dests),
            warnings=tuple(dict.fromkeys((*prepared.warnings, *ws_warnings, *skipped))),
        )
        path_map = [
            PathMapEntry(
                source=items[i].source_path,
                target=dest,
                kind="workspace" if items[i].role in (ItemRole.PRIMARY, ItemRole.SECONDARY) else "extra",
            )
            for i, dest, _m in dests
            if i in items
        ]
        path_map.append(
            PathMapEntry(source=req.source_facts.host.hermes_home, target=self.hermes.home, kind="hermes_home")
        )
        path_map.extend(self._hook_folders(placed, items))  # M10: the note names the exact folder
        note_text, report_path = self._compose_note(job, req, final, prepared, path_map, delta_message=False)
        self._remember(
            job,
            prepared_pack=req.pack.pack_id,
            hermes_files=hermes_files,
            hermes_place=placed,
            dests=dests,
            path_map=[to_wire(e) for e in path_map],
            note=note_text,
            report_path=report_path,
            note_request=to_wire(req),
            prepared_capsule=req.capsule.capsule_id,
        )
        self._go(job, "preparing", "prepared", prepared=prepared)
        return prepared

    def _case_pairs(self, pack_doc: dict) -> list[list[str]]:
        """Contract V09: on a case-insensitive file system here (``PolicyConfig.case_insensitive``) the pack items'
        name pairs that differ only in case (E's ``[kept, colliding]`` pairs) collide; the note names both."""
        if not self.policy.case_insensitive:
            return []
        pairs: list[list[str]] = []
        for item in pack_doc.get("items") or ():
            for pair in (item.get("case_collisions") if isinstance(item, dict) else None) or ():
                if isinstance(pair, (list, tuple)) and len(pair) == 2 and list(pair) not in pairs:
                    pairs.append([str(pair[0]), str(pair[1])])
        return pairs

    def _hermes_placement(self, pack_items: list, items: dict, tip_id: str) -> tuple[list[dict], list[str]]:
        """Target paths of the received session files from kind + basename only (contract X17, hardening #7): the
        kind is the plan item's ``hermes_kind`` (the pack item's must agree), the name the basename of ``rel``.
        A file of unknown or contradicting kind, or with a name the policy refuses, is not placed — never guessed
        — and named in the warnings."""
        placed: list[dict] = []
        skipped: list[str] = []
        for pack_item in pack_items:
            item = items.get(pack_item.get("item_id"))
            plan_kind = item.hermes_kind if item is not None else None
            pack_kind = pack_item.get("hermes_kind")
            kind = plan_kind or pack_kind
            name = str(pack_item.get("rel") or "").replace("\\", "/").rsplit("/", 1)[-1]
            if kind not in HERMES_FILE_KINDS or (plan_kind and pack_kind and plan_kind != pack_kind):
                skipped.append(f"the session file {name or '?'} was not placed: its kind is unknown")
                continue
            try:
                (m,) = self.store.manifests([pack_item["object"]])
                dest = self.ports.hermes_files.target_path(kind, name, m.sha256, self.hermes, tip_id)
            except (HandoverError, KeyError, ValueError):
                skipped.append(
                    f"the session file {name or '?'} was not placed: its name was refused or its data is missing"
                )
                continue
            placed.append({"pack_item": {**pack_item, "hermes_kind": kind}, "target": str(dest)})
        return placed, skipped

    def _hook_folders(self, placed: list[dict], items: dict) -> list[PathMapEntry]:
        """M10 (R30 form): one path-map entry of kind ``hermes_file`` per folder of the previous machine whose hook
        outputs were placed here, in placement order — the old folder (cut at the last ``/`` or ``\\``, as ``note``
        cuts it) → the folder ``_hermes_placement`` placed its first file in (``hermes_files.target_path``: the arrived
        session's ``hook_outputs_dir``; step c3 writes exactly there). The conversation names the old folders; the
        note's hook line names this one (without the entry only ``hook_outputs/<this session's id>``). A file that was
        not placed gets no entry."""
        out: list[PathMapEntry] = []
        for entry in placed:
            pack_item = entry["pack_item"]
            item = items.get(pack_item.get("item_id"))
            if item is None or pack_item.get("hermes_kind") != HOOK_KIND:
                continue
            source = str(item.source_path)
            cut = max(source.rfind("/"), source.rfind("\\"))
            old = source[:cut] if cut > 0 else ""
            if old and not any(e.source == old for e in out):
                out.append(PathMapEntry(source=old, target=str(Path(entry["target"]).parent), kind="hermes_file"))
        return out

    def _paused(self, capsule_doc: dict) -> list[str]:
        """The drivers (goal, heartbeat, loop) the commit writes for the arrived session — always paused (R22,
        ``session_import.side_state_values``, step c4): the note says so (N05). Empty when the port has no such
        function (stand-ins)."""
        values = getattr(self.ports.session_import, "side_state_values", None)
        if not callable(values):
            return []
        try:
            written = values(capsule_doc)
        except (HandoverError, TypeError, ValueError):
            return []
        return [k for k in ("goal", "heartbeat", "loop") if k in written]

    def _never_left(self, entry: object, source_home: str) -> bool:
        """A file the source could not send because the conversation names it on this machine, where it lies: a session
        on its way back. Not when the source's Hermes home has the same path — then the source meant its own file."""
        path = entry.get("path") if isinstance(entry, dict) else None
        if not isinstance(path, str) or not os.path.isabs(path) or Path(path).is_relative_to(source_home):
            return False
        try:
            if not stat.S_ISREG(os.lstat(path).st_mode):
                return False
        except (OSError, ValueError):
            return False
        return any(
            check_target_dest(
                Path(path), self.policy, recorded=False, local_choice=False, hermes_file_kind=kind
            ).allowed
            for kind in HERMES_FILE_KINDS
        )

    def _compose_note(
        self, job, req: PrepareRequest, final: FinalPlan, prepared: PreparedInfo, path_map, *, delta_message: bool
    ) -> tuple[str, str]:
        """The handover note and report (W082): ``note_parts`` of the conductor, the instruction files listed by THIS
        host (``plan.instruction_files``: new or different at the destination, read here — a counterpart's list is
        never taken over, SEC 4.3), the model change the import actually made (B ``plan_import``)."""
        p = self.ports
        ctx = self._ctx(job.job_id)
        sf, tf = req.source_facts, self._facts(job)[1]
        items = [(i, d) for i in final.plan.items for d in final.decisions if d.item_id == i.item_id]
        actual = {str(i): (str(d), DestMode(m)) for i, d, m in prepared.dests or ()}
        items = [(i, self._as_landed(i, d, *actual.get(d.item_id, (d.dest, d.mode)))) for i, d in items]
        reports = private_dir(self.data_dir / "reports")
        report_path = reports / f"{job.job_id}.md"
        kind = "handover file" if job.mode is Mode.IMPORT else "paired device"
        origin = f"{'verified' if self.peer_verified else 'unverified'} {kind}"
        if job.mode is Mode.IMPORT and not self.source_peer_id:
            # V13: no paired peer is bound to this import, so nothing that arrived can find its way back
            origin += "; no paired device is linked to it, so nothing can be returned to where it came from"
        note_parts = dict(req.note_parts or {})
        if job.mode is Mode.IMPORT:
            # DESIGN §5.4 (re-import guard): every bundle import note says so — ``note`` renders the sentence
            # (``note.BUNDLE_IMPORT_SENTENCE``), the origin line names only the origin
            note_parts["bundle_import"] = True
        if note_parts.get("not_transferred"):
            note_parts["not_transferred"] = [
                e for e in note_parts["not_transferred"] if not self._never_left(e, sf.host.hermes_home)
            ]
        dests = {d.item_id: d.dest for d in final.decisions}
        note_parts["instruction_files"] = list(p.plan.instruction_files(final.plan.items, dests.get))
        pairs = ctx.get("case_pairs") or []
        if pairs:
            texts = list(note_parts.get("case_collisions") or [])
            texts += [t for t in p.note.case_collision_texts(pairs) if t not in texts]
            note_parts["case_collisions"] = texts
        paused = [str(k) for k in note_parts.get("paused") or ()]
        paused += [str(k) for k in ctx.get("paused") or () if str(k) not in paused]
        if paused:
            note_parts["paused"] = paused
        model_change = ctx.get("model_change", final.model_change)
        note_text, report_md = p.note.compose(
            job_id=job.job_id,
            source=sf,
            target=tf,
            delta=p.envfacts.delta(sf, tf),
            path_map=path_map,
            items=items,
            note_parts=note_parts,
            model_change=model_change,
            pack_time=note_parts.get("pack_time") or 0,
            delta_message=delta_message,
            report_path=str(report_path),
            redact=self.redact,
            untrusted_text=final.plan.notes_for_target,
            origin=origin,
            peer_name=self.peer_name,
        )
        fd = os.open(report_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(report_md)
        return note_text, str(report_path)

    def _as_landed(self, item: PlanItem, decision: TargetDecision, landed: str, mode: DestMode) -> TargetDecision:
        """``decision`` as the note shows it: where PREPARE put the item and in which mode. A repository can arrive
        without its files; and a conflict found while preparing an update or return sends the item to the fresh fallback
        (L3-F23), which the note names together with the folder that stayed as it was."""
        if mode is DestMode.NO_CHECKOUT:
            decision = dataclasses.replace(decision, mode=mode)
        if landed != decision.dest:
            conflict = decision.conflict or Conflict("changed_at_prepare", "found while preparing", landed)
            fresh = decision.mode if decision.mode is DestMode.NO_CHECKOUT else DestMode.FRESH
            decision = dataclasses.replace(decision, dest=landed, mode=fresh, conflict=conflict)
        if decision.conflict is not None:
            before = self._folder_before(item, landed)
            if before is not None:
                stays = f"what was here before is untouched in {before}"
                decision = dataclasses.replace(decision, warnings=(*decision.warnings, stays))
        return decision

    def _folder_before(self, item: PlanItem, landed: str) -> str | None:
        """The folder here that ``item`` went out from or came to before, when it did not land in it."""
        lookup = self._lookup()
        before = lookup(item.source_path, "out") or lookup(item.source_path, "in")
        there = before is not None and before.local_path != landed and os.path.isdir(before.local_path)
        return before.local_path if there else None

    def start_apply_delta(self, job: JobContext, delta: DeltaInfo) -> OpStatus:
        def fn(report) -> dict:
            row = self._row(job)
            if row["state"] != "prepared":
                raise InvalidState(
                    f"the machine you hand over to cannot do this step now ({row['state']})",
                    reason="state",
                    state=row["state"],
                )
            ctx = self._ctx(job.job_id)
            prepared = from_wire(PreparedInfo, ctx["prepared"])
            self._go(job, "prepared", "delta_applying")
            try:
                new = self.ports.session_import.apply_delta(self.db_factory(), self.store, delta, prepared)
            except HandoverError:
                self._go(job, "delta_applying", "prepared")
                raise
            new = dataclasses.replace(new, dests=prepared.dests)
            req = from_wire(PrepareRequest, ctx["note_request"])
            path_map = [from_wire(PathMapEntry, e) for e in ctx.get("path_map") or []]
            note_text, report_path = self._compose_note(job, req, self._final(job), new, path_map, delta_message=True)
            self.ledger.job_object(job.job_id, delta.delta_id)
            self._go(job, "delta_applying", "prepared", prepared=new, note=note_text, report_path=report_path)
            return to_wire(new)

        return self._start(job, "apply_delta", delta.delta_id, fn, exclusive=True)

    def start_reset_session(self, job: JobContext) -> OpStatus:
        def fn(report) -> dict:
            row = self._row(job)
            if row["state"] in ("committing", "committed", "aborted", "expired"):
                raise InvalidState(
                    f"the machine you hand over to cannot do this step now ({row['state']})",
                    reason="state",
                    state=row["state"],
                )
            ctx = self._ctx(job.job_id)
            self._go(job, row["state"], "resetting")
            if ctx.get("prepared") is not None:
                self.ports.session_import.discard(self.db_factory(), from_wire(PreparedInfo, ctx["prepared"]))
            self._go(job, "resetting", "context_staged", prepared=None, prepared_capsule=None)
            return {}

        ctx = self._ctx(job.job_id)
        return self._start(job, "reset_session", str(ctx.get("prepared_capsule")), fn, exclusive=True)

    # -- commit (DESIGN §3.4) --------------------------------------------------------------------------------------
    def start_commit(self, job: JobContext) -> OpStatus:
        row = self._row(job)
        if row["state"] == "prepared":
            self._go(job, "prepared", "committing")
        elif row["state"] not in ("committing", "committed"):
            raise InvalidState(
                f"the machine you hand over to cannot do this step now ({row['state']})",
                reason="state",
                state=row["state"],
            )
        return self._start(job, "commit", "commit", lambda report: self._commit_body(job, report), exclusive=True)

    def recover(self, job: JobContext) -> OpStatus | None:
        """Janitor: a ``committing`` target whose process died continues its commit op in the journaled direction
        (DESIGN §3.6); ``preparing`` with a dead op is reported interrupted so the conductor restarts it."""
        row = self._row(job)
        if row["state"] != "committing":
            return None
        op = self.ledger.op_get(job.job_id, "commit", _digest("commit", "commit"))
        if op is not None:
            self.ops.status(job.job_id, op["op_id"])  # marks a dead running op interrupted
        return self._start(
            job, "commit", "commit", lambda report: self._commit_body(job, report), restart_failed=True, exclusive=True
        )

    def _cwd_step(self, cwd: str | None):
        def forward() -> dict:
            created: list[str] = []
            if not cwd:
                return {"created": created}
            target = Path(cwd)
            if target.exists():
                return {"created": created}
            verdict = check_target_dest(target, self.policy, recorded=False, local_choice=False)
            if not verdict.allowed:
                return {"created": created, "denied": verdict.reason}
            missing = []
            p = target
            while not p.exists():
                missing.append(p)
                p = p.parent
            for d in reversed(missing):
                d.mkdir(mode=0o700)
                created.append(str(d))
            return {"created": created}

        def inverse(data: dict | None) -> None:
            for d in reversed((data or {}).get("created") or []):
                try:
                    Path(d).rmdir()
                except OSError:
                    pass

        return forward, inverse

    def _steps(self, job: JobContext) -> list[tuple[str, Callable[[], dict | None], Callable[[dict | None], None]]]:
        p = self.ports
        ctx = self._ctx(job.job_id)
        prepared = from_wire(PreparedInfo, ctx["prepared"])
        db = self.db_factory()
        txn = self._txn(job, restore=True)
        steps: list = []

        def snap_after(fn):  # every workspace step journals the transaction's new snapshot (restore point)
            def run(*_a):
                known = len(getattr(txn, "warnings", None) or ())
                fn()
                told = list(getattr(txn, "warnings", None) or ())[known:]
                return {"ws": txn.snapshot(), **({"told": told} if told else {})}

            return run

        for name, fwd, inv in txn.commit_steps():  # E names them ``c1:<item_id>`` (W021: used as they are)
            steps.append((name, snap_after(fwd), snap_after(inv)))
        fwd2, inv2 = self._cwd_step(ctx.get("cwd"))
        steps.append(("c2:cwd", fwd2, inv2))
        files = [(e["pack_item"], Path(e["target"])) for e in ctx.get("hermes_place") or []]  # placed in prepare
        f3, i3 = txn.place_hermes_files(files)
        steps.append(("c3:hermes_files", snap_after(f3), snap_after(i3)))
        capsule = from_wire(CapsuleInfo, ctx["capsule"]) if ctx.get("capsule") else None

        def side_fwd() -> None:
            if capsule is not None:
                doc = p.session_export.read_capsule(self.store, capsule.capsule_id, max_json_bytes=MAX_DOC_BYTES)
                turns = p.session_import.goal_turns(self.config)
                p.session_import.write_side_state(db, doc, prepared.tip_id, goal_max_turns=turns)

        steps.append(("c4:side_state", side_fwd, lambda d: p.session_import.clear_side_state(db, prepared.tip_id)))
        continue_prompt = None
        steps.append(
            (
                "c5:arrival",
                lambda: self.ledger.arrival_put(
                    session_ids=list(ctx.get("new_ids") or [prepared.tip_id]),
                    root_id=prepared.root_id,
                    job_id=job.job_id,
                    peer=self.peer_name or (job.peer.name if job.peer else None),
                    note=str(ctx.get("note") or ""),
                    report_path=str(ctx.get("report_path") or ""),
                    path_map=[from_wire(PathMapEntry, e) for e in ctx.get("path_map") or []],
                    continue_prompt=continue_prompt,
                ),
                lambda d: self.ledger.arrival_delete(job.job_id),
            )
        )
        steps.append(
            ("c6:unhide", lambda: p.session_import.unhide(db, prepared), lambda d: p.session_import.hide(db, prepared))
        )
        return steps

    def _journal_state(self, job_id: str) -> tuple[str, list[str], set[str], dict]:
        direction, done_fwd, done_inv, results = "forward", [], set(), {}
        for ev in self.ledger.events(job_id, Role.TARGET):
            data = ev["data"] or {}
            if ev["kind"] == "direction":
                direction = data.get("direction", direction)
            elif ev["kind"] == "done" and str(data.get("step", "")).startswith("c"):
                if data.get("direction") == "rollback":
                    done_inv.add(data["step"])
                elif data["step"] not in done_fwd:
                    done_fwd.append(data["step"])
                    results[data["step"]] = data.get("result")
        return direction, done_fwd, done_inv, results

    def _step_event(self, job: JobContext, kind: str, step: str, direction: str, result: dict | None = None) -> None:
        data = {"step": step, "direction": direction}
        if result is not None:
            data["result"] = result
        self.ledger.event(job.job_id, Role.TARGET, kind, data, epoch=self._epoch(job))

    def _commit_body(self, job: JobContext, report) -> dict:
        row = self._row(job)
        ctx = self._ctx(job.job_id)
        if row["state"] == "committed" and ctx.get("ack"):
            return dict(ctx["ack"])
        if row["state"] != "committing":
            raise InvalidState(
                f"the machine you hand over to cannot do this step now ({row['state']})",
                reason="state",
                state=row["state"],
            )
        steps = self._steps(job)
        direction, done_fwd, done_inv, results = self._journal_state(job.job_id)
        failure: dict | None = None
        if direction == "forward":
            name: str | None = None
            try:
                for n, (name, fwd, _inv) in enumerate(steps):
                    if name in done_fwd:
                        continue
                    self._step_event(job, "intent", name, "forward")
                    result = fwd()
                    self._step_event(job, "done", name, "forward", result)
                    done_fwd.append(name)
                    results[name] = result
                    report(Progress(step="commit", items_done=n + 1, items_total=len(steps) + 1, message=name))
            except Fenced:
                raise
            except Exception as exc:
                failure = error_dict(exc)
                if (getattr(exc, "details", None) or {}).get("needs_attention") is True:
                    # the step could not undo its own partial change (E: orphaned ``index.lock``, failed undo, lost
                    # step record): booked like a failing inverse — the rollback then keeps the staging (DESIGN §3.4)
                    self.ledger.event(
                        job.job_id,
                        Role.TARGET,
                        "needs_attention",
                        {"step": name, "error": failure, "direction": "forward"},
                        epoch=self._epoch(job),
                    )
                self.ledger.event(
                    job.job_id,
                    Role.TARGET,
                    "direction",
                    {"direction": "rollback", "cause": failure},
                    epoch=self._epoch(job),
                )
            else:
                return self._finalize(job)
        else:
            failure = next(
                (
                    e["data"].get("cause")
                    for e in reversed(self.ledger.events(job.job_id, Role.TARGET))
                    if e["kind"] == "direction"
                ),
                None,
            )
        return self._rollback(job, steps, done_fwd, done_inv, results, failure)

    def _rollback(self, job, steps, done_fwd, done_inv, results, failure) -> dict:
        inverse = {name: inv for name, _f, inv in steps}
        # steps journaled ``needs_attention`` before (a forward step that could not undo itself, or an inverse that
        # failed in a process that died later) keep the staging too — a resumed rollback does not forget them
        attention = [
            {"step": (e["data"] or {}).get("step"), "error": (e["data"] or {}).get("error")}
            for e in self.ledger.events(job.job_id, Role.TARGET)
            if e["kind"] == "needs_attention"
        ]
        for name in reversed(done_fwd):
            if name in done_inv or name not in inverse:
                continue
            self._step_event(job, "intent", name, "rollback")
            undo_result = None
            try:
                undo_result = inverse[name](results.get(name))
            except Fenced:
                raise
            except Exception as exc:
                attention.append({"step": name, "error": error_dict(exc)})
                self.ledger.event(
                    job.job_id,
                    Role.TARGET,
                    "needs_attention",
                    {"step": name, "error": error_dict(exc)},
                    epoch=self._epoch(job),
                )
            self._step_event(job, "done", name, "rollback", undo_result if isinstance(undo_result, dict) else None)
        told = self._told_undoing(job)
        if not attention:
            attention = self._cleanup(job, discard_session=True, told=told)
        else:  # what was prepared stays with the staging
            with contextlib.suppress(HandoverError):
                told += self._aside(self._txn(job, restore=True), told)
        last_error = dict(failure or {"code": "import_failed", "message": "finishing the handover failed"})
        if attention:
            last_error["needs_attention"] = attention
            why = str((attention[0].get("error") or {}).get("message") or "")
            if why and why not in str(last_error.get("message")):  # where a file is that did not get back
                last_error["message"] = f"{last_error.get('message')}; {why}"
        if told:  # a folder that was made anew for the files from before, or one that stays
            last_error["message"] = "; ".join((str(last_error.get("message")), *told))
        self.ledger.job_update(job.job_id, Role.TARGET, last_error=last_error)
        self._go(job, "committing", "aborted", rolled_back=True)
        err = ImportFailed(
            str(last_error.get("message") or "commit failed; rolled back"),
            cause=last_error.get("code"),
            needs_attention=attention,
        )
        raise err

    @staticmethod
    def _aside(txn: object, said: Sequence[str], *, waits: bool = False) -> list[str]:
        """What the user has to know of new folders that are not at their places (``WorkspaceTxn.aside``)."""
        aside = getattr(txn, "aside", None)
        return aside("; ".join(said), waits=waits) if callable(aside) else []

    def _told_undoing(self, job: JobContext) -> list[str]:
        """What the user has to know of the steps taken back so far, also in a process that died since."""
        results = [
            (e["data"] or {}).get("result")
            for e in self.ledger.events(job.job_id, Role.TARGET)
            if e["kind"] == "done" and (e["data"] or {}).get("direction") == "rollback"
        ]
        return [str(told) for result in results if isinstance(result, dict) for told in result.get("told") or ()]

    def _finalize(self, job: JobContext) -> dict:
        """c7: workspace-map ``in`` rows, the ``committed`` row with the ``CommitAck`` (point of no return), the ctx
        record. The map rows are written first (idempotent upserts), so a crash right after ``committed`` loses
        none; ``model``/``offline_capable`` describe the route the import wrote (B ``plan_import``,
        ``offline_capable``, contract X04)."""
        ctx = self._ctx(job.job_id)
        prepared = from_wire(PreparedInfo, ctx["prepared"])
        final = self._final(job)
        items = {i.item_id: i for i in final.plan.items}
        sf, _tf = self._facts(job)
        peer_id = self._peer_key()
        try:
            txn = self._txn(job, restore=True)
            states = txn.map_states()
            dests = [(i, d, m) for i, d, m in txn.dests()] or list(prepared.dests)
        except HandoverError:
            states, dests = {}, list(prepared.dests)
        if os.name != "nt":  # as a later plan names the folder (``collector``): no link on the way
            dests = [(i, os.path.realpath(d), m) for i, d, m in dests]
        for item_id, dest, _mode in dests:
            item = items.get(item_id)
            if item is None:
                continue
            state = states.get(item_id)
            if state is not None:
                state = {**state, "inode": folder_number(dest)}
            self.ledger.map_put(
                MapRow(
                    local_path=dest,
                    peer_id=peer_id,
                    remote_path=item.source_path,
                    direction="in",
                    repo_identity=item.git.root_commits[0] if item.git and item.git.root_commits else None,
                    state=state,
                    last_job_id=job.job_id,
                )
            )
        model_change = ctx.get("model_change", final.model_change)
        ack = CommitAck(
            session_id=prepared.tip_id,
            root_id=prepared.root_id,
            title=prepared.title,
            dests=tuple((i, d, DestMode(m)) for i, d, m in dests),
            path_map=tuple(from_wire(PathMapEntry, e) for e in ctx.get("path_map") or []),
            model=ctx.get("tip_model"),
            offline_capable=bool(
                self.ports.session_import.offline_capable(dict(ctx.get("tip_model_config") or {}), self.config)
            ),
            warnings=tuple(prepared.warnings),
            committed_at=self._clock(),
        )
        self._go(job, "committing", "committed", ack=ack)
        rec = self.ports.ctxrecords
        if rec.server_for(self.config, self.settings) is not None:  # ctx records only with ctx_checkpoint (X22)
            source = ctx.get("source_session") or {}
            rec.enqueue(
                self.ledger,
                "arrival",
                {
                    "job_id": job.job_id,
                    "source_root": source.get("root_id", ""),
                    "target_root": ack.root_id,
                    "source_session": source.get("tip_id", ""),
                    "target_session": ack.session_id,
                    "peer": self.peer_name or (job.peer.name if job.peer else None) or (sf and sf.instance_name),
                    "local_name": self.instance_name,
                    "title": ack.title,
                    "at": ack.committed_at,
                    "path_map": [to_wire(e) for e in ack.path_map],
                    "model_change": model_change,
                    "plugin_version": self.host.plugin_version,
                },
                redact=self.redact,
            )
        self._cleanup(job, discard_session=False)
        return to_wire(ack)

    def _cleanup(self, job: JobContext, *, discard_session: bool, told: list[str] | None = None) -> list[dict]:
        """Returns what needs a person (``{"step", "error"}``): the staging has the only copy of a file, and stays. A
        folder that Hermes may not look into has no such mark: the job says which one it is, the error goes on, nothing
        is dropped, and the next try ends it when the folder can be used again. ``told`` gets what the user has to know
        besides (a new folder that stays)."""
        ctx = self._ctx(job.job_id)
        if discard_session and ctx.get("prepared") is not None:
            try:
                self.ports.session_import.discard(self.db_factory(), from_wire(PreparedInfo, ctx["prepared"]))
            except HandoverError:
                pass
        if discard_session:
            self._discard_planned(ctx)
        attention: list[dict] = []
        txn = None
        try:
            if discard_session:
                txn = self._txn(job, restore=True)
                txn.discard()
                if told is not None:
                    told += getattr(txn, "warnings", None) or ()
        except HandoverError as exc:
            staging = self.data_dir / "staging" / job.job_id
            said = [exc.message, *(getattr(txn, "warnings", None) or ())]
            if exc.details.get("reason") == "permissions" and exc.details.get("needs_attention") is not True:
                if waiting := self._aside(txn, said, waits=True):
                    exc = type(exc)("; ".join([exc.message, *waiting]), details=exc.details)
                self.ledger.job_update(job.job_id, Role.TARGET, last_error=error_dict(exc))
                raise exc
            if told is not None:
                told += [*said[1:], *self._aside(txn, said)]
            if exc.details.get("needs_attention") is True or self.ports.materialize.only_copies(staging):
                attention.append({"step": "discard", "error": error_dict(exc)})
                self.ledger.event(job.job_id, Role.TARGET, "needs_attention", attention[0], epoch=self._epoch(job))
        if not attention:
            shutil.rmtree(self.data_dir / "staging" / job.job_id, ignore_errors=True)
        release = getattr(self.store, "release_job", None)
        if callable(release):
            try:
                release(job.job_id, keep=not discard_session)
            except HandoverError:
                pass
        return attention

    def _discard_planned(self, ctx: dict) -> None:
        """Remove the sessions an interrupted import wrote (review M8): the ids journaled as free before the import
        (``planned_ids``), tip first. Each is discarded through the import's own ``discard``."""
        planned = [str(i) for i in ctx.get("planned_ids") or () if isinstance(i, str) and i]
        if not planned:
            return
        db = self.db_factory()
        for sid in reversed(planned):
            try:
                if db.get_session(sid) is None:
                    continue
                gone = PreparedInfo(sid, sid, None, "", "", "", "", (), (), ())
                self.ports.session_import.discard(db, gone)
            except Exception:  # noqa: S112 - the clean-up tries every planned id
                continue

    # -- continuation, abort, status -------------------------------------------------------------------------------
    def continue_session(self, job: JobContext, prompt: str) -> ContinueResult:
        """Start the continuation after the handover (DESIGN §11.5, contract X21). The ``Spawner`` alone decides
        whether a turn may start (``verified`` = signature-checked peer or bundle; a remote request needs
        ``allow_remote_continue``; approvals off ⇒ refused, R22); the child runs in the cwd of the arrived session
        row (R11)."""
        row = self._row(job)
        ctx = self._ctx(job.job_id)
        if row["state"] != "committed" or not ctx.get("ack"):
            raise InvalidState(
                "a turn can only start after the handover has finished", reason="state", state=row["state"]
            )
        if ctx.get("continue") is not None:
            return from_wire(ContinueResult, ctx["continue"])
        ack = from_wire(CommitAck, ctx["ack"])
        requested_by = (self.peer_name or (job.peer.name if job.peer else None)) if self._remote_driven(job) else None
        res = self.continuation.spawn(
            ack.session_id,
            str(prompt)[:2000],
            job.job_id,
            requested_by=requested_by,
            verified=self.peer_verified,
            cwd=self._session_cwd(ack.session_id, ctx.get("cwd")),
        )
        self._remember(job, **{"continue": res})
        return res

    def _session_cwd(self, session_id: str, fallback: str | None) -> str | None:
        """The ``cwd`` of the arrived session's row (R11: from the row, never from ``ctx.session_cwd()``)."""
        try:
            row = self.db_factory().get_session(session_id) or {}
        except Exception:  # a row that cannot be read leaves the cwd the import wrote into it
            row = {}
        cwd = row.get("cwd") if isinstance(row, dict) else None
        return cwd if isinstance(cwd, str) and cwd else fallback

    def abort(self, job: JobContext, reason: str) -> None:
        """Abort and discard staged state (idempotent); ``committing``/``committed`` refuse [SK H5]."""
        row = self.ledger.job(job.job_id, Role.TARGET)
        if row is None:
            return
        state = row["state"]
        if state in ("committing", "committed"):
            raise InvalidState(
                f"the machine you hand over to cannot do this step now ({state})", reason="state", state=state
            )
        if state in ("aborted", "expired"):
            return
        final_state = "expired" if reason == "expired" else "aborted"
        lock = self.ops.job_lock(job.job_id)
        if lock is not None and not lock.acquire():
            raise InvalidState(
                "another process on this machine is still working on this handover",
                reason="busy_elsewhere",
                retryable=True,
            )
        try:
            self._abort_locked(job, state, reason, final_state)
        finally:
            if lock is not None:
                lock.release()

    def _abort_locked(self, job: JobContext, state: str, reason: str, final_state: str) -> None:
        if state != "aborting":
            self._go(job, state, "aborting", abort_reason=reason)
        told: list[str] = []
        attention = self._cleanup(job, discard_session=True, told=told)
        error = {**attention[0]["error"], "needs_attention": attention} if attention else None
        if told:
            why = [error["message"]] if error else []
            error = {**(error or {"code": "conflict"}), "message": "; ".join([*why, *told])}
        if error or self._row(job)["last_error"]:  # the folder an earlier try waited for can be used again
            self.ledger.job_update(job.job_id, Role.TARGET, last_error=error)
        self._go(job, "aborting", final_state)

    def op_status(self, job: JobContext, op_id: str) -> OpStatus:
        return self.ops.status(job.job_id, op_id)

    def status(self, job: JobContext) -> ParticipantStatus:
        row = self._row(job)
        ops = {r["op"]: self.ops.status(job.job_id, r["op_id"]) for r in self.ledger.ops_for_job(job.job_id)}
        commit = ops.get("commit")
        if row["state"] == "committing" and commit is not None and commit.state.value == "failed":
            self.recover(job)  # a commit stuck half-way continues in its journaled direction (DESIGN §3.6)
            row = self._row(job)
            ops = {r["op"]: self.ops.status(job.job_id, r["op_id"]) for r in self.ledger.ops_for_job(job.job_id)}
        notes = ()
        ctx = self._ctx(job.job_id)
        if ctx.get("continue"):
            notes = ("continued",)
        return ParticipantStatus(
            state=row["state"],
            step="",
            epoch=int(row["max_peer_epoch"]),
            progress=None,
            ops=ops,
            last_error=row["last_error"],
            notes=notes,
        )

    def blocks(self):
        return self.store

    def blocks_for(self, job: JobContext) -> QuotaSink:
        """The quota-enforcing sink of one job (server route #25 and a local conductor's block mover)."""
        return QuotaSink(self.store, self.ledger, job.job_id)
