# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.
"""P3 (ctx-plugin-v2): transcript checkpoint chain head → manifest → parts over REST.

Part A ports the 32 upstream tests of GottZ/ctx ``integrations/hermes/plugin/
ctx_checkpoint/tests`` (test_provider_contract.py: 9, test_contract_negotiation.py: 23,
commit 38fdb74, MPL-2.0). Adaptation: the MCP dispatch fake (``mcp__ctx__search/get/
store``) becomes a REST ``ChainFake`` client (``search``/``get``/``store`` with REST
response shapes); the provider is ours (``CtxMemoryProvider``) with
``auto_compress_extract: false`` so the frame is the pure chain receipt. Since 1.8.0 the
chain follows upstream for ``agent_context`` cron/subagent/flush as well: the fork's
transcript is archived and labelled, never dropped (the write gate covers facts, mirror
and digests only) — under ``compression.checkpoint_required`` a gated chain would have
blocked every fork compaction with no path to success.

Part B: own tests (chain linking over two compactions, part splitting, golden body
format vs distiller ``parse.go``, redaction, budget, rate limit, part cap, gating,
receipt bound, wire payload).
"""

from __future__ import annotations

import importlib
import json
import logging
import re
import sys
import time

import agent.conversation_compression as host_compression
import agent.memory_provider as host_contract
import pytest
from agent.memory_manager import MemoryManager

import ctx_plugin.checkpoint as _MODULE
from ctx_plugin.client import CtxApiError

CtxCheckpointError = _MODULE.CtxCheckpointError
_HOST_FEATURE = "_tool_evidence_for_pre_compress_memory"
CHAIN_CAT = "compaction-checkpoints"


class ChainFake:
    """REST stand-in. ``calls`` = ordered (name, args) like the upstream dispatch log."""

    def __init__(self, base_url="", api_key="", timeout=10.0, synthesis_timeout=90.0, **_kw):
        self.calls: list = []
        self.ids = None  # iterator of ids for store; else counter
        self.counter = 50
        self.search_payload = {"success": True, "results": []}
        self.get_payload = None
        self.store_hook = None  # callable(args) -> None | raise
        self.stateful = False  # upsert by (category,title) + search/get over own blocks
        self.blocks: dict = {}  # title -> {"id", "metadata", ...}

    def whoami(self):
        return {"success": True, "home_scope": "shared", "label": "test-key"}

    def _next_id(self):
        if self.ids is not None:
            return next(self.ids)
        bid = f"019f6000-0000-7000-8000-{self.counter:012d}"
        self.counter += 1
        return bid

    def search(self, text, **k):
        self.calls.append(("search", {"query": text, **k}))
        if self.stateful:
            rows = [
                {"id": b["id"], "title": t, "type": "checkpoint", "untrusted": True}
                for t, b in self.blocks.items()
                if text in t
            ]
            return {"success": True, "results": rows}
        return self.search_payload

    def get_block(self, block_id, **k):
        self.calls.append(("get", {"id": block_id, **k}))
        if self.stateful:
            for t, b in self.blocks.items():
                if b["id"] == block_id:
                    return {"success": True, "block": {"id": block_id, "title": t, "metadata": b["metadata"]}}
            return {"success": False, "error": "not found"}
        return self.get_payload

    def store(self, category, title, content, sensitivity=None, tags=None, **k):
        args = {"category": category, "title": title, "content": content, "sensitivity": sensitivity, "tags": tags, **k}
        self.calls.append(("store", args))
        if self.store_hook is not None:
            self.store_hook(args)
        bid = self.blocks[title]["id"] if self.stateful and title in self.blocks else self._next_id()
        if self.stateful:
            self.blocks[title] = {"id": bid, "metadata": k.get("metadata") or {}}
        return {"success": True, "block": {"id": bid, "created_at": "t", "updated_at": "t"}}

    def query(self, text, **k):
        return {"success": True, "sources": []}


@pytest.fixture
def factory(monkeypatch, tmp_path):
    import ctx_plugin.provider as provider_mod

    monkeypatch.setattr(provider_mod, "CtxClient", ChainFake)
    monkeypatch.setenv("CTX_KEY", "test-key-not-real")
    monkeypatch.setenv("CTX_BASE_URL", "http://ctx.invalid")
    made = []

    def _make(session_id="session-a", config=None, **init_kwargs):
        from ctx_plugin.provider import CtxMemoryProvider

        cfg = {"auto_compress_extract": False}
        cfg.update(config or {})
        home = tmp_path / "profiles" / f"p{len(made)}"
        home.mkdir(parents=True, exist_ok=True)
        (home / "ctx.json").write_text(json.dumps(cfg), encoding="utf-8")
        p = CtxMemoryProvider()
        p.initialize(session_id, hermes_home=str(home), **init_kwargs)
        assert p._active
        made.append(p)
        return p, p._client

    yield _make
    for p in made:
        p.shutdown()


def _names(calls):
    return [n for n, _ in calls]


def _stores(calls):
    return [a for n, a in calls if n == "store"]


# =============================================================================
# Part A — port of upstream test_provider_contract.py (9)
# =============================================================================


def test_provider_publishes_versioned_stable_head_with_bounded_frame(factory):
    source_id = "019f6000-0000-7000-8000-000000000041"
    manifest_id = "019f6000-0000-7000-8000-000000000042"
    head_id = "019f6000-0000-7000-8000-000000000043"
    provider, c = factory("root/session-a", platform="cli")
    c.ids = iter([source_id, manifest_id, head_id])

    frame = provider.on_pre_compress([{"role": "user", "content": "durable source decision"}])

    assert provider.pre_compress_checkpoint_api_version == 2
    assert _names(c.calls) == ["search", "search", "search", "store", "store", "store"]
    # "/" is sanitized away, so the title carries a hash of the full root id (0.6.1); with
    # no head under it yet, the title is searched once more without the head tag (#289), then
    # the 0.6.0 title once for a chain to continue.
    assert c.calls[0][1]["query"] == "Compaction checkpoint head root_session-a-a0af5788"
    assert c.calls[0][1]["tags"] == ["checkpoint-head"]
    assert c.calls[1][1]["query"] == "Compaction checkpoint head root_session-a-a0af5788"
    assert "tags" not in c.calls[1][1]
    assert c.calls[2][1]["query"] == "Compaction checkpoint head root_session-a"
    assert c.calls[5][1]["title"] == "Compaction checkpoint head root_session-a-a0af5788"
    assert manifest_id in c.calls[5][1]["content"]
    assert source_id in c.calls[4][1]["content"]
    assert head_id in frame and manifest_id in frame
    assert source_id not in frame
    assert len(frame) < 1_000


def test_provider_frame_stays_bounded_when_transcript_spans_many_source_blocks(factory):
    provider, c = factory("session-a", config={"checkpoint_chunk_chars": 1_000}, platform="cli")

    frame = provider.on_pre_compress([{"role": "user", "content": "durable " + "x" * 12_000}])

    assert len(c.calls) > 7
    # The calls between the head searches (tagged, then without the tag for a new root, #289) and
    # manifest + head are the parts, in transcript order: the manifest lists one id per part (a
    # part names no position since 0.15.0, #344).
    source_parts = [call[1] for call in c.calls[2:-2]]
    assert all(a["title"].startswith("Compaction source part ") for a in source_parts)
    assert len(source_parts) == len(c.calls[-2][1]["metadata"]["source_block_ids"])
    assert len(frame) < 1_000
    assert "ctx source blocks:" not in frame


def test_provider_upserts_same_head_title_for_new_transcript_digest(factory):
    provider, c = factory("session-a", platform="cli")
    c.ids = iter(
        [
            "019f6000-0000-7000-8000-000000000061",
            "019f6000-0000-7000-8000-000000000062",
            "019f6000-0000-7000-8000-000000000063",
            "019f6000-0000-7000-8000-000000000064",
            "019f6000-0000-7000-8000-000000000065",
            "019f6000-0000-7000-8000-000000000063",
        ]
    )

    first = provider.on_pre_compress([{"role": "user", "content": "first durable decision"}])
    second = provider.on_pre_compress([{"role": "user", "content": "second corrected decision"}])

    # Each run: tagged head search, the one without the tag (#289), part, manifest, head.
    assert c.calls[4][1]["title"] == c.calls[9][1]["title"]
    assert c.calls[3][1]["title"] != c.calls[8][1]["title"]
    assert "019f6000-0000-7000-8000-000000000062" in first
    assert "019f6000-0000-7000-8000-000000000065" in second
    assert "019f6000-0000-7000-8000-000000000065" in c.calls[9][1]["content"]


