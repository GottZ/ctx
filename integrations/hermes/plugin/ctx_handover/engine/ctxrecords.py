"""Optional ctx records of every handover side through the ledger outbox (layer L3, stdlib only; DESIGN §13,
BRIEF D12, BX M1).

ctx is never in the critical path. A process that finishes a job side (source retire, target commit — also
``hermes serve`` and an offline laptop) calls ``enqueue``: the redacted record goes into the ledger table
``ctx_outbox``. A process that holds a plugin ``ctx`` (gateway, CLI) calls ``flush`` on first use, before each
job and on ``/handover status`` — on a thread of its own, never in the caller's way — and keeps to a total budget
(``FLUSH_BUDGET_S``) wherever it runs; rows that fail stay in the outbox with the ledger's backoff, rows the budget
did not reach stay due. Each row is claimed in the ledger before its first MCP call (``ledger.outbox_claim``), so
flushes running at once — the janitor's and ``ctxh-outbox``, or two processes of the profile — never send one row
twice. Neither function raises: a failure is logged (once per row at warning level) and shown by
``/handover status``.

ctx is reached only through Hermes' MCP dispatch (``ctx.call_mcp``), which needs the operator's
``plugins.entries.ctx_handover.mcp_allowlist`` entry; ``/handover setup`` asks for it.
"""

from __future__ import annotations

import hashlib
import json
import logging
import re
import threading
import time
from collections.abc import Callable, Mapping
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from . import hostcompat
from . import settings as settings_rules

logger = logging.getLogger(__name__)

PROVIDER = "ctx_checkpoint"
DEFAULT_SERVER = "ctx"
KINDS = {"departure": "out", "arrival": "in"}
RECORD_MAX_BYTES = 8 * 1024
CALL_TIMEOUT_S = 10.0
SEARCH_TIMEOUT_S = 10.0
FLUSH_BUDGET_S = 2.0
"""Total time one ``flush`` may spend on MCP calls (M29; DESIGN §13 "ctx is never in the critical path"): no call
starts once less than ``MIN_CALL_S`` is left, and each call's timeout is what is left of the budget. The janitor's
flush before each job keeps to it too."""
MIN_CALL_S = 1.0
"""Hermes clamps an MCP timeout to at least one second (``PluginContext.call_mcp``)."""
CLAIM_S = 120.0
"""How long a flush holds a row it is sending (``ledger.outbox_claim``; far beyond one row's calls, which the budget
bounds): no other flusher sends it meanwhile. The claimer ends the claim itself (delivered, backed off, or handed
back untried); one that dies leaves the row due again after this."""
HEAD_TITLE = "Compaction checkpoint head {root}"
"""ctx_checkpoint's stable head title per root session (its README "Recall of a checkpoint"); ``{root}`` is the
root's title token (``head_token``)."""
ROOT_TOKEN_MAX = 48
CHECKPOINT_TYPE = "checkpoint"
"""The type ctx_checkpoint stores its heads under. The head search names it (GottZ/ctx#342): ctx may leave types that
retrieval never ranks out of a search that names no type."""
HEAD_TAG = "checkpoint-head"
"""The tag every ctx_checkpoint head carries (its ``HEAD_TAGS``); the head search names it (GottZ/ctx#342)."""
HEAD_CATEGORY = "compaction-checkpoints"
"""ctx_checkpoint's default category (its ``DEFAULT_CHECKPOINT_CATEGORY``), see :func:`head_category`."""
_TYPE_NOT_VISIBLE_RE = re.compile(r"\bblock type\W+([A-Za-z0-9_.:-]+)\W+is not retrieval-visible\b")
# How an argument the search tool does not declare is refused: by ctx's go-sdk (``… unexpected additional properties
# ["title" "types"]``) or by Hermes' own argument check (since v0.23.2: ``title: not a parameter of mcp__ctx__search.
# The tool was NOT invoked. Valid parameters: …, types``), which lists the declared names behind the refused ones.
_UNDECLARED_BY_CTX_RE = re.compile(r"unexpected additional properties([^\]]*)", re.IGNORECASE)
_UNDECLARED_BY_HERMES, _NOT_INVOKED = ": not a parameter of ", " The tool was NOT invoked"
_ARG_NAME_RE = re.compile(r"[A-Za-z0-9_]+")
_BY_TITLE, _BY_TEXT, _BY_TEXT_UNTYPED = 0, 1, 2
"""The forms of the head search, for ctx from v5.103.85 on (its field ``title``, GottZ/ctx#343), from v5.53.0 on
(the title as text) and before (without ``types``, GottZ/ctx#342)."""
_older_servers: dict[str, int] = {}
"""MCP servers (by ``mcp_servers`` name) that refused a form of the head search in this process, with the first form
after it. They are searched in that form until such a search finds no head (see :func:`_checkpoint_head`)."""
_older_servers_lock = threading.Lock()


