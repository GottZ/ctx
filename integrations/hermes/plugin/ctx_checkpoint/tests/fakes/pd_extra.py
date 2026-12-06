"""Additive fault switches of the base-block cluster (P-D) over the S1 fake ctx server, without
changing ``ctx_server.py``: they wrap one server object's answer function.

- ``throttle_single_gets``: the next *n* single-id ``get`` calls (the per-id fallback against ctx
  without the multi-id get) answer 429, while the multi-id ``get`` is left alone, so a transient
  failure reaches the fallback (the S1 switch ``throttle`` counts every ``get`` and is used up by the
  multi-id call first).
- ``entry_code``: the multi-id ``get`` answers the entry of *block_id* with an error entry carrying
  *code* (a transient or unknown per-entry failure of C-4).
"""

from __future__ import annotations

from typing import Any


def _wrap(fake: Any, wrapper: Any) -> None:
    inner = fake._answer

    def answer(method, path, action, body, secret, read_values, write_values):
        return wrapper(inner, method, path, action, body, secret, read_values, write_values)

    fake._answer = answer


def throttle_single_gets(fake: Any, n: int) -> None:
    left = {"n": int(n)}

    def wrapper(inner, method, path, action, body, secret, read_values, write_values):
        if path == "/api/manage" and action == "get" and "ids" not in body and left["n"] > 0:
            with fake.lock:
                left["n"] -= 1
            return 429, {"success": False, "error": "rate limited", "code": "rate_limit"}, None
        return inner(method, path, action, body, secret, read_values, write_values)

    _wrap(fake, wrapper)


def entry_code(fake: Any, block_id: str, code: str) -> None:
    def wrapper(inner, method, path, action, body, secret, read_values, write_values):
        status, payload, echo = inner(method, path, action, body, secret, read_values, write_values)
        if path == "/api/manage" and action == "get" and isinstance(payload.get("blocks"), list):
            payload = dict(payload)
            payload["blocks"] = [
                {"id": block_id, "error": "try later", "code": code}
                if isinstance(entry, dict) and entry.get("id") == block_id
                else entry
                for entry in payload["blocks"]
            ]
        return status, payload, echo

    _wrap(fake, wrapper)


__all__ = ["entry_code", "throttle_single_gets"]