def test_memory_manager_accepts_provider_as_required_checkpoint_api_v2(factory):
    provider, c = factory("session-a", platform="cli")
    c.ids = iter(
        [
            "019f6000-0000-7000-8000-000000000071",
            "019f6000-0000-7000-8000-000000000072",
            "019f6000-0000-7000-8000-000000000073",
        ]
    )
    manager = MemoryManager()
    manager.add_provider(provider)

    assert manager.supports_pre_compress_checkpoint(1) is True
    frame = manager.on_pre_compress(
        [{"role": "user", "content": "manager integration evidence"}], require_checkpoint=True, checkpoint_api_version=2
    )

    assert "019f6000-0000-7000-8000-000000000073" in frame


def test_literal_prior_context_user_quote_is_preserved_as_source_evidence(factory):
    provider, c = factory("session-a", platform="cli")
    provider.on_pre_compress(
        [
            {
                "role": "user",
                "content": (
                    "[PRIOR CONTEXT — for reference only; not a new message] "
                    "is a literal marker I want to discuss, not a Hermes envelope"
                ),
            }
        ]
    )
    assert "literal marker I want to discuss" in c.calls[2][1]["content"]  # after both head searches


def test_provider_links_new_manifest_to_previous_head_manifest_before_head_update(factory):
    previous_head_id = "019f6000-0000-7000-8000-000000000091"
    previous_manifest_id = "019f6000-0000-7000-8000-000000000092"
    provider, c = factory("session-a", platform="cli")
    c.ids = iter(["019f6000-0000-7000-8000-000000000093", "019f6000-0000-7000-8000-000000000094", previous_head_id])
    c.search_payload = {
        "success": True,
        "results": [{"id": previous_head_id, "title": "Compaction checkpoint head session-a", "type": "checkpoint"}],
    }
    c.get_payload = {
        "success": True,
        "block": {"id": previous_head_id, "metadata": {"latest_manifest_id": previous_manifest_id}},
    }

    provider.on_pre_compress([{"role": "user", "content": "new durable child checkpoint"}])

    assert _names(c.calls) == ["search", "get", "store", "store", "store"]
    manifest_args = c.calls[3][1]
    assert manifest_args["metadata"]["parent_manifest_id"] == previous_manifest_id
    assert previous_manifest_id in manifest_args["content"]
    assert "019f6000-0000-7000-8000-000000000094" in c.calls[4][1]["content"]


def _store_metadata_for(factory, **initialize_kwargs):
    provider, c = factory("session-fork", **initialize_kwargs)
    provider.on_pre_compress([{"role": "user", "content": "fork evidence worth archiving"}])
    return [a["metadata"] for a in _stores(c.calls)]


def test_subagent_fork_checkpoint_is_labelled_in_every_block_metadata(factory):
    # 1.8.0: like upstream, a fork's transcript is archived and labelled, never dropped —
    # under compression.checkpoint_required a gated chain would block the fork's compaction.
    metadata = _store_metadata_for(factory, platform="cli", agent_context="subagent")
    assert len(metadata) == 3 and all(m["agent_context"] == "subagent" for m in metadata)
    metadata = _store_metadata_for(factory, platform="cli", agent_context="primary")
    assert len(metadata) == 3 and all(m["agent_context"] == "primary" for m in metadata)


def test_missing_agent_context_stays_empty_instead_of_claiming_primary(factory):
    metadata = _store_metadata_for(factory, platform="cli")
    assert len(metadata) == 3
    assert all(entry["agent_context"] == "" for entry in metadata)
    assert all(entry["platform"] == "cli" for entry in metadata)


def test_agent_context_and_platform_are_independent_metadata_keys(factory):
    metadata = _store_metadata_for(factory, platform="telegram", agent_context="primary")
    assert all(entry["platform"] == "telegram" for entry in metadata)
    assert all(entry["agent_context"] == "primary" for entry in metadata)
    metadata = _store_metadata_for(factory, platform="telegram", agent_context="cron")
    assert all(entry["platform"] == "telegram" for entry in metadata)
    assert all(entry["agent_context"] == "cron" for entry in metadata)


# =============================================================================
# Part A — port of upstream test_contract_negotiation.py (23)
# =============================================================================


def _provider(factory):
    p, c = factory("session-negotiation", platform="cli")
    return p, c


def _simulate_v3_host(monkeypatch, *, with_feature=True):
    monkeypatch.setattr(host_contract, "PRE_COMPRESS_CHECKPOINT_API_VERSION", 3)
    if with_feature:
        monkeypatch.setattr(host_compression, _HOST_FEATURE, lambda messages: [], raising=False)
    elif hasattr(host_compression, _HOST_FEATURE):
        monkeypatch.delattr(host_compression, _HOST_FEATURE)


def _tool_evidence_warnings(caplog):
    return [r for r in caplog.records if r.levelno == logging.WARNING and "tool_evidence" in r.getMessage()]


def test_fork_host_is_a_pure_v2_host():
    assert host_contract.PRE_COMPRESS_CHECKPOINT_API_VERSION == 2
    assert not hasattr(host_compression, _HOST_FEATURE)


def test_host_read_path_int_getattr_on_instance_negotiates_2_against_fork_host(factory):
    provider, _ = _provider(factory)
    from ctx_plugin.provider import CtxMemoryProvider

    assert int(getattr(provider, "pre_compress_checkpoint_api_version", 1)) == 2
    assert isinstance(provider.pre_compress_checkpoint_api_version, int)
    assert isinstance(CtxMemoryProvider.__dict__["pre_compress_checkpoint_api_version"], property)
    assert _MODULE._probe_host_checkpoint_api() == 2
    assert _MODULE.PLUGIN_CHECKPOINT_API_MAX == 2
    assert _MODULE.HOST_V3_FEATURE == _HOST_FEATURE


def test_probe_reports_3_on_simulated_v3_host_but_plugin_declares_its_own_max(factory, monkeypatch):
    _simulate_v3_host(monkeypatch)
    provider, _ = _provider(factory)
    assert _MODULE._probe_host_checkpoint_api() == 3
    assert _MODULE.PLUGIN_CHECKPOINT_API_MAX == 2
    assert int(getattr(provider, "pre_compress_checkpoint_api_version", 1)) == 2


def test_negotiation_flips_to_3_once_plugin_max_is_raised(factory, monkeypatch):
    _simulate_v3_host(monkeypatch)
    monkeypatch.setattr(_MODULE, "PLUGIN_CHECKPOINT_API_MAX", 3)
    provider, _ = _provider(factory)
    assert _MODULE._probe_host_checkpoint_api() == 3
    assert int(getattr(provider, "pre_compress_checkpoint_api_version", 1)) == 3


def test_raised_plugin_max_alone_does_not_exceed_a_v2_host(factory, monkeypatch):
    monkeypatch.setattr(_MODULE, "PLUGIN_CHECKPOINT_API_MAX", 3)
    provider, _ = _provider(factory)
    assert _MODULE._probe_host_checkpoint_api() == 2
    assert int(getattr(provider, "pre_compress_checkpoint_api_version", 1)) == 2


def test_v3_constant_without_host_feature_probes_2(monkeypatch):
    _simulate_v3_host(monkeypatch, with_feature=False)
    assert _MODULE._probe_host_checkpoint_api() == 2


def test_v3_feature_present_but_not_callable_probes_2(monkeypatch):
    monkeypatch.setattr(host_contract, "PRE_COMPRESS_CHECKPOINT_API_VERSION", 3)
    monkeypatch.setattr(host_compression, _HOST_FEATURE, "not-callable", raising=False)
    assert _MODULE._probe_host_checkpoint_api() == 2


def test_v1_host_probes_1_but_plugin_still_declares_2(factory, monkeypatch):
    monkeypatch.setattr(host_contract, "PRE_COMPRESS_CHECKPOINT_API_VERSION", 1)
    provider, _ = _provider(factory)
    assert _MODULE._probe_host_checkpoint_api() == 1
    assert int(getattr(provider, "pre_compress_checkpoint_api_version", 1)) == 2