def head_token(root: str) -> str:
    """The token ctx_checkpoint (0.6.1 and later, ``checkpoint._short_root``) puts into a root's head title: the id
    itself when it is made of ``[A-Za-z0-9_.-]`` and at most 48 characters long, else the sanitized id cut to fit and
    ``-`` plus the first 8 hex digits of the full id's SHA-256 — Hermes' 70-character ``local-<sha256>`` ids too
    (review R6-B: the raw id found no head for those)."""
    safe = re.sub(r"[^A-Za-z0-9_.-]", "_", root)
    if safe == root and len(safe) <= ROOT_TOKEN_MAX:
        return safe
    suffix = hashlib.sha256(root.encode("utf-8", "surrogatepass")).hexdigest()[:8]
    return f"{safe[: ROOT_TOKEN_MAX - len(suffix) - 1]}-{suffix}"


_SERVER_RE = re.compile(r"^[A-Za-z0-9_-]{1,64}$")
_TAG_RE = re.compile(r"[^A-Za-z0-9_.@:-]")
_PATH_LINES = 20


def detect(config: dict) -> str | None:
    """The MCP server name of ctx when ``memory.provider`` is ``ctx_checkpoint`` (``memory.ctx_checkpoint
    .mcp_server``, default ``ctx``), else None. ``ctx.has_plugin`` is no signal: it is False for exclusive memory
    providers (``hermes_cli/plugins.py:545-563``)."""
    if not isinstance(config, Mapping):
        return None
    memory = config.get("memory")
    if not isinstance(memory, Mapping) or memory.get("provider") != PROVIDER:
        return None
    section = memory.get(PROVIDER)
    server = section.get("mcp_server") if isinstance(section, Mapping) else None
    server = DEFAULT_SERVER if server in (None, "") else server
    return server if isinstance(server, str) and _SERVER_RE.fullmatch(server) else None


def head_category(config: dict, home: str | Path) -> str:
    """The category ctx_checkpoint files its heads in, read the way it reads it: ``memory.ctx_checkpoint`` of
    ``config`` (its engine name ``checkpoint_category`` before ``category``), else ``checkpoint_category`` of
    ``ctx.json`` in the Hermes home, else :data:`HEAD_CATEGORY`. A ``ctx.json`` that is no JSON object counts as none,
    as it does there."""
    memory = config.get("memory") if isinstance(config, Mapping) else None
    section = memory.get(PROVIDER) if isinstance(memory, Mapping) else None
    section = section if isinstance(section, Mapping) else {}
    value = next((section[key] for key in ("checkpoint_category", "category") if section.get(key) is not None), None)
    if value is None:
        try:
            stored = json.loads((Path(home) / "ctx.json").read_text(encoding="utf-8"))
        except (OSError, ValueError, RecursionError):
            stored = None
        value = stored.get("checkpoint_category") if isinstance(stored, Mapping) else None
    return str(value or "").strip() or HEAD_CATEGORY


def allowed(config: dict, server: str) -> bool:
    """True when the operator granted this plugin the MCP server (``plugins.entries.ctx_handover.mcp_allowlist``,
    written by ``/handover setup``). Without it ``ctx.call_mcp`` raises ``PermissionError``, so nothing is sent."""
    plugins = config.get("plugins") if isinstance(config, Mapping) else None
    entries = plugins.get("entries") if isinstance(plugins, Mapping) else None
    entry = entries.get("ctx_handover") if isinstance(entries, Mapping) else None
    allow = entry.get("mcp_allowlist") if isinstance(entry, Mapping) else None
    return isinstance(allow, list) and server in allow


