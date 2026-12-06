"""A refused write or store client is part of the binding's status (fresh review of the plugin layer,
finding 6): the group reads, but the chain, the facts or ``ctx_store`` write nothing — the status file
says ``bound; write client off: <why>`` (the rules it broke with their expected values) instead of
``bound``, ``access status`` shows it and ``hermes memory status`` is not ok. Real provider over REST
against the fake ctx server, as the P-C tests run it."""

from __future__ import annotations

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_client_status")
st = ah.plugin_module(_PKG, "memory.status")
cli = ah.plugin_module(_PKG, "memory.access_cli")
_nar = ah.plugin_module(_PKG, "memory.narrowing")
Provider = _PKG.CtxCheckpointMemoryProvider

A_K, A_OPS, A_MEMBERS = "t:d111-k", "t:d111-ops", "t:d111-members"
OPS_KEY = "ctx_ops_111_client_status"


@pytest.fixture
def world(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(secret=OPS_KEY, tenant="t", home=A_OPS, allowed=(A_K,), write_scopes=(A_K,), label="ops")
    fake_ctx.add_block(A_K, "Server A rules", "alpha knowledge")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_OPS": OPS_KEY})
    home = tmp_path / "profiles" / "ops"
    home.mkdir(parents=True)
    (home / "config.yaml").write_text("platform_toolsets:\n  discord: [web]\n", encoding="utf-8")
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    _nar.reset_proofs()
    yield fake_ctx, home
    _nar.reset_proofs()


def _provider(home, fields):
    provider = Provider(config={"transport": "rest", "memory": True})
    provider.initialize(
        "s-1",
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields),
    )
    return provider


def _row(home):
    (row,) = [r for r in st.read_access(str(home)) if (r["platform"], r["scope_id"]) == ("discord", "111")]
    return row


def _messages():
    return [{"role": "user" if i % 2 == 0 else "assistant", "content": f"line {i} " + "x" * 200} for i in range(6)]


def test_a_refused_write_client_shows_in_the_status(world, capsys):
    _fake, home = world
    provider = _provider(home, {"key": "CTX_KEY_111_OPS", "read": [A_K], "write": A_K})  # write is not the home
    assert _row(home)["state"] == "bound"
    assert provider.on_pre_compress(_messages()) == ""  # the write client proves itself and is refused
    row = _row(home)
    assert row["state"].startswith("bound; write client off"), row
    assert "E3" in row["state"] and "home scope" in row["rules"]["write client E3"], row
    assert st.access_class(row) == "off"
    status = provider.get_status_config({})
    assert status["ok"] is False and "write client off" in status["access_off"]
    assert cli.run_access(["status"], hermes_home=str(home)) == 0
    assert "write client off" in capsys.readouterr().out


def test_a_refused_store_client_shows_in_the_status(world):
    _fake, home = world
    provider = _provider(home, {"key": "CTX_KEY_111_OPS", "read": [A_K], "write": A_OPS, "store": A_MEMBERS})
    result = provider.handle_tool_call("ctx_store", {"category": "reference", "title": "t", "content": "c"})
    assert '"error"' in result
    row = _row(home)
    assert row["state"].startswith("bound; store client off: the ctx server refused the proof"), row
    assert st.access_class(row) == "off"


def test_a_proven_write_client_leaves_the_status_bound(world):
    _fake, home = world
    provider = _provider(home, {"key": "CTX_KEY_111_OPS", "read": [A_K], "write": A_OPS})
    assert provider.on_pre_compress(_messages(), require_checkpoint=True)
    assert _row(home)["state"] == "bound"
