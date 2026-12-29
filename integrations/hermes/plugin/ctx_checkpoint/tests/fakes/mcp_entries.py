"""MCP servers for the entries of ``mcp_servers``, connected by Hermes' own MCP client over loopback.

What a tool of an entry is called in Hermes is only certain once Hermes registered it. :class:`HermesMcp` gives each
entry a server with the tools a test names, lets Hermes connect to it and register them, and reads back which name of
Hermes' registry reaches which tool of which entry: every tool answers with its entry and its own name.
"""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any


class _Handler(BaseHTTPRequestHandler):
    """MCP over Streamable HTTP with JSON answers: the requests a client sends to list and call tools."""

    protocol_version = "HTTP/1.1"
    server: _Server

    def log_message(self, *_args: Any) -> None:
        pass

    def _reply(self, status: int, body: dict[str, Any] | None = None) -> None:
        raw = json.dumps(body).encode("utf-8") if body is not None else b""
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self) -> None:
        self._reply(405)

    def do_DELETE(self) -> None:
        self._reply(200)

    def do_POST(self) -> None:
        message = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if "id" not in message:
            self._reply(202)
            return
        entry, tools = self.server.entries[self.path]
        params = message.get("params") or {}
        answer: dict[str, Any] = {"jsonrpc": "2.0", "id": message["id"]}
        method = message.get("method")
        if method == "initialize":
            answer["result"] = {
                "protocolVersion": params["protocolVersion"],
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "entry", "version": "1"},
            }
        elif method == "tools/list":
            schema = {"type": "object", "properties": {}}
            answer["result"] = {"tools": [{"name": t, "description": t, "inputSchema": schema} for t in tools]}
        elif method == "tools/call":
            text = json.dumps([entry, params["name"]])
            answer["result"] = {"content": [{"type": "text", "text": text}], "isError": False}
        elif method == "ping":
            answer["result"] = {}
        else:
            answer["error"] = {"code": -32601, "message": f"Method not found: {method}"}
        self._reply(200, answer)


class _Server(ThreadingHTTPServer):
    daemon_threads = True
    entries: dict[str, tuple[str, list[str]]]


class HermesMcp:
    """The running Hermes with MCP servers connected."""

    def __init__(self) -> None:
        self._http = _Server(("127.0.0.1", 0), _Handler)
        self._http.entries = {}
        threading.Thread(target=self._http.serve_forever, daemon=True).start()

    def connect(self, entry: str, tools: list[str]) -> None:
        """Hermes connects ``mcp_servers.<entry>``, whose server has ``tools``, after the ones before it."""
        try:  # since Hermes 1.0.0 (GottZ/ctx#579)
            from tools.mcp.manager import register_mcp_servers
        except ImportError:
            from tools.mcp_tool_discovery import register_mcp_servers
        route = f"/{len(self._http.entries)}/mcp"
        self._http.entries[route] = (entry, list(tools))
        register_mcp_servers({entry: {"url": f"http://127.0.0.1:{self._http.server_port}{route}"}})

    def call(self, name: str) -> Any:
        """Hermes' tool dispatch of ``name``: ``(entry, tool)`` as the reached tool answers, else the error text."""
        from tools.registry import registry

        answer = json.loads(registry.dispatch(name, {}))
        return tuple(json.loads(answer["result"])) if "result" in answer else str(answer["error"])

    def registered(self, entry: str) -> dict[str, str]:
        """``{tool: name}`` of what Hermes registered for ``entry``."""
        from tools.registry import registry

        names = registry.get_tool_names_for_toolset(f"mcp-{entry}")
        return {tool: name for name in names for reached, tool in [self.call(name)] if reached == entry}

    def close(self) -> None:
        try:
            from tools.mcp.runtime import shutdown_mcp_servers
        except ImportError:
            from tools.mcp_tool_lifecycle import shutdown_mcp_servers
        try:
            shutdown_mcp_servers()
        finally:
            self._http.shutdown()
            self._http.server_close()
