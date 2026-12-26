"""A local stand-in for the model of a member's turn: an OpenAI-compatible endpoint that answers every chat call with
one plain text, streamed or not, and lists one model (``tests/second_hermes`` serves it on 127.0.0.1 for the second
Hermes' ``model.base_url``).

The answer says how many messages of the user the call carried (``heard 3``): what the conversation still knows. A last
message with ``SLOW <n>`` is answered after that many seconds; one with ``CALL <tool> <arguments as JSON>`` with a call of
that tool first."""

import json
import re
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def _text(message) -> str:
    said = message.get("content")
    return said if isinstance(said, str) else "\n".join(part.get("text") or "" for part in said or ())


class Model(BaseHTTPRequestHandler):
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
        if self.path.rstrip("/").endswith("/models"):
            return self._json({"object": "list", "data": [{"id": "test-model", "object": "model",
                                                           "context_length": 131072}]})
        return self._json({}, 404)

    def do_POST(self):  # noqa: N802 -- http.server's name
        size = int(self.headers.get("Content-Length") or 0)
        request = json.loads(self.rfile.read(size) or b"{}")
        users = [m for m in request.get("messages") or [] if m.get("role") == "user"]
        slow = re.search(r"SLOW (\d+)", json.dumps(users[-1:]))
        if slow:
            time.sleep(int(slow[1]))
        answer, call = f"heard {len(users)}", None
        wanted = re.search(r"CALL (\w+) (\{[^{}]*\})", _text(users[-1])) if users else None
        if wanted and (request.get("messages") or [{}])[-1].get("role") != "tool":
            call = {"id": "call_1", "type": "function", "function": {"name": wanted[1], "arguments": wanted[2]}}
        end = "tool_calls" if call else "stop"
        usage = {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
        if request.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            base = {"id": "c1", "object": "chat.completion.chunk", "created": int(time.time()), "model": "test-model"}
            said = {"tool_calls": [{"index": 0, **call}]} if call else {"content": answer}
            for chunk in ({"choices": [{"index": 0, "delta": {"role": "assistant", **said}, "finish_reason": None}]},
                          {"choices": [{"index": 0, "delta": {}, "finish_reason": end}], "usage": usage}):
                self.wfile.write(f"data: {json.dumps({**base, **chunk})}\n\n".encode())
                self.wfile.flush()
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
            return None
        return self._json({"id": "c1", "object": "chat.completion", "created": int(time.time()), "model": "test-model",
                           "choices": [{"index": 0, "finish_reason": end, "message": {
                               "role": "assistant", "content": None if call else answer,
                               **({"tool_calls": [call]} if call else {})}}], "usage": usage})


class _Server(ThreadingHTTPServer):
    daemon_threads = True

    def handle_error(self, request, client_address):    # whoever asked was ended in the middle: the point of a test
        pass


def serve() -> _Server:
    server = _Server(("127.0.0.1", 0), Model)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server
