"""Seam P-C/P-G: the write limit a key's ``whoami`` reports reaches the chain as reported. ``0`` (ctx:
unlimited) is a report like any other and lifts a cap an earlier report of the same key set
(``checkpoint.EntryState.report_write_limit`` and ``window_writes`` are the one judge of what is a
limit). Before, the provider turned ``0`` into "nothing reported", so a key whose tenant limit went from
40 to unlimited stayed capped at 37 writes a window for the life of the process."""

from __future__ import annotations

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_write_limit")
_prov = ah.plugin_module(_PKG, "memory.provider")
_cp = ah.plugin_module(_PKG, "memory.checkpoint")
_nar = ah.plugin_module(_PKG, "memory.narrowing")
Provider = _PKG.CtxCheckpointMemoryProvider

A_K, A_MEMBERS = "t:d111-k", "t:d111-members"
MEMBER_KEY = "ctx_member_111_seam"
MEMBER_FIELDS = {"key": "CTX_KEY_111_MEMBERS", "tenant": "t", "read": [A_K], "write": A_MEMBERS, "capture": True}


@pytest.mark.parametrize(
    ("reported", "passed"),
    [(40, 40), (100, 100), (0, 0), (-1, -1), (None, None), (True, None), (False, None), ("40", None), (40.0, None)],
)
def test_the_reported_write_limit_is_passed_on_raw(reported, passed):
    info = {"success": True} if reported is None else {"success": True, "rate_limit_write": reported}
    assert _prov._write_limit(info) == passed
    assert _prov._write_limit(None) is None


@pytest.fixture
def member(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(
        secret=MEMBER_KEY,
        tenant="t",
        home=A_MEMBERS,
        allowed=(A_K,),
        scope_narrowing="required",
        label="hermes:discord:111:members",
    )
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY})
    home = tmp_path / "profiles" / "members"
    home.mkdir(parents=True)
    (home / "config.yaml").write_text(
        "platform_toolsets:\n  discord: [web]\nmemory:\n  ctx_checkpoint:\n    restricted_allow: [capture]\n",
        encoding="utf-8",
    )
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    _nar.reset_proofs()
    yield fake_ctx, home
    _nar.reset_proofs()


def _checkpoint(home):
    provider = Provider(config={"transport": "rest", "memory": True})
    provider.initialize(
        "s-1",
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True, fields=MEMBER_FIELDS),
    )
    messages = [{"role": "user" if i % 2 == 0 else "assistant", "content": f"line {i} " + "x" * 200} for i in range(6)]
    assert provider.on_pre_compress(messages, require_checkpoint=True), "the chain was written"
    return provider


def test_an_unlimited_report_lifts_the_cap_an_earlier_report_of_the_key_set(member):
    fake, home = member
    fake.rate_limit_write = 40
    provider = _checkpoint(home)
    entry = _cp.entry_state(provider._entry_key())
    assert entry.capped(_cp.MAX_PARTS_CEILING + 2) == 40 - _cp.RATE_WINDOW_HEADROOM

    fake.rate_limit_write = 0  # the tenant's limit was lifted
    _nar.reset_proofs()  # a new proof (the store keeps a raw answer 60 s)
    provider = _checkpoint(home)
    assert provider._chain_writer.rate_limit_write == 0
    assert _cp.entry_state(provider._entry_key()) is entry
    assert entry.capped(_cp.MAX_PARTS_CEILING + 2) == _cp.MAX_PARTS_CEILING + 2


def test_the_fake_reports_ctx_s_default_write_limit(fake_ctx):
    """The fake's default is ctx's (query.rate_limit_write, go/internal/config/config.go): a bound chain
    in the fake plans as against a server with the default limit."""
    assert fake_ctx.rate_limit_write == _cp.RATE_LIMIT_WRITE_DEFAULT == 100
