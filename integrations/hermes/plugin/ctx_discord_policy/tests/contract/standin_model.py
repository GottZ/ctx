"""A local stand-in for the model of a member's turn: an OpenAI-compatible endpoint that answers every chat call with
one plain text, streamed or not, and lists one model. Not a test itself (``test_dispatch_reads.py`` serves it on
127.0.0.1 for the member profile's ``model.base_url``)."""

import json
import time
from http.server import BaseHTTPRequestHandler

ANSWER = "Hello from the stand-in model."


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
        usage = {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
        if request.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            base = {"id": "c1", "object": "chat.completion.chunk", "created": int(time.time()), "model": "test-model"}
            for chunk in ({"choices": [{"index": 0, "delta": {"role": "assistant", "content": ANSWER},
                                         "finish_reason": None}]},
                          {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}], "usage": usage}):
                self.wfile.write(f"data: {json.dumps({**base, **chunk})}\n\n".encode())
                self.wfile.flush()
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
            return None
        return self._json({"id": "c1", "object": "chat.completion", "created": int(time.time()), "model": "test-model",
                           "choices": [{"index": 0, "message": {"role": "assistant", "content": ANSWER},
                                        "finish_reason": "stop"}], "usage": usage})
