"""Plugin 0.21.0: the checkpoint keeps Hermes' prepared compaction on.

Hermes prepares the next compaction summary in the background (``compression.prepare_ahead``,
``agent/prepared_compaction.py``; on by default since NousResearch/hermes-agent#168687) and splices
it when the compaction runs. Any text a memory provider returns from ``on_pre_compress`` makes
Hermes discard that summary and prepare none for the agent again (``stop_for_provider_context``).
The receipt names the checkpoint head, and so does the system prompt block. The checkpoint returns
no text where the agent's prompt names the head after the compaction: Hermes built the agent's
prompt with the block and rebuilds it at the commit, or Hermes' memory-tool gate is open for the
agent (it asked for the tool schemas after ``initialize``) and the block built last for the session
root named this head, which is what the stored prompt an agent restored, or a gateway hygiene agent
keeps, names. Hermes counts the empty text as a completed checkpoint. Where it withholds the block
(the agent's ``memory`` toolset is off), keeps a stored prompt without the head, or committed a
compaction without asking for the block, the receipt stays.

The host-path tests run Hermes' own classes: the memory manager, the pre-compress handoff, the
compressor with its prepared state (the summariser stubbed at its model boundary, as Hermes' own
tests do), the system prompt builder and the prompt rebuild at the commit. ctx is a fake MCP server
that keeps what is stored, so the checkpoint is also read back the way the pointer says.
"""

import importlib.util
import json
import logging
import re
import sys
import threading
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import pytest
from agent import prepared_compaction as pc
from agent.context_compressor import COMPRESSED_SUMMARY_METADATA_KEY, ContextCompressor
from agent.memory_manager import MemoryManager
from agent.prepared_compaction import PreparedCompaction

PLUGIN_DIR = Path(__file__).resolve().parents[1]
_SPEC = importlib.util.spec_from_file_location(
    "ctx_checkpoint_prepared", PLUGIN_DIR / "__init__.py", submodule_search_locations=[str(PLUGIN_DIR)]
)
assert _SPEC is not None and _SPEC.loader is not None
_MODULE = importlib.util.module_from_spec(_SPEC)
sys.modules[_SPEC.name] = _MODULE
_SPEC.loader.exec_module(_MODULE)
Provider = _MODULE.CtxCheckpointMemoryProvider
CtxCheckpointError = importlib.import_module(f"{_SPEC.name}.memory.checkpoint").CtxCheckpointError

ROOT = "20261216_090000_5eed01"
CATEGORY = "compaction-checkpoints"
HEAD_TITLE = f"Compaction checkpoint head {ROOT}"


class _Ctx:
    """The ctx MCP server as the plugin reaches it through Hermes' dispatch (``_ctx_dispatch`` in
    test_checkpoint_pointer.py), keeping what is stored: a (category, title) stored again keeps its id
    (ctx's upsert), ``get`` answers the stored block, ``search`` the blocks of the category whose title
    holds the query, narrowed by tags and types. Every call goes to ``timeline``."""

    def __init__(self, timeline=None, *, fail=False):
        self.blocks: dict[str, dict] = {}
        self.ids: dict[tuple[str, str], str] = {}
        self.timeline = timeline if timeline is not None else []
        self.fail = fail

    def __call__(self, name, args, **kwargs):
        tool = name.rsplit("__", 1)[-1]
        self.timeline.append(("ctx", tool, args.get("title") or args.get("id") or args.get("query")))
        if self.fail:
            return json.dumps({"error": f"Unknown tool: {name}"})
        if tool == "store":
            key = (args["category"], args["title"])
            block_id = self.ids.setdefault(key, f"019f6000-0000-7000-8000-{len(self.ids) + 1:012d}")
            self.blocks[block_id] = {
                "id": block_id,
                "title": args["title"],
                "category": args["category"],
                "content": args["content"],
                "metadata": dict(args.get("metadata") or {}),
                "tags": list(args.get("tags") or []),
                "type": args.get("type") or "knowledge",
            }
            return json.dumps({"id": block_id})
        if tool == "get":
            block = self.blocks.get(str(args.get("id") or ""))
            return json.dumps(block if block is not None else {"error": "Block not found"})
        if tool == "search":
            rows = [
                {key: block[key] for key in ("id", "title", "category", "tags", "type")}
                for block in self.blocks.values()
                if block["category"] == args.get("category", block["category"])
                and args.get("title", block["title"]) == block["title"]
                and str(args.get("query") or "") in block["title"]
                and set(args.get("tags") or []) <= set(block["tags"])
                and (not args.get("types") or block["type"] in args["types"])
            ]
            return json.dumps({"result": json.dumps(rows)})
        return json.dumps({"error": f"Unknown tool: {name}"})

    @property
    def head_id(self) -> str:
        return self.ids.get((CATEGORY, HEAD_TITLE), "")


