"""HTTP backend of the plugin's settings page (Hermes Desktop: Settings → Plugins → ctx_discord_policy).

Hermes imports this file as a module of its own in every process that mounts plugin APIs (the gateway's
listener, ``hermes dashboard``, ``hermes serve``, a plugin-host child) — only while the plugin is in
``plugins.enabled`` — and mounts ``router`` under ``/api/plugins/ctx_discord_policy/`` behind its dashboard
sign-in and profile scope (``web.guard``: the sign-in is Hermes' own).

This file stays thin. It loads the plugin's package ``dsp/`` from this directory as a package of its own
(a private module name derived from this directory, so its relative imports resolve; Python needs the package
in ``sys.modules`` for that, as Hermes' own loader does for this file). That copy shares no state with the
copies Hermes loaded for the profiles: everything it reads and writes is a file under the default profile's
home. Each request then goes through the guard (JSON-only writes, origin, body size) and the framework-free
routes (``dsp.web.routes``), off the event loop. Nothing worth protecting lives in this directory: Hermes
serves its static files without sign-in.
"""

import contextvars
import hashlib
import importlib
import importlib.util
import json
import sys
import threading
from pathlib import Path

from fastapi import APIRouter, Request
from fastapi.responses import JSONResponse, Response
from starlette.concurrency import run_in_threadpool

PLUGIN_DIR = Path(__file__).resolve().parent.parent
PACKAGE = "ctx_discord_policy_dashboard_" + hashlib.sha256(str(PLUGIN_DIR).encode("utf-8")).hexdigest()[:12]
HEADERS = {"Cache-Control": "no-store"}
_LOAD_LOCK = threading.Lock()

router = APIRouter()


def _package():
    """The plugin's ``dsp`` package as loaded for this backend (once per process)."""
    with _LOAD_LOCK:
        module = sys.modules.get(PACKAGE)
        if module is not None:
            return module
        init = PLUGIN_DIR / "dsp" / "__init__.py"
        spec = importlib.util.spec_from_file_location(PACKAGE, init, submodule_search_locations=[str(init.parent)])
        module = importlib.util.module_from_spec(spec)
        sys.modules[PACKAGE] = module
        try:
            spec.loader.exec_module(module)
        except BaseException:
            sys.modules.pop(PACKAGE, None)
            raise
        return module


def _modules():
    _package()
    return (importlib.import_module(PACKAGE + ".hermes_api"), importlib.import_module(PACKAGE + ".web.guard"),
            importlib.import_module(PACKAGE + ".web.routes"))


def _error(status, code, message):
    return JSONResponse({"error": {"code": code, "message": message}}, status_code=status, headers=HEADERS)


async def _read_body(request, limit):
    """The request body, or None when it exceeds ``limit`` bytes (read in chunks, never all at once)."""
    chunks, size = [], 0
    async for chunk in request.stream():
        size += len(chunk)
        if size > limit:
            return None
        chunks.append(chunk)
    return b"".join(chunks)


def _headers(request):
    """Lower-case header names; a repeated header as one comma-joined value (two origins never pass)."""
    return {key: ", ".join(request.headers.getlist(key)) for key in {k.lower() for k in request.headers.keys()}}


@router.api_route("/v1/{path:path}", methods=["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"])
async def settings_api(request: Request, path: str):
    try:
        hermes_api, guard, routes = _modules()
        root = hermes_api.default_root()
    except Exception:
        return _error(503, "unavailable", "The plugin's settings page could not be loaded in this Hermes process. "
                                          "Details are in the Hermes log.")
    method = request.method.upper()
    headers = _headers(request)
    refused = guard.precheck(method, headers, origin_ok=lambda: guard.origin_ok(
        headers, host=headers.get("host", ""), scheme=request.url.scheme, public_url=hermes_api.dashboard_public_url()))
    if refused is not None:
        return JSONResponse(refused.body, status_code=refused.status, headers=HEADERS)

    body = None
    if method in guard.WRITE_METHODS:
        limit = guard.IMPORT_LIMIT if path.rstrip("/").endswith("/import") else guard.BODY_LIMIT
        raw = await _read_body(request, limit)
        if raw is None:
            return _error(413, "too_large", f"The request is larger than {limit // 1024} KB.")
        if raw.strip():
            try:
                body = json.loads(raw.decode("utf-8"))
            except (UnicodeDecodeError, ValueError, RecursionError):
                return _error(400, "bad_request", "The request body is not valid JSON.")

    req = routes.WebRequest(method=method, path=path, query=dict(request.query_params), body=body, root=root)
    # The handler may wait on the store's file lock: run it off the event loop, in this request's context
    # (profile scope and secret scope travel with it).
    context = contextvars.copy_context()
    result = await run_in_threadpool(context.run, routes.handle, req)
    if method == "HEAD":
        return Response(status_code=result.status, headers=HEADERS)
    return JSONResponse(result.body, status_code=result.status, headers={**HEADERS, **result.headers})
