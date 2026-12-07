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
    # A restricted profile carries a saved toolset list for the platform (the core's check R2); E7
    # reads it (``access.e7_inputs``), and without one E7 fails (an unknown list counts as unsafe).
    (home / "config.yaml").write_text(
        "platform_toolsets:\n  discord: [web]\nmemory:\n  ctx_checkpoint:\n    restricted_allow: [recall]\n",
        encoding="utf-8",
    )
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
    _config(home, settings="    restricted_allow: [recall]\n")  # a saved toolset list: only E3 can fail
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True, fields=swapped))
    assert fake.count("/api/whoami") >= 1, "the proof asked the server"
    fake.reset_counters()
    assert provider.prefetch("rules?") == "" and fake.count() == 0


def test_restricted_recall_without_restricted_allow_stays_off(world):
    fake, _host, home = world
    _config(home)  # a saved toolset list, no restricted_allow: the group binds, its recall stays off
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


# -- S2: the negatives of design 02 §7.3 row P-C beyond the S1 tests ----------------------------------
# Same fake ctx server and host surface. ``_acc``/``_nar``/``_prov`` are the plugin copy's modules.

_acc = ah.plugin_module(_PKG, "memory.access")
_nar = ah.plugin_module(_PKG, "memory.narrowing")
_prov = ah.plugin_module(_PKG, "memory.provider")
_cp = ah.plugin_module(_PKG, "memory.checkpoint")
_st = ah.plugin_module(_PKG, "memory.status")
CtxCheckpointError = _PKG.CtxCheckpointError
MEMBER_TOOLSETS = "platform_toolsets:\n  discord: [web]\n"


def _config(home, *, toolsets=MEMBER_TOOLSETS, settings=""):
    (home / "config.yaml").write_text(
        toolsets + "memory:\n  ctx_checkpoint:\n" + (settings or "    {}\n"), encoding="utf-8"
    )


def _messages(n=6, tag="t"):
    return [
        {"role": "user" if i % 2 == 0 else "assistant", "content": f"{tag} line {i:03d} " + tag * 120} for i in range(n)
    ]


def _settle(provider):
    for name in ("_write_thread", "_queue_thread"):
        thread = getattr(provider, name, None)
        if thread is not None:
            thread.join(10.0)


def _stored(fake):
    """(scope, tags, metadata) of every block a store request created, in order."""
    created = []
    for row in fake.requests("/api/store"):
        title = str(row.body.get("title") or "")
        for block in fake.blocks.values():
            if block["title"] == title:
                created.append((block["scope"], tuple(block["tags"]), block["metadata"]))
                break
    return created


def _ctx_reads(host):
    return {name: n for name, n in host.secrets.reads.items() if name.startswith("CTX") and n}


@pytest.fixture
def member_home(world):
    fake, host, home = world
    _config(home, settings="    restricted_allow: [recall]\n")
    return fake, host, home


def _member(home, fields=None, **extra):
    return _provider(
        home,
        **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True, fields=fields or MEMBER_FIELDS),
        **extra,
    )


def test_an_off_session_reaches_ctx_on_no_path_and_reads_no_ctx_secret(world):
    """V6: a restricted profile, its group without fields — every entry point, nothing reaches ctx."""
    fake, host, home = world
    host.secrets.reads.clear()
    provider = _provider(
        home, **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True, restricted_profile=True)
    )
    messages = _messages()
    assert provider.prefetch("plans?") == ""
    provider.queue_prefetch("plans?")
    provider.on_turn_start(1, "plans?")
    provider.sync_turn("q", "a", messages=messages)
    assert provider.on_pre_compress(messages) == ""
    with pytest.raises(CtxCheckpointError, match="no ctx binding for this session"):
        provider.on_pre_compress(messages, require_checkpoint=True)
    provider.on_session_end(messages)
    provider.on_memory_write("add", "memory", "a fact worth keeping")
    for tool in ("ctx_query", "ctx_search", "ctx_get", "ctx_store"):
        result = provider.handle_tool_call(
            tool, {"text": "x", "query": "x", "block_id": "b", "category": "c", "title": "t", "content": "c"}
        )
        assert '"error"' in result
    assert provider.get_tool_schemas() == [] and provider.system_prompt_block() == ""
    _settle(provider)
    assert fake.count() == 0, [(r.path, r.action) for r in fake.requests()]
    assert _ctx_reads(host) == {}


