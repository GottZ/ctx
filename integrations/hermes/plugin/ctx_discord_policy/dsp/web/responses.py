"""Response shape of the settings page backend: JSON bodies, one error form (SETTINGS-PAGE §3.4)."""

from __future__ import annotations

import re
from dataclasses import dataclass, field
from typing import Any, Optional


@dataclass
class WebResponse:
    status: int
    body: Any
    headers: dict = field(default_factory=dict)


def ok(body: Any, status: int = 200) -> WebResponse:
    return WebResponse(status, body)


def error(status: int, code: str, message: str, *, field_name: Optional[str] = None, **extra: Any) -> WebResponse:
    """``{"error": {"code", "message", "field"?, ...}}``; ``message`` is English text for the page."""
    detail: dict[str, Any] = {"code": code, "message": message}
    if field_name:
        detail["field"] = field_name
    findings = extra.pop("findings", None)
    if findings is not None:
        detail["findings"] = findings
    return WebResponse(status, {"error": detail, **extra})


_PATH_KEYS = frozenset({"owner_home", "store", "plugin_dir", "home", "path"})
_ABS_PATH = re.compile(r"(?:[A-Za-z]:)?(?:[\\/][^\s\\/:'\"]+){2,}")


def redact_paths(value: Any) -> Any:
    """Host paths left out of texts the host produced (errors, check results): the page needs none. Known path
    keys and absolute paths in text. Never applied to settings people wrote (a guidance may contain slashes)."""
    if isinstance(value, dict):
        return {k: ("(host path)" if k in _PATH_KEYS and isinstance(v, str) else redact_paths(v))
                for k, v in value.items()}
    if isinstance(value, list):
        return [redact_paths(v) for v in value]
    if isinstance(value, str):
        return _ABS_PATH.sub(lambda m: "…/" + re.split(r"[\\/]", m.group(0))[-1], value)
    return value
