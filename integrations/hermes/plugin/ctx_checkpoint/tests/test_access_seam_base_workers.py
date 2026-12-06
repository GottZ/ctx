"""Seam P-D/P-B: the base-block hook's own pool defaults to 32 threads (``base_workers``). Measured with
P-D's load script on the merged plugin (2 000 groups, 16 base blocks each, 200 ms on ``whoami`` and
``get``, multi-id get, a restart of every session at once, 30 turns): 16 threads gave every group its
text after 28 turns, 32 threads after 18 (two runs each); the threads wait on the network, so the default
is the measured upper end of the setting."""

from __future__ import annotations

from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_base_workers")
acc = ah.plugin_module(_PKG, "memory.access")
bb = ah.plugin_module(_PKG, "memory.base_blocks")


def test_the_base_block_pool_defaults_to_32_threads(tmp_path):
    assert acc.SETTINGS_DEFAULTS["base_workers"] == 32
    assert bb.DEFAULT_WORKERS == 32, "the pool the first settings read runs on"
    (tmp_path / "config.yaml").write_text("memory:\n  ctx_checkpoint: {}\n", encoding="utf-8")
    assert acc.load_settings(str(tmp_path))["base_workers"] == 32


def test_a_profile_still_sets_fewer(tmp_path):
    (tmp_path / "config.yaml").write_text("memory:\n  ctx_checkpoint:\n    base_workers: 4\n", encoding="utf-8")
    assert acc.load_settings(str(tmp_path))["base_workers"] == 4
