"""P-D (design 02 §4.1 step 3, §4.4): the hook ``access_group_fields`` puts the group's base blocks
into its prompt, whole or not at all, without holding the gateway loop. Red on S1: ``register``
registers no hook and the callback returns ``None``. Driven through the core's dispatcher form
(``fakes.access_host.ainvoke_hook_callback``) against the fake ctx server.

Aligned to the core PR's code, not the draft: the core passes ``restricted`` (the group's) to the
hook, so "unknown" is only the absence of that kwarg (an older core); a plain callback would run on a
daemon thread of its own, not inline on the loop (the draft's reason for ``async def`` is now the
bounded ``wait_for`` and the cancellation, not a blocked loop)."""

from __future__ import annotations

import asyncio
import inspect
import time

import pytest
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-D")

_PKG = ah.load_plugin("ctx_checkpoint_access_pd")
bb = ah.plugin_module(_PKG, "memory.base_blocks")
_nar = ah.plugin_module(_PKG, "memory.narrowing")

K, M, B = "t:d111-k", "t:d111-members", "t:d222-k"
MEMBER_KEY = "ctx_member_111_secret_value"
LABEL = "hermes:discord:111:members"
# A restricted profile has a saved toolset list for its platform: the core admits no restricted group
# without one (R2, gateway/access_check.py), and E7 is judged on it (access.e7_inputs).
TOOLSETS = "platform_toolsets:\n  discord: [web]\n"


@pytest.fixture
def world(fake_ctx, monkeypatch, _isolated_hermes_home):
    bb.reset_state()
    _nar.reset_proofs()
    (_isolated_hermes_home / "config.yaml").write_text(TOOLSETS, encoding="utf-8")
    fake_ctx.add_key(
        secret=MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=LABEL, role="member"
    )
    ids = {
        "one": fake_ctx.add_block(K, "House rules", "Be kind to each other."),
        "two": fake_ctx.add_block(K, "FAQ", "Ask in #help."),
        "other_server": fake_ctx.add_block(B, "Server B notes", "bravo"),
        "own_write": fake_ctx.add_block(M, "Member chatter", "said by a member"),
    }
    host = ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY})
    yield fake_ctx, host, ids, _isolated_hermes_home
    bb.reset_state()
    _nar.reset_proofs()


def _fields(ids, *names, **extra):
    own = {"key": "CTX_KEY_111_MEMBERS", "tenant": "t", "read": [K], "write": M}
    own["base_blocks"] = [ids.get(n, n) for n in names]
    own.update(extra)
    return {"ctx_checkpoint": own}


def _call(fields, **overrides):
    kwargs = ah.hook_kwargs(fields=fields, **overrides)
    return asyncio.run(ah.ainvoke_hook_callback(bb.on_access_group_fields, **kwargs))


def _prompt(outcome):
    assert outcome.answered, f"the hook failed: {outcome.error!r}"
    assert isinstance(outcome.result, dict) and isinstance(outcome.result.get("prompt"), str), outcome.result
    return outcome.result["prompt"]


def test_hook_gives_the_prompt_of_two_base_blocks(world):
    _fake, _host, ids, _home = world
    text = _prompt(_call(_fields(ids, "one", "two")))
    assert text.startswith(bb.HEADING)
    assert text.index("### House rules") < text.index("### FAQ")
    assert "Be kind to each other." in text and "Ask in #help." in text


def test_register_on_v8_registers_the_async_hook(monkeypatch):
    host = ah.install(monkeypatch, v8=True)
    collector = host.collector()
    _PKG.register(collector)
    callbacks = collector.hooks.get("access_group_fields") or []
    assert len(callbacks) == 1 and inspect.iscoroutinefunction(callbacks[0])


@pytest.mark.s1_green
def test_restricted_group_without_fields_is_none_with_no_request_and_no_secret(world):
    fake, host, _ids, _home = world
    host.secrets.reads.clear()
    outcome = _call({})
    assert outcome.answered and outcome.result is None
    assert fake.count() == 0 and host.secrets.total_reads() == 0


@pytest.mark.s1_green
def test_enabled_false_is_none_with_no_request_and_no_secret(world):
    fake, host, ids, _home = world
    host.secrets.reads.clear()
    outcome = _call(_fields(ids, "one", enabled=False))
    assert outcome.answered and outcome.result is None
    assert fake.count() == 0 and host.secrets.total_reads() == 0


def test_unknown_strictness_counts_as_restricted(world):
    fake, _host, ids, _home = world
    no_tenant = _fields(ids, "one")
    del no_tenant["ctx_checkpoint"]["tenant"]
    kwargs = ah.hook_kwargs(fields=no_tenant)
    del kwargs["restricted"]  # an older core: the group's restriction is not told
    outcome = asyncio.run(ah.ainvoke_hook_callback(bb.on_access_group_fields, **kwargs))
    assert outcome.answered and outcome.result is None and fake.count() == 0
    assert "House rules" in _prompt(_call(no_tenant, restricted=False))


def test_swapped_fields_are_none_without_get(world):
    fake, _host, ids, _home = world
    assert "House rules" in _prompt(_call(_fields(ids, "one")))
    bb.reset_state()
    fake.reset_counters()
    swapped = _fields(ids, "one", read=[M], write=K)
    outcome = _call(swapped)
    assert outcome.answered and outcome.result is None
    assert fake.count("/api/manage", "get") == 0