def test_probe_falls_back_to_2_when_host_module_entry_is_none(factory, monkeypatch):
    provider, _ = _provider(factory)
    monkeypatch.setitem(sys.modules, "agent.memory_provider", None)
    assert _MODULE._probe_host_checkpoint_api() == 2
    assert int(getattr(provider, "pre_compress_checkpoint_api_version", 1)) == 2


def test_probe_falls_back_to_2_when_host_module_name_does_not_exist(monkeypatch):
    monkeypatch.setattr(_MODULE, "_HOST_CONTRACT_MODULE", "agent.ctx_checkpoint_does_not_exist")
    assert _MODULE._probe_host_checkpoint_api() == 2


def test_probe_falls_back_to_2_when_feature_module_is_missing_on_v3_host(monkeypatch):
    monkeypatch.setattr(host_contract, "PRE_COMPRESS_CHECKPOINT_API_VERSION", 3)
    monkeypatch.setattr(_MODULE, "_HOST_FEATURE_MODULE", "agent.ctx_checkpoint_does_not_exist")
    assert _MODULE._probe_host_checkpoint_api() == 2


@pytest.mark.parametrize("bad_value", ["3", 3.0, None, True, [3]])
def test_probe_falls_back_to_2_on_non_int_constant(monkeypatch, bad_value):
    monkeypatch.setattr(host_contract, "PRE_COMPRESS_CHECKPOINT_API_VERSION", bad_value)
    assert _MODULE._probe_host_checkpoint_api() == 2


def test_probe_falls_back_to_2_when_constant_is_missing(monkeypatch):
    monkeypatch.delattr(host_contract, "PRE_COMPRESS_CHECKPOINT_API_VERSION")
    assert _MODULE._probe_host_checkpoint_api() == 2


def test_probe_swallows_exception_raised_during_import(factory, monkeypatch):
    provider, _ = _provider(factory)

    class _Exploding:
        @staticmethod
        def find_spec(name, path=None, target=None):
            if name == "agent.memory_provider":
                raise RuntimeError("simulated import failure")
            return None

    monkeypatch.delitem(sys.modules, "agent.memory_provider")
    monkeypatch.setattr(sys, "meta_path", [_Exploding(), *sys.meta_path])
    with pytest.raises(RuntimeError):
        importlib.import_module("agent.memory_provider")
    assert _MODULE._probe_host_checkpoint_api() == 2
    assert int(getattr(provider, "pre_compress_checkpoint_api_version", 1)) == 2


def test_tool_evidence_kwarg_is_accepted_and_labelled_received_unrendered(factory, caplog):
    provider, c = _provider(factory)
    evidence = [{"ordinal": 3, "tool": "read_file", "summary": "read README.md"}]
    with caplog.at_level(logging.WARNING):
        frame = provider.on_pre_compress(
            [{"role": "user", "content": "evidence with a tool index"}],
            tool_evidence=evidence,
            future_keyword="ignored",
        )
    stores = _stores(c.calls)
    assert len(stores) == 3
    assert all(a["metadata"]["tool_index_status"] == "received-unrendered" for a in stores)
    assert "read README.md" not in stores[0]["content"]
    assert len(frame) < 1_000


def test_tool_evidence_warning_fires_once_per_instance(factory, caplog):
    provider, c = _provider(factory)
    with caplog.at_level(logging.WARNING):
        provider.on_pre_compress([{"role": "user", "content": "first"}], tool_evidence=[{"ordinal": 1}])
        provider.on_pre_compress([{"role": "user", "content": "second"}], tool_evidence=[])
    assert len(_tool_evidence_warnings(caplog)) == 1
    assert all(a["metadata"]["tool_index_status"] == "received-unrendered" for a in _stores(c.calls))
    other, _ = _provider(factory)
    with caplog.at_level(logging.WARNING):
        other.on_pre_compress([{"role": "user", "content": "third"}], tool_evidence=[{"ordinal": 2}])
    assert len(_tool_evidence_warnings(caplog)) == 2


def test_without_tool_evidence_status_is_absent_and_silent(factory, caplog):
    provider, c = _provider(factory)
    with caplog.at_level(logging.WARNING):
        provider.on_pre_compress([{"role": "user", "content": "plain prose"}])
    stores = _stores(c.calls)
    assert len(stores) == 3
    assert all(a["metadata"]["tool_index_status"] == "absent" for a in stores)
    assert _tool_evidence_warnings(caplog) == []


def test_metadata_carries_negotiated_contract_on_part_manifest_and_head(factory):
    provider, c = _provider(factory)
    provider.on_pre_compress([{"role": "user", "content": "negotiated contract"}])
    part, manifest, head = _stores(c.calls)
    assert part["title"].startswith("Compaction source part ")
    assert manifest["title"].endswith("manifest")
    assert head["title"] == "Compaction checkpoint head session-negotiation"
    for args in (part, manifest, head):
        md = args["metadata"]
        assert md["host_checkpoint_api"] == 2 and md["checkpoint_api_version"] == 2
        assert md["tool_index_status"] == "absent" and md["checkpoint_api_version"] != 1
    assert "- Checkpoint API version: 2\n" in head["content"]
    assert "Checkpoint API version: 1" not in head["content"]


def test_head_reflects_negotiated_3_on_v3_host_with_raised_plugin_max(factory, monkeypatch):
    _simulate_v3_host(monkeypatch)
    monkeypatch.setattr(_MODULE, "PLUGIN_CHECKPOINT_API_MAX", 3)
    provider, c = _provider(factory)
    provider.on_pre_compress([{"role": "user", "content": "v3 negotiated"}])
    part, manifest, head = _stores(c.calls)
    for args in (part, manifest, head):
        assert args["metadata"]["host_checkpoint_api"] == 3
        assert args["metadata"]["checkpoint_api_version"] == 3
    assert "- Checkpoint API version: 3\n" in head["content"]


# =============================================================================
# Part B — own tests
# =============================================================================

UUID = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
# go/internal/distillsource/ctxcheckpoint/parse.go header (### Message <digits> — user|assistant)
PARSE_GO_HEADER = re.compile(r"^### Message (\d+) — (user|assistant)$", re.M)


def test_two_compactions_one_head_two_linked_manifests(factory):
    """Server-side lookup (stateful fake): 1 head upserted, manifest 2 → manifest 1."""
    p, c = factory("sess-chain", platform="cli", agent_context="primary")
    c.stateful = True
    p.on_pre_compress([{"role": "user", "content": "erste Kompaktierung"}])
    p._last_manifest_by_root.clear()  # force the server path for compaction 2
    p.on_pre_compress([{"role": "user", "content": "zweite Kompaktierung"}])
    stores = _stores(c.calls)
    heads = [a for a in stores if a["title"].startswith("Compaction checkpoint head")]
    manifests = [a for a in stores if a["title"].endswith(" manifest")]
    assert len({h["title"] for h in heads}) == 1 and len(heads) == 2
    assert len(c.blocks) == 1 + 2 + 2  # one head block, 2 manifests, 2 parts
    m1_id = c.blocks[manifests[0]["title"]]["id"]
    m2_id = c.blocks[manifests[1]["title"]]["id"]
    assert manifests[0]["metadata"]["parent_manifest_id"] is None
    assert manifests[1]["metadata"]["parent_manifest_id"] == m1_id
    assert f"- Parent manifest: `{m1_id}`" in manifests[1]["content"]
    head_md = c.blocks[heads[0]["title"]]["metadata"]
    assert head_md["latest_manifest_id"] == m2_id
    assert _names(c.calls).count("get") == 1
    for a in stores:
        assert a["type"] == "checkpoint" and a["category"] == CHAIN_CAT and a["sensitivity"] == "personal"
        assert "provenance" not in a["metadata"]
        assert a["metadata"]["ctx_plugin"]["writer"] == "ctx_checkpoint"
        # Manifest and head name the root; a part names no conversation (0.15.0, #344).
        if a["title"].startswith(_MODULE.PART_TITLE_PREFIX + " "):
            assert "root_session_id" not in a["metadata"]
        else:
            assert a["metadata"]["root_session_id"] == "sess-chain"
        assert "source:hermes" in a["tags"] and "hook:checkpoint" in a["tags"]
        assert "parent_id" not in a, "chain lives in metadata (FK CASCADE on parent_id)"


