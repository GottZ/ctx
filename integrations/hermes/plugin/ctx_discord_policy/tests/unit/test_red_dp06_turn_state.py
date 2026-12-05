"""DP-06 (red until the wave lands): the member profile's ``pre_llm_call`` ends a non-operator's Discord turn
when the policy knows the turn's server but does not let it in (``pending``, ``paused``, ``unbound``, ``purged``).

Why: a pause or a deactivation whose configuration write failed leaves Hermes admitting the server's members. On
the gateway's way in ``pre_gateway_dispatch`` drops their messages; a command sent while the member's session runs
a turn, and a turn Hermes takes from its queue after a restart, never pass that hook. Only
``pre_llm_call`` sees those turns. Contract: ``hooks.member_turn_refusal(instance, user_message, guild_id)``;
``pre_llm_call`` passes the turn's server. The same on real Hermes:
``tests/contract/test_red_dp06_turn_state_contract.py``.
"""

from __future__ import annotations

import pytest
from unit.test_hooks import GUILD, MEMBER, OP, configure, instance, turn, world  # noqa: F401  (fixture)

from dsp import manage
from dsp.policy import hooks
from dsp.store import ops

pytestmark = pytest.mark.red("DP-06")
BOT = "300000000000000001"


def _stop(world, state):
    """The policy store records the stop; Hermes' configuration is left as it was (the write that failed)."""
    store = manage.store(world.root)
    if state == "purged":
        ops.purge_checked(store, BOT, GUILD, by="cli")
    else:
        ops.set_state(store, BOT, GUILD, state, by="cli")


@pytest.mark.parametrize("state", ["paused", "unbound", "purged"])
def test_a_members_turn_in_a_server_the_policy_stopped_is_ended_in_the_member_profile(world, state):
    configure(world)
    _stop(world, state)
    turn(world, MEMBER)
    result = hooks.make_pre_llm_call(instance(world, "members"))(platform="discord", user_message="hello")
    assert result == {"action": "block", "message": hooks.TURN_REFUSED}, (state, result)
    # negative: an operator's turn in the same server is not ended by this rule
    turn(world, OP)
    result = hooks.make_pre_llm_call(instance(world, "members"))(platform="discord", user_message="hello")
    assert result is None or result.get("action") != "block"


def test_a_pending_servers_member_turn_is_ended_and_an_active_servers_runs(world):
    configure(world, state="pending")
    turn(world, MEMBER)
    result = hooks.make_pre_llm_call(instance(world, "members"))(platform="discord", user_message="hello")
    assert result == {"action": "block", "message": hooks.TURN_REFUSED}, result
    # negative: once the server is active, the same turn runs
    ops.finish(manage.store(world.root), BOT, GUILD, by="cli")
    result = hooks.make_pre_llm_call(instance(world, "members"))(platform="discord", user_message="hello")
    assert result is None or result.get("action") != "block", result


def test_member_turn_refusal_reads_the_servers_state_from_the_store(world):
    """The contract itself: ``member_turn_refusal`` with the turn's server; None for a direct message."""
    configure(world)
    _stop(world, "paused")
    member = instance(world, "members")
    assert hooks.member_turn_refusal(member, "hello", guild_id=GUILD) == hooks.TURN_REFUSED
    assert hooks.member_turn_refusal(member, "hello", guild_id=None) is None
    # negative: a server the store has never known passes, as in pre_gateway_dispatch
    assert hooks.member_turn_refusal(member, "hello", guild_id="200000000000000999") is None
