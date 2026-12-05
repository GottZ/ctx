"""Base blocks: ctx blocks whose content joins an access group's prompt (contract, S1).

The core fires the hook ``access_group_fields`` before a governed server's turn, in the serving
profile (its secrets are readable), once per session, group and digest of the group's fields and
prompt; it keeps answers (``None`` too) and asks again after a callback that raised or timed out.
The callback is an ``async def`` (the core awaits it on the gateway loop under
``plugins.hook_callback_timeout``); the blocking work runs on this module's own thread pool, so a
slow ctx server holds neither the loop nor its default executor. Only whole answers: a transient
failure or the end of ``base_timeout_s`` raises ``BaseBlocksUnavailable``, never a partial text.
The callback takes every value from its arguments or ``current_access()``, never from a provider
instance (the active provider's hooks hang on an instance that is never initialized).

S1 state: the forms are final, the functions are inert stubs, and nothing registers the hook yet.
The base-block cluster (P-D) fills them in.
"""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from typing import Any

# The heading the rendered text starts with (part of the deterministic form).
HEADING = "## Knowledge for this conversation (ctx)"
TRUNCATED_MARK = "…[truncated]"


class BaseBlocksUnavailable(Exception):
    """A base block could not be fetched now (network, time, 429) or the budget ran out: the hook
    gives no partial text, the core keeps the group's prompt and asks again on a later turn."""


@dataclass(frozen=True)
class BaseBlock:
    """One fetched base block: its id, title, content and the ctx scope it lives in."""

    id: str
    title: str
    content: str
    scope: str


async def on_access_group_fields(
    *,
    platform: str,
    scope_id: str,
    group: str,
    restricted: bool | None = None,
    profile: str,
    fields: Mapping[str, Mapping[str, Any]],
    session_key: str,
    user_id: str,
    **kwargs: Any,
) -> dict | None:
    """The hook callback: ``{"prompt": text}`` from the group's base blocks, or ``None``.
    ``restricted``: the group's (``None`` = unknown = restricted); ``fields``: every valid namespace
    of the group (this plugin reads ``fields["ctx_checkpoint"]``). S1 stub: ``None``."""
    return None


def render(blocks: Sequence[BaseBlock], max_chars: int, *, redact: Sequence[str] = ()) -> str:
    """The deterministic text of *blocks* (heading, then ``### <title>`` and content per block, in
    list order), every value of *redact* removed, filled up to *max_chars*: the block that overflows
    is cut with ``…[truncated]``, the rest dropped. S1 stub: ``""``."""
    return ""


def reset_state() -> None:
    """Drop the render cache, the joined in-flight fetches and the thread pool (tests). S1 stub:
    no-op."""
    return None


__all__ = [
    "HEADING",
    "TRUNCATED_MARK",
    "BaseBlock",
    "BaseBlocksUnavailable",
    "on_access_group_fields",
    "render",
    "reset_state",
]