def test_cache_links_chain_when_server_search_misses(factory, caplog):
    p, c = factory("sess-cache", agent_context="primary")
    p.on_pre_compress([{"role": "user", "content": "eins"}])
    p.on_pre_compress([{"role": "user", "content": "zwei"}])
    manifests = [a for a in _stores(c.calls) if a["title"].endswith(" manifest")]
    first_manifest_id = "019f6000-0000-7000-8000-000000000051"
    assert manifests[1]["metadata"]["parent_manifest_id"] == first_manifest_id


def test_session_switch_keeps_root_unless_reset(factory):
    p, c = factory("root-1", agent_context="primary")
    p.on_session_switch("child-2", parent_session_id="root-1")
    p.on_pre_compress([{"role": "user", "content": "nach kompaktierung"}])
    head = _stores(c.calls)[-1]
    assert head["title"] == "Compaction checkpoint head root-1"
    assert head["metadata"]["active_session_id"] == "child-2"
    p.on_session_switch("fresh-3", reset=True)
    p.on_pre_compress([{"role": "user", "content": "neue session"}])
    assert _stores(c.calls)[-1]["title"] == "Compaction checkpoint head fresh-3"


def test_part_splitting_at_message_boundaries_and_40k_cap(factory):
    p, c = factory("sess-split", config={"checkpoint_chunk_chars": 99_999}, agent_context="primary")
    msgs = [
        {"role": "user" if i % 2 == 0 else "assistant", "content": f"Nachricht {i}: " + "w" * 9_000} for i in range(12)
    ]
    p.on_pre_compress(msgs)
    parts = [a for a in _stores(c.calls) if " part " in a["title"]]
    assert len(parts) >= 3
    n = len(parts)
    rendered = _MODULE.render_direct_evidence(msgs)
    bodies = []
    for a in parts:
        # The position is the manifest's (source_block_ids below), not the part's (0.15.0, #344).
        assert a["title"].startswith(_MODULE.PART_TITLE_PREFIX + " ")
        body = a["content"].split("## Direct transcript\n\n", 1)[1]
        assert len(body) <= _MODULE.MAX_CHUNK_CHARS
        assert body.startswith("### Message "), "split must land on a message boundary"
        assert "part" not in a["metadata"] and "parts" not in a["metadata"]
        bodies.append(body)
    assert len({a["title"] for a in parts}) == n
    # lossless: concatenated parts == rendered transcript (modulo the boundary whitespace)
    assert re.sub(r"\s+", "", "".join(bodies)) == re.sub(r"\s+", "", rendered)
    manifest = _stores(c.calls)[-2]
    assert manifest["metadata"]["source_block_ids"] == [f"019f6000-0000-7000-8000-{50 + i:012d}" for i in range(n)]


def test_hard_cut_when_single_message_exceeds_chunk():
    chunks = _MODULE.split_chunks("### Message 1 — user\n\n" + "z" * 5_000, 1_000)
    assert len(chunks) == 6 and all(len(ch) <= 1_000 for ch in chunks)
    assert _MODULE.clamp_chunk_chars(10) == 1_000 and _MODULE.clamp_chunk_chars(10**6) == 40_000


def test_forced_cuts_keep_every_character():
    # 0.6.1: a hard cut that lands next to a space used to strip it; the parts must
    # concatenate back to the exact transcript, at the byte limit and at the char limit.
    head = "### Message 1 — user\n\n"
    unit = "漢" * 9 + " "  # 28 UTF-8 bytes, 10 characters, ends in a space
    text = head + unit * 3_000
    budget = len(head.encode("utf-8")) + 28 * 1_000  # first byte cut lands right after a space
    chunks = _MODULE.split_chunks(text, 40_000, budget)
    assert len(chunks) > 1 and "".join(chunks) == text
    assert all(len(ch.encode("utf-8")) <= budget for ch in chunks)

    ascii_text = head + ("a" * 9 + " ") * 500
    chunks = _MODULE.split_chunks(ascii_text, 1_000, _MODULE.CTX_CONTENT_MAX_BYTES)
    assert len(chunks) > 1 and "".join(chunks) == ascii_text


def test_golden_part_format_matches_distiller_parser(factory):
    p, c = factory("sess-golden", agent_context="primary")
    p.on_pre_compress(
        [
            {"role": "user", "content": "Frage A"},
            {"role": "tool", "content": "TOOLROW-MARKER must not appear"},
            {"role": "assistant", "content": "Antwort B"},
            {"role": "system", "content": "SYSPROMPT-MARKER"},
            {"role": "assistant", "content": [{"type": "text", "text": "Liste C"}]},
        ]
    )
    part = _stores(c.calls)[0]
    assert re.fullmatch(r"Compaction source part [0-9a-f]{32}", part["title"])
    headers = PARSE_GO_HEADER.findall(part["content"])
    assert headers == [("1", "user"), ("3", "assistant"), ("5", "assistant")]
    assert "TOOLROW-MARKER" not in part["content"] and "SYSPROMPT-MARKER" not in part["content"]
    assert part["content"].startswith("# Compaction source evidence\n\nThis is deterministic, redacted source evidence")
    # The header is the same for every part and names no conversation (0.15.0, #344); the
    # distiller cuts it at the marker (go/internal/distillsource/ctxcheckpoint/parse.go).
    assert part["content"].startswith(_MODULE.part_header())
    assert part["content"].count("## Direct transcript\n\n") == 1
    assert "sess-golden" not in part["content"]
    assert "manifest names the root session, the active session and the transcript SHA-256.\n\n" in part["content"]
    assert "## Direct transcript\n\n### Message 1 — user\n\nFrage A\n" in part["content"]


def test_synthetic_handoffs_and_summaries_excluded(factory):
    p, c = factory("sess-synth", agent_context="primary")
    p.on_pre_compress(
        [
            {"role": "user", "content": "summary carrier", "_compressed_summary": True},
            {"role": "assistant", "content": "[CONTEXT COMPACTION — REFERENCE ONLY] old summary"},
            {"role": "assistant", "content": "<memory-context>recall</memory-context>"},
            {"role": "user", "content": "echte Nachricht"},
        ]
    )
    body = _stores(c.calls)[0]["content"]
    assert "summary carrier" not in body and "old summary" not in body and "recall" not in body
    assert "### Message 4 — user\n\nechte Nachricht" in body


SECRETS = [
    "api_key=AbCdEf0123456789xyzSECRET",
    "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig1234567890",
    "password: hunter2-very-secret",
    "sk-proj-Abcdefghijklmnopqrstuvwxyz0123456789ABCD",
]


def test_redaction_host_and_upstream_rules(factory):
    p, c = factory("sess-redact", agent_context="primary")
    p.on_pre_compress([{"role": "user", "content": "Bitte merken:\n" + "\n".join(SECRETS)}])
    body = _stores(c.calls)[0]["content"]
    for leaked in (
        "AbCdEf0123456789xyzSECRET",
        "eyJhbGciOiJIUzI1NiJ9.payload",
        "hunter2-very-secret",
        "sk-proj-Abcdefghijklmnopqrstuvwxyz0123456789ABCD",
    ):
        assert leaked not in body
    assert "Bitte merken" in body


def test_redaction_failure_fails_closed(factory, monkeypatch):
    def boom(text):
        raise RuntimeError("redactor down")

    monkeypatch.setattr(_MODULE, "_host_redact", boom)
    p, c = factory("sess-redfail", agent_context="primary")
    assert p.on_pre_compress([{"role": "user", "content": "secret-ish"}]) == ""  # best effort: no raise
    assert _stores(c.calls) == []
    with pytest.raises(CtxCheckpointError):
        p.on_pre_compress([{"role": "user", "content": "secret-ish"}], require_checkpoint=True)
    assert _stores(c.calls) == []


def test_budget_exceeded_stops_before_head(factory, caplog):
    p, c = factory("sess-budget", config={"checkpoint_chunk_chars": 1_000}, agent_context="primary")
    p._config["checkpoint_budget_s"] = 0.25
    c.store_hook = lambda args: time.sleep(0.1)
    with pytest.raises(CtxCheckpointError, match="budget"):
        p.on_pre_compress([{"role": "user", "content": "x" * 6_000}], require_checkpoint=True)
    titles = [a["title"] for a in _stores(c.calls)]
    assert titles and not any(t.startswith("Compaction checkpoint head") for t in titles)
    assert not any(t.endswith(" manifest") for t in titles)
    # best effort: same failure is a WARNING, compaction continues, no exception
    c.calls.clear()
    with caplog.at_level(logging.WARNING, logger="ctx_plugin.provider"):
        assert p.on_pre_compress([{"role": "user", "content": "y" * 6_000}]) == ""
    assert any("chain failed" in r.getMessage() and "budget" in r.getMessage() for r in caplog.records)