def test_restricted_capture_without_restricted_allow_writes_nothing(member_home):
    fake, _host, home = member_home
    provider = _member(home, {**MEMBER_FIELDS, "capture": True})
    assert provider._active, "the group is bound (its read client)"
    fake.reset_counters()
    messages = _messages()
    assert provider.on_pre_compress(messages) == ""
    with pytest.raises(CtxCheckpointError, match="capture is off for this access group"):
        provider.on_pre_compress(messages, require_checkpoint=True)
    provider.on_memory_write("add", "memory", "a member's fact")
    provider.sync_turn("q", "a", messages=messages)
    provider.on_session_end(messages)
    _settle(provider)
    assert fake.count("/api/store") == 0 and fake.count() == 0


def test_restricted_capture_with_restricted_allow_writes_only_the_group_scope_tagged(member_home, monkeypatch):
    fake, _host, home = member_home
    _config(home, settings="    restricted_allow: [recall, capture]\n")
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    provider = _member(home, {**MEMBER_FIELDS, "capture": True})
    receipt = provider.on_pre_compress(_messages(), require_checkpoint=True)
    assert receipt, "the chain was written"
    stored = _stored(fake)
    assert stored and {scope for scope, _tags, _meta in stored} == {A_MEMBERS}
    assert all({"server:discord:111", "group:members"} <= set(tags) for _scope, tags, _meta in stored)
    stores = fake.requests("/api/store")
    assert {(r.read_header, r.write_header) for r in stores} == {(A_MEMBERS, A_MEMBERS)}
    heads = [meta for _scope, _tags, meta in stored if (meta.get("ctx_plugin") or {}).get("checkpoint_id")]
    access = {"platform": "discord", "scope_id": "111", "group": "members", "profile": "members"}
    assert heads and all(meta["ctx_plugin"].get("access") == access for meta in heads)
    writer_proofs = [r for r in fake.requests("/api/whoami") if r.write_header == A_MEMBERS]
    assert len(writer_proofs) == 1, "the write client proved itself once, before its first write"
    assert provider._chain_writer.rate_limit_write == fake.rate_limit_write, "the chain follows the reported limit"


def test_an_operator_group_stores_into_store_and_its_chain_stays_in_its_home(world, monkeypatch):
    fake, _host, home = world
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    provider = _provider(
        home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields={**OPS_FIELDS, "store": A_K})
    )
    assert "ctx_store" in [s["name"] for s in provider.get_tool_schemas()]
    provider.handle_tool_call(  # the fake answers a store without "success"; what it stored is what counts
        "ctx_store",
        {"category": "reference", "title": "ops note", "content": "c", "tags": ["server:discord:999", "group:x", "t"]},
    )
    assert {(r.read_header, r.write_header) for r in fake.requests("/api/store")} == {(A_K, A_K)}
    note = next(block for block in fake.blocks.values() if block["title"] == "ops note")
    assert note["scope"] == A_K
    assert "server:discord:999" not in note["tags"] and "group:x" not in note["tags"] and "t" in note["tags"]
    assert {"server:discord:111", "group:ops"} <= set(note["tags"])
    before = len(fake.blocks)
    assert provider.on_pre_compress(_messages(tag="o"), require_checkpoint=True)
    chain = [block for block in list(fake.blocks.values())[before:]]
    assert chain and {block["scope"] for block in chain} == {A_OPS}, "the chain goes to the key's home, not store"


