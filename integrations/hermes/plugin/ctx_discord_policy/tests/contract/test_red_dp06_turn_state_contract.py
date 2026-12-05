"""DP-06 (red until the wave lands) on real Hermes: a pause whose configuration write failed, then a member's
turn that never passed ``pre_gateway_dispatch`` (a command sent while the session ran a turn, a turn Hermes takes
from its queue after a restart: ``test_with_plugin.test_hermes_admits_a_queued_turn_past_the_gateway_hook``).
Hermes' own ``pre_llm_call`` collection in the member profile (``agent.turn_context``) must end it.
"""

from __future__ import annotations

import pytest

from contract.test_with_plugin import _pre_llm_blocks, _store_activate, loaded  # noqa: F401  (fixture)
from contract.test_without_plugin import GUILD, OP

pytestmark = pytest.mark.red("DP-06")
BOT = "910000000000000009"


@pytest.mark.parametrize("state", ["paused", "unbound", "pending"])
def test_a_queued_member_turn_of_a_server_the_policy_stopped_is_ended_before_the_model_runs(loaded, state):
    from dsp import manage
    from dsp.store import ops

    _store_activate(loaded)
    assert _pre_llm_blocks(loaded, "hello") == []                         # the control: the server is active
    store = manage.store(loaded.root)
    if state == "pending":
        ops.set_state(store, BOT, GUILD, "unbound", by="cli")
        ops.activate(store, BOT, GUILD, by="cli")
    else:
        ops.set_state(store, BOT, GUILD, state, by="cli")
    blocks = _pre_llm_blocks(loaded, "hello")
    assert blocks and "did not reach it" in blocks[0], (state, blocks)
    # negative: an operator's turn in the same profile is not ended by this rule
    assert _pre_llm_blocks(loaded, "hello", actor=OP) == []