def test_budget_shared_with_required_facts(factory):
    p, c = factory("sess-budget2", config={"auto_compress_extract": True}, agent_context="primary")
    p._config["checkpoint_budget_s"] = 0.0
    with pytest.raises(CtxCheckpointError):
        p.on_pre_compress(
            [{"role": "user", "content": "Der Proxy auf INFRA-WWW terminiert TLS fuer alle Dienste mit Traefik."}],
            require_checkpoint=True,
        )
    assert _stores(c.calls) == []


def _rate_limited_store(fail_times):
    state = {"n": 0}

    def hook(args):
        if state["n"] < fail_times:
            state["n"] += 1
            raise CtxApiError("HTTP 429 [rate_limit]: max 100 writes", status=429, code="rate_limit")

    return hook


class _FakeClock:
    """The chain writer's monotonic and sleep seams on one fake clock."""

    def __init__(self):
        self.now = 5_000.0
        self.slept = []

    def monotonic(self):
        return self.now

    def sleep(self, seconds):
        self.slept.append(seconds)
        self.now += seconds


def _on_fake_clock(p):
    clock = _FakeClock()
    p._chain().sleep = clock.sleep
    p._chain().monotonic = clock.monotonic
    p._now = clock.monotonic
    return clock


def test_rate_limit_waits_for_the_window_and_completes(factory):
    p, c = factory("sess-rl", agent_context="primary")
    p._config["checkpoint_budget_s"] = 120.0
    clock = _on_fake_clock(p)
    c.store_hook = _rate_limited_store(1)
    frame = p.on_pre_compress([{"role": "user", "content": "rate limited write"}], require_checkpoint=True)
    # Nothing of its own in the window: a slot is free once the whole window has passed.
    assert clock.slept == [_MODULE.RATE_WINDOW_S + _MODULE.RATE_WINDOW_MARGIN_S]
    assert "ctx checkpoint head:" in frame
    assert len([a for a in _stores(c.calls)]) == 3 + 1  # one refused attempt + 3 stored


def test_rate_limit_persistent_fails_without_head(factory, caplog):
    p, c = factory("sess-rl2", agent_context="primary")
    p._config["checkpoint_budget_s"] = 600.0
    clock = _on_fake_clock(p)
    c.store_hook = _rate_limited_store(99)
    with pytest.raises(CtxCheckpointError, match=r"rate-limited.*refused twice in a row"):
        p.on_pre_compress([{"role": "user", "content": "rate limited write"}], require_checkpoint=True)
    # One wait, then the second refusal in a row ends it (a third would open Hermes' breaker).
    assert len(clock.slept) == 1
    assert len(_stores(c.calls)) == _MODULE.MAX_RATE_REFUSALS
    assert not any(a["title"].startswith("Compaction checkpoint head") for a in _stores(c.calls))


def test_rate_limit_wait_never_sleeps_past_the_deadline(factory):
    p, c = factory("sess-rl3", config={"checkpoint_chunk_chars": 1_000}, agent_context="primary")
    p._config["checkpoint_budget_s"] = 3.0
    clock = _on_fake_clock(p)
    stores = {"n": 0}

    def slow_then_refused(args):
        clock.now += 2.5
        stores["n"] += 1
        if stores["n"] >= 2:
            raise CtxApiError("HTTP 429 [rate_limit]: max 100 writes", status=429, code="rate_limit")

    c.store_hook = slow_then_refused
    with pytest.raises(CtxCheckpointError, match="rate-limited"):
        p.on_pre_compress([{"role": "user", "content": "x" * 1_500}], require_checkpoint=True)
    # Own first write at 5002.5 → its slot at 5063.5 lies past the deadline (3 s + the one window
    # the first refusal grants = 5064 minus the margin): the wait ends there, at 5063.
    assert clock.slept == [pytest.approx(5_063.0 - 5_005.0)]


def test_more_parts_than_max_parts_are_paced_over_rate_windows(factory):
    p, c = factory(
        "sess-cap", config={"checkpoint_chunk_chars": 1_000, "checkpoint_max_parts": 2}, agent_context="primary"
    )
    clock = _on_fake_clock(p)
    frame = p.on_pre_compress([{"role": "user", "content": "q" * 5_000}], require_checkpoint=True)
    assert "ctx checkpoint head:" in frame
    stores = _stores(c.calls)
    parts = [a for a in stores if " part " in a["title"]]
    assert len(parts) > 2 and len(stores) == len(parts) + 2  # 4 writes per window (2 parts + manifest + head)
    assert len(clock.slept) == 1 and clock.slept[0] == pytest.approx(61.0)
    assert p._last_chain_receipt.windows == 2


def test_required_facts_after_a_paced_chain_share_its_extended_deadline(factory):
    p, _c = factory(
        "sess-cap-facts",
        config={"checkpoint_chunk_chars": 1_000, "checkpoint_max_parts": 2, "auto_compress_extract": True},
        agent_context="primary",
    )
    clock = _on_fake_clock(p)
    fact = "Der Proxy auf INFRA-WWW terminiert TLS fuer alle Dienste mit Traefik."
    frame = p.on_pre_compress(
        [{"role": "user", "content": "q" * 5_000}, {"role": "assistant", "content": fact}],
        require_checkpoint=True,
    )
    # The chain took more than the 60 s budget (one paced window); the facts after it still ran.
    assert clock.now - 5_000.0 > 60.0
    assert "ctx checkpoint head:" in frame and "fact block(s)" in frame


_FACT = "Der Proxy auf INFRA-WWW terminiert TLS fuer alle Dienste mit Traefik."
_FACT_2 = "Die Datenbank auf INFRA-DB laeuft mit PostgreSQL 18 und pgvector fuer alle Vektorindizes."


def _fact_stores(calls):
    return [a for a in _stores(calls) if a["category"] != CHAIN_CAT]


def test_a_refused_fact_after_a_durable_chain_keeps_the_required_checkpoint(factory, caplog):
    # #289: the chain is the checkpoint; a refused fact store after it is reported, it does not
    # fail the compaction (each retry would meet the same refusal), and its claim is released.
    p, c = factory("sess-fact-refused", config={"auto_compress_extract": True}, agent_context="primary")

    def refuse_facts(args):
        if args["category"] != CHAIN_CAT:
            raise CtxApiError("HTTP 429 [rate_limit]: max 100 writes", status=429, code="rate_limit")

    c.store_hook = refuse_facts
    with caplog.at_level(logging.WARNING):
        frame = p.on_pre_compress([{"role": "assistant", "content": _FACT}], require_checkpoint=True)
    assert "ctx checkpoint head:" in frame
    assert "0 of 1" in frame and "not stored" in frame
    assert len(_fact_stores(c.calls)) == 1
    assert p._fact_ledger().keys() == []
    assert any("not stored" in r.getMessage() for r in caplog.records if r.levelno >= logging.WARNING)


def test_required_fact_stores_carry_the_remaining_budget_as_their_timeout(factory):
    p, c = factory("sess-fact-timeout", config={"auto_compress_extract": True}, agent_context="primary")
    p._config["checkpoint_budget_s"] = 30.0
    clock = _on_fake_clock(p)

    def chain_takes_27s(args):
        if args["category"] == CHAIN_CAT and args["title"].startswith("Compaction checkpoint head"):
            clock.now += 27.0

    c.store_hook = chain_takes_27s
    frame = p.on_pre_compress([{"role": "assistant", "content": _FACT}], require_checkpoint=True)
    facts = _fact_stores(c.calls)
    assert "fact block(s)" in frame and len(facts) == 1
    # 3 s of the 30 s budget are left, less than api_timeout (10 s): the store gets those 3 s.
    assert facts[0]["timeout"] == pytest.approx(3.0)


