"""Continuation on the target: one detached ``hermes chat --resume <id> --query=<prompt>`` (layer L3, stdlib only;
DESIGN §11.5, R10, R22, SEC 4.4).

The continuation is a single-query turn, so Hermes applies ``approvals.single_query_mode`` (default ``deny``: a
command that needs approval is refused instantly). This module never weakens that:

* the child environment drops every auto-approve and safety-bypass variable (``SCRUBBED_ENV``), the plugin-host
  marker and the parent's bound session variables; ``--yolo``/``--accept-hooks`` are never passed;
* nothing starts when this gateway runs with approvals switched off (``approvals_off()``) — there is no override —
  nor when the process cannot identify the gateway that runs the turn (``approvals_off()`` raises ``ContinueRefused``
  with reason ``approvals_unchecked``; the refusal carries the session id and profile, from which the final message
  builds the command to run there by hand);
* nothing starts for an unverified origin (unsigned bundle, unknown peer), and a request from a paired device only
  with this gateway's ``allow_remote_continue`` (default off; the ``allow_remote`` callable);
* a peer's prompt is capped at ``PROMPT_MAX`` characters and prefixed with ``[continuation requested by <peer>]``.

The prompt travels as ``--query=<prompt>`` (one argv element), so a prompt such as ``-p x`` can never be read as
an option by Hermes' pre-argparse scanners. The child is detached (``start_new_session`` on POSIX,
``DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP`` on Windows), reads nothing (stdin = ``/dev/null``) and writes to
``<log_dir>/continue-<job>.log`` (0600, directory 0700). A waiter thread in the spawning process reaps the child
and appends the exit code as a trailer line; ``result()`` reads it back from any process.
"""

from __future__ import annotations

import json
import logging
import math
import os
import re
import shutil
import subprocess
import sys
import threading
import time
from collections.abc import Callable, Mapping
from pathlib import Path
from typing import Any

from .errors import CapabilityMissing, ContinueRefused, HandoverError
from .ids import is_ulid
from .model import ContinueResult

logger = logging.getLogger(__name__)

SCRUBBED_ENV: tuple[str, ...] = (
    "HERMES_YOLO_MODE",
    "HERMES_ACCEPT_HOOKS",
    "HERMES_IGNORE_RULES",
    "HERMES_IGNORE_USER_CONFIG",
    "HERMES_SAFE_MODE",
)
"""Auto-approve and safety-bypass variables never inherited by the child (``hermes_cli/gateway_chat.py:41-43``)."""

ALSO_DROPPED: tuple[str, ...] = ("HERMES_PLUGIN_HOST_PROCESS",)
"""Process-role markers of the spawning process (plugin host) that must not describe the child."""

DROPPED_PREFIXES: tuple[str, ...] = ("HERMES_SESSION_",)
"""Session bindings of the spawning handler (``HERMES_SESSION_ID``/``_KEY``/``_PLATFORM`` …); the child binds
its own."""

PROMPT_MAX = 2000
DEFAULT_PROMPT = "Continue where we left off."
PEER_NAME_MAX = 64

_SESSION_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$")
_CONTROL_RE = re.compile(r"[\x00-\x08\x0b-\x1f\x7f]")
_PEER_RE = re.compile(r"[^A-Za-z0-9_.@ -]")
_TRAILER_RE = re.compile(r"\[ctx_handover\] continuation exited with code (-?\d+)")
_HERMES_NAMES = frozenset({"hermes", "hermes.exe"})

_DETACHED_PROCESS = 0x00000008
_NOFOLLOW = getattr(os, "O_NOFOLLOW", 0)
_CREATE_NEW_PROCESS_GROUP = 0x00000200


def _number(value: object, *kinds: type) -> int | float | None:
    """None for what the sidecar never has: somebody has changed it."""
    return value if type(value) in kinds and (type(value) is int or math.isfinite(value)) else None


def job_files(log_dir: Path, job_id: str) -> tuple[Path, Path]:
    """The two files a job's continuation leaves in ``log_dir``: the child's log and the sidecar with pid, start
    and exit code (``continue-<job>.log``, ``continue-<job>.json``). The one place that names them — ``gc`` removes
    exactly these (SEC 6.3)."""
    return Path(log_dir) / f"continue-{job_id}.log", Path(log_dir) / f"continue-{job_id}.json"