def test_a_key_without_the_right_to_write_turns_off_the_write_client_only(world):
    fake, _host, home = world
    fields = {**OPS_FIELDS, "write": A_MEMBERS}  # the ops key reads/writes no A_MEMBERS
    v5 = ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields)
    # Each automatic write proves the write client before its first store: a digest first, a mirror first.
    first_digest = _provider(home, **v5)
    first_digest.on_session_end(_messages(10))
    _settle(first_digest)
    first_mirror = _provider(home, **v5)
    first_mirror.on_memory_write("add", "memory", "a fact")
    _settle(first_mirror)
    assert fake.count("/api/store") == 0
    provider = _provider(home, **v5)
    assert "alpha knowledge" in provider.prefetch("rules?"), "the read client stays"
    with pytest.raises(CtxCheckpointError, match="write client"):
        provider.on_pre_compress(_messages(), require_checkpoint=True)
    fake.reset_counters()
    assert provider.on_pre_compress(_messages()) == ""
    provider.on_memory_write("add", "memory", "a fact")
    _settle(provider)
    assert fake.count("/api/store") == 0 and fake.count("/api/whoami") == 0, "refused once, never asked again"
    assert "alpha knowledge" in provider.prefetch("rules?")


def test_e7_binds_without_a_foreign_key_next_to_file_tools(member_home):
    fake, _host, home = member_home
    (home / ".env").write_text("CTX_KEY_111_MEMBERS=x\n", encoding="utf-8")
    _config(home, toolsets="platform_toolsets:\n  discord: [web, file]\n", settings="    restricted_allow: [recall]\n")
    provider = _member(home, {**MEMBER_FIELDS, "recall": True})
    text = provider.prefetch("rules?")
    assert "alpha knowledge" in text and "what another member said" not in text
    assert {r.key_digest for r in fake.requests()} == {digest(MEMBER_KEY)}


def test_a_fork_built_in_the_turn_of_a_group_writes_into_the_groups_write_scope(world, monkeypatch):
    fake, _host, home = world
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    turn = ah.make_access(group="ops", profile="members", restricted=False, fields=OPS_FIELDS)
    with ah.turn(turn):
        fork = Provider(config={"transport": "rest", "memory": True})
        fork.initialize(
            "fork-1", hermes_home=str(home), platform="subagent", agent_context="subagent", **ah.v5_kwargs()
        )
        assert fork.on_pre_compress(_messages(tag="f"), require_checkpoint=True)
    stored = _stored(fake)
    assert stored and {scope for scope, _tags, _meta in stored} == {A_OPS}
    assert {r.key_digest for r in fake.requests()} == {digest(OPS_A_KEY)}


def test_an_initialize_that_raises_leaves_nothing_bound(world, monkeypatch):
    fake, _host, home = world
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    assert "alpha knowledge" in provider.prefetch("plans?")

    def broken(_home):
        raise OSError("ctx.json unreadable")

    monkeypatch.setattr(provider, "_load_config", broken)
    with pytest.raises(OSError):
        provider.initialize("s-2", hermes_home=str(home), platform="discord", **ah.v5_kwargs())
    fake.reset_counters()
    assert provider.prefetch("plans?") == "" and provider.get_tool_schemas() == []
    assert '"error"' in provider.handle_tool_call("ctx_query", {"text": "plans?"})
    assert fake.count() == 0


def test_availability_without_a_profile_key_needs_the_host_and_ungoverned_off_or_local(world, monkeypatch):
    fake, host, home = world
    host.secrets.set_base({"CTX_BASE_URL": fake.url})
    monkeypatch.setenv("HERMES_HOME", str(home))
    _write_settings(home, "    ungoverned: auto\n")
    assert Provider(config={"transport": "rest"}).is_available() is False
    _write_settings(home, '    ungoverned: "off"\n')
    assert Provider(config={"transport": "rest"}).is_available() is True
    assert Provider(config={"transport": "mcp"}).is_available() is True, "groups run over REST on an MCP profile"
    ah.install(monkeypatch, v8=False, secrets={"CTX_BASE_URL": fake.url})
    assert Provider(config={"transport": "rest"}).is_available() is False, "no access groups on this host"