def _provider(ctx, config=None):
    provider = Provider(config=config if config is not None else {}, dispatch=ctx)
    provider.initialize(ROOT, platform="cli")
    return provider


def _transcript(n=12, size=900, tag="m"):
    messages = [{"role": "system", "content": "sys"}]
    for i in range(n):
        messages.append({"role": "user" if i % 2 == 0 else "assistant", "content": f"{tag}{i} " + "z" * size})
    return messages


# -- A. The plugin ------------------------------------------------------------------------


def test_until_hermes_asks_for_the_block_the_checkpoint_returns_its_receipt():
    ctx = _Ctx()
    provider = _provider(ctx)

    receipt = provider.on_pre_compress(_transcript(), require_checkpoint=True)

    assert receipt.startswith(f"ctx checkpoint head: `{ctx.head_id}`")


def test_once_hermes_shows_the_block_the_checkpoint_returns_no_text_and_the_block_names_its_head():
    ctx = _Ctx()
    provider = _provider(ctx)
    assert provider.system_prompt_block() == ""  # Hermes builds the prompt before any checkpoint

    assert provider.on_pre_compress(_transcript(), require_checkpoint=True) == ""
    assert ctx.head_id and f"`{ctx.head_id}`" in provider.system_prompt_block()

    # The next compaction of the root: the same head, again no text.
    assert provider.on_pre_compress(_transcript(tag="later"), require_checkpoint=True) == ""
    assert f"`{ctx.head_id}`" in provider.system_prompt_block()


def test_a_failed_checkpoint_still_raises_after_hermes_asked_for_the_block():
    provider = _provider(_Ctx(fail=True))
    provider.system_prompt_block()

    with pytest.raises(CtxCheckpointError):
        provider.on_pre_compress(_transcript(), require_checkpoint=True)
    assert provider.on_pre_compress(_transcript()) == ""  # best effort: logged, the compaction goes on


def test_without_a_chain_the_facts_text_stays():
    # No head was written, so no pointer names this checkpoint: what the facts say stays in the text.
    provider = _provider(_Ctx(), config={"memory": True, "checkpoint_chain": False})
    provider.system_prompt_block()
    text = provider.on_pre_compress(
        [{"role": "assistant", "content": "Decision: the release train leaves every Tuesday at 09:00 UTC."}]
    )

    assert "Facts extracted for long-term memory" in text and "Tuesday" in text


@pytest.mark.parametrize("known_head", [{"return_value": ""}, {"side_effect": OSError("state unreadable")}])
def test_the_receipt_stays_when_the_outcome_names_no_head(known_head):
    # The outcome file did not take the head (its lock timed out) or cannot be read: the rebuilt prompt
    # would name no head, so the receipt is the only place the summary learns it from.
    ctx = _Ctx()
    provider = _provider(ctx)
    provider.system_prompt_block()

    with patch.object(_MODULE._st, "known_head", **known_head):
        receipt = provider.on_pre_compress(_transcript(), require_checkpoint=True)

    assert receipt.startswith(f"ctx checkpoint head: `{ctx.head_id}`")


