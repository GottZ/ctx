"""P-C (design 02 §4.2 steps 0, 3-9, §4.6): the provider binds a group, or nothing, from the access
kwargs every ``initialize`` gets (V5) and drops a binding whose group changed under it (V6a). Red on
S1: the provider ignores the access kwargs and connects as 0.19.1 with the profile's key. Real
``CtxCheckpointMemoryProvider`` over REST against the fake ctx server, secrets from the fake
secret scope."""

from __future__ import annotations

import pytest
from fakes import access_host as ah
from fakes.ctx_server import digest

pytestmark = pytest.mark.access_cluster("P-C")

_PKG = ah.load_plugin("ctx_checkpoint_access_pc")
_cfg = ah.plugin_module(_PKG, "memory.config")
Provider = _PKG.CtxCheckpointMemoryProvider

A_K, A_OPS, B_K = "t:d111-k", "t:d111-ops", "t:d222-k"
A_MEMBERS = "t:d111-members"
PROFILE_KEY = "ctx_profile_operator"
OPS_A_KEY = "ctx_ops_a"
MEMBER_KEY = "ctx_member_111"
MEMBER_LABEL = "hermes:discord:111:members"
OPS_FIELDS = {"key": "CTX_KEY_111_OPS", "read": [A_K], "write": A_OPS}
MEMBER_FIELDS = {"key": "CTX_KEY_111_MEMBERS", "tenant": "t", "read": [A_K], "write": A_MEMBERS}


@pytest.fixture
def world(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(secret=PROFILE_KEY, tenant="t", home="t:main", allowed=(A_K, B_K, A_OPS, A_MEMBERS))
    fake_ctx.add_key(secret=OPS_A_KEY, tenant="t", home=A_OPS, allowed=(A_K,), write_scopes=(A_K,))
    fake_ctx.add_key(
        secret=MEMBER_KEY, tenant="t", home=A_MEMBERS, allowed=(A_K,), scope_narrowing="required", label=MEMBER_LABEL
    )
    fake_ctx.add_block(A_K, "Server A rules", "alpha knowledge")
    fake_ctx.add_block(B_K, "Server B secret plans", "bravo knowledge")
    fake_ctx.add_block(A_MEMBERS, "member transcript", "what another member said")
    host = ah.install(
        monkeypatch,
        v8=True,
        secrets={
            "CTX_KEY": PROFILE_KEY,
            "CTX_BASE_URL": fake_ctx.url,
            "CTX_KEY_111_OPS": OPS_A_KEY,
            "CTX_KEY_111_MEMBERS": MEMBER_KEY,
        },
    )
    home = tmp_path / "profiles" / "members"
    home.mkdir(parents=True)
    return fake_ctx, host, home


def _write_settings(home, text):
    (home / "config.yaml").write_text("memory:\n  ctx_checkpoint:\n" + text, encoding="utf-8")


def _provider(home, *, platform="discord", **v5):
    provider = Provider(config={"transport": "rest", "memory": True})
    provider.initialize("s-1", hermes_home=str(home), platform=platform, agent_context="primary", **v5)
    return provider


def test_restricted_profile_group_without_fields_sends_nothing(world):
    fake, _host, home = world
    provider = _provider(
        home, **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True, restricted_profile=True)
    )
    text = provider.prefetch("what are the plans?")
    assert fake.count() == 0, [(r.path, r.action) for r in fake.requests()]
    assert text == "" and provider.get_tool_schemas() == [] and provider.system_prompt_block() == ""


def test_session_in_server_a_never_reads_server_b(world):
    fake, _host, home = world
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    text = provider.prefetch("what are the plans?")
    assert "bravo knowledge" not in text
    assert "alpha knowledge" in text
    assert all(r.read_header == A_K for r in fake.requests() if r.path != "/api/whoami")
    assert {r.key_digest for r in fake.requests()} == {digest(OPS_A_KEY)}


