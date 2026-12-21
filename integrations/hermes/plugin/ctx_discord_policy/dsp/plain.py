"""The keys of a plain copy of a YAML document (``hermes_api.to_plain``): text, and a mark for a key that is no text in
the document. Pure; no IO, no Hermes import."""

from __future__ import annotations

from typing import Any


class NotText(str):
    """A key of a plain copy that is no text in the document (``true``, ``1``, ``null``, a date): its text, marked.
    Hermes keeps such a key as the value it is, and a reader may refuse it where it wants text (a tool rule of
    ``approvals.tools``, ``approval/tool_policy.py:_parse_rule``); the member-profile check asks with
    ``isinstance(key, NotText)``. Equal to its text everywhere else."""
    __slots__ = ()


def plain_key(key: Any) -> str:
    """``key`` as a key of a plain copy: text as it is, anything else as its text marked :class:`NotText`."""
    if isinstance(key, NotText):
        return key
    return str(key) if isinstance(key, str) else NotText(str(key))
