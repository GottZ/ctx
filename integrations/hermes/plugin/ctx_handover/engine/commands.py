"""``/handover …``, ``hermes handover …`` and the plugin hooks — the composition root of the surfaces (layer L11;
DESIGN §14.1, §14.2, §11.4, §7.6, §8.3, §13; INTERFACES §4.6).

``register()`` builds one ``Plugin`` per ``ctx`` without any I/O (R12). Everything that touches disk, the
network or Hermes runs only when a person types a command, a hook fires or the agent calls the tool, and goes
through a ``Backend``: ``EngineBackend`` composes the engine (jobs, ledger, pairing, lock …) and Hermes
(``hostcompat.<fn>``); unit tests swap in ``tests/fakes/surfaces_fake.FakeBackend``.

Rules this module enforces:

* **R24 / I12** — administrative and data-moving verbs (``LOCAL_ONLY_VERBS``) answer only on local surfaces
  (``LOCAL_PLATFORMS``) and in the CLI; any messaging platform gets a refusal. ``status``, ``doctor``, ``logs``
  and ``help`` stay available, limited to the caller's own session there.
* **R11** — the session and its cwd are always the session row's (``session_id`` keyword of the handler), never
  ``ctx.session_cwd()``.
* **BX L5** — an unanswered confirmation continues without proposed items when proposed items are the only
  reason, and cancels with nothing locked otherwise.
* **§7.6** — the veto hooks never raise and do no I/O once the runtime is in place; the first call of a process
  starts ``Backend.hook_runtime`` on a thread of its own and waits for it at most ``HOOK_BUILD_WAIT_S``, and a failed
  build is retried after a growing pause (review M6).
"""

from __future__ import annotations

import argparse
import contextlib
import contextvars
import importlib.util
import json
import logging
import os
import shlex
import stat
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import weakref
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Protocol

from . import ctxrecords, hostcompat, surfaces
from . import settings as settings_rules
from .continuation import Spawner
from .errors import (
    BadRequest,
    CapabilityMissing,
    ConflictError,
    ContinueRefused,
    EnvNotWritable,
    Forbidden,
    HandoverError,
    InDoubt,
    InvalidState,
    NotFound,
    error_class,
)
from .model import (
    ContinueResult,
    FinalPlan,
    GateAuth,
    GateMode,
    Mode,
    Options,
    Peer,
    Right,
    SessionRef,
)
from .progress import PostMessageReporter, ReporterBroker, TtyReporter

logger = logging.getLogger(__name__)

LOCAL_ONLY_VERBS: frozenset[str] = frozenset(
    {"pair", "setup", "peers", "identity", "take", "to", "export", "import", "reclaim", "resume", "gc", "cancel"}
)
"""DESIGN §14.1 surface restriction (R24, SEC 6.4)."""

LOCAL_PLATFORMS = surfaces.LOCAL_PLATFORMS

REFUSAL = "This command works only in Hermes on this machine: in the CLI, the TUI or Desktop. Run it there."
SIDE_QUESTION_TTL_S = 60.0
NOTE_MAX_OFFERS = 3
SIDE_QUESTION_CAPABILITY = "llm.side_question"
HOOK_BUILD_WAIT_S = 5.0
"""How long the hook calls of one build attempt wait for the profile runtime, together (M6): the runtime is built
on a thread of its own, so the janitor, the GC and the ctx flush of a process's first use never hold a turn longer.
A turn that comes before the runtime is in place is not refused (the source lock's marks (1)–(4) still hold)."""
HOOK_RETRY_MIN_S = 1.0
HOOK_RETRY_MAX_S = 60.0
"""Pause before the hooks build the runtime again after a failed build (doubling from ``HOOK_RETRY_MIN_S`` up to
``HOOK_RETRY_MAX_S``; M6): a failure never switches the turn veto off for the life of the process."""

EXIT_OK, EXIT_FAILED, EXIT_USAGE, EXIT_BUSY, EXIT_AUTH, EXIT_DOUBT = 0, 1, 2, 3, 4, 5
FINISHED_STATES = frozenset({"committed", "retiring", "retired", "continuing", "done"})
"""Conductor states after the commit point (DESIGN §3.2): the only ones a closing text calls a success. Every other
state — missing, running, unknown — gets "has not finished" (success only on an explicitly positive value)."""
_EXIT_BY_CODE = {
    "bad_request": EXIT_USAGE,
    "not_found": EXIT_USAGE,
    "session_busy": EXIT_BUSY,
    "already_handing_over": EXIT_BUSY,
    "wait_timeout": EXIT_BUSY,
    "job_conflict": EXIT_BUSY,
    "conflict": EXIT_BUSY,
    "invalid_state": EXIT_BUSY,
    "gate_rejected": EXIT_AUTH,
    "unauthorized": EXIT_AUTH,
    "forbidden": EXIT_AUTH,
    "pair_invalid": EXIT_AUTH,
    "https_required": EXIT_AUTH,
    "bad_response_signature": EXIT_AUTH,
    "identity_lost": EXIT_AUTH,
    "in_doubt": EXIT_DOUBT,
    "peer_unreachable": EXIT_DOUBT,
}


_BROKER = ReporterBroker()
"""One broker per process: the profile's single ``JobRunner`` (``jobs.runner_for``) is built with one
``reporter_factory``, so every ``Plugin`` of this process binds its reporters to the same broker."""


def allowed_on(platform: str | None, verb: str) -> bool:
    """True when ``verb`` may run for a caller on ``platform`` (R24). ``None`` (unknown surface) fails closed."""
    if verb not in LOCAL_ONLY_VERBS:
        return True
    return platform is not None and str(getattr(platform, "value", platform)).lower() in LOCAL_PLATFORMS


def exit_code_for(err: BaseException) -> int:
    """CLI exit code of DESIGN §14.2: 1 failed, 3 busy/conflict/wait timeout, 4 auth/gate, 5 in-doubt/suspended."""
    return _EXIT_BY_CODE.get(getattr(err, "code", ""), EXIT_FAILED)


# ---------------------------------------------------------------------------------------------------------
# Seams
# ---------------------------------------------------------------------------------------------------------


class HookRuntime(Protocol):
    """What the hooks consult (``lock.VetoIndex`` plus queued ledger note writes). No method does blocking I/O."""

    def lookup(self, session_id: str, parent_session_id: str | None = None) -> dict | None: ...
    def veto_text(self, entry: dict) -> str: ...
    def arrival(self, session_id: str) -> dict | None: ...
    def on_compaction(self, session_id: str, old_session_id: str) -> None: ...
    def note_offered(self, session_id: str, turn_id: str) -> None: ...
    def note_delivered(self, session_id: str) -> None: ...


class Backend(Protocol):
    """Everything the surfaces need from the engine and from Hermes (see ``EngineBackend``)."""

    def settings(self) -> dict: ...
    def config(self) -> dict: ...
    def local_name(self) -> str: ...
    def peers(self, *, include_revoked: bool = False) -> list[Peer]: ...
    def peer(self, name: str) -> Peer | None: ...
    def revoke_peer(self, name: str) -> list[str]: ...
    def remove_peer(self, name: str) -> bool: ...
    def rename_peer(self, old: str, new: str) -> bool: ...
    def create_pair_code(self, *, rights: frozenset[Right], name_hint: str, ttl_s: int, url: str) -> dict: ...
    def redeem_pair(self, pair_string: str, *, name: str | None, gate: GateAuth, allow_insecure: bool) -> Peer: ...
    def identity(self, *, create: bool) -> dict | None: ...
    def rotate_identity(self) -> dict: ...
    def start_job(
        self,
        mode: Mode,
        peer: Peer | None,
        options: Options,
        *,
        session_ref: SessionRef,
        calling_session: str | None,
        session_key: str | None,
        bundle_path: str | None,
        confirm: Callable[[dict], str] | None,
        side_question: Callable[[str], str | None] | None,
        reporter: Any,
        include_secret: tuple[str, ...] = (),
    ) -> tuple[str, FinalPlan | None]: ...
    def continue_async(self, job_id: str) -> None: ...
    def run_foreground(self, job_id: str) -> int: ...
    def cancel(self, job_id: str, *, force: bool = False) -> str:
        """The answer of a requested cancel; a cancel that cancels nothing (finished, aborted, past the commit point)
        raises ``InvalidState`` with the text naming the job's state (L3-F22). ``force`` (``cancel --force``) ends a
        job stuck in ABORTING here; the surfaces pass it only when the flag is given."""
        ...

    def resume(self, job_id: str) -> None: ...
    def job_status(self, job_id: str | None) -> dict: ...
    def job_ids(self) -> list[str]: ...
    def create_offer(
        self,
        peer: Peer,
        session_ref: SessionRef,
        options: Options,
        *,
        side_question: Callable[[str], str | None] | None,
        include_secret: tuple[str, ...] = (),
    ) -> dict: ...
    def remote_choices(self, peer: Peer, *, limit: int) -> dict: ...
    def reclaim(self, session_id: str, *, force: bool) -> dict: ...
    def gc(self, *, job_id: str | None, all_jobs: bool, force: bool = False) -> dict: ...
    def logs(self, job_id: str) -> list[dict]: ...
    def session_state(self, session_id: str) -> dict: ...
    def session_source(self, session_id: str) -> str | None: ...
    def session_cwd(self, session_id: str) -> str | None:
        """The working folder of the session row (R11), or None (W4: base of a relative bundle path in a chat)."""
        ...

    def suggestion_put(self, session_id: str, data: dict) -> None: ...
    def presend_summary(self, final: FinalPlan, *, job_id: str | None = None) -> dict: ...
    def doctor_checks(self, *, measure: bool = False) -> list[dict]: ...
    def flush_outbox(self, call_mcp: Callable[..., dict] | None, *, wait: bool = True) -> dict:
        """The ctx outbox state (``server``, ``pending``, ``error``, ``stored``); with ``wait=False`` the flush runs on
        a thread of its own and the answer does not wait for ctx (M29)."""
        ...

    def grant_ctx(self, server: str) -> None: ...
    def set_setting(self, key: str, value: Any) -> None: ...
    def hook_runtime(self) -> HookRuntime | None: ...


# ---------------------------------------------------------------------------------------------------------
# Hooks (DESIGN §7.6 veto, §11.4 note delivery, §8.3 side-question tokens)
# ---------------------------------------------------------------------------------------------------------


class SideQuestionTokens:
    """``post_llm_call``'s ``side_question_token`` per session, usable ≤ 60 s after the turn (one redemption)."""

    def __init__(self, ttl_s: float = SIDE_QUESTION_TTL_S, clock: Callable[[], float] = time.monotonic) -> None:
        self._ttl = ttl_s
        self._clock = clock
        self._tokens: dict[str, tuple[str, float]] = {}
        self._lock = threading.Lock()

    def put(self, session_id: str, token: str) -> None:
        with self._lock:
            now = self._clock()
            self._tokens = {k: v for k, v in self._tokens.items() if now - v[1] <= self._ttl}
            self._tokens[session_id] = (token, now)

    def take(self, session_id: str) -> str | None:
        with self._lock:
            entry = self._tokens.pop(session_id, None)
        if entry is None or self._clock() - entry[1] > self._ttl:
            return None
        return entry[0]


class HookSet:
    """The four hook callbacks. They never raise and never build the runtime on the caller's thread: the first call
    of a process starts the build on a thread of its own and waits for it at most ``HOOK_BUILD_WAIT_S``; a failed build
    is retried after ``HOOK_RETRY_MIN_S`` … ``HOOK_RETRY_MAX_S`` (M6). Once the runtime is in place they only touch
    memory."""

    def __init__(self, runtime_factory: Callable[[], HookRuntime | None], tokens: SideQuestionTokens) -> None:
        self._factory = runtime_factory
        self._tokens = tokens
        self._runtime: HookRuntime | None = None
        self._build_lock = threading.Lock()
        self._built: threading.Event | None = None  # set when the running build attempt has ended
        self._deadline = 0.0  # until when hook calls wait for the running build attempt
        self._retry_at = 0.0  # no new build attempt before this (monotonic)
        self._failures = 0
        self._lock = threading.Lock()
        self._offers: dict[str, int] = {}
        self._offered_turn: dict[str, str] = {}
        self._delivered: set[str] = set()

    def callbacks(self) -> dict[str, Callable[..., Any]]:
        return {
            "pre_llm_call": self.pre_llm_call,
            "pre_tool_call": self.pre_tool_call,
            "post_llm_call": self.post_llm_call,
            "post_compaction": self.post_compaction,
        }

    def _rt(self) -> HookRuntime | None:
        runtime = self._runtime
        if runtime is not None:
            return runtime
        with self._build_lock:
            if self._runtime is not None:
                return self._runtime
            now = time.monotonic()
            built = self._built
            if built is None:
                if now < self._retry_at:
                    return None  # a failed build waits for its pause: no I/O on this turn
                built = self._built = threading.Event()
                self._deadline = now + float(HOOK_BUILD_WAIT_S)
                thread = threading.Thread(
                    target=contextvars.copy_context().run,
                    args=(self._build, built),
                    name="ctxh-hook-runtime",
                    daemon=True,
                )
                thread.start()
            wait = max(0.0, self._deadline - now)
        built.wait(wait)
        return self._runtime

    def _build(self, built: threading.Event) -> None:
        """One build attempt (on its own thread): the runtime, or the pause before the next attempt."""
        runtime: HookRuntime | None = None
        try:
            runtime = self._factory()
        except Exception:
            logger.warning("ctx_handover: hook runtime unavailable; the source lock still holds", exc_info=True)
        with self._build_lock:
            if runtime is not None:
                self._runtime, self._failures = runtime, 0
            else:
                self._failures += 1
                pause = min(float(HOOK_RETRY_MAX_S), float(HOOK_RETRY_MIN_S) * 2 ** min(self._failures - 1, 16))
                self._retry_at = time.monotonic() + pause
                logger.warning(
                    "ctx_handover: turns are not vetoed until the hook runtime is built; next attempt in %.0f s", pause
                )
            self._built = None
        built.set()

    def _veto(self, rt: HookRuntime, session_id: str, parent: str | None) -> dict | None:
        entry = rt.lookup(session_id, parent or None)
        if not entry:
            return None
        try:
            text = rt.veto_text(entry)
        except Exception:
            text = (
                "This session was handed over to another machine, so it is locked here. To work on it here again, "
                "run /handover reclaim to take the session back."
            )
        return {"action": "block", "message": text}

    def pre_llm_call(self, session_id: str = "", parent_session_id: str = "", turn_id: str = "", **_kw: Any):
        try:
            rt = self._rt()
            if rt is None or not session_id:
                return None
            block = self._veto(rt, session_id, parent_session_id)
            if block is not None:
                return block
            arrival = rt.arrival(session_id)
            if not arrival or session_id in self._delivered:
                return None
            if str(arrival.get("note_state", "pending")) not in {"pending", "offered"}:
                return None
            note = arrival.get("note")
            if not isinstance(note, str) or not note:
                return None
            with self._lock:
                count = max(self._offers.get(session_id, 0), int(arrival.get("offers") or 0))
                if count >= NOTE_MAX_OFFERS:
                    return None
                self._offers[session_id] = count + 1
                self._offered_turn[session_id] = str(turn_id or "")
            with contextlib.suppress(Exception):
                rt.note_offered(session_id, str(turn_id or ""))
            return {"context": note}
        except Exception:
            logger.debug("ctx_handover pre_llm_call failed", exc_info=True)
            return None

    def pre_tool_call(self, session_id: str = "", **_kw: Any):
        try:
            rt = self._rt()
            if rt is None or not session_id:
                return None
            return self._veto(rt, session_id, None)
        except Exception:
            return None

    def post_llm_call(self, session_id: str = "", turn_id: str = "", side_question_token: str | None = None, **_kw):
        try:
            if session_id and side_question_token:
                self._tokens.put(session_id, str(side_question_token))
            if not session_id:
                return None
            with self._lock:
                offered = session_id in self._offered_turn
                if offered:
                    self._offered_turn.pop(session_id, None)
                    self._delivered.add(session_id)
            if offered:
                rt = self._rt()
                if rt is not None:
                    rt.note_delivered(session_id)
        except Exception:
            logger.debug("ctx_handover post_llm_call failed", exc_info=True)
        return None

    def post_compaction(self, session_id: str = "", old_session_id: str = "", **_kw: Any):
        try:
            rt = self._rt()
            if rt is not None and session_id and old_session_id:
                rt.on_compaction(session_id, old_session_id)
        except Exception:
            logger.debug("ctx_handover post_compaction failed", exc_info=True)
        return None