# -- B. Hermes' own compaction path ---------------------------------------------------------


class _StubCompressor(ContextCompressor):
    """Hermes' compressor with the summariser stubbed at its model boundary (as in Hermes'
    tests/agent/test_prepared_compaction.py): records whether the background pass or the compaction
    itself called it."""

    def _generate_summary(self, turns_to_summarize, focus_topic=None, memory_context="", bypass_cooldown=False):
        worker = threading.current_thread().name == "compaction-prepare"
        self.calls.append({"worker": worker, "memory_context": memory_context})
        body = f"Summary v{len(self.calls)} of {len(turns_to_summarize)} turns."
        self._previous_summary = body
        return self._with_summary_prefix(body)


def _compressor():
    with patch("agent.context_compressor.get_model_context_length", return_value=40960):
        cc = _StubCompressor(model="test/model", protect_first_n=3, protect_last_n=5, quiet_mode=True)
        cc.context_length = 40960
    cc.threshold_tokens = 20000
    cc.tail_token_budget = 2500
    cc.calls = []
    cc._session_id = ROOT
    cc.prepared_compaction = PreparedCompaction()
    return cc


def _hermes_agent(ctx, cc, *, config=None, manager=None, **attrs):
    """An agent as Hermes' ``agent_init`` builds it: the provider added to a new memory manager (which asks
    for its tool schemas), initialized, then the agent's tool list gets the memory-provider tools behind
    Hermes' gate (``inject_memory_provider_tools``). ``manager``: the manager a gateway api_server hands to
    the session's next agent (NousResearch/hermes-agent#120116): no add, no initialize."""
    from agent.memory_manager_tools import inject_memory_provider_tools
    from agent.system_prompt import build_system_prompt, invalidate_system_prompt

    if manager is None:
        provider = Provider(config=config if config is not None else {}, dispatch=ctx)
        manager = MemoryManager()
        manager.add_provider(provider)
        provider.initialize(ROOT, platform="cli")
    agent = SimpleNamespace(
        load_soul_identity=False,
        skip_context_files=True,
        valid_tool_names=set(),
        _task_completion_guidance=False,
        _tool_use_enforcement=False,
        _environment_probe=False,
        _kanban_worker_guidance="",
        _memory_store=None,
        _memory_manager=manager,
        enabled_toolsets=None,
        disabled_toolsets=None,
        tools=[],
        model="",
        provider="",
        platform="cli",
        pass_session_id=False,
        session_id=ROOT,
        _cached_system_prompt=None,
        _emit_status=lambda *_args, **_kwargs: None,
        _emit_diagnostic_status=lambda *_args, **_kwargs: None,
        context_compressor=cc,
        compression_enabled=True,
        api_mode="chat_completions",
    )
    agent.__dict__.update(attrs)
    agent._build_system_prompt = lambda system_message=None: build_system_prompt(agent, system_message)
    agent._invalidate_system_prompt = lambda: invalidate_system_prompt(agent)
    inject_memory_provider_tools(agent)
    return agent


@pytest.fixture
def quiet_prompt_builder():
    with (
        patch("agent.prompt_builder.load_soul_md", return_value=""),
        patch("agent.prompt_builder.build_environment_hints", return_value=""),
        patch("agent.prompt_builder.build_context_files_prompt", return_value=""),
        patch("model_tools.get_toolset_for_tool", return_value=None),
        patch("agent.prompt_builder.build_skills_system_prompt", return_value=""),
    ):
        yield


class _Timeline(logging.Handler):
    """Hermes' prepared-compaction log lines, in one list with the ctx calls."""

    def __init__(self, timeline):
        super().__init__(logging.INFO)
        self.timeline = timeline

    def emit(self, record):
        self.timeline.append(("log", record.getMessage()))