def test_the_trip_wire_also_runs_at_turn_start_and_in_tool_calls(world):
    fake, _host, home = world
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    same = ah.make_access(group="ops", profile="members", restricted=False, fields=OPS_FIELDS)
    with ah.turn(same):
        provider.on_turn_start(1, "plans?")
        assert "alpha knowledge" in provider.prefetch("plans?"), "the same group and fields keep the binding"
    other = ah.make_access(group="mods", profile="members", restricted=False, fields=OPS_FIELDS)
    fake.reset_counters()
    with ah.turn(other):
        provider.on_turn_start(2, "plans?")
    assert '"error"' in provider.handle_tool_call("ctx_query", {"text": "plans?"})
    assert provider.get_tool_schemas() == [] and provider.system_prompt_block() == ""
    assert fake.count() == 0


def test_a_turn_of_a_governed_group_on_a_profile_connection_turns_it_off(world):
    fake, _host, home = world
    provider = Provider(config={"transport": "rest", "memory": True})
    provider.initialize("cli-1", hermes_home=str(home), platform="cli", agent_context="primary", **ah.v5_kwargs())
    assert "alpha knowledge" in provider.prefetch("plans?"), "a local session on the profile's connection"
    fake.reset_counters()
    with ah.turn(ah.make_access(group="ops", profile="members", restricted=False, fields=OPS_FIELDS)):
        assert provider.prefetch("plans?") == ""
    assert provider.get_tool_schemas() == [] and fake.count() == 0


def test_a_lost_narrowing_turns_the_whole_instance_off(world):
    fake, _host, home = world
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    fake.echo_missing = True
    assert provider.prefetch("plans?") == ""
    fake.echo_missing = False
    fake.reset_counters()
    assert provider.prefetch("plans?") == ""
    provider.on_memory_write("add", "memory", "a fact")
    with pytest.raises(CtxCheckpointError, match="narrowing_lost"):
        provider.on_pre_compress(_messages(), require_checkpoint=True)
    assert '"error"' in provider.handle_tool_call("ctx_search", {"query": "plans"})
    assert provider.get_tool_schemas() == []
    _settle(provider)
    assert fake.count() == 0, "no client of the binding sends anything after one lost its narrowing"


def test_the_build_raises_the_markers_and_a_later_session_without_its_group_is_off(world):
    fake, _host, home = world
    assert _acc.read_markers(str(home)) == _acc.Markers(False, False)
    _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    assert _acc.read_markers(str(home)) == _acc.Markers(restricted_seen=False, governed_seen=True)
    _provider(home, **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True))
    assert _acc.read_markers(str(home)) == _acc.Markers(restricted_seen=True, governed_seen=True)
    fake.reset_counters()
    for platform in ("discord", "cli"):  # rows 6/7: a restricted group ran in this profile
        later = _provider(home, platform=platform, **ah.v5_kwargs())
        assert later.prefetch("plans?") == "" and later.get_tool_schemas() == []
    assert fake.count() == 0


def test_a_restricted_profile_without_a_group_raises_restricted_seen(world):
    _fake, _host, home = world
    _provider(home, platform="cli", **ah.v5_kwargs(restricted_profile=True))
    assert _acc.read_markers(str(home)).restricted_seen is True


def test_without_access_context_the_profile_connection_is_that_of_0_19_1(world, monkeypatch):
    """Guard (green before P-C): a Hermes without the core PR binds the profile's key, unnarrowed."""
    fake, _host, home = world
    ah.install(monkeypatch, v8=False, secrets={"CTX_KEY": PROFILE_KEY, "CTX_BASE_URL": fake.url})
    provider = Provider(config={"transport": "rest", "memory": True})
    provider.initialize("s-1", hermes_home=str(home), platform="discord", agent_context="primary")
    text = provider.prefetch("plans?")
    assert "alpha knowledge" in text and "bravo knowledge" in text
    assert {(r.read_header, r.write_header) for r in fake.requests()} == {(None, None)}
    assert {r.key_digest for r in fake.requests()} == {digest(PROFILE_KEY)}
    assert len(provider.get_tool_schemas()) == 4 and "scope: t:main" in provider.system_prompt_block()


