"""Seam P-D/P-B: the base-block hook's own pool defaults to 32 threads (``base_workers``). Measured with
P-D's load script on the merged plugin (2 000 groups, 16 base blocks each, 200 ms on ``whoami`` and
``get``, multi-id get, a restart of every session at once, 30 turns): 16 threads gave every group its
text after 28 turns, 32 threads after 18 (two runs each); the threads wait on the network, so the default
is the measured upper end of the setting. A profile that sets fewer gets fewer: the pool starts small
and grows to the largest ``base_workers`` a serving profile set."""

from __future__ import annotations

import asyncio

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_base_workers")
acc = ah.plugin_module(_PKG, "memory.access")
bb = ah.plugin_module(_PKG, "memory.base_blocks")
_nar = ah.plugin_module(_PKG, "memory.narrowing")

K, M = "t:d111-k", "t:d111-members"
MEMBER_KEY = "ctx_member_111_workers_secret"


def test_the_base_block_pool_defaults_to_32_threads(tmp_path):
    assert acc.SETTINGS_DEFAULTS["base_workers"] == 32
    (tmp_path / "config.yaml").write_text("memory:\n  ctx_checkpoint: {}\n", encoding="utf-8")
    assert acc.load_settings(str(tmp_path))["base_workers"] == 32


@pytest.fixture
def hook(fake_ctx, monkeypatch, _isolated_hermes_home):
    bb.reset_state()
    _nar.reset_proofs()
    label = "hermes:discord:111:members"
    fake_ctx.add_key(secret=MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=label)
    block = fake_ctx.add_block(K, "House rules", "Be kind.")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY})
    fields = {"key": "CTX_KEY_111_MEMBERS", "tenant": "t", "read": [K], "write": M, "base_blocks": [block]}

    def call(settings: str) -> int:
        bb.reset_state()
        (_isolated_hermes_home / "config.yaml").write_text(
            "platform_toolsets:\n  discord: [web]\nmemory:\n  ctx_checkpoint:\n" + settings, encoding="utf-8"
        )
        kwargs = ah.hook_kwargs(fields={"ctx_checkpoint": fields})
        outcome = asyncio.run(ah.ainvoke_hook_callback(bb.on_access_group_fields, timeout=30.0, **kwargs))
        assert outcome.answered and outcome.result, outcome
        return bb._POOL_SIZE

    yield call
    bb.reset_state()
    _nar.reset_proofs()


def test_a_profile_s_base_workers_sizes_the_pool(hook):
    assert hook("    base_workers: 4\n") == 4
    assert hook("    {}\n") == 32