def test_block_outside_read_is_skipped(world):
    _fake, _host, ids, _home = world
    text = _prompt(_call(_fields(ids, "one", "other_server")))
    assert "House rules" in text and "bravo" not in text


def test_block_of_the_write_scope_is_refused_e6(world):
    fake, _host, ids, _home = world
    fake.leak_on_get = True  # a server that answers outside the narrowing: E6 holds on the client too
    text = _prompt(_call(_fields(ids, "one", "own_write")))
    assert "House rules" in text and "said by a member" not in text


def test_render_is_deterministic_and_cut_with_a_marker():
    blocks = [bb.BaseBlock("1", "First", "a" * 300, K), bb.BaseBlock("2", "Second", "b" * 300, K)]
    once, twice = bb.render(blocks, 4000), bb.render(blocks, 4000)
    assert once == twice and once.startswith(bb.HEADING) and "### First" in once and "### Second" in once
    short = bb.render(blocks, 200)
    assert len(short) <= 200 and short.endswith(bb.TRUNCATED_MARK) and "### Second" not in short


def test_key_value_in_a_block_is_redacted(world):
    fake, _host, ids, _home = world
    leaked = fake.add_block(K, "Leaky", f"the key is {MEMBER_KEY} here")
    text = _prompt(_call(_fields(ids, leaked)))
    assert "Leaky" in text and MEMBER_KEY not in text


def test_base_rev_changes_the_cache_key(world):
    fake, _host, ids, _home = world
    _prompt(_call(_fields(ids, "one")))
    _prompt(_call(_fields(ids, "one")))
    assert fake.count("/api/manage", "get") == 1, "the second call is a cache hit"
    _prompt(_call(_fields(ids, "one", base_rev=1)))
    assert fake.count("/api/manage", "get") == 2


def test_loop_stays_free_while_a_fetch_hangs(world):
    fake, _host, ids, _home = world
    fake.latency["manage:get"] = 3.0
    kwargs = ah.hook_kwargs(fields=_fields(ids, "one"))
    ticks = []

    async def ticker(stop):
        while not stop.is_set():
            ticks.append(time.monotonic())
            await asyncio.sleep(0.1)

    async def main():
        stop = asyncio.Event()
        tick = asyncio.create_task(ticker(stop))
        outcome = await ah.ainvoke_hook_callback(bb.on_access_group_fields, **kwargs)
        stop.set()
        await tick
        return outcome

    text = _prompt(asyncio.run(main()))
    assert "House rules" in text
    assert len(ticks) >= 15, f"the loop ran only {len(ticks)} ticks during a 3 s fetch"


def test_budget_ends_in_unavailable_never_a_partial_text(world):
    fake, _host, ids, home = world
    budget = "memory:\n  ctx_checkpoint:\n    base_timeout_s: 1\n"
    (home / "config.yaml").write_text(TOOLSETS + budget, encoding="utf-8")
    fake.latency["manage:get"] = 5.0
    started = time.monotonic()
    outcome = _call(_fields(ids, "one", "two"))
    assert not outcome.answered and isinstance(outcome.error, bb.BaseBlocksUnavailable), outcome
    assert time.monotonic() - started < 1.5


def test_transient_failure_of_one_block_is_unavailable(world):
    fake, _host, ids, _home = world
    fake.without_c4 = True
    fake.throttle["manage:get"] = 4  # the multi-id get is refused (400 without C-4); per-id gets meet 429s
    outcome = _call(_fields(ids, "one", "two"))
    assert not outcome.answered and isinstance(outcome.error, bb.BaseBlocksUnavailable), outcome


def test_one_request_with_c4_one_per_id_without(world):
    fake, _host, ids, _home = world
    _prompt(_call(_fields(ids, "one", "two")))
    assert fake.count("/api/manage", "get") == 1
    bb.reset_state()
    fake.reset_counters()
    fake.without_c4 = True
    _prompt(_call(_fields(ids, "one", "two")))
    assert fake.count("/api/manage", "get") == 3


def test_concurrent_calls_with_the_same_key_fetch_once(world):
    fake, _host, ids, _home = world
    fake.latency["manage:get"] = 0.5
    kwargs = ah.hook_kwargs(fields=_fields(ids, "one"))

    async def main():
        return await asyncio.gather(
            ah.ainvoke_hook_callback(bb.on_access_group_fields, **kwargs),
            ah.ainvoke_hook_callback(bb.on_access_group_fields, **kwargs),
        )

    first, second = asyncio.run(main())
    assert _prompt(first) == _prompt(second)
    assert fake.count("/api/manage", "get") == 1


def test_secret_of_the_turn_scope_is_read_in_the_hook(world):
    fake, host, ids, _home = world
    host.secrets.set_base({"CTX_BASE_URL": fake.url})
    with host.secrets.scoped({"CTX_BASE_URL": fake.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY}):
        text = _prompt(_call(_fields(ids, "one")))
    assert "House rules" in text and host.secrets.reads["CTX_KEY_111_MEMBERS"] >= 1