def test_an_unknown_restriction_decides_strictly(world):
    fake, host, home = world
    kwargs = ah.v5_kwargs(scope_id="111", group="ops", fields=OPS_FIELDS, restricted_profile=True)
    kwargs["access_group_restricted"] = "no"  # not a bool: unknown, which counts as restricted
    host.secrets.reads.clear()
    provider = _provider(home, **kwargs)
    assert provider.prefetch("plans?") == "" and fake.count() == 0 and _ctx_reads(host) == {}


def test_a_proof_without_answer_is_asked_again_in_the_background_once_a_minute(world, monkeypatch):
    fake, _host, home = world
    clock = [1000.0]
    monkeypatch.setattr(_PKG, "_monotonic", lambda: clock[0])
    fake.throttle["/api/whoami"] = 4
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    assert not provider._active and provider.prefetch("plans?") == ""
    fake.throttle.clear()
    _nar.reset_proofs()  # the failure the proof store keeps 15 s
    fake.reset_counters()
    provider.queue_prefetch("plans?")
    provider.sync_turn("q", "a", messages=_messages())
    _settle(provider)
    assert fake.count() == 0, "not before a minute"
    clock[0] += _prov.PROOF_RETRY_S + 1
    provider.queue_prefetch("plans?")
    _settle(provider)
    assert provider._active and fake.count("/api/whoami") == 1
    assert "alpha knowledge" in provider.prefetch("plans?")


def test_a_base_url_field_must_name_an_https_url_before_the_key_is_read(world, monkeypatch):
    fake, _host, home = world
    secrets = {"CTX_KEY": PROFILE_KEY, "CTX_BASE_URL": fake.url, "CTX_BASE_URL_A": fake.url}
    secrets["CTX_KEY_111_OPS"] = OPS_A_KEY
    host = ah.install(monkeypatch, v8=True, secrets=secrets)
    fields = {**OPS_FIELDS, "base_url": "CTX_BASE_URL_A"}  # its value is the fake's http:// URL
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields))
    assert provider.prefetch("plans?") == ""
    assert host.secrets.reads["CTX_KEY_111_OPS"] == 0 and host.secrets.reads["CTX_KEY"] == 0
    assert fake.count() == 0


def test_an_unrestricted_group_without_read_and_write_takes_the_keys_own(world):
    fake, _host, home = world
    fields = {"key": "CTX_KEY_111_OPS"}
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields))
    text = provider.prefetch("rules?")
    assert "alpha knowledge" in text and "bravo knowledge" not in text
    assert {r.read_header for r in fake.requests("/api/query")} == {A_K}
    assert provider._group.write == A_OPS and provider._group.read == (A_K,)


def test_the_prompt_block_names_tenant_and_write_scope_and_only_the_offered_tools(member_home):
    _fake, _host, home = member_home
    block = _member(home, {**MEMBER_FIELDS, "recall": True}).system_prompt_block()
    assert "tenant: t" in block and f"write scope: {A_MEMBERS}" in block
    assert "ctx_query" in block and "ctx_store" not in block


def test_a_group_binding_runs_over_rest_on_an_mcp_profile(world):
    fake, _host, home = world
    provider = Provider(config={"transport": "mcp", "memory": True})
    provider.initialize(
        "s-1",
        hermes_home=str(home),
        platform="discord",
        agent_context="primary",
        **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS),
    )
    assert "alpha knowledge" in provider.prefetch("plans?")
    assert provider._entry_key()[0] == "rest"
    assert {r.key_digest for r in fake.requests()} == {digest(OPS_A_KEY)}


def test_the_binding_identity_names_the_group_and_another_group_drops_the_manifest_cache(world):
    _fake, _host, home = world
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    ops = provider._binding_identity()
    assert "ops" in ops and OPS_A_KEY not in repr(ops)
    provider._last_manifest_by_root = {"s-1": "manifest-of-ops"}
    provider.initialize(
        "s-1",
        hermes_home=str(home),
        platform="discord",
        **ah.v5_kwargs(scope_id="111", group="mods", group_restricted=False, fields=OPS_FIELDS),
    )
    assert provider._binding_identity() != ops and provider._last_manifest_by_root == {}


