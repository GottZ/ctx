"""Request guard of the settings page backend, run before any handler.

1. **Sign-in** is Hermes' own: plugin API routes are mounted behind the dashboard's auth gate (session token
   on a loopback dashboard, the sign-in session behind the gate, a Desktop's native grant), and an
   unauthenticated request gets Hermes' 401 before the plugin's router runs — in-process, in a
   ``plugins.isolation: host`` child (the parent forwards only after the gate) and for a secondary profile
   alike (``website/docs/user-guide/features/extending-the-dashboard.md`` "Backend API routes"). The plugin
   reads no private Hermes state to repeat that decision; the contract suite proves every route answers 401
   without a sign-in through Hermes' real app.
2. **Methods**: reads are GET/HEAD and have no side effects; writes are POST/PUT/PATCH/DELETE and must carry
   ``Content-Type: application/json`` (no HTML form can send that, and a cross-origin page's JSON request needs
   a CORS preflight Hermes grants only to its own origins) and pass :func:`origin_ok` — the rule Hermes applies
   to cookie writes, restated without importing it: no ``Origin`` passes only without Fetch Metadata or with
   ``Sec-Fetch-Site: none`` (native clients); with an ``Origin`` the browser's ``Sec-Fetch-Site`` decides when
   present, else the origin must equal the declared public URL's origin or the request's own.
3. **Size**: bodies are read with a cap (``BODY_LIMIT``, imports ``IMPORT_LIMIT``) by the HTTP layer.
"""

from __future__ import annotations

from typing import Callable, Mapping, Optional
from urllib.parse import urlsplit

from .responses import WebResponse, error

READ_METHODS = frozenset({"GET", "HEAD"})
WRITE_METHODS = frozenset({"POST", "PUT", "PATCH", "DELETE"})
BODY_LIMIT = 256 * 1024
IMPORT_LIMIT = 1024 * 1024


def precheck(method: str, headers: Mapping[str, str], *, origin_ok: Callable[[], Optional[bool]]) -> Optional[WebResponse]:
    """``None`` when the request may reach a handler, else the refusal. ``headers`` keys are lower case."""
    method = method.upper()
    if method in READ_METHODS:
        return None
    if method not in WRITE_METHODS:
        return error(405, "method", f"{method} is not supported here.")
    content_type = str(headers.get("content-type", "")).split(";", 1)[0].strip().lower()
    if content_type != "application/json":
        return error(415, "json_only", "Changes must be sent as JSON.")
    try:
        allowed = origin_ok()
    except Exception:
        allowed = False
    if allowed is not True:
        return error(403, "origin", "This change did not come from the Hermes app itself and was refused.")
    return None


def _origin(value: str) -> Optional[tuple]:
    try:
        parts = urlsplit(value.strip())
    except ValueError:
        return None
    if parts.scheme not in ("http", "https") or not parts.hostname or parts.username is not None \
            or parts.password is not None or parts.path not in ("", "/") or parts.query or parts.fragment:
        return None
    try:
        port = parts.port or (443 if parts.scheme == "https" else 80)
    except ValueError:
        return None
    return parts.scheme, parts.hostname.lower(), port


def _site_of(public_url: str) -> Optional[tuple]:
    """The origin of a public URL; like Hermes' own check, only scheme and host count, not its path."""
    try:
        parts = urlsplit(public_url.strip())
    except ValueError:
        return None
    return _origin(f"{parts.scheme}://{parts.netloc}") if parts.scheme and parts.netloc else None


def origin_ok(headers: Mapping[str, str], *, host: str, scheme: str, public_url: str = "") -> bool:
    """Whether a write comes from the Hermes app itself (``headers`` keys lower case; repeated headers as one
    comma-joined value, as Starlette's mapping gives them: two origins never pass)."""
    origin = str(headers.get("origin", "")).strip()
    fetch_site = str(headers.get("sec-fetch-site", "")).strip().lower()
    if not origin:
        return fetch_site in ("", "none")
    parsed = _origin(origin)
    if parsed is None:
        return False
    if fetch_site:
        return fetch_site == "same-origin"
    target = _site_of(public_url) if public_url else _origin(f"{scheme}://{host}")
    return target is not None and parsed == target
