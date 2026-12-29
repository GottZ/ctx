"""After an update of a plugin that a running gateway re-discovers, which version's platform handler runs.

The README and the changelog say: from Hermes 1.0.4 on, an update that reaches the running gateway (``hermes plugins
update``, Hermes' own auto-update) wires the new version's platform handler, and with it the plugin's ``/policy``, its
message listener and its timer, and takes the old one's listener off; on 0.23.2 the old handler stays until the
restart. This pins the handler and its listener only; that the old version's timer keeps running beside the new one
is read, not covered here. The third round on PR #714 executed this with a stand-in plugin; this pins it on every tested Hermes. A
stand-in in a child process (Hermes' plugin manager is process-wide): version 1 wired to a Discord client, version 2
written over it, Hermes' forced re-discovery (``discover_plugins(force=True)``, what the reload runs), then the
adapter's ``rewire_plugin_handlers`` where Hermes has it.
"""

from __future__ import annotations

import json
import os
import subprocess
import sys

_PROBE = r'''
import json, os, sys
from pathlib import Path
base = Path(os.environ["HERMES_HOME"])
plug = base / "plugins" / "probe_plug"
plug.mkdir(parents=True)
calls = base / "calls.jsonl"

def write(version):
    (plug / "plugin.yaml").write_text(f"name: probe_plug\nversion: {version}\n", encoding="utf-8")
    (plug / "__init__.py").write_text(
        f"VERSION = '{version}'\n"
        "import json, sys\n"
        "def _factory(native, adapter):\n"
        f"    open({str(calls)!r}, 'a').write(json.dumps({{'version': VERSION}}) + '\\n')\n"
        "    native.extra_events.setdefault('on_message', []).append(lambda *a: None)\n"
        "def register(ctx):\n"
        "    ctx.register_platform_handler('discord', _factory)\n", encoding="utf-8")

write("1")
(base / "config.yaml").write_text("plugins:\n  enabled: [probe_plug]\n", encoding="utf-8")
from hermes_cli.plugins import discover_plugins
from gateway.platforms.base import BasePlatformAdapter
discover_plugins()

class Native:
    def __init__(self):
        self.extra_events = {}
    def remove_listener(self, fn, name=None):
        for handlers in self.extra_events.values():
            if fn in handlers:
                handlers.remove(fn)

class Adapter:
    name = "Discord"
    class platform:
        value = "discord"
    _plugin_handler_native = None
    _plugin_handlers_wired = None
    _wire_plugin_handlers = BasePlatformAdapter._wire_plugin_handlers

rewires = hasattr(BasePlatformAdapter, "rewire_plugin_handlers")
if rewires:
    Adapter.rewire_plugin_handlers = BasePlatformAdapter.rewire_plugin_handlers
adapter, native = Adapter(), Native()
adapter._wire_plugin_handlers(native)
write("2")
discover_plugins(force=True)
if rewires:
    adapter.rewire_plugin_handlers()
rows = [json.loads(line) for line in calls.read_text().splitlines()] if calls.exists() else []
print(json.dumps({"rewires": rewires, "factories": [r["version"] for r in rows],
                  "listeners": sum(len(v) for v in native.extra_events.values())}))
'''


def test_an_update_the_gateway_reloads_wires_the_new_platform_handler_from_1_0_4_on(hermes, tmp_path):
    """From 1.0.4 on: the new version's handler factory runs after the reload, and the old version's listener is taken
    off (one listener). Before (0.23.2, by the tested ref): only the old one runs until the restart, as the README
    says."""
    home = tmp_path / "rewire-home"
    home.mkdir()
    # no bytecode cache: version 2 is a file of the same size written within the same timestamp, which a cached version 1
    # would answer for (Python compares size and time)
    env = {**os.environ, "HERMES_HOME": str(home), "PYTHONPATH": str(hermes.src), "PYTHONDONTWRITEBYTECODE": "1"}
    done = subprocess.run([sys.executable, "-c", _PROBE], env=env, capture_output=True, text=True, timeout=300,
                          check=False)
    assert done.returncode == 0, done.stderr[-2000:]
    found = json.loads(done.stdout.strip().splitlines()[-1])
    hermes.write_report("plugin-rewire", found)
    before_1_0_4 = hermes.ref.startswith("v0.") or hermes.ref in ("v1.0.0", "v1.0.1", "v1.0.2", "v1.0.3")
    if before_1_0_4:
        assert found["factories"] == ["1"] and found["listeners"] == 1, found
    else:
        assert found["rewires"] and found["factories"] == ["1", "2"] and found["listeners"] == 1, found