@pytest.fixture
def timeline():
    events: list = []
    handler = _Timeline(events)
    # The logger of Hermes' module itself: its name is the module's path, which Hermes changed
    # (agent/prepared_compaction.py, from the main of 2026-12-26 on agent/compaction/prepared_compaction.py).
    log = pc.logger
    level = log.level
    log.addHandler(handler)
    log.setLevel(logging.INFO)
    try:
        yield events
    finally:
        log.removeHandler(handler)
        log.setLevel(level)


def _prepare(agent, messages):
    """Hermes' background pass at the prepare band (88 % of the threshold), joined."""
    agent.context_compressor.last_prompt_tokens = 19_500
    thread = pc.maybe_prepare(agent, messages, origin="tool-batch")
    assert thread is not None, "Hermes started no pass"
    thread.join(5.0)
    entry = agent.context_compressor.prepared_compaction._entry
    assert entry is not None
    return entry


def _compact(agent, messages):
    """The summary phase of Hermes' compaction: the required checkpoint, then compress() with the
    provider text, as ``conversation_compression._compress_context`` hands it on."""
    from agent.conversation_compression import _pre_compress_memory_context

    memory_context = _pre_compress_memory_context(agent, messages, True)
    cc = agent.context_compressor
    return memory_context, cc.compress(messages, current_tokens=cc.threshold_tokens + 1, memory_context=memory_context)


def _commit(agent):
    """The commit of Hermes' compaction: the prompt rebuilt at the boundary (kept by a seeded agent), then
    the providers' session switch. Returns the prompt Hermes stores with the session."""
    from agent.conversation_compression import _rebuild_system_prompt_at_boundary

    prompt = _rebuild_system_prompt_at_boundary(agent, None)
    agent._memory_manager.on_session_switch(agent.session_id, parent_session_id=ROOT, reset=False, reason="compression")
    return prompt


def _logged(timeline, text):
    return [i for i, event in enumerate(timeline) if event[0] == "log" and text in event[1]]


def _spliced(agent, entry, messages, compressed, timeline):
    """The compaction spliced ``entry`` after the checkpoint stored its head, and Hermes keeps preparing."""
    cc = agent.context_compressor
    summary = [m for m in compressed if m.get(COMPRESSED_SUMMARY_METADATA_KEY)]
    assert len(summary) == 1 and entry.summary in summary[0]["content"]
    assert not any(not call["worker"] for call in cc.calls), "the compaction summarised again"
    head_stored = max(i for i, event in enumerate(timeline) if event == ("ctx", "store", HEAD_TITLE))
    spliced = _logged(timeline, "prepared compaction: splice hit")
    assert spliced and head_stored < spliced[-1]
    assert not _logged(timeline, "prepared compaction: off for this agent")
    assert cc.prepared_compaction._needs_provider_context is False


def test_hermes_splices_the_prepared_summary_after_the_required_checkpoint(quiet_prompt_builder, timeline):
    ctx = _Ctx(timeline)
    agent = _hermes_agent(ctx, _compressor())
    agent._cached_system_prompt = agent._build_system_prompt(None)  # the session's first turn
    messages = _transcript(30, size=1200)
    entry = _prepare(agent, messages)

    memory_context, compressed = _compact(agent, messages)

    assert memory_context == "" and ctx.head_id
    _spliced(agent, entry, messages, compressed, timeline)
    thread = pc.maybe_prepare(agent, _transcript(30, size=1200, tag="next"), origin="test")
    assert thread is not None, "Hermes stopped preparing for this agent"
    thread.join(5.0)
    # The prompt Hermes builds at the commit names the head the checkpoint wrote.
    assert f"`{ctx.head_id}`" in _commit(agent)