def test_changed_fields_under_a_cached_agent_turn_the_binding_off(world):
    fake, _host, home = world
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    changed = ah.make_access(group="ops", profile="members", restricted=False, fields={**OPS_FIELDS, "read": [B_K]})
    fake.reset_counters()
    with ah.turn(changed):
        text = provider.prefetch("what are the plans?")
    assert text == "" and fake.count() == 0
    with ah.turn(None):
        assert provider.prefetch("what are the plans?") == "", "the trip wire turns the instance off for good"


def test_member_layout_binds_and_recall_never_reads_the_write_scope(world):
    _fake, _host, home = world
    _write_settings(home, "    restricted_allow: [recall]\n")
    fields = {**MEMBER_FIELDS, "recall": True}
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True, fields=fields))
    text = provider.prefetch("rules?")
    assert "alpha knowledge" in text
    assert "what another member said" not in text
    names = [s.get("name") for s in provider.get_tool_schemas()]
    assert "ctx_store" not in names and "ctx_query" in names


def test_swapped_fields_are_off_e3(world):
    fake, _host, home = world
    swapped = {**MEMBER_FIELDS, "read": [A_MEMBERS], "write": A_K, "recall": True}
    _write_settings(home, "    restricted_allow: [recall]\n")
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True, fields=swapped))
    assert fake.count("/api/whoami") >= 1, "the proof asked the server"
    fake.reset_counters()
    assert provider.prefetch("rules?") == "" and fake.count() == 0


def test_restricted_recall_without_restricted_allow_stays_off(world):
    fake, _host, home = world
    fields = {**MEMBER_FIELDS, "recall": True}
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True, fields=fields))
    assert fake.count("/api/whoami", narrowed=True) == 1, "the group is proven"
    fake.reset_counters()
    assert provider.prefetch("rules?") == "" and fake.count() == 0


def test_foreign_key_in_env_with_file_toolset_is_off_e7(world):
    fake, _host, home = world
    _write_settings(home, "    restricted_allow: [recall]\n")
    (home / ".env").write_text("CTX_KEY_111_MEMBERS=x\nCTX_KEY_222_MEMBERS=y\n", encoding="utf-8")
    (home / "config.yaml").write_text(
        "platform_toolsets:\n  discord: [web, file]\nmemory:\n  ctx_checkpoint:\n    restricted_allow: [recall]\n",
        encoding="utf-8",
    )
    fields = {**MEMBER_FIELDS, "recall": True}
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True, fields=fields))
    assert fake.count("/api/whoami") >= 1, "E7 is evaluated with the proof"
    fake.reset_counters()
    assert provider.prefetch("rules?") == "" and fake.count() == 0


def test_invalid_key_name_reads_no_secret_and_sends_nothing(world):
    fake, host, home = world
    bad = {**OPS_FIELDS, "key": "OPENAI_API_KEY"}
    host.secrets.reads.clear()
    _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=bad))
    assert host.secrets.reads["OPENAI_API_KEY"] == 0
    assert fake.count() == 0


def test_reinit_that_fails_validation_reads_nothing_after(world):
    fake, _host, home = world
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    assert "alpha knowledge" in provider.prefetch("plans?")
    provider.initialize(
        "s-2",
        hermes_home=str(home),
        platform="discord",
        **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields={**OPS_FIELDS, "read": ["bad"]}),
    )
    fake.reset_counters()
    assert provider.prefetch("plans?") == "" and fake.count() == 0


def test_profile_without_default_key_is_available_with_ungoverned_local(world, monkeypatch):
    fake, host, home = world
    host.secrets.set_base({"CTX_BASE_URL": fake.url})
    _write_settings(home, "    ungoverned: local\n")
    monkeypatch.setenv("HERMES_HOME", str(home))
    assert Provider(config={"transport": "rest"}).is_available() is True


def test_group_and_server_tags_are_reserved_for_the_plugin():
    tags = _cfg.merge_tags(["server:discord:999", "group:admins", "topic"], "members", "tool")
    assert "topic" in tags
    assert not [t for t in tags if t.startswith(("server:", "group:"))]
