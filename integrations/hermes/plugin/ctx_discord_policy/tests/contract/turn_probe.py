"""What a fresh Hermes process looks at in a member profile's home while it prepares a routed Discord turn and runs it
against a local stand-in for the model (one plain answer), as ``gateway/session_execution.py:_build_fresh_agent``
builds the turn's agent in the profile's runtime scope: its configuration (the first load initializes the home), the
turn's status phrases, the agent with the member profile's toolsets and its system prompt (context files and the
identity file on), the model call, and the skin of a tool's progress line. Run by
``tests/contract/test_turn_reads.py`` in a process of its own; not a test itself.

argv: <member home> <out json>. ``HERMES_HOME`` names the root. Recorded under the member home: every file opened
for reading (an audit hook: ``open``, ``os.open``), every file opened for writing by its name (not exclusively, as a new
temporary file is: a FIFO there holds the writer as one holds a reader), every path asked about with ``os.stat``, ``os.lstat`` or
``os.access`` (``Path.exists``, ``is_file`` and ``os.path.exists`` go through ``os.stat``: a read behind such a
question shows without the file), every folder listed (``os.listdir``, ``os.scandir``) and every SQLite database
opened. Writes ``{"opened": [...], "written": [...], "asked": [...], "listed": [...], "sqlite": [...], "answer": ...,
"error": ...}``,
paths relative to the member home.
"""

import json
import os
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

member = Path(sys.argv[1]).resolve()
out_path = Path(sys.argv[2])
prefix = str(member) + os.sep
seen = {"opened": set(), "written": set(), "asked": set(), "listed": set(), "sqlite": set()}


def _under(path) -> "str | None":
    try:
        text = os.path.abspath(os.fsdecode(path))
    except Exception:  # noqa: BLE001 -- a descriptor or an odd value: not a path of the home
        return None
    return text[len(prefix):] if text.startswith(prefix) else None


def _hook(event, args):
    try:
        if event == "open" and args and isinstance(args[0], (str, bytes, os.PathLike)):
            mode = args[1] if len(args) > 1 else None
            flags = args[2] if len(args) > 2 and isinstance(args[2], int) else 0
            reading = ("r" in mode and not any(c in mode for c in "wax+")) if isinstance(mode, str) \
                else (flags & 3) == os.O_RDONLY
            where = _under(args[0])
            if where is not None and reading:
                seen["opened"].add(where)
            elif where is not None and not (flags & getattr(os, "O_EXCL", 0)) and "x" not in str(mode or ""):
                seen["written"].add(where)        # opened for writing by its name (not a new temporary file)
        elif event in ("os.listdir", "os.scandir") and args and args[0] is not None:
            where = _under(args[0])
            if where is not None:
                seen["listed"].add(where or ".")
        elif event == "sqlite3.connect" and args:
            where = _under(args[0])
            if where is not None:
                seen["sqlite"].add(where)
    except Exception:  # noqa: BLE001 -- the hook never fails Hermes' call
        pass


def _asking(original):
    def ask(path, *args, **kwargs):
        if isinstance(path, (str, bytes, os.PathLike)):
            where = _under(path)
            if where is not None:
                seen["asked"].add(where)
        return original(path, *args, **kwargs)
    return ask


_originals = (os.stat, os.lstat, os.access)
os.stat, os.lstat, os.access = (_asking(f) for f in _originals)
sys.addaudithook(_hook)

calls = []


class _Model(BaseHTTPRequestHandler):
    """An OpenAI-compatible chat endpoint that answers every call with one plain text, streamed or not."""

    def log_message(self, *args):
        pass

    def _json(self, payload, code=200):
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):  # noqa: N802 -- http.server's name
        calls.append(("GET", self.path))
        if self.path.rstrip("/").endswith("/models"):
            return self._json({"object": "list", "data": [{"id": "test-model", "object": "model",
                                                           "context_length": 131072}]})
        return self._json({}, 404)

    def do_POST(self):  # noqa: N802 -- http.server's name
        size = int(self.headers.get("Content-Length") or 0)
        request = json.loads(self.rfile.read(size) or b"{}")
        calls.append(("POST", self.path, bool(request.get("stream"))))
        text = "Hello from the stand-in model."
        usage = {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
        if request.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            base = {"id": "c1", "object": "chat.completion.chunk", "created": int(time.time()), "model": "test-model"}
            for chunk in ({"choices": [{"index": 0, "delta": {"role": "assistant", "content": text},
                                         "finish_reason": None}]},
                          {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}], "usage": usage}):
                self.wfile.write(f"data: {json.dumps({**base, **chunk})}\n\n".encode())
                self.wfile.flush()
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
            return None
        return self._json({"id": "c1", "object": "chat.completion", "created": int(time.time()), "model": "test-model",
                           "choices": [{"index": 0, "message": {"role": "assistant", "content": text},
                                        "finish_reason": "stop"}], "usage": usage})


server = ThreadingHTTPServer(("127.0.0.1", 0), _Model)
threading.Thread(target=server.serve_forever, daemon=True).start()
port = server.server_address[1]

answer = error = None
from gateway.run import _profile_runtime_scope  # noqa: E402 -- after the hooks, so Hermes' imports are seen
from hermes_cli.config import load_config  # noqa: E402

with _profile_runtime_scope(member):
    config = load_config()
    try:
        from gateway.status_phrases import resolve_status_phrase_catalog
        resolve_status_phrase_catalog(config, "discord")
    except ImportError:
        pass
    toolsets = list(((config.get("platform_toolsets") or {}).get("discord")) or [])
    off = list(((config.get("agent") or {}).get("disabled_toolsets")) or [])
    from run_agent import AIAgent
    agent = AIAgent(model="test-model", base_url=f"http://127.0.0.1:{port}/v1", api_key="x", provider="custom",
                    quiet_mode=True, verbose_logging=False, enabled_toolsets=toolsets, disabled_toolsets=off,
                    platform="discord", session_id="turn-reads", skip_context_files=False, load_soul_identity=True,
                    skip_memory=False, max_iterations=3)
    try:
        result = agent.run_conversation("hello there") or {}
        answer = str(result.get("final_response"))[:300]
    except Exception as exc:  # noqa: BLE001 -- recorded; the test decides
        error = f"{type(exc).__name__}: {exc}"[:500]
    from hermes_cli.skin_engine import get_active_skin
    get_active_skin()

os.stat, os.lstat, os.access = _originals
data = {key: sorted(value) for key, value in seen.items()}
data.update(answer=answer, error=error, model_calls=len(calls))
out_path.write_text(json.dumps(data, indent=1), encoding="utf-8")
print("ok", len(data["opened"]), len(data["asked"]))