def test_an_agent_that_restored_the_sessions_prompt_splices_the_prepared_summary(quiet_prompt_builder, timeline):
    # A chat opened again (a restart, a gateway agent built for the next message): the new agent restores the
    # prompt Hermes stored with the session and asks for no block before its first compaction.
    ctx = _Ctx(timeline)
    first = _hermes_agent(ctx, _compressor())
    first._cached_system_prompt = first._build_system_prompt(None)
    _compact(first, _transcript(30, size=1200))
    stored = _commit(first)
    assert ctx.head_id and f"`{ctx.head_id}`" in stored

    agent = _hermes_agent(ctx, _compressor())
    agent._cached_system_prompt = stored
    for tag in ("r", "s"):  # two compactions of the restored agent
        messages = _transcript(30, size=1200, tag=tag)
        entry = _prepare(agent, messages)

        memory_context, compressed = _compact(agent, messages)

        assert memory_context == ""
        _spliced(agent, entry, messages, compressed, timeline)
        assert f"`{ctx.head_id}`" in _commit(agent)
    assert len(_logged(timeline, "prepared compaction: splice hit")) == 2


def test_the_sessions_next_agent_with_the_handed_back_manager_splices_too(quiet_prompt_builder, timeline):
    # Gateway api_server (NousResearch/hermes-agent#120116): the session's next agent gets the initialized
    # manager back; Hermes adds and initializes nothing, it injects the tools again.
    ctx = _Ctx(timeline)
    first = _hermes_agent(ctx, _compressor())
    first._cached_system_prompt = first._build_system_prompt(None)
    _compact(first, _transcript(30, size=1200))
    stored = _commit(first)

    agent = _hermes_agent(ctx, _compressor(), manager=first._memory_manager)
    agent._cached_system_prompt = stored
    messages = _transcript(30, size=1200, tag="n")
    entry = _prepare(agent, messages)
    memory_context, compressed = _compact(agent, messages)

    assert memory_context == ""
    _spliced(agent, entry, messages, compressed, timeline)


def test_where_hermes_withholds_the_block_the_receipt_stays(quiet_prompt_builder, timeline):
    # The agent's memory toolset is off (agent.disabled_toolsets): Hermes asks for neither the block nor the
    # tools, so the receipt is the agent's only pointer to the checkpoint, at the price of the prepared summary.
    ctx = _Ctx(timeline)
    agent = _hermes_agent(ctx, _compressor(), disabled_toolsets=["memory"])
    agent._cached_system_prompt = agent._build_system_prompt(None)
    messages = _transcript(30, size=1200)
    _prepare(agent, messages)

    memory_context, _compressed = _compact(agent, messages)

    assert memory_context.startswith(f"ctx checkpoint head: `{ctx.head_id}`")
    assert [call["worker"] for call in agent.context_compressor.calls] == [True, False]
    assert _logged(timeline, "prepared compaction: off for this agent")
    assert ctx.head_id not in _commit(agent)


def test_after_a_commit_without_the_block_the_receipt_comes_back(quiet_prompt_builder):
    ctx = _Ctx()
    agent = _hermes_agent(ctx, _compressor())
    agent._cached_system_prompt = agent._build_system_prompt(None)
    assert _compact(agent, _transcript(30, size=1200))[0] == ""
    assert f"`{ctx.head_id}`" in _commit(agent)

    # The memory toolset is turned off in the running session (a tool refresh with the new selection sets
    # it on the agent). The next checkpoint cannot know: Hermes asked for the block at the last commit.
    agent.disabled_toolsets = ["memory"]
    assert _compact(agent, _transcript(30, size=1200, tag="b"))[0] == ""
    assert ctx.head_id not in _commit(agent)

    # The commit did not ask for the block: from here on the receipt carries the head.
    memory_context, _compressed = _compact(agent, _transcript(30, size=1200, tag="c"))
    assert memory_context.startswith(f"ctx checkpoint head: `{ctx.head_id}`")


def _hygiene_agent(ctx, stored):
    """Gateway hygiene and ``/compress`` in a gateway chat: a detached agent with only the memory toolset,
    seeded with the session's stored prompt, which it keeps at the commit (``gateway/run.py``
    ``_seed_hygiene_system_prompt``)."""
    agent = _hermes_agent(ctx, _compressor(), enabled_toolsets=["memory"])
    agent._cached_system_prompt = stored
    agent._retain_seeded_system_prompt = True
    return agent