def test_a_refused_second_fact_keeps_the_first_and_releases_only_its_own_claim(factory):
    p, c = factory("sess-fact-second", config={"auto_compress_extract": True}, agent_context="primary")
    seen = {"facts": 0}

    def refuse_second_fact(args):
        if args["category"] != CHAIN_CAT:
            seen["facts"] += 1
            if seen["facts"] == 2:
                raise CtxApiError("HTTP 403 [guard_rejected]: refused", status=403, code="guard_rejected")

    c.store_hook = refuse_second_fact
    frame = p.on_pre_compress(
        [
            {"role": "assistant", "content": _FACT},
            {"role": "user", "content": "weiter bitte mit dem naechsten Punkt"},
            {"role": "assistant", "content": _FACT_2},
        ],
        require_checkpoint=True,
    )
    assert "ctx checkpoint head:" in frame
    assert "stored 1 fact block(s)" in frame and "1 of 2" in frame and "not stored" in frame
    assert len(p._fact_ledger().keys()) == 2  # the stored fact keeps its two keys


def test_required_facts_past_the_deadline_are_left_and_the_chain_receipt_stands(factory):
    p, c = factory("sess-fact-deadline", config={"auto_compress_extract": True}, agent_context="primary")
    p._config["checkpoint_budget_s"] = 30.0
    clock = _on_fake_clock(p)

    def slow_fact(args):
        if args["category"] != CHAIN_CAT:
            clock.now += 31.0

    c.store_hook = slow_fact
    frame = p.on_pre_compress(
        [
            {"role": "assistant", "content": _FACT},
            {"role": "user", "content": "weiter bitte mit dem naechsten Punkt"},
            {"role": "assistant", "content": _FACT_2},
        ],
        require_checkpoint=True,
    )
    assert "ctx checkpoint head:" in frame
    assert "1 of 2" in frame and "not stored" in frame
    assert len(_fact_stores(c.calls)) == 1
    assert len(p._fact_ledger().keys()) == 2  # the stored fact keeps its two keys, the left one is released


@pytest.mark.parametrize(
    "bad_metadata", [{"source": "hand-edit"}, {"latest_manifest_id": "not-a-uuid"}], ids=["no-id", "not-a-uuid"]
)
@pytest.mark.parametrize("cached", [False, True], ids=["new-process", "same-process"])
def test_a_tagged_head_without_a_valid_manifest_is_replaced_and_reported(factory, caplog, bad_metadata, cached):
    # #289: a head that keeps the tag but lost latest_manifest_id (a metadata update replaces the
    # whole object) blocked every later checkpoint of its root. The writer now treats it as no
    # usable head, publishes the new head over it, and says so.
    p, c = factory("sess-badhead", agent_context="primary")
    c.stateful = True
    p.on_pre_compress([{"role": "user", "content": "erste Kompaktierung"}], require_checkpoint=True)
    first_manifest = p._last_chain_receipt.manifest_id
    head_title = next(t for t in c.blocks if t.startswith("Compaction checkpoint head"))
    head_id = c.blocks[head_title]["id"]
    c.blocks[head_title]["metadata"] = dict(bad_metadata)
    if not cached:
        p._last_manifest_by_root.clear()
    notices = []
    p._chain().notify = notices.append
    with caplog.at_level(logging.WARNING):
        frame = p.on_pre_compress([{"role": "user", "content": "zweite Kompaktierung"}], require_checkpoint=True)
    receipt = p._last_chain_receipt
    assert "ctx checkpoint head:" in frame
    assert receipt.head_id == head_id and receipt.lookup == "head-invalid"
    assert c.blocks[head_title]["metadata"]["latest_manifest_id"] == receipt.manifest_id
    assert receipt.parent_manifest_id == (first_manifest if cached else None)
    warnings = [r.getMessage() for r in caplog.records if r.levelno >= logging.WARNING]
    assert any(head_id in m and "latest_manifest_id" in m for m in warnings)
    assert len(notices) == 1 and head_id in notices[0]


def test_permanent_rejection_is_not_retried(factory):
    p, c = factory("sess-rej", agent_context="primary")

    def hook(args):
        raise CtxApiError("HTTP 403 [reserved_metadata]: no", status=403, code="reserved_metadata")

    c.store_hook = hook
    with pytest.raises(CtxCheckpointError, match="reserved_metadata"):
        p.on_pre_compress([{"role": "user", "content": "x"}], require_checkpoint=True)
    assert len(_stores(c.calls)) == 1


@pytest.mark.parametrize("ctx_name", ["cron", "flush", "subagent"])
def test_chain_is_written_but_facts_stay_gated_in_fork_contexts(factory, ctx_name):
    # 1.8.0: the write gate covers facts/mirror/digests only; the chain archives evidence
    # in every agent context (labelled via metadata.agent_context), also under
    # require_checkpoint — a gated chain would block every fork compaction for good.
    long_fact = "Der Proxy auf INFRA-WWW terminiert TLS fuer alle Dienste mit Traefik und HTTP/3."
    p, c = factory("sess-gate", agent_context=ctx_name)
    frame = p.on_pre_compress([{"role": "user", "content": long_fact}], require_checkpoint=True)
    assert "ctx checkpoint head:" in frame
    stores = _stores(c.calls)
    assert len(stores) == 3 and all(a["category"] == CHAIN_CAT for a in stores)
    assert all(a["metadata"]["agent_context"] == ctx_name for a in stores)
    assert "Facts extracted" not in frame and "fact block" not in frame


def test_checkpoint_chain_switch_independent_of_facts(factory):
    # dev-profile shape: facts off, chain on (default) → chain written
    p, c = factory("sess-dev", config={"auto_compress_extract": False}, agent_context="primary")
    assert "ctx checkpoint head:" in p.on_pre_compress([{"role": "user", "content": "dev chain"}])
    assert len(_stores(c.calls)) == 3
    # chain off, facts on → no chain traffic at all
    p2, c2 = factory(
        "sess-dev2", config={"checkpoint_chain": False, "auto_compress_extract": True}, agent_context="primary"
    )
    p2.on_pre_compress(
        [{"role": "user", "content": "Der Proxy auf INFRA-WWW terminiert TLS fuer alle Dienste mit Traefik."}]
    )
    p2.shutdown()
    assert all(a["category"] != CHAIN_CAT for a in _stores(c2.calls))
    assert not any(n == "search" for n, _ in c2.calls)
    # both off → required raises, best effort silent
    p3, _c3 = factory("sess-dev3", config={"checkpoint_chain": False}, agent_context="primary")
    assert p3.on_pre_compress([{"role": "user", "content": "x"}]) == ""
    with pytest.raises(CtxCheckpointError):
        p3.on_pre_compress([{"role": "user", "content": "x"}], require_checkpoint=True)


def test_checkpoint_mode_off_writes_no_chain(factory):
    p, c = factory("sess-off", config={"checkpoint_mode": "off"}, agent_context="primary")
    assert p.on_pre_compress([{"role": "user", "content": "x"}]) == ""
    assert c.calls == []


def test_best_effort_chain_failure_keeps_facts(factory, caplog):
    p, c = factory("sess-be", config={"auto_compress_extract": True, "facts_from_user": False}, agent_context="primary")

    def hook(args):
        if args["category"] == CHAIN_CAT:
            raise CtxApiError("connection error: simulated")

    c.store_hook = hook
    with caplog.at_level(logging.WARNING, logger="ctx_plugin.provider"):
        out = p.on_pre_compress(
            [{"role": "user", "content": "Der Proxy auf INFRA-WWW terminiert TLS fuer alle Dienste mit Traefik."}]
        )
    p.shutdown()
    assert "Facts extracted" in out and "ctx checkpoint head" not in out
    assert any(a["category"] == "learnings" for a in _stores(c.calls))
    assert any("chain failed" in r.getMessage() for r in caplog.records)


def test_empty_evidence_noop_receipt_no_writes(factory):
    # P6 deviation: upstream raises on empty direct evidence; we return a no-op
    # receipt so fail-closed (compression.checkpoint_required) never blocks a
    # compaction that has nothing to archive. Nothing is written either way.
    p, c = factory("sess-empty", agent_context="primary")
    out = p.on_pre_compress([{"role": "tool", "content": "only tool"}], require_checkpoint=True)
    assert out == ""  # 0.6.0: an empty receipt, no no-op line in the summary and "nothing to archive" in out
    assert c.calls == []