# ---------------------------------------------------------------------------------------------------------
# One call of a verb
# ---------------------------------------------------------------------------------------------------------


@dataclass
class Call:
    """Context of one command: who asked, from where, how to ask back and how to report."""

    platform: str | None
    session_id: str | None
    session_key: str | None
    asker: Callable[[str, list], str | None] | None
    cli: bool = False
    json_mode: bool = False
    out: list[str] = field(default_factory=list)
    data: dict = field(default_factory=dict)
    exit_code: int = EXIT_OK

    @property
    def local(self) -> bool:
        return self.cli or (self.platform is not None and str(self.platform).lower() in LOCAL_PLATFORMS)

    def say(self, text: str) -> None:
        if text:
            self.out.append(str(text))


@dataclass
class _ConfirmState:
    summary: dict | None = None
    answer: str | None = None
    timed_out: bool = False
    reasons: list[str] = field(default_factory=list)
    yes_refused: list[str] = field(default_factory=list)


class Plugin:
    """Per-``ctx`` holder of the surfaces (slash, CLI, hooks, tool). Construction does no I/O."""

    def __init__(self, ctx: Any, backend_factory: Callable[[Any, Plugin], Backend] | None = None) -> None:
        self.ctx = ctx
        self._backend_factory = backend_factory or (lambda c, p: EngineBackend(c, p))
        self._backend: Backend | None = None
        self._backend_lock = threading.Lock()
        self.tokens = SideQuestionTokens()
        self.broker = _BROKER
        self.hooks = HookSet(self._hook_runtime, self.tokens)

    # -- backend ----------------------------------------------------------------------------------------
    @property
    def backend(self) -> Backend:
        if self._backend is None:
            with self._backend_lock:
                if self._backend is None:
                    self._backend = self._backend_factory(self.ctx, self)
        return self._backend

    def _can_post(self) -> bool:
        try:
            return bool(hostcompat.features(self.ctx).post_message)
        except Exception:
            return False

    def _hook_runtime(self) -> HookRuntime | None:
        return self.backend.hook_runtime()

    def side_question_for(self, session_id: str | None) -> Callable[[str], str | None] | None:
        """``prompt -> answer`` over ``ctx.side_question`` with this session's fresh token, or None (§8.3)."""
        ask = getattr(self.ctx, "side_question", None)
        has = getattr(self.ctx, "has_capability", None)
        if not session_id or not callable(ask):
            return None
        try:
            if callable(has) and not has(SIDE_QUESTION_CAPABILITY):
                return None
        except Exception:
            return None
        tokens = self.tokens

        def side_question(prompt: str) -> str | None:
            token = tokens.take(session_id)
            if token is None:
                return None
            try:
                answer = ask(token, prompt, timeout=45.0)
            except Exception:
                logger.debug("side_question failed", exc_info=True)
                return None
            return answer if isinstance(answer, str) else None

        return side_question

    def agent_request(self, session_id: str, session_key: str | None, peer_name: str) -> None:
        """``allow_agent_start`` (DESIGN §14.3, SEC 5.6): hand this session to ``peer_name`` as soon as the running
        turn ends (``--wait``), without a person: proposed items are left out, any other confirmation stops the job
        with nothing locked. Runs on a worker thread in a copy of the caller's context; never raises."""
        peer = self._peer(peer_name)
        options = surfaces.options_from(surfaces.parse(f"to {shlex.quote(peer.name)} --wait"), self.backend.settings())
        reporter = PostMessageReporter(self.ctx, peer=peer.name, direction="out", enabled=self._can_post())

        def confirm(info: dict) -> str:
            return surfaces.choice_on_timeout((info or {}).get("reasons") or [])

        def work() -> None:
            try:
                with self.broker.bind(reporter):
                    job_id, final = self.backend.start_job(
                        Mode.PUSH,
                        peer,
                        options,
                        session_ref=SessionRef(id=session_id),
                        calling_session=session_id,
                        session_key=session_key,
                        bundle_path=None,
                        confirm=confirm,
                        side_question=None,
                        reporter=reporter,
                    )
                if final is not None:
                    reporter.start(surfaces.render_presend(self.backend.presend_summary(final), peer.name, Mode.PUSH))
                    self.backend.continue_async(job_id)
            except HandoverError as err:
                reporter.finish(surfaces.render_error(err, peer.name))
            except Exception:
                logger.warning("ctx_handover: agent-requested handover failed", exc_info=True)

        context = contextvars.copy_context()
        threading.Thread(target=context.run, args=(work,), name="ctx_handover-agent-request", daemon=True).start()

    # -- entry points -----------------------------------------------------------------------------------
    def slash(
        self,
        raw_args: str = "",
        session_id: str | None = None,
        session_key: str | None = None,
        platform: Any = None,
        source: Any = None,
        **_kw: Any,
    ) -> str:
        """``/handover …`` (sync, so ``ask_choice`` works; long handlers are fine, LAB L2). Never raises."""
        plat = platform if platform is None else str(getattr(platform, "value", platform)).lower()
        asker = self._slash_asker()
        call = Call(platform=plat, session_id=session_id or None, session_key=session_key or None, asker=asker)
        self.run(raw_args or "", call)
        return "\n".join(call.out)

    def _slash_asker(self) -> Callable[[str, list], str | None] | None:
        ask = getattr(self.ctx, "ask_choice", None)
        return ask if callable(ask) else None

    def cli(self, ns: argparse.Namespace) -> int:
        """``hermes handover …``: prints the result, returns the exit code of DESIGN §14.2."""
        tokens = [str(getattr(ns, "verb", None) or "help"), *[str(t) for t in (getattr(ns, "rest", None) or [])]]
        call = Call(platform="cli", session_id=None, session_key=None, asker=_tty_asker(), cli=True)
        self.run(shlex.join(tokens), call)
        if call.json_mode:
            payload = {
                "ok": call.exit_code == EXIT_OK,
                "exit_code": call.exit_code,
                "text": "\n".join(call.out),
                **call.data,
            }
            print(json.dumps(payload, ensure_ascii=False, sort_keys=True, default=str))
        elif call.out:
            print("\n".join(call.out))
        return call.exit_code

    def run(self, raw_args: str, call: Call) -> None:
        parsed = surfaces.parse(raw_args)
        call.json_mode = bool(parsed.args.get("json"))
        if parsed.errors:
            call.say("\n".join(parsed.errors))
            call.exit_code = EXIT_USAGE
            return
        if not allowed_on("cli" if call.cli else call.platform, parsed.verb):
            call.say(REFUSAL)
            call.exit_code = EXIT_USAGE
            return
        handler = getattr(self, "_verb_" + parsed.verb)
        try:
            handler(parsed, call)
        except HandoverError as err:
            call.say(surfaces.render_error(err, (err.details or {}).get("peer") or parsed.args.get("peer")))
            call.exit_code = exit_code_for(err)
            call.data.setdefault("error", {"code": err.code, "message": err.message})
        except Exception as exc:  # the handler never raises into Hermes
            logger.exception("ctx_handover: /handover %s failed", parsed.verb)
            call.say(
                f"ctx_handover failed unexpectedly ({type(exc).__name__}). The Hermes log has the details. "
                "Run /handover doctor to check the setup."
            )
            call.exit_code = EXIT_FAILED

    # -- helpers ----------------------------------------------------------------------------------------
    def _need_session(self, parsed: surfaces.Parsed, call: Call) -> str:
        sid = parsed.args.get("session") or call.session_id
        if not sid:
            raise BadRequest(
                "This command needs a session, and there is none here. In the CLI, name it with --session <id> "
                "(hermes sessions list shows the ids).",
                field="session",
            )
        return str(sid)

    def _resolve_job(self, token: object, call: Call) -> str:
        """The full id of a job named by its printed short form or another unique start or end of its id (L3-F15,
        ``surfaces.match_job``); a caller on a messaging platform is not shown other jobs' ids."""
        text = str(token or "").strip()
        if not text:
            return text
        return surfaces.match_job(text, self.backend.job_ids(), listed=call.local)

    def _peer(self, name: str | None, *, want: str | None = None) -> Peer:
        if not name:
            raise BadRequest("Name the paired device to use. /handover peers lists them.", field="peer")
        peer = self.backend.peer(name)
        if peer is None or peer.revoked_at:
            names = ", ".join(p.name for p in self.backend.peers()) or "none"
            raise NotFound(
                f"No paired device is called {name!r} (paired: {names}). Run /handover pair to pair a new one.",
                peer=name,
            )
        return peer

    def _confirm_fn(self, call: Call, peer_name: str | None, options: Options, state: _ConfirmState):
        def confirm(info: dict) -> str:
            info = info or {}
            reasons = surfaces.reason_names(info.get("reasons") or [])
            summary = surfaces.plan_summary(
                info.get("final_plan"),
                info.get("summary") if isinstance(info.get("summary"), Mapping) else None,
                instruction_files=info.get("instruction_files") or (),
            )
            summary = surfaces.with_include_refused(summary, info.get("final_plan"), options.hints.include)
            suspected = surfaces.suspected_secrets(info)
            summary["suspected_secrets"] = suspected
            # R30: what --yes does not confirm — the conductor's info["yes_exempt"] (it calls back despite --yes for
            # exactly these) together with D's table; a code only the conductor names is a reason here too
            exempt = surfaces.yes_exempt_of(info, reasons)
            reasons += [r for r in exempt if r != surfaces.UNNAMED_EXEMPT and r not in reasons]
            state.summary = summary
            state.reasons = reasons
            if options.yes and not exempt:  # R25: a blanket yes never takes suspected secrets along
                state.answer = "no_proposed" if suspected else "yes"
                return state.answer
            if options.yes:  # R30: --yes does not confirm these; a person does, or nothing is locked
                state.yes_refused = exempt
            question = surfaces.confirm_question(summary, peer_name)
            why = [surfaces.REASON_TEXT.get(r, r) for r in reasons]
            if suspected:  # an item marker, not a reason code (X03): it explains reason (a)
                why.append(surfaces.SUSPECTED_TEXT)
            if why:
                question = f"{question}\n({'; '.join(why)})"
            if suspected:
                question += "\nFiles that look like secrets: " + ", ".join(suspected[:5])
            answer = None
            if call.asker is not None:
                try:
                    answer = call.asker(question, surfaces.CONFIRM_CHOICES)
                except Exception:
                    answer = None
            if answer not in {c["value"] for c in surfaces.CONFIRM_CHOICES}:
                state.timed_out = True
                # what --yes was refused for is not answered by silence either (R30): nothing is locked
                answer = "cancel" if state.yes_refused else surfaces.choice_on_timeout(reasons)
            state.answer = answer
            return answer

        return confirm

    def _start(
        self,
        call: Call,
        mode: Mode,
        peer: Peer | None,
        parsed: surfaces.Parsed,
        *,
        session_ref: SessionRef,
        bundle_path: str | None,
    ) -> None:
        backend = self.backend
        options = surfaces.options_from(parsed, backend.settings())
        state = _ConfirmState()
        direction = "in" if mode in (Mode.PULL, Mode.IMPORT) else "out"
        peer_name = peer.name if peer is not None else None
        holder: dict[str, str] = {}
        if call.cli:
            reporter: Any = TtyReporter(json_mode=call.json_mode, peer=peer_name, direction=direction)
        else:
            reporter = PostMessageReporter(
                self.ctx,
                peer=peer_name,
                direction=direction,
                on_done=lambda: self._final_text(holder.get("job_id"), mode, peer_name, options),
                enabled=self._can_post(),
            )
        confirm = self._confirm_fn(call, peer_name, options, state)
        side_question = self.side_question_for(call.session_id) if mode in (Mode.PUSH, Mode.EXPORT) else None
        with self.broker.bind(reporter):
            job_id, final = backend.start_job(
                mode,
                peer,
                options,
                session_ref=session_ref,
                calling_session=call.session_id,
                session_key=call.session_key,
                bundle_path=bundle_path,
                confirm=confirm,
                side_question=side_question,
                reporter=reporter,
                # typed here, on a local surface (every data-moving verb is in LOCAL_ONLY_VERBS, R24): X07
                include_secret=surfaces.include_secret_from(parsed),
            )
        holder["job_id"] = job_id
        call.data["job_id"] = job_id
        if final is None or options.dry_run:
            summary = state.summary or (backend.presend_summary(final, job_id=job_id) if final is not None else None)
            if options.dry_run and summary is not None:
                call.say(surfaces.render_plan(summary))
                call.say("Dry run (--dry-run): nothing was locked or sent.")
            elif state.answer == "show_plan" and summary is not None:
                call.say(surfaces.render_plan(summary))
                call.say("Nothing was locked. Run the command again to hand over.")
            elif state.timed_out and state.answer == "cancel":
                if summary is not None:
                    call.say(surfaces.render_plan(summary))
                if state.yes_refused:
                    call.say(_yes_refused_text(summary, state.yes_refused))
                call.say("Nobody answered the question, so the handover was cancelled. Nothing was locked.")
                call.exit_code = EXIT_FAILED
                call.data["error"] = _not_confirmed(state, "nobody answered the question; nothing was locked")
            else:
                call.say("Cancelled. Nothing was locked.")
                call.exit_code = EXIT_FAILED if not options.dry_run else EXIT_OK
                if not options.dry_run:
                    call.data["error"] = _not_confirmed(state, "cancelled at the question; nothing was locked")
            return
        summary = backend.presend_summary(final, job_id=job_id)
        # L3-F24: an --include this machine's plan refused is named in the first message
        summary = surfaces.with_include_refused(summary, final, _includes(options, parsed))
        presend = surfaces.render_presend(summary, peer_name, mode)
        if call.cli:
            call.say(presend) if call.json_mode else reporter.info(presend)
            try:
                code = backend.run_foreground(job_id)
            except KeyboardInterrupt:
                try:
                    backend.cancel(job_id)
                except HandoverError as err:  # past the commit point or already ended: the run goes on to its end
                    refused = surfaces.render_error(err, peer_name)
                    call.say(refused) if call.json_mode else reporter.info(refused)
                try:
                    code = backend.run_foreground(job_id)
                except KeyboardInterrupt:
                    call.say(
                        "Stopped waiting. The handover is paused (suspended); run /handover resume "
                        f"{surfaces.short_job(job_id)} to continue it."
                    )
                    call.exit_code = EXIT_DOUBT
                    return
            status = self._status_or_error(job_id)
            call.say(
                self._final_text(job_id, mode, peer_name, options, status=status, include=_includes(options, parsed))
            )
            call.exit_code = int(code)
            self._job_outcome(status, call)
            return
        reporter.start(presend)
        backend.continue_async(job_id)
        sid = surfaces.short_job(job_id)
        if self._can_post():
            call.say(
                f"Handover {sid} is running; progress shows in the notice above. /handover status {sid} has the "
                "details. /handover cancel stops it, as long as the move can still be undone."
            )
        else:  # no progress notice here (plugins.isolation: host, L3-F21): no promise of one
            call.say(
                f"Handover {sid} is running. /handover status {sid} shows its progress and details. /handover cancel "
                "stops it, as long as the move can still be undone."
            )

    def _status_or_error(self, job_id: str) -> dict | HandoverError:
        try:
            return self.backend.job_status(job_id)
        except HandoverError as err:
            return err

    def _job_outcome(self, status: dict | HandoverError, call: Call) -> None:
        """L3-F14: a job the runner ended without success carries its ``last_error`` into ``--json`` (``error.code``,
        e.g. ``session_busy``), as a refusal by the command itself does; the state is reported as well. Success only
        on the explicitly positive exit code 0 of a job in a finished state — anything else keeps its code."""
        if isinstance(status, HandoverError):  # the runner's exit code stands; its record could not be read
            if call.exit_code != EXIT_OK:
                call.data.setdefault("error", {"code": status.code, "message": status.message})
            return
        job = status.get("job") if isinstance(status.get("job"), Mapping) else status
        state = str(job.get("state") or "")
        call.data["state"] = state or None
        if isinstance(job.get("target_session"), Mapping):
            call.data["target_session"] = dict(job["target_session"])
        if call.exit_code == EXIT_OK and state in FINISHED_STATES:
            return
        err = job.get("last_error") if isinstance(job.get("last_error"), Mapping) else None
        if err and err.get("code"):
            call.data.setdefault(
                "error",
                {
                    "code": str(err.get("code")),
                    "message": str(err.get("message") or ""),
                    **({"details": dict(err["details"])} if isinstance(err.get("details"), Mapping) else {}),
                },
            )
        if call.exit_code == EXIT_OK:  # a zero exit code for a job that has not finished is not a success
            call.exit_code = EXIT_FAILED if state not in {"suspended", "in_doubt"} else EXIT_DOUBT

    def _final_text(
        self,
        job_id: str | None,
        mode: Mode,
        peer: str | None,
        options: Options,
        *,
        status: dict | HandoverError | None = None,
        include: Sequence[str] | None = None,
    ) -> str:
        if not job_id:
            return "Handover finished. /handover status shows the result."
        if status is None:  # additive: the CLI path passes the status it reads once for text and --json
            status = self._status_or_error(job_id)
        if isinstance(status, HandoverError):
            return surfaces.render_error(status, peer)
        job = status.get("job") if isinstance(status.get("job"), Mapping) else status
        state = str(job.get("state") or "")
        err = job.get("last_error") if isinstance(job.get("last_error"), Mapping) else None
        short = surfaces.short_job(job_id)
        if state == "in_doubt":
            return surfaces.render_error(InDoubt("commit outcome unknown", job=job_id), peer)
        if state == "aborting":
            # parked before the commit point while undoing (V31): the janitor finishes the abort — never a success text
            lines = [_job_error_text(job_id, err, peer)] if (err or {}).get("code") else []
            lines.append(
                f"Handover {short} stopped before the move became final and is being undone in the background; "
                f"nothing was handed over. /handover status {short} shows when the undo has finished."
            )
            return "\n".join(lines)
        if state in {"aborted", "suspended"}:
            # a cancel by the user ends ``aborted`` with last_error.code == "cancelled" (rendered as such)
            if (err or {}).get("code"):
                text = _job_error_text(job_id, err, peer)
            else:
                ended = "was stopped (aborted)" if state == "aborted" else "is paused (suspended)"
                text = f"Handover {short} {ended}. /handover status {short} shows the details."
            if state == "suspended" and "/handover resume" not in text:
                text += f" Run /handover resume {short} to continue it."
            return text
        if state not in FINISHED_STATES:  # success only after the commit point, never by default
            return (
                f"Handover {short} has not finished (step: {state or 'not recorded'}). /handover status {short} "
                "shows where it is."
            )
        from .jsonutil import from_wire
        from .model import CommitAck

        ack = job.get("ack")
        if isinstance(ack, Mapping):
            try:
                ack = from_wire(CommitAck, dict(ack))
            except HandoverError:
                ack = None
        cont = job.get("continuation")
        cont_result = None
        if isinstance(cont, Mapping) and cont.get("started") is True:
            cont_result = ContinueResult(started=True, pid=cont.get("pid"), log=cont.get("log"))
        cont_error = None
        if isinstance(cont, Mapping) and cont.get("error"):
            cont_error = ContinueRefused(
                str(cont["error"].get("message", "")), details=dict(cont["error"].get("details") or {})
            )
        bundle = job.get("bundle") if isinstance(job.get("bundle"), Mapping) else {}
        text = surfaces.render_final(
            mode,
            ack if not isinstance(ack, Mapping) else None,
            state,
            peer,
            cont_result,
            title=job.get("title"),
            note=job.get("note"),
            origin=job.get("origin"),
            excluded_secrets=job.get("excluded_secrets") or (),
            withheld_stash=job.get("withheld_stash") or (),
            conflicts=job.get("conflicts") or (),
            instruction_files=job.get("instruction_files") or (),
            warnings=job.get("warnings") or (),
            withheld=[str(p) for p in job.get("withheld") or ()],  # V29: summary["withheld"], a list of paths
            # L3-F24: the --include paths the job left out (its ``exclusions``), as the first message named them
            include_refused=surfaces.refused_includes(
                job.get("exclusions"), include if include is not None else options.hints.include
            ),
            continue_error=cont_error,
            bundle_path=bundle.get("path"),
            bundle_bytes=bundle.get("size"),
            # the job's own record says whether the source was kept (O3/V36); the command's --keep only stands
            # in for a status that does not carry it
            keep=job.get("source_kept") is True if "source_kept" in job else options.keep_source,
            remote_gateway=bool(bundle.get("remote")),
            job=job_id,
            target_session=job.get("target_session") if isinstance(job.get("target_session"), Mapping) else None,
        )
        if state == "retiring" and job.get("next_action") and mode not in (Mode.PULL, Mode.IMPORT):
            text += f"\nNext: {job['next_action']}"
        return text

    # -- verbs ------------------------------------------------------------------------------------------
    def _verb_help(self, parsed: surfaces.Parsed, call: Call) -> None:
        call.say(surfaces.help_text(parsed.args.get("topic")))

    def _verb_to(self, parsed: surfaces.Parsed, call: Call) -> None:
        sid = self._need_session(parsed, call)
        peer = self._peer(parsed.args.get("peer"))
        if peer.direction == "inbound":
            if Right.PULL not in peer.rights:
                raise Forbidden(
                    f"{peer.name} is not allowed to take sessions from this machine (it was paired without that "
                    "right).",
                    right="pull",
                    peer=peer.name,
                    details={"right": "pull"},
                )
            options = surfaces.options_from(parsed, self.backend.settings())
            offer = self.backend.create_offer(
                peer,
                SessionRef(id=sid),
                options,
                side_question=self.side_question_for(sid),
                include_secret=surfaces.include_secret_from(parsed),
            )
            call.data["offer"] = offer
            call.say(surfaces.render_offer(offer, peer.name, self.backend.local_name(), now=time.time()))
            if parsed.args.get("continue"):
                call.say(
                    f"--continue belongs to the machine that takes the session: on {peer.name}, run /handover take "
                    f"{self.backend.local_name()} --continue."
                )
            return
        if Right.PUSH not in peer.rights:
            raise Forbidden(
                f"{peer.name} does not let this machine send sessions there (push was not granted at pairing).",
                right="push",
                peer=peer.name,
            )
        self._start(call, Mode.PUSH, peer, parsed, session_ref=SessionRef(id=sid), bundle_path=None)

    def _resolve_take(self, parsed: surfaces.Parsed, call: Call) -> tuple[Peer, str | None]:
        pos = list(parsed.args.get("positionals") or [])
        dial = [p for p in self.backend.peers() if p.direction == "dial" and not p.revoked_at]
        if len(pos) == 2:
            return self._peer(pos[0]), pos[1]
        if len(pos) == 1:
            named = self.backend.peer(pos[0])
            if named is not None and not named.revoked_at:
                return named, None
            if len(dial) == 1:
                return dial[0], pos[0]
            raise NotFound(f"No paired device is called {pos[0]!r}. /handover peers lists them.", peer=pos[0])
        if len(dial) == 1:
            return dial[0], None
        if not dial:
            raise NotFound("There is no paired device to take a session from. Run /handover pair first.")
        if call.asker is not None:
            picked = call.asker("Take a session from which device?", [p.name for p in dial])
            for p in dial:
                if picked == p.name:
                    return p, None
        raise BadRequest(
            "Name the device to take a session from: /handover take <peer> (paired: "
            f"{', '.join(p.name for p in dial)}).",
            field="peer",
        )

    def _pick_remote(self, peer: Peer, call: Call) -> SessionRef | None:
        choices = self.backend.remote_choices(peer, limit=20)
        options: list[dict] = []
        if self.backend.settings().get("accept_offers", "ask") != "off":
            for o in choices.get("offers") or ():
                title = (o.get("session") or {}).get("title") if isinstance(o.get("session"), Mapping) else None
                options.append(
                    {
                        "value": "offer:" + str(o.get("offer_id")),
                        "label": f"Offer: {title or o.get('session') or o.get('offer_id')}",
                        "description": "set aside for this machine to take, expires "
                        + surfaces.when(o.get("expires_at")),
                    }
                )
        now = time.time()
        for s in choices.get("sessions") or ():
            age = now - float(s.get("last_active_at") or now)
            mins = int(max(0, age) // 60)
            ago = f"{mins // 60} h" if mins >= 60 else f"{mins} min"
            options.append(
                {
                    "value": "session:" + str(s.get("id")),
                    "label": f"{s.get('title') or s.get('id')} · {ago} ago · {s.get('message_count', '?')} messages",
                    "description": str(s.get("cwd") or ""),
                }
            )
        if not options:
            raise NotFound(f"{peer.name} has no session to take.", peer=peer.name)
        if call.asker is None:
            lines = [
                f"Name the session to take: /handover take {peer.name} <session-id> (or add --latest for the most "
                "recent one, or --offer <id> for one set aside for this machine)."
            ]
            lines += [f"  {o['value'].split(':', 1)[1]} — {o['label']}" for o in options]
            raise BadRequest("\n".join(lines), field="session")
        picked = call.asker(f"Which session do you want to take from {peer.name}?", options)
        if not picked:
            return None
        kind, _, ident = str(picked).partition(":")
        return SessionRef(offer_id=ident) if kind == "offer" else SessionRef(id=ident)

    def _verb_take(self, parsed: surfaces.Parsed, call: Call) -> None:
        peer, sid = self._resolve_take(parsed, call)
        if peer.direction != "dial":
            raise BadRequest(
                f"This machine cannot reach {peer.name}: {peer.name} connects to this machine, not the other way "
                f"round, so take does not work here. To bring a session from {peer.name} to this machine, run "
                f"/handover to {self.backend.local_name()} on {peer.name}.",
                peer=peer.name,
            )
        if Right.PULL not in peer.rights:
            raise Forbidden(
                f"{peer.name} does not let this machine take sessions from there (pull was not granted at pairing).",
                right="pull",
                peer=peer.name,
            )
        if parsed.args.get("latest"):
            ref = SessionRef(latest=True)
        elif parsed.args.get("offer"):
            ref = SessionRef(offer_id=str(parsed.args["offer"]))
        elif sid:
            ref = SessionRef(id=sid)
        else:
            picked = self._pick_remote(peer, call)
            if picked is None:
                call.say("No session was chosen. Nothing was locked.")
                return
            ref = picked
        self._start(call, Mode.PULL, peer, parsed, session_ref=ref, bundle_path=None)

    def _verb_export(self, parsed: surfaces.Parsed, call: Call) -> None:
        sid = self._need_session(parsed, call)
        peer = self._peer(parsed.args["for_peer"]) if parsed.args.get("for_peer") else None
        path = parsed.args.get("path")
        if not parsed.args.get("dry_run") and not self.backend.identity(create=False):
            # A handover file is signed with this profile's key (``bundle``: manifest.sig, read back by the resumed
            # commit and trusted on import on this profile and by a device paired later). A profile that never paired
            # has none yet: the export, an operator verb like ``identity rotate`` (R16), creates it before the job
            # starts, so an export that stops later keeps the key. A dry run writes no file and creates no key.
            ident = self.backend.identity(create=True)  # creates the key or raises (EnvNotWritable …)
            call.say(
                f"This machine had no handover key yet; the export created one ({ident['fingerprint']}) to sign "
                "the handover file. /handover identity shows it."
            )
        self._start(
            call,
            Mode.EXPORT,
            peer,
            parsed,
            session_ref=SessionRef(id=sid),
            bundle_path=self._typed_path(str(path), call, sid) if path else None,
        )

    def _verb_import(self, parsed: surfaces.Parsed, call: Call) -> None:
        sid = parsed.args.get("session") or call.session_id
        bundle = self._typed_path(str(parsed.args["bundle"]), call, str(sid) if sid else None)
        if not os.path.exists(bundle):
            raise NotFound(
                f"No handover file at {bundle}. Give the path of the .ctxh.tar file (or of the folder it was unpacked "
                "into)."
            )
        self._start(call, Mode.IMPORT, None, parsed, session_ref=SessionRef(), bundle_path=bundle)

    def _typed_path(self, raw: str, call: Call, session_id: str | None) -> str:
        """A bundle path as the person typed it, made absolute without the process's own folder or ``HOME`` (W4,
        L3-F20): under ``plugins.isolation: host`` the plugin host runs in HERMES_HOME with a profile ``HOME``, and a
        gateway runs wherever it was started. ``~`` is the home Hermes' own file tools use
        (``hostcompat.effective_home``); a relative path is the terminal's working folder in ``hermes handover`` and
        the calling session's working folder (its row, R11) in a chat — refused when that is unknown."""
        text = raw.strip()
        if text == "~" or text.startswith(("~/", "~\\")):
            try:
                home = str(hostcompat.effective_home())
            except HandoverError:
                home = os.path.expanduser("~")
            return os.path.normpath(home + text[1:])
        if text.startswith("~"):
            text = os.path.expanduser(text)  # ~user: that account's home
        if os.path.isabs(text):
            return os.path.normpath(text)
        if call.cli:
            return os.path.abspath(text)  # the terminal's working folder: the CLI runs where it was typed
        base = None
        if session_id:
            with contextlib.suppress(Exception):
                base = self.backend.session_cwd(session_id)
        if isinstance(base, str) and os.path.isabs(base) and os.path.isdir(base):
            return os.path.normpath(os.path.join(base, text))
        raise BadRequest(
            "Give the handover file as a full path, or as one that starts with ~/: this chat has no project folder "
            f"that {text} could be found in."
        )

    def _own_jobs(self, status: dict, call: Call) -> dict:
        if call.local:
            return status
        jobs = [j for j in status.get("jobs") or () if call.session_id and j.get("calling_session") == call.session_id]
        return {**status, "jobs": jobs, "pulled_by": [], "pull_log": [], "outbox_pending": 0, "disk": {}}

    def _verb_status(self, parsed: surfaces.Parsed, call: Call) -> None:
        backend = self.backend
        flush = backend.flush_outbox(getattr(self.ctx, "call_mcp", None), wait=False)  # ctx never holds status (M29)
        job = self._resolve_job(parsed.args.get("job"), call) or None
        status = dict(backend.job_status(job))
        if job and not call.local:
            owner = (status.get("job") or status).get("calling_session")
            if not call.session_id or owner != call.session_id:
                call.say(REFUSAL)
                call.exit_code = EXIT_USAGE
                return
        if call.session_id:
            status["session"] = backend.session_state(call.session_id)
        status["ctx"] = {**(status.get("ctx") or {}), **(flush or {})}
        status = self._own_jobs(status, call) if not job else status
        call.data["status"] = status
        if job:
            jobs = [status["job"]] if isinstance(status.get("job"), Mapping) else status.get("jobs") or []
            status = {**status, "jobs": jobs}
        call.say(surfaces.render_status(status))
        if job:
            entry = (status.get("jobs") or [{}])[0]
            call.say(surfaces.render_job_details(entry if isinstance(entry, Mapping) else {}))

    def _verb_peers(self, parsed: surfaces.Parsed, call: Call) -> None:
        backend = self.backend
        sub = parsed.args.get("sub", "list")
        names = parsed.args.get("names") or []
        if sub == "list":
            call.say(surfaces.render_peers(backend.peers(include_revoked=True)))
            return
        if sub == "show":
            call.say(surfaces.render_peers([self._peer(names[0])]))
            return
        if sub == "revoke":
            peer = self._peer(names[0])
            if peer.direction != "inbound":
                raise BadRequest(
                    f"{peer.name} is a machine this one connects to, so revoke does not apply here. Run /handover "
                    f"peers remove {peer.name} to forget it on this machine; to take this machine's access away, "
                    f"revoke this machine on {peer.name} itself.",
                    peer=peer.name,
                )
            aborted = backend.revoke_peer(peer.name)
            call.say(
                f"Revoked {peer.name}: its key is no longer accepted here, and {len(aborted)} unfinished handovers "
                "with it were stopped. If the device is lost, also change the dashboard token of Hermes on this "
                "machine (HERMES_DASHBOARD_SESSION_TOKEN) — the device may have it stored."
            )
            return
        if sub == "remove":
            peer = self._peer(names[0])
            if peer.direction != "dial":  # the ledger removes dial entries only (Ledger.remove_peer)
                raise BadRequest(
                    f"{peer.name} connects to this machine, and remove is only for machines this one connects to. "
                    f"Run /handover peers revoke {peer.name} to stop accepting its key here.",
                    peer=peer.name,
                )
            if backend.remove_peer(peer.name) is not True:
                raise NotFound(f"{peer.name} was not removed; /handover peers lists what is paired.", peer=peer.name)
            call.say(f"Removed {peer.name} from this machine. Pair again to use it.")
            return
        if sub == "rename":
            old, new = names
            if not backend.rename_peer(old, new):
                raise ConflictError(
                    f"Could not rename {old!r} to {new!r}: no paired device is called {old!r}, or the name {new!r} "
                    "is already taken."
                )
            call.say(f"Renamed {old} to {new}.")

    def _listen_url(self) -> str | None:
        settings = self.backend.settings()
        if settings.get("listen_url"):
            return str(settings["listen_url"]).rstrip("/")
        config = self.backend.config()
        for section in ("webapp", "dashboard"):
            sec = config.get(section) if isinstance(config, Mapping) else None
            url = sec.get("public_url") if isinstance(sec, Mapping) else None
            if isinstance(url, str) and url.strip():
                return url.strip().rstrip("/")
        return None

    def _verb_pair(self, parsed: surfaces.Parsed, call: Call) -> None:
        backend = self.backend
        args = parsed.args
        if args.get("pair_string"):
            gate = surfaces.gate_from_settings(
                backend.settings(), {"gate": args.get("gate")} if args.get("gate") else {}
            )
            missing = self._missing_gate_secret(gate)
            if missing:
                raise BadRequest(missing, field="peer_token")
            peer = backend.redeem_pair(
                str(args["pair_string"]),
                name=args.get("name"),
                gate=gate,
                allow_insecure=bool(args.get("allow_insecure")),
            )
            rights = ",".join(sorted(str(r) for r in peer.rights))
            call.say(
                f"Paired with {peer.name} (rights {rights}: push sends sessions there, pull takes them from there; "
                f"its key {surfaces.fingerprint_of(peer.pubkey)}). Run /handover take {peer.name} to bring a session "
                f"from there to this machine, or /handover to {peer.name} to send this one there."
            )
            return
        url = self._listen_url()
        if not url:
            raise BadRequest(
                "Pairing needs the web address of this machine first. In Settings → Plugins → ctx_handover, fill in "
                "'Address other devices use to reach this gateway' (listen_url) — the URL the other machine uses to "
                "reach Hermes here — then run /handover pair again.",
                field="listen_url",
            )
        from . import pairing  # lazy like every engine import of this verb path (create_pair_code imports it too)

        rights = args.get("rights") or frozenset({Right.PUSH, Right.PULL})
        ttl = int(args.get("ttl_s") or pairing.DEFAULT_TTL_S)
        code = backend.create_pair_code(rights=rights, name_hint=str(args.get("name") or ""), ttl_s=ttl, url=url)
        call.data["pair"] = {k: v for k, v in code.items() if k != "pair_string"}
        minutes = max(1, ttl // 60)
        call.say(
            "\n".join(
                [
                    f"Pairing line (valid {minutes} min, works once, rights "
                    f"{','.join(sorted(str(r) for r in rights))}: push lets the other machine send sessions here, "
                    "pull lets it take sessions from here).",
                    "On the other machine, run:",
                    f"/handover pair {code['pair_string']}",
                    "Before that, enter the dashboard token of Hermes on this machine (or its dashboard user name and "
                    "password) in the ctx_handover settings on the other machine, under 'Dashboard token of the other "
                    "gateway'. The pairing line never contains it.",
                    f"This machine's key: {code.get('fingerprint', '?')} (the other machine checks it when it pairs)",
                ]
            )
        )

    def _missing_gate_secret(self, gate: GateAuth) -> str | None:
        where = "Settings → Plugins → ctx_handover"
        if gate.mode in (GateMode.SESSION_TOKEN, GateMode.BEARER):
            if not hostcompat.read_secret(gate.token_env):
                return (
                    "Pairing needs the dashboard token of Hermes on the other machine, and none is stored here yet. "
                    f"Fill in 'Dashboard token of the other gateway' in {where} (it is saved as {gate.token_env} in "
                    "this profile's .env file), then run the /handover pair line again."
                )
        elif gate.mode is GateMode.BASIC_LOGIN and (not gate.username or not hostcompat.read_secret(gate.password_env)):
            return (
                "Pairing needs the user name and password of the dashboard on the other machine (peer_gate "
                f"basic_login). Fill in 'Dashboard user name' and 'Dashboard password' in {where}, then run the "
                "/handover pair line again."
            )
        return None

    def _verb_reclaim(self, parsed: surfaces.Parsed, call: Call) -> None:
        sid = self._need_session(parsed, call)
        result = self.backend.reclaim(sid, force=bool(parsed.args.get("force")))
        call.data["reclaim"] = result
        # L3-F14: success only when cluster A says so (``ok is True``); a result without ``ok`` counts only for a
        # session that is active here again. A refusal or "nothing to reclaim" is an error with a code and an exit
        # code of DESIGN §14.2 (``invalid_state`` ⇒ 3, ``not_found`` ⇒ 2), never ``ok: true``.
        ok = result.get("ok") is True if "ok" in result else result.get("state") in ("reclaimed", "released")
        message = result.get("message") or (
            "Reclaimed: you took the session back, and it is active here again." if ok else "Nothing to reclaim."
        )
        call.say(str(message))
        if not ok:
            err = result.get("error") if isinstance(result.get("error"), Mapping) else {}
            code = str(err.get("code") or "not_reclaimed")
            call.data["error"] = {
                "code": code,
                "message": str(err.get("message") or message),
                **({"details": dict(err["details"])} if isinstance(err.get("details"), Mapping) else {}),
            }
            call.exit_code = _EXIT_BY_CODE.get(code, EXIT_FAILED)
        if result.get("target_notified") is True:
            call.say("The other machine was told that this session is active here again.")
        warnings = [str(w) for w in result.get("warnings") or ()]
        for warning in warnings:
            call.say(f"Warning: {warning}")
        if (
            ok
            and result.get("state") == "reclaimed"
            and result.get("target_notified") is not True
            and result.get("export") is not True
        ):
            # R35 (L3-F18): after a handover that reached the other side the copy there stays active; when it pulled
            # the session or could not be reached it is never told, and the user has to know that. The sentence hangs
            # on the structured result — B's ``state``, A's ``target_notified`` (True only for a delivered notice) and
            # ``export`` (``EngineBackend.reclaim``: an export's other copy is the bundle, which its own warning names)
            # — never on a warning's wording (review M30). Unknown counts as "not told".
            call.say(
                "The copy on the other machine is not told that you took the session back (that machine took the "
                "session from here itself, or it could not be reached). That copy stays active there until someone "
                "ends it."
            )

    def _job_for(self, parsed: surfaces.Parsed, call: Call) -> str:
        job = parsed.args.get("job")
        if job:
            return self._resolve_job(job, call)
        status = self.backend.job_status(None)
        active = [j for j in status.get("jobs") or () if j.get("active")]
        mine = [j for j in active if call.session_id and j.get("calling_session") == call.session_id]
        pick = mine or active
        if len(pick) == 1:
            return str(pick[0]["job_id"])
        if not pick:
            raise NotFound("No handover is running.")
        raise BadRequest(
            "Several handovers are running; name one: " + ", ".join(surfaces.short_job(j["job_id"]) for j in pick)
        )

    def _verb_cancel(self, parsed: surfaces.Parsed, call: Call) -> None:
        job = self._job_for(parsed, call)
        result = self.backend.cancel(job, force=True) if parsed.args.get("force") else self.backend.cancel(job)
        call.say(str(result) or f"Cancel requested for handover {surfaces.short_job(job)}.")

    def _verb_resume(self, parsed: surfaces.Parsed, call: Call) -> None:
        job = self._resolve_job(parsed.args.get("job"), call) or None
        if not job:
            status = self.backend.job_status(None)
            suspended = [j for j in status.get("jobs") or () if j.get("state") == "suspended"]
            if len(suspended) != 1:
                raise BadRequest(
                    "Name the paused (suspended) handover to continue: /handover resume <job> (/handover status "
                    "lists them)."
                )
            job = suspended[0]["job_id"]
        self.backend.resume(str(job))
        call.say(
            f"Handover {surfaces.short_job(job)} continues; /handover status {surfaces.short_job(job)} shows progress."
        )

    def _verb_identity(self, parsed: surfaces.Parsed, call: Call) -> None:
        if parsed.args.get("sub") == "rotate":
            ident = self.backend.rotate_identity()
            call.say(
                f"New key {ident.get('fingerprint')}. Paired devices no longer recognise this machine: pair each of "
                "them again."
            )
            return
        ident = self.backend.identity(create=False)
        if not ident:
            call.say(
                "This machine has no handover key yet (the key paired devices use to recognise it). Pairing "
                "(/handover pair) or the first /handover export creates it."
            )
            return
        call.say(f"This machine: instance {ident.get('instance_id')}, handover key {ident.get('fingerprint')}.")

    def _verb_gc(self, parsed: surfaces.Parsed, call: Call) -> None:
        job = self._resolve_job(parsed.args.get("job"), call) or None
        force = {"force": True} if parsed.args.get("force") else {}
        result = self.backend.gc(job_id=job, all_jobs=bool(parsed.args.get("all")), **force)
        call.data["gc"] = result
        text = f"Freed {surfaces.human_bytes(result.get('freed_bytes', 0))} of handover data"
        if parsed.args.get("job") or parsed.args.get("all"):
            text += f"; removed everything of {result.get('jobs', 0)} handovers"
        if result.get("skipped"):
            text += f"; kept {result['skipped']} unfinished handovers (/handover status lists them)"
        if result.get("deleted"):
            from .materialize import files_named

            text += f"; deleted with it, the only copy of: {files_named(result['deleted'])}"
        call.say(text + ".")
        for kept in result.get("only_copy") or ():  # one line each: what somebody has to put back or give up
            call.say(f"Kept: {kept['message']}.")

    def _verb_logs(self, parsed: surfaces.Parsed, call: Call) -> None:
        job = self._resolve_job(parsed.args["job"], call)
        if not call.local:
            owner = (self.backend.job_status(job).get("job") or {}).get("calling_session")
            if not call.session_id or owner != call.session_id:
                call.say(REFUSAL)
                call.exit_code = EXIT_USAGE
                return
        events = self.backend.logs(job)
        if not events:
            call.say(f"No log entries for handover {surfaces.short_job(job)}.")
            return
        for ev in events[-50:]:
            call.say(
                f"{surfaces.when(ev.get('ts'))} {ev.get('kind', '')} {ev.get('step') or ''} {ev.get('state') or ''} "
                f"{json.dumps(ev.get('data') or {}, ensure_ascii=False, sort_keys=True)[:300]}".strip()
            )

    def _verb_setup(self, parsed: surfaces.Parsed, call: Call) -> None:
        backend = self.backend
        settings = backend.settings()
        lines: list[str] = []
        if call.asker is not None:
            current = settings.get("inbound", "auto")
            choice = call.asker(
                f"Should this machine accept handovers from paired devices? (now: {current})",
                [
                    {
                        "value": "auto",
                        "label": "auto — only while a device that connects to this machine is paired, or a pairing "
                        "line is waiting",
                    },
                    {"value": "on", "label": "on — always"},
                    {"value": "off", "label": "off — never; other machines see this plugin as not installed"},
                ],
            )
            if choice in {"auto", "on", "off"} and choice != current:
                lines.append(_set_or_explain(backend, "inbound", choice))
        roots = ", ".join(_root_shown(r) for r in settings.get("allow_roots") or [])
        lines.append(
            f"Project folders handed to this machine go to {_root_shown(settings.get('workspace_root'))} (setting "
            f"workspace_root). The plugin writes files only under {roots} (setting allow_roots)."
        )
        server = ctxrecords.detect(backend.config())
        if server is None:
            lines.append("ctx: not used (ctx_checkpoint is not your memory provider). Handovers work without it.")
        elif call.asker is not None:
            answer = call.asker(
                "ctx_checkpoint is your memory provider. Should each handover leave one note in ctx, with secrets "
                f"masked (MCP server {server})?",
                [{"value": "yes", "label": "Yes, record handovers in ctx"}, {"value": "no", "label": "No"}],
            )
            if answer == "yes":
                try:  # the operator's grant, written with Hermes' config writer (W108, K-5)
                    backend.grant_ctx(server)
                    lines.append(f"ctx: handovers are recorded through MCP server {server}.")
                except CapabilityMissing as err:
                    command = (err.details or {}).get("command")
                    lines.append(
                        f"ctx: the MCP allowlist was not written ({(err.details or {}).get('reason') or err.message}), "
                        f"so the plugin may not use {server} yet." + (f" Run: {command}" if command else "")
                    )
                lines.append(_set_or_explain(backend, "ctx_persist", "auto"))
            elif answer == "no":
                lines.append(_set_or_explain(backend, "ctx_persist", "off"))
                lines.append("ctx: off. Handovers are not recorded in ctx.")
        else:
            lines.append(
                f"ctx: to record handovers in {server}, run /handover setup where it can ask you (the CLI in a "
                "terminal, the TUI or Desktop) and answer the question there."
            )
        url = self._listen_url()
        lines += _gate_advice(url)
        call.say("\n".join(lines))

    def _verb_doctor(self, parsed: surfaces.Parsed, call: Call) -> None:
        measure = bool(parsed.args.get("measure"))
        if measure and not call.local:  # up to 15 MiB of test bodies per paired gateway: an operator's choice
            call.say(REFUSAL)
            call.exit_code = EXIT_USAGE
            return
        checks = local_checks(self.ctx, self.backend)
        try:
            checks += self.backend.doctor_checks(measure=measure)
        except HandoverError as err:
            checks.append(
                {
                    "name": "engine",
                    "ok": False,
                    "detail": "the handover checks could not run: " + surfaces.render_error(err, None),
                }
            )
        call.data["checks"] = checks
        for c in checks:
            mark = "ok" if c.get("ok") is True else "FAIL" if c.get("ok") is False else "warn"
            text = f"[{mark}] {c.get('name')}: {c.get('detail', '')}"
            if c.get("remedy") and c.get("ok") is not True:
                text += f" → {c['remedy']}"
            call.say(text)
        if any(c.get("ok") is False for c in checks):
            call.exit_code = EXIT_FAILED


# ---------------------------------------------------------------------------------------------------------
# Doctor: checks that need no engine (DESIGN §14.1 doctor, R17, SEC 1.1)
# ---------------------------------------------------------------------------------------------------------


def local_checks(ctx: Any, backend: Backend) -> list[dict]:
    """Host capabilities, runtime imports, credential exposure and approvals, without touching the engine."""
    checks: list[dict] = []
    try:
        feats = hostcompat.features(ctx)
        checks.append(
            {
                "name": "Hermes session store",
                "ok": feats.session_db_ok,
                "detail": (
                    "Hermes offers everything the plugin needs to read and write sessions (storage interface)"
                    if feats.session_store == hostcompat.SESSION_STORE_PERSISTENCE
                    else "Hermes offers everything the plugin needs to read and write sessions (SessionDB)"
                )
                if feats.session_db_ok
                else "this Hermes version lacks parts the plugin needs; missing: " + ", ".join(feats.missing),
                "remedy": "update Hermes to the newest release"
                if feats.session_store == hostcompat.SESSION_STORE_PERSISTENCE
                else "update Hermes to 0.22.6 or newer",
            }
        )
        checks.append(
            {
                "name": "progress and questions",
                "ok": True if feats.post_message else None,
                "detail": f"progress notices in the chat: {'yes' if feats.post_message else 'no'} (post_message); "
                f"questions with choices: {'yes' if feats.ask_choice else 'no'} (ask_choice)",
            }
        )
        if feats.host_isolated or _isolation_of(backend) == "host":
            checks.append(_host_isolation_check(backend))
    except Exception as exc:
        checks.append(
            {
                "name": "Hermes",
                "ok": False,
                "detail": f"could not check what this Hermes version offers ({type(exc).__name__})",
            }
        )
    for module in ("cryptography", "httpx", "compression.zstd"):
        try:
            found = importlib.util.find_spec(module) is not None
        except (ImportError, ValueError):
            found = False
        checks.append(
            {
                "name": f"import {module}",
                "ok": found,
                "detail": "Python module available" if found else "Python module missing",
                "remedy": "this Hermes installation lacks a module it should include; reinstall Hermes",
            }
        )
    settings = backend.settings()
    config = backend.config()
    rejected = settings_rules.problems(settings_rules.raw_settings(config))
    if rejected:  # values the one normaliser replaced by their default (V22): Hermes only warns at load
        checks.append(
            {
                "name": "settings",
                "ok": None,
                "detail": " ".join(rejected),
                "remedy": "correct these values in Settings → Plugins → ctx_handover; until then their defaults apply",
            }
        )
    peer_names = ", ".join(p.name for p in backend.peers() if p.direction == "dial") or "the other machine"
    warnings_of = _gate_warnings()
    for key, env in surfaces.SECRET_ENVS.items():
        try:
            stored = bool(hostcompat.read_secret(env))
        except HandoverError:
            stored = False
        if stored:
            what = "dashboard token" if key == "peer_token" else "dashboard password"
            gate = GateAuth(mode=GateMode.SESSION_TOKEN if key == "peer_token" else GateMode.BASIC_LOGIN)
            lines = warnings_of(gate, env_mode=None) if warnings_of is not None else []
            checks.append(
                {
                    "name": f"stored {what}",
                    "ok": None,
                    "detail": f"{env} (for {peer_names}): "
                    + ("; ".join(lines) or "it opens the whole Hermes dashboard there, not only ctx_handover"),
                    "remedy": "on the other machine, put a reverse proxy (a web server in front of Hermes) that passes "
                    "only /api/plugins/ctx_handover/ and checks a header of its own; enter that header here under "
                    "peer_extra_headers",
                }
            )
    try:
        env_path = Path(hostcompat.hermes_paths().home) / ".env"
        mode = stat.S_IMODE(env_path.stat().st_mode)
        if warnings_of is not None:
            lines = warnings_of(None, env_mode=mode)
        else:
            lines = [f"group- or world-readable (mode {mode:o})"] if mode & 0o077 else []
        if lines:
            checks.append(
                {
                    "name": "profile .env permissions",
                    "ok": None,
                    "detail": f"{env_path}: {'; '.join(lines)} — it holds this machine's handover key and any stored "
                    "dashboard token",
                    "remedy": f"chmod 600 {env_path} (then only your account can read it)",
                }
            )
        else:
            checks.append(
                {
                    "name": "profile .env permissions",
                    "ok": True,
                    "detail": f"only its owner can read it (mode {mode:o})",
                }
            )
    except FileNotFoundError:
        checks.append({"name": "profile .env permissions", "ok": True, "detail": "no .env file yet"})
    except Exception as exc:
        checks.append({"name": "profile .env permissions", "ok": None, "detail": f"not checked ({type(exc).__name__})"})
    if settings.get("allow_remote_continue"):
        ok, detail = _continue_check(config)
        checks.append({"name": "allow_remote_continue", "ok": ok, "detail": detail})
    server = ctxrecords.server_for(config, settings)
    if server is not None:
        granted = ctxrecords.allowed(config, server)
        checks.append(
            {
                "name": "ctx records",
                "ok": True if granted else None,
                "detail": f"MCP server {server} "
                + ("allowed" if granted else "not in mcp_allowlist yet, so no handover notes are sent to ctx"),
                "remedy": "run /handover setup and allow ctx recording, or set ctx_persist: off",
            }
        )
    return checks


HOST_ISOLATION_DETAIL = (
    "plugins.isolation: host — Hermes runs ctx_handover in its plugin host, and `hermes serve` forwards this gateway's "
    "ctx_handover routes there (each request and answer buffered). Verified end to end under host: a paired device "
    "pulling a session from here through `hermes serve`, and `take` started here. Not verified under host: this "
    "gateway's own listener as the address other devices use, pushes and offers to this gateway, `--continue` here, "
    "and `to`, `export` or `import` started here. Also: no `hermes handover` CLI (use the slash form), no progress "
    "notices, and the core buffers request bodies before this plugin's limit"
)
"""L3-F21 (R33 as corrected by the lab): upstream forwards a user plugin's dashboard routes to the profile's plugin
host under ``host`` (``hermes_cli/web_server_dashboard.py`` ``_mount_one_plugin_api`` → ``_mount_hosted_plugin_api``),
and the lab pulled through such a ``hermes serve`` (L15, four of five runs ``done``; the fifth was refused
``listener_missing`` right after a restart, cause not established). The rest was not run under ``host``: the text names
it as not verified instead of promising or refusing it."""
HOST_ISOLATION_REMEDY = (
    "plugins.isolation: in_process (the default) is the verified setup for everything listed as not verified; under "
    "host, let devices that dial this gateway use its `hermes serve` address"
)


def _isolation_of(backend: Backend) -> str | None:
    """``plugins.isolation`` of this profile's config (``in_process`` when absent), or None when unreadable."""
    try:
        plugins = (backend.config() or {}).get("plugins")
    except Exception:
        return None
    value = plugins.get("isolation") if isinstance(plugins, Mapping) else None
    return str(value).strip().lower() if isinstance(value, str) and value.strip() else "in_process"


def _host_isolation_check(backend: Backend) -> dict:
    """The doctor line for ``plugins.isolation: host`` (R33, lab L15, L3-F21): a warning that says what ran end to end
    under host and what did not — never a FAIL, since a pull through ``hermes serve`` works there. Paired devices that
    dial this gateway (``inbound: on``, or ``auto`` with a paired dialer) are named with the verified address."""
    try:
        inbound = str(backend.settings().get("inbound") or "auto").lower()
    except Exception:
        inbound = "auto"
    try:
        dialers = [p.name for p in backend.peers() if p.direction == "inbound" and not p.revoked_at]
    except Exception:
        dialers = []
    detail = HOST_ISOLATION_DETAIL
    if inbound == "off":
        detail += ". inbound: off — no paired device reaches this gateway's routes in any isolation mode"
    elif inbound == "on" or dialers:
        who = ", ".join(dialers) if dialers else "paired devices"
        detail += (
            f". Paired devices that dial this gateway: {who} (inbound: {inbound}) — the verified way for them is the "
            "`hermes serve` address of this machine"
        )
    return {"name": "plugin isolation", "ok": None, "detail": detail, "remedy": HOST_ISOLATION_REMEDY}


def _job_error_text(job_id: str, err: Mapping | None, peer: str | None) -> str:
    """The person's text for a job's ``last_error`` (``{code, message, details}``) through its error class."""
    err = err or {}
    klass = error_class(str(err.get("code"))) or HandoverError
    details = {"job": job_id, **dict(err.get("details") or {})}
    return surfaces.render_error(klass(str(err.get("message") or ""), details=details), peer)


def _root_shown(spec: object) -> str:
    """A configured root as this gateway resolves it (``paths.expand_handover_root``, R29: the default
    ``~/hermes-handover`` is ``<HERMES_HOME>/handover-workspaces`` when it lies inside the Hermes home); the setting as
    written when it cannot be resolved here."""
    text = str(spec or "")
    try:
        from .paths import expand_handover_root

        return str(
            expand_handover_root(
                text,
                Path(os.path.expanduser("~")),
                Path(hostcompat.hermes_paths().home),
                hermes_root=hostcompat.hermes_root(),
            )
        )
    except Exception:
        return text


def _not_confirmed(state: _ConfirmState, message: str) -> dict:
    """``--json`` error of a handover that ended at the confirmation (L3-F14): code ``cancelled`` with the reasons
    asked and those ``--yes`` does not confirm (R30, R32)."""
    return {
        "code": "cancelled",
        "message": message,
        "details": {"ended_by": state.answer, "reasons": list(state.reasons), "yes_refused": list(state.yes_refused)},
    }


def _yes_refused_text(summary: Mapping | None, refused: Sequence[str] = ()) -> str:
    """Why ``--yes`` did not go ahead (R30, R32, R36): it does not confirm that the working folder stays here, nor that
    the session is larger than the target model's window, nor a workspace that holds more than the session's folder —
    or another reason the conductor marked ``yes_exempt`` (named by its text). One sentence per kind, in that order."""
    lines: list[str] = []
    if surfaces.CONFIRM_WORKSPACE_EXCLUDED in refused:
        excluded = (summary or {}).get("workspace_excluded")
        what = (
            surfaces.workspace_excluded_text(excluded)
            if isinstance(excluded, Mapping)
            else "the session's project folder stays here"
        )
        lines.append(
            f"--yes does not confirm that {what}. Run the command where Hermes can ask you, and answer the question "
            "there, or add --no-workspace to hand over without it."
        )
    if surfaces.CONFIRM_CONTEXT in refused:
        over = surfaces.context_over_entry((summary or {}).get("context_over"))
        what = surfaces.context_over_text(over) if over else "the session is larger than the model's window there"
        lines.append(
            f"--yes does not confirm that {what}. Run the command where Hermes can ask you, and answer the question "
            "there, or run /compress in the session first."
        )
    if surfaces.CONFIRM_WORKSPACE_DIFFERS in refused:
        ws = surfaces.workspace_entry((summary or {}).get("workspace"))
        what = (
            f"the {surfaces.workspace_text(ws)}" if ws else "a project folder that holds more than the session's folder"
        )
        lines.append(
            f"--yes does not confirm {what}. Run the command where Hermes can ask you, and answer the question there."
        )
    exempt_named = {surfaces.CONFIRM_WORKSPACE_EXCLUDED, surfaces.CONFIRM_CONTEXT, surfaces.CONFIRM_WORKSPACE_DIFFERS}
    others = [r for r in refused if r not in exempt_named]
    if others or not lines:
        why = "; ".join(surfaces.REASON_TEXT.get(r, r) for r in others if r != surfaces.UNNAMED_EXEMPT)
        detail = f" ({why})" if why else ""
        lines.append(
            f"--yes does not confirm this handover{detail}. Run the command where Hermes can ask you, and answer the "
            "question there."
        )
    return "\n".join(lines)


def _set_or_explain(backend: Backend, key: str, value: str) -> str:
    """Write one setting through ``ctx.set_config``; when this host cannot, name the command that does."""
    try:
        backend.set_setting(key, value)
    except CapabilityMissing:
        return f"{key}: not saved from here; run: hermes config set plugins.entries.ctx_handover.settings.{key} {value}"
    return f"{key}: {value} (saved)"


_ELSEWHERE = (
    "an agent start from a separate `hermes serve`/`hermes dashboard`, or from `hermes handover take|import "
    "--continue` in a terminal, sees only a --yolo on the command line of a gateway it can identify, not "
    "HERMES_YOLO_MODE in that gateway's environment"
)


def _continue_check(config: dict) -> tuple[bool | None, str]:
    """The ``doctor`` line for ``allow_remote_continue`` (review H2, R2-M5, R3-H2; R22, R33a): "approvals apply" only
    where this process checked it (``hostcompat.approval_check``); "not checked" with the limit where the gateway that
    runs the turn is another, identified process whose environment is not visible here; "not checked … refused" where
    this process cannot identify that gateway (``hostcompat.UNIDENTIFIED_WHY``: no continuation starts from here).
    ``approvals_off`` is what the spawner decides; it is asked only where the check is definite, so its warning for an
    unchecked start (R3-L4) never comes from ``doctor``."""
    try:
        check = hostcompat.approval_check(config)
    except Exception:
        check = None
    why = getattr(check, "why", "")
    pid = getattr(check, "pid", None)
    gw = (
        f"the gateway of this profile (the Hermes service that runs your chats, pid {pid})"
        if pid
        else "the gateway of this profile (the Hermes service that runs your chats)"
    )
    if why in hostcompat.UNIDENTIFIED_WHY:
        return None, (
            f"on, but not checked whether approvals apply here: {hostcompat.unchecked_text(why)}. So a --continue "
            "from a paired device is refused in this process and the agent does not start by itself; start it by "
            "hand instead (`hermes chat --resume <id>`, or open the session and send a message)"
        )
    if why == "gateway_elsewhere":
        return None, (
            "on, but not checked whether approvals apply when a --continue starts the agent here: "
            f"{gw} is another process, and whether it runs with HERMES_YOLO_MODE is not visible here — {_ELSEWHERE}; "
            "leave allow_remote_continue off on a gateway given HERMES_YOLO_MODE"
        )
    try:
        off = hostcompat.approvals_off(config)
    except ContinueRefused:
        return None, (
            "on, but not checked whether approvals apply here, so a --continue from a paired device is refused in "
            "this process"
        )
    except Exception:
        return None, "on, but not checked whether approvals apply here (the approval setting could not be read)"
    if off is True:
        if why == "config_single_query":
            return None, (
                "on, but approvals.single_query_mode approves every command, so a --continue from a paired device "
                "never starts the agent here"
            )
        if why == "gateway_flag":
            return None, (
                f"on, but {gw} was started with --yolo (approvals off), so a --continue from a paired device does "
                "not start the agent here"
            )
        if why == "process_env":
            return None, (
                "on, but this process runs with HERMES_YOLO_MODE (approvals off), so no --continue starts the agent "
                "from this process"
            )
        if why == "gateway_env":
            if getattr(check, "flag", False):
                return None, (
                    "on, but this gateway runs with --yolo (approvals off), so a --continue from a paired device does "
                    "not start the agent here; other processes of this profile see the flag on its command line and "
                    "refuse too"
                )
            return None, (
                "on, but this gateway runs with HERMES_YOLO_MODE (approvals off): an agent start for a --continue in "
                "this gateway is refused, but one from a separate `hermes serve`/`hermes dashboard` or from "
                "`hermes handover take|import --continue` in a terminal is not (the variable is not visible there) "
                "— turn allow_remote_continue off"
            )
        return None, (
            "on, but approvals are off on this gateway, so a --continue from a paired device never starts the agent "
            "here"
        )
    if off is False and getattr(check, "off", None) is False:
        if why == "no_gateway":
            return True, (
                "on: a paired device that hands over with --continue may start the agent here for one turn (approvals "
                "apply; no gateway of this profile runs now, so the agent starts in a process of its own without "
                "auto-approve variables)"
            )
        return True, (
            "on: a paired device that hands over with --continue may start the agent here for one turn (approvals "
            "apply; checked in this gateway's process)"
        )
    return None, "on, but not checked whether approvals apply when a --continue starts the agent here"


def _includes(options: Options, parsed: surfaces.Parsed) -> tuple[str, ...]:
    """The paths this command named to be included: ``--include`` and ``--include-secret`` (L3-F24)."""
    return (*options.hints.include, *surfaces.include_secret_from(parsed))


def _slots_held_only_by(peer: Peer, dial: list[Peer], own: list[str], store: Any) -> list[str]:
    """The settings form's token/password slots (``surfaces.SECRET_ENVS``) that hold a value copied for ``peer``
    (its ``own`` variables) and that no other dial entry names or holds (review R2-L1)."""
    from . import pairing
    from .crypto import consteq

    mine = [v for env in own if (v := store.read(env))]
    if not mine:
        return []
    others = {env for p in dial if p.peer_id != peer.peer_id for _what, env in pairing.gate_secrets(p.gate)}
    theirs = [v for env in sorted(others) if (v := store.read(env))]
    slots: list[str] = []
    for env in (surfaces.SECRET_ENVS["peer_token"], surfaces.SECRET_ENVS["peer_password"]):
        if env in own or env in others:
            continue
        value = store.read(env)
        if value and any(consteq(value, m) for m in mine) and not any(consteq(value, t) for t in theirs):
            slots.append(env)
    return slots


def _gate_warnings() -> Callable[..., list[str]] | None:
    """Cluster C's ``wire.gate_warnings`` (W066); None when the runtime cannot import ``wire`` (no ``httpx`` — the
    import check of ``doctor`` fails then)."""
    try:
        from .wire import gate_warnings
    except ImportError:
        return None
    return gate_warnings


SKEW_WARN_S = 60
"""Clock difference to a peer above which ``doctor`` warns (signed requests fail beyond 300 s, ``server.SKEW_S``)."""
BODY_LIMIT_KEY = "doctor.body_limit."
"""Ledger ``meta`` key prefix (+ peer id) of the last ``doctor --measure`` result: ``{"bytes", "at"}``."""


def probe_sizes() -> tuple[int, ...]:
    """MiB per test body of ``doctor --measure``: cluster C's constant ``wire.PROBE_SIZES_MIB`` (V27) — F keeps no
    copy. ``wire`` is imported lazily, as everywhere in this module (a runtime without ``httpx`` still loads)."""
    from .wire import PROBE_SIZES_MIB

    return PROBE_SIZES_MIB


def measure_text() -> str:
    """What ``doctor --measure`` uploads to each paired gateway, for the texts that announce it."""
    return f"{sum(probe_sizes())} MiB of test data to each paired machine"


def _is_count(value: object) -> bool:
    return isinstance(value, int) and not isinstance(value, bool) and value >= 0


def peer_check(peer: Peer, probe: Mapping, clock_skew: float | None = None) -> dict:
    """One ``doctor`` line per dialled peer: cluster C's ``WireClient.probe_gate`` summary as it is — ``ok``,
    ``detail`` and ``remedy`` say which layer answered and what the measured body limit is (W121, V27, X24); F does
    not classify the report a second time. F adds only what C cannot know: the clock skew of the signed hello and,
    for a plain ``doctor`` (``body_limit_last`` in ``probe``), the last stored ``doctor --measure`` result with its
    date, or how to measure."""
    name = f"peer {peer.name}"
    if not isinstance(probe.get("detail"), str):  # not a probe_gate summary (W121): nothing to show as its own
        return {
            "name": name,
            "ok": False,
            "detail": f"the check of {peer.name} returned no result",
            "remedy": "run /handover doctor again",
        }
    ok = probe.get("ok", False)
    if not (ok is True or ok is False or ok is None):
        ok = False
    parts = [probe["detail"]]
    remedies = [str(probe["remedy"])] if probe.get("remedy") else []
    limit = probe.get("body_limit")
    if ok is True and _is_count(limit):  # measured now and no proxy limit found: say how much passed
        parts.append(f"request bodies of {surfaces.human_bytes(limit)} pass")
    if ok is not False and "body_limit_last" in probe:
        last = probe.get("body_limit_last")
        if isinstance(last, Mapping) and _is_count(last.get("bytes")):
            stored, largest = int(last["bytes"]), max(probe_sizes()) * surfaces.MiB
            again = f"measured {surfaces.when(last.get('at'))}; doctor --measure measures again"
            if stored >= largest:
                parts.append(f"request bodies of {surfaces.human_bytes(stored)} pass ({again})")
            else:
                ok = None if ok is True else ok
                limited = f"to {surfaces.human_bytes(stored)}" if stored else "below 1 MiB"
                parts.append(f"a proxy limits request bodies {limited} ({again})")
                remedies.append(
                    f"raise the body limit of the proxy in front of it to {max(probe_sizes())} MiB "
                    "(transfers stay smaller)"
                )
        else:
            parts.append(f"request body limit not measured yet (doctor --measure sends up to {measure_text()})")
    try:
        skew = float(clock_skew) if clock_skew is not None else None
    except (TypeError, ValueError):
        skew = None
    if skew is not None and abs(skew) > SKEW_WARN_S:
        ok = None if ok is True else ok
        parts.append(f"clock differs by {skew:+.0f} s (signed requests are refused beyond 300 s)")
        remedies.append("synchronise the clocks of both machines (automatic time, NTP)")
    return {"name": name, "ok": ok, "detail": "; ".join(parts), "remedy": "; ".join(remedies) or None}


def _gate_advice(url: str | None) -> list[str]:
    """What the dialing device must fill in for this gateway's dashboard gate (setup, BX H1)."""
    if not url:
        return [
            "Address: not set yet. Before pairing, fill in 'Address other devices use to reach this gateway' "
            "(listen_url) in Settings → Plugins → ctx_handover: the web address the other machine uses to reach "
            "Hermes on this machine."
        ]
    parsed = urllib.parse.urlparse(url)
    if parsed.scheme not in {"http", "https"} or not parsed.netloc:
        return [f"Address {url!r} is not a web address (http:// or https://); correct listen_url."]
    lines = [f"Address for pairing: {url}"]
    try:
        with urllib.request.urlopen(url + "/api/auth/providers", timeout=5) as resp:  # noqa: S310 - http(s) checked above
            body = json.loads(resp.read(65536).decode("utf-8", "replace"))
        providers = [p for p in body.get("providers") or () if isinstance(p, Mapping)]
    except urllib.error.HTTPError as exc:
        providers = None
        if exc.code == 404:
            lines.append(
                "The address does not look like a Hermes dashboard (no /api/auth/providers). Check listen_url."
            )
    except (OSError, ValueError):
        providers = None
        lines.append("The address did not answer from this machine; check that the other machine can open it.")
    if providers is not None:
        if any(p.get("supports_password") for p in providers):
            lines.append(
                "Its dashboard uses a Basic login: on the other device choose peer_gate basic_login in the "
                "ctx_handover settings and fill in the user name and password of the dashboard on this machine."
            )
        else:
            lines.append(
                "Its dashboard signs in with a fixed token: set HERMES_DASHBOARD_SESSION_TOKEN on this machine, "
                "then restart `hermes serve` and the gateway (the Hermes service that runs your chats), and enter "
                "the same token on the other machine as 'Dashboard token of the other gateway'."
            )
    lines.append(
        "That token or password opens the whole Hermes dashboard on this machine, not only ctx_handover. A reverse "
        "proxy (a web server in front of Hermes) that passes only /api/plugins/ctx_handover/ limits what it opens."
    )
    return lines


def _tty_asker() -> Callable[[str, list], str | None] | None:
    """An ``ask_choice``-like prompt on the terminal; None without a TTY (then nothing interactive happens)."""
    try:
        if not (sys.stdin.isatty() and sys.stdout.isatty()):
            return None
    except (AttributeError, ValueError):
        return None

    def ask(question: str, choices: list) -> str | None:
        values = []
        print(question)
        for i, c in enumerate(choices, 1):
            value = c["value"] if isinstance(c, Mapping) else str(c)
            label = c.get("label", value) if isinstance(c, Mapping) else str(c)
            values.append(value)
            print(f"  {i}) {label}")
        try:
            raw = input("Choice: ").strip()
        except (EOFError, KeyboardInterrupt):
            return None
        if raw.isdigit() and 1 <= int(raw) <= len(values):
            return values[int(raw) - 1]
        return raw if raw in values else None

    return ask


# ---------------------------------------------------------------------------------------------------------
# Entry points named by INTERFACES §4.6
# ---------------------------------------------------------------------------------------------------------

_PLUGINS: weakref.WeakKeyDictionary = weakref.WeakKeyDictionary()
_PLUGINS_LOCK = threading.Lock()


def plugin_for(ctx: Any) -> Plugin:
    """The one ``Plugin`` of this ``ctx`` (no I/O)."""
    with _PLUGINS_LOCK:
        try:
            plugin = _PLUGINS.get(ctx)
        except TypeError:
            return Plugin(ctx)
        if plugin is None:
            plugin = Plugin(ctx)
            try:
                _PLUGINS[ctx] = plugin
            except TypeError:
                pass
        return plugin


def slash_handler(ctx: Any) -> Callable[..., str]:
    """``(raw_args, session_id=None, session_key=None, platform=None, source=None) -> str``."""
    return plugin_for(ctx).slash


def cli_setup(subparser: argparse.ArgumentParser) -> None:
    """``hermes handover <verb> [args …]`` — one grammar with the slash form (``surfaces.parse``)."""
    subparser.description = (
        "Hand over a Hermes session and its project folder to another machine you paired: send it there (to), "
        "take it from there (take), or use a handover file (export, import). Commands: "
        + ", ".join(surfaces.VERBS)
        + ". Add --json for scripts. Exit codes: 0 ok, 1 failed, 2 wrong usage, 3 busy or in conflict, "
        "4 sign-in, key or pairing problem, 5 unclear whether the other machine finished, or paused (suspended)."
    )
    subparser.add_argument("verb", nargs="?", default="help", help="the command: to, take, export, import, status, …")
    subparser.add_argument("rest", nargs=argparse.REMAINDER, help="arguments of the command (see /handover help)")


def cli_handler(ctx: Any) -> Callable[[argparse.Namespace], int]:
    return plugin_for(ctx).cli


# ---------------------------------------------------------------------------------------------------------
# The engine behind the surfaces (written against INTERFACES §4)
# ---------------------------------------------------------------------------------------------------------


_GC_DIRS = ("blocks", "manifests", "staging", "reports", "logs")


def _gc_usage(data: Path) -> int:
    """Bytes of the files under the data-folder parts ``gc`` cleans (no symlink is followed)."""
    total = 0
    stack = [data / name for name in _GC_DIRS]
    while stack:
        try:
            with os.scandir(stack.pop()) as entries:
                for entry in entries:
                    try:
                        if entry.is_dir(follow_symlinks=False):
                            stack.append(Path(entry.path))
                        elif entry.is_file(follow_symlinks=False):
                            total += entry.stat(follow_symlinks=False).st_size
                    except OSError:
                        continue
        except OSError:
            continue
    return total


def _job_known(ledger: Any, data: Path, job_id: str) -> bool:
    """True when this gateway holds anything of ``job_id`` that ``gc --job`` removes: a ledger row in any role, an
    object reference, its staging folder, its report or a continuation file (``continuation.job_files``)."""
    from .continuation import job_files
    from .model import Role

    if any(ledger.job(job_id, role) is not None for role in Role):
        return True
    objects = getattr(ledger, "job_objects", None)
    if callable(objects) and objects(job_id):
        return True
    leftovers = (data / "staging" / job_id, data / "reports" / f"{job_id}.md", *job_files(data / "logs", job_id))
    return any(os.path.lexists(path) for path in leftovers)


def _last_body_limit(ledger: Any, peer: Peer) -> dict | None:
    """``{"bytes", "at"}`` of the last ``doctor --measure`` for this peer, or None."""
    try:
        raw = ledger.meta_get(BODY_LIMIT_KEY + peer.peer_id)
        value = json.loads(raw) if raw else None
    except (HandoverError, ValueError, TypeError):
        return None
    return value if isinstance(value, dict) and _is_count(value.get("bytes")) else None


class _VetoAdapter:
    """``HookRuntime`` over ``lock.VetoIndex`` (in-memory lookups) and the ledger's note calls, which run on one
    lazily started writer thread so ``pre_llm_call`` never waits for SQLite (DESIGN §7.6, §11.4)."""

    def __init__(self, veto: Any, ledger: Any, veto_texts: Callable[[dict], str]) -> None:
        self._veto = veto
        self._ledger = ledger
        self._veto_texts = veto_texts
        self._queue: list[Callable[[], None]] = []
        self._cond = threading.Condition()
        self._thread: threading.Thread | None = None

    def lookup(self, session_id: str, parent_session_id: str | None = None) -> dict | None:
        return self._veto.lookup(session_id, parent_session_id)

    def veto_text(self, entry: dict) -> str:
        return self._veto_texts(entry)

    def arrival(self, session_id: str) -> dict | None:
        return self._veto.arrival(session_id)

    def on_compaction(self, session_id: str, old_session_id: str) -> None:
        self._veto.on_compaction(session_id, old_session_id)

    def _submit(self, fn: Callable[[], None]) -> None:
        with self._cond:
            self._queue.append(fn)
            if self._thread is None:
                self._thread = threading.Thread(target=self._drain, name="ctx_handover-notes", daemon=True)
                self._thread.start()
            self._cond.notify()

    def _drain(self) -> None:
        while True:
            with self._cond:
                while not self._queue:
                    self._cond.wait()
                fn = self._queue.pop(0)
            try:
                fn()
            except Exception:
                logger.debug("ctx_handover: note state write failed", exc_info=True)

    def note_offered(self, session_id: str, turn_id: str) -> None:
        self._submit(lambda: self._ledger.note_offer(session_id, turn_id))

    def note_delivered(self, session_id: str) -> None:
        self._submit(lambda: self._ledger.note_delivered(session_id))


class EngineBackend:
    """``Backend`` over the engine and Hermes. Every engine module is imported lazily inside a method, so
    ``register()`` and the unit tests never load them; ``hostcompat.<fn>`` is reached as a module attribute.

    The profile runtime is cluster A's (X19): ``jobs.ensure_started(ctx)`` returns the one ``Runtime`` of this
    profile and process (``ledger``, ``veto``, ``store``, ``runner``, janitor); the hooks and every verb use only
    that object — this class builds no ``Ledger``, ``VetoIndex``, ``BlockStore`` or ``JobRunner`` of its own.
    ``jobs.runner_for(ctx, reporter_factory)`` only hands the surfaces' reporter factory to that runner. Revoke,
    reclaim and gc go through ``jobs.revoke_peer`` / ``jobs.reclaim`` / ``jobs.gc_job`` (W067, W047, SEC 6.3).
    """

    def __init__(self, ctx: Any, plugin: Plugin) -> None:
        self._ctx = ctx
        self._plugin = plugin
        self._lock = threading.RLock()
        self._parts: dict[str, Any] = {}

    # -- composition -----------------------------------------------------------------------------------
    def _data_dir(self) -> Path:
        return hostcompat.plugin_dir()

    def _part(self, name: str, build: Callable[[], Any]) -> Any:
        with self._lock:
            if name not in self._parts:
                self._parts[name] = build()
            return self._parts[name]

    def _started(self) -> Any:
        """The profile runtime (X19) for the verbs; a process's first use runs the janitor in the caller. The hooks
        take the same runtime without this lock (``hook_runtime``, review R2-H1)."""

        def build() -> Any:
            from . import jobs

            # The factory first: ensure_started's janitor may create the profile's runner, and a runner without
            # the surfaces' reporter factory would send the progress of every later job nowhere.
            jobs.runner_for(self._ctx, self._plugin.broker.factory)
            return jobs.ensure_started(self._ctx)

        return self._part("runtime", build)

    def _ledger(self) -> Any:
        return self._started().ledger

    def _runner(self) -> Any:
        return self._part("runner", lambda: self._started().runner)  # the runtime's one runner (X19)

    def _store(self) -> Any:
        return self._started().store

    def _spawner(self) -> Spawner:
        """A reader of continuation results for ``status`` (any process). It never starts a turn: the one spawner
        that does is the target's, built by ``jobs.make_local_apis`` with ``allow_remote_continue`` (X21)."""

        def build() -> Spawner:
            profile = hostcompat.host_facts().profile
            return Spawner(
                log_dir=self._data_dir() / "logs",
                profile=None if profile == "default" else profile,
                approvals_off=lambda: True,  # read-only: every spawn through this instance is refused
            )

        return self._part("spawner", build)

    def _identity(self, *, create: bool) -> Any:
        from .crypto import Identity

        ident = Identity.load(
            self._ledger(), read_secret=hostcompat.read_secret, read_env_fresh=hostcompat.read_env_fresh
        )
        if ident is None and create:
            ident = Identity.create(
                self._ledger(),
                env_writable=hostcompat.env_writable,
                save_env=hostcompat.save_env,
                read_env_fresh=hostcompat.read_env_fresh,
            )
        return ident

    def _client(self, peer: Peer) -> Any:
        from .wire import WireClient

        ident = self._identity(create=False)
        if ident is None:
            raise BadRequest(
                "This machine has no handover key yet. Pair it with the other machine first (/handover pair)."
            )
        return WireClient(peer, ident, read_secret=hostcompat.read_secret)

    # -- Backend ---------------------------------------------------------------------------------------
    def settings(self) -> dict:
        return surfaces.settings_from_config(hostcompat.load_config())

    def config(self) -> dict:
        return hostcompat.load_config()

    def local_name(self) -> str:
        import socket

        return (socket.gethostname() or "this-gateway").split(".")[0][:64]

    def peers(self, *, include_revoked: bool = False) -> list[Peer]:
        return list(self._ledger().peers(include_revoked=include_revoked))

    def peer(self, name: str) -> Peer | None:
        return self._ledger().peer(name)

    def revoke_peer(self, name: str) -> list[str]:
        from . import jobs

        self._started()
        return list(jobs.revoke_peer(name))  # ledger cascade + abort of the peer's participant jobs (W067)

    def remove_peer(self, name: str) -> bool:
        """Dialer side: drop a dial peer's entry (``Ledger.remove_peer``) after blanking the ``.env`` variables the
        pairing wrote for that peer alone (``pairing.own_secret_names``) through the same path — Hermes'
        writer, then the read-back (R16). A variable not proven blank keeps the entry: ``EnvNotWritable`` names it
        (a secret no entry names would otherwise stay in ``.env`` for good).

        The settings form's token/password slot is blanked first when it still holds the value copied for this peer
        and no other dial entry uses that value (review R2-L1: unbound, it would go out with the next pairing to
        another address). A slot with another value, a slot an entry names itself (paired before per-peer copies) and
        the user's own ``peer_extra_headers`` variables are never touched."""
        from . import pairing

        ledger = self._ledger()
        dial = [p for p in ledger.peers(include_revoked=True) if p.direction == "dial"]
        peer = next((p for p in dial if p.peer_id == name), None) or next((p for p in dial if p.name == name), None)
        if peer is None:
            return False
        store = self._secret_store()
        own = pairing.own_secret_names(peer.gate, peer.peer_id)
        # the slots first: while the peer's own copy still exists, a refused slot write can be retried as it is
        left = pairing.forget_credentials(store, _slots_held_only_by(peer, dial, own, store))
        # a refused slot leaves the peer's own copy untouched (and named): it still holds the credential
        left = left + [env for env in own if store.read(env)] if left else pairing.forget_credentials(store, own)
        if left:
            lines = "those lines" if len(left) > 1 else "that line"
            raise EnvNotWritable(
                f"{peer.name} was not removed: its stored dashboard sign-in in this profile's .env file could not be "
                f"cleared ({', '.join(left)}; the .env is managed or the write was refused). Delete {lines} from the "
                f".env file, then run /handover peers remove {peer.name} again.",
                variable=left[0],
                variables=left,
                peer=peer.name,
            )
        return bool(ledger.remove_peer(peer.peer_id))

    def rename_peer(self, old: str, new: str) -> bool:
        return bool(self._ledger().rename_peer(old, new))

    def create_pair_code(self, *, rights: frozenset[Right], name_hint: str, ttl_s: int, url: str) -> dict:
        from . import pairing

        ident = self._identity(create=True)
        code = pairing.create_code(self._ledger(), rights=rights, name_hint=name_hint, ttl_s=ttl_s)
        profile = hostcompat.host_facts().profile
        text = pairing.pair_string(
            code,
            url=url,
            fingerprint=ident.fingerprint(),
            name=self.local_name(),
            profile=None if profile == "default" else profile,
        )
        return {"pair_string": text, "fingerprint": ident.fingerprint(), "expires_at": code.expires_at, "url": url}

    def redeem_pair(self, pair_string: str, *, name: str | None, gate: GateAuth, allow_insecure: bool) -> Peer:
        from . import pairing
        from .wire import WireClient

        pair = pairing.parse_pair_string(pair_string)
        ident = self._identity(create=True)
        return pairing.redeem_dialer(
            lambda peer: WireClient(peer, ident, read_secret=hostcompat.read_secret),
            ident,
            pair,
            # empty = C picks: the listener's paste-string name or, when taken here, the next free one (V44)
            name=name or "",
            gate=gate,
            allow_insecure=allow_insecure,
            ledger=self._ledger(),
            # H1: the profile .env through Hermes' own readers and writer — the pairing compares credential
            # values with the other peers' and copies the form's credential into this peer's own variables
            secret_store=self._secret_store(),
        )

    @staticmethod
    def _secret_store():
        """The profile ``.env`` as pairing and ``remove_peer`` use it (``pairing.SecretStore``, H1)."""
        from . import pairing

        return pairing.SecretStore(
            read=hostcompat.read_secret,
            save=hostcompat.save_env,
            read_fresh=hostcompat.read_env_fresh,
            writable=hostcompat.env_writable,
        )

    def identity(self, *, create: bool) -> dict | None:
        ident = self._identity(create=create)
        if ident is None:
            return None
        return {"instance_id": ident.instance_id, "fingerprint": ident.fingerprint()}

    def rotate_identity(self) -> dict:
        from .crypto import Identity

        # The new key goes to the profile .env and the ledger, nothing else: the profile runtime drops its cached
        # identity itself when the ledger names another key (``jobs._identity``, any process of the profile).
        ident = Identity.create(
            self._ledger(),
            env_writable=hostcompat.env_writable,
            save_env=hostcompat.save_env,
            read_env_fresh=hostcompat.read_env_fresh,
            rotate=True,
        )
        return {"instance_id": ident.instance_id, "fingerprint": ident.fingerprint()}

    def start_job(
        self,
        mode: Mode,
        peer: Peer | None,
        options: Options,
        *,
        session_ref: SessionRef,
        calling_session: str | None,
        session_key: str | None,
        bundle_path: str | None,
        confirm: Callable[[dict], str] | None,
        side_question: Callable[[str], str | None] | None,
        reporter: Any,
        include_secret: tuple[str, ...] = (),
    ) -> tuple[str, FinalPlan | None]:
        # no ctx flush here (M29): the runner's ``before_job`` starts it in the profile's one ``ctxh-outbox`` thread
        job_id, final = self._runner().plan_sync(
            mode,
            peer,
            options,
            session_ref=session_ref,
            calling_session=calling_session,
            session_key=session_key,
            ctx=self._ctx,
            confirm=confirm,
            bundle_path=Path(bundle_path) if bundle_path is not None else None,
            # only what was typed on this local surface (R24); never read from Options.hints (X07, R18)
            include_secret=tuple(str(p) for p in include_secret),
            side_question=side_question,
        )
        if final is None and options.dry_run:
            final = self._ended_plan(job_id)  # a dry run ends after NEGOTIATED with nothing locked (W113)
        return job_id, final

    def _ended_plan(self, job_id: str) -> FinalPlan | None:
        """The plan a job ended with before anything was locked (``result.plan`` of the conductor row)."""
        from .jsonutil import from_wire
        from .model import Role

        row = self._ledger().job(job_id, Role.CONDUCTOR) or {}
        raw = (row.get("result") or {}).get("plan")
        if not isinstance(raw, Mapping):
            return None
        try:
            return from_wire(FinalPlan, dict(raw))
        except (HandoverError, TypeError, ValueError):
            return None

    def continue_async(self, job_id: str) -> None:
        self._runner().continue_async(job_id)

    def run_foreground(self, job_id: str) -> int:
        return int(self._runner().run_foreground(job_id))

    def cancel(self, job_id: str, *, force: bool = False) -> str:
        """``jobs.JobRunner.cancel_answer``; only a recorded or carried-out cancel is an answer, anything else is a
        refusal (``InvalidState``, exit 3 in the CLI) whose text names the job's state (L3-F22, DESIGN §14.2). With
        ``force`` a job stuck in ABORTING ends here (exit 0, the text names what may remain on the peer); a job past
        its commit point, or one that could not be ended, is a refusal as well."""
        answer = self._runner().cancel_answer(job_id, force=force)
        if answer.requested is not True:
            raise InvalidState(answer.text, reason=answer.reason or "not_cancelled", state=answer.state, job=job_id)
        return str(answer.text)

    def resume(self, job_id: str) -> None:
        self._runner().resume(job_id)

    def job_status(self, job_id: str | None) -> dict:
        status = dict(self._runner().status(job_id) or {})
        if job_id is None and status.get("pull_log"):
            ledger = self._ledger()
            names: dict[str, str] = {}
            for row in status["pull_log"]:
                pid = str(row.get("peer_id") or "")
                if pid and pid not in names:
                    peer = ledger.peer(pid)
                    names[pid] = peer.name if peer is not None else pid
            status["pulled_by"] = [
                {"peer": names.get(str(r.get("peer_id") or ""), "?"), "at": r.get("at"), "items": r.get("items") or []}
                for r in status["pull_log"]
            ]
        if job_id and isinstance(status.get("job"), Mapping):
            cont = self._spawner().result(job_id)
            if cont.get("started"):
                status["job"] = {**status["job"], "continuation": {**(status["job"].get("continuation") or {}), **cont}}
        return status

    def create_offer(
        self,
        peer: Peer,
        session_ref: SessionRef,
        options: Options,
        *,
        side_question: Callable[[str], str | None] | None,
        include_secret: tuple[str, ...] = (),
    ) -> dict:
        return dict(
            self._runner().create_offer(
                peer,
                session_ref,
                ctx=self._ctx,
                options=options,
                side_question=side_question,
                include_secret=tuple(str(p) for p in include_secret),  # X07, as in start_job
            )
        )

    def remote_choices(self, peer: Peer, *, limit: int) -> dict:
        client = self._client(peer)
        sessions = client.call("POST", "sessions/list", {"limit": int(limit)}).get("sessions") or []
        try:
            offers = client.call("POST", "offers/list", {}).get("offers") or []
        except HandoverError:
            offers = []
        return {"sessions": list(sessions), "offers": list(offers)}

    def reclaim(self, session_id: str, *, force: bool) -> dict:
        from . import jobs

        self._started()
        out = dict(jobs.reclaim(session_id, force=force) or {})  # tells the target ``source_reclaimed`` (W047)
        job_id = out.get("job_id")
        if job_id:
            # ``export``: whether the reclaimed handover was an export (its other copy is the bundle) — from this
            # gateway's conductor row; a pull's source has none (review M30)
            with contextlib.suppress(Exception):
                from .model import Role

                row = self._ledger().job(str(job_id), Role.CONDUCTOR)
                out["export"] = isinstance(row, Mapping) and str(row.get("mode")) == str(Mode.EXPORT)
        return out

    def gc(self, *, job_id: str | None, all_jobs: bool, force: bool = False) -> dict:
        """``/handover gc`` (SEC 6.3, BO §6 #21): per job cluster A's one implementation ``jobs.gc_job`` (its blocks
        and manifests through ``BlockStore.release_job``, staging with quarantine, report, continuation log, then
        journal and rows), then one cache pass ``BlockStore.gc`` (``--all``: everything not needed by a live job).
        ``--job`` of an unfinished job raises ``InvalidState``; ``--all`` keeps unfinished jobs (``skipped``). An
        id that is not a ULID never reaches a path. Without ``--job`` the source staging of finished holds goes too
        (``local_source.purge_source_staging``; ``staging`` = jobs cleaned). A job whose staging has the only copy of
        files of this machine stays: ``--job`` raises, ``--all`` lists it in ``only_copy``; ``--job`` with ``force``
        deletes it and names the files in ``deleted``. ``freed_bytes`` = bytes on disk before minus after."""
        from . import jobs
        from .ids import ULID_RE
        from .model import Role

        rt = self._started()
        data = self._data_dir()
        before = _gc_usage(data)
        if job_id:
            if not ULID_RE.match(str(job_id)):
                raise BadRequest(
                    f"{job_id!r} is not a handover id (/handover status lists the handovers).", field="job"
                )
            if not _job_known(rt.ledger, data, str(job_id)):  # "removed" only for a job that left something here
                raise NotFound(
                    f"no such job {surfaces.short_job(job_id)} on this machine: no handover with that id left "
                    "anything here, so nothing was removed (/handover status lists the handovers).",
                    job=str(job_id),
                )
            ids = [str(job_id)]
        elif all_jobs:  # every job; gc_job alone decides what is finished
            seen = {str(j.get("job_id")) for role in Role for j in rt.ledger.jobs(role=role, limit=1_000_000)}
            ids = sorted(j for j in seen if ULID_RE.match(j))
        else:
            ids = []
        done = skipped = 0
        deleted: list[str] = []
        only_copy: list[dict] = []
        for jid in ids:
            try:
                deleted += jobs.gc_job(rt.ledger, jid, data_dir=data, store=rt.store, force=bool(job_id) and force)
            except InvalidState as exc:
                if job_id:
                    raise
                if exc.details.get("reason") == "only_copy":
                    only_copy.append({"job_id": jid, "files": exc.details["files"], "message": exc.message})
                else:
                    skipped += 1
                continue
            done += 1
        staging = 0
        if not job_id:
            # DESIGN §14 "staging GC now" (H4): the source staging every finished hold left behind — the
            # janitor's step, under each job's lock; a hold that is not over keeps its directories
            from .local_source import purge_source_staging

            staging = int(purge_source_staging(rt.ledger, data, lock_dir=data / "locks") or 0)
        s = self.settings()
        rt.store.gc(
            keep_days=0 if all_jobs else int(s["block_cache_days"]),
            max_bytes=0 if all_jobs else int(float(s["block_cache_gb"]) * surfaces.GiB),
        )
        return {
            "freed_bytes": max(0, before - _gc_usage(data)),
            "jobs": done,
            "skipped": skipped,
            "staging": staging,
            "only_copy": only_copy,
            "deleted": deleted,
        }

    def logs(self, job_id: str) -> list[dict]:
        from .model import Role

        ledger = self._ledger()
        events: list[dict] = []
        for role in Role:
            for ev in ledger.events(job_id, role) or ():
                data = ev.get("data")
                text = data if isinstance(data, str) else json.dumps(data or {}, ensure_ascii=False, default=str)
                events.append({**ev, "role": str(role), "data": hostcompat.redact(text)[:2000]})
        return sorted(events, key=lambda e: (e.get("ts") or 0, e.get("seq") or 0))

    def session_state(self, session_id: str) -> dict:
        ledger = self._ledger()
        return {"source": ledger.source_by_session(session_id), "arrival": ledger.arrival_for(session_id)}

    def session_source(self, session_id: str) -> str | None:
        db = hostcompat.session_db()
        try:
            row = db.get_session(session_id)
        finally:
            with contextlib.suppress(Exception):
                db.close()
        return str(row.get("source")) if isinstance(row, Mapping) and row.get("source") else None

    def session_cwd(self, session_id: str) -> str | None:
        db = hostcompat.session_db()
        try:
            row = db.get_session(session_id)
        finally:
            with contextlib.suppress(Exception):
                db.close()
        cwd = row.get("cwd") if isinstance(row, Mapping) else None
        return cwd if isinstance(cwd, str) and cwd else None

    def suggestion_put(self, session_id: str, data: dict) -> None:
        self._ledger().suggestion_put(session_id, data)

    def presend_summary(self, final: FinalPlan, *, job_id: str | None = None) -> dict:
        """Cluster D's summary keyed for rendering (W125): the ``presend`` document the conductor journaled for
        ``job_id`` (computed with both sides' facts, so it knows the target model's window, R32) when there is one,
        else D's ``presend_summary`` of ``final`` alone."""
        return surfaces.plan_summary(final, self._journaled_presend(job_id) if job_id else None)

    def _journaled_presend(self, job_id: str) -> dict | None:
        from .model import Role

        found: dict | None = None
        try:
            for ev in self._ledger().events(job_id, Role.CONDUCTOR) or ():
                data = ev.get("data")
                ctx = data.get("ctx") if isinstance(data, Mapping) else None
                if isinstance(ctx, Mapping) and isinstance(ctx.get("presend"), Mapping):
                    found = dict(ctx["presend"])
        except (HandoverError, TypeError, ValueError):
            return None
        return found

    def job_ids(self) -> list[str]:
        """Every job id this gateway knows, in any role, newest first (for ``surfaces.match_job``, L3-F15)."""
        rows = self._ledger().jobs(role=None, limit=1_000_000)
        return list(dict.fromkeys(str(r.get("job_id")) for r in rows if r.get("job_id")))

    def doctor_checks(self, *, measure: bool = False) -> list[dict]:
        """Engine checks of ``doctor``: git, data folder, identity, inbound, one probe per dialled peer. The proxy
        body limit is measured (test bodies of ``wire.PROBE_SIZES_MIB`` MiB) only with ``measure``; its result is kept
        in the ledger and shown with its date by later runs."""
        checks: list[dict] = []
        try:
            from . import gitops

            ok, warning = gitops.check_version(gitops.Git())
            checks.append(
                {
                    "name": "git",
                    "ok": True if ok and not warning else (None if ok else False),
                    "detail": warning or "version is supported",
                    "remedy": "install git 2.38 or newer (and git-lfs for repositories that keep large files in Git "
                    "LFS)",
                }
            )
        except Exception as exc:
            checks.append(
                {
                    "name": "git",
                    "ok": False,
                    "detail": f"git could not be run ({type(exc).__name__})",
                    "remedy": "install git 2.38 or newer",
                }
            )
        try:
            data = self._data_dir()
            mode = stat.S_IMODE(data.stat().st_mode)
            checks.append(
                {
                    "name": "data folder",
                    "ok": (mode & 0o077) == 0,
                    "detail": f"handover data in {data} (access mode {mode:o})",
                    "remedy": f"chmod 700 {data} (then only your account can open it)",
                }
            )
        except Exception as exc:
            checks.append(
                {
                    "name": "data folder",
                    "ok": False,
                    "detail": f"the handover data folder is not usable ({type(exc).__name__})",
                }
            )
        try:
            ident = self._identity(create=False)
            checks.append(
                {
                    "name": "identity",
                    "ok": True if ident is not None else None,
                    "detail": f"handover key {ident.fingerprint()}"
                    if ident is not None
                    else "no handover key yet (pairing or the first export creates it)",
                }
            )
        except HandoverError as err:
            checks.append({"name": "identity", "ok": False, "detail": surfaces.render_error(err, None)})
        settings = self.settings()
        try:
            ledger = self._ledger()
            inbound = [p for p in ledger.peers() if p.direction == "inbound"]
            pending = bool(ledger.pairing_pending(time.time()))
            mode = settings.get("inbound", "auto")
            answering = mode == "on" or (mode == "auto" and (inbound or pending))
            checks.append(
                {
                    "name": "inbound",
                    "ok": True,
                    "detail": f"{mode}: "
                    + (
                        "accepts handovers from paired devices"
                        if answering
                        else "hidden (other machines see this plugin as not installed)"
                    )
                    + f"; {len(inbound)} paired device(s) may connect to this machine",
                }
            )
            for peer in (p for p in ledger.peers() if p.direction == "dial"):
                try:
                    client = self._client(peer)
                    try:
                        probe = dict(client.probe_gate(measure_limit=measure))
                        skew = getattr(client, "clock_skew", None)
                    finally:
                        with contextlib.suppress(Exception):
                            client.close()
                    if measure and _is_count(probe.get("body_limit")):
                        ledger.meta_set(
                            BODY_LIMIT_KEY + peer.peer_id,
                            json.dumps({"bytes": int(probe["body_limit"]), "at": time.time()}),
                        )
                    elif not measure:
                        probe["body_limit_last"] = _last_body_limit(ledger, peer)
                    checks.append(peer_check(peer, probe, skew))
                except HandoverError as err:
                    checks.append(
                        {"name": f"peer {peer.name}", "ok": False, "detail": surfaces.render_error(err, peer.name)}
                    )
        except HandoverError as err:
            checks.append({"name": "ledger", "ok": False, "detail": surfaces.render_error(err, None)})
        return checks

    def flush_outbox(self, call_mcp: Callable[..., dict] | None, *, wait: bool = True) -> dict:
        settings = self.settings()
        config = self.config()
        server = ctxrecords.server_for(config, settings)
        if server is None:
            return {}
        ledger = self._ledger()
        stored = 0
        result: dict[str, Any] = {"server": server}
        category = str(settings.get("ctx_category") or "handover")
        heads = ctxrecords.head_category(config, hostcompat.state_db_path().parent)
        if not ctxrecords.allowed(config, server):
            result["error"] = (
                f"recording in {server} is not allowed yet; run /handover setup to allow it (or set ctx_persist: off)"
            )
        elif callable(call_mcp) and not wait:
            # the profile's one background flusher (``Runtime.flush_in_background``, thread ``ctxh-outbox``, one at a
            # time, M29); each row is claimed in the ledger before it is sent, so no other flush sends it again
            self._started().flush_in_background(
                lambda led: ctxrecords.flush(led, call_mcp, server, category, time.time(), checkpoint_category=heads)
            )
            result["flushing"] = True
        elif callable(call_mcp):
            stored = ctxrecords.flush(ledger, call_mcp, server, category, time.time(), checkpoint_category=heads)
        return {**result, "stored": stored, "pending": ctxrecords.pending(ledger)}

    def grant_ctx(self, server: str) -> None:
        """The operator's ctx consent as an ``mcp_allowlist`` entry through ``hostcompat.grant_mcp_server`` (W108,
        K-5); ``CapabilityMissing`` with ``details.command`` when this host cannot write it."""
        grant = getattr(hostcompat, "grant_mcp_server", None)
        if not callable(grant):
            raise CapabilityMissing(
                "This Hermes version cannot write the plugin's mcp_allowlist itself.",
                capability="write mcp_allowlist",
                reason="unavailable",
                command=f"hermes config set plugins.entries.ctx_handover.mcp_allowlist '[\"{server}\"]'",
                local=True,
            )
        grant(server)

    def set_setting(self, key: str, value: Any) -> None:
        setter = getattr(self._ctx, "set_config", None)
        if not callable(setter):
            raise CapabilityMissing("Settings cannot be written from here.", capability="set_config", local=True)
        setter(key, value)

    def hook_runtime(self) -> HookRuntime | None:
        from . import jobs, lock

        # the profile's one VetoIndex (started by ensure_started); never a second one. The janitor of a process's
        # first use runs on its own thread, so the hook's build is the ledger and the index only (M6). Not through
        # ``_part`` (review R2-H1): a verb's first use holds that lock through its foreground janitor, and the hook
        # would wait past HOOK_BUILD_WAIT_S and let the turn through. ``ensure_started`` is idempotent and returns
        # the same runtime (X19) once the index has read the ledger. A runtime a verb finished already is read
        # without the lock (one dict read).
        rt = self._parts.get("runtime")
        if rt is None:
            jobs.runner_for(self._ctx, self._plugin.broker.factory)
            rt = jobs.ensure_started(self._ctx, janitor_background=True)
        return _VetoAdapter(rt.veto, rt.ledger, lock.veto_texts)