def persist_off(settings: Mapping[str, Any] | None) -> bool:
    """``ctx_persist`` says off, read by K0's one rule (``settings.coerce``, V22) — also as the raw YAML value: an
    unquoted ``off`` in ``config.yaml`` arrives as ``False`` (YAML 1.1) and means off; ``None`` or an unknown word is
    the default ``auto``."""
    value = settings.get("ctx_persist") if isinstance(settings, Mapping) else None
    return settings_rules.coerce("ctx_persist", value) == "off"


def server_for(config: dict, settings: Mapping[str, Any]) -> str | None:
    """The ctx server records go to, or None: ctx_checkpoint detected and ``ctx_persist`` not off (``persist_off``;
    callers may pass the raw settings mapping). Callers that finish a job side enqueue only when this is not None
    (the outbox then waits for consent and connectivity)."""
    if persist_off(settings):
        return None
    return detect(config)


def _get(obj: Any, key: str, default: Any = None) -> Any:
    if isinstance(obj, Mapping):
        return obj.get(key, default)
    return getattr(obj, key, default)


def _tag_value(value: object) -> str:
    return _TAG_RE.sub("-", str(value or "unknown"))[:64] or "unknown"


def _iso(ts: object) -> str:
    try:
        return datetime.fromtimestamp(float(ts), tz=timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")  # type: ignore[arg-type]
    except (TypeError, ValueError, OverflowError, OSError):
        return ""


def _model_end(end: object) -> str:
    """``model (provider)`` of one side of a contract-form ``model_change`` (X04); anything else is unknown."""
    if not isinstance(end, Mapping):
        return "unknown"
    name, provider = end.get("model"), end.get("provider")
    if name and provider:
        return f"{name} ({provider})"
    return str(name or provider or "unknown")


def _cap_utf8(text: str, limit: int) -> str:
    raw = text.encode("utf-8")
    if len(raw) <= limit:
        return text
    marker = "\n… (truncated)"
    return raw[: limit - len(marker.encode("utf-8"))].decode("utf-8", "ignore") + marker


def build_record(kind: str, data: Mapping[str, Any], *, redact: Callable[[str], str]) -> dict:
    """The ctx block for one handover side (DESIGN §13), redacted and capped at ``RECORD_MAX_BYTES``.

    ``data`` keys (dict or attributes): ``job_id``, ``source_root``, ``target_root``, ``source_session``,
    ``target_session``, ``peer`` (the other side's name), ``local_name`` (this side's name), ``title``, ``at``
    (epoch seconds), ``path_map`` (``PathMapEntry`` or dicts), ``model_change`` (``None`` or contract X04's
    ``{"from": {"model", "provider"}, "to": {"model", "provider", "context_length"}, "reason",
    "offline_capable"}``), ``plugin_version``.
    Raises ``ValueError`` for an unknown kind; the redactor's exceptions propagate (``enqueue`` drops the record).
    """
    direction = KINDS.get(kind)
    if direction is None:
        raise ValueError(f"unknown record kind {kind!r}")
    job_id = str(_get(data, "job_id", "") or "")
    source_root = str(_get(data, "source_root", "") or "")
    target_root = str(_get(data, "target_root", "") or "")
    peer = str(_get(data, "peer", "") or "unknown")
    local = str(_get(data, "local_name", "") or "this gateway")
    short = job_id[-6:]
    at = _iso(_get(data, "at"))
    if direction == "out":
        title = f"Handover {source_root} → {peer} {short}"
        peers = {"from": local, "to": peer}
    else:
        title = f"Handover arrival {target_root} ← {peer} {short}"
        peers = {"from": peer, "to": local}
    lines = [
        f"# {title}",
        "",
        f"- Direction: {'departure' if direction == 'out' else 'arrival'} ({peers['from']} → {peers['to']})",
        f"- Job: {job_id}",
        f"- At: {at}",
        f"- Session title: {_get(data, 'title', '') or '(untitled)'}",
        f"- Source session: {_get(data, 'source_session', '') or source_root} (root {source_root})",
        f"- Target session: {_get(data, 'target_session', '') or target_root} (root {target_root})",
    ]
    path_map = list(_get(data, "path_map", ()) or ())
    if path_map:
        lines.append("- Paths:")
        for entry in path_map[:_PATH_LINES]:
            lines.append(f"  - {_get(entry, 'source', '')} → {_get(entry, 'target', '')} ({_get(entry, 'kind', '')})")
        if len(path_map) > _PATH_LINES:
            lines.append(f"  - … {len(path_map) - _PATH_LINES} more")
    change = _get(data, "model_change")
    if isinstance(change, Mapping) and change:
        line = f"- Model: {_model_end(change.get('from'))} → {_model_end(change.get('to'))}"
        if change.get("reason"):
            line += f" ({change['reason']})"
        if isinstance(change.get("offline_capable"), bool):
            line += f"; works offline: {'yes' if change['offline_capable'] else 'no'}"
        lines.append(line)
    content = _cap_utf8(redact("\n".join(lines)), RECORD_MAX_BYTES - 256)
    metadata = {
        "job_id": job_id,
        "source_root": source_root,
        "target_root": target_root,
        "peers": peers,
        "at": at,
        "plugin_version": str(_get(data, "plugin_version", "") or ""),
        "source": "ctx_handover",
    }
    return {
        "title": redact(title)[:300],
        "content": content,
        "tags": ["handover", "hermes", f"peer:{_tag_value(peer)}", f"direction:{direction}"],
        "metadata": metadata,
        "source_root": source_root,
    }


def enqueue(ledger, kind: str, data: dict, *, redact: Callable[[str], str]) -> None:
    """Put the redacted record of one finished side into the outbox. Never raises (DESIGN §13)."""
    try:
        record = build_record(kind, data, redact=redact)
    except Exception:
        logger.warning("ctx_handover: ctx record for job %s not built (dropped)", _get(data, "job_id", "?"))
        return
    try:
        ledger.outbox_put(kind, record)
    except Exception:
        logger.warning("ctx_handover: ctx record for job %s not queued", _get(data, "job_id", "?"), exc_info=True)


def _rows_of(result: Any) -> list[dict]:
    if isinstance(result, str):
        try:
            result = json.loads(result)
        except ValueError:
            return []
    if isinstance(result, Mapping):
        result = result.get("results")
    return [r for r in result if isinstance(r, Mapping)] if isinstance(result, list) else []


def _undeclared(text: str) -> set[str]:
    """The arguments a tool error refuses because the search tool does not declare them; empty for any other error.
    Only the refused names count: Hermes' text names the declared ones as well."""
    match = _UNDECLARED_BY_CTX_RE.search(text)
    if match is not None:
        return set(_ARG_NAME_RE.findall(match.group(1)))
    before, _marker, after = text.partition(_UNDECLARED_BY_HERMES)
    return set(_ARG_NAME_RE.findall(before.rsplit(":", 1)[-1])) if _NOT_INVOKED in after else set()


def _next_form(form: int, envelope: Any, title: str) -> int | None:
    """The form of the head search this server takes instead of ``form``, when ``envelope`` says that it does not take
    that one; None for every other answer.

    A server without ``title`` refuses the argument, and one that dropped it on the way answers rows of other titles:
    that none of them is the head does not say that there is none. ``types=["checkpoint"]`` is refused because the type
    is not retrieval-visible (v5.8.0 to v5.52.x) or because the server does not know the argument (before v5.8.0)."""
    if not isinstance(envelope, Mapping):
        return None
    if envelope.get("ok") is True:
        others = form == _BY_TITLE and any(row.get("title") != title for row in _rows_of(envelope.get("result")))
        return _BY_TEXT if others else None
    text = str(envelope.get("error") or "")
    match = _TYPE_NOT_VISIBLE_RE.search(text)
    if match is not None:
        return _BY_TEXT_UNTYPED if form < _BY_TEXT_UNTYPED and match.group(1) == CHECKPOINT_TYPE else None
    refused = _undeclared(text)
    if form < _BY_TEXT_UNTYPED and "types" in refused:
        return _BY_TEXT_UNTYPED
    return _BY_TEXT if form == _BY_TITLE and "title" in refused else None


def _head_search(call_mcp: Callable[..., dict], server: str, args: dict, timeout: float) -> Any:
    try:
        return call_mcp(server, "search", args, timeout)
    except Exception:
        return None


def _head_in(envelope: Any, title: str) -> str | None:
    """The id of the row titled ``title`` (of type checkpoint, when the row names its type) in a search envelope."""
    if not isinstance(envelope, Mapping) or envelope.get("ok") is not True:
        return None
    for row in _rows_of(envelope.get("result")):
        if row.get("title") == title and isinstance(row.get("id"), str) and row.get("type") in (None, CHECKPOINT_TYPE):
            return row["id"]
    return None


def _checkpoint_head(
    call_mcp: Callable[..., dict], server: str, root: str, timeout: float, category: str = HEAD_CATEGORY
) -> str | None:
    """The checkpoint head of ``root``: the block of type checkpoint in ``category`` (:func:`head_category`) with the
    head tag and exactly the head's title, searched by ctx's field ``title`` (GottZ/ctx#343).

    An older server does not declare that field (``hostcompat.mcp_tool_arguments``) or refuses it, and is searched by
    the title as text, and one before GottZ/ctx#342 refuses the type and is searched without it, all within the same
    ``timeout``; the form it takes after a refusal is remembered for that MCP server name in this process. A later
    search in a remembered form that finds no head drops the memory, so the next record's search starts with ``title``
    again: a server updated meanwhile finds a head by its title for sure, and may leave checkpoints out of a search
    that names no type. A lookup keeps a memory it has just set, so on an older server records without a head in a row
    cost the refused calls every other time, not each time. After an update to a server that leaves checkpoints out,
    every record whose search still ran without the type goes without the link: the first one; one more per flush that
    ran such a search at the same time (the memory is read under the lock and the search runs outside it, so no flush
    waits for another's network call); and the next one as well when the update fell between a lookup's refused search
    and its last one. An answered search is not repeated within the same record: the time belongs to the store."""
    if not root:
        return None
    title = HEAD_TITLE.format(root=head_token(root))
    deadline = time.monotonic() + timeout
    with _older_servers_lock:
        form = _older_servers.get(server, _BY_TITLE)
    remembered, remaining = form != _BY_TITLE, timeout
    declared = hostcompat.mcp_tool_arguments(server, "search")
    if declared is not None and "title" not in declared:
        # Not so for ``types``: Hermes can hold the schema of a server that was updated since, and one that takes the
        # type may leave checkpoints out of a search that names none.
        form = max(form, _BY_TEXT)
    while True:
        # Every head carries the tag (ctx_checkpoint HEAD_TAGS): in a search as text the tag index finds the heads,
        # where the title words alone read the text vectors of every checkpoint part.
        args: dict[str, Any] = {"title" if form == _BY_TITLE else "query": title, "category": category}
        args.update({"tags": [HEAD_TAG], "limit": 5})
        if form != _BY_TEXT_UNTYPED:
            args["types"] = [CHECKPOINT_TYPE]
        envelope = _head_search(call_mcp, server, args, remaining)
        older = _next_form(form, envelope, title)
        if older is None:
            break
        form, remembered = older, False
        with _older_servers_lock:
            _older_servers[server] = form
        logger.info(
            "ctx_handover: ctx server %s is older than this search for a checkpoint head; searching by text %s",
            server,
            "with the checkpoint type" if form == _BY_TEXT else "without a type",
        )
        remaining = deadline - time.monotonic()
        if remaining < MIN_CALL_S:
            return None
    head = _head_in(envelope, title)
    answered = isinstance(envelope, Mapping) and envelope.get("ok") is True
    if head is None and remembered and answered:
        with _older_servers_lock:
            _older_servers.pop(server, None)
    return head


def flush(
    ledger,
    call_mcp: Callable[[str, str, dict, float], dict],
    server: str,
    category: str,
    now: float,
    *,
    checkpoint_category: str = HEAD_CATEGORY,
    budget_s: float = FLUSH_BUDGET_S,
    clock: Callable[[], float] = time.monotonic,
) -> int:
    """Store due outbox rows in ctx within ``budget_s`` seconds; returns how many were stored. Never raises.
    ``category`` is the records' own, ``checkpoint_category`` the one ctx_checkpoint files its heads in
    (:func:`head_category`).

    A failed row is reported back with ``ok=False`` (the ledger backs it off); the first failure of a row is
    logged at warning level, repeats at debug level. A row the budget does not reach (or whose ``store`` it does not
    reach) stays due without a backoff (M29). Each row is claimed before its first call (``ledger.outbox_claim``);
    a row another flusher holds, or one without an id, is not sent.
    """
    deadline = clock() + max(0.0, float(budget_s))
    until = float(now) + CLAIM_S

    def left(cap: float) -> float | None:
        remaining = deadline - clock()
        return min(cap, remaining) if remaining >= MIN_CALL_S else None

    try:
        rows = ledger.outbox_due(now, 20)
    except Exception:
        logger.debug("ctx_handover: outbox not readable", exc_info=True)
        return 0
    stored = 0
    for row in rows:
        row_id = row.get("id") if isinstance(row, Mapping) else None
        if left(SEARCH_TIMEOUT_S) is None:
            break  # the budget is spent: this row and the rest stay due, untried
        if row_id is None or not _claim(ledger, row_id, now, until):
            continue  # another flusher (thread or process) sends it, or it could never be marked done
        try:
            payload = dict(row["payload"])
            metadata = dict(payload.get("metadata") or {})
            content = str(payload.get("content") or "")
            root = str(payload.get("source_root") or "")
            head = None
            if root:
                search_s = left(SEARCH_TIMEOUT_S) or MIN_CALL_S
                head = _checkpoint_head(call_mcp, server, root, search_s, checkpoint_category)
            store_timeout = left(CALL_TIMEOUT_S)
            if store_timeout is None:
                _release(ledger, row_id, until, row.get("next_try_at", now))
                break  # no time left for the store: the row is handed back due, untried
            if head:
                metadata["checkpoint_head"] = head
                content = _cap_utf8(content + f"\n- Checkpoint head: {head}", RECORD_MAX_BYTES)
            envelope = call_mcp(
                server,
                "store",
                {
                    "category": category,
                    "title": str(payload.get("title") or ""),
                    "content": content,
                    "tags": list(payload.get("tags") or []),
                    "metadata": metadata,
                    "sensitivity": "internal",
                },
                store_timeout,
            )
            ok = isinstance(envelope, Mapping) and envelope.get("ok") is True and not envelope.get("error")
            if not ok:
                raise RuntimeError(str(envelope.get("error") if isinstance(envelope, Mapping) else envelope)[:200])
        except Exception as exc:
            attempts = row.get("attempts", 0) if isinstance(row, Mapping) else 0
            log = logger.warning if not attempts else logger.debug
            log("ctx_handover: ctx record %s not stored (%s); it stays queued", row_id, type(exc).__name__)
            ok = False
        try:
            ledger.outbox_done(row_id, ok, now)
        except Exception:
            logger.debug("ctx_handover: outbox row %s not updated", row_id, exc_info=True)
            continue
        stored += 1 if ok else 0
    return stored


def _claim(ledger, row_id, now: float, until: float) -> bool:
    """``ledger.outbox_claim`` — True only when this flush holds the row now; any failure is no claim."""
    try:
        return ledger.outbox_claim(row_id, now, until) is True
    except Exception:
        logger.debug("ctx_handover: outbox row %s not claimed", row_id, exc_info=True)
        return False


def _release(ledger, row_id, until: float, due_at) -> None:
    """Hand an untried claimed row back (``ledger.outbox_release``); if that fails the claim lapses at ``until``."""
    try:
        ledger.outbox_release(row_id, until, float(due_at))
    except Exception:
        logger.debug("ctx_handover: outbox row %s not handed back", row_id, exc_info=True)


def pending(ledger) -> int:
    """Rows still waiting for ctx (for ``/handover status``); 0 when the outbox is unreadable."""
    try:
        return len(ledger.outbox_due(float("inf"), 1000))
    except Exception:
        return 0
