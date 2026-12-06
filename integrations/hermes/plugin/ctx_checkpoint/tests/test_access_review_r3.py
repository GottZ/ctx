"""The third review round of the group binding (GottZ/ctx#596): each test builds the input or the
interleaving one finding names — a proof that judges a stale answer, a marker that is not explicitly
on disk, a cache entry used for a binding it did not come from, a writer that reports an older limit —
and shows that nothing is sent, served or planned on it.

The interleavings are made with event barriers at the named points, never by guessing with sleeps."""

from __future__ import annotations

import pytest
import test_access_pc_binding as pc
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-C")

world = pc.world  # the P-C world: fake ctx, host with the core PR's surface, a profile home
_nar = ah.plugin_module(pc._PKG, "memory.narrowing")

K, M = pc.A_K, pc.A_MEMBERS
WAIT_S = 20.0  # a barrier that is not reached within this fails the test (no hang)


# -- E2: a restricted proof needs scope_narrowing required in both answers (#4816373553) ----------


def _member_expect(**overrides):
    values = {
        "narrowing": _nar.Narrowing(read=(K,)),
        "strict": True,
        "tenant": "t",
        "label": pc.MEMBER_LABEL,
        "env_names": ("CTX_KEY_111_MEMBERS",),
        "platform_toolsets": ("web",),
        "scope_id": "111",
        "write": M,
    }
    values.update(overrides)
    return _nar.Expect(**values)


def test_a_restricted_proof_fails_when_the_narrowed_answer_reports_optional_narrowing(fake_ctx):
    """The two answers live in separate slots of the proof store: the unnarrowed one can still say
    ``required`` (remembered) while a fresh narrowed one already says ``optional`` (the key was changed).
    Both answers report the field; a restricted proof takes neither alone."""
    fake_ctx.add_key(
        secret=pc.MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=pc.MEMBER_LABEL
    )
    narrowed, key = fake_ctx.whoami_answer(pc.MEMBER_KEY, (K,), ""), fake_ctx.whoami_answer(pc.MEMBER_KEY)
    assert _nar.evaluate(narrowed, key, _member_expect()).ok, "guard: both answers say required"
    fresh = dict(narrowed, scope_narrowing="optional")
    verdict = _nar.evaluate(fresh, key, _member_expect())
    assert not verdict.ok and verdict.failed == ("E2",), verdict
    assert "scope_narrowing required" in verdict.detail["E2"]
    unrestricted = _member_expect(strict=False, tenant=None, label=None, env_names=(), platform_toolsets=(), write=None)
    assert _nar.evaluate(fresh, None, unrestricted).ok, "an unrestricted proof does not ask for the field"