ENTRY_POINTS = {
    "prefetch": lambda p: p.prefetch("plans?"),
    "queue_prefetch": lambda p: p.queue_prefetch("plans?"),
    "sync_turn": lambda p: p.sync_turn("q", "a", messages=_messages(10)),
    "on_pre_compress": lambda p: p.on_pre_compress(_messages(10)),
    "on_session_end": lambda p: p.on_session_end(_messages(10)),
    "on_memory_write": lambda p: p.on_memory_write("add", "memory", "a fact worth keeping"),
    "handle_tool_call": lambda p: p.handle_tool_call("ctx_query", {"text": "plans?"}),
    "get_tool_schemas": lambda p: p.get_tool_schemas(),
    "system_prompt_block": lambda p: p.system_prompt_block(),
    "on_turn_start": lambda p: p.on_turn_start(1, "plans?"),
}


@pytest.mark.parametrize("engine", [False, True], ids=["umbrella", "engine"])
@pytest.mark.parametrize("entry", sorted(ENTRY_POINTS))
def test_each_entry_point_runs_the_trip_wire_itself(world, monkeypatch, entry, engine):
    """Each entry point checks the turn's group on its own: called alone in a turn of another group it
    sends nothing, and the instance is off afterwards (the umbrella and the engine provider alike)."""
    fake, _host, home = world
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    monkeypatch.setattr(_cp, "host_compaction_wait_s", lambda: None)
    v5 = ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS)
    if engine:
        provider = _prov.CtxMemoryProvider()
        provider.initialize("s-1", hermes_home=str(home), platform="discord", agent_context="primary", **v5)
    else:
        provider = _provider(home, **v5)
    provider.on_memory_write("add", "memory", "before the turn")  # proves the write client
    _settle(provider)
    assert fake.count("/api/store") == 1, "bound, with a proven write client"
    fake.reset_counters()
    with ah.turn(ah.make_access(group="mods", profile="members", restricted=False, fields=OPS_FIELDS)):
        result = ENTRY_POINTS[entry](provider)
        _settle(provider)
    assert result in (None, "", []) or '"error"' in str(result)
    assert provider.prefetch("plans?") == "" and provider.get_tool_schemas() == []
    assert fake.count() == 0, [(r.path, r.action) for r in fake.requests()]


def test_a_proof_that_ends_after_a_reinitialize_changes_nothing_of_the_new_binding(world):
    _fake, _host, home = world
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    stale = provider._group
    provider.initialize(
        "s-2",
        hermes_home=str(home),
        platform="discord",
        **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS),
    )
    _fake.keys[OPS_A_KEY].active = False  # the stale proof is refused (401)
    _nar.reset_proofs()
    provider._prove_group(stale)
    assert provider._active and not provider._access_off, "the new binding stands"
    assert provider._client_proven("write", stale.write_client) is False, "a pinned old client writes nothing"


def test_e7_fails_without_a_saved_toolset_list(world):
    fake, _host, home = world
    _write_settings(home, "    restricted_allow: [recall]\n")  # no platform_toolsets: unknown counts as unsafe
    provider = _member(home, {**MEMBER_FIELDS, "recall": True})
    assert fake.count("/api/whoami") >= 1
    fake.reset_counters()
    assert provider.prefetch("rules?") == "" and fake.count() == 0


def test_a_key_of_another_server_or_profile_is_off_e4(member_home):
    fake, _host, home = member_home
    fake.keys[MEMBER_KEY].label = "hermes:discord:222:members"
    provider = _member(home, {**MEMBER_FIELDS, "recall": True})
    fake.reset_counters()
    assert provider.prefetch("rules?") == "" and fake.count() == 0


def test_a_key_of_another_tenant_is_off_e2(member_home):
    fake, host, home = member_home
    fake.add_key(
        secret="ctx_member_u",
        tenant="t",
        home="u:d111-members",
        allowed=("u:d111-k",),
        scope_narrowing="required",
        label=MEMBER_LABEL,
    )
    fake.add_block("u:d111-k", "U rules", "uniform knowledge")
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_MEMBERS": "ctx_member_u"})
    fields = {
        "key": "CTX_KEY_111_MEMBERS",
        "tenant": "u",
        "read": ["u:d111-k"],
        "write": "u:d111-members",
        "recall": True,
    }
    provider = _member(home, fields)
    fake.reset_counters()
    assert provider.prefetch("rules?") == "" and fake.count() == 0