def test_a_hygiene_agent_keeps_the_receipt_while_the_stored_prompt_names_no_head(quiet_prompt_builder):
    ctx = _Ctx()
    live = _hermes_agent(ctx, _compressor())
    live._cached_system_prompt = live._build_system_prompt(None)  # built before any checkpoint
    hygiene = _hygiene_agent(ctx, live._cached_system_prompt)

    memory_context, _compressed = _compact(hygiene, _transcript(30, size=1200))

    assert memory_context.startswith(f"ctx checkpoint head: `{ctx.head_id}`")
    assert ctx.head_id not in _commit(hygiene)  # the stored prompt is kept: the receipt is the only pointer


def test_a_hygiene_agent_whose_stored_prompt_names_the_head_returns_no_text(quiet_prompt_builder):
    ctx = _Ctx()
    live = _hermes_agent(ctx, _compressor())
    live._cached_system_prompt = live._build_system_prompt(None)
    _compact(live, _transcript(30, size=1200))
    stored = _commit(live)
    hygiene = _hygiene_agent(ctx, stored)

    memory_context, _compressed = _compact(hygiene, _transcript(30, size=1200, tag="h"))

    assert memory_context == ""
    assert _commit(hygiene) is stored and f"`{ctx.head_id}`" in stored


@pytest.mark.skipif(not hasattr(pc, "hand_over"), reason="this Hermes hands no prepared summary to hygiene")
@pytest.mark.parametrize("names_head", [False, True], ids=["receipt", "no-text"])
def test_a_hygiene_compaction_leaves_the_live_agents_preparation_on(quiet_prompt_builder, timeline, names_head):
    # Hermes hands the live agent's prepared summary to the hygiene agent and gives the live agent a fresh
    # state (agent/prepared_compaction.py hand_over): a receipt of the hygiene agent discards that one summary
    # and turns preparing off for the hygiene agent only.
    ctx = _Ctx(timeline)
    if names_head:  # an earlier agent of the session compacted it; the live agent restored its prompt
        first = _hermes_agent(ctx, _compressor())
        first._cached_system_prompt = first._build_system_prompt(None)
        _compact(first, _transcript(30, size=1200, tag="l"))
        stored = _commit(first)
    live = _hermes_agent(ctx, _compressor())
    live._cached_system_prompt = stored if names_head else live._build_system_prompt(None)
    messages = _transcript(30, size=1200, tag="g")
    entry = _prepare(live, messages)
    hygiene = _hygiene_agent(ctx, live._cached_system_prompt)
    pc.hand_over(live, hygiene)

    memory_context, compressed = _compact(hygiene, messages)

    if names_head:
        assert memory_context == ""
        _spliced(hygiene, entry, messages, compressed, timeline)
    else:
        assert memory_context.startswith(f"ctx checkpoint head: `{ctx.head_id}`")
        assert hygiene.context_compressor.prepared_compaction._needs_provider_context is True
    assert live.context_compressor.prepared_compaction._needs_provider_context is False
    thread = pc.maybe_prepare(live, _transcript(30, size=1200, tag="next"), origin="test")
    assert thread is not None, "the hygiene compaction turned the live agent's preparation off"
    thread.join(5.0)


def test_a_failed_required_checkpoint_still_blocks_the_compaction(quiet_prompt_builder):
    from agent.conversation_compression_checkpoint import CompressionCheckpointUnavailable

    agent = _hermes_agent(_Ctx(fail=True), _compressor())
    agent._cached_system_prompt = agent._build_system_prompt(None)

    with pytest.raises(CompressionCheckpointUnavailable):
        _compact(agent, _transcript(30, size=1200))


