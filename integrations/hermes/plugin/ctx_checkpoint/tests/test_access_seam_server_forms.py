"""Seam fake/P-D: what the plugin does with the answers ctx gives since the fake answers as the Go server of
axis 02 (``tests/fakes/ctx_server.py``, ``tests/test_fake_ctx_wire.py``).

``base_blocks`` takes block ids and id prefixes (``access._BLOCK_ID``); ctx's multi-id get answers a prefix
of more than one block the caller sees with an entry ``code: ambiguous_id`` (``go/internal/handler/
get_ids.go:35``, ``:119-120``). That is an answer about the block, as ``not_found`` and ``invalid_id``
are: the hook skips it and names it. Before, the code was unknown to the hook, which then gave no text at
all and raised ``BaseBlocksUnavailable`` on every turn ("the core asks again"), for a field the operator
has to fix."""

from __future__ import annotations

import asyncio
import time

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_server_forms")
bb = ah.plugin_module(_PKG, "memory.base_blocks")
st = ah.plugin_module(_PKG, "memory.status")
_nar = ah.plugin_module(_PKG, "memory.narrowing")

K, M = "t:d111-k", "t:d111-members"
MEMBER_KEY = "ctx_member_111_server_forms"
LABEL = "hermes:discord:111:members"
RULES = "aaaaaaaa-0000-4000-8000-000000000001"
TWINS = ("bbbbbbbb-0000-4000-8000-000000000001", "bbbbbbbb-0000-4000-8000-000000000002")
PREFIX = "bbbbbbbb-0000"


@pytest.fixture
def world(fake_ctx, monkeypatch, _isolated_hermes_home):
    bb.reset_state()
    _nar.reset_proofs()
    home = _isolated_hermes_home
    (home / "config.yaml").write_text("platform_toolsets:\n  discord: [web]\n", encoding="utf-8")
    fake_ctx.add_key(secret=MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=LABEL)
    fake_ctx.add_block(K, "House rules", "be kind", block_id=RULES)
    for block_id in TWINS:
        fake_ctx.add_block(K, "Twin", "one of two", block_id=block_id)
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY})
    yield fake_ctx, home
    bb.reset_state()
    _nar.reset_proofs()


def _call(base_blocks):
    own = {"key": "CTX_KEY_111_MEMBERS", "tenant": "t", "read": [K], "write": M, "base_blocks": list(base_blocks)}
    kwargs = ah.hook_kwargs(fields={"ctx_checkpoint": own})
    return asyncio.run(ah.ainvoke_hook_callback(bb.on_access_group_fields, timeout=30.0, **kwargs))


def _base_entry(home):
    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        for row in st.read_access(str(home)):
            entry = (row.get("base_blocks") or {}).get("members")
            if entry:
                return entry
        time.sleep(0.02)
    return {}


@pytest.mark.parametrize("without_c4", [False, True], ids=["multi-id get", "one get per id"])
def test_an_ambiguous_prefix_is_skipped_and_named_not_retried(world, without_c4):
    fake, home = world
    fake.without_c4 = without_c4
    outcome = _call([RULES, PREFIX])
    assert outcome.answered and outcome.error is None, "a whole answer, not 'try again'"
    assert "be kind" in outcome.result["prompt"] and "one of two" not in outcome.result["prompt"]
    entry = _base_entry(home)
    assert entry.get("state") == "delivered" and PREFIX in (entry.get("skipped") or {})


def test_a_text_of_ambiguous_prefixes_only_is_not_delivered_and_not_retried(world):
    fake, home = world
    outcome = _call([PREFIX])
    assert outcome.answered and outcome.error is None and outcome.result is None
    before = fake.count("/api/manage", "get")
    assert _call([PREFIX]).result is None
    assert fake.count("/api/manage", "get") == before, "the answer is kept: no fetch on the next turn"
    assert _base_entry(home).get("state", "").startswith("not delivered")