def test_chaos_ctx_down_required_blocks_compaction(factory):
    # P6 chaos test: CTX unreachable during a required checkpoint must raise
    # (the host then blocks compaction with BLOCKED_MISSING_PREREQUISITE and
    # keeps the uncompressed transcript) and must not publish a head.
    p, c = factory("sess-chaos", agent_context="primary")

    def _boom(args):
        raise ConnectionError("CTX unreachable (chaos test)")

    c.store_hook = _boom
    msgs = [{"role": "user", "content": "Wichtige Anweisung"}, {"role": "assistant", "content": "Erledigt."}]
    with pytest.raises(CtxCheckpointError, match="failed: ConnectionError"):
        p.on_pre_compress(msgs, require_checkpoint=True)
    # the failing part store was attempted, but no manifest/head was published
    stores = [x for x in c.calls if x[0] == "store"]
    assert len(stores) == 1 and "source" in stores[0][1]["title"]


def test_required_receipt_contains_chain_and_facts_and_stays_under_host_cap(factory):
    p, _c = factory("sess-rcpt", config={"auto_compress_extract": True}, agent_context="primary")
    msgs = [
        {
            "role": "assistant",
            "content": f"Fakt {i}: Der Dienst {i} auf INFRA-HOST-{i} nutzt Port {8000 + i} fuer die interne API "
            "mit TLS.",
        }
        for i in range(40)
    ]
    receipt = p.on_pre_compress(msgs, require_checkpoint=True)
    assert receipt.startswith("ctx checkpoint head: `")
    assert "CTX pre-compress receipt" in receipt
    assert len(receipt) < 6000


def test_wire_payload_of_real_client(monkeypatch):
    from ctx_plugin import client as client_mod
    from ctx_plugin.checkpoint import ChainWriter

    sent = []

    class _Resp:
        def __init__(self, body):
            self._b = json.dumps(body).encode()

        def read(self):
            return self._b

        def __enter__(self):
            return self

        def __exit__(self, *a):
            return False

    n = {"i": 0}

    def fake_urlopen(req, timeout=None):
        body = json.loads(req.data) if req.data else None
        sent.append({"url": req.full_url, "body": body, "timeout": timeout})
        if req.full_url.endswith("/api/search"):
            return _Resp({"success": True, "filters": {"title": body["title"]}, "results": []})
        n["i"] += 1
        return _Resp({"success": True, "block": {"id": f"019f6000-0000-7000-8000-{n['i']:012d}"}})

    monkeypatch.setattr(client_mod, "_urlopen", fake_urlopen)
    w = ChainWriter(client=client_mod.CtxClient("http://ctx.invalid", "k"), sensitivity="personal", api_timeout=10.0)
    r = w.write([{"role": "user", "content": "wire"}], root_session_id="r1", session_id="r1", budget_s=20)
    assert [s["url"].rsplit("/", 1)[1] for s in sent] == ["search", "search", "store", "store", "store"]
    assert sent[0]["body"] == {
        "title": "Compaction checkpoint head r1",  # 0.21.4: the exact title, never ranked
        "category": CHAIN_CAT,
        "tags": ["checkpoint-head"],  # 0.6.1: only heads, parts share the checkpoint type
        "types": ["checkpoint"],
        "limit": 10,
    }
    # A new root: the head title once more without the tag (#289), same type and category.
    assert sent[1]["body"] == {k: v for k, v in sent[0]["body"].items() if k != "tags"}
    for s in sent[2:]:
        b = s["body"]
        assert b["type"] == "checkpoint" and b["sensitivity"] == "personal" and b["category"] == CHAIN_CAT
        assert "provenance" not in b["metadata"] and "parent_id" not in b
        assert 0 < s["timeout"] <= 10.0
    assert r.head_id.endswith("3") and UUID.match(r.manifest_id)


def test_config_defaults_and_coercion(tmp_path):
    from ctx_plugin.config import load_ctx_config

    cfg = load_ctx_config(str(tmp_path))
    assert cfg["checkpoint_chain"] is True and cfg["checkpoint_sensitivity"] == "personal"
    assert cfg["checkpoint_chunk_chars"] == 36_000 and cfg["checkpoint_max_parts"] == 80
    (tmp_path / "ctx.json").write_text(
        json.dumps(
            {
                "checkpoint_chain": "false",
                "checkpoint_sensitivity": "bogus",
                "checkpoint_chunk_chars": 999_999,
                "checkpoint_max_parts": 500,
            }
        )
    )
    cfg = load_ctx_config(str(tmp_path))
    assert cfg["checkpoint_chain"] is False and cfg["checkpoint_sensitivity"] == "personal"
    assert cfg["checkpoint_chunk_chars"] == 40_000 and cfg["checkpoint_max_parts"] == 95


# =============================================================================
# 0.6.1 — byte-capped parts, head tag filter, collision-free head titles
# =============================================================================

# Head titles are what existing chains are found by: timestamp ids and UUIDs keep their
# title, ids that sanitizing or the 48-character cut changes get a stable hash suffix —
# Hermes' local-<sha256> ids (70 characters) included.
LOCAL_ROOT = "local-" + "0123456789abcdef" * 4
HEAD_TITLE_GOLDEN = {
    "20261031_120000_abcdef": "20261031_120000_abcdef",
    "3f1c2a9e-8b7d-4c6e-9a1b-2d3e4f5a6b7c": "3f1c2a9e-8b7d-4c6e-9a1b-2d3e4f5a6b7c",
    "root/session-a": "root_session-a-a0af5788",
    "team/alice:1": "team_alice_1-8e207def",
    "team:alice/1": "team_alice_1-7054b256",
    "x" * 60: "x" * 39 + "-42f2d973",
    "über-sitzung": "_ber-sitzung-a42b9cb4",
    LOCAL_ROOT: "local-0123456789abcdef0123456789abcdef0-1d986fd2",
}


def test_head_title_golden_vectors():
    for root, token in HEAD_TITLE_GOLDEN.items():
        assert _MODULE._short_root(root) == token, root
        assert _MODULE.head_title_for(root) == f"Compaction checkpoint head {token}"
        assert len(token) <= 48 and re.fullmatch(r"[A-Za-z0-9_.-]+", token)