def test_a_write_scope_that_is_not_the_keys_home_is_refused_e3(world, monkeypatch):
    """The ops key may write A_K (its write_scopes), but the chain of a group goes to the key's home
    only: a group whose write scope is another writable scope gets no write client (BP-23)."""
    fake, _host, home = world
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    fields = {**OPS_FIELDS, "read": [A_OPS], "write": A_K}
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields))
    assert provider._active, "the read client is bound"
    with pytest.raises(CtxCheckpointError, match="write client"):
        provider.on_pre_compress(_messages(), require_checkpoint=True)
    assert fake.count("/api/store") == 0


def test_ctx_store_proves_its_store_client_first(world):
    fake, _host, home = world
    fields = {**OPS_FIELDS, "store": A_MEMBERS}  # the ops key cannot write there
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields))
    out = provider.handle_tool_call("ctx_store", {"category": "reference", "title": "t", "content": "c"})
    assert "not available for this access group" in out
    assert fake.count("/api/store") == 0
    assert "ctx_store" not in [s["name"] for s in provider.get_tool_schemas()], "a refused store client is not offered"


def test_the_pointer_block_follows_the_binding(world, monkeypatch):
    fake, _host, home = world
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    fields = {**OPS_FIELDS, "read": [A_K, A_OPS]}  # an unrestricted group that reads its own chain
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=fields))
    receipt = provider.on_pre_compress(_messages(tag="p"), require_checkpoint=True)
    head = receipt.split("`")[1]
    assert head in provider.system_prompt_block()
    other = ah.make_access(group="mods", profile="members", restricted=False, fields=fields)
    fake.reset_counters()
    with ah.turn(other):
        assert provider.system_prompt_block() == ""
    assert fake.count() == 0


def test_a_restricted_group_names_no_pointer_to_a_chain_it_cannot_read(member_home, monkeypatch):
    _fake, _host, home = member_home
    _config(home, settings="    restricted_allow: [recall, capture]\n")
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    provider = _member(home, {**MEMBER_FIELDS, "capture": True, "recall": True})
    receipt = provider.on_pre_compress(_messages(tag="m"), require_checkpoint=True)
    head = receipt.split("`")[1]
    block = provider.system_prompt_block()
    assert block and head not in block


def test_the_client_code_of_a_lost_narrowing_is_named():
    def lost():
        raise _PKG.CtxApiError("lost", status=200, code="narrowing_lost")

    assert "[narrowing_lost]" in _cp._unanswered(lost)


def test_every_binding_records_its_state_without_a_key_value(world, monkeypatch):
    _fake, _host, home = world
    seen = []
    monkeypatch.setattr(_st, "record_access", lambda *args: seen.append(args))
    _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    _provider(home, **ah.v5_kwargs(scope_id="111", group="members", group_restricted=True))
    assert [(a[1], a[2], a[3], a[4]["state"].split(":")[0]) for a in seen] == [
        ("discord", "111", "members", "bound"),
        ("discord", "111", "members", "off"),
    ]
    assert seen[0][4]["key_digest"] == digest(OPS_A_KEY) and seen[0][4]["read"] == [A_K]
    assert OPS_A_KEY not in repr(seen) and MEMBER_KEY not in repr(seen)


def test_a_bound_restricted_group_without_restricted_allow_gets_no_recall(world):
    """Recall needs the group's ``recall`` and, restricted, the profile's ``restricted_allow`` (A02-N2):
    the group is bound (its read tools are offered), its prefetch reads nothing."""
    fake, _host, home = world
    _config(home)  # a saved toolset list, no restricted_allow
    provider = _member(home, {**MEMBER_FIELDS, "recall": True})
    assert "ctx_query" in [s["name"] for s in provider.get_tool_schemas()], "bound"
    fake.reset_counters()
    assert provider.prefetch("rules?") == ""
    provider.queue_prefetch("rules?")
    _settle(provider)
    assert fake.count() == 0


