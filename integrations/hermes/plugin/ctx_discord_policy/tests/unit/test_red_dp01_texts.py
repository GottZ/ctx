"""DP-01, code part (red until the wave lands; issue #584 of this repository, points 1 and 3).

1. ``GATEWAY_MULTIPLEX_PROFILES=false`` does not turn multiplexing off: on v0.23.2, v0.23.5 and ``main`` Hermes
   treats an explicit ``false`` as retired, like "not set" (``hermes_cli/gateway_multiplex_mode.py``); only its boot
   guards turn multiplexing off. The plugin keeps refusing admission on that variable (over-cautious, not unsafe),
   with a text that does not claim what Hermes does not do.
2. The settings page carries a dead branch: the backend answers ``capability_source: "runtime"`` only
   (``dsp/web/routes.py``), the bundle still marks anything else "approximate" (``ui/core.js``, built into
   ``desktop/plugin.js`` by ``tools/assemble_ui.py``).

The README half of DP-01 is the integrator's (``tests/docs/test_red_dp01_readme.py``).
"""

from __future__ import annotations

from pathlib import Path

import pytest

from dsp.capabilities import Capabilities
from dsp.managed.apply import env_problems

pytestmark = pytest.mark.red("DP-01")
PLUGIN_DIR = Path(__file__).resolve().parents[2]


@pytest.mark.parametrize("value", ["false", "0", "off"])
def test_the_multiplex_refusal_stays_without_claiming_the_variable_turns_multiplexing_off(value):
    problems, _notes = env_problems({"GATEWAY_MULTIPLEX_PROFILES": value}, Capabilities())
    text = " ".join(problems)
    assert "turns multiplexing off" not in text and "ignore every route" not in text, text
    # negative: the refusal itself stays (members are not let in while the variable is set to false)
    assert any("GATEWAY_MULTIPLEX_PROFILES" in p for p in problems), problems


def test_the_settings_page_has_no_approximate_capability_branch():
    for name in ("ui/core.js", "desktop/plugin.js"):
        text = (PLUGIN_DIR / name).read_text(encoding="utf-8")
        assert "approximate" not in text, f"{name} still carries the approximate capability branch"