def test_multibyte_parts_stay_under_ctx_byte_cap(factory):
    for char, per_message in (("ж", 30_000), ("漢", 20_000), ("🙂", 15_000)):
        p, c = factory(f"sess-bytes-{ord(char)}", config={"checkpoint_chunk_chars": 40_000}, agent_context="primary")
        msgs = [
            {"role": "user", "content": (char * 99 + " ") * (per_message // 100)},
            {"role": "assistant", "content": (char * 49 + "\n") * (per_message // 50)},
        ]

        p.on_pre_compress(msgs)

        parts = [a["content"] for a in _stores(c.calls) if " part " in a["title"]]
        assert len(parts) > 1, char
        sizes = [len(body.encode("utf-8")) for body in parts]
        assert max(sizes) <= _MODULE.CTX_CONTENT_MAX_BYTES, (char, sizes)
        # every character of the transcript lands in exactly one part
        assert sum(body.count(char) for body in parts) == sum(m["content"].count(char) for m in msgs)


def test_ascii_parts_keep_the_character_limit():
    chunks = _MODULE.split_chunks("x" * 5_000, 1_000, _MODULE.CTX_CONTENT_MAX_BYTES)
    assert [len(chunk) for chunk in chunks] == [1_000] * 5


def test_head_search_is_narrowed_to_checkpoint_heads(factory):
    p, c = factory("20261031_120000_abcdef", agent_context="primary")
    p.on_pre_compress([{"role": "user", "content": "evidence"}])

    name, args = c.calls[0]
    assert name == "search"
    assert args["query"] == "Compaction checkpoint head 20261031_120000_abcdef"
    assert args["tags"] == ["checkpoint-head"] and args["types"] == ["checkpoint"]
    head = _stores(c.calls)[-1]
    assert "checkpoint-head" in head["tags"]  # the tag the search relies on survives merge_tags


# A head a 0.6.0 writer left under its old title (no hash suffix) is continued once.
LEGACY_HEAD_ID = "019f5000-0000-7000-8000-000000000002"
LEGACY_MANIFEST_ID = "019f5000-0000-7000-8000-000000000001"


def _searches(calls):
    return [a["query"] for n, a in calls if n == "search"]


def _seed_legacy_head(c, root, *, owner=None, fact_hashes=()):
    """Stateful fake holding the head a 0.6.0 writer published for ``root``; its metadata
    names ``owner`` (default: ``root`` itself)."""
    c.stateful = True
    title = _MODULE.legacy_head_title_for(root)
    c.blocks[title] = {
        "id": LEGACY_HEAD_ID,
        "metadata": {
            "latest_manifest_id": LEGACY_MANIFEST_ID,
            "root_session_id": owner or root,
            "fact_hashes": list(fact_hashes),
        },
    }
    return title


def test_head_written_before_0_6_1_continues_its_chain(factory):
    p, c = factory(LOCAL_ROOT, agent_context="primary")
    legacy_title = _seed_legacy_head(c, LOCAL_ROOT, fact_hashes=["deadbeef"])
    new_title = _MODULE.head_title_for(LOCAL_ROOT)
    assert legacy_title == f"Compaction checkpoint head {LOCAL_ROOT[:48]}" != new_title

    p.on_pre_compress([{"role": "user", "content": "erste Kompaktierung nach dem Upgrade"}])

    assert _searches(c.calls) == [new_title, new_title, legacy_title]  # tagged, untagged (#289), 0.6.0
    manifest, head = _stores(c.calls)[-2:]
    assert manifest["metadata"]["parent_manifest_id"] == LEGACY_MANIFEST_ID
    assert f"- Parent manifest: `{LEGACY_MANIFEST_ID}`" in manifest["content"]
    assert head["title"] == new_title
    assert head["metadata"]["fact_hashes"] == ["deadbeef"]  # P4 dedupe keys carried over
    receipt = p._last_chain_receipt
    assert receipt.lookup == "legacy" and receipt.parent_manifest_id == LEGACY_MANIFEST_ID
    assert c.blocks[legacy_title]["metadata"]["latest_manifest_id"] == LEGACY_MANIFEST_ID  # old head untouched

    # The next process finds the head under the new title; no legacy search any more.
    p._last_manifest_by_root.clear()
    c.calls.clear()
    p.on_pre_compress([{"role": "user", "content": "zweite Kompaktierung"}])

    assert _searches(c.calls) == [new_title]
    assert p._last_chain_receipt.lookup == "server"
    assert _stores(c.calls)[-2]["metadata"]["parent_manifest_id"] == receipt.manifest_id


def test_an_invalid_legacy_head_starts_a_new_chain_and_stays_as_it_is(factory, caplog):
    # #289: under the 0.6.0 title the new head is not published over the old one, so the
    # invalid head is only logged — no notice that it was replaced.
    p, c = factory(LOCAL_ROOT, agent_context="primary")
    legacy_title = _seed_legacy_head(c, LOCAL_ROOT)
    c.blocks[legacy_title]["metadata"]["latest_manifest_id"] = "not-a-uuid"
    notices = []
    p._chain().notify = notices.append
    with caplog.at_level(logging.WARNING):
        frame = p.on_pre_compress([{"role": "user", "content": "erste Kompaktierung nach dem Upgrade"}])
    receipt = p._last_chain_receipt
    assert "ctx checkpoint head:" in frame
    assert receipt.lookup == "none" and receipt.parent_manifest_id is None
    assert receipt.head_id != LEGACY_HEAD_ID and notices == []
    assert c.blocks[legacy_title]["metadata"]["latest_manifest_id"] == "not-a-uuid"
    assert any(LEGACY_HEAD_ID in r.getMessage() for r in caplog.records if r.levelno >= logging.WARNING)


def test_legacy_head_of_another_root_is_not_continued(factory):
    """team/alice:1 and team:alice/1 shared the 0.6.0 head ``team_alice_1``; the fallback
    continues it only for the root its metadata names."""
    p, c = factory("team/alice:1", agent_context="primary")
    legacy_title = _seed_legacy_head(c, "team/alice:1", owner="team:alice/1")
    assert legacy_title == _MODULE.legacy_head_title_for("team:alice/1")

    p.on_pre_compress([{"role": "user", "content": "alice eins"}])

    manifest, head = _stores(c.calls)[-2:]
    assert manifest["metadata"]["parent_manifest_id"] is None
    assert head["title"] == "Compaction checkpoint head team_alice_1-8e207def"
    assert p._last_chain_receipt.lookup == "none"

    p.on_session_switch("team:alice/1", reset=True)
    p.on_pre_compress([{"role": "user", "content": "alice zwei"}])

    manifest, head = _stores(c.calls)[-2:]
    assert manifest["metadata"]["root_session_id"] == "team:alice/1"
    assert manifest["metadata"]["parent_manifest_id"] == LEGACY_MANIFEST_ID
    assert head["title"] == "Compaction checkpoint head team_alice_1-7054b256"
    assert p._last_chain_receipt.lookup == "legacy"


def test_ordinary_ids_keep_their_title_and_search_no_legacy_title(factory):
    for root in ("20261031_120000_abcdef", "3f1c2a9e-8b7d-4c6e-9a1b-2d3e4f5a6b7c"):
        assert _MODULE.legacy_head_title_for(root) == _MODULE.head_title_for(root)
        p, c = factory(root, agent_context="primary")

        p.on_pre_compress([{"role": "user", "content": "evidence"}])

        # Tagged, then once without the tag (#289); no 0.6.0 title, it is the same.
        assert _searches(c.calls) == [f"Compaction checkpoint head {root}"] * 2, root
        assert p._last_chain_receipt.lookup == "none"


# -- bot review round 1 of #302 ---------------------------------------------------------------

_BOUND_KEY = "test-key-not-real"  # CTX_KEY of the factory: the REST key this provider binds


@pytest.mark.parametrize("form", ["raised", "envelope"])
@pytest.mark.parametrize("target", ["chain", "facts"])
def test_a_rejection_code_that_carries_a_bound_key_is_redacted(factory, caplog, target, form):
    p, c = factory("sess-code", config={"auto_compress_extract": True}, agent_context="primary")
    code = f"denied-for-{_BOUND_KEY}"
    real_store = c.store

    def store(category, title, content, sensitivity=None, tags=None, **k):
        if (category == CHAIN_CAT) == (target == "chain"):
            if form == "raised":
                raise CtxApiError("HTTP 403: refused", status=403, code=code)
            return {"success": False, "error": "refused", "code": code}
        return real_store(category, title, content, sensitivity, tags, **k)

    c.store = store
    with caplog.at_level(logging.DEBUG):
        if target == "chain":
            with pytest.raises(CtxCheckpointError) as raised:
                p.on_pre_compress([{"role": "assistant", "content": _FACT}], require_checkpoint=True)
            assert "[denied-for-" in str(raised.value) and _BOUND_KEY not in str(raised.value)
        else:
            frame = p.on_pre_compress([{"role": "assistant", "content": _FACT}], require_checkpoint=True)
            assert "not stored" in frame
    logged = "\n".join(r.getMessage() for r in caplog.records)
    assert "denied-for-" in logged and _BOUND_KEY not in logged


@pytest.mark.parametrize("required", [True, False], ids=["required", "best-effort"])
def test_a_fact_that_was_not_stored_is_stored_by_a_later_compaction(factory, required):
    # The head names the dedupe keys of the facts selected for it before they are stored; a fact
    # that then failed must not count as stored when a later compaction reads that head.
    p, c = factory("sess-fact-retry", config={"auto_compress_extract": True}, agent_context="primary")
    c.stateful = True
    seen = {"facts": 0}

    def refuse_first_fact(args):
        if args["category"] != CHAIN_CAT:
            seen["facts"] += 1
            if seen["facts"] == 1:
                raise CtxApiError("HTTP 403 [guard_rejected]: refused", status=403, code="guard_rejected")

    c.store_hook = refuse_first_fact
    messages = [{"role": "assistant", "content": _FACT}]
    for _ in range(2):
        p.on_pre_compress(list(messages), require_checkpoint=required)
        if p._write_thread is not None:
            p._write_thread.join(timeout=5.0)
    p._last_manifest_by_root.clear()
    facts = [a["content"] for a in _fact_stores(c.calls)]
    assert facts == [_FACT, _FACT], "the fact refused at the first compaction is stored at the second"
    assert set(fact_keys_of(_FACT)) <= set(p._fact_ledger().keys())
    assert p._fact_ledger().pending() == []


def fact_keys_of(text):
    from ctx_plugin.config import fact_keys

    return fact_keys(text)