def _clean_prompt(prompt: str | None) -> str:
    text = DEFAULT_PROMPT if prompt is None or not str(prompt).strip() else str(prompt)
    text = _CONTROL_RE.sub("", text.replace("\r\n", "\n"))
    return text[:PROMPT_MAX]


def _clean_peer(name: str) -> str:
    cleaned = _PEER_RE.sub("", _CONTROL_RE.sub("", str(name))).strip()
    return (cleaned or "a paired device")[:PEER_NAME_MAX]


class Spawner:
    """Starts and reports the detached continuation child of one job (see module docstring).

    ``approvals_off`` is evaluated at spawn time (the gateway's live configuration); it returns True to refuse
    or raises ``ContinueRefused`` itself (``hostcompat.approvals_off``: a gateway this process cannot identify, review
    R3-H2). The keyword-only parameters after it exist for tests and platform shims; production callers pass the
    first three.
    """

    def __init__(
        self,
        *,
        log_dir: Path,
        profile: str | None,
        approvals_off: Callable[[], bool],
        allow_remote: Callable[[], bool] = lambda: False,
        which: Callable[[str], str | None] = shutil.which,
        argv0: str | None = None,
        popen: Callable[..., Any] = subprocess.Popen,
        environ: Mapping[str, str] | None = None,
        windows: bool | None = None,
        clock: Callable[[], float] = time.time,
    ) -> None:
        self._log_dir = Path(log_dir)
        self._profile = profile
        self._approvals_off = approvals_off
        self._allow_remote = allow_remote
        self._which = which
        self._argv0 = argv0
        self._popen = popen
        self._environ = environ
        self._windows = (os.name == "nt") if windows is None else bool(windows)
        self._clock = clock
        self._lock = threading.Lock()

    # -- argv and environment -------------------------------------------------------------------------
    def hermes_argv(self) -> list[str]:
        """``[hermes, "-p", profile]`` for every named profile, ``default`` included (DESIGN §11.5, §15.4; review M28:
        without ``-p`` Hermes follows the sticky ``active_profile`` of its root, which may name another profile than
        the one whose approval check passed); ``[hermes]`` only when the profile is unknown (``None``)."""
        exe = self._which("hermes")
        if not exe:
            argv0 = self._argv0 if self._argv0 is not None else (sys.argv[0] if sys.argv else "")
            if argv0 and Path(argv0.replace("\\", "/")).name.lower() in _HERMES_NAMES:
                exe = os.path.abspath(argv0) if not self._windows else argv0
        if not exe:
            raise CapabilityMissing(
                "The hermes command was not found on PATH, so the agent cannot carry on here by itself (--continue).",
                capability="hermes_cli",
            )
        argv = [str(exe)]
        if self._profile:
            argv += ["-p", str(self._profile)]
        return argv

    def child_env(self) -> dict[str, str]:
        """The parent's environment without auto-approve, plugin-host and session-binding variables."""
        source = os.environ if self._environ is None else self._environ
        return {
            key: value
            for key, value in source.items()
            if key not in SCRUBBED_ENV and key not in ALSO_DROPPED and not key.startswith(DROPPED_PREFIXES)
        }

    # -- paths ----------------------------------------------------------------------------------------
    def _paths(self, job_id: str) -> tuple[Path, Path]:
        return job_files(self._log_dir, job_id)

    def _ensure_log_dir(self) -> None:
        self._log_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
        try:
            os.chmod(self._log_dir, 0o700)
        except OSError:
            pass

    @staticmethod
    def _write_json(path: Path, data: dict) -> None:
        tmp = path.with_name(path.name + ".tmp")
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | _NOFOLLOW, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(data, fh, sort_keys=True)
        os.replace(tmp, path)

    @staticmethod
    def _read_json(path: Path) -> dict | None:
        """None: there is no sidecar. Empty: there is one, and nobody can read it."""
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
        except FileNotFoundError:
            return None
        except (OSError, ValueError, RecursionError):
            return {}
        return data if isinstance(data, dict) else {}

    @staticmethod
    def _pid(meta: dict) -> int | None:
        """None: the sidecar is damaged. There was a child all the same."""
        return _number(meta["pid"], int)

    # -- spawn ----------------------------------------------------------------------------------------
    def spawn(
        self,
        session_id: str,
        prompt: str | None,
        job_id: str,
        *,
        requested_by: str | None,
        verified: bool = True,
        cwd: str | None = None,
    ) -> ContinueResult:
        """Start the detached continuation child once per job (a repeat returns the recorded child). The sidecar is
        written when a child was started. So one that is there and does not name its child keeps a second one from
        starting (``ContinueRefused``, reason ``maybe_started``).

        ``requested_by`` names the paired device that asked (push ``--continue``); such a request runs only when
        this gateway's ``allow_remote_continue`` (the ``allow_remote`` callable) is on. Raises ``ContinueRefused``
        (``details.reason`` = ``unverified`` | ``not_allowed`` | ``approvals_off`` | ``approvals_unchecked`` |
        ``maybe_started``; the last three carry ``session_id`` and ``profile`` — what a person needs to start the turn
        by hand, ``surfaces`` builds the command from them) when the turn must not run unattended here,
        ``CapabilityMissing`` without a ``hermes`` executable, ``HandoverError`` for invalid ids or a failed start.
        """
        if not isinstance(session_id, str) or not _SESSION_ID_RE.fullmatch(session_id):
            raise HandoverError("invalid session id for the continuation", field="session_id")
        if not is_ulid(job_id):  # job ids are ULIDs everywhere (contract K-2, ``ids.ULID_RE``)
            raise HandoverError("invalid job id for the continuation", field="job_id")
        if not verified:
            raise ContinueRefused(
                "The handover came from a source this machine cannot verify, so the agent does not start by itself "
                "here.",
                reason="unverified",
            )
        if requested_by and self._allow_remote() is not True:  # only a real boolean True opens it (no "false" text)
            raise ContinueRefused(
                "This machine does not let a paired device start the agent here (allow_remote_continue is off).",
                reason="not_allowed",
            )
        way_out = {"session_id": session_id, "profile": self._profile or None}
        try:
            off = self._approvals_off()
        except ContinueRefused as exc:  # not checkable from here (review R3-H2): refused, with the way out
            raise ContinueRefused(exc.message, details={**exc.details, **way_out}) from None
        if off:
            raise ContinueRefused(
                "Approvals are switched off on this machine, so the agent does not start here without a person "
                "present.",
                reason="approvals_off",
                **way_out,
            )
        text = _clean_prompt(prompt)
        if requested_by:
            text = f"[continuation requested by {_clean_peer(requested_by)}] {text}"
        log_path, meta_path = self._paths(job_id)
        with self._lock:
            self._ensure_log_dir()  # first: in a folder that is shut every sidecar looks like one nobody can read
            recorded = self._read_json(meta_path)
            if recorded and recorded.get("pid"):
                return ContinueResult(started=True, pid=self._pid(recorded), log=str(log_path), via="subprocess")
            if recorded is not None:
                raise ContinueRefused(
                    f"The agent has been started here before, or may have been: {meta_path} cannot be read or does "
                    "not say so. It is not started a second time. Open the session and look whether it went on; if it "
                    "did not, send a message.",
                    reason="maybe_started",
                    path=str(meta_path),
                    **way_out,
                )
            argv = [*self.hermes_argv(), "chat", "--resume", session_id, "--query=" + text]
            kwargs: dict[str, Any] = {
                "stdin": subprocess.DEVNULL,
                "stderr": subprocess.STDOUT,
                "env": self.child_env(),
                "close_fds": True,
            }
            if cwd and os.path.isdir(cwd):
                kwargs["cwd"] = cwd
            if self._windows:
                flags = getattr(subprocess, "DETACHED_PROCESS", _DETACHED_PROCESS)
                flags |= getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", _CREATE_NEW_PROCESS_GROUP)
                kwargs["creationflags"] = flags
            else:
                kwargs["start_new_session"] = True
            fd = os.open(log_path, os.O_WRONLY | os.O_CREAT | os.O_APPEND | _NOFOLLOW, 0o600)
            try:
                os.write(fd, f"[ctx_handover] continuation of job {job_id} (session {session_id})\n".encode())
                kwargs["stdout"] = fd
                try:
                    proc = self._popen(argv, **kwargs)
                except OSError as exc:
                    raise HandoverError(f"could not start the agent for --continue: {type(exc).__name__}") from exc
            finally:
                os.close(fd)
            pid = int(getattr(proc, "pid", 0) or 0)
            self._write_json(
                meta_path,
                {
                    "job_id": job_id,
                    "session_id": session_id,
                    "pid": pid,
                    "started_at": self._clock(),
                    "log": str(log_path),
                    "prompt_chars": len(text),
                    "requested_by": _clean_peer(requested_by) if requested_by else None,
                },
            )
        self._start_waiter(proc, job_id)
        return ContinueResult(started=True, pid=pid, log=str(log_path), via="subprocess")

    def _start_waiter(self, proc: Any, job_id: str) -> None:
        wait = getattr(proc, "wait", None)
        if not callable(wait):
            return

        def reap() -> None:
            try:
                code = int(wait())
            except Exception:  # the child is gone or not ours to wait for
                return
            log_path, meta_path = self._paths(job_id)
            try:
                fd = os.open(log_path, os.O_WRONLY | os.O_CREAT | os.O_APPEND | _NOFOLLOW, 0o600)
                try:
                    os.write(fd, f"\n[ctx_handover] continuation exited with code {code}\n".encode())
                finally:
                    os.close(fd)
                with self._lock:
                    meta = self._read_json(meta_path) or {}
                    meta["exit_code"] = code
                    meta["ended_at"] = self._clock()
                    self._write_json(meta_path, meta)
            except OSError:
                logger.debug("continuation trailer for %s not written", job_id, exc_info=True)

        threading.Thread(target=reap, name=f"ctx_handover-continue-{job_id[-6:]}", daemon=True).start()

    # -- status ---------------------------------------------------------------------------------------
    def result(self, job_id: str) -> dict:
        """``{started, pid, log, running, exit_code, started_at}`` of the job's child, readable from any process.

        ``running`` is None when it cannot be told (Windows, or a pid this process may not signal). ``exit_code`` is
        the reaper's sidecar value; the trailer line in the log — which the child could print itself — counts only for
        a child that is gone (review L20).
        """
        if not is_ulid(job_id):
            return {"started": False}
        log_path, meta_path = self._paths(job_id)
        meta = self._read_json(meta_path)
        if not meta or not meta.get("pid"):
            return {"started": False}
        exit_code = meta.get("exit_code")
        pid = self._pid(meta)
        running: bool | None
        if exit_code is not None:
            running = False
        elif self._windows or pid is None:
            running = None
        else:
            try:
                os.kill(pid, 0)
                running = True
            except ProcessLookupError:
                running = False
            except (PermissionError, OverflowError):
                running = None
        if exit_code is None and running is False:
            exit_code = self._trailer_code(log_path)  # the reaping process ended before it recorded the code
        return {
            "started": True,
            "pid": pid,
            "log": str(log_path),
            "running": running,
            "exit_code": _number(exit_code, int),
            "started_at": _number(meta.get("started_at"), int, float),
        }

    @staticmethod
    def _trailer_code(log_path: Path) -> int | None:
        try:
            with open(log_path, "rb") as fh:
                fh.seek(0, os.SEEK_END)
                size = fh.tell()
                fh.seek(max(0, size - 4096))
                tail = fh.read().decode("utf-8", "replace")
        except OSError:
            return None
        found = _TRAILER_RE.findall(tail)
        return int(found[-1]) if found else None


def inject_after_adoption(ctx, session_key: str, prompt: str) -> bool:
    """Optimisation in the gateway process for a session that was already opened (adopted): queue the prompt with
    ``ctx.inject_message``. False whenever that is not possible (fresh import: "not routed", serve: no gateway,
    operator gate closed) — the caller then uses the subprocess (DESIGN §11.5, LAB L5). Never raises."""
    inject = getattr(ctx, "inject_message", None)
    if not callable(inject):
        return False
    try:
        return inject(prompt, "user", session_key=session_key) is True  # only the declared True counts
    except Exception:
        logger.debug("inject_message for %s failed", session_key, exc_info=True)
        return False