def test_an_idle_timer_of_one_binding_never_digests_through_the_next(world, monkeypatch):
    """The same instance, the same session id, re-initialized for another group (a speaker change in a
    shared thread): the idle digest the first binding armed writes nothing through the second."""
    fake, _host, home = world
    _config(home, settings="    restricted_allow: [recall, capture]\n")
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    provider.sync_turn("q", "a", messages=_messages(12, tag="opsx"))
    timer = provider._idle_timer
    assert timer is not None, "the idle timer is armed"
    members = ah.v5_kwargs(
        scope_id="111", group="members", group_restricted=True, fields={**MEMBER_FIELDS, "capture": True}
    )
    provider.initialize("s-1", hermes_home=str(home), platform="discord", agent_context="primary", **members)
    fake.reset_counters()
    timer.function(*timer.args)  # the timer fires after all
    _settle(provider)
    timer.cancel()
    assert fake.count("/api/store") == 0 and _stored(fake) == []


A_MODS = "t:d111-mods"
MODS_KEY = "ctx_mods_a"


def test_another_group_of_the_same_session_is_named_no_head_of_the_first(world, monkeypatch):
    """Two unrestricted groups that read their own chains, one session: each pointer names only the
    head its own binding wrote (the recorded head is keyed by key, server and group)."""
    fake, host, home = world
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    fake.add_key(secret=MODS_KEY, tenant="t", home=A_MODS, allowed=(A_K,))
    host.secrets.set_base({**host.secrets.var.get(), "CTX_KEY_111_MODS": MODS_KEY})
    ops = _provider(
        home,
        **ah.v5_kwargs(
            scope_id="111", group="ops", group_restricted=False, fields={**OPS_FIELDS, "read": [A_K, A_OPS]}
        ),
    )
    head = ops.on_pre_compress(_messages(tag="o"), require_checkpoint=True).split("`")[1]
    assert head in ops.system_prompt_block()
    mods_fields = {"key": "CTX_KEY_111_MODS", "read": [A_K, A_MODS], "write": A_MODS}
    mods = _provider(home, **ah.v5_kwargs(scope_id="111", group="mods", group_restricted=False, fields=mods_fields))
    assert mods._active and head not in mods.system_prompt_block()


def test_the_receipt_names_a_read_path_only_where_the_group_can_read_its_chain(member_home, monkeypatch):
    _fake, _host, home = member_home
    monkeypatch.setattr(_PKG, "_host_compaction_wait_s", lambda: None, raising=False)
    _config(home, settings="    restricted_allow: [recall, capture]\n")
    member = _member(home, {**MEMBER_FIELDS, "capture": True, "recall": True})
    receipt = member.on_pre_compress(_messages(tag="m"), require_checkpoint=True)
    assert receipt and "ctx_get" not in receipt and "Read:" not in receipt
    ops = _provider(
        home,
        **ah.v5_kwargs(
            scope_id="111", group="ops", group_restricted=False, fields={**OPS_FIELDS, "read": [A_K, A_OPS]}
        ),
    )
    assert "ctx_get" in ops.on_pre_compress(_messages(tag="o"), require_checkpoint=True)


def test_a_turn_of_the_same_group_with_another_restriction_trips(world):
    fake, _host, home = world
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    fake.reset_counters()
    with ah.turn(ah.make_access(group="ops", profile="members", restricted=True, fields=OPS_FIELDS)):
        assert provider.prefetch("plans?") == ""
    assert provider.get_tool_schemas() == [] and fake.count() == 0


def test_the_model_cannot_write_the_plugins_provenance_key(world):
    fake, _host, home = world
    provider = _provider(home, **ah.v5_kwargs(scope_id="111", group="ops", group_restricted=False, fields=OPS_FIELDS))
    forged = {"ctx_plugin": {"access": {"platform": "discord", "scope_id": "222", "group": "admins"}}}
    out = provider.handle_tool_call(
        "ctx_store", {"category": "reference", "title": "t", "content": "c", "metadata": forged}
    )
    assert "reserved_metadata" in out and fake.count("/api/store") == 0
