"""Both ends of ``dsp.second.relay``: Hermes' proxy mode as it asks (:func:`post`), and a broker that repeats what it
heard."""

from __future__ import annotations

import http.client
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, Callable, Optional
from urllib.parse import urlsplit


def post(url: str, key: str, session: str, text: str) -> Any:
    """What Hermes shows in Discord for this turn (``gateway/run_turn.py:_run_agent_via_proxy``), or the status."""
    there = urlsplit(url)
    asked = http.client.HTTPConnection(there.hostname, there.port, timeout=60)
    asked.request("POST", "/v1/chat/completions", body=json.dumps({"model": "hermes-agent", "stream": True, "messages": [
        {"role": "system", "content": "what Hermes says about the chat"}, {"role": "user", "content": "earlier"},
        {"role": "assistant", "content": "said"}, {"role": "user", "content": text}]}),
        headers={"Content-Type": "application/json", "Authorization": f"Bearer {key}", "X-Hermes-Session-Id": session})
    answer = asked.getresponse()
    if answer.status != 200:
        return answer.status
    out, done = "", False
    for line in answer.read().decode().split("\n"):
        if line == "data: [DONE]":
            done = True
        elif line.startswith("data: "):
            out += json.loads(line[6:])["choices"][0]["delta"].get("content", "")
    assert done
    return out


class FakeBroker:
    def __init__(self, port: int = 0, ready: bool = False) -> None:
        fake = self
        self.asked: list[dict[str, Any]] = []
        self.answer, self.up, self.breaks = "", True, False
        # What happens while a turn is worked on: before the first sign of life, and after it.
        self.first: Optional[Callable[[], Any]] = None
        self.meanwhile: Optional[Callable[[], Any]] = None

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args: Any) -> None:
                pass

            def do_GET(self) -> None:
                body = json.dumps({"ready": ready, "proof": "0" * 64}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_POST(self) -> None:
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                said = {m["role"]: m["content"] for m in body["messages"]}
                fake.asked.append({"session": self.headers["X-Hermes-Session-Id"], "system": said.get("system", ""),
                                   "user": said["user"], "key": self.headers["Authorization"].removeprefix("Bearer ")})
                self.send_response(200)
                self.end_headers()
                if fake.first is not None:
                    fake.first()
                self.wfile.write(b": the second Hermes is at it\n\n")
                self.wfile.flush()
                if fake.meanwhile is not None:
                    fake.meanwhile()
                text = fake.answer or f"heard: {said['user']}"
                self.wfile.write(b"data: " + json.dumps({"choices": [{"delta": {"content": text}}]}).encode() + b"\n\n")
                if not fake.breaks:
                    self.wfile.write(b"data: [DONE]\n\n")

        self.server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
        self.port = self.server.server_address[1]
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()