def test_hermes_counts_the_empty_text_as_a_completed_checkpoint():
    ctx = _Ctx()
    provider = _provider(ctx)
    provider.system_prompt_block()
    manager = MemoryManager()
    manager.add_provider(provider)

    text = manager.on_pre_compress(_transcript(), evidence_messages=_transcript(), require_checkpoint=True)

    assert text == "" and ctx.head_id


# -- C. Reading the checkpoint back the way the pointer says ----------------------------------

_HEADER = re.compile(r"^### Message (\d+) — (user|assistant)\n\n", re.MULTILINE)


def _read(provider, ctx, tool, block_id):
    """One read of the agent: the plugin's ``ctx_get`` (memory features on) or the ctx MCP server's own
    ``get`` tool, whose answer Hermes passes on (memory features off)."""
    if tool == "ctx_get":
        return json.loads(provider.handle_tool_call("ctx_get", {"block_id": block_id}))["block"]
    return json.loads(ctx("mcp__ctx__get", {"id": block_id}))


def _messages_of(provider, ctx, tool, manifest):
    """The messages a manifest's parts hold, in order: (ordinal, role, text)."""
    bodies = []
    for part_id in manifest["metadata"]["source_block_ids"]:
        bodies.append(_read(provider, ctx, tool, part_id)["content"].split("## Direct transcript\n\n", 1)[1])
    text = bodies[0]
    for body in bodies[1:]:
        # A part ends at a message boundary (its surrounding whitespace trimmed) or hard inside a message.
        text += ("\n\n" if body.startswith("### Message ") else "") + body
    headers = list(_HEADER.finditer(text))
    ends = [m.start() for m in headers[1:]] + [len(text)]
    return [(int(m.group(1)), m.group(2), text[m.end() : end].strip()) for m, end in zip(headers, ends, strict=True)]


def _expected(messages):
    return [
        (ordinal, m["role"], m["content"].strip())
        for ordinal, m in enumerate(messages, start=1)
        if m["role"] in ("user", "assistant") and m["content"].strip()
    ]


@pytest.mark.parametrize(
    ("config", "pattern", "tool"),
    [
        ({"memory": True, "chunk_chars": 1000}, r'`ctx_get` block_id="([0-9a-f-]{36})"', "ctx_get"),
        ({"chunk_chars": 1000}, r'`mcp__ctx__get` id="([0-9a-f-]{36})"', "mcp"),
    ],
    ids=["memory-on", "memory-off"],
)
def test_the_pointer_reads_every_saved_message_back(config, pattern, tool):
    ctx = _Ctx()
    provider = _provider(ctx, config=config)
    provider.system_prompt_block()
    first = [
        {"role": "system", "content": "you are a helpful agent"},
        {"role": "user", "content": "Please keep the exact wording: Ölpreis ✓ 12,50 € — „Zitat“."},
        {"role": "assistant", "content": "Noted.\n\nTwo paragraphs, kept as they are."},
        {"role": "tool", "content": "tool output is not part of the checkpoint", "tool_call_id": "t1"},
        {"role": "user", "content": "a long one " + "abcdefghij" * 260},  # 2 611 chars: cut inside it
        {"role": "assistant", "content": "   "},
        {"role": "assistant", "content": "Done."},
    ]
    second = [{"role": "user", "content": f"turn {i}: " + "x" * 300} for i in range(5)]

    assert provider.on_pre_compress(first, require_checkpoint=True) == ""
    assert provider.on_pre_compress(second, require_checkpoint=True) == ""

    head_id = re.search(pattern, provider.system_prompt_block()).group(1)
    head = _read(provider, ctx, tool, head_id)
    latest = _read(provider, ctx, tool, head["metadata"]["latest_manifest_id"])
    parent = _read(provider, ctx, tool, latest["metadata"]["parent_manifest_id"])

    assert len(parent["metadata"]["source_block_ids"]) > 2  # the long message spans parts
    assert _messages_of(provider, ctx, tool, parent) == _expected(first)
    assert _messages_of(provider, ctx, tool, latest) == _expected(second)
