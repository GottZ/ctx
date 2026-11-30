"""Per-message facts: what the bot's listener learned about one Discord message, for the turn that answers it.

Hermes runs a member's turn in another profile than the bot's: that profile imports its own copy of this
plugin, and nothing is shared in memory. The listener of the default profile (``dsp.discord_side.listener``)
therefore writes one small JSON file per message under the default home,
``plugin-data/ctx_discord_policy/facts/<message id>.json`` (0600, directory 0700, written atomically), and the hooks
and the history tool of every profile read it by the turn's ``HERMES_SESSION_MESSAGE_ID``. A file counts for
:data:`TTL_SECONDS` after it was written; writes remove expired files (at most once per
:data:`PRUNE_SECONDS` per process).

Keys (``version`` 1):

* ``message_id``, ``guild_id``; ``channel_id``: the channel the message was posted in (inside a thread the
  thread's id, which is Hermes' chat id there; when Hermes opens a thread for the message, that new thread is
  the chat and ``channel_id`` is its parent); ``parent_channel_id``: a thread's parent channel, else None;
* ``author_id``, ``author_is_operator`` (the operator list of the default profile's configuration);
* ``addressed``: the bot is mentioned or the message replies to the bot; ``ambient``: the channel (or the
  thread's parent) is one of the server's conversation channels and the message is not addressed;
* ``written_at`` (wall clock, seconds);
* ``quotes_member``: the hydration for a member's turn (only what the author and everyone who sees the answer
  may read; ``""`` when switched off or nothing resolved); ``quotes_operator``: the hydration with the
  author's own rights, only for an operator's message in a server that opted in (else ``""``);
* ``history``: ``{"available", "denied", "reason", "max_limit", "messages"}`` — the channel's newest messages
  before this one (at most ``max_limit``, newest first, each ``{"id", "author", "at", "text",
  "attachments"}``), only for a non-operator's message in a server whose members' history lane is on and
  only when the author and everyone who sees the answer may read the channel's history. ``denied`` tells a
  policy decision (switched off, not readable, an operator's message) from a missing snapshot.

The files hold server content: they never leave the default home, and nothing but this module reads them.
"""

from __future__ import annotations

import contextlib
import json
import logging
import os
import time
from pathlib import Path
from typing import Any, Optional

from .. import hermes_api
from ..store.file import _write_atomic
from ..store.schema import snowflake

logger = logging.getLogger("ctx_discord_policy")

FACTS_DIR = "facts"
TTL_SECONDS = 900
VERSION = 1
PRUNE_SECONDS = 60.0             # a write removes expired files at most this often (per process)
POLL_SECONDS = 0.05              # read(wait=…) looks for the file this often
CLOCK_SKEW_SECONDS = 60.0        # a file "written" further in the future than this is not trusted

_last_prune = 0.0


def directory(root: Path) -> Path:
    return hermes_api.plugin_data_dir(root) / FACTS_DIR


def path_for(root: Path, message_id: Any) -> Optional[Path]:
    """The facts file of ``message_id``; None unless it is a Discord id (nothing else names a file)."""
    mid = snowflake(message_id) if isinstance(message_id, (str, int)) and not isinstance(message_id, bool) else None
    return directory(root) / f"{mid}.json" if mid else None


def write(root: Path, message_id: str, facts: dict) -> None:
    """Write ``facts`` of ``message_id`` atomically (0600) and remove expired files. Raises ``ValueError`` for
    anything that is not a Discord message id or not a mapping."""
    path = path_for(root, message_id)
    if path is None:
        raise ValueError(f"not a Discord message id: {message_id!r}")
    if not isinstance(facts, dict):
        raise ValueError("facts must be a mapping")
    payload = dict(facts)
    payload["version"] = VERSION
    payload["message_id"] = path.stem
    if not isinstance(payload.get("written_at"), (int, float)) or isinstance(payload.get("written_at"), bool):
        payload["written_at"] = time.time()
    _write_atomic(path, payload)
    with contextlib.suppress(OSError):
        os.chmod(path, 0o600)
    _maybe_prune(root)


def _maybe_prune(root: Path) -> None:
    global _last_prune
    now = time.monotonic()
    if _last_prune and now - _last_prune < PRUNE_SECONDS:
        return
    _last_prune = now
    try:
        prune(root)
    except Exception:
        logger.warning("ctx_discord_policy: removing expired message facts failed", exc_info=True)


def prune(root: Path, *, now: Optional[float] = None) -> int:
    """Remove facts files (and stray temporary files) last written more than :data:`TTL_SECONDS` ago."""
    now = time.time() if now is None else now
    removed = 0
    folder = directory(root)
    with os.scandir(folder) as entries:
        for entry in entries:
            name = entry.name
            if not (name.endswith(".json") or (name.startswith(".") and name.endswith(".tmp"))):
                continue
            try:
                if not entry.is_file(follow_symlinks=False):
                    continue
                if now - entry.stat(follow_symlinks=False).st_mtime > TTL_SECONDS:
                    os.unlink(entry.path)
                    removed += 1
            except OSError:
                continue
    return removed


def _load(path: Path, message_id: str, now: float) -> tuple[str, Optional[dict]]:
    """``("missing", None)``, ``("bad", None)`` or ``("ok", facts)``."""
    try:
        raw = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        return "missing", None
    except OSError:
        return "bad", None
    try:
        data = json.loads(raw)
    except ValueError:
        return "bad", None
    if not isinstance(data, dict) or data.get("version") != VERSION or data.get("message_id") != message_id:
        return "bad", None
    written = data.get("written_at")
    if isinstance(written, bool) or not isinstance(written, (int, float)):
        return "bad", None
    if now - written > TTL_SECONDS or written - now > CLOCK_SKEW_SECONDS:
        return "bad", None
    return "ok", data


def read(root: Path, message_id: str, *, wait: float = 0.0) -> Optional[dict]:
    """The facts of ``message_id``; waits up to ``wait`` seconds for the file to appear. None when it is not
    there (in time), expired, unreadable, of another version or another message, or the id is no Discord id."""
    path = path_for(root, message_id)
    if path is None:
        return None
    deadline = time.monotonic() + max(0.0, float(wait or 0.0))
    while True:
        state, data = _load(path, path.stem, time.time())
        if state == "ok":
            return data
        if state == "bad":
            return None
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            return None
        time.sleep(min(POLL_SECONDS, remaining))


__all__ = ["FACTS_DIR", "TTL_SECONDS", "VERSION", "directory", "path_for", "prune", "read", "write"]
